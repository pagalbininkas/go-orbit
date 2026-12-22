// Package mcp exposes the Management API to AI agents over the Model Context
// Protocol.
//
// Tools are generated from the API's operation registry: every operation
// marked with an MCP class becomes a tool whose input schema is derived from
// the published OpenAPI document. A tool call is validated against that schema
// and then dispatched as an ordinary API request carrying the caller's bearer
// token, so validation, grants, request limits and audit are exactly those of
// the HTTP API; no tool bypasses them. State-changing calls are audited with
// the token identity and channel "mcp".
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"
	"github.com/google/jsonschema-go/jsonschema"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/aurimasniekis/go-orbit/internal/api"
	"github.com/aurimasniekis/go-orbit/internal/audit"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/obs"
	"github.com/aurimasniekis/go-orbit/internal/platform/ratelimit"
	"github.com/aurimasniekis/go-orbit/internal/platform/reqmeta"
)

// Dispatcher performs one API request and returns status and body.
type Dispatcher interface {
	Do(ctx context.Context, method, path string, query url.Values, body []byte, headers http.Header) (int, []byte, error)
}

// InProcess dispatches to the main HTTP handler without a network hop.
type InProcess struct{ Handler http.Handler }

// Do implements Dispatcher.
func (d InProcess) Do(ctx context.Context, method, path string, query url.Values, body []byte, headers http.Header) (status int, resp []byte, err error) {
	u := api.Prefix + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	// Drop the router context of the outer /mcp request so the dispatched
	// request is routed from the top like any other API call.
	ctx = context.WithValue(ctx, chi.RouteCtxKey, nil)
	req := httptest.NewRequestWithContext(audit.WithVia(ctx, "mcp"), method, u, bytes.NewReader(body))
	req.Header = cloneHeader(headers)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if m := reqmeta.From(ctx); m.IP != "" {
		req.RemoteAddr = net.JoinHostPort(m.IP, "0") // audit the agent's real address
		req.Header.Set("User-Agent", m.UserAgent)
	}
	rec := httptest.NewRecorder()
	// A handler that panics after its response has started is re-panicked
	// with http.ErrAbortHandler (the recover middleware has logged it). Only
	// net/http's server catches that; here it would end the process.
	defer func() {
		if recover() != nil {
			e := api.Internal()
			e.ErrorBody.Error.RequestID = rec.Header().Get("X-Request-ID")
			status = e.Status()
			resp, err = json.Marshal(e.ErrorBody)
		}
	}()
	d.Handler.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes(), nil
}

// cloneHeader copies h; a nil h gives an empty header (Header.Clone returns
// nil for nil, and setting a value on it would panic).
func cloneHeader(h http.Header) http.Header {
	if h == nil {
		return http.Header{}
	}
	return h.Clone()
}

// Remote dispatches over HTTP to a Orbit server (stdio mode).
type Remote struct {
	Endpoint string
	Client   *http.Client
}

// Do implements Dispatcher.
func (d Remote) Do(ctx context.Context, method, path string, query url.Values, body []byte, headers http.Header) (int, []byte, error) {
	u := strings.TrimRight(d.Endpoint, "/") + api.Prefix + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header = cloneHeader(headers)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// Record the channel: the server honours this for API tokens only.
	req.Header.Set(auth.ViaHeader, "mcp")
	resp, err := d.Client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("orbit server unreachable")
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	return resp.StatusCode, b, err
}

// Options configure the server.
type Options struct {
	Version string
	// Summary returns a non-secret configuration summary resource.
	Summary func(ctx context.Context) any
	Metrics *obs.Metrics
	// CallsPerMinute bounds tool calls per token (default 120).
	CallsPerMinute int
	Now            func() time.Time
	// OAuth is set when MCP clients may connect with OAuth (mcp.oauth.enabled).
	OAuth *OAuthOptions
}

// OAuthOptions describe the protected resource for OAuth clients.
type OAuthOptions struct {
	// ResourceMetadata is the URL of the RFC 9728 protected resource
	// metadata document for the MCP endpoint.
	ResourceMetadata string
	// Scopes are the scopes_supported of that document (mcp.oauth.scopes).
	Scopes []string
}

// Server builds MCP servers for the API.
type Server struct {
	tools    []*tool
	dispatch Dispatcher
	o        Options
	limiter  *ratelimit.Bucket
}

type tool struct {
	op       api.Op
	def      *sdk.Tool
	resolved *jsonschema.Resolved
	params   map[string]string // name -> in (path|query|header)
	headers  map[string]string // argument name -> HTTP header name
	hasBody  bool
}

// New derives tools from the registered operations and the OpenAPI document.
func New(a *api.API, d Dispatcher, o Options) (*Server, error) {
	if o.CallsPerMinute <= 0 {
		o.CallsPerMinute = 120
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	doc, err := openAPIMap(a.Huma.OpenAPI())
	if err != nil {
		return nil, err
	}
	s := &Server{dispatch: d, o: o, limiter: ratelimit.New(o.CallsPerMinute, o.CallsPerMinute/2, o.Now)}
	for _, op := range a.Ops {
		if op.MCP == api.MCPNone {
			continue
		}
		t, err := buildTool(doc, op)
		if err != nil {
			return nil, fmt.Errorf("mcp tool %s: %w", op.ID, err)
		}
		if o.OAuth != nil {
			t.def.Meta = securitySchemes(op.Permission)
		}
		s.tools = append(s.tools, t)
	}
	sort.Slice(s.tools, func(i, j int) bool { return s.tools[i].def.Name < s.tools[j].def.Name })
	return s, nil
}

// Tools returns the tool definitions (documentation, tests).
func (s *Server) Tools() []*sdk.Tool {
	out := make([]*sdk.Tool, len(s.tools))
	for i, t := range s.tools {
		out[i] = t.def
	}
	return out
}

func openAPIMap(o *huma.OpenAPI) (map[string]any, error) {
	b, err := json.Marshal(o)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	return m, json.Unmarshal(b, &m)
}

func buildTool(doc map[string]any, op api.Op) (*tool, error) {
	paths, _ := doc["paths"].(map[string]any)
	item, _ := paths[op.Path].(map[string]any)
	o, _ := item[strings.ToLower(op.Method)].(map[string]any)
	if o == nil {
		return nil, fmt.Errorf("operation not in document")
	}
	t := &tool{op: op, params: map[string]string{}, headers: map[string]string{}}
	props := map[string]any{}
	var required []any
	refs := map[string]bool{}
	params, _ := o["parameters"].([]any)
	for _, p := range params {
		pm, _ := p.(map[string]any)
		name, _ := pm["name"].(string)
		in, _ := pm["in"].(string)
		if in == "cookie" {
			continue
		}
		key := name
		if in == "header" {
			// Headers a tool may carry, as snake_case arguments.
			switch {
			case strings.EqualFold(name, "If-Match"):
				key = "if_match"
			case strings.EqualFold(name, "Idempotency-Key"):
				key = "idempotency_key"
			default:
				continue
			}
			t.headers[key] = name
		}
		sch, _ := pm["schema"].(map[string]any)
		if sch == nil {
			sch = map[string]any{"type": "string"}
		}
		sch = rewriteRefs(sch, refs).(map[string]any)
		if d, ok := pm["description"].(string); ok && d != "" {
			sch["description"] = d
		}
		if key == "if_match" {
			sch["description"] = "Revision you read, with or without quotes (r3 or \"r3\"). Omit or use * to overwrite regardless of concurrent changes."
		}
		props[key] = sch
		t.params[key] = in
		if req, _ := pm["required"].(bool); req && in != "header" {
			required = append(required, key)
		}
	}
	if rb, ok := o["requestBody"].(map[string]any); ok {
		content, _ := rb["content"].(map[string]any)
		if js, ok := content["application/json"].(map[string]any); ok {
			sch, _ := js["schema"].(map[string]any)
			props["body"] = rewriteRefs(sch, refs)
			t.hasBody = true
			if req, _ := rb["required"].(bool); req {
				required = append(required, "body")
			}
		}
	}
	schema := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		schema["required"] = required
	}
	if defs := collectDefs(doc, refs); len(defs) > 0 {
		schema["$defs"] = defs
	}
	b, _ := json.Marshal(schema)
	var js jsonschema.Schema
	if err := json.Unmarshal(b, &js); err != nil {
		return nil, err
	}
	res, err := js.Resolve(nil)
	if err != nil {
		return nil, fmt.Errorf("resolve schema: %w", err)
	}
	t.resolved = res
	readOnly := op.MCP == api.MCPRead
	destructive := op.MCP == api.MCPDestructive
	desc := strings.TrimSpace(op.Summary + ". " + op.Description)
	switch op.MCP {
	case api.MCPRead:
		desc = "[read-only] " + desc
	case api.MCPWrite:
		desc = "[changes data] " + desc
	case api.MCPDestructive:
		desc = "[DESTRUCTIVE — removes or reverses data] " + desc
	}
	desc += fmt.Sprintf(" Requires the %s permission.", op.Permission)
	t.def = &sdk.Tool{Name: op.MCPName, Title: op.Summary, Description: desc, InputSchema: schema,
		Annotations: &sdk.ToolAnnotations{Title: op.Summary, ReadOnlyHint: readOnly, DestructiveHint: &destructive, IdempotentHint: readOnly}}
	return t, nil
}

// securitySchemes declares per tool that it needs an OAuth token with the
// operation's permission as scope (the _meta.securitySchemes clients such as
// ChatGPT read). Pseudo permissions (any signed-in caller) need no scope.
func securitySchemes(perm auth.Permission) sdk.Meta {
	scopes := []string{}
	if auth.ValidPermission(perm) {
		scopes = append(scopes, string(perm))
	}
	return sdk.Meta{"securitySchemes": []any{map[string]any{"type": "oauth2", "scopes": scopes}}}
}

// rewriteRefs points OpenAPI component refs at local $defs and records them.
func rewriteRefs(v any, refs map[string]bool) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			if k == "$ref" {
				if s, ok := val.(string); ok && strings.HasPrefix(s, "#/components/schemas/") {
					name := strings.TrimPrefix(s, "#/components/schemas/")
					refs[name] = true
					out[k] = "#/$defs/" + name
					continue
				}
			}
			out[k] = rewriteRefs(val, refs)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = rewriteRefs(e, refs)
		}
		return out
	}
	return v
}

func collectDefs(doc map[string]any, refs map[string]bool) map[string]any {
	comps, _ := doc["components"].(map[string]any)
	schemas, _ := comps["schemas"].(map[string]any)
	defs := map[string]any{}
	for len(refs) > 0 {
		next := map[string]bool{}
		for name := range refs {
			if _, done := defs[name]; done {
				continue
			}
			found := map[string]bool{}
			defs[name] = rewriteRefs(schemas[name], found)
			for n := range found {
				if _, done := defs[n]; !done {
					next[n] = true
				}
			}
		}
		refs = next
	}
	return defs
}

// MCPServer returns an SDK server with every tool and resource, acting with
// the bearer token taken from the request (HTTP) or fixed token (stdio).
func (s *Server) MCPServer(fixedToken string) *sdk.Server {
	srv := sdk.NewServer(&sdk.Implementation{Name: "orbit", Title: "Orbit", Version: s.o.Version}, &sdk.ServerOptions{
		Instructions: "Orbit is the user's personal life-capture app: tasks, reminders, groceries, travel, notes and ideas, each an item with " +
			"labels (key=value custom fields), tags, mentions, dates, a place and attachments. Use capture to save free text " +
			"(\"Buy milk #groceries store=lidl\"), find_items to search (filter expressions, full-text q, view slugs such as inbox or today, " +
			"near=lat,lng,radius_m) and create_upload to add a file (it returns a one-time URL and a curl command that sends the file from your shell; " +
			"attach with base64 or a public URL is only for files of a few KB). Read orbit://label-keys first and reuse existing label " +
			"keys, values and tags. Items you create land in the user's Inbox for review. Read tools are safe; tools marked [changes data] or " +
			"[DESTRUCTIVE] modify the user's records, so confirm intent before deleting.",
	})
	for _, t := range s.tools {
		srv.AddTool(t.def, func(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			token := fixedToken
			if req.Extra != nil && req.Extra.Header != nil {
				if h := req.Extra.Header.Get("Authorization"); h != "" {
					token = strings.TrimPrefix(h, "Bearer ")
				}
			}
			return s.call(ctx, t, token, req.Params.Arguments), nil
		})
	}
	s.addResources(srv, fixedToken)
	return srv
}

func errResult(code, msg string, extra map[string]any) *sdk.CallToolResult {
	body := map[string]any{"error": map[string]any{"code": code, "message": msg}}
	for k, v := range extra {
		body["error"].(map[string]any)[k] = v
	}
	b, _ := json.Marshal(body)
	return &sdk.CallToolResult{IsError: true, Content: []sdk.Content{&sdk.TextContent{Text: string(b)}}, StructuredContent: body}
}

func (s *Server) call(ctx context.Context, t *tool, token string, raw json.RawMessage) *sdk.CallToolResult {
	outcome := "ok"
	defer func() {
		if s.o.Metrics != nil {
			s.o.Metrics.MCPCalls.WithLabelValues(t.def.Name, outcome).Inc()
		}
	}()
	if ok, wait := s.limiter.Allow(limiterKey(ctx, token)); !ok {
		outcome = "rate_limited"
		return errResult("rate_limited", fmt.Sprintf("too many tool calls; retry in %s", wait.Round(time.Second)), nil)
	}
	var args map[string]any
	if len(raw) == 0 || string(raw) == "null" {
		args = map[string]any{}
	} else if err := json.Unmarshal(raw, &args); err != nil {
		outcome = "invalid"
		return errResult("invalid_arguments", "arguments must be a JSON object", nil)
	}
	if err := t.resolved.Validate(args); err != nil {
		outcome = "invalid"
		return errResult("invalid_arguments", "the arguments do not match the tool's input schema: "+err.Error(), nil)
	}
	path := t.op.Path
	q := url.Values{}
	hdr := http.Header{}
	hdr.Set("Authorization", "Bearer "+token)
	hdr.Set("Accept", "application/json")
	for name, in := range t.params {
		v, ok := args[name]
		if !ok {
			continue
		}
		sv := fmt.Sprint(v)
		switch in {
		case "path":
			path = strings.ReplaceAll(path, "{"+name+"}", url.PathEscape(sv))
		case "query":
			q.Set(name, sv)
		case "header":
			hdr.Set(t.headers[name], sv)
		}
	}
	if _, ok := t.params["if_match"]; ok && hdr.Get("If-Match") == "" {
		hdr.Set("If-Match", "*")
	}
	var body []byte
	if t.hasBody {
		b := args["body"]
		if b == nil {
			b = map[string]any{}
		}
		body, _ = json.Marshal(b)
	}
	status, resp, err := s.dispatch.Do(ctx, t.op.Method, path, q, body, hdr)
	if err != nil {
		outcome = "error"
		return errResult("unavailable", err.Error(), nil)
	}
	var parsed any
	if len(resp) > 0 {
		_ = json.Unmarshal(resp, &parsed)
	}
	if status >= 400 {
		outcome = "error"
		if status == http.StatusForbidden || status == http.StatusUnauthorized {
			outcome = "denied"
		}
		if m, ok := parsed.(map[string]any); ok {
			if e, ok := m["error"].(map[string]any); ok {
				code, _ := e["code"].(string)
				msg, _ := e["message"].(string)
				extra := map[string]any{"status": status}
				if d, ok := e["details"]; ok {
					extra["details"] = d
				}
				if rid, ok := e["request_id"]; ok {
					extra["request_id"] = rid
				}
				res := errResult(code, msg, extra)
				if status == http.StatusForbidden && code == "forbidden" {
					res.Meta = s.scopeChallenge(ctx, t.op.Permission)
				}
				return res
			}
		}
		return errResult("error", http.StatusText(status), map[string]any{"status": status})
	}
	if parsed == nil {
		parsed = map[string]any{"ok": true}
	}
	text, _ := json.Marshal(parsed)
	return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: string(text)}}, StructuredContent: parsed}
}

// scopeChallenge answers a permission denial of an OAuth caller with the
// MCP scope challenge (insufficient_scope) in _meta["mcp/www_authenticate"],
// so the client can ask the user to approve the missing permission. It asks
// for the permissions the token holds plus the missing one, so approving
// does not lose any. There is no challenge for other callers, or when
// approving again cannot help: the permission is not offered to apps, or
// the user's role does not hold it.
func (s *Server) scopeChallenge(ctx context.Context, perm auth.Permission) sdk.Meta {
	p := auth.FromContext(ctx)
	if s.o.OAuth == nil || p.AuthMethod != "oauth" || p.Can(perm) || !slices.Contains(s.o.OAuth.Scopes, string(perm)) ||
		!slices.Contains(auth.RolePermissions(p.Role), perm) {
		return nil
	}
	scopes := []string{string(perm)}
	for _, held := range p.PermissionList() {
		if !slices.Contains(scopes, string(held)) {
			scopes = append(scopes, string(held))
		}
	}
	slices.Sort(scopes)
	challenge := fmt.Sprintf(`Bearer error="insufficient_scope", scope="%s", resource_metadata="%s", error_description="this tool needs the %s permission, which was not granted to this app"`,
		strings.Join(scopes, " "), s.o.OAuth.ResourceMetadata, perm)
	return sdk.Meta{"mcp/www_authenticate": []string{challenge}}
}

// limiterKey bounds tool calls per OAuth grant (its access tokens rotate)
// or per API token.
func limiterKey(ctx context.Context, token string) string {
	if p := auth.FromContext(ctx); p.AuthMethod == "oauth" && p.TokenID != "" {
		return "g:" + p.TokenID
	}
	return "t:" + tokenKey(token)
}

func tokenKey(tok string) string {
	if len(tok) > 13 {
		return tok[:13] // orb_<prefix>: identifies the token without the secret
	}
	return tok
}

func (s *Server) addResources(srv *sdk.Server, fixedToken string) {
	get := func(ctx context.Context, req *sdk.ReadResourceRequest, path string) (*sdk.ReadResourceResult, error) {
		token := fixedToken
		if req.Extra != nil && req.Extra.Header != nil {
			if h := req.Extra.Header.Get("Authorization"); h != "" {
				token = strings.TrimPrefix(h, "Bearer ")
			}
		}
		hdr := http.Header{}
		hdr.Set("Authorization", "Bearer "+token)
		status, body, err := s.dispatch.Do(ctx, http.MethodGet, path, nil, nil, hdr)
		if err != nil {
			return nil, err
		}
		if status >= 400 {
			return nil, fmt.Errorf("reading %s failed with HTTP %d: %s", path, status, body)
		}
		return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{{URI: req.Params.URI, MIMEType: "application/json", Text: string(body)}}}, nil
	}
	srv.AddResource(&sdk.Resource{URI: "orbit://label-keys", Name: "label-keys", Title: "Label keys and their values", MIMEType: "application/json",
		Description: "Every label key (custom field) with its display name, type, defined values and the values in use with counts. " +
			"Read it before labelling items so you reuse existing keys and values. Needs items.read."},
		func(ctx context.Context, r *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
			return get(ctx, r, "/label-keys?include_values=true")
		})
	srv.AddResource(&sdk.Resource{URI: "orbit://views", Name: "views", Title: "Saved views", MIMEType: "application/json",
		Description: "The built-in views (inbox, today, upcoming, anytime) and the user's custom views with their filters and item counts. " +
			"Pass a slug as find_items view=… to list a view's items. Needs items.read."},
		func(ctx context.Context, r *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
			return get(ctx, r, "/views")
		})
	srv.AddResource(&sdk.Resource{URI: "orbit://view-folders", Name: "view-folders", Title: "View folders", MIMEType: "application/json",
		Description: "The user's folders of views, flat and in tree order, with parent_id, depth and view_count. Views carry a folder_id. " +
			"Move things with arrange_views. Needs items.read."},
		func(ctx context.Context, r *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
			return get(ctx, r, "/view-folders")
		})
	srv.AddResource(&sdk.Resource{URI: "orbit://people", Name: "people", Title: "People and webhook personas", MIMEType: "application/json",
		Description: "Everyone you can @mention: users' persons and webhook personas, with handles, display names and kinds. Mention a " +
			"handle (@handle in capture text, or the mentions field) to share an item with a user or send it to a persona. Needs items.read."},
		func(ctx context.Context, r *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
			return get(ctx, r, "/people")
		})
	if s.o.Summary != nil {
		srv.AddResource(&sdk.Resource{URI: "orbit://summary", Name: "summary", Title: "Configuration summary", MIMEType: "application/json",
			Description: "Version, timezone and which integrations are enabled. Contains no secrets."},
			func(ctx context.Context, r *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
				if _, err := get(ctx, r, "/session"); err != nil {
					return nil, err
				}
				b, _ := json.MarshalIndent(s.o.Summary(ctx), "", "  ")
				return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{{URI: r.Params.URI, MIMEType: "application/json", Text: string(b)}}}, nil
			})
	}
}

// HTTPHandler serves streamable HTTP MCP. It requires an API token or, when
// OAuth is enabled, an OAuth access token; browser sessions are refused so
// agents always act with explicit, limited grants. With OAuth enabled the
// 401 challenge names the protected resource metadata and the scopes
// (RFC 9728 §5.1, RFC 6750 §3), and error="invalid_token" when a Bearer token
// was sent but not accepted. Only this endpoint sends WWW-Authenticate: an
// OAuth token on any other API route is anonymous there and gets the plain
// error envelope (docs/DECISIONS.md).
func (s *Server) HTTPHandler(isToken func(*http.Request) bool) http.Handler {
	srv := s.MCPServer("")
	h := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return srv }, &sdk.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isToken(r) {
			if s.o.OAuth == nil {
				w.Header().Set("WWW-Authenticate", `Bearer realm="orbit"`)
				api.WriteError(w, r, api.Errorf(http.StatusUnauthorized, "unauthenticated", "MCP requires an API token: send Authorization: Bearer orb_…"))
				return
			}
			// error="invalid_token" only when a Bearer token was sent and refused
			// (RFC 6750 §3.1); other schemes and no credentials get no error code.
			w.Header().Set("WWW-Authenticate", s.authChallenge(strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ")))
			api.WriteError(w, r, api.Errorf(http.StatusUnauthorized, "unauthenticated",
				"MCP requires an access token: connect with OAuth, or send an API token as Authorization: Bearer orb_…"))
			return
		}
		h.ServeHTTP(w, r)
	})
}

// authChallenge is the WWW-Authenticate value of a 401 with OAuth enabled.
func (s *Server) authChallenge(invalid bool) string {
	c := "Bearer "
	if invalid {
		c += `error="invalid_token", error_description="the access token is invalid, expired or revoked", `
	}
	return c + fmt.Sprintf(`resource_metadata="%s", scope="%s"`, s.o.OAuth.ResourceMetadata, strings.Join(s.o.OAuth.Scopes, " "))
}

// RunStdio serves MCP over standard input/output with a fixed token.
func (s *Server) RunStdio(ctx context.Context, token string) error {
	return s.MCPServer(token).Run(ctx, &sdk.StdioTransport{})
}

// Markdown renders the tool reference (docs/reference/mcp-tools.md).
func (s *Server) Markdown() string {
	var b strings.Builder
	b.WriteString("# MCP tools\n\nGenerated by `orbit mcp tools`; kept in sync by a test. Every tool calls the Management API with your token,\n")
	b.WriteString("so it needs the listed permission. Arguments are the operation's path and query parameters plus `body` for the request body.\n\n")
	b.WriteString("| Tool | Kind | Permission | Description |\n|---|---|---|---|\n")
	for _, t := range s.tools {
		kind := map[api.MCPExposure]string{api.MCPRead: "read", api.MCPWrite: "write", api.MCPDestructive: "**destructive**"}[t.op.MCP]
		desc := strings.ReplaceAll(strings.TrimSpace(t.op.Summary+". "+t.op.Description), "|", "\\|")
		desc = strings.ReplaceAll(desc, "\n", " ")
		fmt.Fprintf(&b, "| `%s` | %s | `%s` | %s |\n", t.def.Name, kind, t.op.Permission, desc)
	}
	b.WriteString("\nResources: `orbit://label-keys`, `orbit://views`, `orbit://view-folders`, `orbit://people`, `orbit://summary` (read-only, no secrets).\n")
	return b.String()
}
