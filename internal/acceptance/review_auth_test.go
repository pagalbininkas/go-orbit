package acceptance_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/aurimasniekis/go-orbit/internal/apptest"
	"github.com/aurimasniekis/go-orbit/internal/auth"
)

// TestBrowserOnlyChannels (AUTH-02, AUTH-03): Telegram link codes and push
// subscriptions hand the user's notifications to whoever creates them, so
// API tokens and MCP cannot; push endpoints must be on a known service.
func TestBrowserOnlyChannels(t *testing.T) {
	e, _ := pushEnv(t, 3)
	keys := newBrowserKeys(t)
	tok := e.WithToken(e.CreateToken("wide", false, auth.PermItemsRead, auth.PermItemsWrite, auth.PermTokensManage, auth.PermSettingsRead))
	if r := tok.Do(http.MethodPost, "/telegram/link-codes", nil); r.Status != 403 {
		t.Fatalf("token link code: %d %s", r.Status, r.Body)
	}
	if r := tok.Do(http.MethodPost, "/push/subscriptions", keys.subscription("https://fcm.googleapis.com/fcm/send/abc", "x")); r.Status != 403 {
		t.Fatalf("token push subscribe: %d %s", r.Status, r.Body)
	}
	cs := mcpSession(t, e, e.CreateToken("agent", false, auth.PermItemsRead, auth.PermItemsWrite, auth.PermAutomate, auth.PermTokensManage))
	tools, err := cs.ListTools(context.Background(), &sdk.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range tools.Tools {
		switch tl.Name {
		case "subscribe_push", "create_telegram_link_code", "rotate_person_secret":
			t.Errorf("MCP exposes %s", tl.Name)
		}
	}

	c := e.Admin
	for _, endpoint := range []string{"https://attacker.example/collect", "https://fcm.googleapis.com.evil.example/x", "https://push.apple.com.evil.example/x"} {
		if r := c.Do(http.MethodPost, "/push/subscriptions", keys.subscription(endpoint, "x")); r.Status != 422 {
			t.Errorf("%s: %d %s", endpoint, r.Status, r.Body)
		}
	}
	for _, endpoint := range []string{"https://fcm.googleapis.com/fcm/send/abc", "https://updates.push.services.mozilla.com/wpush/v2/x",
		"https://web.push.apple.com/QOz", "https://wns2-par02p.notify.windows.com/w/?token=x"} {
		c.MustDo(http.MethodPost, "/push/subscriptions", keys.subscription(endpoint, "Browser"), 201, nil)
	}
}

// TestPersonSecretNotSentToMCP (AUTH-04): the signing secret stays out of
// MCP responses; REST callers (the web UI, Terraform) still get it once.
func TestPersonSecretNotSentToMCP(t *testing.T) {
	e := start(t)
	body := map[string]any{"handle": "lamp-bot", "url": "https://hooks.example.com/orbit"}
	var rest struct {
		Secret       string `json:"secret"`
		SecretNotice string `json:"secret_notice"`
	}
	e.Admin.MustDo(http.MethodPost, "/people", body, 201, &rest)
	if !strings.HasPrefix(rest.Secret, "whsec_") || rest.SecretNotice != "" {
		t.Fatalf("REST create %+v", rest)
	}
	cs := mcpSession(t, e, e.CreateToken("agent", false, auth.PermItemsRead, auth.PermAutomate))
	res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: "create_person",
		Arguments: map[string]any{"body": map[string]any{"handle": "fan-bot", "url": "https://hooks.example.com/fan"}}})
	if err != nil || res.IsError {
		t.Fatalf("mcp create: %v %s", err, toolText(res))
	}
	text := toolText(res)
	if strings.Contains(text, "whsec_") || !strings.Contains(text, "secret_notice") {
		t.Fatalf("MCP response carries the secret or no notice: %s", text)
	}
}

// TestGuardRunsBeforeBodyParsing (AUTH-06): anonymous and unauthorised
// callers get 401/403 before the body is read or validated.
func TestGuardRunsBeforeBodyParsing(t *testing.T) {
	e := start(t)
	anon := e.NewBrowser()
	if r := anon.Do(http.MethodPost, "/items", map[string]any{"title": strings.Repeat("x", 5000), "status": "nope"}); r.Status != 401 {
		t.Fatalf("anonymous invalid body: %d %s", r.Status, r.Body)
	}
	big := strings.NewReader(`{"content_base64":"` + strings.Repeat("A", 4<<20) + `", "bogus": [`)
	resp := anon.Raw(http.MethodPost, "/attachments/upload", big, "Content-Type", "application/json")
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("anonymous large upload: %d", resp.StatusCode)
	}
	reader := e.WithToken(e.CreateToken("reader", false, auth.PermItemsRead))
	if r := reader.Do(http.MethodPost, "/items", map[string]any{"status": "nope"}); r.Status != 403 {
		t.Fatalf("unauthorised invalid body: %d %s", r.Status, r.Body)
	}
	if !slicesContains(e.AuditActions(), "api.write:denied") {
		t.Fatalf("denied token write not audited: %v", e.AuditActions())
	}
}

func slicesContains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// TestUpdateUserIsAtomic (AUTH-08): an invalid password leaves the user
// exactly as it was.
func TestUpdateUserIsAtomic(t *testing.T) {
	e := start(t)
	e.NewMember("bob")
	var bobID string
	if err := e.App.DB.R.QueryRow(`SELECT id FROM users WHERE username = 'bob'`).Scan(&bobID); err != nil {
		t.Fatal(err)
	}
	var before, after struct {
		Role     string `json:"role"`
		Revision int64  `json:"revision"`
	}
	e.Admin.MustDo(http.MethodGet, "/users/"+bobID, nil, 200, &before)
	if r := e.Admin.Do(http.MethodPatch, "/users/"+bobID, map[string]any{"role": "admin", "password": "short"}, "If-Match", "*"); r.Status != 422 {
		t.Fatalf("short password: %d %s", r.Status, r.Body)
	}
	e.Admin.MustDo(http.MethodGet, "/users/"+bobID, nil, 200, &after)
	if after != before || after.Role != "member" {
		t.Fatalf("user changed by a failed update: %+v -> %+v", before, after)
	}
	e.Admin.MustDo(http.MethodPatch, "/users/"+bobID, map[string]any{"role": "admin", "password": "a long enough password"}, 200, &after,
		"If-Match", "*")
	if after.Role != "admin" || after.Revision != before.Revision+1 {
		t.Fatalf("update %+v", after)
	}
}

// TestAuditViaFilterAcceptsPulseAndTelegram (AUTH-12).
func TestAuditViaFilterAcceptsPulseAndTelegram(t *testing.T) {
	e := start(t)
	for _, via := range []string{"pulse", "telegram", "mcp"} {
		e.Admin.MustDo(http.MethodGet, "/audit?via="+via, nil, 200, nil)
	}
}

// TestWatchEndsWhenSessionRevoked (AUTH-11).
func TestWatchEndsWhenSessionRevoked(t *testing.T) {
	e := start(t)
	c := e.SignIn("admin", apptest.AdminPassword)
	s := openWatch(t, c)
	if ev := s.next(); ev.Event != "position" {
		t.Fatalf("first event %+v", ev)
	}
	c.MustDo(http.MethodPost, "/auth/sign-out", nil, 204, nil)
	select {
	case <-s.done:
	case <-time.After(6 * time.Second):
		t.Fatal("the stream outlived its session")
	}
}
