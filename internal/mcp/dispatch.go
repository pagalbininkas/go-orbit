package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"mime"
	"net"
	"net/http"
	"strings"

	"github.com/aurimasniekis/go-x/apperr"
	"github.com/aurimasniekis/go-x/mcpserver"
	"github.com/go-chi/chi/v5"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/aurimasniekis/go-orbit/internal/api"
	"github.com/aurimasniekis/go-orbit/internal/audit"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/platform/reqmeta"
)

// InProcess dispatches to the main HTTP handler without a network hop.
func InProcess(h http.Handler) mcpserver.Dispatcher {
	return inProcess{mcpserver.InProcess(h, mcpserver.WithPathPrefix(api.Prefix), mcpserver.WithRequestHook(func(r *http.Request, _ mcpserver.Request) {
		// Drop the router context of the outer /mcp request so the dispatched
		// request is routed from the top like any other API call.
		ctx := context.WithValue(audit.WithVia(r.Context(), "mcp"), chi.RouteCtxKey, nil)
		if m := reqmeta.From(ctx); m.IP != "" {
			r.RemoteAddr = net.JoinHostPort(m.IP, "0") // audit the agent's real address
			r.Header.Set("User-Agent", m.UserAgent)
		}
		*r = *r.WithContext(ctx)
	}))}
}

// inProcess answers a handler that panicked after its response had started
// like one that panicked before: 500 with a request id. The recover
// middleware has logged it, and re-panicked to drop the connection.
type inProcess struct{ next mcpserver.Dispatcher }

func (d inProcess) Do(ctx context.Context, r mcpserver.Request) (mcpserver.Response, error) {
	id := "req_" + api.RandomID(12)
	r.Header = r.Header.Clone()
	if r.Header == nil {
		r.Header = http.Header{}
	}
	r.Header.Set("X-Request-ID", id)
	resp, err := d.next.Do(ctx, r)
	if err != nil {
		e := api.Internal()
		b, err := json.Marshal(apperr.Problem{Status: e.Status(), Code: apperr.Code(e.Code()), Detail: e.Error(), Extensions: map[string]any{"request_id": id}})
		return mcpserver.Response{Status: e.Status(), Header: http.Header{}, Body: b}, err
	}
	return resp, nil
}

// Remote dispatches over HTTP to the Orbit server at endpoint (stdio mode).
func Remote(endpoint string, client *http.Client) mcpserver.Dispatcher {
	return mcpserver.Remote(strings.TrimRight(endpoint, "/")+api.Prefix, client, mcpserver.WithRequestHook(func(r *http.Request, _ mcpserver.Request) {
		// Record the channel: the server honours this for API tokens only.
		r.Header.Set(auth.ViaHeader, "mcp")
	}))
}

// dispatcher completes API answers for tool results.
type dispatcher struct {
	next mcpserver.Dispatcher
	s    *Server
}

func (d *dispatcher) Do(ctx context.Context, r mcpserver.Request) (mcpserver.Response, error) {
	resp, err := d.next.Do(ctx, r)
	if err != nil {
		return resp, err
	}
	switch {
	case resp.Status < 300 && len(resp.Body) == 0 && !resp.Truncated:
		resp.Body = []byte(`{"ok":true}`) // 204: agents get an object from every tool
	case resp.Status == http.StatusForbidden && r.Tool != "":
		var p apperr.Problem
		if json.Unmarshal(resp.Body, &p) == nil && p.Code == "forbidden" {
			if c := d.s.scopeChallenge(ctx, d.s.ops[r.Tool].Permission); c != "" {
				resp.Header = resp.Header.Clone()
				resp.Header.Set("WWW-Authenticate", c)
			}
		}
	}
	return resp, nil
}

// errorResult is the tool error for a problem document:
// {"error":{code,message,status,request_id,details}}, where details holds
// fields and the other members (position, expressions, current_etag, …).
// Other bodies get go-x's default mapping.
func errorResult(_ mcpserver.Tool, r mcpserver.Response) *sdk.CallToolResult {
	var p apperr.Problem
	if json.Unmarshal(r.Body, &p) != nil || p.Code == "" {
		return nil
	}
	extra := map[string]any{"status": r.Status}
	details := map[string]any{}
	if len(p.Errors) > 0 {
		details["fields"] = p.Errors
	}
	for k, v := range p.Extensions {
		if k == "request_id" {
			extra[k] = v
			continue
		}
		details[k] = v
	}
	if len(details) > 0 {
		extra["details"] = details
	}
	res := mcpserver.ErrorResult(string(p.Code), p.Detail, extra)
	if c := r.Header.Values("WWW-Authenticate"); len(c) > 0 {
		res.Meta = sdk.Meta{"mcp/www_authenticate": c}
	}
	return res
}

// problemResponses gives the refusals of the MCP transport (plain text from
// the SDK, problem documents without a code from go-x) the body every other
// Orbit error has. JSON answers are the protocol's own and pass through.
func problemResponses(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pw := &problemWriter{ResponseWriter: w}
		next.ServeHTTP(pw, r)
		if pw.status == 0 {
			return
		}
		msg := strings.TrimSpace(pw.body.String())
		var p apperr.Problem
		if json.Unmarshal(pw.body.Bytes(), &p) == nil && p.Detail != "" {
			msg = p.Detail
		}
		if msg == "" {
			msg = http.StatusText(pw.status)
		}
		w.Header().Del("Content-Length")
		api.WriteError(w, r, api.Errorf(pw.status, api.CodeForStatus(pw.status), msg))
	})
}

// problemWriter holds back an error response that is not JSON.
type problemWriter struct {
	http.ResponseWriter
	wrote  bool
	status int // of the held response, or 0
	body   bytes.Buffer
}

func (w *problemWriter) WriteHeader(status int) {
	if w.wrote {
		return
	}
	if status >= 200 {
		w.wrote = true
	}
	if ct, _, _ := mime.ParseMediaType(w.Header().Get("Content-Type")); status >= 400 && ct != "application/json" {
		w.status = status
		return
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *problemWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	if w.status != 0 {
		return w.body.Write(b)
	}
	return w.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the connection.
func (w *problemWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
