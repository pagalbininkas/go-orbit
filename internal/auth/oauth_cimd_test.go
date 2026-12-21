package auth

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/platform/netpolicy"
)

const chatGPTRedirect = "https://chatgpt.com/connector_platform_oauth_redirect"

// docServer serves client metadata documents over TLS on a loopback
// address, reached through a policy that allows loopback.
type docServer struct {
	srv  *httptest.Server
	mu   sync.Mutex
	h    map[string]http.HandlerFunc
	hits atomic.Int64
}

func newDocServer(t *testing.T) *docServer {
	t.Helper()
	d := &docServer{h: map[string]http.HandlerFunc{}}
	d.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.hits.Add(1)
		d.mu.Lock()
		h := d.h[r.URL.Path]
		d.mu.Unlock()
		if h == nil {
			http.NotFound(w, r)
			return
		}
		h(w, r)
	}))
	t.Cleanup(d.srv.Close)
	return d
}

func (d *docServer) url(path string) string { return d.srv.URL + path }

func (d *docServer) handle(path string, h http.HandlerFunc) {
	d.mu.Lock()
	d.h[path] = h
	d.mu.Unlock()
}

// serve answers path with doc as JSON and the given extra headers.
func (d *docServer) serve(path string, doc any, hdr ...string) {
	b, _ := json.Marshal(doc)
	d.handle(path, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		for i := 0; i+1 < len(hdr); i += 2 {
			w.Header().Set(hdr[i], hdr[i+1])
		}
		_, _ = w.Write(b)
	})
}

func (d *docServer) pool() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(d.srv.Certificate())
	return p
}

var loopbackPolicy = netpolicy.Policy{PrivateCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")}}

// cimdEnv is an OAuth environment with metadata documents on.
func cimdEnv(t *testing.T) (*oauthEnv, *docServer) {
	t.Helper()
	e := newOAuthEnv(t)
	d := newDocServer(t)
	e.s.o.OAuth.ClientMetadataDocuments = true
	e.s.o.OAuth.MetadataFetcher = &MetadataFetcher{Policy: loopbackPolicy, RootCAs: d.pool(), Timeout: time.Second}
	return e, d
}

// chatGPTDoc is shaped like ChatGPT's published document (only client_id
// differs: it names the test server).
func chatGPTDoc(clientID string) map[string]any {
	return map[string]any{
		"client_id": clientID, "client_uri": "https://chatgpt.com/", "redirect_uris": []string{chatGPTRedirect},
		"client_name": "ChatGPT", "logo_uri": "https://persistent.oaistatic.com/sonic/misc/openai-logo.png",
		"token_endpoint_auth_method": "private_key_jwt", "token_endpoint_auth_methods_supported": []string{"none", "private_key_jwt"},
		"grant_types":    []string{"authorization_code", "refresh_token", "urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"response_types": []string{"code"}, "token_endpoint_auth_signing_alg": "RS256", "jwks_uri": "https://chatgpt.com/oauth/jwks.json",
	}
}

func metaErr(t *testing.T, err error) *ClientMetadataError {
	t.Helper()
	var me *ClientMetadataError
	if !errors.As(err, &me) {
		t.Fatalf("want a ClientMetadataError, got %v", err)
	}
	return me
}

func TestCIMDChatGPTDocument(t *testing.T) {
	e, d := cimdEnv(t)
	id := d.url("/oauth/client.json")
	d.serve("/oauth/client.json", chatGPTDoc(id), "Cache-Control", "public, max-age=3600")
	c, err := e.s.ResolveOAuthClient(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if c.Kind != OAuthKindCIMD || c.ClientID != id || c.Name != "ChatGPT" || c.AuthMethod != OAuthAuthNone ||
		!slices.Equal(c.RedirectURIs, []string{chatGPTRedirect}) || c.ClientURI != "https://chatgpt.com/" ||
		!slices.Equal(c.GrantTypes, oauthGrantTypes) {
		t.Fatalf("client %+v", c)
	}
	if e.auditCount("oauth.client.register") != 1 {
		t.Error("registration not audited")
	}
	// The whole flow works with the public-client method "none".
	verifier, challenge := pkce()
	req, offered, _ := e.s.ParseOAuthScope("items.read items.write")
	rid, err := e.s.CreateOAuthRequest(context.Background(), OAuthRequestInput{ClientID: id, RedirectURI: chatGPTRedirect,
		CodeChallenge: challenge, RequestedScopes: req, Scopes: offered, Browser: testBrowser})
	if err != nil {
		t.Fatal(err)
	}
	dec, err := e.s.ApproveOAuthRequest(e.session(e.admin), rid, offered)
	if err != nil {
		t.Fatal(err)
	}
	authed, err := e.s.AuthenticateOAuthClient(context.Background(), OAuthClientCredentials{ClientID: id, Method: OAuthAuthNone})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := e.s.ExchangeOAuthCode(context.Background(), authed, OAuthCodeExchange{Code: dec.Code, RedirectURI: chatGPTRedirect, CodeVerifier: verifier})
	if err != nil || tok.AccessToken == "" || tok.RefreshToken == "" {
		t.Fatalf("exchange %+v %v", tok, err)
	}
	// A secret is refused: the client is public.
	if _, err := e.s.AuthenticateOAuthClient(context.Background(), OAuthClientCredentials{ClientID: id, Method: OAuthAuthSecretPost, Secret: "x"}); oauthCode(err) != OAuthInvalidClient {
		t.Errorf("secret on a public cimd client: %v", err)
	}
}

func TestCIMDSpecExampleDocument(t *testing.T) {
	e, d := cimdEnv(t)
	id := d.url("/oauth/client-metadata.json")
	d.serve("/oauth/client-metadata.json", map[string]any{"client_id": id, "client_name": "Example MCP Client",
		"client_uri": "https://app.example.com", "redirect_uris": []string{"http://127.0.0.1:3000/callback", "http://[::1]:3000/callback"},
		"grant_types": []string{"authorization_code"}, "response_types": []string{"code"}, "token_endpoint_auth_method": "none"})
	c, err := e.s.ResolveOAuthClient(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.RedirectURIs) != 2 || !RedirectURIMatches(c.RedirectURIs, "http://127.0.0.1:54321/callback") {
		t.Fatalf("redirects %v", c.RedirectURIs)
	}
}

func TestCIMDRefusedDocuments(t *testing.T) {
	big := strings.Repeat("x", CIMDMaxBytes)
	for name, tc := range map[string]struct {
		doc       func(id string) map[string]any
		handler   func(id string) http.HandlerFunc
		reason    string
		transient bool
	}{
		"mismatched client_id": {doc: func(id string) map[string]any { m := chatGPTDoc(id); m["client_id"] = id + "?x"; return m }, reason: "does not match"},
		"client_id differs by case": {doc: func(id string) map[string]any {
			m := chatGPTDoc(id)
			m["client_id"] = strings.Replace(id, "/oauth/", "/OAuth/", 1)
			return m
		}, reason: "does not match"},
		"missing redirect_uris":  {doc: func(id string) map[string]any { m := chatGPTDoc(id); delete(m, "redirect_uris"); return m }, reason: "no redirect_uris"},
		"empty redirect_uris":    {doc: func(id string) map[string]any { m := chatGPTDoc(id); m["redirect_uris"] = []string{}; return m }, reason: "no redirect_uris"},
		"redirect_uris a string": {doc: func(id string) map[string]any { m := chatGPTDoc(id); m["redirect_uris"] = chatGPTRedirect; return m }, reason: "wrong type"},
		"only unusable redirects": {doc: func(id string) map[string]any {
			m := chatGPTDoc(id)
			m["redirect_uris"] = []string{"http://app.example.com/cb", "com.example.app:/cb"}
			return m
		}, reason: "none of the app's redirect_uris"},
		"missing client_name": {doc: func(id string) map[string]any { m := chatGPTDoc(id); delete(m, "client_name"); return m }, reason: "client_name"},
		"client secret":       {doc: func(id string) map[string]any { m := chatGPTDoc(id); m["client_secret"] = "s"; return m }, reason: "client secret"},
		"private_key_jwt only": {doc: func(id string) map[string]any {
			m := chatGPTDoc(id)
			m["token_endpoint_auth_methods_supported"] = []string{"private_key_jwt"}
			return m
		}, reason: "none"},
		"singular private_key_jwt": {doc: func(id string) map[string]any {
			m := chatGPTDoc(id)
			delete(m, "token_endpoint_auth_methods_supported")
			return m
		}, reason: "none"},
		"shared secret method": {doc: func(id string) map[string]any {
			m := chatGPTDoc(id)
			m["token_endpoint_auth_method"] = "client_secret_post"
			return m
		}, reason: "shared client secret"},
		"no authorization_code": {doc: func(id string) map[string]any {
			m := chatGPTDoc(id)
			m["grant_types"] = []string{"refresh_token"}
			return m
		}, reason: "authorization_code"},
		"no code response": {doc: func(id string) map[string]any { m := chatGPTDoc(id); m["response_types"] = []string{"token"}; return m }, reason: "response_types"},
		"not an object": {handler: func(string) http.HandlerFunc {
			return func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte("[1,2]"))
			}
		}, reason: "not a JSON object"},
		"not json": {handler: func(string) http.HandlerFunc {
			return func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write([]byte("<html>"))
			}
		}, reason: "application/json"},
		"not found": {handler: func(string) http.HandlerFunc { return http.NotFound }, reason: "HTTP 404"},
		"redirect": {handler: func(id string) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere.json", http.StatusFound) }
		}, reason: "redirects"},
		"oversize with length": {handler: func(id string) http.HandlerFunc {
			return func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"client_id":"` + id + `","x":"` + big + `"}`))
			}
		}, reason: "larger than"},
		"oversize streamed": {handler: func(id string) http.HandlerFunc {
			return func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"client_id":"` + id + `","x":"`))
				w.(http.Flusher).Flush()
				_, _ = w.Write([]byte(big + `"}`))
			}
		}, reason: "larger than"},
		"slow": {handler: func(string) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-r.Context().Done():
				case <-time.After(5 * time.Second):
				}
			}
		}, reason: "could not fetch", transient: true},
		"server error": {handler: func(string) http.HandlerFunc {
			return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }
		}, reason: "HTTP 503", transient: true},
	} {
		t.Run(name, func(t *testing.T) {
			e, d := cimdEnv(t)
			e.s.o.OAuth.MetadataFetcher.Timeout = 300 * time.Millisecond
			id := d.url("/oauth/client.json")
			if tc.doc != nil {
				d.serve("/oauth/client.json", tc.doc(id))
			} else {
				d.handle("/oauth/client.json", tc.handler(id))
			}
			_, err := e.s.ResolveOAuthClient(context.Background(), id)
			me := metaErr(t, err)
			if !strings.Contains(me.Reason, tc.reason) || me.Transient != tc.transient {
				t.Fatalf("reason %q transient %v, want %q %v", me.Reason, me.Transient, tc.reason, tc.transient)
			}
			if _, err := e.s.OAuthClientByClientID(context.Background(), id); !errors.Is(err, ErrNotFound) {
				t.Errorf("a refused document was stored: %v", err)
			}
		})
	}
}

func TestCIMDClientIDURLRules(t *testing.T) {
	e, d := cimdEnv(t)
	base := d.url("")
	for _, id := range []string{
		"https://", base, base + "/", base + "/client.json#frag", strings.Replace(base, "https://", "https://user:pw@", 1) + "/client.json",
		base + "/a/../client.json", base + "/./client.json", base + "/a/%2e%2e/client.json", base + "/a/%2E%2E/client.json", base + "/%2e/client.json", base + "/a/.%2e/client.json", base + "/a/%2e./client.json", base + "/" + strings.Repeat("a", 2048),
	} {
		_, err := e.s.ResolveOAuthClient(context.Background(), id)
		metaErr(t, err)
	}
	if n := d.hits.Load(); n != 0 {
		t.Errorf("%d fetches for invalid client_id URLs", n)
	}
	// Not an https URL: an unknown registered client, never fetched.
	if _, err := e.s.ResolveOAuthClient(context.Background(), strings.Replace(base, "https://", "http://", 1)+"/client.json"); !errors.Is(err, ErrNotFound) {
		t.Errorf("http client_id: %v", err)
	}
}

func TestCIMDRealPolicyRefusesPrivateAddresses(t *testing.T) {
	e, d := cimdEnv(t)
	e.s.o.OAuth.MetadataFetcher = &MetadataFetcher{RootCAs: d.pool()} // zero policy: public addresses only
	id := d.url("/client.json")
	d.serve("/client.json", chatGPTDoc(id))
	_, err := e.s.ResolveOAuthClient(context.Background(), id)
	if me := metaErr(t, err); !strings.Contains(me.Reason, "public address") || me.Transient || !errors.Is(err, netpolicy.ErrBlockedAddress) {
		t.Fatalf("%+v", me)
	}
	if d.hits.Load() != 0 {
		t.Error("the loopback server was reached")
	}
	for _, host := range []string{"https://localhost/c.json", "https://169.254.169.254/c.json", "https://10.0.0.1/c.json", "https://[::1]/c.json"} {
		_, err := e.s.ResolveOAuthClient(context.Background(), host)
		if !errors.Is(err, netpolicy.ErrBlockedAddress) {
			t.Errorf("%s: %v", host, err)
		}
	}
	// A name that resolves to loopback is refused at dial time.
	_, err = e.s.ResolveOAuthClient(context.Background(), strings.Replace(id, "127.0.0.1", "localhost.", 1))
	if !errors.Is(err, netpolicy.ErrBlockedAddress) {
		t.Errorf("localhost.: %v", err)
	}
}

func TestCIMDDisabled(t *testing.T) {
	e, d := cimdEnv(t)
	e.s.o.OAuth.ClientMetadataDocuments = false
	id := d.url("/client.json")
	d.serve("/client.json", chatGPTDoc(id))
	if _, err := e.s.ResolveOAuthClient(context.Background(), id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("disabled: %v", err)
	}
	if d.hits.Load() != 0 {
		t.Error("fetched while disabled")
	}
}

func TestCIMDCache(t *testing.T) {
	e, d := cimdEnv(t)
	ctx := context.Background()
	id := d.url("/client.json")
	resolve := func() *OAuthClient {
		t.Helper()
		c, err := e.s.ResolveOAuthClient(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	// max-age=60 is clamped up to 5 minutes.
	d.serve("/client.json", chatGPTDoc(id), "Cache-Control", "max-age=60")
	resolve()
	e.clk.Advance(4 * time.Minute)
	resolve()
	if d.hits.Load() != 1 {
		t.Fatalf("hits %d inside the 5 minute minimum", d.hits.Load())
	}
	e.clk.Advance(2 * time.Minute)
	resolve()
	if d.hits.Load() != 2 {
		t.Fatalf("hits %d after the cache expired", d.hits.Load())
	}
	// A year is clamped down to a day.
	d.serve("/client.json", chatGPTDoc(id), "Cache-Control", "max-age=31536000")
	e.clk.Advance(6 * time.Minute)
	resolve()
	e.clk.Advance(23 * time.Hour)
	resolve()
	if d.hits.Load() != 3 {
		t.Fatalf("hits %d inside a day", d.hits.Load())
	}
	e.clk.Advance(2 * time.Hour)
	resolve()
	if d.hits.Load() != 4 {
		t.Fatalf("hits %d after a day", d.hits.Load())
	}
	if e.auditCount("oauth.client.update") != 0 {
		t.Error("an unchanged document was audited as an update")
	}

	// A changed document updates the stored client once the cache ends.
	doc := chatGPTDoc(id)
	doc["client_name"] = "ChatGPT (renamed)"
	d.serve("/client.json", doc, "Cache-Control", "max-age=600")
	e.clk.Advance(25 * time.Hour)
	if c := resolve(); c.Name != "ChatGPT (renamed)" || c.Revision != 2 {
		t.Fatalf("updated client %+v", c)
	}
	if e.auditCount("oauth.client.update") != 1 {
		t.Error("update not audited")
	}

	// A transient failure keeps the recent copy; past a day it fails.
	d.handle("/client.json", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	e.clk.Advance(11 * time.Minute)
	if c := resolve(); c.Name != "ChatGPT (renamed)" {
		t.Fatalf("stale copy %+v", c)
	}
	e.clk.Advance(24 * time.Hour)
	if _, err := e.s.ResolveOAuthClient(ctx, id); !metaErr(t, err).Transient {
		t.Fatalf("stale beyond a day: %v", err)
	}
	// A document that is gone or invalid is never replaced by the copy.
	d.serve("/client.json", chatGPTDoc(id), "Cache-Control", "max-age=600")
	resolve()
	d.handle("/client.json", http.NotFound)
	e.clk.Advance(11 * time.Minute)
	if _, err := e.s.ResolveOAuthClient(ctx, id); metaErr(t, err).Transient {
		t.Fatalf("404: %v", err)
	}
	bad := chatGPTDoc(id)
	bad["client_id"] = "https://evil.example.com/client.json"
	d.serve("/client.json", bad)
	if _, err := e.s.ResolveOAuthClient(ctx, id); err == nil {
		t.Fatal("a mismatched document was accepted with a cached copy")
	}
}

func TestCIMDCacheTTL(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	date := now.Add(-time.Hour) // the server's clock is an hour behind
	for name, tc := range map[string]struct {
		hdr  []string
		want time.Duration
	}{
		"none":                     {nil, CIMDMinCache},
		"max-age":                  {[]string{"Cache-Control", "public, max-age=3600"}, time.Hour},
		"quoted max-age":           {[]string{"Cache-Control", `max-age="3600"`}, time.Hour},
		"max-age below minimum":    {[]string{"Cache-Control", "max-age=10"}, CIMDMinCache},
		"max-age above maximum":    {[]string{"Cache-Control", "max-age=999999999999"}, CIMDMaxCache},
		"max-age minus age":        {[]string{"Cache-Control", "max-age=3600", "Age", "600"}, 50 * time.Minute},
		"no-store":                 {[]string{"Cache-Control", "no-store, max-age=3600"}, CIMDMinCache},
		"no-cache":                 {[]string{"Cache-Control", "no-cache"}, CIMDMinCache},
		"invalid max-age":          {[]string{"Cache-Control", "max-age=soon"}, CIMDMinCache},
		"expires relative to date": {[]string{"Expires", date.Add(2 * time.Hour).Format(http.TimeFormat), "Date", date.Format(http.TimeFormat)}, 2 * time.Hour},
		"expires without date":     {[]string{"Expires", now.Add(3 * time.Hour).Format(http.TimeFormat)}, 3 * time.Hour},
		"expires invalid":          {[]string{"Expires", "0"}, CIMDMinCache},
		"max-age beats expires":    {[]string{"Cache-Control", "max-age=7200", "Expires", now.Add(10 * time.Hour).Format(http.TimeFormat)}, 2 * time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			h := http.Header{}
			for i := 0; i+1 < len(tc.hdr); i += 2 {
				h.Set(tc.hdr[i], tc.hdr[i+1])
			}
			if got := cimdCacheTTL(h, now); got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestCIMDRedirectHosts(t *testing.T) {
	e, d := cimdEnv(t)
	e.s.o.OAuth.RedirectHosts = []string{"chatgpt.com"}
	id := d.url("/client.json")
	doc := chatGPTDoc(id)
	doc["redirect_uris"] = []string{"https://evil.example.com/cb", chatGPTRedirect}
	d.serve("/client.json", doc)
	c, err := e.s.ResolveOAuthClient(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.RedirectURIs, []string{chatGPTRedirect}) {
		t.Fatalf("redirects %v", c.RedirectURIs)
	}
	id2 := d.url("/other.json")
	doc2 := chatGPTDoc(id2)
	doc2["redirect_uris"] = []string{"https://evil.example.com/cb"}
	d.serve("/other.json", doc2)
	_, err = e.s.ResolveOAuthClient(context.Background(), id2)
	if me := metaErr(t, err); !strings.Contains(me.Reason, "redirect_hosts") {
		t.Fatalf("reason %q", me.Reason)
	}
}

func TestCIMDConcurrentResolveFetchesOnce(t *testing.T) {
	e, d := cimdEnv(t)
	id := d.url("/client.json")
	b, _ := json.Marshal(chatGPTDoc(id))
	release := make(chan struct{})
	d.handle("/client.json", func(w http.ResponseWriter, _ *http.Request) {
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
	})
	var wg sync.WaitGroup
	ids := make([]string, 8)
	errs := make([]error, 8)
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := e.s.ResolveOAuthClient(context.Background(), id)
			errs[i] = err
			if c != nil {
				ids[i] = c.ID
			}
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	for i := range ids {
		if errs[i] != nil || ids[i] == "" || ids[i] != ids[0] {
			t.Fatalf("resolve %d: %q %v", i, ids[i], errs[i])
		}
	}
	if n := d.hits.Load(); n != 1 {
		t.Errorf("%d fetches", n)
	}
}

// fillUnused inserts n unused clients of kind created at created; their
// client_id is https://<host>/c<i> for metadata document clients.
func (e *oauthEnv) fillUnused(kind, host string, n int, created time.Time) {
	e.t.Helper()
	for i := range n {
		id := "ocl_" + kind + host + strings.Repeat("0", 4) + strconv.Itoa(i)
		cid := id
		if kind == OAuthKindCIMD {
			cid = "https://" + host + "/c" + strconv.Itoa(i)
		}
		if _, err := e.s.db.W.Exec(`INSERT INTO oauth_clients (id, client_id, kind, client_name, redirect_uris, grant_types, created_at, updated_at)
			VALUES (?, ?, ?, 'x', '[]', '[]', ?, ?)`, id, cid, kind, ms(created), ms(created)); err != nil {
			e.t.Fatal(err)
		}
	}
}

func (e *oauthEnv) clientCount(kind string) int {
	var n int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM oauth_clients WHERE kind = ?`, kind).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func TestCIMDUnusedCap(t *testing.T) {
	e, d := cimdEnv(t)
	// Spread over hosts so only the global cap applies; all are fresh.
	for i := range cimdMaxUnused / cimdMaxUnusedPerHost {
		e.fillUnused(OAuthKindCIMD, "host"+strconv.Itoa(i)+".example.com", cimdMaxUnusedPerHost, e.clk.Now())
	}
	id := d.url("/client.json")
	d.serve("/client.json", chatGPTDoc(id))
	_, err := e.s.ResolveOAuthClient(context.Background(), id)
	if me := metaErr(t, err); !strings.Contains(me.Reason, "too many") {
		t.Fatalf("reason %q", me.Reason)
	}
	if d.hits.Load() != 0 {
		t.Error("fetched above the cap")
	}
	// Once the oldest are 15 minutes old, a new document takes a place
	// instead of being refused, and the cap holds.
	e.clk.Advance(OAuthUnusedEvictAfter + time.Second)
	c, err := e.s.ResolveOAuthClient(context.Background(), id)
	if err != nil || c.ClientID != id {
		t.Fatalf("after the eviction age: %+v %v", c, err)
	}
	if n := e.clientCount(OAuthKindCIMD); n != cimdMaxUnused {
		t.Fatalf("%d clients, want the cap %d", n, cimdMaxUnused)
	}
	if e.auditCount("oauth.client.evict") != 1 {
		t.Fatal("eviction not audited")
	}
}

// One host cannot use up the room of others: its own cap applies first.
func TestCIMDUnusedCapPerHost(t *testing.T) {
	e, d := cimdEnv(t)
	e.fillUnused(OAuthKindCIMD, "127.0.0.1", cimdMaxUnusedPerHost, e.clk.Now())
	e.fillUnused(OAuthKindCIMD, "other.example.com", 3, e.clk.Now())
	id := d.url("/client.json") // https://127.0.0.1:<port>/client.json
	d.serve("/client.json", chatGPTDoc(id))
	_, err := e.s.ResolveOAuthClient(context.Background(), id)
	if me := metaErr(t, err); !strings.Contains(me.Reason, "too many") {
		t.Fatalf("reason %q", me.Reason)
	}
	// Another host still fits (the global cap is far away).
	e.s.o.OAuth.RedirectHosts = nil
	e.fillUnused(OAuthKindCIMD, "third.example.com", 1, e.clk.Now())
	if n := e.clientCount(OAuthKindCIMD); n != cimdMaxUnusedPerHost+4 {
		t.Fatalf("%d clients", n)
	}
	// A client with a grant does not count against the host.
	e.clk.Advance(OAuthUnusedEvictAfter + time.Second)
	if _, err := e.s.ResolveOAuthClient(context.Background(), id); err != nil {
		t.Fatalf("after the eviction age: %v", err)
	}
	if n := e.clientCount(OAuthKindCIMD); n != cimdMaxUnusedPerHost+4 {
		t.Fatalf("%d clients after eviction", n)
	}
}

// Counting and inserting happen in one transaction: concurrent new
// documents cannot overshoot the per-host cap.
func TestCIMDUnusedCapConcurrent(t *testing.T) {
	e, d := cimdEnv(t)
	var wg sync.WaitGroup
	n := cimdMaxUnusedPerHost * 3
	errs := make([]error, n)
	for i := range n {
		id := d.url("/c" + strconv.Itoa(i) + ".json")
		d.serve("/c"+strconv.Itoa(i)+".json", chatGPTDoc(id))
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = e.s.ResolveOAuthClient(context.Background(), id)
		}()
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		if err == nil {
			ok++
		}
	}
	if got := e.clientCount(OAuthKindCIMD); got != cimdMaxUnusedPerHost || ok != cimdMaxUnusedPerHost {
		t.Fatalf("stored %d, succeeded %d, want %d", got, ok, cimdMaxUnusedPerHost)
	}
}

// A changed document drops the requests that were waiting under the old
// redirect URIs, and the audit entry has the same shape as for a static
// client.
func TestCIMDRefreshChangedRedirectsDropsRequests(t *testing.T) {
	e, d := cimdEnv(t)
	ctx := context.Background()
	id := d.url("/client.json")
	d.serve("/client.json", chatGPTDoc(id))
	c, err := e.s.ResolveOAuthClient(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	_, challenge := pkce()
	req := e.request(c, "items.read", challenge)
	if _, err := e.s.GetOAuthRequest(e.session(e.admin), req); err != nil {
		t.Fatal(err)
	}
	// Unchanged redirect URIs keep it; a changed name alone is audited.
	e.clk.Advance(CIMDMinCache + time.Minute)
	doc := chatGPTDoc(id)
	doc["client_name"] = "ChatGPT 2"
	d.serve("/client.json", doc)
	if _, err := e.s.ResolveOAuthClient(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.GetOAuthRequest(e.session(e.admin), req); err != nil {
		t.Fatalf("a name change dropped the request: %v", err)
	}
	e.clk.Advance(CIMDMinCache + time.Minute)
	doc["redirect_uris"] = []string{"https://chatgpt.com/other"}
	d.serve("/client.json", doc)
	if _, err := e.s.ResolveOAuthClient(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.GetOAuthRequest(e.session(e.admin), req); !errors.Is(err, ErrNotFound) {
		t.Fatalf("request survived new redirect URIs: %v", err)
	}
	var details string
	if err := e.s.db.R.QueryRow(`SELECT details FROM audit_log WHERE action = 'oauth.client.update' ORDER BY rowid DESC LIMIT 1`).Scan(&details); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(details), &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"client_id", "changed", "client_name", "redirect_uris"} {
		if _, ok := m[k]; !ok {
			t.Errorf("update audit lacks %q: %s", k, details)
		}
	}
	if ch, _ := m["changed"].([]any); len(ch) != 1 || ch[0] != "redirect_uris" {
		t.Errorf("changed %v", m["changed"])
	}
}
