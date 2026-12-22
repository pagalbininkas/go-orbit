package acceptance_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-chi/chi/v5"

	"github.com/aurimasniekis/go-orbit/internal/apptest"
)

// leakMarker is a word only the trashed item's title carries.
const leakMarker = "Zebracorn"

// leakFixture is one item that reaches every read path: owned by the admin,
// private, mentioning bob (a recipient) and a webhook persona, with a label,
// a tag, a due time, a place, a reminder, an attachment, a notification and
// a webhook delivery.
type leakFixture struct {
	e          *apptest.Env
	owner, bob *apptest.Client
	itemID     string
	attID      string
	reminderID string
	viewID     string
	folderID   string
	deliveryID string
}

// path fills {item}, {attachment}, {reminder}, {view} and {delivery}.
func (f *leakFixture) path(p string) string {
	return strings.NewReplacer("{item}", f.itemID, "{attachment}", f.attID, "{reminder}", f.reminderID, "{view}", f.viewID, "{folder}", f.folderID,
		"{delivery}", f.deliveryID).Replace(p)
}

// leakProbe reads one path and reports whether the response shows the item.
type leakProbe struct {
	as   string // owner or bob
	path string // GET path with placeholders
	// seen decides from a response; nil means a 200 whose body contains the
	// item id or leakMarker.
	seen func(r *apptest.Response) bool
}

func contains(r *apptest.Response, f *leakFixture) bool {
	return r.Status == 200 && (bytes.Contains(r.Body, []byte(f.itemID)) || bytes.Contains(r.Body, []byte(leakMarker)))
}

func ok(r *apptest.Response) bool { return r.Status == 200 }

// countOf returns the count field of the entry whose key field is value, in
// a page ({"items": [...]}) or a list.
func countOf(r *apptest.Response, key, value, field string) int {
	if r.Status != 200 {
		return -1
	}
	var page struct {
		Items []map[string]any `json:"items"`
	}
	var list []map[string]any
	if json.Unmarshal(r.Body, &page) != nil || page.Items == nil {
		if json.Unmarshal(r.Body, &list) != nil {
			var one map[string]any
			if json.Unmarshal(r.Body, &one) == nil {
				list = []map[string]any{one}
			}
		}
	} else {
		list = page.Items
	}
	for _, m := range list {
		if m[key] == value {
			n, _ := m[field].(float64)
			return int(n)
		}
	}
	return 0
}

func counted(key, value, field string) func(*apptest.Response) bool {
	return func(r *apptest.Response) bool { return countOf(r, key, value, field) > 0 }
}

// leakProbes covers every operation that reads items or data derived from
// them. TestTrashedItemLeaksNowhere fails for an operation that is neither
// probed here nor listed in leakExempt, so a new read path cannot forget
// the trash.
var leakProbes = map[string][]leakProbe{
	"list-items": {
		{as: "owner", path: "/items"},
		{as: "bob", path: "/items"},
		{as: "owner", path: "/items?q=" + strings.ToLower(leakMarker)},
		{as: "bob", path: "/items?q=" + strings.ToLower(leakMarker)},
		{as: "owner", path: "/items?q=zebracorn&sort=title:asc"},
		{as: "owner", path: "/items?filter=" + url.QueryEscape(`"leaktag" in tags`)},
		{as: "owner", path: "/items?view=today"},
		{as: "owner", path: "/items?view={view}"},
		{as: "owner", path: "/items?folder={folder}"},
		{as: "owner", path: "/items?near=54.6872,25.2797,500"},
		{as: "owner", path: "/items?sort=labels.leakkey:asc"},
	},
	"list-attachments":   {{as: "owner", path: "/attachments?item_id={item}", seen: ok}},
	"get-attachment":     {{as: "bob", path: "/attachments/{attachment}", seen: ok}},
	"list-reminders":     {{as: "owner", path: "/items/{item}/reminders", seen: ok}},
	"get-reminder":       {{as: "owner", path: "/reminders/{reminder}", seen: ok}, {as: "bob", path: "/reminders/{reminder}", seen: ok}},
	"list-label-keys":    {{as: "owner", path: "/label-keys", seen: counted("key", "leakkey", "item_count")}},
	"get-label-key":      {{as: "owner", path: "/label-keys/leakkey", seen: counted("key", "leakkey", "item_count")}},
	"list-label-values":  {{as: "owner", path: "/label-keys/leakkey/values", seen: counted("value", "leakval", "count")}},
	"list-tags":          {{as: "owner", path: "/tags?prefix=leak", seen: counted("tag", "leaktag", "count")}},
	"list-mentions":      {{as: "owner", path: "/mentions?prefix=leak", seen: counted("handle", "leak-bot", "count")}},
	"list-views":         {{as: "owner", path: "/views", seen: counted("slug", "leaky", "item_count")}},
	"get-view":           {{as: "owner", path: "/views/{view}", seen: counted("slug", "leaky", "item_count")}},
	"list-notifications": {{as: "owner", path: "/notifications"}},
	"list-webhook-deliveries": {{as: "owner", path: "/webhook-deliveries?item_id={item}", seen: func(r *apptest.Response) bool {
		return r.Status == 200 && bytes.Contains(r.Body, []byte(leakMarker))
	}}},
	"get-webhook-delivery": {{as: "owner", path: "/webhook-deliveries/{delivery}", seen: func(r *apptest.Response) bool {
		var d struct {
			ItemTitle *string `json:"item_title"`
		}
		return r.Status == 200 && json.Unmarshal(r.Body, &d) == nil && d.ItemTitle != nil
	}}},
	"preview-person-payload": {{as: "owner", path: "/people/leak-bot/preview?item_id={item}", seen: ok}},
}

// leakWrites change the item; on a trashed item every one is refused (409
// item_trashed for the owner, 404 for anyone else).
var leakWrites = map[string]struct {
	method, path string
	body         any
}{
	"update-item":                {http.MethodPatch, "/items/{item}", map[string]any{"title": "x"}},
	"complete-item":              {http.MethodPost, "/items/{item}/complete", nil},
	"reopen-item":                {http.MethodPost, "/items/{item}/reopen", nil},
	"triage-item":                {http.MethodPost, "/items/{item}/triage", nil},
	"delete-item":                {http.MethodDelete, "/items/{item}", nil},
	"snooze-item":                {http.MethodPost, "/items/{item}/snooze", map[string]any{"until": "2026-11-16T09:00:00Z"}},
	"promote-item":               {http.MethodPost, "/items/{item}/calendar", map[string]any{}},
	"unpromote-item":             {http.MethodDelete, "/items/{item}/calendar", nil},
	"create-reminder":            {http.MethodPost, "/items/{item}/reminders", map[string]any{"at": "2026-11-16T09:00:00Z"}},
	"update-reminder":            {http.MethodPatch, "/reminders/{reminder}", map[string]any{"at": "2026-11-16T09:00:00Z"}},
	"delete-reminder":            {http.MethodDelete, "/reminders/{reminder}", nil},
	"snooze-reminder":            {http.MethodPost, "/reminders/{reminder}/snooze", map[string]any{"until": "2026-11-16T09:00:00Z"}},
	"update-attachment-meta":     {http.MethodPatch, "/attachments/{attachment}", map[string]any{"meta": map[string]any{"x": "y"}}},
	"delete-attachment":          {http.MethodDelete, "/attachments/{attachment}", nil},
	"redeliver-webhook-delivery": {http.MethodPost, "/webhook-deliveries/{delivery}/redeliver", nil},
}

// leakExempt lists the operations that need no probe, with the reason.
var leakExempt = map[string]string{}

func exempt(reason string, ops ...string) {
	for _, op := range ops {
		leakExempt[op] = reason
	}
}

func init() {
	exempt("by design: the trash operations and get-item show trashed items to their owner (TestTrash*)",
		"get-item", "list-trash", "restore-item", "delete-forever", "empty-trash")
	exempt("creates or parses; returns only what the caller sent or created",
		"create-item", "capture-item", "parse-text", "upload-attachment", "validate-filter", "preview-link")
	exempt("creates an upload link; refuses a trashed item, and so does the upload through it (TestUploadLinkRefusals)", "create-upload-link")
	exempt("the audit log records what happened to items, including moving them to the trash", "list-audit")
	exempt("the inbound Pulse event log records events, not items; update rules find targets with findTarget, which skips trashed items",
		"list-pulse-events", "get-pulse-event", "dry-run-pulse-rule", "list-pulse-rules", "get-pulse-rule", "create-pulse-rule",
		"update-pulse-rule", "delete-pulse-rule", "get-pulse-status")
	exempt("views and folders themselves: their definitions, order and view counts, no items",
		"create-view", "update-view", "delete-view", "arrange-views", "order-views", "reset-view-preferences",
		"list-view-folders", "get-view-folder", "create-view-folder", "update-view-folder", "delete-view-folder")
	exempt("label keys and their definitions; counts are probed through list-label-keys and get-label-key",
		"create-label-key", "update-label-key", "delete-label-key")
	exempt("people and personas: no item data", "list-people", "get-person", "create-person", "update-person", "update-my-person",
		"delete-person", "rotate-person-secret", "test-person")
	exempt("notification settings and channels: no item data", "act-on-notification", "get-notification-preferences",
		"update-notification-preferences", "list-push-subscriptions", "subscribe-push", "delete-push-subscription", "send-test-push",
		"get-telegram-status", "list-telegram-links", "create-telegram-link-code", "delete-telegram-link")
	exempt("calendar accounts: no item data", "list-calendar-accounts", "get-calendar-account", "create-calendar-account",
		"update-calendar-account", "delete-calendar-account", "list-calendar-account-calendars", "test-calendar-account")
	exempt("accounts, sessions, tokens and OAuth: no item data", "sign-in", "sign-out", "reauthenticate", "verify-second-factor",
		"change-password", "regenerate-recovery-codes", "start-totp-enrollment", "confirm-totp-enrollment", "disable-totp",
		"list-sessions", "revoke-session", "list-oidc-links", "unlink-oidc", "list-permissions", "get-session",
		"list-tokens", "create-token", "get-token", "revoke-token", "list-users", "create-user", "get-user", "update-user", "delete-user",
		"list-oauth-clients", "create-oauth-client", "get-oauth-client", "update-oauth-client", "delete-oauth-client",
		"rotate-oauth-client-secret", "list-oauth-grants", "revoke-oauth-grant", "get-oauth-request", "approve-oauth-request",
		"deny-oauth-request", "get-integrations-status", "explode")
}

// leakBrowserProbes are the routes under /api/v1 that are not API operations
// (bytes and streams) and show item data: each must hide a trashed item.
var leakBrowserProbes = map[string]func(t *testing.T, f *leakFixture, trashed bool){
	// The owner still reads a trashed item's file (get-item shows it for
	// restoring); anyone else gets nothing.
	"GET /api/v1/attachments/{id}/content": func(t *testing.T, f *leakFixture, trashed bool) { browserFile(t, f, "content", trashed) },
	"GET /api/v1/attachments/{id}/thumb":   func(t *testing.T, f *leakFixture, trashed bool) { browserFile(t, f, "thumb", trashed) },
	"GET /api/v1/watch":                    func(t *testing.T, f *leakFixture, trashed bool) { browserWatch(t, f, trashed) },
}

// leakBrowserExempt lists the other non-operation routes, with the reason.
var leakBrowserExempt = map[string]string{
	"POST /api/v1/attachments":                "a raw upload creates a file; it reads no item",
	"PUT /api/v1/uploads/{token}":             "an upload link creates a file; it refuses a trashed item and reads none (TestUploadLinkRefusals)",
	"POST /api/v1/uploads/{token}":            "an upload link creates a file; it refuses a trashed item and reads none (TestUploadLinkRefusals)",
	"PUT /api/v1/uploads/{token}/{filename}":  "an upload link creates a file; it refuses a trashed item and reads none (TestUploadLinkRefusals)",
	"POST /api/v1/uploads/{token}/{filename}": "an upload link creates a file; it refuses a trashed item and reads none (TestUploadLinkRefusals)",
	"GET /api/v1/push/vapid-key":              "a public key",
	"POST /api/v1/telegram/webhook":           "Telegram's webhook; items are reached through services that hide the trash",
	"* /api/v1/mcp":                           "the MCP endpoint; its tools are the API operations, probed above and in mcpReads",
	"GET /api/v1/openapi.json":                "the API description",
	"GET /api/v1/openapi.yaml":                "the API description",
	"GET /api/v1/openapi-3.0.json":            "the API description",
	"GET /api/v1/openapi-3.0.yaml":            "the API description",
	"GET /api/v1/calendar/google/connect":     "a redirect to Google",
	"GET /api/v1/calendar/google/callback":    "a redirect back from Google",
	"GET /api/v1/auth/oidc/start":             "sign-in redirect",
	"GET /api/v1/auth/oidc/callback":          "sign-in redirect",
	"GET /api/v1/version":                     "the version",
}

func browserFile(t *testing.T, f *leakFixture, kind string, trashed bool) {
	t.Helper()
	path := "/attachments/" + f.attID + "/" + kind
	resp, _ := fetch(t, f.bob, path)
	if trashed && resp.StatusCode != 404 {
		t.Errorf("bob reads a trashed item's %s: %d", kind, resp.StatusCode)
	}
	if !trashed && resp.StatusCode != 200 {
		t.Errorf("bob reads %s of a live item: %d", kind, resp.StatusCode)
	}
	if resp, _ := fetch(t, f.owner, path); resp.StatusCode != 200 {
		t.Errorf("owner reads the %s of their item (trashed %v): %d", kind, trashed, resp.StatusCode)
	}
}

// browserWatch has nothing to read here: the stream is endless and carries
// ids, not titles. TestTrashWatchAndRecipients checks who receives the
// deletion and restore changes.
func browserWatch(t *testing.T, f *leakFixture, trashed bool) { t.Helper() }

// TestTrashedItemLeaksNowhereBrowserRoutes makes every non-operation route
// under /api/v1 either probed or exempt with a reason, so a new route cannot
// skip the trash.
func TestTrashedItemLeaksNowhereBrowserRoutes(t *testing.T) {
	f := newLeakFixture(t)
	ops := map[string]bool{}
	for _, op := range f.e.App.API.Ops {
		ops[op.Method+" /api/v1"+op.Path] = true
	}
	r, ok := f.e.App.Handler().(chi.Router)
	if !ok {
		t.Fatalf("the handler is %T, not a chi router", f.e.App.Handler())
	}
	routes := map[string]bool{}
	err := chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		route = strings.TrimSuffix(strings.ReplaceAll(route, "/*/", "/"), "/*")
		if route == "/api/v1/mcp" {
			method = "*"
		}
		if strings.HasPrefix(route, "/api/v1/") && !ops[method+" "+route] {
			routes[method+" "+route] = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for route := range routes {
		_, probed := leakBrowserProbes[route]
		_, exempt := leakBrowserExempt[route]
		if !probed && !exempt {
			t.Errorf("route %s is neither an API operation, nor in leakBrowserProbes, nor in leakBrowserExempt", route)
		}
	}
	for route := range leakBrowserProbes {
		if !routes[route] {
			t.Errorf("leakBrowserProbes names a route that does not exist: %s", route)
		}
	}
	for route := range leakBrowserExempt {
		if !routes[route] {
			t.Errorf("leakBrowserExempt names a route that does not exist: %s", route)
		}
	}
	for _, probe := range leakBrowserProbes {
		probe(t, f, false)
	}
	f.owner.MustDo(http.MethodDelete, "/items/"+f.itemID, nil, 204, nil)
	for _, probe := range leakBrowserProbes {
		probe(t, f, true)
	}
}

// newLeakFixture builds the item and everything that refers to it.
func newLeakFixture(t *testing.T) *leakFixture {
	t.Helper()
	e := start(t)
	f := &leakFixture{e: e, owner: e.Admin, bob: e.NewMember("bob")}
	createPersona(t, f.owner, map[string]any{"handle": "leak-bot", "url": "https://hooks.example.com/leak"})
	now := e.Clock.Now()
	var it struct {
		ID        string `json:"id"`
		Reminders []struct {
			ID string `json:"id"`
		} `json:"reminders"`
	}
	f.owner.MustDo(http.MethodPost, "/items", map[string]any{
		"title": leakMarker + " leak check", "body_md": "See https://example.com/zebracorn", "labels": map[string]string{"leakkey": "leakval"},
		"tags": []string{"leaktag"}, "mentions": []string{"bob", "leak-bot"}, "due_at": now.Add(-time.Hour), "start_at": now.Add(time.Hour),
		"place":     map[string]any{"name": "Old town", "lat": 54.6872, "lng": 25.2797},
		"reminders": []map[string]any{{"at": now.Add(2 * time.Hour)}},
	}, 201, &it)
	f.itemID, f.reminderID = it.ID, it.Reminders[0].ID
	status, att, body := rawUpload(t, f.owner, url.Values{"item_id": {f.itemID}, "filename": {"zebra.png"}}, "image/png", testPNG(t, 8, 8))
	if status != 201 {
		t.Fatalf("upload: %d %s", status, body)
	}
	f.attID = att.ID
	var v struct {
		ID string `json:"id"`
	}
	f.owner.MustDo(http.MethodPost, "/views", map[string]any{"name": "Leaky", "slug": "leaky", "filter": `"leaktag" in tags`}, 201, &v)
	f.viewID = v.ID
	var fo struct {
		ID string `json:"id"`
	}
	f.owner.MustDo(http.MethodPost, "/view-folders", map[string]any{"name": "Leaky folder"}, 201, &fo)
	f.folderID = fo.ID
	f.owner.MustDo(http.MethodPost, "/views", map[string]any{"name": "Leaky in folder", "filter": `"leaktag" in tags`, "folder_id": f.folderID}, 201, nil)
	var deliveries struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	f.owner.MustDo(http.MethodGet, "/webhook-deliveries?item_id="+f.itemID, nil, 200, &deliveries)
	if len(deliveries.Items) == 0 {
		t.Fatal("no webhook delivery for the persona mention")
	}
	f.deliveryID = deliveries.Items[0].ID
	// A notification about the item (as a fired reminder would leave).
	ms := now.UnixMilli()
	if _, err := e.App.DB.W.Exec(`INSERT INTO notifications(id, user_id, channel, target_id, kind, title, body, item_id, max_attempts,
		next_attempt_at, created_at, updated_at) SELECT 'ntf_leak', owner_id, 'web_push', 'psh_x', 'reminder', ?, '', id, 3, ?, ?, ? FROM items WHERE id = ?`,
		leakMarker+" leak check", ms+int64(time.Hour/time.Millisecond), ms, ms, f.itemID); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *leakFixture) client(as string) *apptest.Client {
	if as == "bob" {
		return f.bob
	}
	return f.owner
}

func (f *leakFixture) probe(p leakProbe) bool {
	f.e.T.Helper()
	r := f.client(p.as).Do(http.MethodGet, f.path(p.path), nil)
	if p.seen != nil {
		return p.seen(r)
	}
	return contains(r, f)
}

// TestTrashedItemLeaksNowhere moves an item that reaches every read path to
// the trash and checks each path no longer shows it. Every API operation
// must be probed, refused as a write, or exempt with a reason.
func TestTrashedItemLeaksNowhere(t *testing.T) {
	f := newLeakFixture(t)
	var missing []string
	for _, op := range f.e.App.API.Ops {
		_, probed := leakProbes[op.ID]
		_, write := leakWrites[op.ID]
		_, ex := leakExempt[op.ID]
		if !probed && !write && !ex {
			missing = append(missing, op.ID+" ("+op.Method+" "+op.Path+")")
		}
	}
	if len(missing) > 0 {
		t.Fatalf("operations missing from the trash leak table: add a probe to leakProbes (or leakWrites), or a reason to leakExempt:\n%s",
			strings.Join(missing, "\n"))
	}
	known := map[string]bool{}
	for _, op := range f.e.App.API.Ops {
		known[op.ID] = true
	}
	for id := range leakProbes {
		if !known[id] {
			t.Errorf("leakProbes names an unknown operation %s", id)
		}
	}

	// Every probe sees the item first, so none passes vacuously.
	for id, probes := range leakProbes {
		for i, p := range probes {
			if !f.probe(p) {
				t.Errorf("%s probe %d (%s %s) does not see the item before it is trashed", id, i, p.as, p.path)
			}
		}
	}
	mcpTok := f.e.CreateToken("leak-agent", true)
	cs := mcpSession(t, f.e, mcpTok)
	mcpBefore := mcpReads(t, cs, f)
	if !mcpBefore {
		t.Fatal("MCP reads do not see the item before it is trashed")
	}
	if t.Failed() {
		return
	}

	f.owner.MustDo(http.MethodDelete, "/items/"+f.itemID, nil, 204, nil)

	for id, probes := range leakProbes {
		for i, p := range probes {
			if f.probe(p) {
				t.Errorf("%s probe %d (%s %s) still shows the trashed item", id, i, p.as, p.path)
			}
		}
	}
	for id, w := range leakWrites {
		for _, as := range []string{"owner", "bob"} {
			r := f.client(as).Do(w.method, f.path(w.path), w.body, "If-Match", "*")
			if r.Status != 404 && r.Status != 409 && r.Status != 403 {
				t.Errorf("%s as %s on a trashed item: %d %s", id, as, r.Status, r.Body)
			}
		}
	}
	if mcpReads(t, cs, f) {
		t.Error("MCP reads still show the trashed item")
	}
	// The attachment's file is hidden from bob, still readable by the owner.
	if resp, _ := fetch(t, f.bob, "/attachments/"+f.attID+"/content"); resp.StatusCode != 404 {
		t.Errorf("bob reads a trashed item's file: %d", resp.StatusCode)
	}
	if resp, _ := fetch(t, f.owner, "/attachments/"+f.attID+"/content"); resp.StatusCode != 200 {
		t.Errorf("owner reads a trashed item's file: %d", resp.StatusCode)
	}
	// get-item: the owner sees it with trashed_at; bob does not see it.
	if r := f.owner.Do(http.MethodGet, "/items/"+f.itemID, nil); r.Status != 200 || !bytes.Contains(r.Body, []byte(`"trashed_at":"`)) {
		t.Errorf("owner get-item: %d %s", r.Status, r.Body)
	}
	if r := f.bob.Do(http.MethodGet, "/items/"+f.itemID, nil); r.Status != 404 {
		t.Errorf("bob get-item: %d", r.Status)
	}
	// The pending notification is never sent.
	if err := f.e.App.RunJob(context.Background(), "notify.deliver"); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := f.e.App.DB.R.QueryRow(`SELECT status FROM notifications WHERE id = 'ntf_leak'`).Scan(&status); err != nil || status != "dead" {
		t.Errorf("notification of a trashed item: %q %v", status, err)
	}
	// So is the pending webhook delivery, unless an attempt is in flight (its
	// lease is live): that one is marked when the attempt finishes.
	db := f.e.App.DB
	deliveryStatus := func() string {
		var s string
		if err := db.R.QueryRow(`SELECT status FROM webhook_deliveries WHERE id = ?`, f.deliveryID).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if _, err := db.W.Exec(`UPDATE webhook_deliveries SET status = 'sending', lease_until = ? WHERE id = ?`, time.Now().Add(time.Hour).UnixMilli(), f.deliveryID); err != nil {
		t.Fatal(err)
	}
	if err := f.e.App.RunJob(context.Background(), "webhooks.deliver"); err != nil {
		t.Fatal(err)
	}
	if s := deliveryStatus(); s != "sending" {
		t.Errorf("webhook delivery with a live lease: %q", s)
	}
	if _, err := db.W.Exec(`UPDATE webhook_deliveries SET lease_until = 1 WHERE id = ?`, f.deliveryID); err != nil {
		t.Fatal(err)
	}
	var seq int64
	_ = db.R.QueryRow(`SELECT coalesce(max(seq), 0) FROM changes`).Scan(&seq)
	if err := f.e.App.RunJob(context.Background(), "webhooks.deliver"); err != nil {
		t.Fatal(err)
	}
	if s := deliveryStatus(); s != "dead" {
		t.Errorf("webhook delivery of a trashed item: %q", s)
	}
	var n int
	if err := db.R.QueryRow(`SELECT count(*) FROM changes WHERE type = 'webhook_delivery' AND id = ? AND seq > ?`, f.deliveryID, seq).Scan(&n); err != nil || n == 0 {
		t.Errorf("no webhook_delivery change for the dead delivery: %d %v", n, err)
	}
}

// mcpReads reports whether any MCP read tool or resource shows the item.
func mcpReads(t *testing.T, cs *sdk.ClientSession, f *leakFixture) bool {
	t.Helper()
	ctx := context.Background()
	seen := false
	for _, args := range []map[string]any{{}, {"q": "zebracorn"}, {"view": "leaky"}, {"filter": `"leaktag" in tags`}, {"folder": f.folderID}} {
		res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: "find_items", Arguments: args})
		if err != nil || res.IsError {
			t.Fatalf("find_items %v: %v %s", args, err, toolText(res))
		}
		b, _ := json.Marshal(res.StructuredContent)
		if bytes.Contains(b, []byte(f.itemID)) {
			seen = true
		}
	}
	// Resources: every one is read; label-keys and views carry counts.
	list, err := cs.ListResources(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	checked := []string{"orbit://label-keys", "orbit://views", "orbit://view-folders", "orbit://people", "orbit://summary"}
	for _, r := range list.Resources {
		if !slices.Contains(checked, r.URI) {
			t.Fatalf("MCP resource %s is missing from the trash leak check", r.URI)
		}
		res, err := cs.ReadResource(ctx, &sdk.ReadResourceParams{URI: r.URI})
		if err != nil {
			t.Fatalf("read %s: %v", r.URI, err)
		}
		var text string
		for _, c := range res.Contents {
			text += c.Text
		}
		resp := &apptest.Response{Status: 200, Body: []byte(text)}
		switch r.URI {
		case "orbit://label-keys":
			seen = seen || countOf(resp, "key", "leakkey", "item_count") > 0
		case "orbit://views":
			seen = seen || countOf(resp, "slug", "leaky", "item_count") > 0
		default:
			if strings.Contains(text, f.itemID) || strings.Contains(text, leakMarker) {
				t.Errorf("resource %s mentions the item", r.URI)
			}
		}
	}
	return seen
}
