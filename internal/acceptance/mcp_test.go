package acceptance_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/aurimasniekis/go-orbit/internal/apptest"
	"github.com/aurimasniekis/go-orbit/internal/auth"
)

type bearer struct {
	token string
	base  http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.base.RoundTrip(r)
}

func mcpSession(t *testing.T, e *apptest.Env, token string) *sdk.ClientSession {
	t.Helper()
	client := sdk.NewClient(&sdk.Implementation{Name: "test-agent", Version: "1"}, nil)
	tr := &sdk.StreamableClientTransport{Endpoint: e.Server.URL + "/api/v1/mcp", HTTPClient: &http.Client{Transport: bearer{token, http.DefaultTransport}}}
	cs, err := client.Connect(context.Background(), tr, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func toolText(r *sdk.CallToolResult) string {
	var sb strings.Builder
	for _, c := range r.Content {
		if tc, ok := c.(*sdk.TextContent); ok {
			sb.WriteString(tc.Text)
		}
	}
	return sb.String()
}

func callTool(t *testing.T, cs *sdk.ClientSession, name string, args map[string]any, out any) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil || res.IsError {
		t.Fatalf("%s: %v %s", name, err, toolText(res))
	}
	if out != nil {
		b, _ := json.Marshal(res.StructuredContent)
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatalf("%s: decode %v: %s", name, err, b)
		}
	}
}

func TestMCPCaptureFindAttachComplete(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	cs := mcpSession(t, e, e.CreateToken("assistant", false, auth.PermItemsRead, auth.PermItemsWrite))

	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*sdk.Tool{}
	for _, tl := range tools.Tools {
		byName[tl.Name] = tl
	}
	for _, want := range []string{"capture", "find_items", "attach", "create_item", "update_item", "complete_item", "delete_item", "list_views",
		"list_label_keys", "validate_filter", "parse_text"} {
		if byName[want] == nil {
			t.Fatalf("missing tool %s (have %d)", want, len(byName))
		}
	}
	if !byName["find_items"].Annotations.ReadOnlyHint || !*byName["delete_item"].Annotations.DestructiveHint || byName["capture"].Annotations.ReadOnlyHint {
		t.Fatal("tool classes")
	}

	var it item
	callTool(t, cs, "capture", map[string]any{"body": map[string]any{"text": "Book dentist #health urgency=high\ncall before noon"}}, &it)
	if it.Title != "Book dentist" || it.Source != "mcp" || it.TriagedAt != nil || it.Labels["urgency"] != "high" {
		t.Fatalf("captured %+v", it)
	}
	var found itemPage
	callTool(t, cs, "find_items", map[string]any{"filter": `"health" in tags`, "view": "inbox"}, &found)
	if len(found.Items) != 1 || found.Items[0].ID != it.ID {
		t.Fatalf("found %+v", found.Items)
	}
	var at attachment
	callTool(t, cs, "attach", map[string]any{"body": map[string]any{"item_id": it.ID, "filename": "referral.png",
		"content_base64": base64.StdEncoding.EncodeToString(testPNG(t, 64, 48))}}, &at)
	if at.MimeType != "image/png" || at.ItemID == nil || *at.ItemID != it.ID || at.ThumbURL == nil {
		t.Fatalf("attached %+v", at)
	}
	var done item
	callTool(t, cs, "complete_item", map[string]any{"id": it.ID}, &done)
	if done.Status != "done" || done.CompletedAt == nil || len(done.Attachments) != 1 {
		t.Fatalf("completed %+v", done)
	}

	// Every write is audited as an MCP call with the token as actor.
	for _, op := range []string{"capture-item", "upload-attachment", "complete-item"} {
		var via, token string
		if err := e.App.DB.R.QueryRow(`SELECT via, coalesce(token_id, '') FROM audit_log WHERE action = 'api.write' AND target_id = ?`, op).Scan(&via, &token); err != nil {
			t.Fatalf("%s: %v", op, err)
		}
		if via != "mcp" || !strings.HasPrefix(token, "tok_") {
			t.Fatalf("%s audit via=%s token=%s", op, via, token)
		}
	}
	var via, actor string
	if err := e.App.DB.R.QueryRow(`SELECT via, actor_kind FROM audit_log WHERE action = 'item.create' AND target_id = ?`, it.ID).Scan(&via, &actor); err != nil {
		t.Fatal(err)
	}
	if via != "mcp" || actor != "token" {
		t.Fatalf("domain audit via=%s actor=%s", via, actor)
	}

	// Resources describe label keys (with values in use) and views.
	rr, err := cs.ReadResource(ctx, &sdk.ReadResourceParams{URI: "orbit://label-keys"})
	if err != nil || !strings.Contains(rr.Contents[0].Text, `"urgency"`) || !strings.Contains(rr.Contents[0].Text, `"known_values"`) {
		t.Fatalf("label-keys resource: %v", err)
	}
	rr, err = cs.ReadResource(ctx, &sdk.ReadResourceParams{URI: "orbit://views"})
	if err != nil || !strings.Contains(rr.Contents[0].Text, `"inbox"`) {
		t.Fatalf("views resource: %v", err)
	}

	// Invalid filters come back as tool errors with the position.
	res, _ := cs.CallTool(ctx, &sdk.CallToolParams{Name: "find_items", Arguments: map[string]any{"filter": "status ==="}})
	if !res.IsError || !strings.Contains(toolText(res), "invalid_filter") {
		t.Fatalf("bad filter: %s", toolText(res))
	}
}

func TestMCPReadOnlyTokenCannotWrite(t *testing.T) {
	e := start(t)
	cs := mcpSession(t, e, e.CreateToken("reader", false, auth.PermItemsRead))
	res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: "capture", Arguments: map[string]any{"body": map[string]any{"text": "nope"}}})
	if err != nil || !res.IsError || !strings.Contains(toolText(res), "items.write") {
		t.Fatalf("read-only token wrote: %v %s", err, toolText(res))
	}
	var n int
	_ = e.App.DB.R.QueryRow(`SELECT count(*) FROM items`).Scan(&n)
	if n != 0 {
		t.Fatal("item created")
	}
}

// TestMCPIfMatchAcceptsUnquotedRevision: if_match takes r1 and "r1" alike; a
// stale revision is still a precondition failure.
func TestMCPIfMatchAcceptsUnquotedRevision(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	cs := mcpSession(t, e, e.CreateToken("assistant", false, auth.PermItemsRead, auth.PermItemsWrite))

	var v view
	callTool(t, cs, "create_view", map[string]any{"body": map[string]any{"name": "Quoting"}}, &v)
	rev := v.Revision
	for _, form := range []func(int64) string{
		func(r int64) string { return "r" + itoa64(r) },
		func(r int64) string { return `"r` + itoa64(r) + `"` },
	} {
		args := map[string]any{"id": v.ID, "if_match": form(rev), "body": map[string]any{"name": "Quoting " + itoa64(rev)}}
		var out view
		callTool(t, cs, "update_view", args, &out)
		if out.Revision != rev+1 {
			t.Fatalf("revision %d after update from %d", out.Revision, rev)
		}
		// The same revision is now stale, in either form.
		res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: "update_view", Arguments: args})
		if err != nil || !res.IsError || !strings.Contains(toolText(res), "412") && !strings.Contains(toolText(res), "precondition") {
			t.Fatalf("stale %v: %v %s", args["if_match"], err, toolText(res))
		}
		rev = out.Revision
	}
	for _, zero := range []string{"r0", `"r0"`} {
		res, _ := cs.CallTool(ctx, &sdk.CallToolParams{Name: "update_view", Arguments: map[string]any{"id": v.ID, "if_match": zero, "body": map[string]any{"name": "zero"}}})
		if !res.IsError || !strings.Contains(toolText(res), "revisions start at r1") {
			t.Fatalf("if_match %s: %s", zero, toolText(res))
		}
	}
	res, _ := cs.CallTool(ctx, &sdk.CallToolParams{Name: "update_view", Arguments: map[string]any{"id": v.ID, "if_match": "nonsense", "body": map[string]any{"name": "x"}}})
	if !res.IsError || !strings.Contains(toolText(res), `for example r3`) {
		t.Fatalf("garbage if_match: %s", toolText(res))
	}
}

// A panic after the response has started (here: a date that is year 10000 in
// UTC cannot be encoded) must fail the tool call, not end the process.
func TestMCPLatePanicKeepsTheServerUp(t *testing.T) {
	e := start(t)
	cs := mcpSession(t, e, e.CreateToken("assistant", false, auth.PermItemsRead, auth.PermItemsWrite))

	call := func(name string, args map[string]any) *sdk.CallToolResult {
		t.Helper()
		res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return res
	}
	res := call("create_item", map[string]any{"body": map[string]any{"title": "late", "due_at": "9999-12-31T23:59:59-10:00"}})
	if !res.IsError || !strings.Contains(toolText(res), `"code":"internal"`) {
		t.Fatalf("create_item: %s", toolText(res))
	}
	call("find_items", map[string]any{}) // returns the saved item, which cannot be encoded either
	callTool(t, cs, "list_views", map[string]any{}, nil)
}
