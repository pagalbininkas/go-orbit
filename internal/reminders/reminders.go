// Package reminders schedules item reminders and fires them.
//
// A reminder fires at an absolute time (at) or at an offset from its item's
// due_at or start_at. fire_at and next_fire_at are stored and recomputed in
// the transaction that changes the item's times or status, so the ticker only
// has to claim rows whose next_fire_at has passed. Completing or archiving an
// item cancels its pending reminders (next_fire_at becomes NULL; reopening the
// item re-arms those that have not fired); deleting the item deletes them.
//
// FireDue claims due reminders and fans each out in the same transaction: the
// notify outbox (domain.Notifier), the reminder.fired event, the audit entry
// and the change feed. The claim is a conditional update inside one
// immediate write transaction, so two concurrent runs never fire a reminder
// twice, and the notification dedupe key makes a repeated enqueue a no-op.
package reminders

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/changes"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/events"
	"github.com/aurimasniekis/go-orbit/internal/platform/ids"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// Anchors and channels.
const (
	AnchorDue   = "due_at"
	AnchorStart = "start_at"

	ChannelTelegram = "telegram"
	ChannelWebPush  = "web_push"
	ChannelPulse    = "pulse"
)

// Channels lists the reminder channels in canonical order.
var Channels = []string{ChannelTelegram, ChannelWebPush, ChannelPulse}

// MaxPerItem bounds the reminders of one item.
const MaxPerItem = 20

// EvFired is sent when a reminder fires.
var EvFired = events.Register(events.Kind{Entity: "reminder", Action: "fired", Version: 1,
	Trigger: "A reminder's time (or snooze time) is reached while its item is open or in progress.", Example: FiredEvent{}})

// FiredEvent is the payload of reminder.fired. It carries no notes.
type FiredEvent struct {
	ID       string     `json:"id" doc:"Reminder id (rem_…)."`
	ItemID   string     `json:"item_id"`
	OwnerID  string     `json:"owner_id"`
	Title    string     `json:"title" doc:"The item's title."`
	FireAt   time.Time  `json:"fire_at" doc:"The time the reminder was due (its snooze time when snoozed)."`
	DueAt    *time.Time `json:"due_at,omitempty"`
	StartAt  *time.Time `json:"start_at,omitempty"`
	Snoozed  bool       `json:"snoozed"`
	Channels []string   `json:"channels" doc:"The reminder's channels; Pulse consumers should act only when this contains pulse."`
}

// Reminder is one reminder of an item.
type Reminder struct {
	ID           string     `json:"id"`
	ItemID       string     `json:"item_id"`
	At           *time.Time `json:"at" nullable:"true" doc:"Absolute time; null for offset reminders."`
	Offset       string     `json:"offset" doc:"Offset from the anchor, e.g. -15m or -1d2h; empty for absolute reminders."`
	Anchor       string     `json:"anchor" enum:"due_at,start_at," doc:"Item time the offset is relative to; empty for absolute reminders."`
	Channels     []string   `json:"channels" doc:"telegram, web_push and/or pulse."`
	FireAt       *time.Time `json:"fire_at" nullable:"true" doc:"Scheduled time; null when the anchor time is not set."`
	SnoozedUntil *time.Time `json:"snoozed_until" nullable:"true"`
	FiredAt      *time.Time `json:"fired_at" nullable:"true"`
	NextFireAt   *time.Time `json:"next_fire_at" nullable:"true" doc:"When it will fire next; null when nothing is pending."`
	State        string     `json:"state" enum:"scheduled,snoozed,fired,cancelled,unscheduled" doc:"scheduled, snoozed (waiting for its snooze time), fired, cancelled (item done or archived) or unscheduled (the anchor time is not set)."`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
	Revision     int64      `json:"revision"`
}

// ReminderInput defines a reminder in create-item, update-item and create-reminder.
type ReminderInput struct {
	ID       string     `json:"id,omitempty" maxLength:"64" doc:"update-item only: keeps this existing reminder (applying the other fields). Reminders not listed are deleted."`
	At       *time.Time `json:"at,omitempty" doc:"Absolute time. Give either at or offset."`
	Offset   string     `json:"offset,omitempty" maxLength:"32" doc:"Signed offset from the anchor in w, d, h, m units: -15m, -1h30m, -1d. Negative is before."`
	Anchor   string     `json:"anchor,omitempty" enum:"due_at,start_at," doc:"Item time the offset is relative to (default due_at)."`
	Channels []string   `json:"channels,omitempty" maxItems:"3" doc:"Subset of telegram, web_push, pulse (default all)."`
}

// ReminderPatch changes a reminder; give at to make it absolute or offset (and
// anchor) to make it relative.
type ReminderPatch struct {
	At       *time.Time `json:"at,omitempty" doc:"Makes the reminder absolute at this time."`
	Offset   *string    `json:"offset,omitempty" maxLength:"32" doc:"Makes the reminder relative with this offset."`
	Anchor   *string    `json:"anchor,omitempty" enum:"due_at,start_at" doc:"Anchor for the offset."`
	Channels []string   `json:"channels,omitempty" maxItems:"3" doc:"Replaces the channels."`
}

// SnoozeInput is a snooze target: a time or a duration from now.
type SnoozeInput struct {
	Until    *time.Time `json:"until,omitempty" doc:"Fire again at this time."`
	Duration string     `json:"duration,omitempty" maxLength:"32" doc:"Fire again after this long, e.g. 1h, 30m, 1d."`
}

// spec is a validated reminder definition.
type spec struct {
	id       string
	at       *int64
	anchor   string
	offset   *int64
	channels []string
}

func (in ReminderInput) spec(field string, v *domain.Validator) spec {
	sp := spec{id: strings.TrimSpace(in.ID)}
	switch {
	case in.At != nil && in.Offset != "":
		v.Add(field, "give either at or offset, not both")
	case in.At != nil:
		ms := in.At.UnixMilli()
		sp.at = &ms
		if in.Anchor != "" {
			v.Add(field+".anchor", "only applies to offset reminders")
		}
	case in.Offset != "":
		d, err := ParseOffset(in.Offset)
		if err != nil {
			v.Add(field+".offset", "%s", err.Error())
		}
		ms := d.Milliseconds()
		sp.offset = &ms
		sp.anchor = in.Anchor
		if sp.anchor == "" {
			sp.anchor = AnchorDue
		}
		if sp.anchor != AnchorDue && sp.anchor != AnchorStart {
			v.Add(field+".anchor", "must be due_at or start_at")
		}
	default:
		v.Add(field, "needs at (a time) or offset (e.g. -15m)")
	}
	ch, err := normalizeChannels(in.Channels)
	if err != nil {
		v.Add(field+".channels", "%s", err.Error())
	}
	sp.channels = ch
	return sp
}

// ValidateInputs checks reminder definitions given with an item; field names
// the list (reminders).
func ValidateInputs(field string, in []ReminderInput) error {
	var v domain.Validator
	if len(in) > MaxPerItem {
		v.Add(field, "at most %d reminders", MaxPerItem)
	}
	seen := map[string]bool{}
	for i, r := range in {
		f := fmt.Sprintf("%s[%d]", field, i)
		sp := r.spec(f, &v)
		if sp.id != "" {
			if seen[sp.id] {
				v.Add(f+".id", "listed twice")
			}
			seen[sp.id] = true
		}
	}
	return v.Err()
}

// CalendarHook keeps a promoted item's calendar event (its alarm comes from
// the first offset reminder) in step after a reminder operation, inside the
// reminder's transaction.
type CalendarHook interface {
	RemindersChanged(ctx context.Context, tx *store.Tx, now time.Time, itemID string) error
}

// Service manages reminders.
type Service struct {
	domain.Deps
	// Calendar, when set, is told after create, update and delete.
	Calendar CalendarHook
}

// New creates the service.
func New(d domain.Deps) *Service { return &Service{Deps: d} }

const cols = `r.id, r.item_id, r.at, r.anchor, r.offset_ms, r.channels, r.fire_at, r.snoozed_until, r.fired_at, r.next_fire_at,
	r.created_at, r.updated_at, r.revision, i.status`

type row struct {
	Reminder
	at, offset, fireAt, snoozed, fired, next *int64
	anchor                                   string
	status                                   string
}

func ptr(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	x := v.Int64
	return &x
}

func tptr(v *int64) *time.Time {
	if v == nil {
		return nil
	}
	t := domain.FromMS(*v)
	return &t
}

func scanRow(sc store.Scanner) (row, error) {
	var r row
	var at, off, fire, snooze, fired, next sql.NullInt64
	var anchor sql.NullString
	var channels string
	var created, updated int64
	if err := sc.Scan(&r.ID, &r.ItemID, &at, &anchor, &off, &channels, &fire, &snooze, &fired, &next, &created, &updated, &r.Revision, &r.status); err != nil {
		return r, err
	}
	r.at, r.offset, r.fireAt, r.snoozed, r.fired, r.next = ptr(at), ptr(off), ptr(fire), ptr(snooze), ptr(fired), ptr(next)
	r.anchor = anchor.String
	r.Channels = []string{}
	_ = json.Unmarshal([]byte(channels), &r.Channels)
	r.fill()
	r.CreatedAt, r.UpdatedAt = domain.FromMS(created), domain.FromMS(updated)
	return r, nil
}

// fill derives the API fields from the stored columns.
func (r *row) fill() {
	r.At, r.Anchor, r.Offset = tptr(r.at), r.anchor, ""
	if r.offset != nil {
		r.Offset = FormatOffset(time.Duration(*r.offset) * time.Millisecond)
	}
	r.FireAt, r.SnoozedUntil, r.FiredAt, r.NextFireAt = tptr(r.fireAt), tptr(r.snoozed), tptr(r.fired), tptr(r.next)
	switch {
	case r.fired != nil:
		r.State = "fired"
	case !active(r.status):
		r.State = "cancelled"
	case r.snoozed != nil:
		r.State = "snoozed"
	case r.fireAt == nil:
		r.State = "unscheduled"
	default:
		r.State = "scheduled"
	}
}

func listRows(ctx context.Context, q store.Execer, where string, args ...any) ([]row, error) {
	return store.Query(ctx, q, scanRow, `SELECT `+cols+` FROM reminders r JOIN items i ON i.id = r.item_id WHERE `+where+
		` ORDER BY r.created_at, r.id`, args...)
}

// ForItems loads the reminders of many items (the caller already checked
// that the items are visible).
func ForItems(ctx context.Context, q store.Execer, itemIDs []string) (map[string][]Reminder, error) {
	out := map[string][]Reminder{}
	if len(itemIDs) == 0 {
		return out, nil
	}
	args := make([]any, len(itemIDs))
	for i, id := range itemIDs {
		args[i] = id
	}
	rows, err := listRows(ctx, q, `r.item_id IN (`+store.Placeholders(len(args))+`)`, args...)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.ItemID] = append(out[r.ItemID], r.Reminder)
	}
	return out, nil
}

// ---------- writes inside the item's transaction ----------

func jsonText(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func nullMS(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

// recordReminder appends a reminder row change to the change feed (the
// item's owner, or everyone for household items).
func recordReminder(ctx context.Context, tx *store.Tx, now time.Time, id, action string, it ItemTimes) error {
	return changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindReminder, ID: id, Action: action, OwnerID: it.OwnerID,
		Household: it.Visibility == "household"})
}

func insertTx(ctx context.Context, tx *store.Tx, now time.Time, it ItemTimes, sp spec) (string, error) {
	id := ids.NewAt(ids.Reminder, now)
	fire := scheduleAt(sp.at, sp.anchor, sp.offset, it)
	next := nextFire(fire, nil, nil, it.Status)
	if _, err := tx.ExecContext(ctx, `INSERT INTO reminders(id, item_id, at, anchor, offset_ms, channels, fire_at, next_fire_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, it.ID, nullMS(sp.at), domain.NullString(sp.anchor), nullMS(sp.offset), jsonText(sp.channels),
		nullMS(fire), nullMS(next), domain.MS(now), domain.MS(now)); err != nil {
		return "", err
	}
	return id, recordReminder(ctx, tx, now, id, changes.Created, it)
}

// redefineTx applies a new definition to an existing reminder and
// reschedules it.
func redefineTx(ctx context.Context, tx *store.Tx, now time.Time, it ItemTimes, cur row, sp spec) error {
	cur.at, cur.anchor, cur.offset = sp.at, sp.anchor, sp.offset
	return writeSchedule(ctx, tx, now, it, cur, sp.channels, true)
}

// writeSchedule recomputes fire_at and next_fire_at for r against the item.
// When fire_at moves, a snooze is dropped and a fired reminder is re-armed if
// its new time is still ahead. The row is written only when something
// changed (force writes the definition too).
func writeSchedule(ctx context.Context, tx *store.Tx, now time.Time, it ItemTimes, r row, channels []string, force bool) error {
	fire := scheduleAt(r.at, r.anchor, r.offset, it)
	snoozed, fired := r.snoozed, r.fired
	if !eqPtr(fire, r.fireAt) {
		snoozed = nil
		if fire != nil && *fire > domain.MS(now) {
			fired = nil
		}
	}
	next := nextFire(fire, snoozed, fired, it.Status)
	if !force && eqPtr(fire, r.fireAt) && eqPtr(snoozed, r.snoozed) && eqPtr(fired, r.fired) && eqPtr(next, r.next) {
		return nil
	}
	if channels == nil {
		channels = r.Channels
	}
	_, err := tx.ExecContext(ctx, `UPDATE reminders SET at = ?, anchor = ?, offset_ms = ?, channels = ?, fire_at = ?, snoozed_until = ?, fired_at = ?,
		next_fire_at = ?, updated_at = ?, revision = revision + 1 WHERE id = ?`, nullMS(r.at), domain.NullString(r.anchor), nullMS(r.offset),
		jsonText(channels), nullMS(fire), nullMS(snoozed), nullMS(fired), nullMS(next), domain.MS(now), r.ID)
	if err != nil {
		return err
	}
	return recordReminder(ctx, tx, now, r.ID, changes.Updated, it)
}

// ReplaceTx makes the item's reminders match in: listed ids are kept and
// redefined, entries without id are added, and the rest are deleted. The
// caller validated in with ValidateInputs.
func ReplaceTx(ctx context.Context, tx *store.Tx, now time.Time, it ItemTimes, in []ReminderInput) error {
	cur, err := listRows(ctx, tx, `r.item_id = ?`, it.ID)
	if err != nil {
		return err
	}
	byID := map[string]row{}
	for _, r := range cur {
		r.status = it.Status
		byID[r.ID] = r
	}
	var v domain.Validator
	keep := map[string]bool{}
	for i, x := range in {
		sp := x.spec(fmt.Sprintf("reminders[%d]", i), &v)
		if sp.id == "" {
			continue
		}
		r, ok := byID[sp.id]
		if !ok {
			v.Add(fmt.Sprintf("reminders[%d].id", i), "is not a reminder of this item")
			continue
		}
		keep[sp.id] = true
		if err := redefineTx(ctx, tx, now, it, r, sp); err != nil {
			return err
		}
	}
	if err := v.Err(); err != nil {
		return err
	}
	for _, r := range cur {
		if !keep[r.ID] {
			if _, err := tx.ExecContext(ctx, `DELETE FROM reminders WHERE id = ?`, r.ID); err != nil {
				return err
			}
			if err := recordReminder(ctx, tx, now, r.ID, changes.Deleted, it); err != nil {
				return err
			}
		}
	}
	for i, x := range in {
		if strings.TrimSpace(x.ID) != "" {
			continue
		}
		var dv domain.Validator
		if _, err := insertTx(ctx, tx, now, it, x.spec(fmt.Sprintf("reminders[%d]", i), &dv)); err != nil {
			return err
		}
	}
	return nil
}

// RecomputeTx reschedules the item's reminders after its times or status
// changed.
func RecomputeTx(ctx context.Context, tx *store.Tx, now time.Time, it ItemTimes) error {
	cur, err := listRows(ctx, tx, `r.item_id = ?`, it.ID)
	if err != nil {
		return err
	}
	for _, r := range cur {
		if err := writeSchedule(ctx, tx, now, it, r, nil, false); err != nil {
			return err
		}
	}
	return nil
}

// SkipPassedTx marks the item's reminders whose time has passed as fired,
// without a notification. Restoring an item from the trash calls it: what
// came due while the item was in the trash does not fire late.
func SkipPassedTx(ctx context.Context, tx *store.Tx, now time.Time, itemID string) error {
	_, err := tx.ExecContext(ctx, `UPDATE reminders SET fired_at = next_fire_at, next_fire_at = NULL, updated_at = ?, revision = revision + 1
		WHERE item_id = ? AND next_fire_at IS NOT NULL AND next_fire_at <= ?`, domain.MS(now), itemID, domain.MS(now))
	return err
}

// ---------- reminder operations ----------

func (s *Service) loadItem(ctx context.Context, q store.Execer, itemID string) (ItemTimes, error) {
	vis, args := domain.VisibleItems(ctx, "i")
	var it ItemTimes
	var due, start sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT i.id, i.owner_id, i.title, i.status, i.visibility, i.all_day, i.due_at, i.start_at FROM items i
		WHERE i.id = ? AND `+vis, append([]any{itemID}, args...)...).Scan(&it.ID, &it.OwnerID, &it.Title, &it.Status, &it.Visibility, &it.AllDay, &due, &start)
	if errors.Is(err, sql.ErrNoRows) {
		return it, domain.NotFound("item")
	}
	it.DueAt, it.StartAt = domain.FromNullMS(due), domain.FromNullMS(start)
	return it, err
}

// loadReminder returns a reminder whose item the caller can see.
func (s *Service) loadReminder(ctx context.Context, q store.Execer, id string) (row, ItemTimes, error) {
	var itemID string
	err := q.QueryRowContext(ctx, `SELECT item_id FROM reminders WHERE id = ?`, id).Scan(&itemID)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, ItemTimes{}, domain.NotFound("reminder")
	}
	if err != nil {
		return row{}, ItemTimes{}, err
	}
	it, err := s.loadItem(ctx, q, itemID)
	if err != nil {
		var nf domain.NotFoundError
		if errors.As(err, &nf) {
			return row{}, it, domain.NotFound("reminder")
		}
		return row{}, it, err
	}
	rows, err := listRows(ctx, q, `r.id = ?`, id)
	if err != nil {
		return row{}, it, err
	}
	if len(rows) == 0 {
		return row{}, it, domain.NotFound("reminder")
	}
	return rows[0], it, nil
}

// touch records the audit entry and the item change for a reminder write
// (the reminder's own change row is written where the row changes).
func touch(ctx context.Context, tx *store.Tx, now time.Time, action, id string, it ItemTimes, details map[string]any) error {
	if details == nil {
		details = map[string]any{}
	}
	details["item_id"] = it.ID
	if err := domain.Audit(ctx, tx, now, action, "reminder", id, details); err != nil {
		return err
	}
	return changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindItem, ID: it.ID, Action: changes.Updated, OwnerID: it.OwnerID,
		Household: it.Visibility == "household"})
}

// List returns the reminders of a visible item.
func (s *Service) List(ctx context.Context, itemID string) ([]Reminder, error) {
	if _, err := s.loadItem(ctx, s.DB.R, itemID); err != nil {
		return nil, err
	}
	m, err := ForItems(ctx, s.DB.R, []string{itemID})
	if err != nil {
		return nil, err
	}
	if m[itemID] == nil {
		return []Reminder{}, nil
	}
	return m[itemID], nil
}

// Get returns one reminder.
func (s *Service) Get(ctx context.Context, id string) (*Reminder, error) {
	r, _, err := s.loadReminder(ctx, s.DB.R, id)
	if err != nil {
		return nil, err
	}
	return &r.Reminder, nil
}

// Create adds a reminder to a visible item.
func (s *Service) Create(ctx context.Context, itemID string, in ReminderInput) (*Reminder, error) {
	in.ID = ""
	var v domain.Validator
	sp := in.spec("body", &v)
	if err := v.Err(); err != nil {
		return nil, err
	}
	var id string
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		it, err := s.loadItem(ctx, tx, itemID)
		if err != nil {
			return err
		}
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM reminders WHERE item_id = ?`, itemID).Scan(&n); err != nil {
			return err
		}
		if n >= MaxPerItem {
			return domain.Conflict("an item can have at most %d reminders", MaxPerItem)
		}
		if id, err = insertTx(ctx, tx, now, it, sp); err != nil {
			return err
		}
		if err := touch(ctx, tx, now, "reminder.create", id, it, nil); err != nil {
			return err
		}
		return s.calendarTx(ctx, tx, now, it.ID)
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// Update changes a reminder's definition or channels.
func (s *Service) Update(ctx context.Context, id string, rev int64, in ReminderPatch) (*Reminder, error) {
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		cur, it, err := s.loadReminder(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := domain.CheckRevision(rev, cur.Revision); err != nil {
			return err
		}
		next := ReminderInput{Channels: cur.Channels}
		switch {
		case in.At != nil && in.Offset != nil:
			return domain.Invalid("body", "give either at or offset, not both")
		case in.At != nil:
			next.At = in.At
			if in.Anchor != nil {
				return domain.Invalid("anchor", "only applies to offset reminders")
			}
		case in.Offset != nil:
			next.Offset = *in.Offset
			next.Anchor = cur.anchor
			if in.Anchor != nil {
				next.Anchor = *in.Anchor
			}
		case cur.at != nil:
			next.At = tptr(cur.at)
			if in.Anchor != nil {
				return domain.Invalid("anchor", "only applies to offset reminders; send offset too")
			}
		default:
			next.Offset = FormatOffset(time.Duration(*cur.offset) * time.Millisecond)
			next.Anchor = cur.anchor
			if in.Anchor != nil {
				next.Anchor = *in.Anchor
			}
		}
		if in.Channels != nil {
			next.Channels = in.Channels
		}
		var v domain.Validator
		sp := next.spec("body", &v)
		if err := v.Err(); err != nil {
			return err
		}
		if err := redefineTx(ctx, tx, now, it, cur, sp); err != nil {
			return err
		}
		if err := touch(ctx, tx, now, "reminder.update", id, it, nil); err != nil {
			return err
		}
		return s.calendarTx(ctx, tx, now, it.ID)
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// Delete removes a reminder.
func (s *Service) Delete(ctx context.Context, id string, rev int64) error {
	return s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		cur, it, err := s.loadReminder(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := domain.CheckRevision(rev, cur.Revision); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM reminders WHERE id = ?`, id); err != nil {
			return err
		}
		if err := recordReminder(ctx, tx, now, id, changes.Deleted, it); err != nil {
			return err
		}
		if err := touch(ctx, tx, now, "reminder.delete", id, it, nil); err != nil {
			return err
		}
		return s.calendarTx(ctx, tx, now, it.ID)
	})
}

// calendarTx re-syncs the item's calendar event (its alarm) after a
// reminder operation.
func (s *Service) calendarTx(ctx context.Context, tx *store.Tx, now time.Time, itemID string) error {
	if s.Calendar == nil {
		return nil
	}
	return s.Calendar.RemindersChanged(ctx, tx, now, itemID)
}

// SnoozeUntil resolves a snooze input against now.
func SnoozeUntil(now time.Time, in SnoozeInput) (time.Time, error) {
	switch {
	case in.Until != nil && in.Duration != "":
		return time.Time{}, domain.Invalid("body", "give either until or duration, not both")
	case in.Until != nil:
		u := in.Until.UTC()
		if !u.After(now) {
			return time.Time{}, domain.Invalid("until", "must be in the future")
		}
		if u.Sub(now) > MaxOffset {
			return time.Time{}, domain.Invalid("until", "must be within 366 days")
		}
		return u, nil
	case in.Duration != "":
		d, err := ParseOffset(in.Duration)
		if err != nil {
			return time.Time{}, domain.Invalid("duration", "%s", err.Error())
		}
		if d < time.Minute {
			return time.Time{}, domain.Invalid("duration", "must be at least 1m")
		}
		return now.Add(d).UTC(), nil
	}
	return time.Time{}, domain.Invalid("body", "needs until (a time) or duration (e.g. 1h)")
}

var errItemClosed = domain.Conflict("the item is done or archived; reopen it before snoozing")

func (s *Service) snoozeTx(ctx context.Context, tx *store.Tx, now time.Time, cur row, it ItemTimes, until time.Time) error {
	u := domain.MS(until)
	if _, err := tx.ExecContext(ctx, `UPDATE reminders SET snoozed_until = ?, fired_at = NULL, next_fire_at = ?, updated_at = ?, revision = revision + 1
		WHERE id = ?`, u, u, domain.MS(now), cur.ID); err != nil {
		return err
	}
	if err := recordReminder(ctx, tx, now, cur.ID, changes.Updated, it); err != nil {
		return err
	}
	return touch(ctx, tx, now, "reminder.snooze", cur.ID, it, map[string]any{"until": until.Format(time.RFC3339)})
}

// Snooze makes a reminder fire again later (also after it fired).
func (s *Service) Snooze(ctx context.Context, id string, rev int64, in SnoozeInput) (*Reminder, error) {
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		until, err := SnoozeUntil(now, in)
		if err != nil {
			return err
		}
		cur, it, err := s.loadReminder(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := domain.CheckRevision(rev, cur.Revision); err != nil {
			return err
		}
		if !active(it.Status) {
			return errItemClosed
		}
		return s.snoozeTx(ctx, tx, now, cur, it, until)
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// SnoozeItem reminds about an item again later: it snoozes the reminder that
// fired most recently, or adds a one-off reminder at that time when none has
// fired (e.g. snoozing a mention).
func (s *Service) SnoozeItem(ctx context.Context, itemID string, in SnoozeInput) (*Reminder, error) {
	var id string
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		until, err := SnoozeUntil(now, in)
		if err != nil {
			return err
		}
		it, err := s.loadItem(ctx, tx, itemID)
		if err != nil {
			return err
		}
		if !active(it.Status) {
			return errItemClosed
		}
		rows, err := listRows(ctx, tx, `r.item_id = ? AND r.fired_at IS NOT NULL`, itemID)
		if err != nil {
			return err
		}
		if len(rows) > 0 {
			slices.SortFunc(rows, func(a, b row) int { return cmp.Compare(*b.fired, *a.fired) })
			id = rows[0].ID
			return s.snoozeTx(ctx, tx, now, rows[0], it, until)
		}
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM reminders WHERE item_id = ?`, itemID).Scan(&n); err != nil {
			return err
		}
		if n >= MaxPerItem {
			return domain.Conflict("an item can have at most %d reminders", MaxPerItem)
		}
		u := domain.MS(until)
		if id, err = insertTx(ctx, tx, now, it, spec{at: &u, channels: slices.Clone(Channels)}); err != nil {
			return err
		}
		return touch(ctx, tx, now, "reminder.snooze", id, it, map[string]any{"until": until.Format(time.RFC3339), "created": true})
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}
