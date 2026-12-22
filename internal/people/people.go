// Package people manages the household's people: one human person per user
// (created with the user) and webhook personas, non-human mention targets
// that receive a signed POST of an item when it mentions them.
//
// A handle is the text after @ in item text. Webhook secrets (the signing
// secret and static header values) are sealed with the server's secretbox and
// are returned only once, when a persona is created or its secret rotated.
// Callers without automations.manage see only the origin of a webhook URL,
// since URLs often carry credentials.
package people

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/api"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/changes"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/icons"
	"github.com/aurimasniekis/go-orbit/internal/platform/ids"
	"github.com/aurimasniekis/go-orbit/internal/platform/netpolicy"
	"github.com/aurimasniekis/go-orbit/internal/platform/secretbox"
	"github.com/aurimasniekis/go-orbit/internal/query"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// Kinds.
const (
	KindHuman   = "human"
	KindWebhook = "webhook"
)

// SecretPrefix starts every signing secret.
const SecretPrefix = "whsec_"

// RotationGrace is how long the previous signing secret keeps signing
// deliveries (a second v1 value) after a rotation.
const RotationGrace = 24 * time.Hour

// Limits.
const (
	MaxHeaders     = 10
	MaxHeaderValue = 1024
)

var (
	// HandleRE is the handle grammar (the mention grammar of parse.md).
	HandleRE   = regexp.MustCompile(`^[a-z0-9_](?:[a-z0-9_.-]{0,46}[a-z0-9_])?$`)
	headerRE   = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
	reserved   = []string{"me"}
	badHeaders = []string{"content-type", "content-length", "content-encoding", "host", "user-agent", "connection", "transfer-encoding",
		"te", "trailer", "upgrade", "expect", "keep-alive", "date"}
)

// Person is a human (a user) or a webhook persona.
type Person struct {
	ID          string          `json:"id"`
	Handle      string          `json:"handle" doc:"Mention handle, without @."`
	DisplayName string          `json:"display_name"`
	Kind        string          `json:"kind" enum:"human,webhook"`
	UserID      string          `json:"user_id,omitempty" doc:"The user a human person stands for."`
	Color       string          `json:"color" enum:"neutral,primary,time,location,urgent,mcp" doc:"Avatar colour token."`
	Icon        string          `json:"icon" doc:"Avatar icon: a lucide name or an Iconify name set:name; empty for initials."`
	IconStyle   icons.IconStyle `json:"icon_style" doc:"How the avatar icon is drawn: colour, rotation and flips (the avatar itself keeps color)."`
	Webhook     *PersonWebhook  `json:"webhook" doc:"Webhook settings; null for humans."`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
	Revision    int64           `json:"revision"`
}

// PersonWebhook holds a persona's delivery settings (never its secrets).
type PersonWebhook struct {
	URL string `json:"url" doc:"Destination. Callers without automations.manage see only scheme and host."`
	// URLRedacted is true when URL was shortened to its origin for the caller.
	URLRedacted bool   `json:"url_redacted" doc:"True when url is shortened to scheme and host because you lack automations.manage."`
	Enabled     bool   `json:"enabled" doc:"Disabled personas receive nothing (a 410 response disables a persona)."`
	When        string `json:"when" doc:"Filter expression (find_items language); the persona fires only for matching items. Empty matches every item."`
	// HeaderNames lists static headers; their values are secret.
	HeaderNames    []string   `json:"header_names" doc:"Static headers sent with every delivery. Their values are secret and never returned."`
	DisabledReason string     `json:"disabled_reason,omitempty" doc:"Why Orbit disabled the persona (e.g. the receiver answered 410)."`
	PreviousUntil  *time.Time `json:"previous_secret_expires_at,omitempty" doc:"After a rotation, deliveries are also signed with the previous secret until this time."`
}

// PersonWithSecret is a person with its signing secret, returned once on create and
// on rotation.
type PersonWithSecret struct {
	Person
	Secret string `json:"secret" doc:"Signing secret (whsec_…). Shown only now; store it in the receiver to verify Orbit-Signature. Empty for MCP callers (see secret_notice)."`
	// SecretNotice replaces the secret for MCP callers: secrets never enter
	// an assistant's context.
	SecretNotice string `json:"secret_notice,omitempty" doc:"Set instead of secret for MCP callers: where to get the signing secret."`
}

// PersonInput creates a webhook persona.
type PersonInput struct {
	Handle      string            `json:"handle" minLength:"1" maxLength:"48" doc:"Handle without @: lowercase letters, digits, _, . and -."`
	DisplayName string            `json:"display_name,omitempty" maxLength:"120"`
	Color       string            `json:"color,omitempty" enum:"neutral,primary,time,location,urgent,mcp," doc:"Default mcp."`
	Icon        string            `json:"icon,omitempty" maxLength:"128" doc:"Avatar icon: a lucide name (bot) or any Iconify name set:name (tabler:robot); empty for initials."`
	IconStyle   *icons.IconStyle  `json:"icon_style,omitempty" doc:"How the avatar icon is drawn: colour, rotation and flips. The colour tints the icon only; color stays the avatar colour. Omitted: the default."`
	URL         string            `json:"url" minLength:"1" maxLength:"2048" doc:"Public http(s) URL that receives the POST. Private, loopback and cloud metadata addresses are refused."`
	Enabled     *bool             `json:"enabled,omitempty" doc:"Default true."`
	When        string            `json:"when,omitempty" maxLength:"2000" doc:"Optional filter expression; the persona fires only for items that match it."`
	Headers     map[string]string `json:"headers,omitempty" doc:"Static headers sent with every delivery (e.g. an API key). Values are secret: write-only."`
}

// PersonPatch changes the fields present. Webhook fields are refused for
// human persons.
type PersonPatch struct {
	Handle      *string           `json:"handle,omitempty" minLength:"1" maxLength:"48"`
	DisplayName *string           `json:"display_name,omitempty" maxLength:"120"`
	Color       *string           `json:"color,omitempty" enum:"neutral,primary,time,location,urgent,mcp"`
	Icon        *string           `json:"icon,omitempty" maxLength:"128"`
	IconStyle   *icons.IconStyle  `json:"icon_style,omitempty" doc:"How the avatar icon is drawn: colour, rotation and flips. The colour tints the icon only; color stays the avatar colour. Omitted: unchanged; {} resets it. Sent fields replace the whole style."`
	URL         *string           `json:"url,omitempty" minLength:"1" maxLength:"2048" doc:"Webhook personas only."`
	Enabled     *bool             `json:"enabled,omitempty" doc:"Webhook personas only. Enabling clears disabled_reason."`
	When        *string           `json:"when,omitempty" maxLength:"2000" doc:"Webhook personas only; empty removes the filter."`
	Headers     map[string]string `json:"headers,omitempty" doc:"Webhook personas only. Replaces every static header ({} removes all); values are write-only."`
}

// OwnPersonPatch changes the caller's own human person.
type OwnPersonPatch struct {
	Handle      *string          `json:"handle,omitempty" minLength:"1" maxLength:"48"`
	DisplayName *string          `json:"display_name,omitempty" maxLength:"120"`
	Color       *string          `json:"color,omitempty" enum:"neutral,primary,time,location,urgent,mcp"`
	Icon        *string          `json:"icon,omitempty" maxLength:"128"`
	IconStyle   *icons.IconStyle `json:"icon_style,omitempty" doc:"How the avatar icon is drawn: colour, rotation and flips. The colour tints the icon only; color stays the avatar colour. Omitted: unchanged; {} resets it. Sent fields replace the whole style."`
}

// Service manages people.
type Service struct {
	domain.Deps
	// Box seals webhook secrets.
	Box *secretbox.Box
	// Policy checks webhook URLs when they are saved (deliveries check every
	// connection again).
	Policy netpolicy.Policy
}

// New creates the service.
func New(d domain.Deps, box *secretbox.Box, policy netpolicy.Policy) *Service {
	return &Service{Deps: d, Box: box, Policy: policy}
}

// row is a people row with its sealed columns.
type row struct {
	Person
	headersEnc, secretEnc, prevEnc sql.NullString
	prevUntil                      sql.NullInt64
}

const cols = `id, handle, display_name, kind, coalesce(user_id, ''), color, icon, icon_style, webhook_url, webhook_enabled, webhook_when, header_names,
	headers_enc, secret_enc, prev_secret_enc, prev_secret_until, disabled_reason, created_at, updated_at, revision`

func scan(sc store.Scanner) (*row, error) {
	var r row
	var webURL, when, names, reason, style string
	var enabled bool
	var created, updated int64
	if err := sc.Scan(&r.ID, &r.Handle, &r.DisplayName, &r.Kind, &r.UserID, &r.Color, &r.Icon, &style, &webURL, &enabled, &when, &names,
		&r.headersEnc, &r.secretEnc, &r.prevEnc, &r.prevUntil, &reason, &created, &updated, &r.Revision); err != nil {
		return nil, err
	}
	r.CreatedAt, r.UpdatedAt = domain.FromMS(created), domain.FromMS(updated)
	r.IconStyle = icons.DecodeStyle(style)
	if r.Kind == KindWebhook {
		w := &PersonWebhook{URL: webURL, Enabled: enabled, When: when, HeaderNames: []string{}, DisabledReason: reason}
		_ = json.Unmarshal([]byte(names), &w.HeaderNames)
		if r.prevUntil.Valid {
			w.PreviousUntil = domain.FromNullMS(r.prevUntil)
		}
		r.Webhook = w
	}
	return &r, nil
}

// view returns the person as the caller may see it.
func view(ctx context.Context, r *row, now time.Time) Person {
	p := r.Person
	if p.Webhook != nil {
		w := *p.Webhook
		w.HeaderNames = slices.Clone(w.HeaderNames)
		if w.PreviousUntil != nil && !w.PreviousUntil.After(now) {
			w.PreviousUntil = nil
		}
		w.URLRedacted = false
		if !auth.FromContext(ctx).Can(auth.PermAutomate) {
			w.URL, w.URLRedacted = Origin(w.URL), true
		}
		p.Webhook = &w
	}
	return p
}

// Origin returns scheme://host of a URL, with "/…" when it had more.
func Origin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	o := u.Scheme + "://" + u.Host
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		o += "/…"
	}
	return o
}

func (s *Service) get(ctx context.Context, q store.Execer, idOrHandle string) (*row, error) {
	key := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(idOrHandle), "@"))
	var r *row
	var err error
	switch {
	case key == "me":
		uid, _ := domain.Viewer(ctx)
		r, err = scan(q.QueryRowContext(ctx, `SELECT `+cols+` FROM people WHERE user_id = ?`, uid))
	case ids.Valid(ids.Person, key):
		r, err = scan(q.QueryRowContext(ctx, `SELECT `+cols+` FROM people WHERE id = ?`, key))
	default:
		r, err = scan(q.QueryRowContext(ctx, `SELECT `+cols+` FROM people WHERE handle = ?`, key))
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFound("person")
	}
	return r, err
}

// Get returns a person by id, handle or "me" (the caller's human person).
func (s *Service) Get(ctx context.Context, idOrHandle string) (*Person, error) {
	r, err := s.get(ctx, s.DB.R, idOrHandle)
	if err != nil {
		return nil, err
	}
	p := view(ctx, r, s.Clock.Now())
	return &p, nil
}

// ListParams filter List.
type ListParams struct {
	Kind   string
	Prefix string
}

// List returns people ordered by kind (humans first) and handle.
func (s *Service) List(ctx context.Context, p ListParams) ([]Person, error) {
	where, args := []string{"1"}, []any{}
	if p.Kind != "" {
		where, args = append(where, "kind = ?"), append(args, p.Kind)
	}
	if p.Prefix != "" {
		r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
		where = append(where, `(handle LIKE ? ESCAPE '\' OR lower(display_name) LIKE ? ESCAPE '\')`)
		pre := r.Replace(strings.ToLower(strings.TrimPrefix(p.Prefix, "@"))) + "%"
		args = append(args, pre, pre)
	}
	rows, err := store.Query(ctx, s.DB.R, scan, `SELECT `+cols+` FROM people WHERE `+strings.Join(where, " AND ")+
		` ORDER BY kind, handle`, args...)
	if err != nil {
		return nil, err
	}
	now := s.Clock.Now()
	out := make([]Person, len(rows))
	for i, r := range rows {
		out[i] = view(ctx, r, now)
	}
	return out, nil
}

// ---------- validation ----------

// NormalizeHandle strips @ and lower-cases.
func NormalizeHandle(h string) string {
	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(h), "@"))
}

func validHandle(v *domain.Validator, h string) {
	switch {
	case !HandleRE.MatchString(h):
		v.Add("handle", "use 1-48 lowercase letters, digits, _, . or -, starting and ending with a letter, digit or _")
	case slices.Contains(reserved, h):
		v.Add("handle", "%q is reserved", h)
	}
}

func validLook(v *domain.Validator, display, color, icon string) {
	if len([]rune(display)) > 120 {
		v.Add("display_name", "must be at most 120 characters")
	}
	if !domain.ValidColor(color) {
		v.Add("color", "must be one of %s", strings.Join(domain.Colors, ", "))
	}
	if !icons.ValidName(icon) {
		v.Add("icon", icons.Message)
	}
}

// CheckURL validates a webhook destination against the network policy.
func (s *Service) CheckURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || len(raw) > 2048 {
		return domain.Invalid("url", "must be an absolute http or https URL")
	}
	if u.User != nil {
		return domain.Invalid("url", "must not contain a user name or password; use headers for credentials")
	}
	if err := s.Policy.CheckURL(u); err != nil {
		return domain.Invalid("url", "points to a private, local or cloud metadata address, which webhooks may not reach")
	}
	return nil
}

func whenError(err error) error {
	var qe *query.Error
	if errors.As(err, &qe) {
		return api.Errorf(http.StatusUnprocessableEntity, "invalid_filter", "when: "+qe.Message).
			WithFields(api.Field("when", qe.Message)).WithPosition(qe.Position)
	}
	return err
}

// cleanHeaders validates static headers and returns them with canonical
// names, plus the sorted names.
func cleanHeaders(in map[string]string) (map[string]string, []string, error) {
	var v domain.Validator
	out := map[string]string{}
	if len(in) > MaxHeaders {
		v.Add("headers", "at most %d headers", MaxHeaders)
	}
	for k, val := range in {
		name := http.CanonicalHeaderKey(strings.TrimSpace(k))
		low := strings.ToLower(name)
		switch {
		case !headerRE.MatchString(name):
			v.Add("headers", "%q is not a valid header name", k)
		case slices.Contains(badHeaders, low) || strings.HasPrefix(low, "orbit-") || strings.HasPrefix(low, "proxy-"):
			v.Add("headers", "%s is set by Orbit and cannot be overridden", name)
		case len(val) > MaxHeaderValue || strings.ContainsAny(val, "\r\n\x00"):
			v.Add("headers", "the value of %s must be one line of at most %d bytes", name, MaxHeaderValue)
		}
		if _, dup := out[name]; dup {
			v.Add("headers", "%s is given twice", name)
		}
		out[name] = val
	}
	if err := v.Err(); err != nil {
		return nil, nil, err
	}
	names := make([]string, 0, len(out))
	for k := range out {
		names = append(names, k)
	}
	slices.Sort(names)
	return out, names, nil
}

func newSecret() string {
	return SecretPrefix + base64.RawURLEncoding.EncodeToString(secretbox.Random(32))
}

func jsonText(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func record(ctx context.Context, tx *store.Tx, now time.Time, action, id string) error {
	return changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindPerson, ID: id, Action: action})
}

func uniqueErr(err error) error {
	if domain.IsUnique(err) {
		return domain.Invalid("handle", "this handle is already taken")
	}
	return err
}

// ---------- webhook personas ----------

// Create adds a webhook persona and returns it with its new signing secret.
func (s *Service) Create(ctx context.Context, in PersonInput) (*PersonWithSecret, error) {
	in.Handle = NormalizeHandle(in.Handle)
	in.DisplayName = strings.TrimSpace(in.DisplayName)
	if in.DisplayName == "" {
		in.DisplayName = in.Handle
	}
	if in.Color == "" {
		in.Color = "mcp"
	}
	in.URL = strings.TrimSpace(in.URL)
	var v domain.Validator
	validHandle(&v, in.Handle)
	validLook(&v, in.DisplayName, in.Color, in.Icon)
	domain.CheckIconStyle(&v, in.IconStyle)
	if err := v.Err(); err != nil {
		return nil, err
	}
	if err := s.CheckURL(in.URL); err != nil {
		return nil, err
	}
	if err := query.Validate(in.When); err != nil {
		return nil, whenError(err)
	}
	headers, names, err := cleanHeaders(in.Headers)
	if err != nil {
		return nil, err
	}
	enabled := in.Enabled == nil || *in.Enabled
	secret := newSecret()
	var id string
	err = s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		id = ids.NewAt(ids.Person, now)
		var hdrEnc any
		if len(headers) > 0 {
			enc, err := s.Box.Seal(secretbox.WebhookHeaders, id, jsonText(headers))
			if err != nil {
				return err
			}
			hdrEnc = enc
		}
		secretEnc, err := s.Box.Seal(secretbox.WebhookSecret, id, secret)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO people(id, handle, display_name, kind, color, icon, icon_style, webhook_url, webhook_enabled, webhook_when,
			header_names, headers_enc, secret_enc, created_at, updated_at) VALUES (?, ?, ?, 'webhook', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, in.Handle, in.DisplayName, in.Color, in.Icon, domain.IconStyleOr(in.IconStyle, icons.IconStyle{}).Encode(), in.URL, enabled, strings.TrimSpace(in.When), jsonText(names), hdrEnc,
			secretEnc, domain.MS(now), domain.MS(now)); err != nil {
			return uniqueErr(err)
		}
		if err := domain.Audit(ctx, tx, now, "person.create", "person", id, map[string]any{"handle": in.Handle, "kind": KindWebhook,
			"header_names": names}); err != nil {
			return err
		}
		return record(ctx, tx, now, changes.Created, id)
	})
	if err != nil {
		return nil, err
	}
	p, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return &PersonWithSecret{Person: *p, Secret: secret}, nil
}

// Update changes a person (any kind; webhook fields only for personas).
func (s *Service) Update(ctx context.Context, idOrHandle string, rev int64, in PersonPatch) (*Person, error) {
	var id string
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		cur, err := s.get(ctx, tx, idOrHandle)
		if err != nil {
			return err
		}
		id = cur.ID
		if err := domain.CheckRevision(rev, cur.Revision); err != nil {
			return err
		}
		if cur.Kind == KindHuman && (in.URL != nil || in.Enabled != nil || in.When != nil || in.Headers != nil) {
			return domain.Invalid("kind", "url, enabled, when and headers apply to webhook personas only")
		}
		return s.update(ctx, tx, now, cur, in)
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// UpdateOwn changes the caller's own human person.
func (s *Service) UpdateOwn(ctx context.Context, rev int64, in OwnPersonPatch) (*Person, error) {
	var id string
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		cur, err := s.get(ctx, tx, "me")
		if err != nil {
			return err
		}
		id = cur.ID
		if err := domain.CheckRevision(rev, cur.Revision); err != nil {
			return err
		}
		return s.update(ctx, tx, now, cur, PersonPatch{Handle: in.Handle, DisplayName: in.DisplayName, Color: in.Color, Icon: in.Icon, IconStyle: in.IconStyle})
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

func (s *Service) update(ctx context.Context, tx *store.Tx, now time.Time, cur *row, in PersonPatch) error {
	next := cur.Person
	var changed []string
	if in.Handle != nil {
		next.Handle = NormalizeHandle(*in.Handle)
		changed = append(changed, "handle")
	}
	if in.DisplayName != nil {
		next.DisplayName = strings.TrimSpace(*in.DisplayName)
		if next.DisplayName == "" {
			next.DisplayName = next.Handle
		}
		changed = append(changed, "display_name")
	}
	if in.Color != nil {
		next.Color = *in.Color
		changed = append(changed, "color")
	}
	if in.Icon != nil {
		next.Icon = *in.Icon
		changed = append(changed, "icon")
	}
	if in.IconStyle != nil {
		next.IconStyle = *in.IconStyle
		changed = append(changed, "icon_style")
	}
	var v domain.Validator
	validHandle(&v, next.Handle)
	validLook(&v, next.DisplayName, next.Color, next.Icon)
	domain.CheckIconStyle(&v, in.IconStyle)
	if err := v.Err(); err != nil {
		return err
	}
	w := PersonWebhook{}
	if cur.Webhook != nil {
		w = *cur.Webhook
	}
	hdrEnc, names := cur.headersEnc, w.HeaderNames
	if in.URL != nil {
		w.URL = strings.TrimSpace(*in.URL)
		if err := s.CheckURL(w.URL); err != nil {
			return err
		}
		changed = append(changed, "url")
	}
	if in.Enabled != nil {
		w.Enabled = *in.Enabled
		if w.Enabled {
			w.DisabledReason = ""
		}
		changed = append(changed, "enabled")
	}
	if in.When != nil {
		w.When = strings.TrimSpace(*in.When)
		if err := query.Validate(w.When); err != nil {
			return whenError(err)
		}
		changed = append(changed, "when")
	}
	if in.Headers != nil {
		headers, n, err := cleanHeaders(in.Headers)
		if err != nil {
			return err
		}
		names = n
		hdrEnc = sql.NullString{}
		if len(headers) > 0 {
			enc, err := s.Box.Seal(secretbox.WebhookHeaders, cur.ID, jsonText(headers))
			if err != nil {
				return err
			}
			hdrEnc = sql.NullString{String: enc, Valid: true}
		}
		changed = append(changed, "headers")
	}
	if names == nil {
		names = []string{}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE people SET handle = ?, display_name = ?, color = ?, icon = ?, icon_style = ?, webhook_url = ?, webhook_enabled = ?,
		webhook_when = ?, header_names = ?, headers_enc = ?, disabled_reason = ?, updated_at = ?, revision = revision + 1 WHERE id = ?`,
		next.Handle, next.DisplayName, next.Color, next.Icon, next.IconStyle.Encode(), w.URL, w.Enabled, w.When, jsonText(names), hdrEnc, w.DisabledReason,
		domain.MS(now), cur.ID); err != nil {
		return uniqueErr(err)
	}
	if err := domain.Audit(ctx, tx, now, "person.update", "person", cur.ID, map[string]any{"fields": changed}); err != nil {
		return err
	}
	return record(ctx, tx, now, changes.Updated, cur.ID)
}

// Delete removes a webhook persona and its deliveries. Human persons go with
// their user.
func (s *Service) Delete(ctx context.Context, idOrHandle string, rev int64) error {
	return s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		cur, err := s.get(ctx, tx, idOrHandle)
		if err != nil {
			return err
		}
		if err := domain.CheckRevision(rev, cur.Revision); err != nil {
			return err
		}
		if cur.Kind == KindHuman {
			return domain.Conflict("a user's person is removed with the user; it cannot be deleted on its own")
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM people WHERE id = ?`, cur.ID); err != nil {
			return err
		}
		if err := domain.Audit(ctx, tx, now, "person.delete", "person", cur.ID, map[string]any{"handle": cur.Handle}); err != nil {
			return err
		}
		return record(ctx, tx, now, changes.Deleted, cur.ID)
	})
}

// RotateSecret replaces a persona's signing secret and returns the new one.
// The previous secret keeps signing (as a second v1 value) for RotationGrace.
func (s *Service) RotateSecret(ctx context.Context, idOrHandle string, rev int64) (*PersonWithSecret, error) {
	secret := newSecret()
	var id string
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		cur, err := s.get(ctx, tx, idOrHandle)
		if err != nil {
			return err
		}
		id = cur.ID
		if err := domain.CheckRevision(rev, cur.Revision); err != nil {
			return err
		}
		if cur.Kind != KindWebhook {
			return domain.Conflict("only webhook personas have a signing secret")
		}
		// The previous secret keeps signing during the grace period, unless it
		// cannot be read any more (the server key was replaced).
		var prev, until any
		if old, err := s.Box.Open(secretbox.WebhookSecret, id, cur.secretEnc.String); err == nil {
			enc, err := s.Box.Seal(secretbox.WebhookPrevSecret, id, old)
			if err != nil {
				return err
			}
			prev, until = enc, domain.MS(now.Add(RotationGrace))
		}
		secretEnc, err := s.Box.Seal(secretbox.WebhookSecret, id, secret)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE people SET secret_enc = ?, prev_secret_enc = ?, prev_secret_until = ?, updated_at = ?,
			revision = revision + 1 WHERE id = ?`, secretEnc, prev, until, domain.MS(now), id); err != nil {
			return err
		}
		if err := domain.Audit(ctx, tx, now, "person.rotate_secret", "person", id, nil); err != nil {
			return err
		}
		return record(ctx, tx, now, changes.Updated, id)
	})
	if err != nil {
		return nil, err
	}
	p, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return &PersonWithSecret{Person: *p, Secret: secret}, nil
}

// DisableTx turns a persona off (the receiver answered 410 Gone).
func (s *Service) DisableTx(ctx context.Context, tx *store.Tx, now time.Time, id, reason string) error {
	res, err := tx.ExecContext(ctx, `UPDATE people SET webhook_enabled = 0, disabled_reason = ?, updated_at = ?, revision = revision + 1
		WHERE id = ? AND kind = 'webhook' AND webhook_enabled = 1`, reason, domain.MS(now), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	if err := domain.Audit(ctx, tx, now, "person.disable", "person", id, map[string]any{"reason": reason}); err != nil {
		return err
	}
	return record(ctx, tx, now, changes.Updated, id)
}

// ---------- humans ----------

// humanHandle derives a handle from a username.
func humanHandle(username string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(username) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '.', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	h := strings.Trim(b.String(), ".-")
	if len(h) > 40 {
		h = strings.Trim(h[:40], ".-")
	}
	if h == "" || slices.Contains(reserved, h) {
		h = "user" + h
	}
	return h
}

// CreateHumanTx creates the human person of a new user (auth hook).
func (s *Service) CreateHumanTx(ctx context.Context, tx *store.Tx, now time.Time, u auth.User) error {
	base := humanHandle(u.Username)
	handle := base
	for n := 2; ; n++ {
		var taken int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM people WHERE handle = ?`, handle).Scan(&taken); err != nil {
			return err
		}
		if taken == 0 {
			break
		}
		handle = base + "-" + strconv.Itoa(n)
	}
	name := strings.TrimSpace(u.DisplayName)
	if name == "" {
		name = u.Username
	}
	id := ids.NewAt(ids.Person, now)
	if _, err := tx.ExecContext(ctx, `INSERT INTO people(id, handle, display_name, kind, user_id, color, created_at, updated_at)
		VALUES (?, ?, ?, 'human', ?, 'primary', ?, ?)`, id, handle, name, u.ID, domain.MS(now), domain.MS(now)); err != nil {
		return err
	}
	if err := domain.Audit(ctx, tx, now, "person.create", "person", id, map[string]any{"handle": handle, "kind": KindHuman, "user_id": u.ID}); err != nil {
		return err
	}
	return record(ctx, tx, now, changes.Created, id)
}

// EnsureHumans creates the missing human persons (users created before
// people existed, or by another process). It runs at start.
func (s *Service) EnsureHumans(ctx context.Context) error {
	return s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		users, err := store.Query(ctx, tx, func(sc store.Scanner) (auth.User, error) {
			var u auth.User
			return u, sc.Scan(&u.ID, &u.Username, &u.DisplayName)
		}, `SELECT id, username, display_name FROM users WHERE id NOT IN (SELECT user_id FROM people WHERE user_id IS NOT NULL) ORDER BY created_at, id`)
		if err != nil {
			return err
		}
		for _, u := range users {
			if err := s.CreateHumanTx(ctx, tx, now, u); err != nil {
				return err
			}
		}
		return nil
	})
}

// ---------- lookups for mentions and delivery ----------

// Target is a mentioned person, as needed to dispatch a mention.
type Target struct {
	ID, Handle, DisplayName, Kind, UserID string
	Enabled                               bool
	When                                  string
}

// ResolveTx returns the people with these handles.
func ResolveTx(ctx context.Context, q store.Execer, handles []string) ([]Target, error) {
	if len(handles) == 0 {
		return nil, nil
	}
	args := make([]any, len(handles))
	for i, h := range handles {
		args[i] = h
	}
	return store.Query(ctx, q, scanTarget, `SELECT id, handle, display_name, kind, coalesce(user_id, ''), webhook_enabled, webhook_when FROM people
		WHERE handle IN (`+store.Placeholders(len(args))+`) ORDER BY handle`, args...)
}

// ByUser returns a user's human person (nil when there is none).
func ByUser(ctx context.Context, q store.Execer, userID string) (*Target, error) {
	t, err := scanTarget(q.QueryRowContext(ctx, `SELECT id, handle, display_name, kind, coalesce(user_id, ''), webhook_enabled, webhook_when
		FROM people WHERE user_id = ?`, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func scanTarget(sc store.Scanner) (Target, error) {
	var t Target
	return t, sc.Scan(&t.ID, &t.Handle, &t.DisplayName, &t.Kind, &t.UserID, &t.Enabled, &t.When)
}

// Destination is everything needed to send to a persona. It holds secrets:
// never log or return it.
type Destination struct {
	PersonID, Handle, DisplayName, URL string
	Enabled                            bool
	// Secrets sign deliveries: the current secret first, then the previous
	// one during the rotation grace period.
	Secrets []string
	// Headers are the static headers with their (secret) values.
	Headers map[string]string
}

// String never reveals secrets.
func (d *Destination) String() string { return "destination(" + d.PersonID + ")" }

// Destination loads and unseals a webhook persona's delivery settings.
func (s *Service) Destination(ctx context.Context, q store.Execer, idOrHandle string) (*Destination, error) {
	r, err := s.get(ctx, q, idOrHandle)
	if err != nil {
		return nil, err
	}
	if r.Kind != KindWebhook {
		return nil, domain.Conflict("%s is a person, not a webhook persona", r.Handle)
	}
	d := &Destination{PersonID: r.ID, Handle: r.Handle, DisplayName: r.DisplayName, URL: r.Webhook.URL, Enabled: r.Webhook.Enabled,
		Headers: map[string]string{}}
	sec, err := s.Box.Open(secretbox.WebhookSecret, r.ID, r.secretEnc.String)
	if err != nil {
		return nil, err
	}
	d.Secrets = []string{sec}
	if r.prevEnc.Valid && r.prevUntil.Valid && r.prevUntil.Int64 > domain.MS(s.Clock.Now()) {
		if prev, err := s.Box.Open(secretbox.WebhookPrevSecret, r.ID, r.prevEnc.String); err == nil {
			d.Secrets = append(d.Secrets, prev)
		}
	}
	if r.headersEnc.Valid {
		b, err := s.Box.Open(secretbox.WebhookHeaders, r.ID, r.headersEnc.String)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(b), &d.Headers); err != nil {
			return nil, err
		}
	}
	return d, nil
}
