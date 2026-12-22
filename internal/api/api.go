package api

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/aurimasniekis/go-x/humakit"
	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"

	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/obs"
)

// MCPExposure classifies an operation for the MCP server.
type MCPExposure string

// MCP exposure classes. Operations with no class are not MCP tools.
const (
	MCPNone        MCPExposure = ""
	MCPRead        MCPExposure = "read"
	MCPWrite       MCPExposure = "write"
	MCPDestructive MCPExposure = "destructive"
)

// Op describes one operation.
type Op struct {
	ID          string
	Method      string
	Path        string
	Summary     string
	Description string
	Tags        []string
	Permission  auth.Permission
	Status      int
	// AllowLimited lets sessions that still need a second factor or TOTP
	// enrolment call the operation.
	AllowLimited bool
	// Reauth requires a recent sign-in for browser sessions (API tokens skip
	// interactive steps; the audit entry records that).
	Reauth       bool
	MaxBodyBytes int64
	// MCP exposes the operation as an MCP tool of the given class.
	MCP MCPExposure
	// MCPName overrides the tool name (default: the operation ID in snake_case).
	MCPName string
}

// API wraps the huma API with Orbit conventions and records every
// operation so MCP can expose the same operations.
type API struct {
	Huma   huma.API
	Ops    []Op
	Clock  func() time.Time
	Reauth time.Duration
	Errors func(kind string)
	// AuditWrite records every state-changing call made with an API token
	// (including MCP tool calls), successful or not.
	AuditWrite func(ctx context.Context, op Op, err error)
	// Log records the cause of internal errors (never sent to the client).
	Log *slog.Logger
}

// New mounts a huma API on r (already routed at Prefix).
func New(r chi.Router, version string) *API {
	cfg := huma.DefaultConfig("Orbit Management API", version)
	cfg.Info.Description = "Public Management API for Orbit, a personal life-capture app: items (tasks, notes, reminders, ideas, " +
		"links), labels, tags, views, attachments, settings, users and tokens. The web UI and the MCP server use " +
		"this API. Errors are RFC 9457 problem documents (application/problem+json) with a stable code and a request_id. " +
		"Mutable objects carry a revision; send it back as If-Match to update."
	cfg.Info.License = &huma.License{Name: "Apache-2.0", Identifier: "Apache-2.0"}
	cfg.Servers = []*huma.Server{{URL: Prefix}}
	cfg.OpenAPIPath = "/openapi"
	cfg.DocsPath = ""
	cfg.SchemasPath = ""
	cfg.CreateHooks = nil
	cfg.Components.SecuritySchemes = map[string]*huma.SecurityScheme{
		"session": {Type: "apiKey", In: "cookie", Name: "__Host-orbit_session",
			Description: "Browser session cookie. State-changing requests also need X-CSRF-Token."},
		"bearer": {Type: "http", Scheme: "bearer", Description: "API token (orb_…)."},
	}
	cfg.Security = []map[string][]string{{"session": {}}, {"bearer": {}}}
	h := humachi.New(r, cfg)
	if err := humakit.DocumentExtensions[ProblemExtensions](h); err != nil {
		panic(err) // a programming error in ProblemExtensions
	}
	return &API{Huma: h, Clock: time.Now, Reauth: 10 * time.Minute}
}

// Register adds a typed operation guarded by its permission.
func Register[I, O any](a *API, op Op, h func(ctx context.Context, in *I) (*O, error)) {
	if op.Permission == "" {
		panic("api: operation " + op.ID + " has no permission")
	}
	if op.MCP != MCPNone && op.MCPName == "" {
		op.MCPName = snake(op.ID)
	}
	a.Ops = append(a.Ops, op)
	ho := huma.Operation{
		OperationID:   op.ID,
		Method:        op.Method,
		Path:          op.Path,
		Summary:       op.Summary,
		Description:   op.Description,
		Tags:          op.Tags,
		DefaultStatus: op.Status,
		MaxBodyBytes:  op.MaxBodyBytes,
		Extensions:    map[string]any{"x-permission": string(op.Permission)},
	}
	if op.Permission == auth.PermPublic {
		ho.Security = []map[string][]string{}
	}
	if op.Reauth {
		ho.Extensions["x-reauth"] = true
	}
	if op.MCP != MCPNone {
		ho.Extensions["x-mcp-tool"] = op.MCPName
		ho.Extensions["x-mcp-class"] = string(op.MCP)
	}
	mutating := op.Method != http.MethodGet && op.Method != http.MethodHead
	// Authentication, the sign-in limit, CSRF, the permission and re-auth
	// are checked in an operation middleware, which runs before huma reads,
	// validates and decodes the body: an anonymous or unauthorised caller
	// costs no body parsing and learns nothing from validation errors.
	ho.Middlewares = huma.Middlewares{func(hctx huma.Context, next func(huma.Context)) {
		ctx := hctx.Context()
		if err := a.guard(ctx, op, mutating); err != nil {
			a.countError(err)
			if mutating && auth.FromContext(ctx).Kind == auth.KindToken && a.AuditWrite != nil {
				a.AuditWrite(ctx, op, err)
			}
			_ = huma.WriteErr(a.Huma, hctx, err.status, err.message, err)
			return
		}
		next(hctx)
	}}
	huma.Register(a.Huma, ho, func(ctx context.Context, in *I) (*O, error) {
		tokenWrite := mutating && auth.FromContext(ctx).Kind == auth.KindToken && a.AuditWrite != nil
		out, err := h(ctx, in)
		if err != nil {
			e := FromError(err)
			rid := obs.RequestID(ctx)
			if e.status >= http.StatusInternalServerError && a.Log != nil {
				// The client gets only the request id; the cause goes to the log.
				a.Log.ErrorContext(ctx, "api.internal_error", "op", op.ID, "request_id", rid, "err", err.Error())
			}
			a.countError(e)
			if tokenWrite {
				a.AuditWrite(ctx, op, e)
			}
			return nil, e.response(rid)
		}
		if tokenWrite {
			a.AuditWrite(ctx, op, nil)
		}
		return out, nil
	})
}

func (a *API) countError(err error) {
	var e *Error
	if a.Errors != nil && errors.As(err, &e) {
		a.Errors(e.Code())
	}
}

func (a *API) guard(ctx context.Context, op Op, mutating bool) *Error {
	if op.Permission == auth.PermPublic {
		return nil
	}
	p := auth.FromContext(ctx)
	if !p.Authenticated() {
		return Unauthorized()
	}
	if p.Limit != auth.LimitNone && !op.AllowLimited {
		msg := "finish signing in: enter the code from your authenticator app"
		if p.Limit == auth.LimitTOTPEnrollment {
			msg = "two-factor authentication is required: enrol an authenticator app to continue"
		}
		return Errorf(http.StatusForbidden, string(p.Limit), msg)
	}
	if mutating && p.Kind == auth.KindUser && !p.CSRFChecked {
		if p.CSRFOrigin != "" {
			return Errorf(http.StatusForbidden, "origin_mismatch",
				"this page is open at "+p.CSRFOrigin+", but Orbit only accepts changes from its public URL; open Orbit there or set http.public_url")
		}
		return Errorf(http.StatusForbidden, codeCSRF, "your session changed since this page loaded; reload the page and try again")
	}
	if !p.Can(op.Permission) {
		return Forbidden("this action needs the " + string(op.Permission) + " permission, which your account or token does not have")
	}
	if op.Reauth && !p.RecentlyAuthenticated(a.Clock(), a.Reauth) {
		return Errorf(http.StatusForbidden, "reauth_required", auth.ErrReauthRequired.Error())
	}
	return nil
}

// FromError maps service errors to API errors. Unknown errors become a
// generic internal error so internals never leak.
func FromError(err error) *Error {
	var ae *Error
	if errors.As(err, &ae) {
		return ae
	}
	var dv domain.ValidationError
	var dn domain.NotFoundError
	var dc domain.ConflictError
	var ve auth.ValidationError
	var fe auth.ForbiddenError
	var rl auth.RateLimitedError
	var he huma.StatusError
	switch {
	case errors.As(err, &dv):
		fields := make([]FieldError, len(dv.Fields))
		for i, f := range dv.Fields {
			fields[i] = Field(f.Field, f.Message)
		}
		return Invalid("some fields are invalid: "+dv.Error(), fields...)
	case errors.As(err, &dn):
		return NotFound(dn.Kind)
	case errors.As(err, &dc):
		return Conflict(dc.Message)
	case errors.Is(err, domain.ErrRevisionMismatch):
		return Errorf(http.StatusPreconditionFailed, "revision_mismatch", err.Error())
	case errors.As(err, &ve):
		return Invalid(ve.Error(), Field(ve.Field, ve.Message))
	case errors.As(err, &fe):
		return Forbidden(fe.Message)
	case errors.As(err, &rl):
		return TooMany(rl.Error()).WithRetryAfter(rl.RetryAfter)
	case errors.Is(err, auth.ErrNotFound):
		return NotFound("object")
	case errors.Is(err, auth.ErrRevisionMismatch):
		return Errorf(http.StatusPreconditionFailed, "revision_mismatch", "the object was modified since it was read; reload it and try again")
	case errors.Is(err, auth.ErrInvalidCredentials):
		return Errorf(http.StatusUnauthorized, "invalid_credentials", err.Error())
	case errors.Is(err, auth.ErrInvalidCode):
		return Errorf(http.StatusUnauthorized, "invalid_code", err.Error())
	case errors.Is(err, auth.ErrPasswordLoginDisabled):
		return Errorf(http.StatusForbidden, "password_login_disabled", err.Error())
	case errors.Is(err, auth.ErrReauthRequired):
		return Errorf(http.StatusForbidden, "reauth_required", err.Error())
	case errors.Is(err, auth.ErrOAuthRequestGone):
		return Errorf(http.StatusGone, "oauth_request_gone", err.Error())
	case errors.Is(err, auth.ErrLastAdmin), errors.Is(err, auth.ErrTOTPRequired), errors.Is(err, auth.ErrTOTPAlreadyEnabled),
		errors.Is(err, auth.ErrOIDCLinkTaken):
		return Conflict(err.Error())
	case errors.Is(err, auth.ErrOIDCDisabled):
		return Errorf(http.StatusNotFound, "oidc_disabled", err.Error())
	case errors.As(err, &he):
		if p, ok := he.(*humakit.ProblemError); ok {
			return fromProblem(p)
		}
		return Errorf(he.GetStatus(), CodeForStatus(he.GetStatus()), he.Error())
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return Unavailable("the request was cancelled or timed out; try again")
	}
	for _, m := range mappers {
		if e := m(err); e != nil {
			return e
		}
	}
	return Internal()
}

// mappers let feature packages translate their own errors.
var mappers []func(error) *Error

// RegisterErrorMapper adds a feature error mapper.
func RegisterErrorMapper(f func(error) *Error) { mappers = append(mappers, f) }

func snake(s string) string {
	return strings.ReplaceAll(s, "-", "_")
}

// ---------- pagination ----------

// PageParams are embedded in list inputs.
type PageParams struct {
	Cursor string `query:"cursor" maxLength:"512" doc:"Opaque cursor from a previous page's next_cursor."`
	Limit  int    `query:"limit" minimum:"1" maximum:"500" default:"50" doc:"Maximum items to return."`
}

// Page is a cursor-paginated list body.
type Page[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor,omitempty" doc:"Present when more items are available."`
}

// EncodeCursor encodes an opaque cursor from a sort key.
func EncodeCursor(key string) string {
	if key == "" {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString([]byte("c1|" + key))
}

// DecodeCursor decodes a cursor produced by EncodeCursor.
func DecodeCursor(c string) (string, error) {
	if c == "" {
		return "", nil
	}
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil || !strings.HasPrefix(string(b), "c1|") {
		return "", Invalid("invalid cursor", Field("cursor", "malformed cursor"))
	}
	return strings.TrimPrefix(string(b), "c1|"), nil
}

// Paginate trims items fetched with limit+1 and computes next_cursor.
func Paginate[T any](items []T, limit int, key func(T) string) Page[T] {
	if items == nil {
		items = []T{}
	}
	if len(items) > limit {
		items = items[:limit]
		return Page[T]{Items: items, NextCursor: EncodeCursor(key(items[len(items)-1]))}
	}
	return Page[T]{Items: items}
}

// NormalizeLimit applies the default and bounds.
func (p PageParams) NormalizeLimit() int {
	switch {
	case p.Limit <= 0:
		return 50
	case p.Limit > 500:
		return 500
	}
	return p.Limit
}

// ---------- optimistic concurrency ----------

// ETag formats an object revision as a strong entity tag.
func ETag(revision int64) string { return `"r` + strconv.FormatInt(revision, 10) + `"` }

// ParseETag parses an If-Match value produced by ETag. "*" matches any.
// Deliberately more lenient than RFC 9110: a bare r<digits> is read as the
// strong tag "r<digits>", because clients (notably MCP agents) send the
// revision exactly as the docs show it. W/ weak tags are still accepted.
func ParseETag(v string) (rev int64, anyRev bool, err error) {
	v = strings.TrimSpace(v)
	if v == "*" {
		return 0, true, nil
	}
	v = strings.TrimPrefix(v, "W/")
	if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
		v = v[1 : len(v)-1]
	}
	if len(v) < 2 || v[0] != 'r' {
		return 0, false, errMalformedETag
	}
	for _, c := range v[1:] {
		if c < '0' || c > '9' {
			return 0, false, errMalformedETag
		}
	}
	n, err := strconv.ParseInt(v[1:], 10, 64)
	if err != nil {
		return 0, false, errMalformedETag
	}
	if n < 1 {
		// Revisions start at 1; 0 is Revision's internal "any" marker, so r0 must not reach it.
		return 0, false, errZeroRevision
	}
	return n, false, nil
}

var errMalformedETag = errors.New(`malformed entity tag: expected r<revision> or "r<revision>" (for example r3), or *`)

var errZeroRevision = errors.New(`invalid revision: a zero revision is not allowed, revisions start at r1 (use * to skip the check)`)

// IfMatch is embedded in update and delete inputs.
type IfMatch struct {
	IfMatch string `header:"If-Match" doc:"Revision being changed, with or without quotes (r3 or \"r3\"; weak W/ tags are accepted). Required for updates; * skips the check."`
}

// Revision parses the header: 0 means "any" (*). A missing header is 428.
func (m IfMatch) Revision(required bool) (int64, error) {
	if m.IfMatch == "" {
		if required {
			return 0, PreconditionRequired()
		}
		return 0, nil
	}
	rev, anyRev, err := ParseETag(m.IfMatch)
	if err != nil {
		return 0, Invalid("invalid If-Match header", Field("header.If-Match", err.Error()))
	}
	if anyRev {
		return 0, nil
	}
	return rev, nil
}
