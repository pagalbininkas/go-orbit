package auth

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/audit"
	"github.com/aurimasniekis/go-orbit/internal/platform/ids"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// OAuthTokenResponse is a successful token endpoint answer (RFC 6749 §5.1).
type OAuthTokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
	GrantID      string `json:"-"`
}

// oauthGrantRow is a grant as the token paths need it.
type oauthGrantRow struct {
	id, clientRef, userID, resource string
	grants                          []Permission
	expires                         *time.Time
	revoked                         bool
}

func (g *oauthGrantRow) active(now time.Time) bool {
	return !g.revoked && (g.expires == nil || now.Before(*g.expires))
}

func (s *Service) oauthGrant(ctx context.Context, q store.Execer, id string) (*oauthGrantRow, error) {
	var g oauthGrantRow
	var grants string
	var exp, rev sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT id, client_ref, user_id, grants, resource, expires_at, revoked_at FROM oauth_grants WHERE id = ?`, id).
		Scan(&g.id, &g.clientRef, &g.userID, &grants, &g.resource, &exp, &rev)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	g.grants, g.expires, g.revoked = permsFromJSON(grants), fromMS(exp), rev.Valid
	return &g, nil
}

// grantActor makes audit entries written on the token endpoint name the
// grant's user and the grant, as for an API token.
func grantActor(ctx context.Context, g *oauthGrantRow) context.Context {
	return audit.WithActor(ctx, audit.Actor{ID: g.userID, Kind: string(KindToken), TokenID: g.id})
}

// OAuthCodeExchange is an authorization_code token request.
type OAuthCodeExchange struct {
	Code         string
	RedirectURI  string
	CodeVerifier string
	Resource     string // optional; must match the authorization request
}

// ExchangeOAuthCode redeems an authorization code for an access and refresh
// token. client is the authenticated client (AuthenticateOAuthClient). The
// code must be unexpired, issued to this client for this redirect URI, and
// the verifier must match its S256 challenge. A code presented a second
// time revokes the grant it created (OAuth 2.1 §4.1.3). Errors are
// *OAuthError.
func (s *Service) ExchangeOAuthCode(ctx context.Context, client *OAuthClient, in OAuthCodeExchange) (*OAuthTokenResponse, error) {
	if in.Code == "" || len(in.Code) > 256 {
		return nil, oauthErr(OAuthInvalidGrant, "invalid authorization code")
	}
	now := s.now()
	var out *OAuthTokenResponse
	var fail *OAuthError
	err := s.tx(ctx, func(tx *store.Tx) error {
		out, fail = nil, nil // the transaction may run again after a busy commit
		var grantID, clientRef, redirect, challenge, resource string
		var expires int64
		var used sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT grant_id, client_ref, redirect_uri, code_challenge, resource, expires_at, used_at
			FROM oauth_codes WHERE code_hash = ?`, sha256Hex(in.Code)).Scan(&grantID, &clientRef, &redirect, &challenge, &resource, &expires, &used)
		if errors.Is(err, sql.ErrNoRows) {
			return oauthErr(OAuthInvalidGrant, "invalid authorization code")
		}
		if err != nil {
			return err
		}
		g, err := s.oauthGrant(ctx, tx, grantID)
		if err != nil {
			return err
		}
		reused := func() error {
			fail = oauthErr(OAuthInvalidGrant, "authorization code already used")
			if _, err := s.revokeGrant(grantActor(ctx, g), tx, g.id, "reuse", now); err != nil {
				return err
			}
			return audit.Record(grantActor(ctx, g), tx, now, audit.Entry{Action: "oauth.code.reused", Outcome: audit.Denied,
				TargetKind: "oauth_grant", TargetID: g.id, Details: map[string]any{"client_id": client.ClientID}})
		}
		if used.Valid {
			return reused()
		}
		switch {
		case now.UnixMilli() >= expires:
			return oauthErr(OAuthInvalidGrant, "authorization code expired")
		case clientRef != client.ID:
			return oauthErr(OAuthInvalidGrant, "authorization code was issued to another client")
		case in.RedirectURI != redirect:
			return oauthErr(OAuthInvalidGrant, "redirect_uri does not match the authorization request")
		case !verifyPKCE(in.CodeVerifier, challenge):
			return oauthErr(OAuthInvalidGrant, "code_verifier does not match the code challenge")
		case in.Resource != "" && in.Resource != resource:
			return oauthErr(OAuthInvalidTarget, "resource does not match the authorization request")
		case !g.active(now):
			return oauthErr(OAuthInvalidGrant, "the grant was revoked or has expired")
		}
		res, err := tx.ExecContext(ctx, `UPDATE oauth_codes SET used_at = ? WHERE code_hash = ? AND used_at IS NULL`, ms(now), sha256Hex(in.Code))
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return reused()
		}
		if err := s.checkGrantUser(ctx, tx, g); err != nil {
			return err
		}
		out, err = s.issueOAuthTokens(ctx, tx, g, nil, now)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE oauth_clients SET last_used_at = ? WHERE id = ?`, ms(now), client.ID); err != nil {
			return err
		}
		return audit.Record(grantActor(ctx, g), tx, now, audit.Entry{Action: "oauth.token.issue", TargetKind: "oauth_grant", TargetID: g.id,
			Details: map[string]any{"client_id": client.ClientID, "grant_type": "authorization_code"}})
	})
	if err != nil {
		return nil, err
	}
	if fail != nil {
		return nil, fail
	}
	return out, nil
}

// liveGrantScopes returns the grant's permissions that can be used now.
func (s *Service) liveGrantScopes(ctx context.Context, q store.Execer, g *oauthGrantRow) ([]Permission, error) {
	c, err := s.oauthClient(ctx, q, `id = ?`, g.clientRef)
	if err != nil {
		return nil, err
	}
	u, err := s.userByID(ctx, q, g.userID)
	if err != nil {
		return nil, err
	}
	return s.liveScopes(g.grants, RolePermissions(u.Role), c.Scopes), nil
}

// liveScopes are the permissions of granted that may be used now: held by
// the role, within mcp.oauth.scopes narrowed by the client's own scopes (nil
// for clients without any), and grantable to apps at all.
func (s *Service) liveScopes(granted, rolePerms, own []Permission) []Permission {
	allow := s.clientScopes(&OAuthClient{Scopes: own})
	var out []Permission
	for _, p := range granted {
		if slices.Contains(rolePerms, p) && slices.Contains(allow, p) && OAuthGrantable(p) && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// checkGrantUser refuses a grant whose user is disabled or gone.
func (s *Service) checkGrantUser(ctx context.Context, q store.Execer, g *oauthGrantRow) *OAuthError {
	u, err := s.userByID(ctx, q, g.userID)
	if err != nil || u.Disabled {
		return oauthErr(OAuthInvalidGrant, "the account is disabled")
	}
	return nil
}

// OAuthRefresh is a refresh_token token request.
type OAuthRefresh struct {
	RefreshToken string
	// Scope narrows the new access token; nil keeps the grant's scopes.
	Scope    []Permission
	Resource string // optional; must match the grant
}

// RefreshOAuthToken rotates a refresh token: the old one is marked rotated
// with a conditional update and a new access and refresh token are issued.
// Presenting a rotated refresh token again (reuse) revokes the whole grant.
// Errors are *OAuthError.
func (s *Service) RefreshOAuthToken(ctx context.Context, client *OAuthClient, in OAuthRefresh) (*OAuthTokenResponse, error) {
	if !oauthRefreshRE.MatchString(in.RefreshToken) {
		return nil, oauthErr(OAuthInvalidGrant, "invalid refresh token")
	}
	now := s.now()
	var out *OAuthTokenResponse
	var fail *OAuthError
	err := s.tx(ctx, func(tx *store.Tx) error {
		out, fail = nil, nil // the transaction may run again after a busy commit
		var tokID, grantID string
		var expires int64
		var rotated, revoked sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT id, grant_id, expires_at, rotated_at, revoked_at FROM oauth_tokens
			WHERE token_hash = ? AND kind = 'refresh'`, sha256Hex(in.RefreshToken)).Scan(&tokID, &grantID, &expires, &rotated, &revoked)
		if errors.Is(err, sql.ErrNoRows) {
			return oauthErr(OAuthInvalidGrant, "invalid refresh token")
		}
		if err != nil {
			return err
		}
		g, err := s.oauthGrant(ctx, tx, grantID)
		if err != nil {
			return err
		}
		reused := func() error {
			fail = oauthErr(OAuthInvalidGrant, "refresh token already used; the app must be connected again")
			if _, err := s.revokeGrant(grantActor(ctx, g), tx, g.id, "reuse", now); err != nil {
				return err
			}
			return audit.Record(grantActor(ctx, g), tx, now, audit.Entry{Action: "oauth.refresh.reused", Outcome: audit.Denied,
				TargetKind: "oauth_grant", TargetID: g.id, Details: map[string]any{"client_id": client.ClientID}})
		}
		switch {
		case g.clientRef != client.ID:
			return oauthErr(OAuthInvalidGrant, "refresh token was issued to another client")
		case revoked.Valid || !g.active(now):
			return oauthErr(OAuthInvalidGrant, "the grant was revoked or has expired")
		case rotated.Valid:
			return reused()
		case now.UnixMilli() >= expires:
			return oauthErr(OAuthInvalidGrant, "refresh token expired")
		case in.Resource != "" && in.Resource != g.resource:
			return oauthErr(OAuthInvalidTarget, "resource does not match the grant")
		}
		if err := s.checkGrantUser(ctx, tx, g); err != nil {
			return err
		}
		// An empty scope parameter keeps the grant's scopes (RFC 6749 §6);
		// a narrower one may name only what the grant still allows now:
		// not what the client's scopes or the user's role have since lost.
		var scope []Permission
		if len(in.Scope) > 0 {
			live, err := s.liveGrantScopes(ctx, tx, g)
			if err != nil {
				return err
			}
			for _, p := range in.Scope {
				if !slices.Contains(live, p) {
					return oauthErr(OAuthInvalidScope, string(p)+" was not granted or is no longer available")
				}
			}
			if scope = intersect(live, in.Scope); len(scope) == len(live) {
				scope = nil
			}
		}
		// Race-safe rotation: of two concurrent uses of one refresh token
		// exactly one updates the row; the other is reuse.
		res, err := tx.ExecContext(ctx, `UPDATE oauth_tokens SET rotated_at = ? WHERE id = ? AND rotated_at IS NULL AND revoked_at IS NULL`, ms(now), tokID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return reused()
		}
		out, err = s.issueOAuthTokens(ctx, tx, g, scope, now)
		if err != nil {
			return err
		}
		return audit.Record(grantActor(ctx, g), tx, now, audit.Entry{Action: "oauth.token.issue", TargetKind: "oauth_grant", TargetID: g.id,
			Details: map[string]any{"client_id": client.ClientID, "grant_type": "refresh_token", "scopes": out.Scope}})
	})
	if err != nil {
		return nil, err
	}
	if fail != nil {
		return nil, fail
	}
	return out, nil
}

// issueOAuthTokens creates an access and a refresh token for a grant. Neither
// outlives the grant. scope narrows the access token (nil = the grant's).
func (s *Service) issueOAuthTokens(ctx context.Context, tx *store.Tx, g *oauthGrantRow, scope []Permission, now time.Time) (*OAuthTokenResponse, error) {
	o := s.oauthOpts()
	access := OAuthAccessPrefix + randomToken(32)
	refresh := OAuthRefreshPrefix + randomToken(32)
	accessExp := minExpiry(now, o.AccessTTL, g.expires)
	refreshExp := minExpiry(now, o.RefreshTTL, g.expires)
	// The response names what the token can do now: the grant narrowed by
	// the allowlist, the client's own scopes and the user's current role.
	live, err := s.liveGrantScopes(ctx, tx, g)
	if err != nil {
		return nil, err
	}
	var scopeJSON any
	effective := live
	if scope != nil {
		scopeJSON, effective = jsonList(scope), intersect(live, scope)
	}
	if len(effective) == 0 {
		return nil, oauthErr(OAuthInvalidGrant, "none of the granted permissions is available any more")
	}
	ins := `INSERT INTO oauth_tokens (id, grant_id, kind, token_hash, scopes, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?)`
	if _, err := tx.ExecContext(ctx, ins, ids.NewAt(ids.OAuthToken, now), g.id, "access", sha256Hex(access), scopeJSON, ms(now), ms(accessExp)); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, ins, ids.NewAt(ids.OAuthToken, now), g.id, "refresh", sha256Hex(refresh), nil, ms(now), ms(refreshExp)); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE oauth_grants SET last_used_at = ? WHERE id = ?`, ms(now), g.id); err != nil {
		return nil, err
	}
	names := make([]string, len(effective))
	for i, p := range effective {
		names[i] = string(p)
	}
	return &OAuthTokenResponse{AccessToken: access, TokenType: "Bearer", ExpiresIn: int64(accessExp.Sub(now) / time.Second),
		RefreshToken: refresh, Scope: strings.Join(names, " "), GrantID: g.id}, nil
}

// ErrOAuthTokenInvalid is returned for unknown, expired or revoked OAuth
// access tokens.
var ErrOAuthTokenInvalid = errors.New("invalid, expired or revoked OAuth access token")

// AuthenticateOAuthToken resolves an OAuth access token. The principal acts
// for the grant's user as a token (KindToken, AuthMethod oauth, TokenID the
// grant id) and holds the token's scopes intersected with the grant, the
// current allowlist and the user's current role. A token bound to any other
// resource than the MCP resource (OAuthResource) is invalid. Which routes
// accept the token is decided by the auth middleware alone (see
// authenticateOAuthBearer); nothing else may accept an OAuth token.
func (s *Service) AuthenticateOAuthToken(ctx context.Context, raw string) (*Principal, error) {
	if !oauthAccessRE.MatchString(raw) {
		return nil, ErrOAuthTokenInvalid
	}
	var grantID, clientRef, clientID, userID, grants, resource string
	var scopes, clientScopes sql.NullString
	var expires int64
	var tokRevoked, gExp, gRevoked, gUsed sql.NullInt64
	err := s.db.R.QueryRowContext(ctx, `SELECT t.grant_id, t.scopes, t.expires_at, t.revoked_at, g.client_ref, c.client_id, c.scopes, g.user_id,
		g.grants, g.resource, g.expires_at, g.revoked_at, g.last_used_at
		FROM oauth_tokens t JOIN oauth_grants g ON g.id = t.grant_id JOIN oauth_clients c ON c.id = g.client_ref
		WHERE t.token_hash = ? AND t.kind = 'access'`, sha256Hex(raw)).Scan(&grantID, &scopes, &expires, &tokRevoked, &clientRef, &clientID,
		&clientScopes, &userID, &grants, &resource, &gExp, &gRevoked, &gUsed)
	if err != nil {
		return nil, ErrOAuthTokenInvalid
	}
	now := s.now()
	if tokRevoked.Valid || gRevoked.Valid || now.UnixMilli() >= expires || (gExp.Valid && now.UnixMilli() >= gExp.Int64) {
		return nil, ErrOAuthTokenInvalid
	}
	if resource != s.OAuthResource() {
		return nil, ErrOAuthTokenInvalid
	}
	u, err := s.userByID(ctx, s.db.R, userID)
	if err != nil || u.Disabled {
		return nil, ErrOAuthTokenInvalid
	}
	granted := permsFromJSON(grants)
	if scopes.Valid {
		granted = intersect(granted, permsFromJSON(scopes.String))
	}
	// A static client's scopes may have been narrowed since the grant.
	var own []Permission
	if clientScopes.Valid {
		own = permsFromJSON(clientScopes.String)
	}
	perms := map[Permission]bool{}
	for _, p := range s.liveScopes(granted, RolePermissions(u.Role), own) {
		perms[p] = true
	}
	if !gUsed.Valid || now.Sub(time.UnixMilli(gUsed.Int64)) > time.Minute {
		_, _ = s.db.W.ExecContext(ctx, `UPDATE oauth_grants SET last_used_at = ? WHERE id = ?`, ms(now), grantID)
		_, _ = s.db.W.ExecContext(ctx, `UPDATE oauth_clients SET last_used_at = ? WHERE id = ?`, ms(now), clientRef)
	}
	return &Principal{Kind: KindToken, UserID: u.ID, Username: u.Username, Role: u.Role, Perms: perms,
		AuthMethod: "oauth", TokenID: grantID, ClientID: clientID, Resource: resource}, nil
}

// RevokeOAuthToken implements RFC 7009 for an authenticated client: revoking
// either token of a grant revokes the grant and all its tokens. Unknown
// tokens, and tokens of another client, are ignored (the endpoint answers
// 200 either way).
func (s *Service) RevokeOAuthToken(ctx context.Context, client *OAuthClient, raw string) error {
	if !oauthAccessRE.MatchString(raw) && !oauthRefreshRE.MatchString(raw) {
		return nil
	}
	now := s.now()
	return s.tx(ctx, func(tx *store.Tx) error {
		var grantID string
		err := tx.QueryRowContext(ctx, `SELECT grant_id FROM oauth_tokens WHERE token_hash = ?`, sha256Hex(raw)).Scan(&grantID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		g, err := s.oauthGrant(ctx, tx, grantID)
		if err != nil || g.clientRef != client.ID {
			return err
		}
		_, err = s.revokeGrant(grantActor(ctx, g), tx, g.id, "client", now)
		return err
	})
}

// revokeGrant revokes a grant and every token it holds, with an audit entry.
// It reports false when the grant was already revoked.
func (s *Service) revokeGrant(ctx context.Context, tx *store.Tx, grantID, reason string, now time.Time) (bool, error) {
	res, err := tx.ExecContext(ctx, `UPDATE oauth_grants SET revoked_at = ?, revoked_reason = ?, revision = revision + 1
		WHERE id = ? AND revoked_at IS NULL`, ms(now), reason, grantID)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE oauth_tokens SET revoked_at = ? WHERE grant_id = ? AND revoked_at IS NULL`, ms(now), grantID); err != nil {
		return false, err
	}
	return true, audit.Record(ctx, tx, now, audit.Entry{Action: "oauth.grant.revoke", TargetKind: "oauth_grant", TargetID: grantID,
		Details: map[string]any{"reason": reason}})
}

// revokeUserOAuthGrants revokes every active grant of a user (admin password
// reset and disabling an account, D13).
func (s *Service) revokeUserOAuthGrants(ctx context.Context, tx *store.Tx, userID string, now time.Time) error {
	gs, err := store.Query(ctx, tx, func(r store.Scanner) (string, error) {
		var id string
		return id, r.Scan(&id)
	}, `SELECT id FROM oauth_grants WHERE user_id = ? AND revoked_at IS NULL`, userID)
	if err != nil {
		return err
	}
	for _, id := range gs {
		if _, err := s.revokeGrant(ctx, tx, id, "admin", now); err != nil {
			return err
		}
	}
	return nil
}

// OAuthGrant is one connected app.
type OAuthGrant struct {
	ID         string       `json:"id"`
	UserID     string       `json:"user_id"`
	ClientRef  string       `json:"client_ref" doc:"The client's ocl_ id."`
	ClientID   string       `json:"client_id"`
	ClientName string       `json:"client_name"`
	ClientKind string       `json:"client_kind" enum:"dcr,cimd,static"`
	Scopes     []Permission `json:"scopes"`
	Resource   string       `json:"resource"`
	CreatedAt  time.Time    `json:"created_at"`
	LastUsedAt *time.Time   `json:"last_used_at,omitempty"`
	ExpiresAt  *time.Time   `json:"expires_at,omitempty"`
}

// ListOAuthGrants returns active grants, newest first: one user's, or every
// user's when userID is "".
func (s *Service) ListOAuthGrants(ctx context.Context, userID string) ([]OAuthGrant, error) {
	q := `SELECT g.id, g.user_id, g.client_ref, c.client_id, c.client_name, c.kind, g.grants, g.resource, g.created_at, g.last_used_at, g.expires_at,
		c.scopes, u.role
		FROM oauth_grants g JOIN oauth_clients c ON c.id = g.client_ref JOIN users u ON u.id = g.user_id
		WHERE g.revoked_at IS NULL AND (g.expires_at IS NULL OR g.expires_at > ?)`
	args := []any{ms(s.now())}
	if userID != "" {
		q += ` AND g.user_id = ?`
		args = append(args, userID)
	}
	q += ` ORDER BY g.created_at DESC, g.id DESC`
	return store.Query(ctx, s.db.R, func(r store.Scanner) (OAuthGrant, error) {
		var g OAuthGrant
		var grants string
		var created int64
		var used, exp sql.NullInt64
		var own sql.NullString
		var role string
		if err := r.Scan(&g.ID, &g.UserID, &g.ClientRef, &g.ClientID, &g.ClientName, &g.ClientKind, &grants, &g.Resource, &created, &used, &exp, &own, &role); err != nil {
			return g, err
		}
		// Not more than the user's role, the allowlist and the client may hold now.
		var clientOwn []Permission
		if own.Valid {
			clientOwn = permsFromJSON(own.String)
		}
		g.Scopes = s.liveScopes(permsFromJSON(grants), RolePermissions(Role(role)), clientOwn)
		if g.Scopes == nil {
			g.Scopes = []Permission{}
		}
		g.CreatedAt, g.LastUsedAt, g.ExpiresAt = time.UnixMilli(created).UTC(), fromMS(used), fromMS(exp)
		return g, nil
	}, q, args...)
}

// RevokeOAuthGrant disconnects an app. ownerID restricts it to the caller's
// own grants (reason user); "" lets an administrator revoke any (reason admin).
func (s *Service) RevokeOAuthGrant(ctx context.Context, id, ownerID string) error {
	now := s.now()
	reason := "admin"
	if ownerID != "" {
		reason = "user"
	}
	return s.tx(ctx, func(tx *store.Tx) error {
		g, err := s.oauthGrant(ctx, tx, id)
		if err != nil {
			return err
		}
		if ownerID != "" && g.userID != ownerID {
			return ErrNotFound
		}
		ok, err := s.revokeGrant(ctx, tx, id, reason, now)
		if err == nil && !ok {
			return ErrNotFound
		}
		return err
	})
}

// PurgeOAuth deletes expired authorization requests, codes and tokens,
// grants revoked or expired more than 30 days ago, and dynamic or metadata
// document clients nobody has used for mcp.oauth.unused_client_ttl and that
// hold no grant. Static clients are kept.
func (s *Service) PurgeOAuth(ctx context.Context) error {
	now := s.now()
	day, month := ms(now.Add(-24*time.Hour)), ms(now.Add(-30*24*time.Hour))
	unused := ms(now.Add(-s.oauthOpts().UnusedClientTTL))
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`DELETE FROM oauth_requests WHERE expires_at <= ?`, []any{ms(now)}},
		// Used codes are kept a day so a replay still revokes the grant.
		{`DELETE FROM oauth_codes WHERE expires_at < ?`, []any{day}},
		{`DELETE FROM oauth_tokens WHERE expires_at <= ?`, []any{ms(now)}},
		{`DELETE FROM oauth_grants WHERE revoked_at < ? OR expires_at < ?`, []any{month, month}},
		{`DELETE FROM oauth_clients WHERE kind IN ('dcr', 'cimd') AND coalesce(last_used_at, created_at) < ?
			AND NOT EXISTS (SELECT 1 FROM oauth_grants g WHERE g.client_ref = oauth_clients.id)`, []any{unused}},
	} {
		if _, err := s.db.W.ExecContext(ctx, q.sql, q.args...); err != nil {
			return err
		}
	}
	return nil
}
