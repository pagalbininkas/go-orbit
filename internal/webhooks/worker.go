package webhooks

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/audit"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/changes"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/platform/ids"
	"github.com/aurimasniekis/go-orbit/internal/store"
	"github.com/aurimasniekis/go-x/backoff"
)

// Retry schedule: BaseDelay doubles after each failed attempt (with ±20 %
// jitter), never above MaxDelay; a longer Retry-After wins.
const (
	BaseDelay = 30 * time.Second
	MaxDelay  = 6 * time.Hour
	// lease is how long a claimed delivery stays claimed; a worker that dies
	// mid-send leaves it to be claimed again afterwards.
	lease = 2 * time.Minute
	// batch is how many deliveries one claim takes; parallel how many are
	// sent at once.
	batch    = 10
	parallel = 4
	// maxLog bounds the attempt log kept per delivery.
	maxLog = 50
)

type claimed struct {
	ID, PersonID, EventType, Body, ClaimID, Log string
	Attempts, MaxAttempts                       int
}

// claim marks due deliveries as sending under one claim id, atomically (the
// single writer connection serialises claims).
func (s *Service) claim(ctx context.Context, now time.Time) ([]claimed, error) {
	claimID := ids.NewAt("clm", now)
	var out []claimed
	err := s.DB.Tx(ctx, func(tx *sql.Tx) error {
		// Deliveries about an item in the trash are never sent (restoring it
		// does not bring them back; redeliver one after restoring).
		// A delivery whose lease is still live is being sent right now: it is
		// marked dead when that attempt finishes (see finish).
		trashed, err := store.Query(ctx, tx, func(sc store.Scanner) (string, error) {
			var id string
			return id, sc.Scan(&id)
		}, `SELECT id FROM webhook_deliveries WHERE (status = 'pending' OR (status = 'sending' AND lease_until <= ?))
			AND item_id IN (SELECT id FROM items WHERE trashed_at IS NOT NULL)`, domain.MS(now))
		if err != nil {
			return err
		}
		for _, id := range trashed {
			if _, err := tx.ExecContext(ctx, `UPDATE webhook_deliveries SET status = 'dead', error = ?, lease_until = NULL, claim_id = NULL,
				updated_at = ?, revision = revision + 1 WHERE id = ?`, errInTrash, domain.MS(now), id); err != nil {
				return err
			}
			if err := recordDelivery(ctx, tx, now, id, changes.Updated); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE webhook_deliveries SET status = 'sending', lease_until = ?, claim_id = ?, updated_at = ?
			WHERE id IN (SELECT id FROM webhook_deliveries WHERE (status = 'pending' AND next_attempt_at <= ?) OR (status = 'sending' AND lease_until <= ?)
			ORDER BY next_attempt_at, id LIMIT ?)`, domain.MS(now.Add(lease)), claimID, domain.MS(now), domain.MS(now), domain.MS(now), batch); err != nil {
			return err
		}
		out, err = store.Query(ctx, tx, func(sc store.Scanner) (claimed, error) {
			c := claimed{ClaimID: claimID}
			return c, sc.Scan(&c.ID, &c.PersonID, &c.EventType, &c.Body, &c.Log, &c.Attempts, &c.MaxAttempts)
		}, `SELECT id, person_id, event_type, body, attempt_log, attempts, max_attempts FROM webhook_deliveries WHERE claim_id = ? ORDER BY id`, claimID)
		if err != nil {
			return err
		}
		for _, c := range out {
			if err := recordDelivery(ctx, tx, now, c.ID, changes.Updated); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil && len(out) > 0 {
		s.Changes.Notify()
	}
	return out, err
}

// Drain sends every due delivery (the webhooks.deliver job).
func (s *Service) Drain(ctx context.Context) error {
	ctx = audit.WithVia(auth.WithPrincipal(ctx, auth.System), "system")
	for range 50 {
		list, err := s.claim(ctx, s.Clock.Now())
		if err != nil || len(list) == 0 {
			return err
		}
		var wg sync.WaitGroup
		sem := make(chan struct{}, parallel)
		errs := make([]error, len(list))
		for i, c := range list {
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				errs[i] = s.attempt(ctx, c)
			}()
		}
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) attempt(ctx context.Context, c claimed) error {
	dest, err := s.People.Destination(ctx, s.DB.R, c.PersonID)
	var r result
	disabled := false
	var nf domain.NotFoundError
	switch {
	case errors.As(err, &nf):
		return nil // the persona was deleted, and its deliveries with it
	case err != nil:
		s.Log.WarnContext(ctx, "webhooks.destination_failed", "delivery_id", c.ID, "person_id", c.PersonID, "err", err)
		r = result{Err: "the persona's secrets could not be read (was secrets.key changed?)"}
	case !dest.Enabled:
		disabled = true
		r = result{Err: "the persona is disabled"}
	default:
		r = s.post(ctx, dest, c.ID, c.EventType, []byte(c.Body))
	}
	return s.finish(ctx, c, r, disabled)
}

const errInTrash = "the item is in the trash"

func (s *Service) backoff(attempts int, retryAfter time.Duration) time.Duration {
	p := backoff.Policy{Base: BaseDelay, Max: MaxDelay, Jitter: 0.2, JitterMode: backoff.JitterSymmetric}
	return min(max(p.Delay(attempts, s.Rand), retryAfter), MaxDelay)
}

func (s *Service) finish(ctx context.Context, c claimed, r result, disabled bool) error {
	now := s.Clock.Now()
	attempts := c.Attempts
	if !disabled {
		attempts++
	}
	var log []DeliveryAttempt
	_ = json.Unmarshal([]byte(c.Log), &log)
	log = append(log, DeliveryAttempt{At: now, Status: r.Status, LatencyMS: r.Latency.Milliseconds(), Error: r.Err})
	if len(log) > maxLog {
		log = log[len(log)-maxLog:]
	}
	logText, _ := json.Marshal(log)
	status, next := StatusPending, now
	var deliveredAt, respStatus, latency any
	gone := r.Status == 410
	switch {
	case r.ok():
		status, deliveredAt = StatusDelivered, domain.MS(now)
	case gone, r.Blocked, disabled, attempts >= c.MaxAttempts:
		status = StatusDead
	default:
		next = now.Add(s.backoff(attempts, r.RetryAfter))
	}
	if r.Status != 0 {
		respStatus = r.Status
	}
	if !disabled {
		latency = r.Latency.Milliseconds()
	}
	final := status
	err := s.DB.Tx(ctx, func(tx *sql.Tx) error {
		// The item was trashed while this attempt was in flight: a delivery
		// that would be retried is dead instead (restoring does not revive it).
		// The transaction may run again after a busy commit, so status itself
		// stays as the attempt left it.
		errText := r.Err
		final = status
		if status == StatusPending {
			var trashed int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM webhook_deliveries d JOIN items i ON i.id = d.item_id
				WHERE d.id = ? AND i.trashed_at IS NOT NULL`, c.ID).Scan(&trashed); err != nil {
				return err
			}
			if trashed > 0 {
				final, errText = StatusDead, errInTrash
			}
		}
		res, err := tx.ExecContext(ctx, `UPDATE webhook_deliveries SET status = ?, attempts = ?, next_attempt_at = ?, lease_until = NULL, claim_id = NULL,
			last_attempt_at = ?, delivered_at = coalesce(?, delivered_at), response_status = ?, response_body = ?, latency_ms = ?, error = ?,
			attempt_log = ?, updated_at = ?, revision = revision + 1 WHERE id = ? AND claim_id = ?`,
			final, attempts, domain.MS(next), domain.MS(now), deliveredAt, respStatus, r.Body, latency, errText, string(logText), domain.MS(now),
			c.ID, c.ClaimID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil // the lease expired and another run took it over
		}
		if err := recordDelivery(ctx, tx, now, c.ID, changes.Updated); err != nil {
			return err
		}
		if gone {
			return s.People.DisableTx(ctx, tx, now, c.PersonID, "the receiver answered 410 Gone on "+now.Format(time.RFC3339))
		}
		return nil
	})
	if err == nil && final == StatusDead {
		s.Log.WarnContext(ctx, "webhooks.delivery_dead", "delivery_id", c.ID, "person_id", c.PersonID, "attempts", attempts, "error", r.Err)
	}
	if err == nil {
		s.Changes.Notify()
	}
	return err
}

// Prune deletes finished deliveries older than the retention.
func (s *Service) Prune(ctx context.Context) error {
	_, err := s.DB.W.ExecContext(ctx, `DELETE FROM webhook_deliveries WHERE status IN ('delivered', 'dead') AND updated_at < ?`,
		domain.MS(s.Clock.Now().Add(-s.Retention)))
	return err
}
