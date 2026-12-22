// Package domain holds error types and small helpers shared by the feature
// services, so the API and MCP map them identically.
package domain

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/audit"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/changes"
	"github.com/aurimasniekis/go-orbit/internal/events"
	"github.com/aurimasniekis/go-orbit/internal/store"
	"github.com/aurimasniekis/go-x/clock"
)

// NotFoundError names the missing object kind.
type NotFoundError struct{ Kind string }

func (e NotFoundError) Error() string { return e.Kind + " not found" }

// NotFound returns a NotFoundError.
func NotFound(kind string) error { return NotFoundError{Kind: kind} }

// FieldError is one invalid input field.
type FieldError struct{ Field, Message string }

// ValidationError lists invalid fields.
type ValidationError struct{ Fields []FieldError }

func (e ValidationError) Error() string {
	parts := make([]string, len(e.Fields))
	for i, f := range e.Fields {
		parts[i] = f.Field + ": " + f.Message
	}
	return strings.Join(parts, "; ")
}

// Invalid returns a single-field validation error.
func Invalid(field, format string, a ...any) error {
	return ValidationError{Fields: []FieldError{{Field: field, Message: fmt.Sprintf(format, a...)}}}
}

// Validator collects field errors.
type Validator struct{ fields []FieldError }

// Add records a problem.
func (v *Validator) Add(field, format string, a ...any) {
	v.fields = append(v.fields, FieldError{Field: field, Message: fmt.Sprintf(format, a...)})
}

// Err returns the collected errors, or nil.
func (v *Validator) Err() error {
	if len(v.fields) == 0 {
		return nil
	}
	return ValidationError{Fields: v.fields}
}

// ConflictError explains a state conflict (e.g. delete of an object in use).
type ConflictError struct{ Message string }

func (e ConflictError) Error() string { return e.Message }

// Conflict returns a ConflictError.
func Conflict(format string, a ...any) error {
	return ConflictError{Message: fmt.Sprintf(format, a...)}
}

// ErrRevisionMismatch means an If-Match revision is stale.
var ErrRevisionMismatch = errors.New("the object was modified since it was read; reload it and try again")

// CheckRevision compares an expected revision (0 = any) with the current one.
func CheckRevision(want, have int64) error {
	if want != 0 && want != have {
		return ErrRevisionMismatch
	}
	return nil
}

// Deps are shared by every feature service.
type Deps struct {
	DB     *store.DB
	Clock  clock.Clock
	Events *events.Recorder
	// Changes is told after each committed write so live streams wake up.
	Changes *changes.Hub
	// Loc is the configured timezone (today() in filters, reminders).
	Loc *time.Location
	// Notifier enqueues user notifications in the caller's transaction (nil
	// only while the OpenAPI document is generated).
	Notifier Notifier
}

// Notification actions offered as buttons (Telegram) and notification actions
// (web push).
const (
	ActionDone     = "done"
	ActionSnooze1h = "snooze_1h"
	ActionTomorrow = "tomorrow"
	// ActionCalendar puts the item on the user's calendar. It is never stored
	// with a notification: Telegram offers it on reminder messages when the
	// user has an active calendar account and the item has a time.
	ActionCalendar = "calendar"
)

// Notification is one message for a user, fanned out to their enabled
// channels (linked Telegram chats, web push subscriptions).
type Notification struct {
	// Kind classifies the message: reminder, mention, test, …
	Kind  string
	Title string
	Body  string
	// ItemID is the item the message is about (optional).
	ItemID string
	// ReminderID is set for reminder notifications (Snooze acts on it).
	ReminderID string
	// Actions are offered with the message: ActionDone, ActionSnooze1h,
	// ActionTomorrow (they need ItemID).
	Actions []string
	// DedupeKey makes enqueueing idempotent: a second Notify with the same key
	// adds nothing.
	DedupeKey string
	// Channels limits the channels (telegram, web_push); empty means every
	// channel the user has switched on.
	Channels []string
}

// Notifier enqueues a notification in the caller's transaction; delivery
// happens after commit through the notify outbox.
type Notifier interface {
	Notify(ctx context.Context, tx *store.Tx, userID string, m Notification) error
}

// Tx runs fn in a write transaction with the current time, then wakes the
// change feed's subscribers once the transaction has committed.
func (d Deps) Tx(ctx context.Context, fn func(tx *store.Tx, now time.Time) error) error {
	now := d.Clock.Now()
	if err := d.DB.Tx(ctx, func(tx *store.Tx) error { return fn(tx, now) }); err != nil {
		return err
	}
	d.Changes.Notify()
	return nil
}

// Audit records an audit entry in tx.
func Audit(ctx context.Context, tx *store.Tx, now time.Time, action, kind, id string, details map[string]any) error {
	return audit.Record(ctx, tx, now, audit.Entry{Action: action, TargetKind: kind, TargetID: id, Details: details})
}

// IsUnique reports a UNIQUE constraint violation.
func IsUnique(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// IsForeignKey reports a FOREIGN KEY constraint violation.
func IsForeignKey(err error) bool {
	return err != nil && strings.Contains(err.Error(), "FOREIGN KEY constraint failed")
}

// Colors are the semantic token names objects may use (label values). They
// map to design tokens in the UI, never raw colors.
var Colors = []string{"neutral", "primary", "time", "location", "urgent", "mcp"}

// ValidColor reports whether c is a token name.
func ValidColor(c string) bool {
	for _, x := range Colors {
		if x == c {
			return true
		}
	}
	return false
}

// MS converts a time to unix milliseconds.
func MS(t time.Time) int64 { return t.UnixMilli() }

// FromMS converts unix milliseconds to UTC time.
func FromMS(v int64) time.Time { return time.UnixMilli(v).UTC() }

// FromNullMS converts a nullable unix-milliseconds value.
func FromNullMS(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := FromMS(v.Int64)
	return &t
}

// NullString returns nil for "", for nullable TEXT columns.
func NullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// Viewer returns the user whose visibility rules apply to the caller, and
// all=true for the system principal (background work and the CLI), which sees
// everything.
func Viewer(ctx context.Context) (userID string, all bool) {
	p := auth.FromContext(ctx)
	if p.Kind == auth.KindSystem {
		return p.UserID, true
	}
	return p.UserID, false
}

// VisibleItems returns a predicate over items aliased alias that keeps the
// items the caller may see: their own, everything shared with the household,
// and items that mention them (item_people). Items in the trash are never
// visible, not even to the system principal: only the trash operations and
// get-item (ReadableItems) reach them.
func VisibleItems(ctx context.Context, alias string) (string, []any) {
	uid, all := Viewer(ctx)
	live := NotTrashed(alias)
	if all {
		return live, nil
	}
	return "(" + live + " AND (" + alias + ".owner_id = ? OR " + alias + ".visibility = 'household' OR " + MentionedSQL(alias+".id") + "))",
		[]any{uid, uid}
}

// ReadableItems is VisibleItems plus the items in the trash that the caller
// owns or moved there themselves (get-item shows them with trashed_at so
// they can be restored). The system principal reads every item.
func ReadableItems(ctx context.Context, alias string) (string, []any) {
	uid, all := Viewer(ctx)
	if all {
		return "1", nil
	}
	vis, args := VisibleItems(ctx, alias)
	return "(" + vis + " OR (" + alias + ".trashed_at IS NOT NULL AND (" + alias + ".owner_id = ? OR " + alias + ".trashed_by = ?)))", append(args, uid, uid)
}

// NotTrashed is a predicate that keeps the items aliased alias that are not
// in the trash.
func NotTrashed(alias string) string { return alias + ".trashed_at IS NULL" }

// MentionedSQL is a predicate, with one user id parameter, that is true when
// the item whose id is the SQL expression itemID mentions that user.
func MentionedSQL(itemID string) string {
	return "EXISTS (SELECT 1 FROM item_people ip WHERE ip.item_id = " + itemID + " AND ip.user_id = ?)"
}
