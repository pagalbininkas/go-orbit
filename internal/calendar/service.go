package calendar

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/api"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/changes"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/items"
	"github.com/aurimasniekis/go-orbit/internal/platform/ids"
	"github.com/aurimasniekis/go-orbit/internal/platform/netpolicy"
	"github.com/aurimasniekis/go-orbit/internal/platform/secretbox"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// KindAccount is the change-feed kind of calendar accounts.
const KindAccount = changes.KindCalendarAccount

// Account states.
const (
	StatusActive      = "active"
	StatusNeedsReauth = "needs_reauth"
)

// Link states.
const (
	StatePending  = "pending"
	StateSynced   = "synced"
	StateError    = "error"
	StateDeleting = "deleting"
)

// Options configure the service.
type Options struct {
	Box    *secretbox.Box
	Policy netpolicy.Policy
	Items  *items.Service
	Build  BuildOptions
	// MaxAttempts bounds retries of a failing write before the link goes to
	// error.
	MaxAttempts int
	Google      GoogleConfig
	Log         *slog.Logger
	// Timeout bounds each remote request (default 20 s).
	Timeout time.Duration
}

// Service manages calendar accounts and item links, and runs the sync worker.
type Service struct {
	domain.Deps
	o      Options
	client *http.Client
	tokens *tokenCache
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
		o.MaxAttempts = 8
	}
	if o.Timeout <= 0 {
		o.Timeout = 20 * time.Second
	}
	return &Service{Deps: d, o: o, client: o.Policy.Client(o.Timeout), tokens: &tokenCache{}}
}

// GoogleConfigured reports whether Google accounts can be connected.
func (s *Service) GoogleConfigured() bool { return s.o.Google.Configured() }

// ---------- accounts ----------

// Account is a connected calendar account. Credentials are never returned.
type Account struct {
	ID                  string     `json:"id" doc:"Account id (cal_…)."`
	Provider            string     `json:"provider" enum:"caldav,google"`
	DisplayName         string     `json:"display_name"`
	ServerURL           string     `json:"server_url,omitempty" doc:"CalDAV: the server URL as entered."`
	Username            string     `json:"username" doc:"CalDAV: the user name; Google: the account's e-mail address."`
	DefaultCalendarID   string     `json:"default_calendar_id" doc:"Calendar promote-item uses when none is given."`
	DefaultCalendarName string     `json:"default_calendar_name"`
	Calendars           []Calendar `json:"calendars" doc:"Writable event calendars as of the last check; list-calendar-account-calendars refreshes them."`
	Status              string     `json:"status" enum:"active,needs_reauth" doc:"needs_reauth: the provider refused the credentials; nothing is written until the account is updated (CalDAV) or reconnected (Google)."`
	LastError           string     `json:"last_error,omitempty" doc:"The last account-level failure, sanitised."`
	LastCheckedAt       *time.Time `json:"last_checked_at" nullable:"true" doc:"When the calendars were last read from the provider."`
	Links               int        `json:"links" doc:"Items promoted into this account."`
	CreatedAt           time.Time  `json:"created_at"`
	UpdatedAt           time.Time  `json:"updated_at"`
	Revision            int64      `json:"revision"`
}

type accountRow struct {
	Account
	userID, homeURL, credEnc string
}

const accountCols = `a.id, a.user_id, a.provider, a.display_name, a.server_url, a.home_url, a.username, a.credentials_enc, a.default_calendar_id,
	a.default_calendar_name, a.calendars_json, a.status, a.last_error, a.last_checked_at, a.created_at, a.updated_at, a.revision,
	(SELECT count(*) FROM calendar_links l WHERE l.account_id = a.id)`

func scanAccount(sc store.Scanner) (*accountRow, error) {
	var r accountRow
	var cals string
	var checked sql.NullInt64
	var created, updated int64
	if err := sc.Scan(&r.ID, &r.userID, &r.Provider, &r.DisplayName, &r.ServerURL, &r.homeURL, &r.Username, &r.credEnc, &r.DefaultCalendarID,
		&r.DefaultCalendarName, &cals, &r.Status, &r.LastError, &checked, &created, &updated, &r.Revision, &r.Links); err != nil {
		return nil, err
	}
	r.Calendars = []Calendar{}
	_ = json.Unmarshal([]byte(cals), &r.Calendars)
	r.LastCheckedAt = domain.FromNullMS(checked)
	r.CreatedAt, r.UpdatedAt = domain.FromMS(created), domain.FromMS(updated)
	return &r, nil
}

// owner returns the caller's user id; the system principal sees every
// account.
func owner(ctx context.Context) (uid string, all bool) { return domain.Viewer(ctx) }

func (s *Service) get(ctx context.Context, q store.Execer, id string) (*accountRow, error) {
	uid, all := owner(ctx)
	r, err := scanAccount(q.QueryRowContext(ctx, `SELECT `+accountCols+` FROM calendar_accounts a WHERE a.id = ? AND (a.user_id = ? OR ?)`, id, uid, all))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFound("calendar account")
	}
	return r, err
}

// List returns the caller's accounts, oldest first.
func (s *Service) List(ctx context.Context) ([]Account, error) {
	uid, _ := owner(ctx)
	rows, err := store.Query(ctx, s.DB.R, scanAccount, `SELECT `+accountCols+` FROM calendar_accounts a WHERE a.user_id = ? ORDER BY a.created_at, a.id`, uid)
	if err != nil {
		return nil, err
	}
	out := make([]Account, len(rows))
	for i, r := range rows {
		out[i] = r.Account
	}
	return out, nil
}

// Get returns one of the caller's accounts.
func (s *Service) Get(ctx context.Context, id string) (*Account, error) {
	r, err := s.get(ctx, s.DB.R, id)
	if err != nil {
		return nil, err
	}
	return &r.Account, nil
}

func credAAD(id string) string { return "calendar_account|" + id + "|credentials" }

func jsonText(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func recordAccount(ctx context.Context, tx *store.Tx, now time.Time, action, id, userID string) error {
	return changes.Record(ctx, tx, now, changes.Change{Kind: KindAccount, ID: id, Action: action, OwnerID: userID})
}

// CalDAVAccountInput connects a CalDAV account.
type CalDAVAccountInput struct {
	DisplayName       string `json:"display_name,omitempty" maxLength:"100" doc:"Defaults to the server's host name."`
	ServerURL         string `json:"server_url" minLength:"1" maxLength:"2048" doc:"The CalDAV server (e.g. https://caldav.icloud.com, https://caldav.fastmail.com, https://cloud.example.com/remote.php/dav). The calendars are discovered through /.well-known/caldav and the user's calendar home."`
	Username          string `json:"username" minLength:"1" maxLength:"256"`
	Password          string `json:"password" minLength:"1" maxLength:"1024" writeOnly:"true" doc:"App password (write-only: stored encrypted, never returned)."`
	DefaultCalendarID string `json:"default_calendar_id,omitempty" maxLength:"1024" doc:"Calendar to use when promote-item names none (default: the first one found)."`
}

// AccountPatch changes an account. Server URL, user name and password apply
// to CalDAV accounts; changing any of them checks the account again.
type AccountPatch struct {
	DisplayName       *string `json:"display_name,omitempty" minLength:"1" maxLength:"100"`
	DefaultCalendarID *string `json:"default_calendar_id,omitempty" minLength:"1" maxLength:"1024" doc:"One of the account's calendars."`
	ServerURL         *string `json:"server_url,omitempty" minLength:"1" maxLength:"2048" doc:"CalDAV only."`
	Username          *string `json:"username,omitempty" minLength:"1" maxLength:"256" doc:"CalDAV only."`
	Password          *string `json:"password,omitempty" minLength:"1" maxLength:"1024" writeOnly:"true" doc:"CalDAV only; write-only."`
}

// checkServerURL validates a CalDAV server URL against the network policy.
func (s *Service) checkServerURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || len(raw) > 2048 {
		return "", domain.Invalid("server_url", "must be an absolute http or https URL")
	}
	if u.User != nil {
		return "", domain.Invalid("server_url", "must not contain a user name or password; use the username and password fields")
	}
	if err := s.o.Policy.CheckURL(u); err != nil {
		return "", domain.Invalid("server_url", "points to a private, local or cloud metadata address; private ranges can be allowed with calendar.allowed_cidrs")
	}
	if u.Scheme == "http" && !localServer(u.Hostname()) {
		return "", domain.Invalid("server_url", "must use https: the password would cross the internet unencrypted (plain http is accepted only for servers on the local network)")
	}
	return raw, nil
}

// localServer reports whether host names a server on the local network:
// a loopback or private address, localhost, a single-label name or a
// .local, .lan, .home.arpa or .internal name. Only these may be reached
// over plain http with the account password.
func localServer(host string) bool {
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.IsLoopback() || ip.IsPrivate()
	}
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	if h == "localhost" || !strings.Contains(h, ".") {
		return true
	}
	for _, suffix := range []string{".localhost", ".local", ".lan", ".home.arpa", ".internal"} {
		if strings.HasSuffix(h, suffix) {
			return true
		}
	}
	return false
}

// discoveryError turns a failed discovery into a field error.
func discoveryError(err error) error {
	if errorKind(err) == KindAuth {
		return domain.Invalid("password", "the server refused this user name and password (HTTP 401); use an app password")
	}
	return domain.Invalid("server_url", "%s", safeMessage(err))
}

func pickCalendar(id string, cals []Calendar) (Calendar, bool) {
	if id == "" {
		for _, c := range cals {
			if c.Primary {
				return c, true
			}
		}
		if len(cals) > 0 {
			return cals[0], true
		}
		return Calendar{}, false
	}
	i := slices.IndexFunc(cals, func(c Calendar) bool { return c.ID == id })
	if i < 0 {
		return Calendar{}, false
	}
	return cals[i], true
}

func hostOf(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
		return u.Hostname()
	}
	return "CalDAV"
}

// CreateCalDAV checks the credentials, discovers the calendars and stores
// the account with its password sealed.
func (s *Service) CreateCalDAV(ctx context.Context, in CalDAVAccountInput) (*Account, error) {
	p := auth.FromContext(ctx)
	if p.Kind == auth.KindSystem || p.UserID == "" {
		return nil, domain.Conflict("calendar accounts belong to a user")
	}
	var v domain.Validator
	in.DisplayName, in.Username = strings.TrimSpace(in.DisplayName), strings.TrimSpace(in.Username)
	if in.Username == "" {
		v.Add("username", "must not be empty")
	}
	if in.Password == "" {
		v.Add("password", "must not be empty")
	}
	if err := v.Err(); err != nil {
		return nil, err
	}
	serverURL, err := s.checkServerURL(in.ServerURL)
	if err != nil {
		return nil, err
	}
	disc, err := DiscoverCalDAV(ctx, s.client, s.o.Policy, serverURL, in.Username, in.Password)
	if err != nil {
		return nil, discoveryError(err)
	}
	if len(disc.Calendars) == 0 {
		return nil, domain.Invalid("server_url", "no event calendars were found for this account")
	}
	def, ok := pickCalendar(in.DefaultCalendarID, disc.Calendars)
	if !ok {
		return nil, domain.Invalid("default_calendar_id", "is not one of the account's calendars")
	}
	if in.DisplayName == "" {
		in.DisplayName = hostOf(serverURL)
	}
	var id string
	err = s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		id = ids.NewAt(ids.CalAccount, now)
		if _, err := tx.ExecContext(ctx, `INSERT INTO calendar_accounts(id, user_id, provider, display_name, server_url, home_url, username, credentials_enc,
			default_calendar_id, default_calendar_name, calendars_json, last_checked_at, created_at, updated_at) VALUES (?, ?, 'caldav', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, p.UserID, in.DisplayName, serverURL, disc.HomeURL, in.Username, s.o.Box.Seal([]byte(in.Password), credAAD(id)), def.ID, def.Name,
			jsonText(disc.Calendars), domain.MS(now), domain.MS(now), domain.MS(now)); err != nil {
			if domain.IsForeignKey(err) {
				return domain.Conflict("calendar accounts belong to a user")
			}
			return err
		}
		if err := domain.Audit(ctx, tx, now, "calendar.account.create", "calendar_account", id, map[string]any{"provider": ProviderCalDAV,
			"server_host": hostOf(serverURL), "calendars": len(disc.Calendars)}); err != nil {
			return err
		}
		return recordAccount(ctx, tx, now, changes.Created, id, p.UserID)
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// Update changes an account. New CalDAV credentials or a new server URL are
// checked first; a successful check makes the account active again and
// retries its queued event writes.
func (s *Service) Update(ctx context.Context, id string, rev int64, in AccountPatch) (*Account, error) {
	cur, err := s.get(ctx, s.DB.R, id)
	if err != nil {
		return nil, err
	}
	credChange := in.ServerURL != nil || in.Username != nil || in.Password != nil
	if credChange && cur.Provider != ProviderCalDAV {
		return nil, domain.Invalid("server_url", "only CalDAV accounts have a server URL, user name and password; reconnect Google accounts instead")
	}
	var disc *Discovery
	serverURL, username, password := cur.ServerURL, cur.Username, ""
	if credChange {
		if in.ServerURL != nil {
			if serverURL, err = s.checkServerURL(*in.ServerURL); err != nil {
				return nil, err
			}
		}
		if in.Username != nil {
			username = strings.TrimSpace(*in.Username)
		}
		if in.Password != nil {
			password = *in.Password
		} else {
			b, err := s.o.Box.Open(cur.credEnc, credAAD(cur.ID))
			if err != nil {
				return nil, domain.Invalid("password", "the stored password cannot be read (was secrets.key changed?); enter it again")
			}
			password = string(b)
		}
		if disc, err = DiscoverCalDAV(ctx, s.client, s.o.Policy, serverURL, username, password); err != nil {
			return nil, discoveryError(err)
		}
	}
	cals := cur.Calendars
	if disc != nil {
		cals = disc.Calendars
	}
	defID := cur.DefaultCalendarID
	if in.DefaultCalendarID != nil {
		defID = *in.DefaultCalendarID
	}
	def, ok := pickCalendar(defID, cals)
	if !ok {
		if in.DefaultCalendarID != nil {
			return nil, domain.Invalid("default_calendar_id", "is not one of the account's calendars")
		}
		def, _ = pickCalendar("", cals)
	}
	display := cur.DisplayName
	if in.DisplayName != nil {
		display = strings.TrimSpace(*in.DisplayName)
		if display == "" {
			return nil, domain.Invalid("display_name", "must not be empty")
		}
	}
	err = s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		latest, err := s.get(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := domain.CheckRevision(rev, latest.Revision); err != nil {
			return err
		}
		fields := []string{}
		for name, set := range map[string]bool{"display_name": in.DisplayName != nil, "default_calendar_id": in.DefaultCalendarID != nil,
			"server_url": in.ServerURL != nil, "username": in.Username != nil, "password": in.Password != nil} {
			if set {
				fields = append(fields, name)
			}
		}
		slices.Sort(fields)
		if disc != nil {
			if _, err := tx.ExecContext(ctx, `UPDATE calendar_accounts SET server_url = ?, home_url = ?, username = ?, credentials_enc = ?, calendars_json = ?,
				status = 'active', last_error = '', last_checked_at = ? WHERE id = ?`, serverURL, disc.HomeURL, username,
				s.o.Box.Seal([]byte(password), credAAD(id)), jsonText(cals), domain.MS(now), id); err != nil {
				return err
			}
			if err := s.rearm(ctx, tx, now, id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE calendar_accounts SET display_name = ?, default_calendar_id = ?, default_calendar_name = ?,
			updated_at = ?, revision = revision + 1 WHERE id = ?`, display, def.ID, def.Name, domain.MS(now), id); err != nil {
			return err
		}
		if err := domain.Audit(ctx, tx, now, "calendar.account.update", "calendar_account", id, map[string]any{"fields": fields}); err != nil {
			return err
		}
		return recordAccount(ctx, tx, now, changes.Updated, id, latest.userID)
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// rearm makes an account's queued writes due now (after it was fixed).
func (s *Service) rearm(ctx context.Context, tx *store.Tx, now time.Time, accountID string) error {
	_, err := tx.ExecContext(ctx, `UPDATE calendar_links SET next_attempt_at = ?, attempts = 0 WHERE account_id = ? AND state IN ('pending', 'deleting')`,
		domain.MS(now), accountID)
	return err
}

// Delete removes an account and its links. Events already written stay in
// the calendar. A Google account's refresh token is revoked first (best
// effort).
func (s *Service) Delete(ctx context.Context, id string, rev int64) error {
	cur, err := s.get(ctx, s.DB.R, id)
	if err != nil {
		return err
	}
	if err := domain.CheckRevision(rev, cur.Revision); err != nil {
		return err
	}
	revoked := false
	if cur.Provider == ProviderGoogle && s.o.Google.Configured() {
		if b, err := s.o.Box.Open(cur.credEnc, credAAD(cur.ID)); err == nil {
			if err := revokeGoogle(ctx, s.o.Google, s.client, string(b)); err != nil {
				s.o.Log.WarnContext(ctx, "calendar.revoke_failed", "account_id", id, "err", safeMessage(err))
			} else {
				revoked = true
			}
		}
		s.tokens.put(id, nil)
	}
	return s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		latest, err := s.get(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := domain.CheckRevision(rev, latest.Revision); err != nil {
			return err
		}
		linked, err := store.Query(ctx, tx, func(sc store.Scanner) (string, error) {
			var s string
			return s, sc.Scan(&s)
		}, `SELECT item_id FROM calendar_links WHERE account_id = ?`, id)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM calendar_accounts WHERE id = ?`, id); err != nil {
			return err
		}
		for _, itemID := range linked {
			if err := recordItem(ctx, tx, now, itemID); err != nil {
				return err
			}
		}
		if err := domain.Audit(ctx, tx, now, "calendar.account.delete", "calendar_account", id, map[string]any{"provider": latest.Provider,
			"links": len(linked), "revoked": revoked}); err != nil {
			return err
		}
		return recordAccount(ctx, tx, now, changes.Deleted, id, latest.userID)
	})
}

// recordItem tells the change feed an item's calendar state changed (the
// item itself is unchanged; its revision stays).
func recordItem(ctx context.Context, tx *store.Tx, now time.Time, itemID string) error {
	var ownerID, vis string
	err := tx.QueryRowContext(ctx, `SELECT owner_id, visibility FROM items WHERE id = ?`, itemID).Scan(&ownerID, &vis)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindItem, ID: itemID, Action: changes.Updated, OwnerID: ownerID,
		Household: vis == "household"})
}

// provider opens an account's credentials and returns its remote API.
func (s *Service) provider(r *accountRow) (Provider, error) {
	b, err := s.o.Box.Open(r.credEnc, credAAD(r.ID))
	if err != nil {
		return nil, &Error{Kind: KindAuth, Msg: "the account's credentials cannot be read (was secrets.key changed?); update or reconnect the account"}
	}
	switch r.Provider {
	case ProviderCalDAV:
		return NewCalDAV(CalDAVAccount{HomeURL: r.homeURL, Username: r.Username, Password: string(b)}, s.client)
	case ProviderGoogle:
		if !s.o.Google.Configured() {
			return nil, &Error{Kind: KindPermanent, Msg: "Google Calendar is no longer configured on this server (calendar.google.client_id)"}
		}
		return &Google{cfg: s.o.Google, client: s.client, accountID: r.ID, refresh: string(b), tokens: s.tokens}, nil
	}
	return nil, &Error{Kind: KindPermanent, Msg: "unknown calendar provider"}
}

// Calendars reads an account's calendars from the provider and caches them.
// A refused login marks the account needs_reauth; a working one makes it
// active again.
func (s *Service) Calendars(ctx context.Context, id string) ([]Calendar, error) {
	r, err := s.get(ctx, s.DB.R, id)
	if err != nil {
		return nil, err
	}
	cals, err := s.check(ctx, r)
	if err != nil {
		if errorKind(err) == KindAuth {
			return nil, domain.Conflict("%s", safeMessage(err))
		}
		return nil, unavailable(err)
	}
	return cals, nil
}

// TestResult reports an account check.
type TestResult struct {
	OK        bool   `json:"ok"`
	Status    string `json:"status" enum:"active,needs_reauth" doc:"The account's state after the check."`
	Error     string `json:"error,omitempty" doc:"Why the check failed, sanitised."`
	Calendars int    `json:"calendars" doc:"Writable event calendars found."`
}

// Test checks an account's credentials by listing its calendars.
func (s *Service) Test(ctx context.Context, id string) (*TestResult, error) {
	r, err := s.get(ctx, s.DB.R, id)
	if err != nil {
		return nil, err
	}
	cals, err := s.check(ctx, r)
	if err != nil {
		st := r.Status
		if errorKind(err) == KindAuth {
			st = StatusNeedsReauth
		}
		return &TestResult{Status: st, Error: safeMessage(err)}, nil
	}
	return &TestResult{OK: true, Status: StatusActive, Calendars: len(cals)}, nil
}

// unavailable reports a provider failure of a synchronous call.
func unavailable(err error) error {
	return api.Unavailable("the calendar provider could not be used: " + safeMessage(err))
}

func (s *Service) check(ctx context.Context, r *accountRow) ([]Calendar, error) {
	prov, err := s.provider(r)
	var cals []Calendar
	if err == nil {
		cals, err = prov.ListCalendars(ctx)
	}
	switch {
	case err == nil:
		return cals, s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
			def, ok := pickCalendar(r.DefaultCalendarID, cals)
			if !ok {
				def, _ = pickCalendar("", cals)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE calendar_accounts SET calendars_json = ?, default_calendar_id = ?, default_calendar_name = ?,
				last_checked_at = ?, status = 'active', last_error = '', updated_at = ?, revision = revision + 1 WHERE id = ?`,
				jsonText(cals), def.ID, def.Name, domain.MS(now), domain.MS(now), r.ID); err != nil {
				return err
			}
			if r.Status != StatusActive {
				if err := s.rearm(ctx, tx, now, r.ID); err != nil {
					return err
				}
			}
			return recordAccount(ctx, tx, now, changes.Updated, r.ID, r.userID)
		})
	case errorKind(err) == KindAuth:
		if terr := s.Tx(ctx, func(tx *store.Tx, now time.Time) error { return s.needsReauth(ctx, tx, now, r.ID, safeMessage(err)) }); terr != nil {
			return nil, terr
		}
	}
	return nil, err
}

// needsReauth marks an account as refused by the provider.
func (s *Service) needsReauth(ctx context.Context, tx *store.Tx, now time.Time, id, msg string) error {
	var userID, status string
	if err := tx.QueryRowContext(ctx, `SELECT user_id, status FROM calendar_accounts WHERE id = ?`, id).Scan(&userID, &status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE calendar_accounts SET status = 'needs_reauth', last_error = ?, updated_at = ?, revision = revision + 1
		WHERE id = ?`, msg, domain.MS(now), id); err != nil {
		return err
	}
	if status != StatusNeedsReauth {
		if err := domain.Audit(ctx, tx, now, "calendar.account.needs_reauth", "calendar_account", id, nil); err != nil {
			return err
		}
	}
	return recordAccount(ctx, tx, now, changes.Updated, id, userID)
}

// ---------- status ----------

// ProviderStatus says whether a provider can be used on this server.
type ProviderStatus struct {
	Configured bool `json:"configured"`
}

// AccountSummary is an account in the integrations summary.
type AccountSummary struct {
	ID          string `json:"id"`
	Provider    string `json:"provider" enum:"caldav,google"`
	DisplayName string `json:"display_name"`
	Status      string `json:"status" enum:"active,needs_reauth"`
}

// Status summarises calendar promotion for the caller.
type Status struct {
	CalDAV   ProviderStatus   `json:"caldav" doc:"CalDAV needs no server configuration."`
	Google   ProviderStatus   `json:"google" doc:"Google needs calendar.google.client_id and client_secret."`
	Accounts []AccountSummary `json:"accounts" doc:"Your calendar accounts."`
}

// Status returns the caller's calendar summary.
func (s *Service) Status(ctx context.Context) (*Status, error) {
	list, err := s.List(ctx)
	if err != nil {
		return nil, err
	}
	st := &Status{CalDAV: ProviderStatus{Configured: true}, Google: ProviderStatus{Configured: s.o.Google.Configured()}, Accounts: []AccountSummary{}}
	for _, a := range list {
		st.Accounts = append(st.Accounts, AccountSummary{ID: a.ID, Provider: a.Provider, DisplayName: a.DisplayName, Status: a.Status})
	}
	return st, nil
}
