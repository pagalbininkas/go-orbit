package acceptance_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-x/auth/otp"

	"github.com/aurimasniekis/go-orbit/internal/app"
	"github.com/aurimasniekis/go-orbit/internal/apptest"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/config"
)

func TestSignInSameResponseForUnknownUserAndWrongPassword(t *testing.T) {
	e := start(t)
	c := e.NewBrowser()
	unknown := c.Do(http.MethodPost, "/auth/sign-in", map[string]string{"username": "nobody", "password": "whatever-password"})
	wrong := c.Do(http.MethodPost, "/auth/sign-in", map[string]string{"username": "admin", "password": "wrong-password!!"})
	if unknown.Status != 401 || wrong.Status != 401 || unknown.Code != wrong.Code || unknown.Message != wrong.Message {
		t.Fatalf("responses differ: %d %s %q / %d %s %q", unknown.Status, unknown.Code, unknown.Message, wrong.Status, wrong.Code, wrong.Message)
	}
}

func TestSignInRateLimitedPerAccount(t *testing.T) {
	e := start(t)
	c := e.NewBrowser()
	for range e.Cfg.Auth.SignInRateLimit {
		c.Do(http.MethodPost, "/auth/sign-in", map[string]string{"username": "admin", "password": "wrong-password!!"})
	}
	r := c.Do(http.MethodPost, "/auth/sign-in", map[string]string{"username": "admin", "password": apptest.AdminPassword})
	if r.Status != 429 || r.Code != "rate_limited" {
		t.Fatalf("want rate limit, got %d %s", r.Status, r.Body)
	}
	e.Clock.Advance(e.Cfg.Auth.SignInRateWindow)
	e.SignIn("admin", apptest.AdminPassword)
}

func TestSignInAuditKeepsSessionID(t *testing.T) {
	e := apptest.Start(t)
	var n int
	if err := e.App.DB.R.QueryRow(`SELECT count(*) FROM audit_log WHERE action = 'auth.sign_in'
		AND json_extract(details, '$.session_id') IN (SELECT id FROM sessions)`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatal("no sign-in audit entry names its session")
	}
}

func TestSessionWritesNeedCSRF(t *testing.T) {
	e := start(t)
	csrf := e.Admin.CSRF()
	e.Admin.SetCSRF("")
	r := e.Admin.Do(http.MethodPost, "/auth/reauth", map[string]string{"password": apptest.AdminPassword})
	if r.Status != 403 || r.Code != "csrf_invalid" {
		t.Fatalf("want csrf_invalid, got %d %s", r.Status, r.Body)
	}
	e.Admin.SetCSRF(csrf)
	r = e.Admin.Do(http.MethodPost, "/auth/reauth", map[string]string{"password": apptest.AdminPassword}, "Origin", "https://evil.example")
	if r.Status != 403 || r.Code != "origin_mismatch" {
		t.Fatalf("want origin_mismatch, got %d %s", r.Status, r.Body)
	}
}

func TestRequiredTOTPBlocksUntilEnrolled(t *testing.T) {
	e := start(t, apptest.WithConfig(func(c *config.Config) { c.Auth.RequireTOTP = true }))
	// The bootstrap admin has no authenticator: everything but enrolment is blocked.
	var s struct {
		Limit       string   `json:"limit"`
		Permissions []string `json:"permissions"`
	}
	e.Admin.MustDo(http.MethodGet, "/session", nil, 200, &s)
	if s.Limit != "totp_enrollment_required" || len(s.Permissions) != 0 {
		t.Fatalf("session %+v", s)
	}
	r := e.Admin.Do(http.MethodGet, "/users", nil)
	if r.Status != 403 || r.Code != "totp_enrollment_required" {
		t.Fatalf("protected endpoint reachable: %d %s", r.Status, r.Body)
	}
	var enr struct{ Secret string }
	e.Admin.MustDo(http.MethodPost, "/auth/totp/enroll", nil, 200, &enr)
	secret, err := otp.DecodeSecret(enr.Secret)
	if err != nil {
		t.Fatal(err)
	}
	code := otp.TOTP{}.Code(secret, otp.TOTP{}.Step(e.Clock.Now()))
	var codes struct {
		RecoveryCodes []string `json:"recovery_codes"`
	}
	e.Admin.MustDo(http.MethodPost, "/auth/totp/confirm", map[string]string{"code": code}, 200, &codes)
	if len(codes.RecoveryCodes) != 10 {
		t.Fatalf("recovery codes %v", codes.RecoveryCodes)
	}
	e.Admin.MustDo(http.MethodGet, "/users", nil, 200, nil)

	// A new password sign-in now needs the second factor; a recovery code works once.
	c := e.NewBrowser()
	var s2 struct {
		CSRFToken string `json:"csrf_token"`
		Limit     string `json:"limit"`
	}
	c.MustDo(http.MethodPost, "/auth/sign-in", map[string]string{"username": "admin", "password": apptest.AdminPassword}, 200, &s2)
	if s2.Limit != "second_factor_required" {
		t.Fatalf("limit %q", s2.Limit)
	}
	c.SetCSRF(s2.CSRFToken)
	if r := c.Do(http.MethodGet, "/users", nil); r.Status != 403 || r.Code != "second_factor_required" {
		t.Fatalf("got %d %s", r.Status, r.Body)
	}
	c.MustDo(http.MethodPost, "/auth/second-factor", map[string]string{"code": codes.RecoveryCodes[0]}, 200, nil)
	c.MustDo(http.MethodGet, "/users", nil, 200, nil)
	// Turning TOTP off is refused while it is required.
	if r := e.Admin.Do(http.MethodDelete, "/auth/totp", nil); r.Status != 409 {
		t.Fatalf("disable totp: %d %s", r.Status, r.Body)
	}
	// The used recovery code does not work again.
	c2 := e.NewBrowser()
	c2.MustDo(http.MethodPost, "/auth/sign-in", map[string]string{"username": "admin", "password": apptest.AdminPassword}, 200, &s2)
	c2.SetCSRF(s2.CSRFToken)
	if r := c2.Do(http.MethodPost, "/auth/second-factor", map[string]string{"code": codes.RecoveryCodes[0]}); r.Status != 401 {
		t.Fatalf("reused recovery code: %d", r.Status)
	}
}

func TestEndingSessionTakesEffectOnNextRequest(t *testing.T) {
	e := start(t)
	other := e.SignIn("admin", apptest.AdminPassword)
	var list struct {
		Items []struct {
			ID      string `json:"id"`
			Current bool   `json:"current"`
		} `json:"items"`
	}
	e.Admin.MustDo(http.MethodGet, "/auth/sessions", nil, 200, &list)
	if len(list.Items) != 2 {
		t.Fatalf("sessions %+v", list)
	}
	var otherID string
	for _, s := range list.Items {
		if !s.Current {
			otherID = s.ID
		}
	}
	other.MustDo(http.MethodGet, "/users", nil, 200, nil)
	e.Admin.MustDo(http.MethodDelete, "/auth/sessions/"+otherID, nil, 204, nil)
	if r := other.Do(http.MethodGet, "/users", nil); r.Status != 401 {
		t.Fatalf("revoked session still works: %d", r.Status)
	}
}

func TestSessionIdleTimeout(t *testing.T) {
	e := start(t)
	e.Clock.Advance(e.Cfg.Auth.SessionIdleTimeout + time.Second)
	if r := e.Admin.Do(http.MethodGet, "/users", nil); r.Status != 401 {
		t.Fatalf("idle session still valid: %d", r.Status)
	}
}

func TestPasswordChangeEndsOtherSessions(t *testing.T) {
	e := start(t)
	other := e.SignIn("admin", apptest.AdminPassword)
	e.Admin.MustDo(http.MethodPost, "/auth/password", map[string]string{"current_password": apptest.AdminPassword, "new_password": "a brand new passphrase"}, 204, nil)
	if r := other.Do(http.MethodGet, "/users", nil); r.Status != 401 {
		t.Fatalf("other session survived password change: %d", r.Status)
	}
	e.Admin.MustDo(http.MethodGet, "/users", nil, 200, nil)
	if r := e.Admin.Do(http.MethodPost, "/auth/password", map[string]string{"current_password": "a brand new passphrase", "new_password": "short"}); r.Status != 422 {
		t.Fatalf("short password accepted: %d", r.Status)
	}
}

func TestSensitiveActionsNeedRecentSignIn(t *testing.T) {
	e := start(t)
	e.Clock.Advance(e.Cfg.Auth.ReauthWindow + time.Minute)
	// Keep the session alive (idle timeout is longer than the reauth window).
	body := map[string]any{"name": "ci", "grants": []string{"items.read"}}
	r := e.Admin.Do(http.MethodPost, "/tokens", body)
	if r.Status != 403 || r.Code != "reauth_required" {
		t.Fatalf("want reauth_required, got %d %s", r.Status, r.Body)
	}
	e.Admin.MustDo(http.MethodPost, "/auth/reauth", map[string]string{"password": apptest.AdminPassword}, 200, nil)
	e.Admin.MustDo(http.MethodPost, "/tokens", body, 201, nil)
}

func TestTokensShownOnceHashedLimitedRevocableAudited(t *testing.T) {
	e := start(t)
	var created struct {
		ID     string   `json:"id"`
		Token  string   `json:"token"`
		Prefix string   `json:"prefix"`
		Last4  string   `json:"last4"`
		Grants []string `json:"grants"`
	}
	e.Admin.MustDo(http.MethodPost, "/tokens", map[string]any{"name": "reader", "grants": []string{"items.read"}}, 201, &created)
	if !strings.HasPrefix(created.Token, "orb_") || !strings.HasPrefix(created.Token, created.Prefix+"_") || !strings.HasSuffix(created.Token, created.Last4) {
		t.Fatalf("token %+v", created)
	}
	// Never returned again, and not stored in plain text.
	r := e.Admin.MustDo(http.MethodGet, "/tokens/"+created.ID, nil, 200, nil)
	if strings.Contains(string(r.Body), created.Token) {
		t.Fatal("token value returned after creation")
	}
	var n int
	_ = e.App.DB.R.QueryRow(`SELECT count(*) FROM api_tokens WHERE token_hash = ? OR prefix LIKE ?`, created.Token, "%"+created.Token[13:]+"%").Scan(&n)
	if n != 0 {
		t.Fatal("raw token stored")
	}
	reader := e.WithToken(created.Token)
	var who struct {
		Kind        string   `json:"kind"`
		Permissions []string `json:"permissions"`
	}
	reader.MustDo(http.MethodGet, "/session", nil, 200, &who)
	if who.Kind != "token" || strings.Join(who.Permissions, ",") != "items.read" {
		t.Fatalf("whoami %+v", who)
	}
	// Grant enforcement: no users.manage.
	if r := reader.Do(http.MethodGet, "/users", nil); r.Status != 403 || r.Code != "forbidden" {
		t.Fatalf("missing grant allowed: %d %s", r.Status, r.Body)
	}
	// A token cannot create a token with more than it holds.
	if r := reader.Do(http.MethodPost, "/tokens", map[string]any{"name": "x", "grants": []string{"items.read"}}); r.Status != 403 {
		t.Fatalf("token without tokens.manage created a token: %d", r.Status)
	}
	// Members cannot mint admin grants.
	e.Admin.MustDo(http.MethodPost, "/users", map[string]any{"username": "member", "role": "member", "password": "member password 1"}, 201, nil)
	v := e.SignIn("member", "member password 1")
	if r := v.Do(http.MethodPost, "/tokens", map[string]any{"name": "x", "grants": []string{"users.manage"}}); r.Status != 403 {
		t.Fatalf("member escalated via token: %d %s", r.Status, r.Body)
	}
	// Revocation is immediate.
	e.Admin.MustDo(http.MethodDelete, "/tokens/"+created.ID, nil, 204, nil)
	if r := reader.Do(http.MethodGet, "/session", nil); strings.Contains(string(r.Body), `"authenticated":true`) {
		t.Fatal("revoked token still authenticates")
	}
	// Audit: create and revoke recorded, never the value.
	actions := strings.Join(e.AuditActions(), " ")
	for _, want := range []string{"token.create:success", "token.revoke:success"} {
		if !strings.Contains(actions, want) {
			t.Errorf("missing %s in %s", want, actions)
		}
	}
	var leaked int
	_ = e.App.DB.R.QueryRow(`SELECT count(*) FROM audit_log WHERE details LIKE ?`, "%"+created.Token[13:]+"%").Scan(&leaked)
	if leaked != 0 {
		t.Fatal("token value in audit log")
	}
}

func TestRootTokenWriteIsAuditedAsNonInteractive(t *testing.T) {
	e := start(t)
	root := e.WithToken(e.CreateToken("terraform", true))
	root.MustDo(http.MethodPost, "/users", map[string]any{"username": "bot-made", "role": "member"}, 201, nil)
	var skipped int
	_ = e.App.DB.R.QueryRow(`SELECT interactive_skipped FROM audit_log WHERE action = 'api.write' AND target_id = 'create-user'`).Scan(&skipped)
	if skipped != 1 {
		t.Fatal("token write not audited with interactive_skipped")
	}
	// Bootstrap path without the UI uses the same service: covered by the CLI test.
}

func TestDemotedOwnerShrinksTokenPermissions(t *testing.T) {
	e := start(t)
	e.Admin.MustDo(http.MethodPost, "/users", map[string]any{"username": "second", "role": "admin", "password": "second admin pass"}, 201, nil)
	second := e.SignIn("second", "second admin pass")
	var created struct{ Token string }
	second.MustDo(http.MethodPost, "/tokens", map[string]any{"name": "s", "grants": []string{"users.manage"}}, 201, &created)
	tok := e.WithToken(created.Token)
	tok.MustDo(http.MethodGet, "/users", nil, 200, nil)
	var users struct {
		Items []struct{ ID, Username string } `json:"items"`
	}
	e.Admin.MustDo(http.MethodGet, "/users", nil, 200, &users)
	for _, u := range users.Items {
		if u.Username == "second" {
			e.Admin.MustDo(http.MethodPatch, "/users/"+u.ID, map[string]any{"role": "member"}, 200, nil, "If-Match", "*")
		}
	}
	if r := tok.Do(http.MethodGet, "/users", nil); r.Status != 403 {
		t.Fatalf("token kept permissions its owner lost: %d", r.Status)
	}
}

func TestLastAdminCannotBeRemoved(t *testing.T) {
	e := start(t)
	var s struct {
		User struct{ ID string } `json:"user"`
	}
	e.Admin.MustDo(http.MethodGet, "/session", nil, 200, &s)
	if r := e.Admin.Do(http.MethodPatch, "/users/"+s.User.ID, map[string]any{"role": "member"}, "If-Match", "*"); r.Status != 409 {
		t.Fatalf("demoted last admin: %d %s", r.Status, r.Body)
	}
	if r := e.Admin.Do(http.MethodPatch, "/users/"+s.User.ID, map[string]any{"display_name": "x"}); r.Status != 428 {
		t.Fatalf("update without If-Match: %d", r.Status)
	}
	if r := e.Admin.Do(http.MethodPatch, "/users/"+s.User.ID, map[string]any{"display_name": "x"}, "If-Match", `"r99"`); r.Status != 412 {
		t.Fatalf("stale If-Match: %d", r.Status)
	}
}

func oidcEnv(t *testing.T, idp *fakeIdP, f func(*config.Config), opts ...apptest.Option) *apptest.Env {
	t.Helper()
	all := append([]apptest.Option{apptest.WithConfig(func(c *config.Config) {
		c.Auth.OIDC = config.OIDC{Enabled: true, Issuer: idp.srv.URL, ClientID: "orbit", ClientSecret: "s3cret", Scopes: []string{"openid"}, DisplayName: "Test IdP"}
		if f != nil {
			f(c)
		}
	})}, opts...)
	return start(t, all...)
}

// oidcLogin drives the browser through start -> provider -> callback.
func oidcLogin(t *testing.T, e *apptest.Env, idp *fakeIdP, c *apptest.Client, purpose string) *apptest.Response {
	t.Helper()
	return oidcLoginNext(t, e, idp, c, purpose, "")
}

// oidcLoginNext is oidcLogin with the sign-in page's next parameter.
func oidcLoginNext(t *testing.T, e *apptest.Env, idp *fakeIdP, c *apptest.Client, purpose, next string) *apptest.Response {
	t.Helper()
	start := "/auth/oidc/start?purpose=" + purpose
	if next != "" {
		start += "&next=" + url.QueryEscape(next)
	}
	r := c.Do(http.MethodGet, start, nil)
	if r.Status != 302 {
		t.Fatalf("start: %d %s", r.Status, r.Body)
	}
	loc, _ := url.Parse(r.Header.Get("Location"))
	q := loc.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" || q.Get("nonce") == "" {
		t.Fatalf("PKCE/nonce missing: %s", loc)
	}
	code := idp.approve(q.Get("nonce"))
	return c.Do(http.MethodGet, "/auth/oidc/callback?state="+url.QueryEscape(q.Get("state"))+"&code="+code, nil)
}

func TestOIDCUnlinkedIdentityRefusedUntilLinked(t *testing.T) {
	idp := newFakeIdP(t)
	e := oidcEnv(t, idp, nil)
	c := e.NewBrowser()
	r := oidcLogin(t, e, idp, c, "login")
	if r.Status != 302 || !strings.Contains(r.Header.Get("Location"), "error=oidc_unlinked") {
		t.Fatalf("unlinked identity: %d %s", r.Status, r.Header.Get("Location"))
	}
	var s struct{ Authenticated bool }
	c.MustDo(http.MethodGet, "/session", nil, 200, &s)
	if s.Authenticated {
		t.Fatal("unlinked identity gained access")
	}
	// Link while signed in, then single sign-on works.
	r = oidcLogin(t, e, idp, e.Admin, "link")
	if !strings.Contains(r.Header.Get("Location"), "linked=1") {
		t.Fatalf("link: %s", r.Header.Get("Location"))
	}
	r = oidcLogin(t, e, idp, c, "login")
	if r.Header.Get("Location") != "/" {
		t.Fatalf("login after link: %s", r.Header.Get("Location"))
	}
	c.MustDo(http.MethodGet, "/session", nil, 200, &s)
	if !s.Authenticated {
		t.Fatal("linked identity not signed in")
	}
	actions := strings.Join(e.AuditActions(), " ")
	if !strings.Contains(actions, "auth.oidc.link:success") || !strings.Contains(actions, "auth.sign_in:denied") {
		t.Fatalf("audit %s", actions)
	}
}

func TestOIDCProvisioningAndVerification(t *testing.T) {
	idp := newFakeIdP(t)
	e := oidcEnv(t, idp, func(c *config.Config) { c.Auth.OIDC.AllowProvisioning = true })
	c := e.NewBrowser()
	if r := oidcLogin(t, e, idp, c, "login"); r.Header.Get("Location") != "/" {
		t.Fatalf("provisioned login: %s", r.Header.Get("Location"))
	}
	var s struct {
		User struct{ Role string } `json:"user"`
	}
	c.MustDo(http.MethodGet, "/session", nil, 200, &s)
	if s.User.Role != "member" {
		t.Fatalf("provisioned role %q", s.User.Role)
	}
	// A token for the wrong audience is rejected.
	idp.wrongAudience = true
	c2 := e.NewBrowser()
	if r := oidcLogin(t, e, idp, c2, "login"); !strings.Contains(r.Header.Get("Location"), "error=") {
		t.Fatalf("bad audience accepted: %s", r.Header.Get("Location"))
	}
	// A callback without the browser's state cookie is rejected.
	c3 := e.NewBrowser()
	r := c3.Do(http.MethodGet, "/auth/oidc/callback?state=forged&code=x", nil)
	if !strings.Contains(r.Header.Get("Location"), "error=oidc_expired") {
		t.Fatalf("forged state: %s", r.Header.Get("Location"))
	}
}

func TestOIDCLoginKeepsNext(t *testing.T) {
	idp := newFakeIdP(t)
	e := oidcEnv(t, idp, func(c *config.Config) { c.Auth.OIDC.AllowProvisioning = true })
	for _, tc := range []struct{ next, want string }{
		{"/connect?request=x", "/connect?request=x"},
		{"", "/"},
		{"https://evil.example", "/"},
		{"//evil.example", "/"},
		{"/\\evil.example", "/"},
		{"/sign-in", "/"},
		{"/api/v1/auth/sign-out", "/"},
	} {
		r := oidcLoginNext(t, e, idp, e.NewBrowser(), "login", tc.next)
		if r.Status != 302 || r.Header.Get("Location") != tc.want {
			t.Errorf("next=%q: %d %q, want %q", tc.next, r.Status, r.Header.Get("Location"), tc.want)
		}
	}
}

func TestPasswordLoginDisabledRedirectsToOIDC(t *testing.T) {
	idp := newFakeIdP(t)
	e := oidcEnv(t, idp, func(c *config.Config) { c.Auth.PasswordLogin = true })
	_ = e
	e2 := oidcEnv(t, idp, func(c *config.Config) { c.Auth.PasswordLogin = false })
	c := e2.NewBrowser()
	r := c.Do(http.MethodGet, "!/sign-in", nil)
	if r.Status != 302 || r.Header.Get("Location") != "/api/v1/auth/oidc/start?purpose=login" {
		t.Fatalf("sign-in page did not redirect: %d %s", r.Status, r.Header.Get("Location"))
	}
	r = c.Do(http.MethodGet, "!/sign-in?next="+url.QueryEscape("/connect?request=x"), nil)
	if want := "/api/v1/auth/oidc/start?purpose=login&next=" + url.QueryEscape("/connect?request=x"); r.Header.Get("Location") != want {
		t.Fatalf("next not carried: %q", r.Header.Get("Location"))
	}
	r = c.Do(http.MethodGet, "!/sign-in?next="+url.QueryEscape("https://evil.example"), nil)
	if r.Header.Get("Location") != "/api/v1/auth/oidc/start?purpose=login" {
		t.Fatalf("unsafe next carried: %q", r.Header.Get("Location"))
	}
	if r := c.Do(http.MethodPost, "/auth/sign-in", map[string]string{"username": "admin", "password": apptest.AdminPassword}); r.Code != "password_login_disabled" {
		t.Fatalf("password sign-in allowed: %d %s", r.Status, r.Body)
	}
}

func TestBreakGlassAdminCanUsePassword(t *testing.T) {
	idp := newFakeIdP(t)
	// apptest bootstraps via the service, then signs in; with break-glass the admin may.
	e := oidcEnv(t, idp, func(c *config.Config) { c.Auth.PasswordLogin = false },
		apptest.WithOptions(func(o *app.Options) { o.BreakGlassAdmin = "admin" }))
	var s struct {
		AuthConfig struct {
			BreakGlass bool `json:"break_glass"`
		} `json:"auth_config"`
	}
	e.Admin.MustDo(http.MethodGet, "/session", nil, 200, &s)
	if !s.AuthConfig.BreakGlass {
		t.Fatal("break-glass not reported")
	}
	e.Admin.MustDo(http.MethodPost, "/users", map[string]any{"username": "other", "role": "member", "password": "other password 12"}, 201, nil)
	if r := e.NewBrowser().Do(http.MethodPost, "/auth/sign-in", map[string]string{"username": "other", "password": "other password 12"}); r.Code != "password_login_disabled" {
		t.Fatalf("break-glass allowed a non-designated user: %d %s", r.Status, r.Body)
	}
	if !strings.Contains(strings.Join(e.AuditActions(), " "), "auth.sign_in:success") {
		t.Fatal("break-glass sign-in not audited")
	}
	_ = auth.RoleAdmin
}
