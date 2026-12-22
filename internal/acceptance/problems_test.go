package acceptance_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/aurimasniekis/go-orbit/internal/apptest"
	"github.com/aurimasniekis/go-orbit/internal/auth"
)

// problemBody is an error response with every member Orbit sends.
type problemBody struct {
	Type      string
	Title     string
	Status    int
	Code      string
	Detail    string
	RequestID string `json:"request_id"`
	Errors    []struct{ Field, Message string }
	Position  *int
	Retry     int             `json:"retry_after_seconds"`
	Legacy    json.RawMessage `json:"error"`
}

func readProblem(t *testing.T, resp *http.Response) problemBody {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var p problemBody
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatalf("%d %q: %v", resp.StatusCode, b, err)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("Content-Type %q", ct)
	}
	if p.Type != "about:blank" || p.Title != http.StatusText(resp.StatusCode) || p.Status != resp.StatusCode || p.Detail == "" {
		t.Errorf("members %s", b)
	}
	if p.RequestID == "" || p.RequestID != resp.Header.Get("X-Request-ID") {
		t.Errorf("request_id %q, header %q", p.RequestID, resp.Header.Get("X-Request-ID"))
	}
	if cc := resp.Header.Values("Cache-Control"); !slices.Equal(cc, []string{"no-store"}) {
		t.Errorf("Cache-Control %q", cc)
	}
	return p
}

// TestEveryErrorPathIsAProblem goes through each place that answers errors:
// operations, huma, the router, the middleware, plain handlers and the MCP
// endpoint.
func TestEveryErrorPathIsAProblem(t *testing.T) {
	e := start(t)
	reader := e.WithToken(e.CreateToken("reader", false, auth.PermItemsRead))
	writer := e.WithToken(e.CreateToken("writer", false, auth.PermItemsRead, auth.PermItemsWrite))
	nobody := e.NewBrowser()
	it := createItem(t, e.Admin, map[string]any{"title": "Fix the bike"})
	badCSRF := []string{"X-CSRF-Token", "stale"}

	for _, tc := range []struct {
		name         string
		c            *apptest.Client
		method, path string
		body         string
		hdr          []string
		status       int
		code, field  string
	}{
		{"operation", writer, "GET", "/items/itm_none", "", nil, 404, "not_found", ""},
		{"operation, revision", writer, "PATCH", "/items/" + it.ID, `{"title":"x"}`, []string{"If-Match", "r9"}, 412, "revision_mismatch", ""},
		{"operation, no If-Match", writer, "PATCH", "/items/" + it.ID, `{"title":"x"}`, nil, 428, "precondition_required", ""},
		{"bad If-Match", writer, "PATCH", "/items/" + it.ID, `{"title":"x"}`, []string{"If-Match", "3"}, 422, "validation_failed", "header.If-Match"},
		{"bad Idempotency-Key", writer, "POST", "/items", `{"title":"x"}`, []string{"Idempotency-Key", "a b"}, 422, "validation_failed", "header.Idempotency-Key"},
		{"folder parameter", writer, "GET", "/views?folder=nope", "", nil, 422, "validation_failed", "query.folder"},
		{"cursor", writer, "GET", "/items?cursor=nope", "", nil, 422, "validation_failed", "cursor"},
		{"filter", writer, "GET", "/items?filter=status+%3D%3D%3D", "", nil, 422, "invalid_filter", "filter"},
		{"huma, body", writer, "POST", "/items", `{"nope":1}`, nil, 422, "validation_failed", "*"},
		{"huma, parameter", writer, "GET", "/items?limit=501", "", nil, 422, "validation_failed", "limit"},
		{"huma, JSON", writer, "POST", "/items", `{`, nil, 400, "bad_request", "*"},
		{"guard, signed out", nobody, "GET", "/items", "", nil, 401, "unauthenticated", ""},
		{"guard, permission", reader, "POST", "/items", `{"title":"x"}`, nil, 403, "forbidden", ""},
		{"guard, CSRF", e.Admin, "POST", "/items", `{"title":"x"}`, badCSRF, 403, "csrf_invalid", ""},
		{"unknown path", writer, "GET", "/nope", "", nil, 404, "not_found", ""},
		{"unknown method", writer, "PUT", "/items", "", nil, 405, "method_not_allowed", ""},
		{"body limit", writer, "POST", "/items", strings.Repeat(" ", 3<<20), nil, 413, "too_large", ""},
		{"upload, signed out", nobody, "POST", "/attachments", "x", nil, 401, "unauthenticated", ""},
		{"upload, CSRF", e.Admin, "POST", "/attachments", "x", badCSRF, 403, "csrf_invalid", ""},
		{"upload link", nobody, "PUT", "/uploads/orb_up_nope", "x", nil, 404, "upload_link_not_found", ""},
		{"download", writer, "GET", "/attachments/att_none/content", "", nil, 404, "not_found", ""},
		{"stream", nobody, "GET", "/watch", "", nil, 401, "unauthenticated", ""},
		{"MCP, signed out", nobody, "POST", "/mcp", "{}", nil, 401, "unauthenticated", ""},
		{"MCP, method", writer, "GET", "/mcp", "", []string{"Accept", "text/event-stream"}, 405, "method_not_allowed", ""},
		{"MCP, batch", writer, "POST", "/mcp", "[]", []string{"Accept", "application/json, text/event-stream"}, 400, "bad_request", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body io.Reader
			if tc.body != "" {
				body = strings.NewReader(tc.body)
			}
			resp := tc.c.Raw(tc.method, tc.path, body, append([]string{"Content-Type", "application/json"}, tc.hdr...)...)
			p := readProblem(t, resp)
			if resp.StatusCode != tc.status || p.Code != tc.code {
				t.Fatalf("got %d %s (%s), want %d %s", resp.StatusCode, p.Code, p.Detail, tc.status, tc.code)
			}
			switch {
			case tc.field == "*":
			case tc.field == "" && len(p.Errors) != 0, tc.field != "" && (len(p.Errors) != 1 || p.Errors[0].Field != tc.field):
				t.Errorf("errors %+v, want field %q", p.Errors, tc.field)
			}
			if (p.Position != nil) != (tc.code == "invalid_filter") {
				t.Errorf("position %v", p.Position)
			}
			if (len(p.Legacy) > 0) != (tc.code == "csrf_invalid") {
				t.Errorf("error member %s", p.Legacy)
			}
			if tc.status == 405 && resp.Header.Get("Allow") == "" {
				t.Error("no Allow header")
			}
		})
	}

	t.Run("rate limit", func(t *testing.T) {
		for range 200 {
			resp := nobody.Raw("POST", "/auth/sign-in", strings.NewReader(`{"username":"admin","password":"wrong password here"}`), "Content-Type", "application/json")
			p := readProblem(t, resp)
			if resp.StatusCode == 401 && p.Code == "invalid_credentials" {
				continue
			}
			if resp.StatusCode != 429 || p.Code != "rate_limited" || p.Retry < 1 || resp.Header.Get("Retry-After") != itoa64(int64(p.Retry)) {
				t.Fatalf("%d %+v, Retry-After %q", resp.StatusCode, p, resp.Header.Get("Retry-After"))
			}
			return
		}
		t.Fatal("never limited")
	})
}

// TestMCPErrorShape pins the tool error agents read: it did not change with
// the API's error body.
func TestMCPErrorShape(t *testing.T) {
	e := start(t)
	cs := mcpSession(t, e, e.CreateToken("assistant", false, auth.PermItemsRead))
	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: name, Arguments: args})
		if err != nil || !res.IsError {
			t.Fatalf("%s: %v %s", name, err, toolText(res))
		}
		var fromText map[string]map[string]any
		if err := json.Unmarshal([]byte(toolText(res)), &fromText); err != nil {
			t.Fatal(err)
		}
		m, _ := res.StructuredContent.(map[string]any)["error"].(map[string]any)
		if a, b := string(mustJSON(m)), string(mustJSON(fromText["error"])); a != b {
			t.Fatalf("text %s, structured %s", b, a)
		}
		return fromText["error"]
	}

	m := call("find_items", map[string]any{"filter": "status ==="})
	d, _ := m["details"].(map[string]any)
	fields, _ := d["fields"].([]any)
	if m["code"] != "invalid_filter" || m["status"] != 422.0 || m["message"] == "" || !strings.HasPrefix(m["request_id"].(string), "req_") ||
		d["position"] == nil || len(fields) != 1 || fields[0].(map[string]any)["field"] != "filter" {
		t.Errorf("invalid filter: %v", m)
	}
	if m = call("capture", map[string]any{"body": map[string]any{"text": "x"}}); m["code"] != "forbidden" || m["status"] != 403.0 || m["details"] != nil {
		t.Errorf("forbidden: %v", m)
	}
	if m = call("get_item", map[string]any{}); m["code"] != "invalid_arguments" || !strings.HasPrefix(m["message"].(string), "the arguments do not match the tool's input schema: ") {
		t.Errorf("arguments: %v", m)
	}
	if m = call("get_item", map[string]any{"id": "itm_none"}); m["code"] != "not_found" || m["status"] != 404.0 {
		t.Errorf("not found: %v", m)
	}
}

// TestMCPEmptyAnswer: a tool whose operation answers 204 returns an object.
func TestMCPEmptyAnswer(t *testing.T) {
	e := start(t)
	cs := mcpSession(t, e, e.CreateToken("assistant", false, auth.PermItemsRead, auth.PermItemsWrite))
	it := createItem(t, e.Admin, map[string]any{"title": "Bin me"})
	callTool(t, cs, "delete_item", map[string]any{"id": it.ID}, nil)
	var out struct{ OK bool }
	callTool(t, cs, "delete_forever", map[string]any{"id": it.ID}, &out)
	if !out.OK {
		t.Fatal("no ok")
	}
}
