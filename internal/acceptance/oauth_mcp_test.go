package acceptance_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/aurimasniekis/go-orbit/internal/apptest"
	"github.com/aurimasniekis/go-orbit/internal/audit"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/config"
)

// oauthGrant is an OAuth connection minted through the auth service (the
// browser endpoints are tested elsewhere): authorize, consent by the
// administrator, code exchange.
type oauthGrant struct {
	access, refresh, grantID string
	client                   *auth.OAuthClient
}

func connectOAuth(t *testing.T, e *apptest.Env, scopes ...auth.Permission) oauthGrant {
	t.Helper()
	a := e.App.Auth
	sys := audit.WithVia(auth.WithPrincipal(context.Background(), auth.System), "cli")
	const redirect = "https://app.example.com/callback"
	c, _, err := a.CreateOAuthClient(sys, auth.OAuthClientInput{Kind: auth.OAuthKindDCR, Name: "Test assistant", RedirectURIs: []string{redirect}})
	if err != nil {
		t.Fatal(err)
	}
	verifier := strings.Repeat("v", 43)
	sum := sha256.Sum256([]byte(verifier))
	requested, offered, err := a.ParseOAuthScope("items.read items.write settings.read")
	if err != nil {
		t.Fatal(err)
	}
	id, err := a.CreateOAuthRequest(context.Background(), auth.OAuthRequestInput{ClientID: c.ClientID, RedirectURI: redirect, State: "s",
		CodeChallenge: base64.RawURLEncoding.EncodeToString(sum[:]), RequestedScopes: requested, Scopes: offered, Browser: "browser-nonce-0123456789"})
	if err != nil {
		t.Fatal(err)
	}
	users, err := a.ListUsers(sys)
	if err != nil || len(users) == 0 || users[0].Username != "admin" {
		t.Fatalf("users: %v", err)
	}
	u := users[0]
	perms := map[auth.Permission]bool{}
	for _, p := range auth.RolePermissions(u.Role) {
		perms[p] = true
	}
	session := auth.WithPrincipal(auth.WithOAuthBrowser(context.Background(), "browser-nonce-0123456789"), &auth.Principal{Kind: auth.KindUser, UserID: u.ID, Username: u.Username, Role: u.Role,
		Perms: perms, AuthMethod: "password", SessionID: "ses_test", AuthAt: e.Clock.Now()})
	d, err := a.ApproveOAuthRequest(session, id, scopes)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := a.ExchangeOAuthCode(context.Background(), c, auth.OAuthCodeExchange{Code: d.Code, RedirectURI: redirect, CodeVerifier: verifier})
	if err != nil {
		t.Fatal(err)
	}
	return oauthGrant{access: tok.AccessToken, refresh: tok.RefreshToken, grantID: tok.GrantID, client: c}
}

// mcpPost sends one JSON-RPC request to the MCP endpoint.
func mcpPost(t *testing.T, e *apptest.Env, token string) *http.Response {
	t.Helper()
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`
	req, _ := http.NewRequest(http.MethodPost, e.Server.URL+"/api/v1/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

func TestOAuthMCPToolsAndAudit(t *testing.T) {
	e := start(t, oauthOn(nil))
	ctx := context.Background()
	g := connectOAuth(t, e, auth.PermItemsRead, auth.PermItemsWrite)
	cs := mcpSession(t, e, g.access)

	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*sdk.Tool{}
	for _, tl := range tools.Tools {
		byName[tl.Name] = tl
	}
	// Every tool declares the OAuth scope it needs.
	for name, want := range map[string]string{"capture": "items.write", "find_items": "items.read", "list_audit": "audit.read"} {
		tl := byName[name]
		if tl == nil {
			t.Fatalf("missing tool %s", name)
		}
		b, _ := json.Marshal(tl.Meta["securitySchemes"])
		if string(b) != `[{"scopes":["`+want+`"],"type":"oauth2"}]` {
			t.Errorf("%s securitySchemes: %s", name, b)
		}
	}

	var it item
	callTool(t, cs, "capture", map[string]any{"body": map[string]any{"text": "Water the plants"}}, &it)
	if it.Source != "mcp" {
		t.Fatalf("captured %+v", it)
	}
	var found itemPage
	callTool(t, cs, "find_items", map[string]any{"q": "plants"}, &found)
	if len(found.Items) != 1 {
		t.Fatalf("found %+v", found.Items)
	}
	rr, err := cs.ReadResource(ctx, &sdk.ReadResourceParams{URI: "orbit://views"})
	if err != nil || !strings.Contains(rr.Contents[0].Text, `"inbox"`) {
		t.Fatalf("views resource: %v", err)
	}

	// Writes are audited with the grant as token, via mcp and the client.
	for _, q := range []struct{ action, target string }{{"api.write", "capture-item"}, {"item.create", it.ID}} {
		var via, kind, token, details string
		if err := e.App.DB.R.QueryRow(`SELECT via, actor_kind, coalesce(token_id, ''), details FROM audit_log WHERE action = ? AND target_id = ?`,
			q.action, q.target).Scan(&via, &kind, &token, &details); err != nil {
			t.Fatalf("%s: %v", q.action, err)
		}
		var d map[string]any
		_ = json.Unmarshal([]byte(details), &d)
		if via != "mcp" || kind != "token" || token != g.grantID || !strings.HasPrefix(token, "oag_") || d["client_id"] != g.client.ClientID {
			t.Errorf("%s audit via=%s kind=%s token=%s details=%s", q.action, via, kind, token, details)
		}
	}
}

// The OAuth access token is bound to the MCP resource: presented anywhere
// but the MCP endpoint it is not accepted, whatever the path or headers.
func TestOAuthTokenAudience(t *testing.T) {
	e := start(t, oauthOn(nil))
	g := connectOAuth(t, e, auth.PermItemsRead, auth.PermItemsWrite)
	c := e.WithToken(g.access)
	for _, r := range []struct{ method, path string }{
		{http.MethodGet, "/items"}, {http.MethodGet, "/views"}, {http.MethodGet, "/label-keys"},
		{http.MethodPost, "/items"}, {http.MethodGet, "/tokens"}, {http.MethodPost, "/tokens"},
	} {
		resp := c.Do(r.method, r.path, map[string]any{"title": "x"})
		if resp.Status != http.StatusUnauthorized {
			t.Errorf("%s %s with an OAuth token: %d %s", r.method, r.path, resp.Status, resp.Body)
		}
	}
	// The session endpoint is public: it sees an anonymous caller.
	if resp := c.Do(http.MethodGet, "/session", nil); resp.Status != http.StatusOK || !strings.Contains(string(resp.Body), `"authenticated":false`) {
		t.Errorf("session with an OAuth token: %d %s", resp.Status, resp.Body)
	}
	// Declaring the MCP channel does not help.
	if resp := c.Do(http.MethodGet, "/items", nil, auth.ViaHeader, "mcp"); resp.Status != http.StatusUnauthorized {
		t.Errorf("via header: %d", resp.Status)
	}
	// Neither do path tricks that some routers clean up.
	for _, p := range []string{"/api/v1/mcp/../items", "/api/v1//items", "/api/v1/mcp/", "/api/v1/items?x=/api/v1/mcp"} {
		req, _ := http.NewRequest(http.MethodGet, e.Server.URL+p, nil)
		req.Header.Set("Authorization", "Bearer "+g.access)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode < 400 {
			t.Errorf("%s with an OAuth token: %d", p, resp.StatusCode)
		}
	}
	// A refresh token is never a bearer token.
	if resp := mcpPost(t, e, g.refresh); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("refresh token on MCP: %d", resp.StatusCode)
	}
	if resp := mcpPost(t, e, g.access); resp.StatusCode != http.StatusOK {
		t.Fatalf("access token on MCP: %d", resp.StatusCode)
	}

	// API tokens keep working everywhere.
	api := e.WithToken(e.CreateToken("script", false, auth.PermItemsRead, auth.PermItemsWrite))
	api.MustDo(http.MethodGet, "/items", nil, http.StatusOK, nil)
	if resp := mcpPost(t, e, e.CreateToken("agent", false, auth.PermItemsRead)); resp.StatusCode != http.StatusOK {
		t.Fatalf("API token on MCP: %d", resp.StatusCode)
	}

	// A grant bound to another resource is refused even on the MCP endpoint.
	if _, err := e.App.DB.W.Exec(`UPDATE oauth_grants SET resource = 'https://other.example.com/api/v1/mcp' WHERE id = ?`, g.grantID); err != nil {
		t.Fatal(err)
	}
	if resp := mcpPost(t, e, g.access); resp.StatusCode != http.StatusUnauthorized ||
		!strings.Contains(resp.Header.Get("WWW-Authenticate"), `error="invalid_token"`) {
		t.Fatalf("other resource: %d %s", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
}

func TestOAuthMCPChallenge(t *testing.T) {
	e := start(t, oauthOn(nil))
	pub := e.Server.URL
	_, prm := getMeta(t, e, http.MethodGet, "/.well-known/oauth-protected-resource/api/v1/mcp")
	scope := strings.Join(strs(prm["scopes_supported"]), " ")
	if scope != "items.read items.write settings.read" {
		t.Fatalf("scopes_supported %q", scope)
	}
	meta := pub + "/.well-known/oauth-protected-resource/api/v1/mcp"
	want := `Bearer resource_metadata="` + meta + `", scope="` + scope + `"`
	invalid := `Bearer error="invalid_token", error_description="the access token is invalid, expired or revoked", resource_metadata="` + meta +
		`", scope="` + scope + `"`

	if resp := mcpPost(t, e, ""); resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") != want {
		t.Errorf("no token: %d %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
	for name, tok := range map[string]string{"garbage": "nope", "unknown": "orb_at_" + strings.Repeat("A", 43), "api": "orb_abcdefgh_" + strings.Repeat("A", 43)} {
		if resp := mcpPost(t, e, tok); resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") != invalid {
			t.Errorf("%s token: %d %q", name, resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
		}
	}
	// Expired and revoked tokens get the same challenge.
	g := connectOAuth(t, e, auth.PermItemsRead)
	e.Clock.Advance(61 * time.Minute)
	if resp := mcpPost(t, e, g.access); resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") != invalid {
		t.Errorf("expired: %d %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
	g = connectOAuth(t, e, auth.PermItemsRead)
	if err := e.App.Auth.RevokeOAuthToken(context.Background(), g.client, g.access); err != nil {
		t.Fatal(err)
	}
	if resp := mcpPost(t, e, g.access); resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") != invalid {
		t.Errorf("revoked: %d %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
	// A browser session is not an MCP credential.
	resp := e.Admin.Raw(http.MethodPost, "/mcp", strings.NewReader("{}"))
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") != want {
		t.Errorf("session: %d %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
}

// A tool the grant lacks the permission for answers with the MCP scope
// challenge, unless approving again could not help.
func TestOAuthMCPInsufficientScope(t *testing.T) {
	e := start(t, oauthOn(nil))
	g := connectOAuth(t, e, auth.PermItemsRead)
	cs := mcpSession(t, e, g.access)
	ctx := context.Background()

	res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: "capture", Arguments: map[string]any{"body": map[string]any{"text": "x"}}})
	if err != nil || !res.IsError || !strings.Contains(toolText(res), "forbidden") {
		t.Fatalf("capture: %v %s", err, toolText(res))
	}
	b, _ := json.Marshal(res.Meta["mcp/www_authenticate"])
	want := `["Bearer error=\"insufficient_scope\", scope=\"items.read items.write\", resource_metadata=\"` + e.Server.URL +
		`/.well-known/oauth-protected-resource/api/v1/mcp\", error_description=\"this tool needs the items.write permission, which was not granted to this app\""]`
	if string(b) != want {
		t.Errorf("challenge:\n got %s\nwant %s", b, want)
	}
	// audit.read can never be granted to an app: no challenge.
	res, err = cs.CallTool(ctx, &sdk.CallToolParams{Name: "list_audit", Arguments: map[string]any{}})
	if _, ok := res.Meta["mcp/www_authenticate"]; err != nil || !res.IsError || ok {
		t.Fatalf("list_audit: %v %v %s", err, res.Meta, toolText(res))
	}
}

func TestOAuthMCPChallengeScopesFollowConfig(t *testing.T) {
	e := start(t, oauthOn(func(o *config.OAuth) { o.Scopes = []string{"items.read", "automations.manage"} }))
	_, prm := getMeta(t, e, http.MethodGet, "/.well-known/oauth-protected-resource/api/v1/mcp")
	scope := strings.Join(strs(prm["scopes_supported"]), " ")
	resp := mcpPost(t, e, "")
	if got := resp.Header.Get("WWW-Authenticate"); !strings.HasSuffix(got, `scope="`+scope+`"`) || scope != "items.read automations.manage" {
		t.Fatalf("challenge %q, scopes_supported %q", got, scope)
	}
}

// With OAuth off the MCP endpoint behaves as before, and OAuth access
// tokens are refused everywhere.
func TestOAuthDisabledMCP(t *testing.T) {
	e := start(t)
	g := connectOAuth(t, e, auth.PermItemsRead)
	for _, tok := range []string{"", g.access} {
		resp := mcpPost(t, e, tok)
		if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") != `Bearer realm="orbit"` {
			t.Errorf("token %v: %d %q", tok != "", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
		}
	}
	if resp := e.WithToken(g.access).Do(http.MethodGet, "/items", nil); resp.Status != http.StatusUnauthorized {
		t.Errorf("items: %d", resp.Status)
	}
	resp := e.WithToken("").Do(http.MethodPost, "/mcp", map[string]any{})
	if resp.Message != "MCP requires an API token: send Authorization: Bearer orb_…" {
		t.Errorf("message %q", resp.Message)
	}
	cs := mcpSession(t, e, e.CreateToken("agent", false, auth.PermItemsRead))
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range tools.Tools {
		if s, ok := tl.Meta["securitySchemes"]; ok {
			t.Fatalf("%s has securitySchemes with OAuth off: %v", tl.Name, s)
		}
	}
}
