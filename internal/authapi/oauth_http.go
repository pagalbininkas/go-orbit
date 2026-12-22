package authapi

import (
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/aurimasniekis/go-orbit/internal/api"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/platform/ratelimit"
	"github.com/aurimasniekis/go-orbit/internal/platform/reqmeta"
)

// OAuthConfig switches the OAuth authorization server endpoints on.
type OAuthConfig struct {
	// Enabled is mcp.enabled and mcp.oauth.enabled together. When false the
	// endpoints and the consent operations answer 404.
	Enabled bool
	// Issuer is http.public_url without a trailing slash; it is sent as iss
	// on every authorization response (RFC 9207).
	Issuer string
}

// Rate limits of the unauthenticated OAuth endpoints, per client address
// (IPv6 grouped by /64) and, on the token and revocation endpoints, also
// per client_id.
const (
	oauthAuthorizePerMinute = 30
	oauthAuthorizeBurst     = 30
	oauthTokenPerMinute     = 60
	oauthTokenBurst         = 30
	// Failed client authentications per (client, address): a guessed secret
	// is locked out long before the per-address limit, and one address
	// cannot lock a client out for everyone else.
	oauthClientFailPerMinute = 10
	oauthClientFailBurst     = 10
	oauthFormMaxBytes        = 16 << 10
	// Consent decisions (approve and deny) per signed-in user.
	oauthConsentPerMinute = 20
	oauthConsentBurst     = 20
)

// oauthBrowserCookie binds an authorization request to the browser that
// started it. It is scoped to the request's own consent operations.
const oauthBrowserCookie = "orbit_oauth_req"

func oauthBrowserPath(id string) string { return "/api/v1/oauth/requests/" + url.PathEscape(id) }

type oauthLimits struct {
	once       sync.Once
	now        func() time.Time
	authorize  *ratelimit.Bucket
	token      *ratelimit.Bucket
	clientFail *ratelimit.Bucket
	consent    *ratelimit.Bucket
}

func (h *Handlers) limits() *oauthLimits {
	h.oauthLim.once.Do(func() {
		now := h.Now
		if now == nil {
			now = time.Now
		}
		h.oauthLim.now = now
		h.oauthLim.authorize = ratelimit.New(oauthAuthorizePerMinute, oauthAuthorizeBurst, now)
		h.oauthLim.token = ratelimit.New(oauthTokenPerMinute, oauthTokenBurst, now)
		h.oauthLim.clientFail = ratelimit.New(oauthClientFailPerMinute, oauthClientFailBurst, now)
		h.oauthLim.consent = ratelimit.New(oauthConsentPerMinute, oauthConsentBurst, now)
	})
	return &h.oauthLim
}

// MountOAuthRoutes adds the OAuth authorization, token and revocation
// endpoints to the root router. They are plain handlers: the authorization
// endpoint is a browser navigation, and the token and revocation endpoints
// speak the OAuth wire format (form-encoded requests, RFC 6749 error
// bodies) rather than Orbit's problem documents.
func (h *Handlers) MountOAuthRoutes(r chi.Router) {
	r.Get("/oauth/authorize", h.oauthAuthorize)
	r.Post("/oauth/token", h.oauthToken)
	r.Options("/oauth/token", h.oauthToken)
	r.Post("/oauth/revoke", h.oauthRevoke)
	r.Options("/oauth/revoke", h.oauthRevoke)
}

// clearBrowserCookie expires the cookie that bound request id to its browser.
func (h *Handlers) clearBrowserCookie(id string) http.Cookie {
	return http.Cookie{Name: oauthBrowserCookie, Value: "", Path: oauthBrowserPath(id), HttpOnly: true, //nolint:gosec // Secure follows config
		Secure: h.Auth.Options().SecureCookies, SameSite: http.SameSiteLaxMode, MaxAge: -1}
}

func rateKey(r *http.Request) string { return "a:" + reqmeta.RateKey(reqmeta.From(r.Context()).IP) }

// oauthAuthorize validates an authorization request (OAuth 2.1 §4.1.1),
// stores it and sends the browser to the consent page. The client and its
// redirect URI are checked first: while either is in doubt Orbit shows its
// own error page and never redirects. After that every error goes back to
// the client's redirect URI with error, state and iss.
func (h *Handlers) oauthAuthorize(w http.ResponseWriter, r *http.Request) {
	if !h.OAuth.Enabled {
		api.WriteError(w, r, api.NotFound("endpoint"))
		return
	}
	if ok, wait := h.limits().authorize.Allow(rateKey(r)); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		oauthErrorPage(w, http.StatusTooManyRequests, "Too many connection attempts", "Wait a minute, then start again from the app.")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	ctx := r.Context()
	q := r.URL.Query()
	single := func(k string) (string, bool) {
		v := q[k]
		if len(v) > 1 {
			return "", false
		}
		if len(v) == 0 {
			return "", true
		}
		return v[0], true
	}
	clientID, ok := single("client_id")
	if !ok || clientID == "" || len(clientID) > 2048 {
		oauthErrorPage(w, http.StatusBadRequest, "The app did not identify itself",
			"The connection request has no valid client_id. Start again from the app; if this keeps happening, the app is misconfigured.")
		return
	}
	// A registered client is read from the store; an https client_id is
	// resolved from its metadata document (fetched or cached).
	c, err := h.Auth.ResolveOAuthClient(ctx, clientID)
	if errors.Is(err, auth.ErrNotFound) {
		oauthErrorPage(w, http.StatusBadRequest, "Unknown app",
			"This app is not registered with Orbit. Start again from the app so it can register, or ask your administrator to add it.")
		return
	}
	var me *auth.ClientMetadataError
	if errors.As(err, &me) {
		status, title := http.StatusBadRequest, "Orbit cannot verify this app"
		if me.Transient {
			status, title = http.StatusBadGateway, "Orbit could not reach this app"
		}
		oauthErrorPage(w, status, title, "The app's metadata document at "+clientID+" cannot be used: "+me.Reason+". Start again from the app; if this keeps happening, the app is misconfigured.")
		return
	}
	if err != nil {
		oauthErrorPage(w, http.StatusInternalServerError, "Something went wrong", "Orbit could not read the app's registration. Try again later.")
		return
	}
	redirectURI, ok := single("redirect_uri")
	if !ok || redirectURI == "" || !auth.RedirectURIMatches(c.RedirectURIs, redirectURI) || h.Auth.ValidRedirectURI(redirectURI) != nil {
		oauthErrorPage(w, http.StatusBadRequest, "The app asked to return to an unknown address",
			"The redirect_uri of this request is missing or is not registered for this app, so Orbit will not send you there. Start again from the app.")
		return
	}
	state, stateOK := single("state")
	stateTooLong := len(state) > 1024
	if !stateOK || stateTooLong {
		state = "" // never echo an invalid state
	}
	fail := func(code, desc string) {
		v := url.Values{"error": {code}, "error_description": {desc}, "iss": {h.OAuth.Issuer}}
		if state != "" {
			v.Set("state", state)
		}
		// redirectURI is registered for this client and was checked above.
		http.Redirect(w, r, withQuery(redirectURI, v), http.StatusFound) //nolint:gosec // G710: validated, registered redirect URI
	}
	if !stateOK {
		fail(auth.OAuthInvalidRequest, "state must be sent at most once")
		return
	}
	if stateTooLong {
		fail(auth.OAuthInvalidRequest, "state must be at most 1024 characters")
		return
	}
	for _, k := range []string{"response_type", "code_challenge", "code_challenge_method", "scope", "resource"} {
		if len(q[k]) > 1 {
			fail(auth.OAuthInvalidRequest, k+" must be sent at most once")
			return
		}
	}
	switch rt := q.Get("response_type"); rt {
	case "code":
	case "":
		fail(auth.OAuthInvalidRequest, "response_type is required")
		return
	default:
		fail("unsupported_response_type", "only response_type=code is supported")
		return
	}
	if !slices.Contains(c.GrantTypes, "authorization_code") {
		fail(auth.OAuthUnauthorizedClient, "this app may not use the authorization code grant")
		return
	}
	switch m := q.Get("code_challenge_method"); m {
	case "S256":
	case "":
		fail(auth.OAuthInvalidRequest, "code_challenge_method is required and must be S256")
		return
	default:
		fail(auth.OAuthInvalidRequest, "code_challenge_method must be S256")
		return
	}
	if q.Get("code_challenge") == "" {
		fail(auth.OAuthInvalidRequest, "code_challenge is required (PKCE with S256)")
		return
	}
	resource, ok := h.canonicalResource(q.Get("resource"))
	if !ok {
		fail(auth.OAuthInvalidTarget, "resource must be "+h.Auth.OAuthResource())
		return
	}
	requested, offered, err := h.Auth.ParseOAuthScopeFor(c, q.Get("scope"))
	var oe *auth.OAuthError
	if errors.As(err, &oe) {
		fail(oe.Code, oe.Description)
		return
	}
	if err != nil {
		fail("server_error", "the request could not be processed")
		return
	}
	nonce, err := auth.NewOAuthBrowserNonce()
	if err != nil {
		fail("server_error", "the request could not be stored")
		return
	}
	id, err := h.Auth.CreateOAuthRequest(ctx, auth.OAuthRequestInput{ClientID: c.ClientID, RedirectURI: redirectURI, State: state,
		CodeChallenge: q.Get("code_challenge"), Resource: resource, RequestedScopes: requested, Scopes: offered, Browser: nonce})
	if errors.As(err, &oe) {
		fail(oe.Code, oe.Description)
		return
	}
	if err != nil {
		fail("server_error", "the request could not be stored")
		return
	}
	// Only this browser may view and decide the request, also after the
	// sign-in round trip (Lax cookies travel on top-level navigations).
	http.SetCookie(w, &http.Cookie{Name: oauthBrowserCookie, Value: nonce, Path: oauthBrowserPath(id), HttpOnly: true, //nolint:gosec // Secure follows config
		Secure: h.Auth.Options().SecureCookies, SameSite: http.SameSiteLaxMode, MaxAge: int(auth.OAuthRequestTTL.Seconds())})
	http.Redirect(w, r, "/connect?request="+url.QueryEscape(id), http.StatusFound)
}

// canonicalResource checks an RFC 8707 resource against the MCP resource:
// scheme and host compare case-insensitively, everything else exactly (no
// trailing-slash variants, query or fragment). An empty resource means the
// MCP resource (decision D5).
func (h *Handlers) canonicalResource(raw string) (string, bool) {
	want := h.Auth.OAuthResource()
	if raw == "" || raw == want {
		return want, true
	}
	u, err := url.Parse(raw)
	wu, werr := url.Parse(want)
	if err != nil || werr != nil || strings.Contains(raw, "#") || u.User != nil || u.RawQuery != "" || u.ForceQuery {
		return "", false
	}
	if strings.EqualFold(u.Scheme, wu.Scheme) && strings.EqualFold(u.Host, wu.Host) && u.EscapedPath() == wu.EscapedPath() {
		return want, true
	}
	return "", false
}

// withQuery appends parameters to a redirect URI, keeping its own query
// exactly as registered.
func withQuery(base string, v url.Values) string {
	sep := "?"
	switch {
	case strings.HasSuffix(base, "?") || strings.HasSuffix(base, "&"):
		sep = ""
	case strings.Contains(base, "?"):
		sep = "&"
	}
	return base + sep + v.Encode()
}

var errorPage = template.Must(template.New("oauth-error").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="referrer" content="no-referrer">
<title>{{.Title}} · Orbit</title>
<style>
:root{color-scheme:light dark;--bg:#f7f7f8;--card:#fff;--fg:#18181b;--muted:#52525b;--border:#e4e4e7}
@media (prefers-color-scheme:dark){:root{--bg:#09090b;--card:#18181b;--fg:#fafafa;--muted:#a1a1aa;--border:#27272a}}
*{box-sizing:border-box}
body{margin:0;min-height:100vh;display:flex;align-items:center;justify-content:center;padding:24px;background:var(--bg);color:var(--fg);
font:16px/1.5 system-ui,-apple-system,"Segoe UI",Roboto,sans-serif}
main{width:100%;max-width:420px;background:var(--card);border:1px solid var(--border);border-radius:16px;padding:28px}
p.brand{margin:0 0 16px;font-weight:600;color:var(--muted);font-size:14px;letter-spacing:.02em}
h1{margin:0 0 8px;font-size:20px;line-height:1.3}
p{margin:0;color:var(--muted)}
</style>
</head>
<body><main><p class="brand">Orbit</p><h1>{{.Title}}</h1><p>{{.Message}}</p></main></body>
</html>
`))

// oauthErrorPage shows an authorization error to the person in the browser
// when Orbit must not redirect back to the app.
func oauthErrorPage(w http.ResponseWriter, status int, title, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = errorPage.Execute(w, struct{ Title, Message string }{title, msg})
}

// oauthForm is a parsed token or revocation request.
type oauthForm struct {
	form  url.Values
	creds auth.OAuthClientCredentials
	basic bool
}

// oauthPreflight applies CORS (any origin, no credentials, so browser-based
// MCP clients can call the endpoint), the rate limit and the request format
// shared by the token and revocation endpoints. It reports false when it
// has already answered.
func (h *Handlers) oauthPreflight(w http.ResponseWriter, r *http.Request) (*oauthForm, bool) {
	if !h.OAuth.Enabled {
		api.WriteError(w, r, api.NotFound("endpoint"))
		return nil, false
	}
	hd := w.Header()
	hd.Set("Access-Control-Allow-Origin", "*")
	hd.Set("Access-Control-Allow-Methods", "POST, OPTIONS")
	hd.Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
	hd.Set("Cache-Control", "no-store")
	hd.Set("Pragma", "no-cache")
	if r.Method == http.MethodOptions {
		hd.Set("Access-Control-Max-Age", "600")
		w.WriteHeader(http.StatusNoContent)
		return nil, false
	}
	if ok, wait := h.limits().token.Allow(rateKey(r)); !ok {
		hd.Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		writeOAuthError(w, http.StatusTooManyRequests, &auth.OAuthError{Code: auth.OAuthInvalidRequest, Description: "too many requests; retry later"})
		return nil, false
	}
	bad := func(desc string) (*oauthForm, bool) {
		writeOAuthError(w, http.StatusBadRequest, &auth.OAuthError{Code: auth.OAuthInvalidRequest, Description: desc})
		return nil, false
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/x-www-form-urlencoded" {
		return bad("the request must be application/x-www-form-urlencoded")
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, oauthFormMaxBytes))
	if err != nil {
		return bad("the request body is too large")
	}
	form, err := url.ParseQuery(string(body))
	if err != nil {
		return bad("the request body is not valid form encoding")
	}
	for k, v := range form {
		if len(v) > 1 {
			return bad(k + " must be sent at most once")
		}
	}
	f := &oauthForm{form: form}
	bodyID, bodySecret := form.Get("client_id"), form.Get("client_secret")
	if user, pass, ok := r.BasicAuth(); ok {
		if bodySecret != "" {
			return bad("use one client authentication method")
		}
		id, err1 := url.QueryUnescape(user)
		secret, err2 := url.QueryUnescape(pass)
		if err1 != nil || err2 != nil || (bodyID != "" && bodyID != id) {
			writeOAuthClientError(w, true)
			return nil, false
		}
		f.creds, f.basic = auth.OAuthClientCredentials{ClientID: id, Secret: secret, Method: auth.OAuthAuthSecretBasic}, true
	} else {
		if r.Header.Get("Authorization") != "" {
			return bad("unsupported Authorization header: use Basic client authentication or none")
		}
		f.creds = auth.OAuthClientCredentials{ClientID: bodyID, Method: auth.OAuthAuthNone}
		if bodySecret != "" {
			f.creds.Secret, f.creds.Method = bodySecret, auth.OAuthAuthSecretPost
		}
	}
	if f.creds.ClientID == "" {
		writeOAuthClientError(w, f.basic)
		return nil, false
	}
	// Only failed client authentications count (see authenticate).
	lim := h.limits()
	if at, ok := lim.clientFail.ReadyAt(clientFailKey(r, f)); ok && at.After(lim.now()) {
		hd.Set("Retry-After", strconv.Itoa(int(at.Sub(lim.now()).Seconds())+1))
		writeOAuthError(w, http.StatusTooManyRequests, &auth.OAuthError{Code: auth.OAuthInvalidRequest, Description: "too many requests; retry later"})
		return nil, false
	}
	return f, true
}

// authenticate checks the client's credentials; on failure it answers 401.
func (h *Handlers) authenticate(w http.ResponseWriter, r *http.Request, f *oauthForm) (*auth.OAuthClient, bool) {
	c, err := h.Auth.AuthenticateOAuthClient(r.Context(), f.creds)
	if err != nil {
		var oe *auth.OAuthError
		if !errors.As(err, &oe) {
			h.oauthServerError(w, r, err)
			return nil, false
		}
		h.limits().clientFail.Allow(clientFailKey(r, f))
		writeOAuthClientError(w, f.basic)
		return nil, false
	}
	return c, true
}

func clientFailKey(r *http.Request, f *oauthForm) string {
	return "c:" + f.creds.ClientID + "|" + rateKey(r)
}

// oauthToken is the token endpoint (RFC 6749 §3.2): authorization_code and
// refresh_token grants.
func (h *Handlers) oauthToken(w http.ResponseWriter, r *http.Request) {
	f, ok := h.oauthPreflight(w, r)
	if !ok {
		return
	}
	gt := f.form.Get("grant_type")
	switch gt {
	case "authorization_code", "refresh_token":
	case "":
		writeOAuthError(w, http.StatusBadRequest, &auth.OAuthError{Code: auth.OAuthInvalidRequest, Description: "grant_type is required"})
		return
	default:
		writeOAuthError(w, http.StatusBadRequest, &auth.OAuthError{Code: "unsupported_grant_type", Description: "grant_type must be authorization_code or refresh_token"})
		return
	}
	c, ok := h.authenticate(w, r, f)
	if !ok {
		return
	}
	if !slices.Contains(c.GrantTypes, gt) {
		writeOAuthError(w, http.StatusBadRequest, &auth.OAuthError{Code: auth.OAuthUnauthorizedClient, Description: "this client may not use " + gt})
		return
	}
	resource := ""
	if raw := f.form.Get("resource"); raw != "" {
		var ok bool
		if resource, ok = h.canonicalResource(raw); !ok {
			writeOAuthError(w, http.StatusBadRequest, &auth.OAuthError{Code: auth.OAuthInvalidTarget, Description: "resource must be " + h.Auth.OAuthResource()})
			return
		}
	}
	var out *auth.OAuthTokenResponse
	var err error
	if gt == "authorization_code" {
		code, verifier, redirect := f.form.Get("code"), f.form.Get("code_verifier"), f.form.Get("redirect_uri")
		switch {
		case code == "":
			err = &auth.OAuthError{Code: auth.OAuthInvalidRequest, Description: "code is required"}
		case verifier == "":
			err = &auth.OAuthError{Code: auth.OAuthInvalidRequest, Description: "code_verifier is required"}
		case redirect == "":
			err = &auth.OAuthError{Code: auth.OAuthInvalidRequest, Description: "redirect_uri is required"}
		default:
			out, err = h.Auth.ExchangeOAuthCode(r.Context(), c, auth.OAuthCodeExchange{Code: code, RedirectURI: redirect, CodeVerifier: verifier, Resource: resource})
		}
	} else {
		rt := f.form.Get("refresh_token")
		var scope []auth.Permission
		for _, s := range strings.Fields(f.form.Get("scope")) {
			if !auth.ValidPermission(auth.Permission(s)) {
				err = &auth.OAuthError{Code: auth.OAuthInvalidScope, Description: "unknown scope " + truncate(s, 64)}
				break
			}
			scope = append(scope, auth.Permission(s))
		}
		switch {
		case err != nil:
		case rt == "":
			err = &auth.OAuthError{Code: auth.OAuthInvalidRequest, Description: "refresh_token is required"}
		default:
			// An empty or absent scope keeps the grant's scopes (RFC 6749 §6).
			out, err = h.Auth.RefreshOAuthToken(r.Context(), c, auth.OAuthRefresh{RefreshToken: rt, Scope: scope, Resource: resource})
		}
	}
	if err != nil {
		var oe *auth.OAuthError
		if errors.As(err, &oe) {
			writeOAuthError(w, http.StatusBadRequest, oe)
			return
		}
		h.oauthServerError(w, r, err)
		return
	}
	writeOAuthJSON(w, http.StatusOK, out)
}

// oauthRevoke is the revocation endpoint (RFC 7009). Revoking either token
// of a grant disconnects the app. Unknown tokens, and tokens of another
// client, still get 200.
func (h *Handlers) oauthRevoke(w http.ResponseWriter, r *http.Request) {
	f, ok := h.oauthPreflight(w, r)
	if !ok {
		return
	}
	tok := f.form.Get("token")
	if tok == "" {
		writeOAuthError(w, http.StatusBadRequest, &auth.OAuthError{Code: auth.OAuthInvalidRequest, Description: "token is required"})
		return
	}
	c, ok := h.authenticate(w, r, f)
	if !ok {
		return
	}
	if err := h.Auth.RevokeOAuthToken(r.Context(), c, tok); err != nil {
		h.oauthServerError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (h *Handlers) oauthServerError(w http.ResponseWriter, r *http.Request, err error) {
	if l := h.Log; l != nil {
		l.ErrorContext(r.Context(), "oauth.server_error", "route", chi.RouteContext(r.Context()).RoutePattern(), "err", err.Error())
	}
	writeOAuthError(w, http.StatusInternalServerError, &auth.OAuthError{Code: "server_error", Description: "internal error; try again later"})
}

func writeOAuthClientError(w http.ResponseWriter, basic bool) {
	if basic {
		w.Header().Set("WWW-Authenticate", `Basic realm="orbit"`)
	}
	writeOAuthError(w, http.StatusUnauthorized, &auth.OAuthError{Code: auth.OAuthInvalidClient, Description: "client authentication failed"})
}

// writeOAuthError writes an RFC 6749 §5.2 error body.
func writeOAuthError(w http.ResponseWriter, status int, e *auth.OAuthError) {
	writeOAuthJSON(w, status, map[string]string{"error": e.Code, "error_description": e.Description})
}

func writeOAuthJSON(w http.ResponseWriter, status int, v any) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	h.Set("Pragma", "no-cache")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
