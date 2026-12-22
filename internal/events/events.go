// Package events records domain events in a transactional outbox and
// publishes them to Pulse after commit. Payloads carry identifiers and the
// minimum data consumers need; they never contain secrets and avoid personal
// data such as item notes, file names or places.
package events

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"time"

	"github.com/aurimasniekis/go-x/outbox"

	"github.com/aurimasniekis/go-orbit/internal/platform/ids"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// Domain is the first subject token after "evt" and the type prefix.
const Domain = "orbit"

// Kind is one event kind in the catalog.
type Kind struct {
	Entity  string // e.g. item
	Action  string // e.g. created
	Version int
	// Trigger documents when the event is sent.
	Trigger string
	// Example is a zero value of the payload struct, used for the catalog schema.
	Example any
}

// Type returns the versioned CloudEvents type, e.g. orbit.item.created.v1.
func (k Kind) Type() string {
	return fmt.Sprintf("%s.%s.%s.v%d", Domain, k.Entity, k.Action, k.Version)
}

// Subject returns evt.orbit.<entity>.<action>[.<key>]. The version lives in
// the type, never in the subject.
func (k Kind) Subject(key string) string {
	s := "evt." + Domain + "." + k.Entity + "." + k.Action
	if key != "" {
		s += "." + key
	}
	return s
}

var tokenRE = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

var catalog = map[string]Kind{}

// Register adds a kind to the catalog; it panics on invalid or duplicate kinds.
func Register(k Kind) Kind {
	if !tokenRE.MatchString(k.Entity) || !tokenRE.MatchString(k.Action) || k.Version < 1 || k.Trigger == "" {
		panic("events: invalid kind " + k.Entity + "." + k.Action)
	}
	if _, dup := catalog[k.Type()]; dup {
		panic("events: duplicate kind " + k.Type())
	}
	catalog[k.Type()] = k
	return k
}

// Catalog returns every registered kind sorted by type.
func Catalog() []Kind {
	out := make([]Kind, 0, len(catalog))
	for _, k := range catalog {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Type() < out[j].Type() })
	return out
}

// Envelope is the CloudEvents-style message published to Pulse.
type Envelope struct {
	SpecVersion string          `json:"specversion"`
	ID          string          `json:"id"`
	Type        string          `json:"type"`
	Source      string          `json:"source"`
	Subject     string          `json:"subject"`
	Time        time.Time       `json:"time"`
	ContentType string          `json:"datacontenttype"`
	Data        json.RawMessage `json:"data"`
}

// Recorder appends events to the outbox inside the caller's transaction. A
// disabled recorder writes nothing, so publishing stays fully optional.
type Recorder struct {
	Enabled bool
	Source  string
	// IncludeBody puts item notes (body_md) into item event payloads
	// (events.pulse.include_body; off by default).
	IncludeBody bool
}

// Append writes one event. The event id (a ULID) is the idempotency key that
// the publisher reuses on every retry.
func (r *Recorder) Append(ctx context.Context, ex store.Execer, now time.Time, k Kind, key string, data any) error {
	if r == nil || !r.Enabled {
		return nil
	}
	if _, ok := catalog[k.Type()]; !ok {
		return fmt.Errorf("events: unregistered kind %s", k.Type())
	}
	b, err := json.Marshal(data)
	if err != nil {
		return err
	}
	id := ids.NewAt(ids.Event, now)
	env := Envelope{SpecVersion: "1.0", ID: id, Type: k.Type(), Source: r.Source, Subject: k.Subject(key), Time: now.UTC(),
		ContentType: "application/json", Data: b}
	payload, err := json.Marshal(env)
	if err != nil {
		return err
	}
	// The relay publishes by creation time, but now was taken before this
	// transaction got the write lock, and a clock can be set back: an event is
	// never created before one that is already waiting.
	var waiting int64
	if err := ex.QueryRowContext(ctx, `SELECT coalesce(max(created_at), 0) FROM event_outbox WHERE published_at IS NULL AND dead_at IS NULL`).
		Scan(&waiting); err != nil {
		return err
	}
	if last := time.UnixMilli(waiting); now.Before(last) {
		now = last
	}
	_, err = outbox.Enqueue(ctx, enqueuer{ex, now}, outbox.Message{ID: id, Subject: env.Subject, Type: env.Type, Payload: payload})
	return err
}

// enqueuer gives outbox.Enqueue the creation time.
type enqueuer struct {
	store.Execer
	now time.Time
}

func (e enqueuer) Now() time.Time { return e.now }
