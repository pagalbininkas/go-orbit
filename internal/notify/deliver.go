package notify

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/aurimasniekis/go-x/backoff"

	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/platform/ids"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// Delivery tuning. A claim leases claimBatch rows for longer than sending
// all of them can take, and each row's lease is renewed under its claim just
// before it is sent, so a lease does not run out under a live worker.
const (
	claimBatch  = 10
	sendTimeout = 30 * time.Second
	lease       = claimBatch*sendTimeout + time.Minute
	maxBackoff  = time.Hour
)

// Backoff is the delay before retry attempt n+1 after n failed attempts:
// 30s, 1m, 2m, … capped at one hour.
func Backoff(attempts int) time.Duration {
	return backoff.Policy{Base: 30 * time.Second, Max: maxBackoff}.Delay(attempts, nil)
}

// Deliver sends every due notification and returns how many were sent.
// Calls are serialised (one drainer); rows are leased under a claim id and an
// outcome is recorded only while the row still carries that claim, so a row
// is never sent twice by overlapping workers.
func (s *Service) Deliver(ctx context.Context) (int, error) {
	s.draining.Lock()
	defer s.draining.Unlock()
	sent := 0
	for {
		batch, err := s.claim(ctx, nil)
		if err != nil {
			return sent, err
		}
		sent += s.sendAll(ctx, batch)
		if len(batch) < claimBatch || ctx.Err() != nil {
			return sent, ctx.Err()
		}
	}
}

// DeliverIDs sends the given due notifications now (test sends) and returns
// their final rows.
func (s *Service) DeliverIDs(ctx context.Context, idList []string) ([]Notification, error) {
	if len(idList) == 0 {
		return []Notification{}, nil
	}
	batch, err := s.claim(ctx, idList)
	if err != nil {
		return nil, err
	}
	s.sendAll(ctx, batch)
	out := make([]Notification, 0, len(idList))
	for _, id := range idList {
		r, err := s.get(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, r.Notification)
	}
	return out, nil
}

const claimable = `((status = 'pending' AND next_attempt_at <= ?) OR (status = 'sending' AND lease_until <= ?))`

// claim leases due rows (all, or only idList) under a new claim id in one
// write transaction.
func (s *Service) claim(ctx context.Context, idList []string) ([]Delivery, error) {
	now := s.Clock.Now()
	claimID := ids.NewAt("clm", now)
	var out []Delivery
	err := s.DB.Tx(ctx, func(tx *sql.Tx) error {
		ms := domain.MS(now)
		// Notifications about an item in the trash are never sent (restoring
		// it does not bring them back).
		if _, err := tx.ExecContext(ctx, `UPDATE notifications SET status = 'dead', last_error = 'the item is in the trash', dead_at = ?, updated_at = ?
			WHERE status = 'pending' AND item_id IN (SELECT id FROM items WHERE trashed_at IS NOT NULL)`, ms, ms); err != nil {
			return err
		}
		where, args, limit := claimable, []any{ms, ms}, claimBatch
		if idList != nil {
			where += ` AND id IN (` + store.Placeholders(len(idList)) + `)`
			for _, id := range idList {
				args = append(args, id)
			}
			limit = max(limit, len(idList))
		}
		//nolint:gosec // G202: where is built from constants and placeholders only.
		q := `UPDATE notifications SET status = 'sending', lease_until = ?, claim_id = ?, attempts = attempts + 1, updated_at = ?
			WHERE id IN (SELECT id FROM notifications WHERE ` + where + ` ORDER BY next_attempt_at, id LIMIT ?)`
		if _, err := tx.ExecContext(ctx, q, append(append([]any{ms + lease.Milliseconds(), claimID, ms}, args...), limit)...); err != nil {
			return err
		}
		var err error
		out, err = store.Query(ctx, tx, func(sc store.Scanner) (Delivery, error) {
			d := Delivery{claimID: claimID}
			var actions string
			err := sc.Scan(&d.ID, &d.UserID, &d.Channel, &d.TargetID, &d.Kind, &d.Title, &d.Body, &d.ItemID, &d.ReminderID, &actions, &d.Attempts, &d.maxAttempts)
			d.Actions = []string{}
			_ = json.Unmarshal([]byte(actions), &d.Actions)
			return d, err
		}, `SELECT id, user_id, channel, target_id, kind, title, body, item_id, reminder_id, actions, attempts, max_attempts FROM notifications
			WHERE claim_id = ? ORDER BY next_attempt_at, id`, claimID)
		return err
	})
	return out, err
}

func (s *Service) sendAll(ctx context.Context, batch []Delivery) int {
	sent := 0
	for _, d := range batch {
		if ctx.Err() != nil {
			break // the rows stay leased and are claimed again when the lease ends
		}
		if s.sendOne(ctx, d) {
			sent++
		}
	}
	return sent
}

// renew extends d's lease for one send, if d is still held under its claim.
func (s *Service) renew(ctx context.Context, d Delivery) bool {
	now := domain.MS(s.Clock.Now())
	res, err := s.DB.W.ExecContext(ctx, `UPDATE notifications SET lease_until = ? WHERE id = ? AND claim_id = ? AND status = 'sending'`,
		now+(sendTimeout+time.Minute).Milliseconds(), d.ID, d.claimID)
	if err != nil {
		s.o.Log.WarnContext(ctx, "notify.record_failed", "err", err)
		return false
	}
	n, _ := res.RowsAffected()
	return n == 1
}

// sendOne delivers one claimed row and records the outcome.
func (s *Service) sendOne(ctx context.Context, d Delivery) bool {
	if !s.renew(ctx, d) {
		s.o.Log.WarnContext(ctx, "notify.claim_lost", "notification_id", d.ID, "channel", d.Channel)
		return false
	}
	snd := s.sender(d.Channel)
	var ref string
	var err error
	if snd == nil {
		err = &PermanentError{Reason: "the " + d.Channel + " channel is not configured"}
	} else {
		sctx, cancel := context.WithTimeout(ctx, sendTimeout)
		ref, err = snd.Send(sctx, d)
		cancel()
	}
	now := s.Clock.Now()
	bg := context.WithoutCancel(ctx)
	var perm *PermanentError
	var retry *RetryError
	switch {
	case err == nil:
		if s.record(bg, d, `UPDATE notifications SET status = 'sent', sent_at = ?, lease_until = NULL, claim_id = NULL, last_error = '', external_ref = ?, updated_at = ?
			WHERE id = ? AND claim_id = ?`, domain.MS(now), ref, domain.MS(now), d.ID, d.claimID) {
			s.o.Log.InfoContext(ctx, "notify.sent", "notification_id", d.ID, "channel", d.Channel, "attempt", d.Attempts)
		}
		return true
	case errors.As(err, &perm):
		s.dead(bg, d, now, perm.Reason)
		return false
	}
	reason, delay := "delivery failed", Backoff(d.Attempts)
	if errors.As(err, &retry) {
		reason = retry.Reason
		if retry.After > 0 {
			delay = min(retry.After, maxBackoff)
		}
	} else if errors.Is(err, context.DeadlineExceeded) {
		reason = "delivery timed out"
	}
	if d.Attempts >= d.maxAttempts {
		s.dead(bg, d, now, reason+" (gave up after "+itoa(d.Attempts)+" attempts)")
		return false
	}
	if s.record(bg, d, `UPDATE notifications SET status = 'pending', next_attempt_at = ?, lease_until = NULL, claim_id = NULL, last_error = ?, updated_at = ?
		WHERE id = ? AND claim_id = ?`, domain.MS(now.Add(delay)), reason, domain.MS(now), d.ID, d.claimID) {
		s.o.Log.WarnContext(ctx, "notify.retry", "notification_id", d.ID, "channel", d.Channel, "attempt", d.Attempts, "reason", reason)
	}
	return false
}

func (s *Service) dead(ctx context.Context, d Delivery, now time.Time, reason string) {
	if s.record(ctx, d, `UPDATE notifications SET status = 'dead', dead_at = ?, lease_until = NULL, claim_id = NULL, last_error = ?, updated_at = ?
		WHERE id = ? AND claim_id = ?`, domain.MS(now), clip(reason, 300), domain.MS(now), d.ID, d.claimID) {
		s.o.Log.WarnContext(ctx, "notify.dead", "notification_id", d.ID, "channel", d.Channel, "attempt", d.Attempts, "reason", reason)
	}
}

// record writes an outcome guarded by d's claim. It reports false when the
// write failed or the row was claimed again meanwhile (its outcome belongs to
// the newer claim).
func (s *Service) record(ctx context.Context, d Delivery, q string, args ...any) bool {
	res, err := s.DB.W.ExecContext(ctx, q, args...)
	if err != nil {
		s.o.Log.WarnContext(ctx, "notify.record_failed", "err", err)
		return false
	}
	if n, _ := res.RowsAffected(); n != 1 {
		s.o.Log.WarnContext(ctx, "notify.claim_lost", "notification_id", d.ID, "channel", d.Channel)
		return false
	}
	return true
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// Prune deletes sent and dead notifications older than the retention.
func (s *Service) Prune(ctx context.Context) error {
	if s.o.Retention <= 0 {
		return nil
	}
	_, err := s.DB.W.ExecContext(ctx, `DELETE FROM notifications WHERE status IN ('sent', 'dead') AND updated_at < ?`,
		domain.MS(s.Clock.Now().Add(-s.o.Retention)))
	return err
}
