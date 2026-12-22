// Package notify is the notification outbox: durable per-recipient,
// per-channel, per-target deliveries with retries, backoff, a dead state and
// idempotent enqueueing.
//
// Notify (domain.Notifier) runs inside the caller's transaction and only
// writes rows: one per enabled channel and target (each linked Telegram chat,
// each web push subscription). Deliver claims due rows with a lease, sends
// them through the channel's Sender outside any transaction and records the
// outcome. Delivery is at least once: a crash between sending and recording
// re-sends after the lease expires.
package notify

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/aurimasniekis/go-orbit/internal/api"
	"github.com/aurimasniekis/go-orbit/internal/changes"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/platform/ids"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// Channels.
const (
	ChannelTelegram = "telegram"
	ChannelWebPush  = "web_push"
)

// Channels lists the notification channels.
var Channels = []string{ChannelTelegram, ChannelWebPush}

// Delivery is one claimed notification row handed to a Sender.
type Delivery struct {
	ID         string
	UserID     string
	Channel    string
	TargetID   string
	Kind       string
	Title      string
	Body       string
	ItemID     string
	ReminderID string
	Actions    []string
	Attempts   int

	claimID     string // the claim the row is leased under (see deliver.go)
	maxAttempts int
}

// Sender delivers one notification on one channel. It returns an external
// reference (e.g. chat:message) on success, a *PermanentError when retrying
// is pointless, a *RetryError to retry at a given time, or any other error to
// retry with backoff. Error texts are stored and must not contain secrets.
type Sender interface {
	Send(ctx context.Context, d Delivery) (ref string, err error)
}

// PermanentError ends a delivery (dead).
type PermanentError struct{ Reason string }

func (e *PermanentError) Error() string { return e.Reason }

// RetryError asks for a retry after a delay (e.g. Retry-After).
type RetryError struct {
	Reason string
	After  time.Duration
}

func (e *RetryError) Error() string { return e.Reason }

// Options tune delivery.
type Options struct {
	MaxAttempts int
	// Retention is how long sent and dead rows are kept.
	Retention time.Duration
	Log       *slog.Logger
}

// Service is the notifier, the delivery worker and the preference store.
type Service struct {
	domain.Deps
	o Options

	mu      sync.RWMutex
	senders map[string]Sender
	actions Actions

	// draining serialises Deliver: the reminder job and the delivery job
	// share one drainer.
	draining sync.Mutex
}

// New creates the service.
func New(d domain.Deps, o Options) *Service {
	if o.MaxAttempts < 1 {
		o.MaxAttempts = 8
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	return &Service{Deps: d, o: o, senders: map[string]Sender{}}
}

// SetSender enables a channel. Without a sender no rows are enqueued for it.
func (s *Service) SetSender(channel string, snd Sender) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.senders[channel] = snd
}

func (s *Service) sender(channel string) Sender {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.senders[channel]
}

// Configured reports whether a channel has a sender.
func (s *Service) Configured(channel string) bool { return s.sender(channel) != nil }

var _ domain.Notifier = (*Service)(nil)

func clip(s string, n int) string {
	s = strings.ToValidUTF8(s, "")
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}

func jsonText(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// targets returns the ids of the user's targets on a channel.
func targets(ctx context.Context, tx store.Execer, userID, channel string) ([]string, error) {
	q := `SELECT id FROM telegram_links WHERE user_id = ? ORDER BY created_at, id`
	if channel == ChannelWebPush {
		q = `SELECT id FROM push_subscriptions WHERE user_id = ? ORDER BY created_at, id`
	}
	return store.Query(ctx, tx, func(sc store.Scanner) (string, error) {
		var id string
		return id, sc.Scan(&id)
	}, q, userID)
}

// Notify implements domain.Notifier: it enqueues one row per enabled channel
// and target of userID in tx. Users with no enabled channel get nothing.
func (s *Service) Notify(ctx context.Context, tx *store.Tx, userID string, m domain.Notification) error {
	_, err := s.enqueue(ctx, tx, userID, m, false)
	return err
}

// SendNow enqueues a notification in its own transaction, ignoring the
// user's channel switches, and delivers it at once (test notifications).
func (s *Service) SendNow(ctx context.Context, userID string, m domain.Notification) ([]Notification, error) {
	var idList []string
	err := s.Tx(ctx, func(tx *store.Tx, _ time.Time) error {
		var err error
		idList, err = s.enqueue(ctx, tx, userID, m, true)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.DeliverIDs(ctx, idList)
}

func (s *Service) enqueue(ctx context.Context, tx *store.Tx, userID string, m domain.Notification, ignorePrefs bool) ([]string, error) {
	if strings.TrimSpace(m.Title) == "" {
		return nil, errors.New("notify: empty title")
	}
	for _, a := range m.Actions {
		if !slices.Contains([]string{domain.ActionDone, domain.ActionSnooze1h, domain.ActionTomorrow}, a) || m.ItemID == "" {
			return nil, fmt.Errorf("notify: action %q needs a known action and an item", a)
		}
	}
	p, err := loadPrefs(ctx, tx, userID)
	if err != nil {
		return nil, err
	}
	var out []string
	now := s.Clock.Now()
	actions := m.Actions
	if actions == nil {
		actions = []string{}
	}
	for _, ch := range Channels {
		if len(m.Channels) > 0 && !slices.Contains(m.Channels, ch) {
			continue
		}
		if (!ignorePrefs && !p.enabled(ch)) || s.sender(ch) == nil {
			continue
		}
		list, err := targets(ctx, tx, userID, ch)
		if err != nil {
			return nil, err
		}
		for _, t := range list {
			var dedupe any
			if m.DedupeKey != "" {
				dedupe = m.DedupeKey + "|" + ch + "|" + t
			}
			id := ids.NewAt(ids.Notification, now)
			res, err := tx.ExecContext(ctx, `INSERT INTO notifications(id, user_id, channel, target_id, kind, title, body, item_id, reminder_id, actions,
				dedupe_key, max_attempts, next_attempt_at, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT(dedupe_key) DO NOTHING`,
				id, userID, ch, t, m.Kind, clip(m.Title, 500), clip(m.Body, 2000), m.ItemID, m.ReminderID,
				jsonText(actions), dedupe, s.o.MaxAttempts, domain.MS(now), domain.MS(now), domain.MS(now))
			if err != nil {
				return nil, err
			}
			if n, _ := res.RowsAffected(); n == 1 {
				out = append(out, id)
			}
		}
	}
	return out, nil
}

// ---------- preferences ----------

// Preferences are a user's channel switches.
type Preferences struct {
	Telegram bool  `json:"telegram" doc:"Send notifications to linked Telegram chats."`
	WebPush  bool  `json:"web_push" doc:"Send notifications to subscribed browsers (web push)."`
	Pulse    bool  `json:"pulse" doc:"Include pulse in the channels of new reminders by default (the UI's default; reminder.fired events are always published)."`
	Revision int64 `json:"revision" doc:"0 until the preferences are first saved."`
}

func (p Preferences) enabled(ch string) bool {
	switch ch {
	case ChannelTelegram:
		return p.Telegram
	case ChannelWebPush:
		return p.WebPush
	}
	return false
}

func loadPrefs(ctx context.Context, q store.Execer, userID string) (Preferences, error) {
	p := Preferences{Telegram: true, WebPush: true, Pulse: true}
	err := q.QueryRowContext(ctx, `SELECT telegram, web_push, pulse, revision FROM notification_prefs WHERE user_id = ?`, userID).
		Scan(&p.Telegram, &p.WebPush, &p.Pulse, &p.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return p, nil
	}
	return p, err
}

// PreferencesInput replaces the preferences.
type PreferencesInput struct {
	Telegram bool  `json:"telegram"`
	WebPush  bool  `json:"web_push"`
	Pulse    *bool `json:"pulse,omitempty" doc:"Omitted keeps the current value."`
}

// GetPrefs returns the caller's preferences.
func (s *Service) GetPrefs(ctx context.Context) (*Preferences, error) {
	uid, _ := domain.Viewer(ctx)
	p, err := loadPrefs(ctx, s.DB.R, uid)
	return &p, err
}

// PutPrefs replaces the caller's preferences (rev 0 = any).
func (s *Service) PutPrefs(ctx context.Context, rev int64, in PreferencesInput) (*Preferences, error) {
	uid, _ := domain.Viewer(ctx)
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		cur, err := loadPrefs(ctx, tx, uid)
		if err != nil {
			return err
		}
		if err := domain.CheckRevision(rev, cur.Revision); err != nil {
			return err
		}
		pulse := cur.Pulse
		if in.Pulse != nil {
			pulse = *in.Pulse
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO notification_prefs(user_id, telegram, web_push, pulse, updated_at) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(user_id) DO UPDATE SET telegram = excluded.telegram, web_push = excluded.web_push, pulse = excluded.pulse,
			updated_at = excluded.updated_at, revision = notification_prefs.revision + 1`, uid, in.Telegram, in.WebPush, pulse, domain.MS(now)); err != nil {
			if domain.IsForeignKey(err) {
				return domain.Invalid("user", "only users have notification preferences")
			}
			return err
		}
		if err := domain.Audit(ctx, tx, now, "notify.prefs.update", "user", uid, map[string]any{"telegram": in.Telegram, "web_push": in.WebPush,
			"pulse": pulse}); err != nil {
			return err
		}
		return changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindNotificationPrefs, ID: uid, Action: changes.Updated, OwnerID: uid})
	})
	if err != nil {
		return nil, err
	}
	return s.GetPrefs(ctx)
}

// ---------- reading ----------

// Notification is one delivery as shown to its recipient.
type Notification struct {
	ID            string     `json:"id"`
	Channel       string     `json:"channel" enum:"telegram,web_push"`
	TargetID      string     `json:"target_id" doc:"Telegram link (tgl_…) or push subscription (psh_…)."`
	Kind          string     `json:"kind" doc:"reminder, mention, test, …"`
	Title         string     `json:"title"`
	Body          string     `json:"body"`
	ItemID        string     `json:"item_id,omitempty"`
	ReminderID    string     `json:"reminder_id,omitempty"`
	Actions       []string   `json:"actions" doc:"done, snooze_1h, tomorrow."`
	Status        string     `json:"status" enum:"pending,sending,sent,dead"`
	Attempts      int        `json:"attempts"`
	LastError     string     `json:"last_error,omitempty"`
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty" doc:"Set while pending."`
	CreatedAt     time.Time  `json:"created_at"`
	SentAt        *time.Time `json:"sent_at,omitempty"`
	DeadAt        *time.Time `json:"dead_at,omitempty"`
}

const cols = `id, user_id, channel, target_id, kind, title, body, item_id, reminder_id, actions, status, attempts, last_error, next_attempt_at,
	created_at, sent_at, dead_at`

type rowT struct {
	Notification
	userID string
}

func scan(sc store.Scanner) (rowT, error) {
	var r rowT
	var actions string
	var next, created int64
	var sent, dead sql.NullInt64
	if err := sc.Scan(&r.ID, &r.userID, &r.Channel, &r.TargetID, &r.Kind, &r.Title, &r.Body, &r.ItemID, &r.ReminderID, &actions, &r.Status,
		&r.Attempts, &r.LastError, &next, &created, &sent, &dead); err != nil {
		return r, err
	}
	r.Actions = []string{}
	_ = json.Unmarshal([]byte(actions), &r.Actions)
	if r.Status == "pending" {
		t := domain.FromMS(next)
		r.NextAttemptAt = &t
	}
	r.CreatedAt, r.SentAt, r.DeadAt = domain.FromMS(created), domain.FromNullMS(sent), domain.FromNullMS(dead)
	return r, nil
}

// List returns the caller's notifications, newest first.
func (s *Service) List(ctx context.Context, status, cursor string, limit int) ([]Notification, string, error) {
	uid, _ := domain.Viewer(ctx)
	after, err := api.DecodeCursor(cursor)
	if err != nil {
		return nil, "", err
	}
	// Notifications about an item in the trash are hidden with it.
	where, args := "user_id = ? AND (item_id IS NULL OR item_id NOT IN (SELECT id FROM items WHERE trashed_at IS NOT NULL))", []any{uid}
	if status != "" {
		where += " AND status = ?"
		args = append(args, status)
	}
	if after != "" {
		where += " AND id < ?"
		args = append(args, after)
	}
	rows, err := store.Query(ctx, s.DB.R, scan, `SELECT `+cols+` FROM notifications WHERE `+where+` ORDER BY id DESC LIMIT ?`, append(args, limit+1)...)
	if err != nil {
		return nil, "", err
	}
	out := make([]Notification, len(rows))
	for i, r := range rows {
		out[i] = r.Notification
	}
	page := api.Paginate(out, limit, func(n Notification) string { return n.ID })
	return page.Items, page.NextCursor, nil
}

func (s *Service) get(ctx context.Context, id string) (*rowT, error) {
	r, err := scan(s.DB.R.QueryRowContext(ctx, `SELECT `+cols+` FROM notifications WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFound("notification")
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}
