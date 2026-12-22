package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aurimasniekis/go-x/clock"
	"github.com/aurimasniekis/go-x/sqlitedb"
)

const (
	testResource = "https://orbit.example.com/api/v1/mcp"
	testRedirect = "https://app.example.com/callback"
)

type oauthEnv struct {
	t     *testing.T
	s     *Service
	clk   *clock.Fake
	sys   context.Context
	admin *User
}

const testBrowser = "browser-nonce-0123456789"

func newOAuthEnv(t *testing.T, opts ...sqlitedb.Option) *oauthEnv {
	t.Helper()
	s, clk, sys, u := newTestService(t, opts...)
	s.o.PublicURL = "https://orbit.example.com"
	s.o.OAuth = &OAuthOptions{Resource: testResource, Scopes: []Permission{PermItemsRead, PermItemsWrite, PermSettingsRead, PermAutomate},
		AccessTTL: time.Hour, RefreshTTL: 30 * 24 * time.Hour, GrantMaxAge: 90 * 24 * time.Hour, UnusedClientTTL: 24 * time.Hour}
	return &oauthEnv{t: t, s: s, clk: clk, sys: sys, admin: u}
}

// session is a freshly signed-in browser session of u.
func (e *oauthEnv) session(u *User) context.Context {
	return WithPrincipal(WithOAuthBrowser(context.Background(), testBrowser), &Principal{Kind: KindUser, UserID: u.ID, Username: u.Username, Role: u.Role,
		Perms: permSet(RolePermissions(u.Role)), AuthMethod: "password", SessionID: "ses_test", AuthAt: e.clk.Now()})
}

func (e *oauthEnv) user(name string, role Role) *User {
	e.t.Helper()
	u, err := e.s.CreateUser(e.sys, CreateUserInput{Username: name, DisplayName: name, Role: role, Password: testPassword})
	if err != nil {
		e.t.Fatal(err)
	}
	return u
}

func (e *oauthEnv) client(redirects ...string) *OAuthClient {
	e.t.Helper()
	if len(redirects) == 0 {
		redirects = []string{testRedirect}
	}
	c, secret, err := e.s.CreateOAuthClient(e.sys, OAuthClientInput{Kind: OAuthKindDCR, Name: "Test app", RedirectURIs: redirects, RegisteredIP: "192.0.2.1"})
	if err != nil {
		e.t.Fatal(err)
	}
	if secret != "" {
		e.t.Fatal("a public client got a secret")
	}
	return c
}

func pkce() (verifier, challenge string) {
	verifier = randomToken(32)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

func (e *oauthEnv) request(c *OAuthClient, scope, challenge string) string {
	e.t.Helper()
	req, offered, err := e.s.ParseOAuthScope(scope)
	if err != nil {
		e.t.Fatal(err)
	}
	id, err := e.s.CreateOAuthRequest(context.Background(), OAuthRequestInput{ClientID: c.ClientID, RedirectURI: c.RedirectURIs[0],
		State: "st-1", CodeChallenge: challenge, RequestedScopes: req, Scopes: offered, Browser: testBrowser})
	if err != nil {
		e.t.Fatal(err)
	}
	return id
}

type connected struct {
	client   *OAuthClient
	verifier string
	decision *OAuthDecision
	tokens   *OAuthTokenResponse
}

// connect runs authorize → consent → code exchange for u.
func (e *oauthEnv) connect(u *User, scopes ...Permission) *connected {
	e.t.Helper()
	if len(scopes) == 0 {
		scopes = []Permission{PermItemsRead, PermItemsWrite}
	}
	c := e.client()
	verifier, challenge := pkce()
	id := e.request(c, "items.read items.write settings.read automations.manage", challenge)
	d, err := e.s.ApproveOAuthRequest(e.session(u), id, scopes)
	if err != nil {
		e.t.Fatal(err)
	}
	tok, err := e.s.ExchangeOAuthCode(context.Background(), c, OAuthCodeExchange{Code: d.Code, RedirectURI: testRedirect, CodeVerifier: verifier})
	if err != nil {
		e.t.Fatal(err)
	}
	return &connected{client: c, verifier: verifier, decision: d, tokens: tok}
}

func oauthCode(err error) string {
	var oe *OAuthError
	if errors.As(err, &oe) {
		return oe.Code
	}
	return ""
}

func (e *oauthEnv) grantRevoked(id string) string {
	e.t.Helper()
	var reason *string
	if err := e.s.db.R.QueryRow(`SELECT revoked_reason FROM oauth_grants WHERE id = ?`, id).Scan(&reason); err != nil {
		e.t.Fatal(err)
	}
	if reason == nil {
		return ""
	}
	return *reason
}

func (e *oauthEnv) grantExists(id string) bool {
	var n int
	_ = e.s.db.R.QueryRow(`SELECT count(*) FROM oauth_grants WHERE id = ?`, id).Scan(&n)
	return n == 1
}

func (e *oauthEnv) auditCount(action string) int {
	e.t.Helper()
	var n int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM audit_log WHERE action = ?`, action).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func TestOAuthFlow(t *testing.T) {
	e := newOAuthEnv(t)
	cn := e.connect(e.admin)
	d, tok := cn.decision, cn.tokens
	if d.RedirectURI != testRedirect || d.State != "st-1" || d.ClientID != cn.client.ClientID || !strings.HasPrefix(d.GrantID, "oag_") {
		t.Fatalf("decision %+v", d)
	}
	if !strings.HasPrefix(tok.AccessToken, OAuthAccessPrefix) || !strings.HasPrefix(tok.RefreshToken, OAuthRefreshPrefix) ||
		tok.TokenType != "Bearer" || tok.ExpiresIn != 3600 || tok.Scope != "items.read items.write" {
		t.Fatalf("token response %+v", tok)
	}
	p, err := e.s.AuthenticateOAuthToken(context.Background(), tok.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	if p.Kind != KindToken || p.AuthMethod != "oauth" || p.TokenID != d.GrantID || p.UserID != e.admin.ID ||
		p.ClientID != cn.client.ClientID || p.Resource != testResource || p.Root {
		t.Fatalf("principal %+v", p)
	}
	if got := p.PermissionList(); !slices.Equal(got, []Permission{PermItemsRead, PermItemsWrite}) {
		t.Fatalf("perms %v", got)
	}
	// An OAuth token is not an API token, and a refresh token is not an access token.
	if _, err := e.s.AuthenticateToken(context.Background(), tok.AccessToken); err == nil {
		t.Fatal("OAuth token accepted as API token")
	}
	if _, err := e.s.AuthenticateOAuthToken(context.Background(), tok.RefreshToken); err == nil {
		t.Fatal("refresh token accepted as access token")
	}
	// Audit: the approval, and the token issue acting as the grant.
	var kind, tokenID string
	if err := e.s.db.R.QueryRow("SELECT actor_kind, token_id FROM audit_log WHERE action = 'oauth.token.issue'").Scan(&kind, &tokenID); err != nil {
		t.Fatal(err)
	}
	if kind != "token" || tokenID != d.GrantID || e.auditCount("oauth.grant.approve") != 1 || e.auditCount("oauth.client.register") != 1 {
		t.Fatalf("audit: %s %s", kind, tokenID)
	}
	gs, err := e.s.ListOAuthGrants(context.Background(), e.admin.ID)
	if err != nil || len(gs) != 1 || gs[0].ID != d.GrantID || gs[0].ClientName != "Test app" || gs[0].ExpiresAt == nil || gs[0].LastUsedAt == nil {
		t.Fatalf("grants %+v %v", gs, err)
	}
}

func TestOAuthCodeChecks(t *testing.T) {
	e := newOAuthEnv(t)
	c := e.client()
	other := e.client()
	verifier, challenge := pkce()
	approve := func() *OAuthDecision {
		d, err := e.s.ApproveOAuthRequest(e.session(e.admin), e.request(c, "", challenge), []Permission{PermItemsRead})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	ex := func(cl *OAuthClient, code, redirect, ver, res string) error {
		_, err := e.s.ExchangeOAuthCode(context.Background(), cl, OAuthCodeExchange{Code: code, RedirectURI: redirect, CodeVerifier: ver, Resource: res})
		return err
	}
	d := approve()
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"unknown code":          {ex(c, "nope", testRedirect, verifier, ""), OAuthInvalidGrant},
		"empty code":            {ex(c, "", testRedirect, verifier, ""), OAuthInvalidGrant},
		"other client":          {ex(other, d.Code, testRedirect, verifier, ""), OAuthInvalidGrant},
		"other redirect":        {ex(c, d.Code, "https://app.example.com/other", verifier, ""), OAuthInvalidGrant},
		"wrong verifier":        {ex(c, d.Code, testRedirect, randomToken(32), ""), OAuthInvalidGrant},
		"short verifier":        {ex(c, d.Code, testRedirect, "abc", ""), OAuthInvalidGrant},
		"challenge as verifier": {ex(c, d.Code, testRedirect, challenge, ""), OAuthInvalidGrant},
		"other resource":        {ex(c, d.Code, testRedirect, verifier, "https://orbit.example.com/api/v1/items"), OAuthInvalidTarget},
	} {
		if oauthCode(tc.err) != tc.want {
			t.Errorf("%s: got %v, want %s", name, tc.err, tc.want)
		}
	}
	// Failed attempts neither consume the code nor revoke the grant.
	if err := ex(c, d.Code, testRedirect, verifier, testResource); err != nil {
		t.Fatalf("valid exchange after failures: %v", err)
	}
	if e.grantRevoked(d.GrantID) != "" {
		t.Fatal("grant revoked by failed attempts")
	}
	// Codes live 60 seconds.
	d2 := approve()
	e.clk.Advance(OAuthCodeTTL)
	if err := ex(c, d2.Code, testRedirect, verifier, ""); oauthCode(err) != OAuthInvalidGrant {
		t.Fatalf("expired code: %v", err)
	}
	d3 := approve()
	e.clk.Advance(OAuthCodeTTL - time.Second)
	if err := ex(c, d3.Code, testRedirect, verifier, ""); err != nil {
		t.Fatalf("code within TTL: %v", err)
	}
}

func TestOAuthCodeReuseRevokesGrant(t *testing.T) {
	e := newOAuthEnv(t)
	cn := e.connect(e.admin)
	_, err := e.s.ExchangeOAuthCode(context.Background(), cn.client, OAuthCodeExchange{Code: cn.decision.Code, RedirectURI: testRedirect, CodeVerifier: cn.verifier})
	if oauthCode(err) != OAuthInvalidGrant {
		t.Fatalf("second use: %v", err)
	}
	if r := e.grantRevoked(cn.decision.GrantID); r != "reuse" {
		t.Fatalf("revoked_reason %q", r)
	}
	if _, err := e.s.AuthenticateOAuthToken(context.Background(), cn.tokens.AccessToken); err == nil {
		t.Fatal("access token still valid after code reuse")
	}
	if _, err := e.s.RefreshOAuthToken(context.Background(), cn.client, OAuthRefresh{RefreshToken: cn.tokens.RefreshToken}); oauthCode(err) != OAuthInvalidGrant {
		t.Fatalf("refresh after code reuse: %v", err)
	}
	if e.auditCount("oauth.code.reused") != 1 || e.auditCount("oauth.grant.revoke") != 1 {
		t.Fatal("reuse not audited")
	}
}

func TestOAuthRefreshRotation(t *testing.T) {
	e := newOAuthEnv(t)
	cn := e.connect(e.admin)
	ctx := context.Background()
	e.clk.Advance(time.Hour) // the access token has expired
	if _, err := e.s.AuthenticateOAuthToken(ctx, cn.tokens.AccessToken); err == nil {
		t.Fatal("access token valid after its TTL")
	}
	next, err := e.s.RefreshOAuthToken(ctx, cn.client, OAuthRefresh{RefreshToken: cn.tokens.RefreshToken, Resource: testResource})
	if err != nil {
		t.Fatal(err)
	}
	if next.RefreshToken == cn.tokens.RefreshToken || next.AccessToken == cn.tokens.AccessToken || next.Scope != "items.read items.write" {
		t.Fatalf("not rotated: %+v", next)
	}
	if _, err := e.s.AuthenticateOAuthToken(ctx, next.AccessToken); err != nil {
		t.Fatal(err)
	}
	// Narrowing the scope affects only the new access token.
	narrow, err := e.s.RefreshOAuthToken(ctx, cn.client, OAuthRefresh{RefreshToken: next.RefreshToken, Scope: []Permission{PermItemsRead}})
	if err != nil || narrow.Scope != "items.read" {
		t.Fatalf("narrow: %+v %v", narrow, err)
	}
	p, err := e.s.AuthenticateOAuthToken(ctx, narrow.AccessToken)
	if err != nil || p.Can(PermItemsWrite) || !p.Can(PermItemsRead) {
		t.Fatalf("narrowed principal %+v %v", p, err)
	}
	for name, tc := range map[string]struct {
		in   OAuthRefresh
		want string
	}{
		"widen":          {OAuthRefresh{RefreshToken: narrow.RefreshToken, Scope: []Permission{PermSettingsRead}}, OAuthInvalidScope},
		"other resource": {OAuthRefresh{RefreshToken: narrow.RefreshToken, Resource: "https://evil.example.com/mcp"}, OAuthInvalidTarget},
		"garbage":        {OAuthRefresh{RefreshToken: "orb_rt_x"}, OAuthInvalidGrant},
		"access token":   {OAuthRefresh{RefreshToken: narrow.AccessToken}, OAuthInvalidGrant},
	} {
		if _, err := e.s.RefreshOAuthToken(ctx, cn.client, tc.in); oauthCode(err) != tc.want {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := e.s.RefreshOAuthToken(ctx, e.client(), OAuthRefresh{RefreshToken: narrow.RefreshToken}); oauthCode(err) != OAuthInvalidGrant {
		t.Fatalf("other client: %v", err)
	}
	if e.grantRevoked(cn.decision.GrantID) != "" {
		t.Fatal("refused requests revoked the grant")
	}
	// Strict reuse detection: the rotated token comes back.
	if _, err := e.s.RefreshOAuthToken(ctx, cn.client, OAuthRefresh{RefreshToken: next.RefreshToken}); oauthCode(err) != OAuthInvalidGrant {
		t.Fatalf("reuse: %v", err)
	}
	if r := e.grantRevoked(cn.decision.GrantID); r != "reuse" {
		t.Fatalf("revoked_reason %q", r)
	}
	if _, err := e.s.AuthenticateOAuthToken(ctx, narrow.AccessToken); err == nil {
		t.Fatal("tokens survive refresh reuse")
	}
	if _, err := e.s.RefreshOAuthToken(ctx, cn.client, OAuthRefresh{RefreshToken: narrow.RefreshToken}); err == nil {
		t.Fatal("newest refresh token survives reuse")
	}
	if e.auditCount("oauth.refresh.reused") != 1 {
		t.Fatal("reuse not audited")
	}
}

// Concurrent refreshes with one token: exactly one wins, the others are
// reuse and revoke the grant.
func TestOAuthRefreshRace(t *testing.T) {
	e := newOAuthEnv(t)
	cn := e.connect(e.admin)
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, invalid := 0, 0
	start := make(chan struct{})
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := e.s.RefreshOAuthToken(context.Background(), cn.client, OAuthRefresh{RefreshToken: cn.tokens.RefreshToken})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case oauthCode(err) == OAuthInvalidGrant:
				invalid++
			default:
				t.Errorf("unexpected error %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if ok != 1 || invalid != 7 {
		t.Fatalf("ok %d invalid %d", ok, invalid)
	}
	if r := e.grantRevoked(cn.decision.GrantID); r != "reuse" {
		t.Fatalf("revoked_reason %q", r)
	}
}

func TestOAuthLifetimes(t *testing.T) {
	e := newOAuthEnv(t)
	ctx := context.Background()
	idle := e.connect(e.admin)
	// A refresh token expires after 30 idle days.
	e.clk.Advance(30 * 24 * time.Hour)
	if _, err := e.s.RefreshOAuthToken(ctx, idle.client, OAuthRefresh{RefreshToken: idle.tokens.RefreshToken}); oauthCode(err) != OAuthInvalidGrant {
		t.Fatalf("idle refresh: %v", err)
	}
	// Used within its idle time, it carries on until the grant's 90 days.
	cn := e.connect(e.admin)
	tok := cn.tokens
	for range 3 {
		e.clk.Advance(29 * 24 * time.Hour)
		next, err := e.s.RefreshOAuthToken(ctx, cn.client, OAuthRefresh{RefreshToken: tok.RefreshToken})
		if err != nil {
			t.Fatal(err)
		}
		tok = next
	}
	e.clk.Advance(2*24*time.Hour + 23*time.Hour) // 89 days 23 hours
	next, err := e.s.RefreshOAuthToken(ctx, cn.client, OAuthRefresh{RefreshToken: tok.RefreshToken})
	if err != nil || next.ExpiresIn != 3600 {
		t.Fatalf("an hour before the end: %+v %v", next, err)
	}
	e.clk.Advance(30 * time.Minute)
	last, err := e.s.RefreshOAuthToken(ctx, cn.client, OAuthRefresh{RefreshToken: next.RefreshToken})
	if err != nil || last.ExpiresIn != 1800 {
		t.Fatalf("tokens are cut to the grant's end: %+v %v", last, err)
	}
	e.clk.Advance(30 * time.Minute)
	if _, err := e.s.AuthenticateOAuthToken(ctx, last.AccessToken); err == nil {
		t.Fatal("token outlived the grant")
	}
	if _, err := e.s.RefreshOAuthToken(ctx, cn.client, OAuthRefresh{RefreshToken: last.RefreshToken}); oauthCode(err) != OAuthInvalidGrant {
		t.Fatalf("refresh after grant max age: %v", err)
	}
	if gs, _ := e.s.ListOAuthGrants(ctx, e.admin.ID); len(gs) != 0 {
		t.Fatalf("expired grants listed: %+v", gs)
	}
}

// Effective permissions are the grant ∩ the allowlist ∩ the user's current role.
func TestOAuthPermissionsAtUse(t *testing.T) {
	e := newOAuthEnv(t)
	ctx := context.Background()
	e.user("other-admin", RoleAdmin)
	cn := e.connect(e.admin, PermItemsRead, PermItemsWrite, PermAutomate)
	p, err := e.s.AuthenticateOAuthToken(ctx, cn.tokens.AccessToken)
	if err != nil || !p.Can(PermAutomate) {
		t.Fatalf("%+v %v", p, err)
	}
	member := RoleMember
	if _, err := e.s.UpdateUser(e.sys, e.admin.ID, UpdateUserInput{Role: &member}); err != nil {
		t.Fatal(err)
	}
	p, err = e.s.AuthenticateOAuthToken(ctx, cn.tokens.AccessToken)
	if err != nil || p.Can(PermAutomate) || !p.Can(PermItemsWrite) {
		t.Fatalf("after demotion %v %v", p, err)
	}
	// Taking a scope off the allowlist takes it from existing grants.
	e.s.o.OAuth.Scopes = []Permission{PermItemsRead}
	p, err = e.s.AuthenticateOAuthToken(ctx, cn.tokens.AccessToken)
	if err != nil || !slices.Equal(p.PermissionList(), []Permission{PermItemsRead}) {
		t.Fatalf("after allowlist change %v %v", p, err)
	}
	// Never-grantable permissions stay out even if configured.
	e.s.o.OAuth.Scopes = []Permission{PermItemsRead, PermUsersManage, PermTokensManage, PermAuditRead, PermSettingsWrite}
	if got := e.s.OAuthScopes(); !slices.Equal(got, []Permission{PermItemsRead}) {
		t.Fatalf("OAuthScopes %v", got)
	}
	if _, offered, _ := e.s.ParseOAuthScope("items.read tokens.manage"); !slices.Equal(offered, []Permission{PermItemsRead}) {
		t.Fatalf("offered %v", offered)
	}
}

func TestOAuthUserStateRevokes(t *testing.T) {
	e := newOAuthEnv(t)
	ctx := context.Background()
	bob := e.user("bob", RoleMember)
	// The user's own password change keeps connected apps (D13).
	cn := e.connect(bob)
	if err := e.s.ChangePassword(e.session(bob), bob.ID, "ses_test", testPassword, "another long password"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.AuthenticateOAuthToken(ctx, cn.tokens.AccessToken); err != nil {
		t.Fatalf("own password change revoked the app: %v", err)
	}
	// An administrator's reset revokes.
	if err := e.s.SetPassword(e.sys, bob.ID, "a reset long password"); err != nil {
		t.Fatal(err)
	}
	if e.grantRevoked(cn.decision.GrantID) != "admin" {
		t.Fatal("admin reset kept the grant")
	}
	cn2 := e.connect(bob)
	pw := "yet another long password"
	if _, err := e.s.UpdateUser(e.sys, bob.ID, UpdateUserInput{Password: &pw}); err != nil {
		t.Fatal(err)
	}
	if e.grantRevoked(cn2.decision.GrantID) != "admin" {
		t.Fatal("admin password update kept the grant")
	}
	// So does disabling.
	cn3 := e.connect(bob)
	yes := true
	if _, err := e.s.UpdateUser(e.sys, bob.ID, UpdateUserInput{Disabled: &yes}); err != nil {
		t.Fatal(err)
	}
	if e.grantRevoked(cn3.decision.GrantID) != "admin" {
		t.Fatal("disable kept the grant")
	}
	if _, err := e.s.AuthenticateOAuthToken(ctx, cn3.tokens.AccessToken); err == nil {
		t.Fatal("disabled user's token valid")
	}
}

func TestOAuthDisabledUserTokenInvalid(t *testing.T) {
	e := newOAuthEnv(t)
	bob := e.user("bob", RoleMember)
	cn := e.connect(bob)
	// Disabled without revocation (directly in the database): still refused.
	if _, err := e.s.db.W.Exec("UPDATE users SET disabled_at = 1 WHERE id = ?", bob.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.AuthenticateOAuthToken(context.Background(), cn.tokens.AccessToken); err == nil {
		t.Fatal("token of a disabled user accepted")
	}
	if _, err := e.s.RefreshOAuthToken(context.Background(), cn.client, OAuthRefresh{RefreshToken: cn.tokens.RefreshToken}); oauthCode(err) != OAuthInvalidGrant {
		t.Fatalf("refresh for disabled user: %v", err)
	}
}

// Secrets are stored only as SHA-256 hashes: no table holds a raw value.
func TestOAuthStoresOnlyHashes(t *testing.T) {
	e := newOAuthEnv(t)
	sc, secret, err := e.s.CreateOAuthClient(e.sys, OAuthClientInput{Kind: OAuthKindStatic, Name: "Static", RedirectURIs: []string{testRedirect},
		AuthMethod: OAuthAuthSecretBasic})
	if err != nil {
		t.Fatal(err)
	}
	c := e.client()
	_, challenge := pkce()
	reqID := e.request(c, "", challenge)
	cn := e.connect(e.admin)
	pending, err := e.s.ApproveOAuthRequest(e.session(e.admin), e.request(c, "", challenge), []Permission{PermItemsRead})
	if err != nil {
		t.Fatal(err)
	}
	secrets := []string{secret, reqID, cn.decision.Code, pending.Code, cn.tokens.AccessToken, cn.tokens.RefreshToken}
	scan := func(table string) {
		rows, err := e.s.db.R.Query("SELECT * FROM " + table)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			for i, v := range vals {
				var s string
				switch x := v.(type) {
				case string:
					s = x
				case []byte:
					s = string(x)
				}
				for _, sec := range secrets {
					if s != "" && strings.Contains(s, sec) {
						t.Errorf("%s.%s holds a raw secret", table, cols[i])
					}
				}
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	}
	for _, table := range []string{"oauth_clients", "oauth_requests", "oauth_codes", "oauth_tokens", "oauth_grants", "oauth_consents", "audit_log"} {
		scan(table)
	}
	var hash string
	if err := e.s.db.R.QueryRow("SELECT client_secret_hash FROM oauth_clients WHERE id = ?", sc.ID).Scan(&hash); err != nil || hash != sha256Hex(secret) {
		t.Fatalf("secret hash %v", err)
	}
	var n int
	if err := e.s.db.R.QueryRow("SELECT count(*) FROM oauth_tokens WHERE token_hash IN (?, ?)", sha256Hex(cn.tokens.AccessToken),
		sha256Hex(cn.tokens.RefreshToken)).Scan(&n); err != nil || n != 2 {
		t.Fatalf("token hashes: %d %v", n, err)
	}
	if err := e.s.db.R.QueryRow("SELECT count(*) FROM oauth_requests WHERE id_hash = ?", sha256Hex(reqID)).Scan(&n); err != nil || n != 1 {
		t.Fatalf("request hash: %d %v", n, err)
	}
	if err := e.s.db.R.QueryRow("SELECT count(*) FROM oauth_codes WHERE code_hash = ?", sha256Hex(pending.Code)).Scan(&n); err != nil || n != 1 {
		t.Fatalf("code hash: %d %v", n, err)
	}
}

func TestOAuthConsent(t *testing.T) {
	e := newOAuthEnv(t)
	c := e.client()
	_, challenge := pkce()
	bob := e.user("bob", RoleMember)

	id := e.request(c, "items.read items.write automations.manage users.manage", challenge)
	r, err := e.s.GetOAuthRequest(e.session(bob), id)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.RequestedScopes, []string{"items.read", "items.write", "automations.manage", "users.manage"}) ||
		!slices.Equal(r.Scopes, []Permission{PermAutomate, PermItemsRead, PermItemsWrite}) ||
		!slices.Equal(r.Unavailable, []Permission{PermAutomate}) ||
		!slices.Equal(r.Preselected, []Permission{PermItemsRead, PermItemsWrite}) || r.Client.ID != c.ID || r.State != "st-1" {
		t.Fatalf("request view %+v", r)
	}
	// Bound to bob at first view: nobody else sees or decides it.
	if _, err := e.s.GetOAuthRequest(e.session(e.admin), id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other user view: %v", err)
	}
	if _, err := e.s.ApproveOAuthRequest(e.session(e.admin), id, []Permission{PermItemsRead}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other user approve: %v", err)
	}
	if _, err := e.s.DenyOAuthRequest(e.session(e.admin), id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other user deny: %v", err)
	}
	// Tokens and limited sessions cannot decide.
	tokCtx := WithPrincipal(context.Background(), &Principal{Kind: KindToken, UserID: bob.ID, Perms: permSet(memberPerms)})
	if _, err := e.s.ApproveOAuthRequest(tokCtx, id, []Permission{PermItemsRead}); !errors.As(err, new(ForbiddenError)) {
		t.Fatalf("token approve: %v", err)
	}
	limited := &Principal{Kind: KindUser, UserID: bob.ID, Perms: permSet(memberPerms), AuthAt: e.clk.Now(), Limit: LimitSecondFactor}
	if _, err := e.s.GetOAuthRequest(WithPrincipal(context.Background(), limited), id); !errors.As(err, new(ForbiddenError)) {
		t.Fatalf("limited session: %v", err)
	}
	// A stale sign-in must re-authenticate first (D3).
	e.s.o.ReauthWindow = 5 * time.Minute
	stale := e.session(bob)
	e.clk.Advance(6 * time.Minute)
	if _, err := e.s.ApproveOAuthRequest(stale, id, []Permission{PermItemsRead}); !errors.Is(err, ErrReauthRequired) {
		t.Fatalf("stale approve: %v", err)
	}
	for name, tc := range map[string]struct {
		scopes []Permission
		ok     func(error) bool
	}{
		"not offered":     {[]Permission{PermItemsRead, PermSettingsRead}, func(err error) bool { return errors.As(err, new(ValidationError)) }},
		"never grantable": {[]Permission{PermItemsRead, PermUsersManage}, func(err error) bool { return errors.As(err, new(ValidationError)) }},
		"not in role":     {[]Permission{PermItemsRead, PermAutomate}, func(err error) bool { return errors.As(err, new(ForbiddenError)) }},
		"no items.read":   {[]Permission{PermItemsWrite}, func(err error) bool { return errors.As(err, new(ValidationError)) }},
		"empty":           {nil, func(err error) bool { return errors.As(err, new(ValidationError)) }},
	} {
		if _, err := e.s.ApproveOAuthRequest(e.session(bob), id, tc.scopes); !tc.ok(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Refused choices left the request usable; a decision is single use.
	d, err := e.s.ApproveOAuthRequest(e.session(bob), id, []Permission{PermItemsRead, PermItemsRead})
	if err != nil || d.Code == "" {
		t.Fatal(err)
	}
	if _, err := e.s.ApproveOAuthRequest(e.session(bob), id, []Permission{PermItemsRead}); !errors.Is(err, ErrOAuthRequestGone) {
		t.Fatalf("second approve: %v", err)
	}
	if _, err := e.s.DenyOAuthRequest(e.session(bob), id); !errors.Is(err, ErrOAuthRequestGone) {
		t.Fatalf("deny after approve: %v", err)
	}

	// The next consent for this client pre-selects what bob granted (D11).
	id2 := e.request(c, "items.read items.write", challenge)
	r2, err := e.s.GetOAuthRequest(e.session(bob), id2)
	if err != nil || !slices.Equal(r2.Preselected, []Permission{PermItemsRead}) {
		t.Fatalf("preselected %+v %v", r2, err)
	}
	// Another user has nothing remembered.
	id3 := e.request(c, "items.read items.write", challenge)
	r3, err := e.s.GetOAuthRequest(e.session(e.admin), id3)
	if err != nil || !slices.Equal(r3.Preselected, []Permission{PermItemsRead, PermItemsWrite}) {
		t.Fatalf("admin preselected %+v %v", r3, err)
	}

	// Deny: no code, audited, single use.
	dd, err := e.s.DenyOAuthRequest(e.session(bob), id2)
	if err != nil || dd.Code != "" || dd.RedirectURI != testRedirect || dd.State != "st-1" {
		t.Fatalf("deny %+v %v", dd, err)
	}
	if _, err := e.s.ApproveOAuthRequest(e.session(bob), id2, []Permission{PermItemsRead}); !errors.Is(err, ErrOAuthRequestGone) {
		t.Fatalf("approve after deny: %v", err)
	}
	if e.auditCount("oauth.grant.deny") != 1 {
		t.Fatal("deny not audited")
	}

	// Requests expire after 10 minutes.
	id4 := e.request(c, "", challenge)
	e.clk.Advance(OAuthRequestTTL)
	if _, err := e.s.GetOAuthRequest(e.session(bob), id4); !errors.Is(err, ErrOAuthRequestGone) {
		t.Fatalf("expired request: %v", err)
	}
	if _, err := e.s.GetOAuthRequest(e.session(bob), "unknown"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown request: %v", err)
	}
}

// A request can be viewed and decided only from the browser that started it.
func TestOAuthBrowserBinding(t *testing.T) {
	e := newOAuthEnv(t)
	c := e.client()
	_, challenge := pkce()
	id := e.request(c, "items.read", challenge)
	for name, ctx := range map[string]context.Context{
		"no cookie":    WithOAuthBrowser(e.session(e.admin), ""),
		"wrong cookie": WithOAuthBrowser(e.session(e.admin), "another-browser-nonce-0123456789"),
	} {
		if _, err := e.s.GetOAuthRequest(ctx, id); !errors.Is(err, ErrOAuthRequestGone) {
			t.Errorf("%s view: %v", name, err)
		}
		if _, err := e.s.ApproveOAuthRequest(ctx, id, []Permission{PermItemsRead}); !errors.Is(err, ErrOAuthRequestGone) {
			t.Errorf("%s approve: %v", name, err)
		}
		if _, err := e.s.DenyOAuthRequest(ctx, id); !errors.Is(err, ErrOAuthRequestGone) {
			t.Errorf("%s deny: %v", name, err)
		}
	}
	// The failed attempts did not bind or consume the request.
	if _, err := e.s.GetOAuthRequest(e.session(e.admin), id); err != nil {
		t.Fatalf("right browser: %v", err)
	}
}

func TestOAuthCreateRequest(t *testing.T) {
	e := newOAuthEnv(t)
	c := e.client(testRedirect, "http://127.0.0.1:8123/cb")
	_, challenge := pkce()
	ok := OAuthRequestInput{ClientID: c.ClientID, RedirectURI: testRedirect, CodeChallenge: challenge, Scopes: []Permission{PermItemsRead}, Browser: testBrowser}
	for name, tc := range map[string]struct {
		mod  func(*OAuthRequestInput)
		want string
	}{
		"ok":                  {func(*OAuthRequestInput) {}, ""},
		"resource given":      {func(in *OAuthRequestInput) { in.Resource = testResource }, ""},
		"loopback other port": {func(in *OAuthRequestInput) { in.RedirectURI = "http://127.0.0.1:9999/cb" }, ""},
		"loopback other path": {func(in *OAuthRequestInput) { in.RedirectURI = "http://127.0.0.1:9999/other" }, OAuthInvalidRequest},
		"unknown client":      {func(in *OAuthRequestInput) { in.ClientID = "ocl_nope" }, OAuthInvalidClient},
		"unregistered":        {func(in *OAuthRequestInput) { in.RedirectURI = "https://app.example.com/callback/" }, OAuthInvalidRequest},
		"case differs":        {func(in *OAuthRequestInput) { in.RedirectURI = "https://APP.example.com/callback" }, OAuthInvalidRequest},
		"plain challenge":     {func(in *OAuthRequestInput) { in.CodeChallenge = "short" }, OAuthInvalidRequest},
		"no challenge":        {func(in *OAuthRequestInput) { in.CodeChallenge = "" }, OAuthInvalidRequest},
		"long state":          {func(in *OAuthRequestInput) { in.State = strings.Repeat("s", 1025) }, OAuthInvalidRequest},
		"other resource":      {func(in *OAuthRequestInput) { in.Resource = "https://orbit.example.com/api/v1/mcp/" }, OAuthInvalidTarget},
		"no scopes":           {func(in *OAuthRequestInput) { in.Scopes = nil }, OAuthInvalidScope},
		"no browser":          {func(in *OAuthRequestInput) { in.Browser = "" }, OAuthInvalidRequest},
		"scope off list":      {func(in *OAuthRequestInput) { in.Scopes = []Permission{PermItemsRead, PermAuditRead} }, OAuthInvalidScope},
	} {
		in := ok
		tc.mod(&in)
		_, err := e.s.CreateOAuthRequest(context.Background(), in)
		if got := oauthCode(err); got != tc.want || (tc.want == "" && err != nil) {
			t.Errorf("%s: got %v, want %q", name, err, tc.want)
		}
	}
	// A missing resource defaults to the MCP resource (D5).
	id, err := e.s.CreateOAuthRequest(context.Background(), ok)
	if err != nil {
		t.Fatal(err)
	}
	r, err := e.s.GetOAuthRequest(e.session(e.admin), id)
	if err != nil || r.Resource != testResource {
		t.Fatalf("resource %+v %v", r, err)
	}
}

func TestParseOAuthScope(t *testing.T) {
	e := newOAuthEnv(t)
	e.s.o.OAuth.Scopes = []Permission{PermItemsRead, PermItemsWrite, PermSettingsRead}
	for _, tc := range []struct {
		in        string
		requested []string
		offered   []Permission
		err       string
	}{
		{"", []string{"items.read", "items.write"}, []Permission{PermItemsRead, PermItemsWrite}, ""},
		{"openid offline_access", []string{"items.read", "items.write"}, []Permission{PermItemsRead, PermItemsWrite}, ""},
		{"items.read  items.read", []string{"items.read"}, []Permission{PermItemsRead}, ""},
		{"settings.read users.manage items.read", []string{"settings.read", "users.manage", "items.read"}, []Permission{PermItemsRead, PermSettingsRead}, ""},
		{"automations.manage items.write", []string{"automations.manage", "items.write"}, []Permission{PermItemsRead, PermItemsWrite}, ""},
		{"items.write", []string{"items.write"}, []Permission{PermItemsRead, PermItemsWrite}, ""},
		{"settings.read", []string{"settings.read"}, []Permission{PermItemsRead, PermSettingsRead}, ""},
		{"bogus", nil, nil, OAuthInvalidScope},
		{"users.manage root", nil, nil, OAuthInvalidScope},
		{"email", nil, nil, OAuthInvalidScope},
	} {
		req, off, err := e.s.ParseOAuthScope(tc.in)
		if oauthCode(err) != tc.err || !slices.Equal(req, tc.requested) || !slices.Equal(off, tc.offered) {
			t.Errorf("%q: %v %v %v", tc.in, req, off, err)
		}
	}
}

func TestOAuthRedirectURIs(t *testing.T) {
	e := newOAuthEnv(t)
	for uri, ok := range map[string]bool{
		"https://chatgpt.com/connector_platform_oauth_redirect": true,
		"https://app.example.com/cb?x=1":                        true,
		"http://127.0.0.1:3000/cb":                              true,
		"http://localhost/cb":                                   true,
		"http://[::1]:8080/cb":                                  true,
		"http://app.example.com/cb":                             false,
		"https://app.example.com/cb#frag":                       false,
		"https://user@app.example.com/cb":                       false,
		"com.example.app:/cb":                                   false,
		"javascript:alert(1)":                                   false,
		"/relative":                                             false,
		"https:///nohost":                                       false,
		"":                                                      false,
		"https://a.example.com/" + strings.Repeat("x", 2048): false,
	} {
		if err := e.s.ValidRedirectURI(uri); (err == nil) != ok {
			t.Errorf("%q: %v", uri, err)
		}
	}
	e.s.o.OAuth.RedirectHosts = []string{"chatgpt.com", "*.example.com"}
	for uri, ok := range map[string]bool{
		"https://chatgpt.com/cb":         true,
		"https://CHATGPT.com/cb":         true,
		"https://a.example.com/cb":       true,
		"https://example.com/cb":         false,
		"https://evilchatgpt.com/cb":     false,
		"https://chatgpt.com.evil.io/cb": false,
		"http://127.0.0.1:3000/cb":       false,
	} {
		if err := e.s.ValidRedirectURI(uri); (err == nil) != ok {
			t.Errorf("allowlist %q: %v", uri, err)
		}
	}
	reg := []string{"https://app.example.com/cb", "http://127.0.0.1:3000/cb?a=1"}
	for uri, ok := range map[string]bool{
		"https://app.example.com/cb":     true,
		"https://app.example.com/cb/":    false,
		"https://app.example.com:443/cb": false,
		"http://127.0.0.1:4000/cb?a=1":   true,
		"http://127.0.0.1/cb?a=1":        true,
		"http://127.0.0.1:4000/cb?a=2":   false,
		"http://localhost:4000/cb?a=1":   false,
		"http://127.0.0.1:4000/cb?a=1#x": false,
		"https://127.0.0.1:3000/cb?a=1":  false,
	} {
		if RedirectURIMatches(reg, uri) != ok {
			t.Errorf("match %q: want %v", uri, ok)
		}
	}
}

func TestOAuthClients(t *testing.T) {
	e := newOAuthEnv(t)
	ctx := context.Background()
	admin := e.session(e.admin)
	for name, in := range map[string]OAuthClientInput{
		"dcr with secret":   {Kind: OAuthKindDCR, Name: "x", RedirectURIs: []string{testRedirect}, AuthMethod: OAuthAuthSecretPost},
		"unknown kind":      {Kind: "other", Name: "x", RedirectURIs: []string{testRedirect}},
		"no name":           {Kind: OAuthKindDCR, Name: " \x07 ", RedirectURIs: []string{testRedirect}},
		"long name":         {Kind: OAuthKindDCR, Name: strings.Repeat("n", 101), RedirectURIs: []string{testRedirect}},
		"no redirect":       {Kind: OAuthKindDCR, Name: "x"},
		"bad redirect":      {Kind: OAuthKindDCR, Name: "x", RedirectURIs: []string{"http://example.com/cb"}},
		"too many":          {Kind: OAuthKindDCR, Name: "x", RedirectURIs: slices.Repeat([]string{testRedirect}, 11)},
		"cimd without url":  {Kind: OAuthKindCIMD, Name: "x", RedirectURIs: []string{testRedirect}},
		"dcr with id":       {Kind: OAuthKindDCR, ClientID: "mine", Name: "x", RedirectURIs: []string{testRedirect}},
		"static bad method": {Kind: OAuthKindStatic, Name: "x", RedirectURIs: []string{testRedirect}, AuthMethod: "private_key_jwt"},
		"bad metadata":      {Kind: OAuthKindDCR, Name: "x", RedirectURIs: []string{testRedirect}, Metadata: []byte("{")},
	} {
		if _, _, err := e.s.CreateOAuthClient(admin, in); !errors.As(err, new(ValidationError)) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Control and bidi characters are dropped from names.
	c, _, err := e.s.CreateOAuthClient(admin, OAuthClientInput{Kind: OAuthKindDCR, Name: "  Evil\xe2\x80\xaeApp\n ", RedirectURIs: []string{testRedirect, testRedirect}})
	if err != nil || c.Name != "EvilApp" || len(c.RedirectURIs) != 1 || c.ClientID != c.ID || c.CreatedBy != "" {
		t.Fatalf("dcr %+v %v", c, err)
	}
	cimd, _, err := e.s.CreateOAuthClient(admin, OAuthClientInput{Kind: OAuthKindCIMD, ClientID: "https://chatgpt.com/oauth/client.json", Name: "ChatGPT",
		RedirectURIs: []string{"https://chatgpt.com/connector_platform_oauth_redirect"}})
	if err != nil || cimd.ClientID != "https://chatgpt.com/oauth/client.json" {
		t.Fatalf("cimd %+v %v", cimd, err)
	}
	if _, _, err := e.s.CreateOAuthClient(admin, OAuthClientInput{Kind: OAuthKindCIMD, ClientID: cimd.ClientID, Name: "dup", RedirectURIs: []string{testRedirect}}); !errors.As(err, new(ValidationError)) {
		t.Fatalf("duplicate cimd: %v", err)
	}

	// A confidential static client (client_secret_basic).
	sc, secret, err := e.s.CreateOAuthClient(admin, OAuthClientInput{Kind: OAuthKindStatic, Name: "Static", RedirectURIs: []string{testRedirect}, AuthMethod: OAuthAuthSecretBasic})
	if err != nil || !strings.HasPrefix(secret, OAuthSecretPrefix) || sc.CreatedBy != e.admin.ID || !sc.Confidential() {
		t.Fatalf("static %+v %v", sc, err)
	}
	authn := func(id, sec, method string) error {
		_, err := e.s.AuthenticateOAuthClient(ctx, OAuthClientCredentials{ClientID: id, Secret: sec, Method: method})
		return err
	}
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"static ok":          {authn(sc.ClientID, secret, OAuthAuthSecretBasic), ""},
		"static wrong":       {authn(sc.ClientID, secret+"x", OAuthAuthSecretBasic), OAuthInvalidClient},
		"static other":       {authn(sc.ClientID, OAuthSecretPrefix+randomToken(32), OAuthAuthSecretBasic), OAuthInvalidClient},
		"static no secret":   {authn(sc.ClientID, "", OAuthAuthNone), OAuthInvalidClient},
		"static post":        {authn(sc.ClientID, secret, OAuthAuthSecretPost), OAuthInvalidClient},
		"public ok":          {authn(c.ClientID, "", OAuthAuthNone), ""},
		"public with secret": {authn(c.ClientID, "s", OAuthAuthSecretPost), OAuthInvalidClient},
		"public basic":       {authn(c.ClientID, "", OAuthAuthSecretBasic), OAuthInvalidClient},
		"unknown":            {authn("ocl_nope", "", OAuthAuthNone), OAuthInvalidClient},
		"empty":              {authn("", "", OAuthAuthNone), OAuthInvalidClient},
	} {
		if oauthCode(tc.err) != tc.want || (tc.want == "" && tc.err != nil) {
			t.Errorf("%s: %v", name, tc.err)
		}
	}
	post, postSecret, err := e.s.CreateOAuthClient(admin, OAuthClientInput{Kind: OAuthKindStatic, Name: "Post", RedirectURIs: []string{testRedirect}, AuthMethod: OAuthAuthSecretPost})
	if err != nil || authn(post.ClientID, postSecret, OAuthAuthSecretPost) != nil || authn(post.ClientID, postSecret, OAuthAuthSecretBasic) == nil {
		t.Fatalf("post client: %v", err)
	}
	if e.auditCount("oauth.client.authenticate") == 0 {
		t.Fatal("failed client authentication not audited")
	}
	// Rotation: the old secret stops working at once.
	rotated, next, err := e.s.RotateOAuthClientSecret(admin, sc.ID, sc.Revision)
	if err != nil || next == secret || !strings.HasPrefix(next, OAuthSecretPrefix) || rotated.SecretLast4 != next[len(next)-4:] ||
		rotated.Revision != sc.Revision+1 {
		t.Fatal(err)
	}
	if authn(sc.ClientID, secret, OAuthAuthSecretBasic) == nil || authn(sc.ClientID, next, OAuthAuthSecretBasic) != nil {
		t.Fatal("rotation")
	}
	if _, _, err := e.s.RotateOAuthClientSecret(admin, sc.ID, sc.Revision); !errors.Is(err, ErrRevisionMismatch) {
		t.Fatalf("rotate stale revision: %v", err)
	}
	if _, _, err := e.s.RotateOAuthClientSecret(admin, c.ID, 0); !errors.As(err, new(ValidationError)) {
		t.Fatalf("rotate public: %v", err)
	}
	// A public static client.
	if pc, s2, err := e.s.CreateOAuthClient(admin, OAuthClientInput{Kind: OAuthKindStatic, Name: "Public static", RedirectURIs: []string{testRedirect}}); err != nil || s2 != "" || pc.Confidential() {
		t.Fatalf("public static %v", err)
	}
	if list, err := e.s.ListOAuthClients(ctx); err != nil || len(list) != 5 {
		t.Fatalf("list %d %v", len(list), err)
	}
	// Deleting a client removes its grants and tokens.
	cn := e.connect(e.admin)
	if err := e.s.DeleteOAuthClient(admin, cn.client.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.AuthenticateOAuthToken(ctx, cn.tokens.AccessToken); err == nil {
		t.Fatal("token of a deleted client valid")
	}
	if err := e.s.DeleteOAuthClient(admin, cn.client.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete: %v", err)
	}
	if e.auditCount("oauth.client.delete") != 1 || e.auditCount("oauth.client.secret_rotate") != 1 {
		t.Fatal("client changes not audited")
	}
}

// A confidential static client runs the whole flow.
func TestOAuthStaticClientFlow(t *testing.T) {
	e := newOAuthEnv(t)
	ctx := context.Background()
	sc, secret, err := e.s.CreateOAuthClient(e.session(e.admin), OAuthClientInput{Kind: OAuthKindStatic, Name: "Static", RedirectURIs: []string{testRedirect},
		AuthMethod: OAuthAuthSecretPost})
	if err != nil {
		t.Fatal(err)
	}
	verifier, challenge := pkce()
	d, err := e.s.ApproveOAuthRequest(e.session(e.admin), e.request(sc, "", challenge), []Permission{PermItemsRead})
	if err != nil {
		t.Fatal(err)
	}
	cl, err := e.s.AuthenticateOAuthClient(ctx, OAuthClientCredentials{ClientID: sc.ClientID, Secret: secret, Method: OAuthAuthSecretPost})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := e.s.ExchangeOAuthCode(ctx, cl, OAuthCodeExchange{Code: d.Code, RedirectURI: testRedirect, CodeVerifier: verifier})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.AuthenticateOAuthToken(ctx, tok.AccessToken); err != nil {
		t.Fatal(err)
	}
}

func TestOAuthRevocation(t *testing.T) {
	e := newOAuthEnv(t)
	ctx := context.Background()
	cn := e.connect(e.admin)
	other := e.client()
	// Another client's revocation, an unknown or malformed token: ignored.
	for _, tok := range []string{cn.tokens.AccessToken, OAuthAccessPrefix + randomToken(32), "garbage"} {
		if err := e.s.RevokeOAuthToken(ctx, other, tok); err != nil {
			t.Fatal(err)
		}
	}
	if e.grantRevoked(cn.decision.GrantID) != "" {
		t.Fatal("revoked by another client")
	}
	// Revoking the refresh token revokes the grant and its access token.
	if err := e.s.RevokeOAuthToken(ctx, cn.client, cn.tokens.RefreshToken); err != nil {
		t.Fatal(err)
	}
	if e.grantRevoked(cn.decision.GrantID) != "client" {
		t.Fatal("not revoked by its client")
	}
	if _, err := e.s.AuthenticateOAuthToken(ctx, cn.tokens.AccessToken); err == nil {
		t.Fatal("access token valid after revocation")
	}
	if err := e.s.RevokeOAuthToken(ctx, cn.client, cn.tokens.AccessToken); err != nil {
		t.Fatal("a second revocation must succeed quietly")
	}

	// Users revoke their own grants; administrators any.
	bob := e.user("bob", RoleMember)
	b := e.connect(bob)
	a := e.connect(e.admin)
	if err := e.s.RevokeOAuthGrant(ctx, a.decision.GrantID, bob.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob revoking the admin's grant: %v", err)
	}
	if gs, _ := e.s.ListOAuthGrants(ctx, bob.ID); len(gs) != 1 || gs[0].ID != b.decision.GrantID {
		t.Fatalf("bob's grants %+v", gs)
	}
	if gs, _ := e.s.ListOAuthGrants(ctx, ""); len(gs) != 2 {
		t.Fatalf("all grants %d", len(gs))
	}
	if err := e.s.RevokeOAuthGrant(ctx, b.decision.GrantID, bob.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.s.RevokeOAuthGrant(ctx, b.decision.GrantID, bob.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second revoke: %v", err)
	}
	if err := e.s.RevokeOAuthGrant(e.sys, a.decision.GrantID, ""); err != nil {
		t.Fatal(err)
	}
	if e.grantRevoked(b.decision.GrantID) != "user" || e.grantRevoked(a.decision.GrantID) != "admin" {
		t.Fatal("reasons")
	}
	if gs, _ := e.s.ListOAuthGrants(ctx, ""); len(gs) != 0 {
		t.Fatalf("revoked grants listed: %d", len(gs))
	}
}

func TestOAuthPurge(t *testing.T) {
	e := newOAuthEnv(t)
	ctx := context.Background()
	count := func(table string) int {
		var n int
		if err := e.s.db.R.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	unused := e.client()
	static, _, err := e.s.CreateOAuthClient(e.sys, OAuthClientInput{Kind: OAuthKindStatic, Name: "S", RedirectURIs: []string{testRedirect}})
	if err != nil {
		t.Fatal(err)
	}
	_, challenge := pkce()
	e.request(unused, "", challenge)
	kept := e.connect(e.admin)
	revoked := e.connect(e.admin)
	if err := e.s.RevokeOAuthGrant(ctx, revoked.decision.GrantID, ""); err != nil {
		t.Fatal(err)
	}
	if err := e.s.PurgeOAuth(ctx); err != nil {
		t.Fatal(err)
	}
	if count("oauth_clients") != 4 || count("oauth_requests") != 3 || count("oauth_grants") != 2 || count("oauth_codes") != 2 {
		t.Fatal("purged too early")
	}
	e.clk.Advance(25 * time.Hour)
	next, err := e.s.RefreshOAuthToken(ctx, kept.client, OAuthRefresh{RefreshToken: kept.tokens.RefreshToken})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.PurgeOAuth(ctx); err != nil {
		t.Fatal(err)
	}
	// Requests and codes have expired; the unused client is gone; the
	// static client and the clients with grants stay.
	if count("oauth_requests") != 0 || count("oauth_codes") != 0 {
		t.Fatalf("requests %d codes %d", count("oauth_requests"), count("oauth_codes"))
	}
	if _, err := e.s.OAuthClientByID(ctx, unused.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("unused client kept")
	}
	if _, err := e.s.OAuthClientByID(ctx, static.ID); err != nil {
		t.Fatal("static client purged")
	}
	if _, err := e.s.OAuthClientByID(ctx, revoked.client.ID); err != nil {
		t.Fatal("client with a revoked grant purged before the grant")
	}
	e.clk.Advance(30 * 24 * time.Hour)
	if _, err := e.s.RefreshOAuthToken(ctx, kept.client, OAuthRefresh{RefreshToken: next.RefreshToken}); err == nil {
		t.Fatal("idle refresh accepted")
	}
	if err := e.s.PurgeOAuth(ctx); err != nil {
		t.Fatal(err)
	}
	// 30 days after its revocation the grant goes, and with it its unused
	// client; expired tokens are gone; the idle grant stays until its max age.
	if e.grantExists(revoked.decision.GrantID) || !e.grantExists(kept.decision.GrantID) {
		t.Fatal("grant purge")
	}
	if count("oauth_tokens") != 0 {
		t.Fatalf("tokens left: %d", count("oauth_tokens"))
	}
	if err := e.s.PurgeOAuth(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.OAuthClientByID(ctx, revoked.client.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("client of a purged grant kept")
	}
}
