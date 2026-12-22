package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/aurimasniekis/go-pulse/pkg/pulse"
	"github.com/aurimasniekis/go-x/backoff"
	"github.com/aurimasniekis/go-x/clock"
	"github.com/aurimasniekis/go-x/outbox"

	"github.com/aurimasniekis/go-orbit/internal/obs"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// Sink receives events. Retrying with the same id must be idempotent.
type Sink interface {
	Publish(ctx context.Context, subject, typ string, data json.RawMessage, id string, at time.Time) (duplicate bool, err error)
}

// PulseSink publishes to Pulse (NATS JetStream). The event id is sent as the
// message id, so the bus stores a repeated id once within its deduplication
// window.
type PulseSink struct{ C *pulse.Client }

// Publish implements Sink.
func (p PulseSink) Publish(ctx context.Context, subject, typ string, data json.RawMessage, id string, at time.Time) (bool, error) {
	ack, err := p.C.Publish(ctx, subject, typ, data, pulse.WithID(id), pulse.WithTime(at), pulse.WithContentType("application/json"))
	if err != nil {
		return false, err
	}
	return ack.Duplicate, nil
}

// PulseOptions configure the Pulse connection.
type PulseOptions struct {
	URL, CredsFile, CAFile, Source string
}

// ConnectPulse opens a Pulse client authenticated with a .creds file over TLS.
func ConnectPulse(o PulseOptions) (*pulse.Client, error) {
	opts := []pulse.Option{pulse.WithCredsFile(o.CredsFile), pulse.WithSource(o.Source), pulse.WithName(o.Source)}
	if o.CAFile != "" {
		opts = append(opts, pulse.WithCAFile(o.CAFile))
	}
	return pulse.Connect(o.URL, opts...)
}

// Publisher drains the outbox after commit, through a go-x outbox relay. It
// never runs inside a business transaction, so an event is published only for
// a committed change, and a failed publish leaves the row for a retry with the
// same id.
type Publisher struct {
	DB          *store.DB
	Connect     func() (Sink, error) // lazily (re)connects
	Clock       clock.Clock
	MaxAttempts int
	Retention   time.Duration
	Log         *slog.Logger
	Metrics     *obs.Metrics

	mu    sync.Mutex
	sink  Sink
	relay *outbox.Relay
}

// batch is how many events one round of the relay reads.
const batch = 200

// retryPolicy waits 2 s after the first failure, doubling to 5 min.
var retryPolicy = backoff.Policy{Base: 2 * time.Second, Max: 5 * time.Minute}

func (p *Publisher) newRelay() (*outbox.Relay, error) {
	return outbox.NewRelay(p.DB.W, relaySink{p}, outbox.WithClock(p.Clock), outbox.WithLogger(p.Log), outbox.WithPolicy(retryPolicy),
		outbox.WithMaxAttempts(p.MaxAttempts), outbox.WithBatch(batch),
		// Age alone never gives an event up: only failed attempts do.
		outbox.WithMaxAge(math.MaxInt64))
}

// Drain publishes due events in order and returns how many were published.
func (p *Publisher) Drain(ctx context.Context) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.relay == nil {
		r, err := p.newRelay()
		if err != nil {
			return 0, err
		}
		p.relay = r
	}
	st, err := p.status(ctx)
	if err != nil {
		return 0, err
	}
	if p.sink == nil {
		// Without a connection no attempt is made, so an outage does not use
		// up the attempts of the events that wait.
		s, err := p.Connect()
		if err != nil {
			return 0, err // keep the outbox; try again on the next poll
		}
		p.sink = s
	}
	if err := p.unstick(ctx); err != nil {
		return 0, err
	}
	n := 0
	for {
		published, failed, err := p.relay.Once(ctx)
		n += published
		p.count("published", published)
		if err != nil {
			return n, err
		}
		dead := st.Dead
		if st, err = p.status(ctx); err != nil {
			return n, err
		}
		gaveUp := int(st.Dead - dead)
		p.count("failed", gaveUp)
		p.count("retry", failed-gaveUp)
		// Go on after a full batch, and past an event that can never be
		// published. After a failed connection wait for the next poll.
		if p.sink == nil || (gaveUp == 0 && published < batch) {
			break
		}
	}
	if p.Retention > 0 {
		if _, err := p.relay.Purge(ctx, p.Retention, outbox.KeepDead()); err != nil {
			return n, err
		}
	}
	return n, nil
}

// unstick moves waiting events whose time is further ahead than the longest
// retry wait back to now. A clock that was set ahead leaves such times behind,
// and the relay would hold every later event until the clock caught up. The
// creation times, and so the order, do not change; dead events are left alone.
func (p *Publisher) unstick(ctx context.Context) error {
	now := p.Clock.Now()
	_, err := p.DB.W.ExecContext(ctx, `UPDATE event_outbox SET next_attempt_at = ?
WHERE published_at IS NULL AND dead_at IS NULL AND next_attempt_at > ?`,
		now.UnixMilli(), now.Add(retryPolicy.Max).UnixMilli())
	if err != nil {
		return fmt.Errorf("outbox: unstick: %w", err)
	}
	return nil
}

// relaySink hands the relay's messages to the publisher's sink.
type relaySink struct{ p *Publisher }

// Publish implements outbox.Publisher. The relay stores and logs its errors, so
// they never carry what the bus client said.
func (r relaySink) Publish(ctx context.Context, m outbox.Message) error {
	var env Envelope
	if err := json.Unmarshal(m.Payload, &env); err != nil {
		return backoff.Permanent(errors.New("invalid stored payload"))
	}
	_, err := r.p.sink.Publish(ctx, m.Subject, m.Type, env.Data, m.ID, env.Time.Truncate(time.Millisecond).UTC())
	if err == nil {
		return nil
	}
	// Drop the connection; the next drain reconnects.
	r.p.sink = nil
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New("publish timed out")
	}
	return errors.New("publish failed")
}

// status reads the outbox counts and updates their gauges.
func (p *Publisher) status(ctx context.Context) (outbox.Status, error) {
	st, err := p.relay.Status(ctx)
	if err != nil {
		return st, fmt.Errorf("outbox status: %w", err)
	}
	if p.Metrics != nil {
		p.Metrics.EventsPending.Set(float64(st.Pending))
		p.Metrics.EventsFailed.Set(float64(st.Dead))
	}
	return st, nil
}

func (p *Publisher) count(outcome string, n int) {
	if p.Metrics != nil && n > 0 {
		p.Metrics.EventsPublish.WithLabelValues(outcome).Add(float64(n))
	}
}
