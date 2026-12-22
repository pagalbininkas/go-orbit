// Package changes records the change feed behind GET /api/v1/watch (go-x
// changefeed), decides who may see a change and wakes live subscribers.
//
// A change row is written in the same transaction as the change it describes.
// After the transaction commits, the writer calls Hub.Notify; the streams then
// read the new rows from the database, filtered by what their user may see.
// Streams also poll, so changes written by another process (the CLI) still
// arrive, only later.
package changes

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/aurimasniekis/go-x/changefeed"
	"github.com/aurimasniekis/go-x/pubsub"

	"github.com/aurimasniekis/go-orbit/internal/store"
)

// Kinds and actions.
const (
	KindItem       = "item"
	KindAttachment = "attachment"
	KindView       = "view"
	// KindViewFolder is a folder of views.
	KindViewFolder = "view_folder"
	KindLabelKey   = "label_key"
	KindPerson     = "person"
	// KindPulseRule is a Pulse inbound rule; KindPulseEvent a new row in
	// the Pulse event log (always created).
	KindPulseRule  = "pulse_rule"
	KindPulseEvent = "pulse_event"
	// Kinds accepted by the feed for other slices (the column checks only
	// the grammar: lowercase letters and _, up to 32 characters).
	KindWebhookDelivery   = "webhook_delivery"
	KindReminder          = "reminder"
	KindNotificationPrefs = "notification_prefs"
	KindTelegramLink      = "telegram_link"
	KindPushSubscription  = "push_subscription"
	KindCalendarAccount   = "calendar_account"

	Created = "created"
	Updated = "updated"
	Deleted = "deleted"
)

// Change is one change to record.
type Change struct {
	Kind   string
	ID     string
	Action string
	// OwnerID and Household decide who is told: everyone when OwnerID is
	// empty or Household is true, otherwise only the owner (and, for items,
	// the users the item mentions).
	OwnerID   string
	Household bool
}

// Record appends a change in the caller's transaction.
func Record(ctx context.Context, tx changefeed.Tx, now time.Time, c Change) error {
	scope := c.OwnerID
	if c.Household {
		scope = ""
	}
	// No bus: the writer wakes the streams once per transaction (Hub.Notify).
	rec := changefeed.NewRecorder(nil, changefeed.WithClock(func() time.Time { return now }))
	_, err := rec.Record(ctx, tx, changefeed.Change{Scope: scope, Type: c.Kind, ID: c.ID, Action: c.Action})
	return err
}

// ManageKinds are the kinds only users with automations.manage receive
// (recorded without an owner).
var ManageKinds = []string{KindWebhookDelivery}

// Viewer is the user a stream belongs to.
type Viewer struct {
	UserID string
	// Manage reports whether the user holds automations.manage now
	// (ManageKinds). It is asked per change, so a role that changes while a
	// stream is open counts at once.
	Manage func(ctx context.Context) (bool, error)
}

// Allowed reports whether v may be told about c. After an error the caller
// must not go on to later changes: the reader would never see this one.
func (v Viewer) Allowed(ctx context.Context, q store.Execer, c changefeed.Change) (bool, error) {
	if slices.Contains(ManageKinds, c.Type) {
		if ok, err := v.Manage(ctx); err != nil || !ok {
			return false, err
		}
	}
	if c.Scope == "" || c.Scope == v.UserID {
		return true, nil
	}
	if c.Type != KindItem {
		return false, nil
	}
	var mentioned bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM item_people WHERE item_id = ? AND user_id = ?)`, c.ID, v.UserID).Scan(&mentioned)
	return mentioned, err
}

// Prune deletes changes older than the cutoff, up to the newest of them by
// sequence. A change stamped in the future (a clock that was set ahead) is
// older in sequence than the ones after it, so it does not keep them. The
// newest change always stays: an empty feed has no position, so a client
// could not tell what it missed.
func Prune(ctx context.Context, q store.Execer, before time.Time) error {
	var last int64
	err := q.QueryRowContext(ctx, `SELECT seq FROM changes WHERE at < ? ORDER BY seq DESC LIMIT 1`, before.UnixMilli()).Scan(&last)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // nothing is older than the cutoff
	}
	if err != nil {
		return err
	}
	newest, err := changefeed.Latest(ctx, q)
	if err != nil {
		return err
	}
	// changefeed.Prune deletes below its argument.
	_, err = changefeed.Prune(ctx, q, min(last+1, newest))
	return err
}

// Hub wakes the live streams after a commit and ends them at shutdown.
type Hub struct {
	bus    *pubsub.Bus[changefeed.Change]
	closed chan struct{}
	once   sync.Once
}

// NewHub returns an open hub.
func NewHub() *Hub {
	return &Hub{bus: pubsub.New[changefeed.Change](), closed: make(chan struct{})}
}

// Bus is what streams listen on (changefeed.Topic).
func (h *Hub) Bus() *pubsub.Bus[changefeed.Change] { return h.bus }

// Notify wakes every stream without blocking.
func (h *Hub) Notify() {
	if h == nil {
		return
	}
	h.bus.Publish(changefeed.Topic, changefeed.Change{})
}

// Done is closed when the hub shuts down; streams end then.
func (h *Hub) Done() <-chan struct{} { return h.closed }

// Close ends every stream (server shutdown).
func (h *Hub) Close() { h.once.Do(func() { close(h.closed) }) }
