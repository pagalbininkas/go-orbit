// Package webhooks dispatches mentions and delivers signed webhooks.
//
// When an item is saved, Service.ItemSaved (an items.MentionHook) compares the
// people the item mentions with those already dispatched (item_people), in the
// item's transaction. A newly mentioned human gets read and write access to
// the item and a notification; a newly mentioned, enabled webhook persona whose
// `when` filter matches gets a queued delivery of the full item. A persona
// fires once per mention: later edits do not fire it again, removing and
// re-adding the mention does.
//
// A worker job (Drain) claims due deliveries atomically, POSTs them through
// the SSRF-guarded client with an HMAC signature (Orbit-Signature:
// t=<unix>,v1=<hex>), and retries failures with exponential backoff and
// jitter until max attempts, then marks them dead. 2xx is delivered; 410 Gone
// disables the persona. Adapted from go-harbor-pilot's events/outbound.
package webhooks

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/api"
	"github.com/aurimasniekis/go-orbit/internal/attachments"
	"github.com/aurimasniekis/go-orbit/internal/audit"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/changes"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/events"
	"github.com/aurimasniekis/go-orbit/internal/items"
	"github.com/aurimasniekis/go-orbit/internal/people"
	"github.com/aurimasniekis/go-orbit/internal/platform/ids"
	"github.com/aurimasniekis/go-orbit/internal/platform/netpolicy"
	"github.com/aurimasniekis/go-orbit/internal/query"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// EvMentioned is published for every new mention (and is the type of the
// webhook envelope).
var EvMentioned = events.Register(events.Kind{Entity: "item", Action: "mentioned", Version: 1,
	Trigger: "An item newly mentions a person: a user (who is notified and can then see the item) or a webhook persona (which gets a delivery).",
	Example: MentionEvent{}})

// EventType is the envelope type and the Orbit-Event header of mention deliveries.
var EventType = EvMentioned.Type()

// MentionEvent is the payload of item.mentioned (no item content).
type MentionEvent struct {
	ItemID     string `json:"item_id"`
	PersonID   string `json:"person_id"`
	Handle     string `json:"handle"`
	Kind       string `json:"kind" enum:"human,webhook"`
	DeliveryID string `json:"delivery_id,omitempty" doc:"The queued webhook delivery (webhook personas)."`
}

// Envelope is the JSON body POSTed to a webhook persona.
type Envelope struct {
	ID     string      `json:"id" doc:"Event id (evt_…); the same on every attempt and redelivery: use it to drop duplicates."`
	Type   string      `json:"type" doc:"orbit.item.mentioned.v1"`
	Time   time.Time   `json:"time" doc:"When the mention happened."`
	Test   bool        `json:"test,omitempty" doc:"true for test-person sends (a sample item, never stored)."`
	Person EnvPerson   `json:"person"`
	Actor  Actor       `json:"actor"`
	Item   *items.Item `json:"item" doc:"The item as the API returns it; attachment URLs are absolute."`
}

// EnvPerson is the mentioned persona.
type EnvPerson struct {
	ID          string `json:"id"`
	Handle      string `json:"handle"`
	DisplayName string `json:"display_name"`
}

// Actor is who saved the item.
type Actor struct {
	Kind        string `json:"kind" doc:"user (browser), token (API or MCP) or system (Pulse, Telegram, CLI)."`
	UserID      string `json:"user_id,omitempty"`
	Handle      string `json:"handle,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
	Via         string `json:"via" doc:"http, mcp, cli or system."`
}

// Options configure the service.
type Options struct {
	People      *people.Service
	Items       *items.Service
	Policy      netpolicy.Policy
	PublicURL   string
	Version     string
	MaxAttempts int
	Retention   time.Duration
	Log         *slog.Logger
}

// Service dispatches mentions and manages deliveries.
type Service struct {
	domain.Deps
	Options
	client *http.Client
	// Rand supplies the ±20% jitter of retry delays: a number in [0, 1), where
	// 0.5 leaves the delay unchanged. Nil uses math/rand; tests may fix it.
	Rand func() float64
}

// New creates the service.
func New(d domain.Deps, o Options) *Service {
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.MaxAttempts < 1 {
		o.MaxAttempts = 10
	}
	return &Service{Deps: d, Options: o, client: newClient(o.Policy)}
}

// ---------- envelope ----------

func (s *Service) actor(ctx context.Context, q store.Execer) Actor {
	p := auth.FromContext(ctx)
	a := Actor{Kind: string(p.Kind), Via: audit.Via(ctx)}
	if p.Kind == auth.KindSystem || !p.Authenticated() {
		return a
	}
	a.UserID = p.UserID
	if t, err := people.ByUser(ctx, q, p.UserID); err == nil && t != nil {
		a.Handle, a.DisplayName = t.Handle, t.DisplayName
	}
	return a
}

// absolute makes attachment URLs absolute with the public URL.
func (s *Service) absolute(it *items.Item) {
	base := strings.TrimRight(s.PublicURL, "/")
	it.Attachments = append(make([]attachments.Attachment, 0, len(it.Attachments)), it.Attachments...)
	for i := range it.Attachments {
		a := &it.Attachments[i]
		if strings.HasPrefix(a.URL, "/") {
			a.URL = base + a.URL
		}
		if a.ThumbURL != nil && strings.HasPrefix(*a.ThumbURL, "/") {
			u := base + *a.ThumbURL
			a.ThumbURL = &u
		}
	}
}

func (s *Service) envelope(ctx context.Context, q store.Execer, now time.Time, p EnvPerson, it *items.Item, test bool) ([]byte, string, error) {
	cp := *it
	cp.Reminders = nonNil(cp.Reminders)
	s.absolute(&cp)
	env := Envelope{ID: ids.NewAt(ids.Event, now), Type: EventType, Time: now.UTC(), Test: test, Person: p, Actor: s.actor(ctx, q), Item: &cp}
	b, err := json.Marshal(env)
	return b, env.ID, err
}

// sampleItem is the item sent by test-person and shown by preview-payload
// when no item is given.
func sampleItem(ctx context.Context, now time.Time, handle string) *items.Item {
	due := now.Add(24 * time.Hour).Truncate(time.Hour)
	return &items.Item{ID: ids.NewAt(ids.Item, now), OwnerID: auth.FromContext(ctx).UserID, Title: "Sample: water the plants",
		BodyMD: "A sample item sent by Orbit to test this webhook.", Status: "open", Labels: map[string]string{"room": "kitchen"},
		Tags: []string{"sample"}, Mentions: []string{handle}, DueAt: &due, Source: "user", SourceMeta: map[string]any{}, Visibility: "private",
		CreatedAt: now, UpdatedAt: now, Revision: 1}
}

// nonNil turns a nil slice into an empty one (JSON [] instead of null).
func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// ---------- mention dispatch (items.MentionHook) ----------

// ItemSaved dispatches newly mentioned people of a created or updated item.
func (s *Service) ItemSaved(ctx context.Context, tx *store.Tx, now time.Time, sv items.Saved) error {
	targets, err := people.ResolveTx(ctx, tx, sv.Handles)
	if err != nil {
		return err
	}
	type prev struct{ personID, userID string }
	existing, err := store.Query(ctx, tx, func(sc store.Scanner) (prev, error) {
		var p prev
		return p, sc.Scan(&p.personID, &p.userID)
	}, `SELECT person_id, coalesce(user_id, '') FROM item_people WHERE item_id = ?`, sv.ItemID)
	if err != nil {
		return err
	}
	current := map[string]bool{}
	for _, t := range targets {
		current[t.ID] = true
	}
	had := map[string]bool{}
	for _, p := range existing {
		had[p.personID] = true
		if current[p.personID] {
			continue
		}
		// The mention was removed: the person may mention-fire again later,
		// and a human loses access (tell their live streams).
		if _, err := tx.ExecContext(ctx, `DELETE FROM item_people WHERE item_id = ? AND person_id = ?`, sv.ItemID, p.personID); err != nil {
			return err
		}
		if p.userID != "" && p.userID != sv.OwnerID {
			if err := changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindItem, ID: sv.ItemID, Action: changes.Updated, OwnerID: p.userID}); err != nil {
				return err
			}
		}
	}
	var it *items.Item
	load := func() (*items.Item, error) {
		if it == nil {
			var err error
			if it, err = sv.Load(); err != nil {
				return nil, err
			}
		}
		return it, nil
	}
	actorID := auth.FromContext(ctx).UserID
	for _, t := range targets {
		if had[t.ID] {
			continue
		}
		ev := MentionEvent{ItemID: sv.ItemID, PersonID: t.ID, Handle: t.Handle, Kind: t.Kind}
		switch t.Kind {
		case people.KindHuman:
			if err := s.mentionHuman(ctx, tx, now, sv, t, actorID, load); err != nil {
				return err
			}
		case people.KindWebhook:
			if !t.Enabled {
				continue
			}
			ok, err := s.matches(ctx, tx, now, sv.ItemID, t)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			item, err := load()
			if err != nil {
				return err
			}
			body, eventID, err := s.envelope(ctx, tx, now, EnvPerson{ID: t.ID, Handle: t.Handle, DisplayName: t.DisplayName}, item, false)
			if err != nil {
				return err
			}
			ev.DeliveryID = ids.NewAt(ids.Delivery, now)
			if err := s.insertDelivery(ctx, tx, now, ev.DeliveryID, t.ID, sv.ItemID, eventID, string(body), ""); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO item_people(item_id, person_id, mentioned_at) VALUES (?, ?, ?)`,
				sv.ItemID, t.ID, domain.MS(now)); err != nil {
				return err
			}
		}
		if err := domain.Audit(ctx, tx, now, "item.mention", "item", sv.ItemID, map[string]any{"person_id": t.ID, "handle": t.Handle,
			"kind": t.Kind, "delivery_id": ev.DeliveryID}); err != nil {
			return err
		}
		if err := s.Events.Append(ctx, tx, now, EvMentioned, sv.ItemID, ev); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) mentionHuman(ctx context.Context, tx *store.Tx, now time.Time, sv items.Saved, t people.Target, actorID string,
	load func() (*items.Item, error)) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO item_people(item_id, person_id, user_id, mentioned_at) VALUES (?, ?, ?, ?)`,
		sv.ItemID, t.ID, t.UserID, domain.MS(now)); err != nil {
		return err
	}
	if t.UserID == actorID || s.Notifier == nil {
		return nil
	}
	item, err := load()
	if err != nil {
		return err
	}
	who := "Someone"
	if a := s.actor(ctx, tx); a.DisplayName != "" {
		who = a.DisplayName
	} else if a.Kind == string(auth.KindSystem) {
		who = "Orbit"
	}
	return s.Notifier.Notify(ctx, tx, t.UserID, domain.Notification{Kind: "mention", Title: who + " mentioned you", Body: item.Title,
		ItemID: sv.ItemID, Actions: []string{domain.ActionDone},
		DedupeKey: "mention:" + sv.ItemID + ":" + t.ID + ":" + strconv.FormatInt(now.UnixMilli(), 10)})
}

// matches evaluates a persona's when filter against the saved item.
func (s *Service) matches(ctx context.Context, tx *store.Tx, now time.Time, itemID string, t people.Target) (bool, error) {
	if strings.TrimSpace(t.When) == "" {
		return true, nil
	}
	w, err := query.Compile(t.When, query.Env{Now: now, Loc: s.Loc, UserID: auth.FromContext(ctx).UserID})
	if err != nil {
		// Saved filters are validated; one that stopped compiling never fires.
		tx.AfterCommit(func() { s.Log.WarnContext(ctx, "webhooks.when_invalid", "person_id", t.ID, "err", err) })
		return false, nil //nolint:nilerr // logged after the commit
	}
	var n int
	err = tx.QueryRowContext(ctx, `SELECT count(*) FROM items i WHERE i.id = ? AND (`+w.SQL+`)`, append([]any{itemID}, w.Args...)...).Scan(&n)
	return n > 0, err
}

// ItemDeleted tells mentioned users' live streams that the item is gone.
func (s *Service) ItemDeleted(ctx context.Context, tx *store.Tx, now time.Time, itemID string) error {
	users, err := store.Query(ctx, tx, func(sc store.Scanner) (string, error) {
		var u string
		return u, sc.Scan(&u)
	}, `SELECT ip.user_id FROM item_people ip JOIN items i ON i.id = ip.item_id
		WHERE ip.item_id = ? AND ip.user_id IS NOT NULL AND ip.user_id != i.owner_id`, itemID)
	if err != nil {
		return err
	}
	for _, u := range users {
		if err := changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindItem, ID: itemID, Action: changes.Deleted, OwnerID: u}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) insertDelivery(ctx context.Context, tx *store.Tx, now time.Time, id, personID, itemID, eventID, body, of string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO webhook_deliveries(id, person_id, item_id, event_id, event_type, body, status, max_attempts,
		next_attempt_at, redelivery_of, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, 'pending', ?, ?, ?, ?, ?)`,
		id, personID, itemID, eventID, EventType, body, s.MaxAttempts, domain.MS(now), of, domain.MS(now), domain.MS(now))
	if err != nil {
		return err
	}
	return recordDelivery(ctx, tx, now, id, changes.Created)
}

// recordDelivery appends a webhook_delivery change; only users with
// automations.manage receive it (changes.ManageKinds).
func recordDelivery(ctx context.Context, ex store.Execer, now time.Time, id, action string) error {
	return changes.Record(ctx, ex, now, changes.Change{Kind: changes.KindWebhookDelivery, ID: id, Action: action})
}

// ---------- deliveries ----------

// Statuses.
const (
	StatusPending   = "pending"
	StatusSending   = "sending"
	StatusDelivered = "delivered"
	StatusDead      = "dead"
	// StatusRetrying is a list filter only: pending deliveries that failed at
	// least once (their status stays pending).
	StatusRetrying = "retrying"
)

// Delivery is one queued or finished webhook delivery.
type Delivery struct {
	ID             string     `json:"id"`
	PersonID       string     `json:"person_id"`
	Handle         string     `json:"handle"`
	PersonHandle   string     `json:"person_handle" doc:"The persona's handle (same as handle)."`
	DisplayName    string     `json:"display_name" doc:"The persona's display name."`
	ItemID         string     `json:"item_id"`
	ItemTitle      *string    `json:"item_title" nullable:"true" doc:"The item's current title; null when the item was deleted or is in the trash."`
	EventID        string     `json:"event_id" doc:"Envelope id; identical for redeliveries."`
	EventType      string     `json:"event_type"`
	Status         string     `json:"status" enum:"pending,sending,delivered,dead" doc:"pending waits for its next attempt; dead gave up (redeliver to retry)."`
	Attempts       int        `json:"attempts"`
	MaxAttempts    int        `json:"max_attempts"`
	NextAttemptAt  *time.Time `json:"next_attempt_at" nullable:"true" doc:"When pending: the next attempt."`
	LastAttemptAt  *time.Time `json:"last_attempt_at" nullable:"true"`
	DeliveredAt    *time.Time `json:"delivered_at" nullable:"true"`
	ResponseStatus *int       `json:"response_status" nullable:"true" doc:"HTTP status of the last attempt; null when no response arrived."`
	LatencyMS      *int64     `json:"latency_ms" nullable:"true"`
	Error          string     `json:"error" doc:"Why the last attempt failed (never contains secrets)."`
	RedeliveryOf   string     `json:"redelivery_of,omitempty" doc:"The delivery this one re-sends."`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
	Revision       int64      `json:"revision"`
}

// DeliveryDetail adds the request and response to a Delivery.
type DeliveryDetail struct {
	Delivery
	Request      DeliveryRequest   `json:"request"`
	ResponseBody string            `json:"response_body" doc:"The first 4 KiB of the last response body."`
	AttemptLog   []DeliveryAttempt `json:"attempt_log"`
}

// DeliveryRequest is the request sent (static header values and the signature are
// left out: the signature changes on every attempt).
type DeliveryRequest struct {
	Method  string            `json:"method"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body" doc:"The exact JSON body that is signed and sent."`
}

// DeliveryAttempt is one try.
type DeliveryAttempt struct {
	At        time.Time `json:"at"`
	Status    int       `json:"status,omitempty"`
	LatencyMS int64     `json:"latency_ms"`
	Error     string    `json:"error,omitempty"`
}

const dcols = `d.id, d.person_id, p.handle, p.display_name, d.item_id, CASE WHEN i.trashed_at IS NULL THEN i.title END, d.event_id, d.event_type, d.status, d.attempts, d.max_attempts, d.next_attempt_at,
	d.last_attempt_at, d.delivered_at, d.response_status, d.latency_ms, d.error, d.redelivery_of, d.created_at, d.updated_at, d.revision`

func scanDelivery(sc store.Scanner, extra ...any) (Delivery, error) {
	var d Delivery
	var next, last, delivered, status, latency sql.NullInt64
	var title sql.NullString
	var created, updated int64
	if err := sc.Scan(append([]any{&d.ID, &d.PersonID, &d.Handle, &d.DisplayName, &d.ItemID, &title, &d.EventID, &d.EventType, &d.Status, &d.Attempts, &d.MaxAttempts,
		&next, &last, &delivered, &status, &latency, &d.Error, &d.RedeliveryOf, &created, &updated, &d.Revision}, extra...)...); err != nil {
		return d, err
	}
	d.PersonHandle = d.Handle
	if title.Valid {
		d.ItemTitle = &title.String
	}
	if d.Status == StatusPending || d.Status == StatusSending {
		d.NextAttemptAt = domain.FromNullMS(next)
	}
	d.LastAttemptAt, d.DeliveredAt = domain.FromNullMS(last), domain.FromNullMS(delivered)
	if status.Valid {
		v := int(status.Int64)
		d.ResponseStatus = &v
	}
	if latency.Valid {
		d.LatencyMS = &latency.Int64
	}
	d.CreatedAt, d.UpdatedAt = domain.FromMS(created), domain.FromMS(updated)
	return d, nil
}

// ListParams filter deliveries.
type ListParams struct {
	Person string // id or handle
	Status string
	ItemID string
	Cursor string
	Limit  int
}

// List returns deliveries, newest first, and the next cursor.
func (s *Service) List(ctx context.Context, p ListParams) ([]Delivery, string, error) {
	where, args := []string{"1"}, []any{}
	if p.Person != "" {
		per, err := s.People.Get(ctx, p.Person)
		if err != nil {
			return nil, "", err
		}
		where, args = append(where, "d.person_id = ?"), append(args, per.ID)
	}
	switch p.Status {
	case "":
	case StatusPending:
		// Never attempted yet.
		where = append(where, "d.status = 'pending' AND d.attempts = 0")
	case StatusRetrying:
		// Failed at least once and waiting for the next attempt.
		where = append(where, "d.status = 'pending' AND d.attempts > 0")
	default:
		where, args = append(where, "d.status = ?"), append(args, p.Status)
	}
	if p.ItemID != "" {
		where, args = append(where, "d.item_id = ?"), append(args, p.ItemID)
	}
	after, err := api.DecodeCursor(p.Cursor)
	if err != nil {
		return nil, "", err
	}
	if after != "" {
		where, args = append(where, "d.id < ?"), append(args, after)
	}
	limit := p.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	list, err := store.Query(ctx, s.DB.R, func(sc store.Scanner) (Delivery, error) { return scanDelivery(sc) },
		`SELECT `+dcols+` FROM webhook_deliveries d JOIN people p ON p.id = d.person_id LEFT JOIN items i ON i.id = d.item_id WHERE `+strings.Join(where, " AND ")+
			` ORDER BY d.id DESC LIMIT ?`, append(args, limit+1)...)
	if err != nil {
		return nil, "", err
	}
	page := api.Paginate(list, limit, func(d Delivery) string { return d.ID })
	return page.Items, page.NextCursor, nil
}

// Get returns one delivery with its request, response and attempts.
func (s *Service) Get(ctx context.Context, id string) (*DeliveryDetail, error) {
	var body, respBody, log, names string
	d, err := scanDelivery(s.DB.R.QueryRowContext(ctx, `SELECT `+dcols+`, d.body, d.response_body, d.attempt_log, p.header_names
		FROM webhook_deliveries d JOIN people p ON p.id = d.person_id LEFT JOIN items i ON i.id = d.item_id WHERE d.id = ?`, id), &body, &respBody, &log, &names)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFound("webhook delivery")
	}
	if err != nil {
		return nil, err
	}
	out := &DeliveryDetail{Delivery: d, ResponseBody: respBody, AttemptLog: []DeliveryAttempt{}}
	_ = json.Unmarshal([]byte(log), &out.AttemptLog)
	var hn []string
	_ = json.Unmarshal([]byte(names), &hn)
	dest := &people.Destination{Headers: map[string]string{}}
	for _, n := range hn {
		dest.Headers[n] = Redacted
	}
	out.Request = DeliveryRequest{Method: http.MethodPost, Headers: flat(requestHeaders(dest, s.Version, d.ID, d.EventType, nil, time.Time{}, true)), Body: body}
	return out, nil
}

func flat(h http.Header) map[string]string {
	out := make(map[string]string, len(h))
	for k := range h {
		out[k] = h.Get(k)
	}
	return out
}

// Redeliver queues a new delivery with the same body (and event id).
func (s *Service) Redeliver(ctx context.Context, id string) (*DeliveryDetail, error) {
	var newID string
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		var personID, itemID, eventID, body string
		var enabled bool
		err := tx.QueryRowContext(ctx, `SELECT d.person_id, d.item_id, d.event_id, d.body, p.webhook_enabled FROM webhook_deliveries d
			JOIN people p ON p.id = d.person_id WHERE d.id = ?`, id).Scan(&personID, &itemID, &eventID, &body, &enabled)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFound("webhook delivery")
		}
		if err != nil {
			return err
		}
		if !enabled {
			return domain.Conflict("the persona is disabled; enable it before redelivering")
		}
		var trashed int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM items WHERE id = ? AND trashed_at IS NOT NULL`, itemID).Scan(&trashed); err != nil {
			return err
		}
		if trashed > 0 {
			return domain.Conflict("the item is in the trash; restore it before redelivering")
		}
		newID = ids.NewAt(ids.Delivery, now)
		if err := s.insertDelivery(ctx, tx, now, newID, personID, itemID, eventID, body, id); err != nil {
			return err
		}
		return domain.Audit(ctx, tx, now, "webhook_delivery.redeliver", "webhook_delivery", newID, map[string]any{"redelivery_of": id, "person_id": personID})
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, newID)
}

// ---------- test and preview ----------

// WebhookTest is the outcome of a synchronous test send.
type WebhookTest struct {
	OK           bool   `json:"ok" doc:"The receiver answered 2xx."`
	StatusCode   int    `json:"status_code,omitempty" doc:"HTTP status; absent when no response arrived."`
	LatencyMS    int64  `json:"latency_ms"`
	Error        string `json:"error,omitempty"`
	ResponseBody string `json:"response_body" doc:"The first 4 KiB of the response body."`
	DeliveryID   string `json:"delivery_id" doc:"Sent as Orbit-Delivery; test sends are not stored."`
}

// subject returns the item to send: a visible item, or the sample.
func (s *Service) subject(ctx context.Context, now time.Time, itemID, handle string) (*items.Item, error) {
	if itemID == "" {
		return sampleItem(ctx, now, handle), nil
	}
	it, err := s.Items.Get(ctx, itemID)
	if err == nil && it.TrashedAt != nil {
		return nil, items.ErrTrashed()
	}
	return it, err
}

// Test sends a sample (or the given visible item) to a persona now, enabled
// or not, and reports the result. Nothing is queued or retried.
func (s *Service) Test(ctx context.Context, idOrHandle, itemID string) (*WebhookTest, error) {
	dest, err := s.People.Destination(ctx, s.DB.R, idOrHandle)
	if err != nil {
		return nil, err
	}
	now := s.Clock.Now()
	it, err := s.subject(ctx, now, itemID, dest.Handle)
	if err != nil {
		return nil, err
	}
	body, _, err := s.envelope(ctx, s.DB.R, now, EnvPerson{ID: dest.PersonID, Handle: dest.Handle, DisplayName: dest.DisplayName}, it, itemID == "")
	if err != nil {
		return nil, err
	}
	dlv := ids.NewAt(ids.Delivery, now)
	r := s.post(ctx, dest, dlv, EventType, body)
	out := &WebhookTest{OK: r.ok(), StatusCode: r.Status, LatencyMS: r.Latency.Milliseconds(), Error: r.Err, ResponseBody: r.Body, DeliveryID: dlv}
	err = s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		return domain.Audit(ctx, tx, now, "person.test", "person", dest.PersonID, map[string]any{"ok": out.OK, "status": r.Status, "error": r.Err})
	})
	return out, err
}

// WebhookPreview is what a delivery would send, without the signature.
type WebhookPreview struct {
	Method  string            `json:"method"`
	Headers map[string]string `json:"headers" doc:"Request headers except Orbit-Signature; static header values are shown as [secret]."`
	Body    string            `json:"body" doc:"The exact JSON body (id and time differ per delivery)."`
}

// Preview renders the request a mention of the given item (or the sample)
// would send to a persona.
func (s *Service) Preview(ctx context.Context, idOrHandle, itemID string) (*WebhookPreview, error) {
	p, err := s.People.Get(ctx, idOrHandle)
	if err != nil {
		return nil, err
	}
	if p.Kind != people.KindWebhook {
		return nil, domain.Conflict("%s is a person, not a webhook persona", p.Handle)
	}
	now := s.Clock.Now()
	it, err := s.subject(ctx, now, itemID, p.Handle)
	if err != nil {
		return nil, err
	}
	body, _, err := s.envelope(ctx, s.DB.R, now, EnvPerson{ID: p.ID, Handle: p.Handle, DisplayName: p.DisplayName}, it, false)
	if err != nil {
		return nil, err
	}
	dest := &people.Destination{Headers: map[string]string{}}
	for _, n := range p.Webhook.HeaderNames {
		dest.Headers[n] = Redacted
	}
	h := requestHeaders(dest, s.Version, "dlv_…", EventType, body, now, true)
	return &WebhookPreview{Method: http.MethodPost, Headers: flat(h), Body: string(body)}, nil
}
