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
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/aurimasniekis/go-x/mcpserver"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/aurimasniekis/go-orbit/internal/api"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/obs"
	"github.com/aurimasniekis/go-orbit/internal/platform/ratelimit"
)

// Options configure the server.
type Options struct {
	Version string
	// Summary returns a non-secret configuration summary resource.
	Summary func(ctx context.Context) any
	Metrics *obs.Metrics
	// CallsPerMinute bounds tool calls per token (default 120).
	CallsPerMinute int
	Now            func() time.Time
	// Token is the API token of a stdio server. Over HTTP every call carries
	// its caller's own token.
	Token string
	// Logger records why a call did not reach the API; nil is silent.
	Logger *slog.Logger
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

// Server is the MCP server of the API.
type Server struct {
	srv      *mcpserver.Server
	dispatch mcpserver.Dispatcher
	ops      map[string]api.Op // by tool name
	o        Options
}

// New derives tools from the registered operations and the OpenAPI document.
// d performs the calls (InProcess or Remote); it may be nil when the server
// only describes its tools.
func New(a *api.API, d mcpserver.Dispatcher, o Options) (*Server, error) {
	if o.CallsPerMinute <= 0 {
		o.CallsPerMinute = 120
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	s := &Server{ops: map[string]api.Op{}, o: o}
	s.dispatch = &dispatcher{next: d, s: s}
	for _, op := range a.Ops {
		if op.MCP != api.MCPNone {
			s.ops[op.MCPName] = op
		}
	}
	doc, err := json.Marshal(a.Huma.OpenAPI())
	if err != nil {
		return nil, err
	}
	tools, err := mcpserver.FromOpenAPI(doc, mcpserver.WithPermissionExtension("x-permission"))
	if err != nil {
		return nil, fmt.Errorf("mcp tools: %w", err)
	}
	for i := range tools {
		t := &tools[i]
		// Some tools reach other servers (webhooks, calendars, link previews);
		// without a class for them, none claims not to.
		t.OpenWorld = true
		if p := t.InputSchema.Properties["if_match"]; p != nil {
			p.Description = "Revision you read, with or without quotes (r3 or \"r3\"). Omit or use * to overwrite regardless of concurrent changes."
		}
		if o.OAuth != nil {
			t.Meta = securitySchemes(auth.Permission(t.Permission))
		}
	}
	opts := []mcpserver.Option{
		mcpserver.WithInstructions(instructions),
		mcpserver.WithDefaultIfMatch("*"),
		mcpserver.WithCredentials(func(_ context.Context, req *sdk.CallToolRequest) http.Header { return s.credentials(req.GetExtra()) }),
		mcpserver.WithLimiter(ratelimit.New(o.CallsPerMinute, o.CallsPerMinute/2, o.Now), func(ctx context.Context, req *sdk.CallToolRequest) string {
			return limiterKey(ctx, s.token(req.GetExtra()))
		}),
		mcpserver.WithErrorMapper(errorResult),
		mcpserver.WithClock(o.Now),
	}
	if o.Metrics != nil {
		opts = append(opts, mcpserver.WithObserver(func(_ context.Context, c mcpserver.CallInfo) {
			outcome := c.Outcome
			if outcome == mcpserver.OutcomeUnavailable {
				outcome = mcpserver.OutcomeError
			}
			o.Metrics.MCPCalls.WithLabelValues(c.Tool, string(outcome)).Inc()
		}))
	}
	if o.Logger != nil {
		opts = append(opts, mcpserver.WithLogger(o.Logger))
	}
	for _, r := range resources {
		opts = append(opts, mcpserver.WithResource(r))
	}
	s.srv, err = mcpserver.New(&sdk.Implementation{Name: "orbit", Title: "Orbit", Version: o.Version}, tools, s.dispatch, opts...)
	if err != nil {
		return nil, err
	}
	if o.Summary != nil {
		s.addSummary()
	}
	return s, nil
}

const instructions = "Orbit is the user's personal life-capture app: tasks, reminders, groceries, travel, notes and ideas, each an item with " +
	"labels (key=value custom fields), tags, mentions, dates, a place and attachments. Use capture to save free text " +
	"(\"Buy milk #groceries store=lidl\"), find_items to search (filter expressions, full-text q, view slugs such as inbox or today, " +
	"near=lat,lng,radius_m) and create_upload to add a file (it returns a one-time URL and a curl command that sends the file from your shell; " +
	"attach with base64 or a public URL is only for files of a few KB). Read orbit://label-keys first and reuse existing label " +
	"keys, values and tags. Items you create land in the user's Inbox for review. Read tools are safe; tools marked [changes data] or " +
	"[DESTRUCTIVE] modify the user's records, so confirm intent before deleting."

// MCP returns the SDK server, to serve over any transport.
func (s *Server) MCP() *sdk.Server { return s.srv.MCP() }

// Tools returns the tools (documentation, tests).
func (s *Server) Tools() []mcpserver.Tool { return s.srv.Tools() }

// token is the caller's bearer token, or the fixed one of a stdio server.
func (s *Server) token(x *sdk.RequestExtra) string {
	if x != nil && x.Header != nil {
		if h := x.Header.Get("Authorization"); h != "" {
			return strings.TrimPrefix(h, "Bearer ")
		}
	}
	return s.o.Token
}

func (s *Server) credentials(x *sdk.RequestExtra) http.Header {
	return http.Header{"Authorization": {"Bearer " + s.token(x)}}
}

// securitySchemes declares per tool that it needs an OAuth token with the
// operation's permission as scope (the _meta.securitySchemes clients such as
// ChatGPT read). Pseudo permissions (any signed-in caller) need no scope.
func securitySchemes(perm auth.Permission) map[string]any {
	scopes := []string{}
	if auth.ValidPermission(perm) {
		scopes = append(scopes, string(perm))
	}
	return map[string]any{"securitySchemes": []any{map[string]any{"type": "oauth2", "scopes": scopes}}}
}

// scopeChallenge is the challenge (insufficient_scope) for a permission
// denial of an OAuth caller, which its tool result carries in
// _meta["mcp/www_authenticate"], so the client can ask the user to approve the missing permission. It asks
// for the permissions the token holds plus the missing one, so approving
// does not lose any. It is "" for other callers, or when
// approving again cannot help: the permission is not offered to apps, or
// the user's role does not hold it.
func (s *Server) scopeChallenge(ctx context.Context, perm auth.Permission) string {
	p := auth.FromContext(ctx)
	if s.o.OAuth == nil || p.AuthMethod != "oauth" || p.Can(perm) || !slices.Contains(s.o.OAuth.Scopes, string(perm)) ||
		!slices.Contains(auth.RolePermissions(p.Role), perm) {
		return ""
	}
	scopes := []string{string(perm)}
	for _, held := range p.PermissionList() {
		if !slices.Contains(scopes, string(held)) {
			scopes = append(scopes, string(held))
		}
	}
	slices.Sort(scopes)
	return fmt.Sprintf(`Bearer error="insufficient_scope", scope="%s", resource_metadata="%s", error_description="this tool needs the %s permission, which was not granted to this app"`,
		strings.Join(scopes, " "), s.o.OAuth.ResourceMetadata, perm)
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

// resources are read with the caller's credentials like any API request.
var resources = []mcpserver.Resource{
	{URI: "orbit://label-keys", Name: "label-keys", Title: "Label keys and their values",
		Description: "Every label key (custom field) with its display name, type, defined values and the values in use with counts. " +
			"Read it before labelling items so you reuse existing keys and values. Needs items.read.",
		Path: "/label-keys", Query: url.Values{"include_values": {"true"}}},
	{URI: "orbit://views", Name: "views", Title: "Saved views",
		Description: "The built-in views (inbox, today, upcoming, anytime) and the user's custom views with their filters and item counts. " +
			"Pass a slug as find_items view=… to list a view's items. Needs items.read.",
		Path: "/views"},
	{URI: "orbit://view-folders", Name: "view-folders", Title: "View folders",
		Description: "The user's folders of views, flat and in tree order, with parent_id, depth and view_count. Views carry a folder_id. " +
			"Move things with arrange_views. Needs items.read.",
		Path: "/view-folders"},
	{URI: "orbit://people", Name: "people", Title: "People and webhook personas",
		Description: "Everyone you can @mention: users' persons and webhook personas, with handles, display names and kinds. Mention a " +
			"handle (@handle in capture text, or the mentions field) to share an item with a user or send it to a persona. Needs items.read.",
		Path: "/people"},
}

// addSummary adds the one resource that is not an API answer. It reads the
// session first, so only a valid token sees it.
func (s *Server) addSummary() {
	s.MCP().AddResource(&sdk.Resource{URI: "orbit://summary", Name: "summary", Title: "Configuration summary", MIMEType: "application/json",
		Description: "Version, timezone and which integrations are enabled. Contains no secrets."},
		func(ctx context.Context, r *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
			resp, err := s.dispatch.Do(ctx, mcpserver.Request{Method: http.MethodGet, Path: "/session", Header: s.credentials(r.GetExtra())})
			if err != nil {
				return nil, fmt.Errorf("reading %s: the API request did not complete", r.Params.URI)
			}
			if resp.Status >= 400 {
				return nil, fmt.Errorf("reading %s failed with HTTP %d", r.Params.URI, resp.Status)
			}
			b, _ := json.MarshalIndent(s.o.Summary(ctx), "", "  ")
			return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{{URI: r.Params.URI, MIMEType: "application/json", Text: string(b)}}}, nil
		})
}

// HTTPHandler serves streamable HTTP MCP. It requires an API token or, when
// OAuth is enabled, an OAuth access token; browser sessions are refused so
// agents always act with explicit, limited grants. With OAuth enabled the
// 401 challenge names the protected resource metadata and the scopes
// (RFC 9728 §5.1, RFC 6750 §3), and error="invalid_token" when a Bearer token
// was sent but not accepted. Only this endpoint sends WWW-Authenticate: an
// OAuth token on any other API route is anonymous there and gets the plain
// problem document (docs/DECISIONS.md).
func (s *Server) HTTPHandler(isToken func(*http.Request) bool) http.Handler {
	// The checks below authenticate; go-x's own challenge has no error code.
	h := problemResponses(s.srv.Handler(mcpserver.HandlerOptions{AllowUnauthenticated: true}))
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
		// go-x refuses cross-origin browser requests and has no switch for that
		// check, but Claude, ChatGPT and browsers behind a proxy that rewrites
		// Host send such an Origin. Hiding these headers from it is safe: only a
		// bearer token got this far, never a cookie, so there is no ambient
		// credential for another site to use.
		r = r.Clone(r.Context())
		r.Header.Del("Origin")
		r.Header.Del("Sec-Fetch-Site")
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

// RunStdio serves MCP over standard input/output with Options.Token.
func (s *Server) RunStdio(ctx context.Context) error { return s.srv.ServeStdio(ctx) }

// Markdown renders the tool reference (docs/reference/mcp-tools.md).
func (s *Server) Markdown() string {
	var b strings.Builder
	b.WriteString("# MCP tools\n\nGenerated by `orbit mcp tools`; kept in sync by a test. Every tool calls the Management API with your token,\n")
	b.WriteString("so it needs the listed permission. Arguments are the operation's path and query parameters plus `body` for the request body.\n\n")
	b.WriteString("| Tool | Kind | Permission | Description |\n|---|---|---|---|\n")
	for _, t := range s.srv.Tools() {
		op := s.ops[t.Name]
		kind := map[api.MCPExposure]string{api.MCPRead: "read", api.MCPWrite: "write", api.MCPDestructive: "**destructive**"}[op.MCP]
		desc := strings.ReplaceAll(strings.TrimSpace(op.Summary+". "+op.Description), "|", "\\|")
		desc = strings.ReplaceAll(desc, "\n", " ")
		fmt.Fprintf(&b, "| `%s` | %s | `%s` | %s |\n", t.Name, kind, op.Permission, desc)
	}
	b.WriteString("\nResources: `orbit://label-keys`, `orbit://views`, `orbit://view-folders`, `orbit://people`, `orbit://summary` (read-only, no secrets).\n")
	return b.String()
}
