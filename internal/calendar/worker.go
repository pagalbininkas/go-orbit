package calendar

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/audit"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/platform/ids"
	"github.com/aurimasniekis/go-orbit/internal/store"
	"github.com/aurimasniekis/go-x/backoff"
)

// Retry schedule: BaseDelay doubles after each failed attempt (with ±20 %
// jitter), never above MaxDelay; a longer Retry-After wins.
const (
	BaseDelay = 30 * time.Second
	MaxDelay  = time.Hour
	// lease is how long a claimed link stays claimed; a worker that dies
	// mid-call leaves it to be claimed again afterwards.
	lease    = 2 * time.Minute
	batch    = 20
	parallel = 4
)

type claimedLink struct {
	ItemID, AccountID, CalendarID, RemoteID, ETag, State, ClaimID string
	Sequence, Attempts                                            int
	Generation                                                    int64
}

// claim marks due links of active accounts as leased under one claim id.
func (s *Service) claim(ctx context.Context, now time.Time) ([]claimedLink, error) {
	claimID := ids.NewAt("clm", now)
	var out []claimedLink
	err := s.DB.Tx(ctx, func(tx *store.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE calendar_links SET lease_until = ?, claim_id = ? WHERE item_id IN (
			SELECT l.item_id FROM calendar_links l JOIN calendar_accounts a ON a.id = l.account_id
			WHERE l.state IN ('pending', 'deleting') AND l.next_attempt_at IS NOT NULL AND l.next_attempt_at <= ?
				AND (l.lease_until IS NULL OR l.lease_until <= ?) AND a.status = 'active'
			ORDER BY l.next_attempt_at, l.item_id LIMIT ?)`, domain.MS(now.Add(lease)), claimID, domain.MS(now), domain.MS(now), batch); err != nil {
			return err
		}
		var err error
		out, err = store.Query(ctx, tx, func(sc store.Scanner) (claimedLink, error) {
			c := claimedLink{ClaimID: claimID}
			return c, sc.Scan(&c.ItemID, &c.AccountID, &c.CalendarID, &c.RemoteID, &c.ETag, &c.State, &c.Sequence, &c.Attempts, &c.Generation)
		}, `SELECT item_id, account_id, calendar_id, remote_id, etag, state, sequence, attempts, generation FROM calendar_links
			WHERE claim_id = ? ORDER BY item_id`, claimID)
		return err
	})
	return out, err
}

// Drain writes every due event change (the calendar.sync job).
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
				errs[i] = s.process(ctx, c)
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

// outcome is the result of one remote call.
type outcome struct {
	remote   Remote
	sequence int
	revision int64
	err      error
	noTime   bool
	gone     bool // the item no longer exists (pending write skipped)
}

func (s *Service) process(ctx context.Context, c claimedLink) error {
	r, err := s.get(ctx, s.DB.R, c.AccountID)
	var nf domain.NotFoundError
	if errors.As(err, &nf) {
		return nil // the account was deleted, and its links with it
	}
	if err != nil {
		return err
	}
	prov, err := s.provider(r)
	if err != nil {
		return s.finish(ctx, c, outcome{err: err})
	}
	ref := Ref{CalendarID: c.CalendarID, ItemID: c.ItemID, RemoteID: c.RemoteID, ETag: c.ETag}
	if c.State == StateDeleting {
		return s.finish(ctx, c, outcome{err: prov.DeleteEvent(ctx, ref)})
	}
	it, err := s.o.Items.Get(ctx, c.ItemID)
	if errors.As(err, &nf) {
		return s.finish(ctx, c, outcome{gone: true})
	}
	if err != nil {
		return err
	}
	ev, err := BuildEvent(it, s.o.Build)
	if errors.Is(err, ErrNoTime) {
		return s.finish(ctx, c, outcome{noTime: true})
	}
	if err != nil {
		return err
	}
	seq := 0
	if c.RemoteID != "" {
		seq = c.Sequence + 1
	}
	ev.Sequence, ev.Stamp = seq, s.Clock.Now()
	rem, err := prov.PutEvent(ctx, ref, ev)
	return s.finish(ctx, c, outcome{remote: rem, sequence: seq, revision: it.Revision, err: err})
}

func (s *Service) backoff(attempts int, retryAfter time.Duration) time.Duration {
	p := backoff.Policy{Base: BaseDelay, Max: MaxDelay, Jitter: 0.2, JitterMode: backoff.JitterSymmetric}
	return min(max(p.Delay(attempts, s.Rand), retryAfter), MaxDelay)
}

// finish records the outcome if the claim still holds. A change queued while
// the call ran (a new generation) is never marked synced: it stays due.
func (s *Service) finish(ctx context.Context, c claimedLink, o outcome) error {
	return s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		var gen int64
		err := tx.QueryRowContext(ctx, `SELECT generation FROM calendar_links WHERE item_id = ? AND claim_id = ?`, c.ItemID, c.ClaimID).Scan(&gen)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // the lease expired and another run took it over, or the link is gone
		}
		if err != nil {
			return err
		}
		same := gen == c.Generation
		release := func(extra string, args ...any) error {
			// extra is always a literal from this function; values are bound.
			q := `UPDATE calendar_links SET lease_until = NULL, claim_id = NULL, updated_at = ?, revision = revision + 1` + extra + ` WHERE item_id = ?` //nolint:gosec // G202: see above
			_, err := tx.ExecContext(ctx, q, append(append([]any{domain.MS(now)}, args...), c.ItemID)...)
			return err
		}
		kind := errorKind(o.err)
		switch {
		case o.gone:
			// The item was deleted meanwhile; its deletion queued a new generation.
			return release("")
		case o.noTime:
			if err := release(`, state = CASE WHEN generation = ? THEN 'error' ELSE state END, error = CASE WHEN generation = ? THEN ? ELSE error END,
				next_attempt_at = CASE WHEN generation = ? THEN NULL ELSE next_attempt_at END`, gen, gen, MsgNoTime, gen); err != nil {
				return err
			}
		case o.err == nil && c.State == StateDeleting:
			if same {
				if _, err := tx.ExecContext(ctx, `DELETE FROM calendar_links WHERE item_id = ?`, c.ItemID); err != nil {
					return err
				}
			} else if err := release(`, remote_id = '', etag = '', html_url = '', sequence = 0`); err != nil {
				return err
			}
		case o.err == nil:
			extra := `, remote_id = ?, etag = ?, html_url = ?, sequence = ?, synced_revision = ?, last_synced_at = ?, attempts = 0, error = ''`
			args := []any{o.remote.ID, o.remote.ETag, o.remote.HTMLURL, o.sequence, o.revision, domain.MS(now)}
			if same {
				extra += `, state = 'synced', next_attempt_at = NULL`
			}
			if err := release(extra, args...); err != nil {
				return err
			}
		case kind == KindAuth:
			// Nothing is retried until the account is fixed (claims skip it).
			if err := release(""); err != nil {
				return err
			}
			if err := s.needsReauth(ctx, tx, now, c.AccountID, safeMessage(o.err)); err != nil {
				return err
			}
		case !same:
			// A newer change is queued; try that one instead.
			return release("")
		default:
			attempts := c.Attempts + 1
			msg := safeMessage(o.err)
			if kind == KindTransient && attempts < s.o.MaxAttempts {
				var ra time.Duration
				var pe *Error
				if errors.As(o.err, &pe) {
					ra = pe.RetryAfter
				}
				if err := release(`, attempts = ?, error = ?, next_attempt_at = ?`, attempts, msg, domain.MS(now.Add(s.backoff(attempts, ra)))); err != nil {
					return err
				}
				break
			}
			if kind == KindTransient {
				msg += " (gave up after " + strconv.Itoa(attempts) + " attempts; promote the item again to retry)"
			}
			tx.AfterCommit(func() {
				s.o.Log.WarnContext(ctx, "calendar.write_failed", "item_id", c.ItemID, "account_id", c.AccountID, "state", c.State, "error", msg)
			})
			if c.State == StateDeleting {
				var exists int
				_ = tx.QueryRowContext(ctx, `SELECT count(*) FROM items WHERE id = ?`, c.ItemID).Scan(&exists)
				if exists == 0 {
					// Nobody can see this link any more: give up on the event.
					_, err := tx.ExecContext(ctx, `DELETE FROM calendar_links WHERE item_id = ?`, c.ItemID)
					return err
				}
				// Stays deleting (unpromote again retries), no longer due.
				if err := release(`, attempts = ?, error = ?, next_attempt_at = NULL`, attempts, "could not delete the event: "+msg); err != nil {
					return err
				}
				break
			}
			if err := release(`, state = 'error', attempts = ?, error = ?, next_attempt_at = NULL`, attempts, msg); err != nil {
				return err
			}
		}
		return recordItem(ctx, tx, now, c.ItemID)
	})
}
