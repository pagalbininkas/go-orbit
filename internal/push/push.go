// Package push delivers web push notifications (RFC 8030/8291 with VAPID)
// to subscribed browsers and installed PWAs.
//
// The server's VAPID key pair is generated on first start and stored in the
// database; the private key is sealed with the server's secret key
// (secrets.key, see platform/secretbox) and never leaves the process. Subscriptions (endpoint
// and keys) are never returned by the API. A push service answering 404 or
// 410 removes the subscription.
package push

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"

	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/changes"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/notify"
	"github.com/aurimasniekis/go-orbit/internal/platform/ids"
	"github.com/aurimasniekis/go-orbit/internal/platform/netpolicy"
	"github.com/aurimasniekis/go-orbit/internal/platform/secretbox"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// MaxPerUser bounds subscriptions per user.
const MaxPerUser = 20

// Options configure the service.
type Options struct {
	// Box seals the VAPID private key.
	Box *secretbox.Box
	// Subject is the VAPID contact: an https URL or an e-mail address.
	Subject string
	// Client sends push requests; nil uses Policy's guarded client.
	Client webpush.HTTPClient
	Policy netpolicy.Policy
	// ExtraHosts are push service hosts accepted besides the built-in
	// ones (push.allowed_hosts): exact names, or "*.example.com".
	ExtraHosts []string
	Log        *slog.Logger
}

// ServiceHosts are the push services browsers use: Firebase Cloud
// Messaging (Chrome, Edge on Android, most Chromium browsers), Mozilla
// autopush (Firefox), Apple web push (Safari, iOS home-screen apps) and
// Windows Push Notification Services (Edge on Windows). Subscriptions to
// any other host are refused unless listed in push.allowed_hosts, so a
// caller cannot point a user's notifications at a server of their choice.
var ServiceHosts = []string{
	"fcm.googleapis.com", "android.googleapis.com",
	"updates.push.services.mozilla.com", "*.push.services.mozilla.com",
	"web.push.apple.com", "*.push.apple.com",
	"*.notify.windows.com",
}

// hostAllowed matches host against exact names and "*.suffix" patterns.
func hostAllowed(host string, patterns ...[]string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, list := range patterns {
		for _, p := range list {
			p = strings.ToLower(strings.TrimSpace(p))
			if suffix, ok := strings.CutPrefix(p, "*."); ok {
				if strings.HasSuffix(host, "."+suffix) {
					return true
				}
			} else if host == p {
				return true
			}
		}
	}
	return false
}

// Service manages VAPID keys and subscriptions and sends pushes.
type Service struct {
	domain.Deps
	o          Options
	public     string
	private    string
	Client     webpush.HTTPClient
	TTLSeconds int
}

// New creates the service and loads or generates the VAPID key pair.
func New(ctx context.Context, d domain.Deps, o Options) (*Service, error) {
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	s := &Service{Deps: d, o: o, Client: o.Client, TTLSeconds: 24 * 3600}
	if s.Client == nil {
		s.Client = o.Policy.Client(30 * time.Second)
	}
	if err := s.ensureKeys(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

const vapidAAD = "push_vapid.private_enc"

func (s *Service) ensureKeys(ctx context.Context) error {
	var pub, enc string
	err := s.DB.R.QueryRowContext(ctx, `SELECT public_key, private_enc FROM push_vapid WHERE id = 1`).Scan(&pub, &enc)
	if errors.Is(err, sql.ErrNoRows) {
		priv, public, gerr := webpush.GenerateVAPIDKeys()
		if gerr != nil {
			return gerr
		}
		sealed := s.o.Box.Seal([]byte(priv), vapidAAD)
		// INSERT OR IGNORE: a concurrent first start keeps one pair.
		if _, err := s.DB.W.ExecContext(ctx, `INSERT OR IGNORE INTO push_vapid(id, public_key, private_enc, created_at) VALUES (1, ?, ?, ?)`,
			public, sealed, domain.MS(s.Clock.Now())); err != nil {
			return err
		}
		s.o.Log.InfoContext(ctx, "push.vapid_generated")
		err = s.DB.W.QueryRowContext(ctx, `SELECT public_key, private_enc FROM push_vapid WHERE id = 1`).Scan(&pub, &enc)
	}
	if err != nil {
		return err
	}
	priv, err := s.o.Box.Open(enc, vapidAAD)
	if err != nil {
		return errors.New("push: cannot open the stored VAPID private key; was secrets.key changed?")
	}
	s.public, s.private = pub, string(priv)
	return nil
}

// PublicKey is the VAPID application server key (base64url, uncompressed P-256).
func (s *Service) PublicKey() string { return s.public }

// ---------- subscriptions ----------

// PushSubscription is a browser registered for push. The endpoint and keys are
// write-only.
type PushSubscription struct {
	ID           string     `json:"id"`
	EndpointHost string     `json:"endpoint_host" doc:"Host of the push service (e.g. web.push.apple.com)."`
	Label        string     `json:"label" doc:"Device label given at subscribe time."`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
	LastUsedAt   *time.Time `json:"last_used_at" nullable:"true" doc:"Last successful delivery."`
	Revision     int64      `json:"revision"`
}

// PushSubscriptionInput is the browser's PushSubscription (toJSON()) plus a label.
type PushSubscriptionInput struct {
	Endpoint string `json:"endpoint" minLength:"10" maxLength:"2048" doc:"PushSubscription.endpoint (https)."`
	Keys     struct {
		P256dh string `json:"p256dh" maxLength:"200" doc:"Base64url P-256 public key of the browser."`
		Auth   string `json:"auth" maxLength:"100" doc:"Base64url 16-byte auth secret."`
	} `json:"keys"`
	Label string `json:"label,omitempty" maxLength:"100" doc:"Device label to tell subscriptions apart, e.g. iPhone."`
}

func decodeKey(s string) ([]byte, error) {
	s = strings.TrimRight(strings.TrimSpace(s), "=")
	if b, err := base64.RawURLEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}

func (s *Service) validate(in *PushSubscriptionInput) error {
	var v domain.Validator
	u, err := url.Parse(strings.TrimSpace(in.Endpoint))
	switch {
	case err != nil || u.Scheme != "https" || u.Host == "":
		v.Add("endpoint", "must be an https URL")
	case !hostAllowed(u.Hostname(), ServiceHosts, s.o.ExtraHosts):
		v.Add("endpoint", "is not a known web push service (FCM, Mozilla, Apple, Windows); an operator can add hosts in push.allowed_hosts")
	default:
		if err := s.o.Policy.CheckURL(u); err != nil {
			v.Add("endpoint", "is not a public push service address")
		}
	}
	if b, err := decodeKey(in.Keys.P256dh); err != nil || len(b) != 65 || b[0] != 4 {
		v.Add("keys.p256dh", "must be a base64url uncompressed P-256 public key")
	}
	if b, err := decodeKey(in.Keys.Auth); err != nil || len(b) != 16 {
		v.Add("keys.auth", "must be a base64url 16-byte secret")
	}
	in.Label = strings.TrimSpace(in.Label)
	return v.Err()
}

const subCols = `id, endpoint, label, created_at, updated_at, last_used_at, revision`

func scanSub(sc store.Scanner) (PushSubscription, error) {
	var s PushSubscription
	var endpoint string
	var created, updated int64
	var used sql.NullInt64
	if err := sc.Scan(&s.ID, &endpoint, &s.Label, &created, &updated, &used, &s.Revision); err != nil {
		return s, err
	}
	if u, err := url.Parse(endpoint); err == nil {
		s.EndpointHost = u.Hostname()
	}
	s.CreatedAt, s.UpdatedAt, s.LastUsedAt = domain.FromMS(created), domain.FromMS(updated), domain.FromNullMS(used)
	return s, nil
}

// Subscribe registers (or re-registers) the caller's browser. The same
// endpoint always maps to one subscription; subscribing it again updates its
// keys and moves it to the caller.
func (s *Service) Subscribe(ctx context.Context, in PushSubscriptionInput) (*PushSubscription, error) {
	if err := s.validate(&in); err != nil {
		return nil, err
	}
	uid, _ := domain.Viewer(ctx)
	endpoint := strings.TrimSpace(in.Endpoint)
	var id string
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM push_subscriptions WHERE user_id = ? AND endpoint <> ?`, uid, endpoint).Scan(&n); err != nil {
			return err
		}
		if n >= MaxPerUser {
			return domain.Conflict("at most %d push subscriptions; remove an old device first", MaxPerUser)
		}
		var prevID, prevUser string
		if err := tx.QueryRowContext(ctx, `SELECT id, user_id FROM push_subscriptions WHERE endpoint = ?`, endpoint).Scan(&prevID, &prevUser); err != nil &&
			!errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO push_subscriptions(id, user_id, endpoint, p256dh, auth, label, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(endpoint) DO UPDATE SET user_id = excluded.user_id, p256dh = excluded.p256dh, auth = excluded.auth, label = excluded.label,
			updated_at = excluded.updated_at, revision = push_subscriptions.revision + 1`,
			ids.NewAt(ids.PushSub, now), uid, endpoint, strings.TrimSpace(in.Keys.P256dh), strings.TrimSpace(in.Keys.Auth), in.Label,
			domain.MS(now), domain.MS(now)); err != nil {
			if domain.IsForeignKey(err) {
				return domain.Invalid("user", "only users can subscribe")
			}
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT id FROM push_subscriptions WHERE endpoint = ?`, endpoint).Scan(&id); err != nil {
			return err
		}
		action := changes.Created
		if prevID != "" {
			action = changes.Updated
			if prevUser != uid {
				// The browser moved to another account: the previous owner loses it.
				if err := recordSub(ctx, tx, now, prevID, changes.Deleted, prevUser); err != nil {
					return err
				}
				action = changes.Created
			}
		}
		if err := recordSub(ctx, tx, now, id, action, uid); err != nil {
			return err
		}
		return domain.Audit(ctx, tx, now, "push.subscribe", "push_subscription", id, map[string]any{"label": in.Label})
	})
	if err != nil {
		return nil, err
	}
	sub, err := scanSub(s.DB.R.QueryRowContext(ctx, `SELECT `+subCols+` FROM push_subscriptions WHERE id = ?`, id))
	return &sub, err
}

// List returns the caller's subscriptions.
func (s *Service) List(ctx context.Context) ([]PushSubscription, error) {
	uid, _ := domain.Viewer(ctx)
	return store.Query(ctx, s.DB.R, scanSub, `SELECT `+subCols+` FROM push_subscriptions WHERE user_id = ? ORDER BY created_at, id`, uid)
}

// Count returns how many subscriptions a user has.
func Count(ctx context.Context, q store.Execer, userID string) (int, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT count(*) FROM push_subscriptions WHERE user_id = ?`, userID).Scan(&n)
	return n, err
}

// Delete removes one of the caller's subscriptions.
func (s *Service) Delete(ctx context.Context, id string) error {
	uid, _ := domain.Viewer(ctx)
	return s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM push_subscriptions WHERE id = ? AND user_id = ?`, id, uid)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return domain.NotFound("push subscription")
		}
		if err := recordSub(ctx, tx, now, id, changes.Deleted, uid); err != nil {
			return err
		}
		return domain.Audit(ctx, tx, now, "push.unsubscribe", "push_subscription", id, nil)
	})
}

// ---------- delivery ----------

// Action is a notification action button.
type Action struct {
	Action string `json:"action"`
	Title  string `json:"title"`
}

// Payload is the JSON the service worker receives.
type Payload struct {
	NotificationID string   `json:"notification_id"`
	Kind           string   `json:"kind"`
	Title          string   `json:"title"`
	Body           string   `json:"body"`
	ItemID         string   `json:"item_id,omitempty"`
	URL            string   `json:"url"`
	Tag            string   `json:"tag"`
	Actions        []Action `json:"actions"`
	BadgeCount     int      `json:"badge_count"`
}

// ActionTitles label the notification actions.
var ActionTitles = map[string]string{
	domain.ActionDone:     "Done",
	domain.ActionSnooze1h: "Snooze 1h",
	domain.ActionTomorrow: "Tomorrow 9:00",
}

// webPushActions are offered in browsers (most show at most two).
var webPushActions = []string{domain.ActionDone, domain.ActionSnooze1h}

// BadgeCount counts the open items due today or overdue that userID sees.
func (s *Service) BadgeCount(ctx context.Context, userID string) (int, error) {
	uctx := auth.WithPrincipal(ctx, &auth.Principal{Kind: auth.KindUser, UserID: userID})
	vis, args := domain.VisibleItems(uctx, "i")
	loc := s.Loc
	if loc == nil {
		loc = time.UTC
	}
	l := s.Clock.Now().In(loc)
	end := time.Date(l.Year(), l.Month(), l.Day()+1, 0, 0, 0, 0, loc)
	var n int
	err := s.DB.R.QueryRowContext(ctx, `SELECT count(*) FROM items i WHERE i.status IN ('open', 'in_progress') AND i.due_at IS NOT NULL AND i.due_at < ? AND `+vis,
		append([]any{domain.MS(end)}, args...)...).Scan(&n)
	return n, err
}

// BuildPayload renders the service-worker payload for a delivery.
func (s *Service) BuildPayload(ctx context.Context, d notify.Delivery) (Payload, error) {
	p := Payload{NotificationID: d.ID, Kind: d.Kind, Title: d.Title, Body: d.Body, ItemID: d.ItemID, URL: "/", Tag: "orbit:" + d.ID, Actions: []Action{}}
	if d.ItemID != "" {
		p.URL = "/?item=" + url.QueryEscape(d.ItemID)
		p.Tag = "item:" + d.ItemID
	}
	for _, a := range webPushActions {
		for _, have := range d.Actions {
			if a == have {
				p.Actions = append(p.Actions, Action{Action: a, Title: ActionTitles[a]})
			}
		}
	}
	n, err := s.BadgeCount(ctx, d.UserID)
	p.BadgeCount = n
	return p, err
}

// Send implements notify.Sender for web push.
func (s *Service) Send(ctx context.Context, d notify.Delivery) (string, error) {
	var endpoint, p256dh, authKey string
	err := s.DB.R.QueryRowContext(ctx, `SELECT endpoint, p256dh, auth FROM push_subscriptions WHERE id = ? AND user_id = ?`, d.TargetID, d.UserID).
		Scan(&endpoint, &p256dh, &authKey)
	if errors.Is(err, sql.ErrNoRows) {
		return "", &notify.PermanentError{Reason: "the push subscription was removed"}
	}
	if err != nil {
		return "", err
	}
	p, err := s.BuildPayload(ctx, d)
	if err != nil {
		return "", err
	}
	body, _ := json.Marshal(p)
	urgency := webpush.UrgencyNormal
	if d.Kind == "reminder" || d.Kind == "mention" {
		urgency = webpush.UrgencyHigh
	}
	resp, err := webpush.SendNotificationWithContext(ctx, body, &webpush.Subscription{Endpoint: endpoint, Keys: webpush.Keys{P256dh: p256dh, Auth: authKey}},
		&webpush.Options{HTTPClient: s.Client, Subscriber: s.o.Subject, VAPIDPublicKey: s.public, VAPIDPrivateKey: s.private, TTL: s.TTLSeconds,
			Urgency: urgency})
	if err != nil {
		// Transport errors carry the endpoint URL; keep them out of storage.
		if errors.Is(err, context.DeadlineExceeded) {
			return "", &notify.RetryError{Reason: "the push service timed out"}
		}
		if netpolicy.Refused(err) {
			return "", &notify.PermanentError{Reason: "the push service address is not allowed"}
		}
		var ue *url.Error
		if errors.As(err, &ue) {
			return "", &notify.RetryError{Reason: "the push service is unreachable"}
		}
		return "", &notify.PermanentError{Reason: "the push subscription is invalid"}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8<<10))
	code := resp.StatusCode
	switch {
	case code >= 200 && code < 300:
		_, _ = s.DB.W.ExecContext(ctx, `UPDATE push_subscriptions SET last_used_at = ? WHERE id = ?`, domain.MS(s.Clock.Now()), d.TargetID)
		return "", nil
	case code == http.StatusNotFound || code == http.StatusGone:
		s.expire(ctx, d.TargetID, d.UserID, code)
		return "", &notify.PermanentError{Reason: "the subscription has expired (HTTP " + strconv.Itoa(code) + "); it was removed"}
	case code == http.StatusTooManyRequests || code >= 500:
		return "", &notify.RetryError{Reason: "the push service answered HTTP " + strconv.Itoa(code), After: retryAfter(resp.Header.Get("Retry-After"))}
	}
	return "", &notify.PermanentError{Reason: "the push service refused the message (HTTP " + strconv.Itoa(code) + ")"}
}

// recordSub appends a push_subscription change for its user.
func recordSub(ctx context.Context, tx *store.Tx, now time.Time, id, action, userID string) error {
	return changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindPushSubscription, ID: id, Action: action, OwnerID: userID})
}

// expire removes a subscription the push service no longer knows.
func (s *Service) expire(ctx context.Context, id, userID string, code int) {
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM push_subscriptions WHERE id = ?`, id); err != nil {
			return err
		}
		if err := recordSub(ctx, tx, now, id, changes.Deleted, userID); err != nil {
			return err
		}
		return domain.Audit(ctx, tx, now, "push.subscription.expire", "push_subscription", id, map[string]any{"user_id": userID, "status": code})
	})
	if err != nil {
		s.o.Log.WarnContext(ctx, "push.expire_failed", "subscription_id", id, "err", err)
	}
}

func retryAfter(v string) time.Duration {
	if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		return time.Until(t)
	}
	return 0
}
