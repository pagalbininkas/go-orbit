package reminders

import (
	"context"
	"database/sql"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/changes"

	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// fireBatch bounds the reminders claimed in one transaction.
const fireBatch = 100

type due struct {
	row
	it ItemTimes
}

// FireDue fires every reminder whose time has passed and returns how many
// fired. Run it as the system principal.
func (s *Service) FireDue(ctx context.Context) (int, error) {
	total := 0
	for {
		n, err := s.fireBatch(ctx)
		total += n
		if err != nil || n < fireBatch {
			return total, err
		}
		if ctx.Err() != nil {
			return total, ctx.Err()
		}
	}
}

func (s *Service) fireBatch(ctx context.Context) (int, error) {
	fired := 0
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		fired = 0
		list, err := dueRows(ctx, tx, domain.MS(now))
		if err != nil {
			return err
		}
		for _, d := range list {
			// The conditional update is the claim: a row another run already
			// fired no longer matches.
			res, err := tx.ExecContext(ctx, `UPDATE reminders SET fired_at = ?, next_fire_at = NULL, updated_at = ?, revision = revision + 1
				WHERE id = ? AND next_fire_at IS NOT NULL AND next_fire_at <= ?`, domain.MS(now), domain.MS(now), d.ID, domain.MS(now))
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n != 1 {
				continue
			}
			if err := s.fanOut(ctx, tx, now, d); err != nil {
				return err
			}
			fired++
		}
		return nil
	})
	return fired, err
}

func dueRows(ctx context.Context, tx *store.Tx, now int64) ([]due, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+cols+`, i.owner_id, i.title, i.visibility, i.all_day, i.due_at, i.start_at
		FROM reminders r JOIN items i ON i.id = r.item_id
		WHERE r.next_fire_at IS NOT NULL AND r.next_fire_at <= ? AND i.trashed_at IS NULL ORDER BY r.next_fire_at, r.id LIMIT ?`, now, fireBatch)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []due
	for rows.Next() {
		var d due
		var dueAt, startAt sql.NullInt64
		extra := []any{&d.it.OwnerID, &d.it.Title, &d.it.Visibility, &d.it.AllDay, &dueAt, &startAt}
		r, err := scanRow(scannerWith{rows, extra})
		if err != nil {
			return nil, err
		}
		d.row = r
		d.it.ID, d.it.Status = r.ItemID, r.status
		d.it.DueAt, d.it.StartAt = domain.FromNullMS(dueAt), domain.FromNullMS(startAt)
		out = append(out, d)
	}
	return out, rows.Err()
}

// scannerWith appends extra destinations to every Scan.
type scannerWith struct {
	sc    interface{ Scan(...any) error }
	extra []any
}

func (s scannerWith) Scan(dest ...any) error { return s.sc.Scan(append(dest, s.extra...)...) }

// fanOut enqueues the notifications, appends the event, audits and records
// the change for one claimed reminder.
func (s *Service) fanOut(ctx context.Context, tx *store.Tx, now time.Time, d due) error {
	at := domain.FromMS(*d.next)
	var notify []string
	for _, c := range d.Channels {
		if c == ChannelTelegram || c == ChannelWebPush {
			notify = append(notify, c)
		}
	}
	if len(notify) > 0 && s.Notifier != nil {
		m := domain.Notification{Kind: "reminder", Title: d.it.Title, Body: s.describe(d.it), ItemID: d.it.ID, ReminderID: d.ID,
			Actions:   []string{domain.ActionDone, domain.ActionSnooze1h, domain.ActionTomorrow},
			DedupeKey: "reminder:" + d.ID + ":" + at.Format("20060102T150405.000"), Channels: notify}
		if err := s.Notifier.Notify(ctx, tx, d.it.OwnerID, m); err != nil {
			return err
		}
	}
	ev := FiredEvent{ID: d.ID, ItemID: d.it.ID, OwnerID: d.it.OwnerID, Title: d.it.Title, FireAt: at, DueAt: d.it.DueAt, StartAt: d.it.StartAt,
		Snoozed: d.snoozed != nil, Channels: d.Channels}
	if err := s.Events.Append(ctx, tx, now, EvFired, d.ID, ev); err != nil {
		return err
	}
	if err := recordReminder(ctx, tx, now, d.ID, changes.Updated, d.it); err != nil {
		return err
	}
	return touch(ctx, tx, now, "reminder.fire", d.ID, d.it, map[string]any{"channels": d.Channels})
}

// describe is the notification body: when the item is due or starts.
func (s *Service) describe(it ItemTimes) string {
	loc := s.Loc
	if loc == nil {
		loc = time.UTC
	}
	f := func(t time.Time) string {
		if it.AllDay {
			return t.In(loc).Format("Mon 2 Jan")
		}
		return t.In(loc).Format("Mon 2 Jan 15:04")
	}
	switch {
	case it.DueAt != nil:
		return "Due " + f(*it.DueAt)
	case it.StartAt != nil:
		return "Starts " + f(*it.StartAt)
	}
	return "Reminder"
}
