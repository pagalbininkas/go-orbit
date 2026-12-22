package acceptance_test

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-orbit/internal/auth"
)

type consentView struct {
	Preselected []string `json:"preselected_scopes"`
}

// A client that connected with items.read and later asks for items.write is
// offered both ticked: the consent page pre-selects what was granted plus
// the newly requested permission, so the app does not loop on
// insufficient_scope. A permission the user unticked stays unticked.
func TestOAuthStepUpWithPriorConsent(t *testing.T) {
	e := start(t, oauthOn(nil))
	app := newOAuthApp(t, e, auth.OAuthClientInput{})
	connect := func(scope string, grant ...string) (consentView, map[string]any) {
		t.Helper()
		v := app.params()
		v.Set("scope", scope)
		id := app.requestID(v)
		var c consentView
		e.Admin.MustDo(http.MethodGet, "/oauth/requests/"+id, nil, 200, &c, ck(id)...)
		if grant == nil {
			grant = c.Preselected
		}
		cb := approve(t, e.Admin, id, grant...)
		resp, tok := app.post("/oauth/token", app.codeForm(cb.Get("code")))
		if resp.StatusCode != 200 {
			t.Fatalf("token: %d %v", resp.StatusCode, tok)
		}
		return c, tok
	}
	if _, tok := connect("items.read"); tok["scope"] != "items.read" {
		t.Fatalf("first scope %v", tok["scope"])
	}
	c, tok := connect("items.read items.write")
	if !slices.Contains(c.Preselected, "items.read") || !slices.Contains(c.Preselected, "items.write") {
		t.Fatalf("step-up preselected %v", c.Preselected)
	}
	if got := strings.Fields(tok["scope"].(string)); !slices.Contains(got, "items.write") {
		t.Fatalf("step-up granted %v", got)
	}
	// The user unticks settings.read; the next request does not tick it again.
	if c, _ = connect("items.read items.write settings.read"); !slices.Contains(c.Preselected, "settings.read") {
		t.Fatalf("new permission not preselected: %v", c.Preselected)
	}
	connect("items.read items.write settings.read", "items.read", "items.write")
	if c, _ = connect("items.read items.write settings.read", "items.read", "items.write"); slices.Contains(c.Preselected, "settings.read") || !slices.Contains(c.Preselected, "items.write") {
		t.Fatalf("declined permission preselected again: %v", c.Preselected)
	}
}

// A decision ends the request, and with it the browser binding cookie.
func TestOAuthDecisionClearsBrowserCookie(t *testing.T) {
	e := start(t, oauthOn(nil))
	app := newOAuthApp(t, e, auth.OAuthClientInput{})
	for _, action := range []string{"approve", "deny"} {
		id := app.requestID(app.params())
		var body any
		if action == "approve" {
			body = map[string]any{"scopes": []string{"items.read"}}
		}
		r := e.Admin.Do(http.MethodPost, "/oauth/requests/"+id+"/"+action, body, ck(id)...)
		if r.Status != 200 {
			t.Fatalf("%s: %d %s", action, r.Status, r.Body)
		}
		var cleared bool
		for _, line := range r.Header.Values("Set-Cookie") {
			if strings.HasPrefix(line, "orbit_oauth_req=;") && strings.Contains(line, "Max-Age=0") && strings.Contains(line, "Path=/api/v1/oauth/requests/"+url.PathEscape(id)) {
				cleared = true
			}
		}
		if !cleared {
			t.Errorf("%s: binding cookie not cleared: %q", action, r.Header.Values("Set-Cookie"))
		}
	}
}

// Failed client authentications are limited per client and address, well
// below the per-address limit; successful requests do not count.
func TestOAuthClientAuthFailureLimit(t *testing.T) {
	e := start(t, oauthOn(nil))
	sc := newOAuthApp(t, e, auth.OAuthClientInput{Kind: auth.OAuthKindStatic, AuthMethod: auth.OAuthAuthSecretPost})
	other := newOAuthApp(t, e, auth.OAuthClientInput{Kind: auth.OAuthKindStatic, AuthMethod: auth.OAuthAuthSecretPost})
	refresh := func(a *oauthApp, secret string) int {
		resp, _ := a.post("/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"orb_rt_" + strings.Repeat("A", 43)},
			"client_id": {a.c.ClientID}, "client_secret": {secret}})
		return resp.StatusCode
	}
	for i := range 10 {
		if got := refresh(sc, "orb_cs_wrong"); got != http.StatusUnauthorized {
			t.Fatalf("failure %d: %d", i+1, got)
		}
	}
	if got := refresh(sc, "orb_cs_wrong"); got != http.StatusTooManyRequests {
		t.Fatalf("after 10 failures: %d", got)
	}
	// Locked out for this client from this address, even with its secret...
	if got := refresh(sc, sc.secret); got != http.StatusTooManyRequests {
		t.Fatalf("right secret while locked: %d", got)
	}
	// ... but not another client, and a client that authenticates is never counted.
	if got := refresh(other, other.secret); got == http.StatusTooManyRequests || got == http.StatusUnauthorized {
		t.Fatalf("other client: %d", got)
	}
	for range 12 { // more than the failure limit, fewer than the per-address burst
		if got := refresh(other, other.secret); got == http.StatusTooManyRequests {
			t.Fatalf("successful authentications were counted: %d", got)
		}
	}
}

// Only a Bearer token that was refused gets error="invalid_token" (RFC 6750
// §3.1); other schemes get the plain challenge. OAuth tokens on other routes
// get the problem document without a challenge, and a path that only decodes
// to the MCP path is not the MCP endpoint.
func TestOAuthChallengeSchemesAndRoutes(t *testing.T) {
	e := start(t, oauthOn(nil))
	g := connectOAuth(t, e, auth.PermItemsRead)
	for _, authz := range []string{"Basic dXNlcjpwYXNz", "Digest x=y", "Token abc"} {
		req, _ := http.NewRequest(http.MethodPost, e.Server.URL+"/api/v1/mcp", strings.NewReader("{}"))
		req.Header.Set("Authorization", authz)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if h := resp.Header.Get("WWW-Authenticate"); resp.StatusCode != 401 || !strings.HasPrefix(h, "Bearer resource_metadata=") || strings.Contains(h, "invalid_token") {
			t.Errorf("%s: %d %q", authz, resp.StatusCode, h)
		}
	}
	if resp := mcpPost(t, e, "nope"); !strings.Contains(resp.Header.Get("WWW-Authenticate"), `error="invalid_token"`) {
		t.Errorf("bad Bearer token: %q", resp.Header.Get("WWW-Authenticate"))
	}
	c := e.WithToken(g.access)
	if r := c.Do(http.MethodGet, "/items", nil); r.Status != 401 || r.Header.Get("WWW-Authenticate") != "" {
		t.Errorf("OAuth token on /items: %d %q", r.Status, r.Header.Get("WWW-Authenticate"))
	}
	for _, p := range []string{"/api/v1/mc%70", "/api/v1/mc%70/", "/api/v1/%6dcp"} {
		req, _ := http.NewRequest(http.MethodPost, e.Server.URL+p, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+g.access)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			t.Errorf("%s with an OAuth token: %d", p, resp.StatusCode)
		}
	}
}
