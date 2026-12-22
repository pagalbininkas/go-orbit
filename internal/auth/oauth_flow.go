package auth

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/audit"
	"github.com/aurimasniekis/go-orbit/internal/platform/ids"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// OAuthRequestInput is a validated /oauth/authorize request.
type OAuthRequestInput struct {
	ClientID      string // OAuth client_id
	RedirectURI   string
	State         string
	CodeChallenge string // S256
	// Resource is the RFC 8707 resource; empty means the MCP resource.
	Resource string
	// RequestedScopes and Scopes come from ParseOAuthScope.
	RequestedScopes []string
	Scopes          []Permission
	// Browser is the random nonce handed to the browser that started the
	// request (a cookie); only its hash is stored.
	Browser string
}

// CreateOAuthRequest stores an authorization request awaiting consent and
// returns its id (a random secret, stored hashed; valid for
// OAuthRequestTTL). Errors are *OAuthError; an unknown client or a redirect
// URI that is not registered must not be redirected to.
func (s *Service) CreateOAuthRequest(ctx context.Context, in OAuthRequestInput) (string, error) {
	c, err := s.OAuthClientByClientID(ctx, in.ClientID)
	if errors.Is(err, ErrNotFound) {
		return "", oauthErr(OAuthInvalidClient, "unknown client")
	}
	if err != nil {
		return "", err
	}
	if !RedirectURIMatches(c.RedirectURIs, in.RedirectURI) || s.ValidRedirectURI(in.RedirectURI) != nil {
		return "", oauthErr(OAuthInvalidRequest, "redirect_uri is not registered for this client")
	}
	if !codeChallengeRE.MatchString(in.CodeChallenge) {
		return "", oauthErr(OAuthInvalidRequest, "code_challenge must be an S256 challenge (43 base64url characters)")
	}
	if len(in.State) > 1024 {
		return "", oauthErr(OAuthInvalidRequest, "state must be at most 1024 characters")
	}
	res := s.OAuthResource()
	if in.Resource != "" && in.Resource != res {
		return "", oauthErr(OAuthInvalidTarget, "resource must be "+res)
	}
	allow := s.clientScopes(c)
	if len(in.Scopes) == 0 {
		return "", oauthErr(OAuthInvalidScope, "no permission to grant")
	}
	if len(in.Browser) < 16 {
		return "", oauthErr(OAuthInvalidRequest, "the request is not bound to a browser")
	}
	for _, p := range in.Scopes {
		if !slices.Contains(allow, p) {
			return "", oauthErr(OAuthInvalidScope, string(p)+" cannot be granted to an app")
		}
	}
	id := randomToken(32)
	now := s.now()
	_, err = s.db.W.ExecContext(ctx, `INSERT INTO oauth_requests (id_hash, client_ref, redirect_uri, state, code_challenge, resource,
		requested_scopes, scopes, created_at, expires_at, browser_hash) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sha256Hex(id), c.ID, in.RedirectURI, in.State, in.CodeChallenge, res, jsonList(in.RequestedScopes), jsonList(in.Scopes),
		ms(now), ms(now.Add(OAuthRequestTTL)), sha256Hex(in.Browser))
	if err != nil {
		return "", err
	}
	return id, nil
}

// OAuthRequest is what the consent page shows.
type OAuthRequest struct {
	Client      OAuthClient
	RedirectURI string
	State       string
	Resource    string
	// RequestedScopes is everything the client asked for; Scopes the part
	// that may be granted to apps.
	RequestedScopes []string
	Scopes          []Permission
	// Unavailable are offered scopes the user's role does not hold.
	Unavailable []Permission
	// Preselected are the scopes to tick: every available offered scope the
	// first time; later what the user granted this client before plus the
	// available offered scopes they have not declined before.
	Preselected []Permission
	ExpiresAt   time.Time
}

type oauthRequestRow struct {
	clientRef, redirectURI, state, challenge, resource, requested, scopes string
	browserHash                                                           string
	userID                                                                sql.NullString
	expires                                                               int64
	decided                                                               sql.NullInt64
}

func (s *Service) loadOAuthRequest(ctx context.Context, q store.Execer, idHash string) (*oauthRequestRow, error) {
	var r oauthRequestRow
	err := q.QueryRowContext(ctx, `SELECT client_ref, redirect_uri, state, code_challenge, resource, requested_scopes, scopes, user_id,
		expires_at, decided_at, browser_hash FROM oauth_requests WHERE id_hash = ?`, idHash).Scan(&r.clientRef, &r.redirectURI, &r.state, &r.challenge,
		&r.resource, &r.requested, &r.scopes, &r.userID, &r.expires, &r.decided, &r.browserHash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &r, err
}

// NewOAuthBrowserNonce returns a random nonce for the cookie that binds an
// authorization request to its browser.
func NewOAuthBrowserNonce() (string, error) { return randomToken(32), nil }

type oauthBrowserKey struct{}

// WithOAuthBrowser carries the nonce from the browser's request cookie to
// the consent operations: a request can be viewed and decided only from the
// browser that started it.
func WithOAuthBrowser(ctx context.Context, nonce string) context.Context {
	return context.WithValue(ctx, oauthBrowserKey{}, nonce)
}

// consentPrincipal returns the signed-in browser user who may decide a
// request. Tokens (API or OAuth) never may.
func consentPrincipal(ctx context.Context) (*Principal, error) {
	p := FromContext(ctx)
	if p.Kind != KindUser || p.Limit != LimitNone {
		return nil, ForbiddenError{"connecting an app needs a signed-in browser session"}
	}
	return p, nil
}

// bindOAuthRequest checks a request is pending and binds it to the calling
// user on first view; a request bound to someone else is not found.
func (s *Service) bindOAuthRequest(ctx context.Context, tx *store.Tx, idHash, userID string, now time.Time) (*oauthRequestRow, error) {
	r, err := s.loadOAuthRequest(ctx, tx, idHash)
	if err != nil {
		return nil, err
	}
	nonce, _ := ctx.Value(oauthBrowserKey{}).(string)
	if r.browserHash == "" || nonce == "" || subtle.ConstantTimeCompare([]byte(sha256Hex(nonce)), []byte(r.browserHash)) != 1 {
		// Same answer as an expired request: nothing about it is revealed.
		return nil, ErrOAuthRequestGone
	}
	if r.userID.Valid && r.userID.String != userID {
		return nil, ErrNotFound
	}
	if r.decided.Valid || now.UnixMilli() >= r.expires {
		return nil, ErrOAuthRequestGone
	}
	if !r.userID.Valid {
		res, err := tx.ExecContext(ctx, `UPDATE oauth_requests SET user_id = ? WHERE id_hash = ? AND user_id IS NULL`, userID, idHash)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return nil, ErrNotFound
		}
	}
	return r, nil
}

// GetOAuthRequest returns a pending request for the consent page and binds
// it to the signed-in user, so no one else can decide it.
func (s *Service) GetOAuthRequest(ctx context.Context, id string) (*OAuthRequest, error) {
	p, err := consentPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	now := s.now()
	var r *oauthRequestRow
	var remembered, declined sql.NullString
	if err := s.tx(ctx, func(tx *store.Tx) error {
		remembered, declined = sql.NullString{}, sql.NullString{} // the transaction may run again after a busy commit
		var err error
		if r, err = s.bindOAuthRequest(ctx, tx, sha256Hex(id), p.UserID, now); err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, `SELECT scopes, declined FROM oauth_consents WHERE user_id = ? AND client_ref = ?`, p.UserID, r.clientRef).Scan(&remembered, &declined)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}); err != nil {
		return nil, err
	}
	c, err := s.OAuthClientByID(ctx, r.clientRef)
	if err != nil {
		return nil, err
	}
	out := &OAuthRequest{Client: *c, RedirectURI: r.redirectURI, State: r.state, Resource: r.resource,
		Scopes: permsFromJSON(r.scopes), ExpiresAt: time.UnixMilli(r.expires).UTC(), Unavailable: []Permission{}}
	_ = json.Unmarshal([]byte(r.requested), &out.RequestedScopes)
	available := []Permission{}
	for _, sc := range out.Scopes {
		if p.Perms[sc] {
			available = append(available, sc)
		} else {
			out.Unavailable = append(out.Unavailable, sc)
		}
	}
	out.Preselected = available
	if remembered.Valid {
		// What the user granted before, plus what they were never asked
		// about (a permission added to the request since: step-up). What they
		// left unticked before stays unticked.
		had, no := permsFromJSON(remembered.String), permsFromJSON(declined.String)
		out.Preselected = []Permission{}
		for _, sc := range available {
			if slices.Contains(had, sc) || !slices.Contains(no, sc) || sc == PermItemsRead {
				out.Preselected = append(out.Preselected, sc)
			}
		}
	}
	return out, nil
}

// OAuthDecision is where to send the browser after a decision. Code is set
// when the user approved, and is returned only this once.
type OAuthDecision struct {
	ClientID    string
	RedirectURI string
	State       string
	Code        string
	GrantID     string
}

// ApproveOAuthRequest records the user's consent with the scopes they
// picked: a new grant (each approval creates one) and a single-use
// authorization code. It needs a recent sign-in. The scopes must be among
// those offered, held by the user's role and include items.read; they are
// remembered to pre-select the next consent for this client.
func (s *Service) ApproveOAuthRequest(ctx context.Context, id string, scopes []Permission) (*OAuthDecision, error) {
	p, err := consentPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	now := s.now()
	if !p.RecentlyAuthenticated(now, s.o.ReauthWindow) {
		return nil, ErrReauthRequired
	}
	o := s.oauthOpts()
	code := randomToken(32)
	d := &OAuthDecision{Code: code, GrantID: ids.NewAt(ids.OAuthGrant, now)}
	err = s.tx(ctx, func(tx *store.Tx) error {
		idHash := sha256Hex(id)
		r, err := s.bindOAuthRequest(ctx, tx, idHash, p.UserID, now)
		if err != nil {
			return err
		}
		u, err := s.userByID(ctx, tx, p.UserID)
		if err != nil || u.Disabled {
			return ForbiddenError{"your account cannot connect apps"}
		}
		c, err := s.oauthClient(ctx, tx, `id = ?`, r.clientRef)
		if err != nil {
			return err
		}
		offered, role := permsFromJSON(r.scopes), RolePermissions(u.Role)
		allow := s.clientScopes(c)
		var granted, declined []Permission
		for _, sc := range scopes {
			switch {
			case !slices.Contains(offered, sc) || !slices.Contains(allow, sc):
				return ValidationError{"scopes", string(sc) + " was not requested by this app"}
			case !slices.Contains(role, sc):
				return ForbiddenError{"your account does not hold " + string(sc)}
			case !slices.Contains(granted, sc):
				granted = append(granted, sc)
			}
		}
		if !slices.Contains(granted, PermItemsRead) {
			return ValidationError{"scopes", "items.read is required to connect an app"}
		}
		slices.Sort(granted)
		var prev sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT declined FROM oauth_consents WHERE user_id = ? AND client_ref = ?`, p.UserID, c.ID).Scan(&prev); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// Declined: offered, available to this user, and left unticked now;
		// earlier declines of permissions not in this request stay.
		declined = []Permission{}
		for _, sc := range permsFromJSON(prev.String) {
			if !slices.Contains(offered, sc) {
				declined = append(declined, sc)
			}
		}
		for _, sc := range offered {
			if slices.Contains(role, sc) && slices.Contains(allow, sc) && !slices.Contains(granted, sc) {
				declined = append(declined, sc)
			}
		}
		slices.Sort(declined)
		d.ClientID, d.RedirectURI, d.State = c.ClientID, r.redirectURI, r.state
		res, err := tx.ExecContext(ctx, `UPDATE oauth_requests SET decided_at = ? WHERE id_hash = ? AND decided_at IS NULL`, ms(now), idHash)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrOAuthRequestGone
		}
		var exp any
		if o.GrantMaxAge > 0 {
			exp = ms(now.Add(o.GrantMaxAge))
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO oauth_grants (id, client_ref, user_id, grants, resource, created_at, expires_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, d.GrantID, c.ID, p.UserID, jsonList(granted), r.resource, ms(now), exp); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO oauth_codes (code_hash, grant_id, client_ref, redirect_uri, code_challenge, resource,
			created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, sha256Hex(code), d.GrantID, c.ID, r.redirectURI, r.challenge,
			r.resource, ms(now), ms(now.Add(OAuthCodeTTL))); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO oauth_consents (user_id, client_ref, scopes, declined, updated_at) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (user_id, client_ref) DO UPDATE SET scopes = excluded.scopes, declined = excluded.declined, updated_at = excluded.updated_at`,
			p.UserID, c.ID, jsonList(granted), jsonList(declined), ms(now)); err != nil {
			return err
		}
		return audit.Record(ctx, tx, now, audit.Entry{Action: "oauth.grant.approve", TargetKind: "oauth_grant", TargetID: d.GrantID,
			Details: map[string]any{"client_id": c.ClientID, "client_name": c.Name, "client_kind": c.Kind, "scopes": granted,
				"redirect_uri": r.redirectURI}})
	})
	if err != nil {
		return nil, err
	}
	return d, nil
}

// DenyOAuthRequest records that the user refused; the app is told
// access_denied.
func (s *Service) DenyOAuthRequest(ctx context.Context, id string) (*OAuthDecision, error) {
	p, err := consentPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	now := s.now()
	d := &OAuthDecision{}
	err = s.tx(ctx, func(tx *store.Tx) error {
		idHash := sha256Hex(id)
		r, err := s.bindOAuthRequest(ctx, tx, idHash, p.UserID, now)
		if err != nil {
			return err
		}
		c, err := s.oauthClient(ctx, tx, `id = ?`, r.clientRef)
		if err != nil {
			return err
		}
		d.ClientID, d.RedirectURI, d.State = c.ClientID, r.redirectURI, r.state
		res, err := tx.ExecContext(ctx, `UPDATE oauth_requests SET decided_at = ? WHERE id_hash = ? AND decided_at IS NULL`, ms(now), idHash)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrOAuthRequestGone
		}
		return audit.Record(ctx, tx, now, audit.Entry{Action: "oauth.grant.deny", TargetKind: "oauth_client", TargetID: c.ID,
			Details: map[string]any{"client_id": c.ClientID, "client_name": c.Name}})
	})
	if err != nil {
		return nil, err
	}
	return d, nil
}
