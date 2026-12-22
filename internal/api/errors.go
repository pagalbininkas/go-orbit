package api

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/aurimasniekis/go-x/apperr"
	"github.com/aurimasniekis/go-x/humakit"
	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"

	"github.com/aurimasniekis/go-orbit/internal/obs"
)

// Error is an API error: a status, a stable machine code, a message for people
// and optional members. Every endpoint answers it as an RFC 9457 problem
// document (application/problem+json):
//
//	{"type":"about:blank","title":"Not Found","status":404,"code":"not_found",
//	 "detail":"item not found","request_id":"req_…"}
//
// The status travels with the error: go-x does not know Orbit's codes and
// would answer most of them with 400.
//
// It is deliberately not a huma.StatusError, so huma cannot write one itself
// and lose the request id; see NewErrorWithContext in init.
type Error struct {
	status     int
	code       string
	message    string
	fields     []FieldError
	ext        map[string]any
	retryAfter time.Duration
}

func (e *Error) Error() string { return e.message }

// Status returns the HTTP status.
func (e *Error) Status() int { return e.status }

// Code returns the machine-readable code.
func (e *Error) Code() string { return e.code }

// FieldError describes one invalid input field: a body field such as title or
// place.lat, or a parameter (cursor, header.If-Match). Submitted values are
// never echoed back: they may be secrets.
type FieldError = apperr.FieldError

// Field returns a field error.
func Field(name, msg string) FieldError { return FieldError{Field: name, Message: msg} }

// ProblemExtensions documents the members Orbit adds to a problem document,
// next to code, detail and errors.
type ProblemExtensions struct {
	RequestID         string            `json:"request_id" doc:"Correlates with server logs; the same as the X-Request-ID header."`
	Position          int               `json:"position" doc:"Where a filter or expression is wrong: an offset into it in UTF-16 code units."`
	Expressions       []ExpressionIssue `json:"expressions" doc:"Every expression of a Pulse rule that does not compile (code invalid_expression)."`
	CurrentETag       string            `json:"current_etag" doc:"The object's current entity tag, quotes included, when known (code revision_mismatch)."`
	RetryAfterSeconds int               `json:"retry_after_seconds" doc:"Seconds to wait before trying again; the same as the Retry-After header (code rate_limited)."`
	Error             LegacyError       `json:"error" deprecated:"true" doc:"Code and detail once more, for web UI tabs loaded before errors became problem documents (code csrf_invalid only). Will be removed."`
}

// LegacyError is the old error envelope, still sent with csrf_invalid.
type LegacyError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ExpressionIssue is a rule expression that does not compile.
type ExpressionIssue struct {
	Field    string `json:"field" doc:"when, target or fields.<name>."`
	Position int    `json:"position" doc:"Offset into the expression in UTF-16 code units."`
	Line     int    `json:"line"`
	Column   int    `json:"column"`
	Message  string `json:"message"`
}

// Errorf builds an API error.
func Errorf(status int, code, msg string) *Error {
	return &Error{status: status, code: code, message: msg}
}

// WithFields attaches per-field problems.
func (e *Error) WithFields(fields ...FieldError) *Error {
	e.fields = fields
	return e
}

// WithPosition says where the filter or expression is wrong (UTF-16 units).
func (e *Error) WithPosition(pos int) *Error { return e.with("position", pos) }

// WithExpressions lists the expressions that do not compile.
func (e *Error) WithExpressions(issues []ExpressionIssue) *Error {
	return e.with("expressions", issues)
}

// WithRetryAfter says how long to wait, as retry_after_seconds and as the
// Retry-After header.
func (e *Error) WithRetryAfter(wait time.Duration) *Error {
	secs := int(wait.Seconds()) + 1
	e.retryAfter = time.Duration(secs) * time.Second
	return e.with("retry_after_seconds", secs)
}

func (e *Error) with(name string, v any) *Error {
	if e.ext == nil {
		e.ext = map[string]any{}
	}
	e.ext[name] = v
	return e
}

// extensions returns the extension members of the response.
func (e *Error) extensions(requestID string) map[string]any {
	out := map[string]any{}
	maps.Copy(out, e.ext)
	if requestID != "" {
		out["request_id"] = requestID
	}
	if e.code == codeCSRF {
		// Web bundles up to 0.4 replay their offline queue with this code read
		// from the old envelope: without it they drop the change instead of
		// fetching a new token. Deprecated; remove once 0.4 is long gone.
		out["error"] = LegacyError{Code: e.code, Message: e.message}
	}
	return out
}

const codeCSRF = "csrf_invalid"

// title is the problem's title: the reason phrase of its status.
func (e *Error) title() string { return http.StatusText(e.status) }

// problem is the huma form of e.
func (e *Error) problem(requestID string) *humakit.ProblemError {
	p := &humakit.ProblemError{Type: "about:blank", Title: e.title(), Status: e.status, Code: e.code, Detail: e.message, Errors: e.fields}
	for name, v := range e.extensions(requestID) {
		// Fails only for a reserved name or a value that has no JSON form.
		if err := p.SetExtension(name, v); err != nil {
			panic(err)
		}
	}
	return p
}

// response is what an operation returns to huma: the problem and, when the
// client should wait, its Retry-After header.
func (e *Error) response(requestID string) error {
	p := e.problem(requestID)
	if e.retryAfter <= 0 {
		return p
	}
	return &problemWithHeaders{p, http.Header{"Retry-After": {strconv.Itoa(int(e.retryAfter / time.Second))}}}
}

// problemWithHeaders is a huma.HeadersError around a problem that huma then
// unwraps. huma.ErrorWithHeaders would add to the problem's own headers, which
// only humakit can set.
type problemWithHeaders struct {
	problem *humakit.ProblemError
	headers http.Header
}

func (e *problemWithHeaders) Error() string           { return e.problem.Error() }
func (e *problemWithHeaders) Unwrap() error           { return e.problem }
func (e *problemWithHeaders) GetHeaders() http.Header { return e.headers }

// fromProblem turns a problem raised through huma (huma.Error404NotFound)
// back into an Error.
func fromProblem(p *humakit.ProblemError) *Error {
	return Errorf(p.Status, p.Code, p.Detail).WithFields(p.Errors...)
}

// Common errors.
func NotFound(what string) *Error { return Errorf(http.StatusNotFound, "not_found", what+" not found") }
func Conflict(msg string) *Error  { return Errorf(http.StatusConflict, "conflict", msg) }
func Invalid(msg string, fields ...FieldError) *Error {
	return Errorf(http.StatusUnprocessableEntity, "validation_failed", msg).WithFields(fields...)
}
func Unauthorized() *Error {
	return Errorf(http.StatusUnauthorized, "unauthenticated", "authentication required")
}
func Forbidden(msg string) *Error { return Errorf(http.StatusForbidden, "forbidden", msg) }
func PreconditionFailed(current string) *Error {
	return Errorf(http.StatusPreconditionFailed, "revision_mismatch",
		"the object was modified since it was read; re-read and retry").with("current_etag", current)
}
func PreconditionRequired() *Error {
	return Errorf(http.StatusPreconditionRequired, "precondition_required", "If-Match header with the current ETag is required")
}
func TooMany(msg string) *Error { return Errorf(http.StatusTooManyRequests, "rate_limited", msg) }
func Unavailable(msg string) *Error {
	return Errorf(http.StatusServiceUnavailable, "dependency_unavailable", msg)
}
func Internal() *Error {
	return Errorf(http.StatusInternalServerError, "internal", "internal server error")
}

func init() {
	// Every list field is always serialized as an array (never null); the
	// published contract reflects that.
	huma.DefaultArrayNullable = false
	// humakit.Install is not used: it answers a 400 raised by huma as 422 and
	// a 503 as 500, uses go-x's code names, and has no request id.
	huma.NewErrorWithContext = func(hctx huma.Context, status int, msg string, errs ...error) huma.StatusError {
		var rid string
		if hctx != nil {
			rid = obs.RequestID(hctx.Context())
		}
		return newHumaError(status, msg, errs...).problem(rid)
	}
	huma.NewError = func(status int, msg string, errs ...error) huma.StatusError {
		return newHumaError(status, msg, errs...).problem("")
	}
}

func newHumaError(status int, msg string, errs ...error) *Error {
	var fields []FieldError
	for _, err := range errs {
		if err == nil {
			continue
		}
		if ae, ok := errors.AsType[*Error](err); ok {
			return ae
		}
		var d huma.ErrorDetailer
		if errors.As(err, &d) {
			det := d.ErrorDetail()
			fields = append(fields, Field(fieldName(det.Location), det.Message))
			continue
		}
		fields = append(fields, Field("", err.Error()))
	}
	if status >= 500 && status != http.StatusServiceUnavailable {
		// Never leak internal error strings.
		return Internal()
	}
	return Errorf(status, CodeForStatus(status), msg).WithFields(fields...)
}

// CodeForStatus names an error that has only a status.
func CodeForStatus(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "bad_request"
	case http.StatusUnauthorized:
		return "unauthenticated"
	case http.StatusForbidden:
		return "forbidden"
	case http.StatusNotFound:
		return "not_found"
	case http.StatusMethodNotAllowed:
		return "method_not_allowed"
	case http.StatusConflict:
		return "conflict"
	case http.StatusPreconditionFailed:
		return "revision_mismatch"
	case http.StatusRequestEntityTooLarge:
		return "too_large"
	case http.StatusUnprocessableEntity:
		return "validation_failed"
	case http.StatusTooManyRequests:
		return "rate_limited"
	}
	if status >= 500 {
		return "internal"
	}
	return "error"
}

// WriteError writes the problem document from handlers outside huma.
func WriteError(w http.ResponseWriter, r *http.Request, e *Error) {
	p := &apperr.Problem{Type: "about:blank", Title: e.title(), Status: e.status, Code: apperr.Code(e.code), Detail: e.message,
		Errors: e.fields, Extensions: e.extensions(obs.RequestID(r.Context())), RetryAfter: e.retryAfter}
	_ = p.Write(w)
}

// MethodNotAllowed is the router's answer to a path that exists with other
// methods, which Allow lists.
func MethodNotAllowed(w http.ResponseWriter, r *http.Request) {
	routes := chi.RouteContext(r.Context()).Routes
	path := r.URL.RawPath
	if path == "" {
		path = r.URL.Path
	}
	for _, m := range []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		if routes.Match(chi.NewRouteContext(), m, path) {
			w.Header().Add("Allow", m)
		}
	}
	WriteError(w, r, Errorf(http.StatusMethodNotAllowed, CodeForStatus(http.StatusMethodNotAllowed), r.Method+" is not allowed here"))
}

// RequestIDFrom returns the correlation id of a context.
func RequestIDFrom(ctx context.Context) string { return obs.RequestID(ctx) }

// fieldName turns "body.place.lat" into "place.lat". A location without a
// known prefix ("body" for the body as a whole) stays as it is.
func fieldName(loc string) string {
	for _, p := range []string{"body.", "query.", "path.", "header."} {
		if rest, ok := strings.CutPrefix(loc, p); ok && rest != "" {
			return rest
		}
	}
	return loc
}
