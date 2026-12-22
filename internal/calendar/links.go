package calendar

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/items"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// PromoteInput chooses where an item's event goes.
type PromoteInput struct {
	AccountID  string `json:"account_id,omitempty" maxLength:"64" doc:"One of your calendar accounts (cal_…); default: your first account."`
	CalendarID string `json:"calendar_id,omitempty" maxLength:"1024" doc:"A calendar of the account (see list-calendar-account-calendars); default: the account's default calendar."`
}

type linkRow struct {
	accountID, calendarID, state, hash, errMsg string
}

func loadLink(ctx context.Context, q store.Execer, itemID string) (*linkRow, error) {
	var l linkRow
	err := q.QueryRowContext(ctx, `SELECT account_id, calendar_id, state, event_hash, error FROM calendar_links WHERE item_id = ?`, itemID).
		Scan(&l.accountID, &l.calendarID, &l.state, &l.hash, &l.errMsg)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &l, err
}

// errNoTimeField is the 422 for promoting an item without a time.
var errNoTimeField = domain.Invalid("start_at", "the item needs a start or due time before it can go on a calendar")

// Promote puts an item on a calendar: the link is written in a transaction
// with the item read (and its revision checked), and the sync worker creates
// the event. Promoting it again to the same calendar retries a failed write.
func (s *Service) Promote(ctx context.Context, itemID string, rev int64, in PromoteInput) (*items.Item, error) {
	uid, _ := owner(ctx)
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		it, err := s.o.Items.LoadTx(ctx, tx, itemID)
		if err != nil {
			return err
		}
		if err := domain.CheckRevision(rev, it.Revision); err != nil {
			return err
		}
		ev, err := BuildEvent(it, s.o.Build)
		if errors.Is(err, ErrNoTime) {
			return errNoTimeField
		}
		if err != nil {
			return err
		}
		var acct *accountRow
		if in.AccountID != "" {
			if acct, err = s.get(ctx, tx, in.AccountID); err != nil {
				return err
			}
		} else {
			acct, err = scanAccount(tx.QueryRowContext(ctx, `SELECT `+accountCols+` FROM calendar_accounts a WHERE a.user_id = ?
				ORDER BY a.created_at, a.id LIMIT 1`, uid))
			if errors.Is(err, sql.ErrNoRows) {
				return domain.Conflict("connect a calendar account first")
			}
			if err != nil {
				return err
			}
		}
		if acct.Status == StatusNeedsReauth {
			return domain.Conflict("the calendar account %q needs to be reconnected before items can be added to it", acct.DisplayName)
		}
		calID := strings.TrimSpace(in.CalendarID)
		if calID == "" {
			calID = acct.DefaultCalendarID
		}
		if calID == "" {
			return domain.Invalid("calendar_id", "the account has no default calendar; choose one")
		}
		cal, ok := pickCalendar(calID, acct.Calendars)
		if !ok {
			return domain.Invalid("calendar_id", "is not one of the account's calendars; list them with list-calendar-account-calendars")
		}
		cur, err := loadLink(ctx, tx, itemID)
		if err != nil {
			return err
		}
		hash := ev.Hash()
		switch {
		case cur == nil:
			if _, err := tx.ExecContext(ctx, `INSERT INTO calendar_links(item_id, account_id, calendar_id, calendar_name, state, event_hash,
				next_attempt_at, created_by, created_at, updated_at) VALUES (?, ?, ?, ?, 'pending', ?, ?, ?, ?, ?)`,
				itemID, acct.ID, cal.ID, cal.Name, hash, domain.MS(now), uid, domain.MS(now), domain.MS(now)); err != nil {
				return err
			}
		case cur.accountID != acct.ID || cur.calendarID != cal.ID:
			if cur.state == StateDeleting {
				return domain.Conflict("the item's event is still being removed from its previous calendar; try again in a moment")
			}
			return domain.Conflict("the item is already on a calendar; unpromote it first")
		case cur.state == StateSynced && cur.hash == hash:
			return nil // already there
		default:
			// Pending, failed or being removed: write it (again).
			if err := enqueue(ctx, tx, now, itemID, hash); err != nil {
				return err
			}
		}
		if err := domain.Audit(ctx, tx, now, "item.calendar.promote", "item", itemID, map[string]any{"account_id": acct.ID,
			"provider": acct.Provider}); err != nil {
			return err
		}
		return recordItem(ctx, tx, now, itemID)
	})
	if err != nil {
		return nil, err
	}
	return s.o.Items.Get(ctx, itemID)
}

// CanPromote reports whether userID could put itemID on a calendar with one
// tap: their first account (the one Promote uses) is active and has a
// default calendar, the item has a
// due or start time, and it is not on a calendar yet. Telegram uses it to
// offer "Add to calendar"; the tap itself runs Promote as the user.
func (s *Service) CanPromote(ctx context.Context, userID, itemID string) bool {
	var n int
	err := s.DB.R.QueryRowContext(ctx, `SELECT count(*) FROM items i WHERE i.id = ? AND i.trashed_at IS NULL AND (i.due_at IS NOT NULL OR i.start_at IS NOT NULL)
		AND NOT EXISTS (SELECT 1 FROM calendar_links l WHERE l.item_id = i.id)
		AND coalesce((SELECT a.status = 'active' AND a.default_calendar_id <> '' FROM calendar_accounts a WHERE a.user_id = ?
			ORDER BY a.created_at, a.id LIMIT 1), 0)`,
		itemID, userID).Scan(&n)
	return err == nil && n > 0
}

// enqueue queues a write of the item's event.
func enqueue(ctx context.Context, tx *store.Tx, now time.Time, itemID, hash string) error {
	_, err := tx.ExecContext(ctx, `UPDATE calendar_links SET state = 'pending', event_hash = ?, error = '', attempts = 0, next_attempt_at = ?,
		generation = generation + 1, updated_at = ?, revision = revision + 1 WHERE item_id = ?`, hash, domain.MS(now), domain.MS(now), itemID)
	return err
}

// queueDelete queues the removal of the item's event.
func queueDelete(ctx context.Context, tx *store.Tx, now time.Time, itemID string) error {
	_, err := tx.ExecContext(ctx, `UPDATE calendar_links SET state = 'deleting', error = '', attempts = 0, next_attempt_at = ?,
		generation = generation + 1, updated_at = ?, revision = revision + 1 WHERE item_id = ?`, domain.MS(now), domain.MS(now), itemID)
	return err
}

// Unpromote removes an item's event from its calendar (the worker deletes
// it; the item shows state deleting until then).
func (s *Service) Unpromote(ctx context.Context, itemID string, rev int64) (*items.Item, error) {
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		it, err := s.o.Items.LoadTx(ctx, tx, itemID)
		if err != nil {
			return err
		}
		if err := domain.CheckRevision(rev, it.Revision); err != nil {
			return err
		}
		cur, err := loadLink(ctx, tx, itemID)
		if err != nil {
			return err
		}
		if cur == nil {
			return domain.NotFound("calendar event of the item")
		}
		if err := queueDelete(ctx, tx, now, itemID); err != nil {
			return err
		}
		if err := domain.Audit(ctx, tx, now, "item.calendar.unpromote", "item", itemID, map[string]any{"account_id": cur.accountID}); err != nil {
			return err
		}
		return recordItem(ctx, tx, now, itemID)
	})
	if err != nil {
		return nil, err
	}
	return s.o.Items.Get(ctx, itemID)
}

// ---------- items.CalendarHook ----------

// ItemSaved queues an event update when a promoted item changed in a way
// the event shows. An item that lost its times moves the link to error and
// leaves the event alone.
func (s *Service) ItemSaved(ctx context.Context, tx *store.Tx, now time.Time, sv items.Saved) error {
	return s.resync(ctx, tx, now, sv.ItemID, sv.Load)
}

// RemindersChanged re-syncs a promoted item's event after one of its
// reminders was created, changed or deleted through the reminder operations
// (the first offset reminder is the event's alarm). It implements
// reminders.CalendarHook.
func (s *Service) RemindersChanged(ctx context.Context, tx *store.Tx, now time.Time, itemID string) error {
	return s.resync(ctx, tx, now, itemID, func() (*items.Item, error) { return s.o.Items.LoadTx(ctx, tx, itemID) })
}

// resync queues an event write when the event built from the item differs
// from the one last written.
func (s *Service) resync(ctx context.Context, tx *store.Tx, now time.Time, itemID string, load func() (*items.Item, error)) error {
	cur, err := loadLink(ctx, tx, itemID)
	if err != nil || cur == nil || cur.state == StateDeleting {
		return err
	}
	it, err := load()
	if err != nil {
		return err
	}
	sv := items.Saved{ItemID: itemID}
	ev, err := BuildEvent(it, s.o.Build)
	if errors.Is(err, ErrNoTime) {
		if cur.state == StateError && cur.errMsg == MsgNoTime {
			return nil
		}
		_, err = tx.ExecContext(ctx, `UPDATE calendar_links SET state = 'error', error = ?, event_hash = '', attempts = 0, next_attempt_at = NULL,
			generation = generation + 1, updated_at = ?, revision = revision + 1 WHERE item_id = ?`, MsgNoTime, domain.MS(now), sv.ItemID)
		return err
	}
	if err != nil {
		return err
	}
	hash := ev.Hash()
	if hash == cur.hash && cur.state != StateError {
		return nil
	}
	return enqueue(ctx, tx, now, sv.ItemID, hash)
}

// ItemDeleted queues the removal of a deleted item's event. The link
// outlives the item until the worker has deleted the event.
func (s *Service) ItemDeleted(ctx context.Context, tx *store.Tx, now time.Time, itemID string) error {
	cur, err := loadLink(ctx, tx, itemID)
	if err != nil || cur == nil {
		return err
	}
	return queueDelete(ctx, tx, now, itemID)
}

// trashMemo is what a trashed item keeps about its calendar event so that
// restoring the item puts the event back.
type trashMemo struct {
	AccountID    string `json:"account_id"`
	CalendarID   string `json:"calendar_id"`
	CalendarName string `json:"calendar_name"`
	CreatedBy    string `json:"created_by"`
}

// ItemTrashed queues the removal of a trashed item's event (a trashed item
// is on no calendar) and returns the memo ItemRestored needs to put it back.
func (s *Service) ItemTrashed(ctx context.Context, tx *store.Tx, now time.Time, itemID string) (string, error) {
	var m trashMemo
	var state string
	err := tx.QueryRowContext(ctx, `SELECT account_id, calendar_id, calendar_name, created_by, state FROM calendar_links WHERE item_id = ?`, itemID).
		Scan(&m.AccountID, &m.CalendarID, &m.CalendarName, &m.CreatedBy, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if err := queueDelete(ctx, tx, now, itemID); err != nil {
		return "", err
	}
	if state == StateDeleting {
		return "", nil // it was being taken off its calendar already
	}
	b, err := json.Marshal(m)
	return string(b), err
}

// parseTrashMemo reads ItemTrashed's memo; false when there is none.
func parseTrashMemo(memo string) (trashMemo, bool) {
	var m trashMemo
	ok := memo != "" && json.Unmarshal([]byte(memo), &m) == nil && m.AccountID != ""
	return m, ok
}

// ItemRestored puts a restored item's event back on the calendar it was on
// when it was trashed, unless that account is gone.
func (s *Service) ItemRestored(ctx context.Context, tx *store.Tx, now time.Time, sv items.Saved, memo string) error {
	m, ok := parseTrashMemo(memo)
	if !ok {
		return nil
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM calendar_accounts WHERE id = ?`, m.AccountID).Scan(&n); err != nil || n == 0 {
		return err
	}
	it, err := sv.Load()
	if err != nil {
		return err
	}
	ev, err := BuildEvent(it, s.o.Build)
	if errors.Is(err, ErrNoTime) {
		return nil
	}
	if err != nil {
		return err
	}
	cur, err := loadLink(ctx, tx, sv.ItemID)
	switch {
	case err != nil:
		return err
	case cur == nil:
		_, err = tx.ExecContext(ctx, `INSERT INTO calendar_links(item_id, account_id, calendar_id, calendar_name, state, event_hash,
			next_attempt_at, created_by, created_at, updated_at) VALUES (?, ?, ?, ?, 'pending', ?, ?, ?, ?, ?)`,
			sv.ItemID, m.AccountID, m.CalendarID, m.CalendarName, ev.Hash(), domain.MS(now), m.CreatedBy, domain.MS(now), domain.MS(now))
		return err
	case cur.accountID == m.AccountID && cur.calendarID == m.CalendarID:
		// The removal has not run yet: write the event again instead.
		return enqueue(ctx, tx, now, sv.ItemID, ev.Hash())
	}
	return nil
}

// Links returns the calendar state of items (absent when not promoted).
func (s *Service) Links(ctx context.Context, q store.Execer, itemIDs []string) (map[string]*items.ItemCalendar, error) {
	out := map[string]*items.ItemCalendar{}
	for len(itemIDs) > 0 {
		chunk := itemIDs[:min(len(itemIDs), 500)]
		itemIDs = itemIDs[len(chunk):]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := store.Query(ctx, q, func(sc store.Scanner) (*items.ItemCalendar, error) {
			var c items.ItemCalendar
			var id string
			var synced sql.NullInt64
			if err := sc.Scan(&id, &c.AccountID, &c.Provider, &c.CalendarID, &c.CalendarName, &c.State, &c.HTMLURL, &synced, &c.Error); err != nil {
				return nil, err
			}
			c.LastSyncedAt = domain.FromNullMS(synced)
			out[id] = &c
			return &c, nil
		}, `SELECT l.item_id, l.account_id, a.provider, l.calendar_id, l.calendar_name, l.state, l.html_url, l.last_synced_at, l.error
			FROM calendar_links l JOIN calendar_accounts a ON a.id = l.account_id
			WHERE l.item_id IN (?`+strings.Repeat(", ?", len(chunk)-1)+`)`, args...)
		if err != nil {
			return nil, err
		}
		_ = rows
	}
	return out, nil
}
