package mcp

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-x/mcpserver"
	"github.com/go-chi/chi/v5"

	"github.com/aurimasniekis/go-orbit/internal/audit"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/platform/reqmeta"
)

// TestInProcessRequest: a dispatched request is routed from the top, marked as
// MCP and carries the agent's address.
func TestInProcessRequest(t *testing.T) {
	var got *http.Request
	h := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r })
	ctx := context.WithValue(context.Background(), chi.RouteCtxKey, chi.NewRouteContext())
	ctx = reqmeta.With(ctx, reqmeta.Meta{IP: "2001:db8::1", UserAgent: "agent/1"})
	if _, err := InProcess(h).Do(ctx, mcpserver.Request{Method: http.MethodGet, Path: "/items"}); err != nil {
		t.Fatal(err)
	}
	if got.URL.Path != "/api/v1/items" || got.RemoteAddr != "[2001:db8::1]:0" || got.UserAgent() != "agent/1" ||
		audit.Via(got.Context()) != "mcp" || chi.RouteContext(got.Context()) != nil {
		t.Fatalf("%s from %s by %q via %q", got.URL, got.RemoteAddr, got.UserAgent(), audit.Via(got.Context()))
	}
}

// TestInProcessPanic: a handler that panics late still gives a 500 with the
// request id the logs have.
func TestInProcessPanic(t *testing.T) {
	var id string
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id = r.Header.Get("X-Request-ID")
		_, _ = io.WriteString(w, "half")
		panic(http.ErrAbortHandler)
	})
	resp, err := InProcess(h).Do(context.Background(), mcpserver.Request{Method: http.MethodGet, Path: "/items"})
	if err != nil || resp.Status != 500 || id == "" || !strings.Contains(string(resp.Body), `"code":"internal"`) || !strings.Contains(string(resp.Body), id) {
		t.Fatalf("%d %s %v (request %q)", resp.Status, resp.Body, err, id)
	}
}

func TestRemoteMarksTheChannel(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.Header.Clone() }))
	defer srv.Close()
	if _, err := Remote(srv.URL+"/", srv.Client()).Do(context.Background(), mcpserver.Request{Method: http.MethodGet, Path: "/items"}); err != nil {
		t.Fatal(err)
	}
	if got.Get(auth.ViaHeader) != "mcp" {
		t.Fatalf("headers %v", got)
	}
}

// TestTransportErrorsAreProblems: refusals of the SDK and of go-x get Orbit's
// error body; JSON answers of the protocol pass through.
func TestTransportErrorsAreProblems(t *testing.T) {
	for _, tc := range []struct{ name, ct, body, want string }{
		{"plain text", "text/plain; charset=utf-8", "Method Not Allowed\n", `"code":"method_not_allowed"`},
		{"problem without a code", "application/problem+json", `{"status":405,"detail":"no batches"}`, `"detail":"no batches"`},
		{"json-rpc", "application/json", `{"jsonrpc":"2.0"}`, `{"jsonrpc":"2.0"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			problemResponses(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.ct)
				w.Header().Set("Allow", "POST")
				w.WriteHeader(http.StatusMethodNotAllowed)
				_, _ = io.WriteString(w, tc.body)
			})).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
			if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "POST" || !strings.Contains(rec.Body.String(), tc.want) {
				t.Fatalf("%d %v %s", rec.Code, rec.Header(), rec.Body)
			}
		})
	}
}
