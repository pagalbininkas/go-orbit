package acceptance_test

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-orbit/internal/apptest"
	"github.com/aurimasniekis/go-orbit/internal/config"
)

func oauthOn(f func(*config.OAuth)) apptest.Option {
	return apptest.WithConfig(func(c *config.Config) {
		c.MCP.OAuth.Enabled = true
		if f != nil {
			f(&c.MCP.OAuth)
		}
	})
}

func getMeta(t *testing.T, e *apptest.Env, method, path string) (*http.Response, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, e.Server.URL+path, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var m map[string]any
	if resp.StatusCode == 200 && len(b) > 0 {
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("%s: %v: %s", path, err, b)
		}
	}
	return resp, m
}

// doReq sends a request with extra headers and returns the status, headers and body.
func doReq(t *testing.T, e *apptest.Env, method, path string, hdr map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, _ := http.NewRequest(method, e.Server.URL+path, nil)
	for k, v := range hdr {
		if strings.EqualFold(k, "Host") {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func strs(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, x.(string))
	}
	return out
}

func TestOAuthDiscovery(t *testing.T) {
	e := start(t, oauthOn(nil))
	pub := e.Server.URL
	for _, p := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/api/v1/mcp"} {
		resp, m := getMeta(t, e, "GET", p)
		if resp.StatusCode != 200 || resp.Header.Get("Access-Control-Allow-Origin") != "*" || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
			t.Fatalf("%s: %d %v", p, resp.StatusCode, resp.Header)
		}
		if m["resource"] != pub+"/api/v1/mcp" || strs(m["authorization_servers"])[0] != pub {
			t.Errorf("%s: %v", p, m)
		}
		if !slices.Contains(strs(m["scopes_supported"]), "items.read") || !slices.Contains(strs(m["bearer_methods_supported"]), "header") {
			t.Errorf("%s: %v", p, m)
		}
	}
	resp, m := getMeta(t, e, "GET", "/.well-known/oauth-authorization-server")
	if resp.StatusCode != 200 || resp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("as: %d", resp.StatusCode)
	}
	if m["issuer"] != pub || m["authorization_endpoint"] != pub+"/oauth/authorize" || m["token_endpoint"] != pub+"/oauth/token" ||
		m["revocation_endpoint"] != pub+"/oauth/revoke" || m["registration_endpoint"] != pub+"/oauth/register" {
		t.Errorf("endpoints: %v", m)
	}
	if !slices.Equal(strs(m["code_challenge_methods_supported"]), []string{"S256"}) {
		t.Errorf("pkce: %v", m["code_challenge_methods_supported"])
	}
	for _, k := range []string{"token_endpoint_auth_methods_supported", "revocation_endpoint_auth_methods_supported"} {
		if got := strs(m[k]); !slices.Equal(got, []string{"none", "client_secret_basic", "client_secret_post"}) {
			t.Errorf("%s: %v", k, got)
		}
	}
	if m["authorization_response_iss_parameter_supported"] != true || m["client_id_metadata_document_supported"] != true {
		t.Errorf("flags: %v", m)
	}
	if !slices.Equal(strs(m["grant_types_supported"]), []string{"authorization_code", "refresh_token"}) {
		t.Errorf("grants: %v", m["grant_types_supported"])
	}
	// Preflight.
	resp, _ = getMeta(t, e, "OPTIONS", "/.well-known/oauth-authorization-server")
	if resp.StatusCode != 204 || resp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("preflight: %d %v", resp.StatusCode, resp.Header)
	}
	// Not an OpenID provider.
	if resp, _ := getMeta(t, e, "GET", "/.well-known/openid-configuration"); resp.StatusCode != 404 {
		t.Errorf("openid-configuration: %d", resp.StatusCode)
	}
}

func TestOAuthDiscoveryOptionalFields(t *testing.T) {
	e := start(t, oauthOn(func(o *config.OAuth) { o.DynamicRegistration = false; o.ClientMetadataDocuments = false }))
	_, m := getMeta(t, e, "GET", "/.well-known/oauth-authorization-server")
	if _, ok := m["registration_endpoint"]; ok {
		t.Error("registration_endpoint present with DCR off")
	}
	if _, ok := m["client_id_metadata_document_supported"]; ok {
		t.Error("cimd advertised while off")
	}
}

func TestOAuthDiscoveryDisabled(t *testing.T) {
	e := start(t)
	for _, p := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/api/v1/mcp", "/.well-known/oauth-authorization-server", "/.well-known/openid-configuration"} {
		resp, _ := getMeta(t, e, "GET", p)
		if resp.StatusCode != 404 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/problem+json") {
			t.Errorf("%s: %d %s", p, resp.StatusCode, resp.Header.Get("Content-Type"))
		}
	}
}

var discoveryPaths = []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/api/v1/mcp", "/.well-known/oauth-authorization-server"}

// HEAD and trailing-slash variants answer like GET: same status and headers, JSON, no SPA fallthrough.
func TestOAuthDiscoveryHeadAndTrailingSlash(t *testing.T) {
	e := start(t, oauthOn(nil))
	for _, p := range discoveryPaths {
		for _, v := range []string{p, p + "/"} {
			get, gb := doReq(t, e, "GET", v, nil)
			head, hb := doReq(t, e, "HEAD", v, nil)
			if get.StatusCode != 200 || head.StatusCode != 200 || len(hb) != 0 || len(gb) == 0 {
				t.Fatalf("%s: GET %d (%d bytes), HEAD %d (%d bytes)", v, get.StatusCode, len(gb), head.StatusCode, len(hb))
			}
			for _, resp := range []*http.Response{get, head} {
				if !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") || resp.Header.Get("Cache-Control") != "public, max-age=300" {
					t.Errorf("%s %s: %v", resp.Request.Method, v, resp.Header)
				}
			}
			if pre, _ := doReq(t, e, "OPTIONS", v, nil); pre.StatusCode != 204 {
				t.Errorf("OPTIONS %s: %d", v, pre.StatusCode)
			}
		}
	}
	for _, v := range []string{"/.well-known/openid-configuration", "/.well-known/openid-configuration/"} {
		for _, m := range []string{"GET", "HEAD"} {
			resp, b := doReq(t, e, m, v, nil)
			if resp.StatusCode != 404 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/problem+json") || (m == "HEAD") != (len(b) == 0) {
				t.Errorf("%s %s: %d %s (%d bytes)", m, v, resp.StatusCode, resp.Header.Get("Content-Type"), len(b))
			}
		}
	}
}

func TestOAuthDiscoveryDisabledHeadAndTrailingSlash(t *testing.T) {
	e := start(t)
	for _, p := range append(discoveryPaths, "/.well-known/openid-configuration") {
		for _, v := range []string{p, p + "/"} {
			for _, m := range []string{"GET", "HEAD"} {
				resp, b := doReq(t, e, m, v, nil)
				if resp.StatusCode != 404 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/problem+json") || (m == "HEAD" && len(b) != 0) {
					t.Errorf("%s %s: %d %s", m, v, resp.StatusCode, resp.Header.Get("Content-Type"))
				}
			}
		}
	}
}

// The documents come from http.public_url: Host and X-Forwarded-* are ignored.
func TestOAuthDiscoveryIgnoresSpoofedHeaders(t *testing.T) {
	e := start(t, oauthOn(nil))
	pub := e.Server.URL
	spoof := map[string]string{"Host": "evil.example", "X-Forwarded-Host": "evil.example", "X-Forwarded-Proto": "http",
		"X-Forwarded-Port": "1", "X-Forwarded-Prefix": "/evil", "Forwarded": "host=evil.example;proto=http", "X-Original-URL": "https://evil.example/"}
	for _, p := range discoveryPaths {
		resp, b := doReq(t, e, "GET", p, spoof)
		if resp.StatusCode != 200 {
			t.Fatalf("%s: %d", p, resp.StatusCode)
		}
		if strings.Contains(string(b), "evil") || !strings.Contains(string(b), pub) {
			t.Errorf("%s: %s", p, b)
		}
	}
}

func TestOAuthDiscoveryCacheControl(t *testing.T) {
	e := start(t, oauthOn(nil))
	for _, p := range discoveryPaths {
		if resp, _ := doReq(t, e, "GET", p, nil); resp.Header.Get("Cache-Control") != "public, max-age=300" {
			t.Errorf("%s: Cache-Control %q", p, resp.Header.Get("Cache-Control"))
		}
	}
	// A 404 (OAuth off) must not be cached as a document.
	off := start(t)
	if resp, _ := doReq(t, off, "GET", discoveryPaths[0], nil); strings.Contains(resp.Header.Get("Cache-Control"), "max-age=300") {
		t.Errorf("404 Cache-Control %q", resp.Header.Get("Cache-Control"))
	}
}
