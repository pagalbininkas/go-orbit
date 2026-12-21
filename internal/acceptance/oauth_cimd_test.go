package acceptance_test

import (
	"crypto/x509"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aurimasniekis/go-orbit/internal/app"
	"github.com/aurimasniekis/go-orbit/internal/apptest"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/config"
	"github.com/aurimasniekis/go-orbit/internal/platform/netpolicy"
)

const chatGPTRedirect = "https://chatgpt.com/connector_platform_oauth_redirect"

// metadataHost serves client ID metadata documents over TLS on loopback.
type metadataHost struct {
	srv  *httptest.Server
	docs atomic.Value // map[string][]byte
	hits atomic.Int64
}

func newMetadataHost(t *testing.T) *metadataHost {
	m := &metadataHost{}
	m.docs.Store(map[string][]byte{})
	m.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.hits.Add(1)
		b, ok := m.docs.Load().(map[string][]byte)[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_, _ = w.Write(b)
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *metadataHost) put(path string, doc map[string]any) string {
	id := m.srv.URL + path
	if doc["client_id"] == nil {
		doc["client_id"] = id
	}
	b, _ := json.Marshal(doc)
	next := map[string][]byte{path: b}
	for k, v := range m.docs.Load().(map[string][]byte) {
		if k != path {
			next[k] = v
		}
	}
	m.docs.Store(next)
	return id
}

// option lets the instance reach the loopback document host and trust it.
func (m *metadataHost) option() apptest.Option {
	return apptest.WithOptions(func(o *app.Options) {
		o.FetchPolicy = netpolicy.Policy{PrivateCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}
		pool := x509.NewCertPool()
		pool.AddCert(m.srv.Certificate())
		o.OAuthMetadataRootCAs = pool
	})
}

// chatGPTMetadata is shaped like ChatGPT's published client metadata
// document; client_id is filled in with the test host's URL.
func chatGPTMetadata() map[string]any {
	return map[string]any{
		"client_uri": "https://chatgpt.com/", "redirect_uris": []string{chatGPTRedirect}, "client_name": "ChatGPT",
		"logo_uri":                   "https://persistent.oaistatic.com/sonic/misc/openai-logo.png",
		"token_endpoint_auth_method": "private_key_jwt", "token_endpoint_auth_methods_supported": []string{"none", "private_key_jwt"},
		"grant_types":    []string{"authorization_code", "refresh_token", "urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"response_types": []string{"code"}, "token_endpoint_auth_signing_alg": "RS256", "jwks_uri": "https://chatgpt.com/oauth/jwks.json",
	}
}

func cimdParams(a *oauthApp, clientID string, e *apptest.Env) url.Values {
	return url.Values{"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {chatGPTRedirect},
		"code_challenge": {a.challenge()}, "code_challenge_method": {"S256"}, "state": {"chatgpt-state"},
		"scope": {"items.read items.write"}, "resource": {e.Cfg.HTTP.PublicURL + "/api/v1/mcp"}}
}

// TestOAuthCIMDChatGPTFlow runs ChatGPT's flow: discovery advertises CIMD,
// the authorization request names the metadata document URL as client_id,
// the user consents, and the code is exchanged with method "none" (the
// intersection of ChatGPT's none/private_key_jwt and Orbit's methods).
func TestOAuthCIMDChatGPTFlow(t *testing.T) {
	m := newMetadataHost(t)
	id := m.put("/oauth/client.json", chatGPTMetadata())
	e := start(t, oauthOn(nil), m.option())

	_, meta := getMeta(t, e, http.MethodGet, "/.well-known/oauth-authorization-server")
	if meta["client_id_metadata_document_supported"] != true || !strings.Contains(strings.Join(strs(meta["token_endpoint_auth_methods_supported"]), " "), "none") {
		t.Fatalf("metadata %v", meta)
	}

	a := &oauthApp{t: t, e: e, c: &auth.OAuthClient{ClientID: id}, verifier: strings.Repeat("c", 43)}
	rid := a.requestID(cimdParams(a, id, e))
	var consent struct {
		Client struct {
			ClientID string `json:"client_id"`
			Name     string `json:"client_name"`
			Kind     string `json:"kind"`
			Host     string `json:"client_id_host"`
			Verified bool   `json:"verified"`
		} `json:"client"`
		RedirectHost string `json:"redirect_host"`
	}
	e.Admin.MustDo(http.MethodGet, "/oauth/requests/"+rid, nil, 200, &consent, ck(rid)...)
	if consent.Client.ClientID != id || consent.Client.Kind != "cimd" || consent.Client.Name != "ChatGPT" || consent.Client.Host != "127.0.0.1" ||
		consent.Client.Verified || consent.RedirectHost != "chatgpt.com" {
		t.Fatalf("consent %+v", consent)
	}
	var out struct {
		RedirectTo string `json:"redirect_to"`
	}
	e.Admin.MustDo(http.MethodPost, "/oauth/requests/"+rid+"/approve", map[string]any{"scopes": []string{"items.read", "items.write"}}, 200, &out, ck(rid)...)
	cb, err := url.Parse(out.RedirectTo)
	if err != nil || cb.Scheme+"://"+cb.Host+cb.Path != chatGPTRedirect || cb.Query().Get("iss") != e.Cfg.HTTP.PublicURL || cb.Query().Get("state") != "chatgpt-state" {
		t.Fatalf("callback %q", out.RedirectTo)
	}
	resp, tok := a.post("/oauth/token", url.Values{"grant_type": {"authorization_code"}, "code": {cb.Query().Get("code")}, "redirect_uri": {chatGPTRedirect},
		"code_verifier": {a.verifier}, "client_id": {id}, "resource": {e.Cfg.HTTP.PublicURL + "/api/v1/mcp"}})
	if resp.StatusCode != 200 || tok["scope"] != "items.read items.write" {
		t.Fatalf("token: %d %v", resp.StatusCode, tok)
	}
	if r := mcpPost(t, e, tok["access_token"].(string)); r.StatusCode != http.StatusOK {
		t.Fatalf("mcp with the cimd token: %d", r.StatusCode)
	}
	resp, ref := a.post("/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok["refresh_token"].(string)}, "client_id": {id}})
	if resp.StatusCode != 200 || ref["access_token"] == nil {
		t.Fatalf("refresh: %d %v", resp.StatusCode, ref)
	}
	// The cached document serves a second connection without a refetch.
	hits := m.hits.Load()
	a.requestID(cimdParams(a, id, e))
	if m.hits.Load() != hits {
		t.Error("the document was fetched again inside its cache lifetime")
	}
}

func authorizePage(t *testing.T, e *apptest.Env, v url.Values) (*http.Response, string) {
	t.Helper()
	resp, err := noFollow.Get(e.Server.URL + "/oauth/authorize?" + v.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

// TestOAuthCIMDRefusals: a document Orbit cannot use, or a redirect URI the
// document does not list, shows Orbit's error page and never redirects.
func TestOAuthCIMDRefusals(t *testing.T) {
	m := newMetadataHost(t)
	good := m.put("/oauth/client.json", chatGPTMetadata())
	mismatched := chatGPTMetadata()
	mismatched["client_id"] = "https://chatgpt.com/oauth/client.json"
	bad := m.put("/oauth/mismatch.json", mismatched)
	other := chatGPTMetadata()
	other["redirect_uris"] = []string{"https://evil.example.com/cb"}
	outside := m.put("/oauth/outside.json", other)
	e := start(t, oauthOn(func(o *config.OAuth) { o.RedirectHosts = []string{"chatgpt.com"} }), m.option())
	a := &oauthApp{t: t, e: e, c: &auth.OAuthClient{}, verifier: strings.Repeat("c", 43)}
	for name, tc := range map[string]struct {
		v    url.Values
		want string
	}{
		"mismatched client_id": {cimdParams(a, bad, e), "does not match"},
		"missing document":     {cimdParams(a, m.srv.URL+"/oauth/none.json", e), "HTTP 404"},
		"redirect not in document": {func() url.Values {
			v := cimdParams(a, good, e)
			v.Set("redirect_uri", "https://chatgpt.com/other")
			return v
		}(), "unknown address"},
		"redirect outside allowlist": {cimdParams(a, outside, e), "redirect_hosts"},
	} {
		resp, body := authorizePage(t, e, tc.v)
		if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("Location") != "" || !strings.Contains(body, tc.want) {
			t.Errorf("%s: %d %q %q", name, resp.StatusCode, resp.Header.Get("Location"), body)
		}
	}
	// The real policy (public addresses only) refuses the loopback host.
	e2 := start(t, oauthOn(nil))
	resp, body := authorizePage(t, e2, cimdParams(a, good, e2))
	if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("Location") != "" || !strings.Contains(body, "public address") {
		t.Errorf("private address: %d %q", resp.StatusCode, body)
	}
	// With metadata documents off an https client_id is an unknown app.
	e3 := start(t, oauthOn(func(o *config.OAuth) { o.ClientMetadataDocuments = false }), m.option())
	if resp, body := authorizePage(t, e3, cimdParams(a, good, e3)); resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "Unknown app") {
		t.Errorf("disabled: %d %q", resp.StatusCode, body)
	}
}
