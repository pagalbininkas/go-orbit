package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"

	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/obs"
)

// errorCodes is every error code with its status. Both are public contract:
// clients branch on them, so a changed line here is a breaking change.
var errorCodes = map[string]int{
	"bad_request":              400,
	"unauthenticated":          401,
	"invalid_credentials":      401,
	"invalid_code":             401,
	"forbidden":                403,
	"csrf_invalid":             403,
	"origin_mismatch":          403,
	"reauth_required":          403,
	"password_login_disabled":  403,
	"second_factor_required":   403,
	"totp_enrollment_required": 403,
	"upload_link_revoked":      403,
	"not_found":                404,
	"oidc_disabled":            404,
	"oauth_disabled":           404,
	"link_previews_disabled":   404,
	"upload_link_not_found":    404,
	"method_not_allowed":       405,
	"conflict":                 409,
	"idempotency_key_reused":   409,
	"item_trashed":             409,
	"item_not_trashed":         409,
	"oauth_request_gone":       410,
	"upload_link_used":         410,
	"upload_link_expired":      410,
	"revision_mismatch":        412,
	"too_large":                413,
	"validation_failed":        422,
	"invalid_filter":           422,
	"invalid_expression":       422,
	"size_mismatch":            422,
	"wrong_item":               422,
	"folder_not_yours":         422,
	"folder_cycle":             422,
	"folder_too_deep":          422,
	"folder_too_large":         422,
	"too_many_folders":         422,
	"precondition_required":    428,
	"rate_limited":             429,
	"internal":                 500,
	"dependency_unavailable":   503,
}

// testAPI serves one operation, GET and POST /x, like the app does.
func testAPI(t *testing.T, h func() error) http.Handler {
	t.Helper()
	return chain(slog.New(slog.DiscardHandler), nil, func(r chi.Router) {
		a := New(r, "v1")
		type in struct {
			PageParams
			IfMatch
		}
		type bodyIn struct {
			Body struct {
				Title string `json:"title" minLength:"3"`
				Place struct {
					Lat float64 `json:"lat" maximum:"90"`
				} `json:"place"`
			}
		}
		Register(a, Op{ID: "x-get", Method: http.MethodGet, Path: "/x", Permission: auth.PermPublic},
			func(context.Context, *in) (*struct{}, error) { return nil, h() })
		Register(a, Op{ID: "x-post", Method: http.MethodPost, Path: "/x", Permission: auth.PermPublic},
			func(context.Context, *bodyIn) (*struct{}, error) { return nil, h() })
		Register(a, Op{ID: "x-guarded", Method: http.MethodPost, Path: "/guarded", Permission: auth.PermItemsWrite},
			func(context.Context, *struct{}) (*struct{}, error) { return nil, nil })
		r.Get("/plain", func(w http.ResponseWriter, r *http.Request) { WriteError(w, r, FromError(h())) })
		r.MethodNotAllowed(MethodNotAllowed)
	})
}

// problem checks what every error response has and returns its body.
func problem(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) map[string]any {
	t.Helper()
	var p map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("%v: %s", err, rec.Body)
	}
	if rec.Code != status || p["code"] != code {
		t.Fatalf("got %d %v, want %d %s: %s", rec.Code, p["code"], status, code, rec.Body)
	}
	if ct := rec.Header().Values("Content-Type"); !slices.Equal(ct, []string{"application/problem+json"}) {
		t.Errorf("Content-Type %q", ct)
	}
	if p["type"] != "about:blank" || p["title"] != http.StatusText(status) || p["status"] != float64(status) || p["detail"] == "" || p["detail"] == nil {
		t.Errorf("members: %s", rec.Body)
	}
	if p["request_id"] != "abc" || rec.Header().Get("X-Request-ID") != "abc" {
		t.Errorf("request id: %s", rec.Body)
	}
	if _, legacy := p["error"]; legacy != (code == "csrf_invalid") {
		t.Errorf("legacy error member: %s", rec.Body)
	}
	return p
}

func TestEveryCodeKeepsItsStatus(t *testing.T) {
	for code, status := range errorCodes {
		t.Run(code, func(t *testing.T) {
			h := testAPI(t, func() error { return Errorf(status, code, "the message") })
			for _, path := range []string{"/x", "/plain"} {
				if p := problem(t, serve(h, http.MethodGet, Prefix+path, "X-Request-ID", "abc"), status, code); p["detail"] != "the message" {
					t.Errorf("%s: detail %v", path, p["detail"])
				}
			}
		})
	}
}

// TestErrorCodesAreListed finds the codes in the source, so a new or changed
// one has to be added above.
func TestErrorCodesAreListed(t *testing.T) {
	re := regexp.MustCompile(`(?:Errorf|linkError)\(http\.Status(\w+), "(\w+)"|(folderErr)\("(\w+)"`)
	names := map[string]int{"BadRequest": 400, "Unauthorized": 401, "Forbidden": 403, "NotFound": 404, "Conflict": 409, "Gone": 410,
		"PreconditionFailed": 412, "RequestEntityTooLarge": 413, "UnprocessableEntity": 422, "PreconditionRequired": 428, "TooManyRequests": 429,
		"InternalServerError": 500, "ServiceUnavailable": 503}
	n := 0
	err := filepath.WalkDir("..", func(path string, _ fs.DirEntry, err error) error {
		if err != nil || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		src, err := os.ReadFile(path) //nolint:gosec // repository file
		if err != nil {
			return err
		}
		for _, m := range re.FindAllStringSubmatch(string(src), -1) {
			status, code := names[m[1]], m[2]
			if m[3] != "" {
				status, code = http.StatusUnprocessableEntity, m[4]
			}
			if n++; errorCodes[code] != status || status == 0 {
				t.Errorf("%s: %s is %s (%d), listed as %d", path, code, m[1], status, errorCodes[code])
			}
		}
		return nil
	})
	if err != nil || n < 35 {
		t.Fatalf("%d codes found, %v", n, err)
	}
	for _, l := range []auth.LimitReason{auth.LimitSecondFactor, auth.LimitTOTPEnrollment} {
		if errorCodes[string(l)] != http.StatusForbidden {
			t.Errorf("%s is not listed", l)
		}
	}
}

func TestServiceErrors(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{domain.Invalid("title", "is required"), 422, "validation_failed"},
		{domain.NotFoundError{Kind: "item"}, 404, "not_found"},
		{domain.ConflictError{Message: "taken"}, 409, "conflict"},
		{domain.ErrRevisionMismatch, 412, "revision_mismatch"},
		{auth.ValidationError{Field: "password", Message: "too short"}, 422, "validation_failed"},
		{auth.ForbiddenError{Message: "no"}, 403, "forbidden"},
		{auth.RateLimitedError{RetryAfter: time.Minute}, 429, "rate_limited"},
		{auth.ErrNotFound, 404, "not_found"},
		{auth.ErrRevisionMismatch, 412, "revision_mismatch"},
		{auth.ErrInvalidCredentials, 401, "invalid_credentials"},
		{auth.ErrInvalidCode, 401, "invalid_code"},
		{auth.ErrPasswordLoginDisabled, 403, "password_login_disabled"},
		{auth.ErrReauthRequired, 403, "reauth_required"},
		{auth.ErrOAuthRequestGone, 410, "oauth_request_gone"},
		{auth.ErrLastAdmin, 409, "conflict"},
		{auth.ErrOIDCDisabled, 404, "oidc_disabled"},
		{context.DeadlineExceeded, 503, "dependency_unavailable"},
		{errors.New("sql: secret detail"), 500, "internal"},
		// Raised through huma by a handler.
		{huma.Error400BadRequest("bad"), 400, "bad_request"},
		{huma.Error404NotFound("gone fishing"), 404, "not_found"},
		{huma.Error422UnprocessableEntity("wrong"), 422, "validation_failed"},
		{huma.Error500InternalServerError("secret detail"), 500, "internal"},
	} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			h := testAPI(t, func() error { return tc.err })
			for _, path := range []string{"/x", "/plain"} {
				rec := serve(h, http.MethodGet, Prefix+path, "X-Request-ID", "abc")
				problem(t, rec, tc.status, tc.code)
				if strings.Contains(rec.Body.String(), "secret detail") {
					t.Errorf("%s leaks: %s", path, rec.Body)
				}
			}
		})
	}
}

func TestExtensionMembers(t *testing.T) {
	issues := []ExpressionIssue{{Field: "when", Position: 12, Line: 1, Column: 12, Message: "unexpected end"}}
	for name, tc := range map[string]struct {
		err  *Error
		want string
	}{
		"position":            {Errorf(422, "invalid_filter", "m").WithFields(Field("filter", "bad")).WithPosition(0), `0`},
		"expressions":         {Errorf(422, "invalid_expression", "m").WithExpressions(issues), `[{"field":"when","position":12,"line":1,"column":12,"message":"unexpected end"}]`},
		"current_etag":        {PreconditionFailed(ETag(7)), `"\"r7\""`},
		"retry_after_seconds": {TooMany("m").WithRetryAfter(29500 * time.Millisecond), `30`},
	} {
		t.Run(name, func(t *testing.T) {
			h := testAPI(t, func() error { return tc.err })
			for _, path := range []string{"/x", "/plain"} {
				rec := serve(h, http.MethodGet, Prefix+path, "X-Request-ID", "abc")
				problem(t, rec, tc.err.Status(), tc.err.Code())
				var p map[string]json.RawMessage
				_ = json.Unmarshal(rec.Body.Bytes(), &p)
				if string(p[name]) != tc.want {
					t.Errorf("%s: %s = %s, want %s", path, name, p[name], tc.want)
				}
				want := []string(nil)
				if name == "retry_after_seconds" {
					want = []string{tc.want}
				}
				if got := rec.Header().Values("Retry-After"); !slices.Equal(got, want) {
					t.Errorf("%s: Retry-After %q", path, got)
				}
			}
		})
	}
}

// Errors huma raises itself keep today's statuses and field names.
func TestHumaRaisedErrors(t *testing.T) {
	h := testAPI(t, func() error { return nil })
	for _, tc := range []struct {
		name, method, path, body string
		status                   int
		code                     string
		fields                   string
	}{
		{"body fields", "POST", "/x", `{"title":"a","place":{"lat":91}}`, 422, "validation_failed", "place.lat,title"},
		{"unknown field", "POST", "/x", `{"title":"abc","place":{"lat":1},"nope":1}`, 422, "validation_failed", "nope"},
		{"not an object", "POST", "/x", `[]`, 422, "validation_failed", "body"},
		{"malformed json", "POST", "/x", `{"title":`, 400, "bad_request", "*"},
		{"no body", "POST", "/x", "", 400, "bad_request", "*"},
		{"query parameter", "GET", "/x?limit=501", "", 422, "validation_failed", "limit"},
		{"too large", "POST", "/x", `{"title":"` + strings.Repeat("a", 2000) + `"}`, 413, "too_large", ""},
		{"not signed in", "POST", "/guarded", `{`, 401, "unauthenticated", ""},
		{"method", "DELETE", "/x", "", 405, "method_not_allowed", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, Prefix+tc.path, bytes.NewReader([]byte(tc.body)))
			req.Header.Set("X-Request-ID", "abc")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			p := problem(t, rec, tc.status, tc.code)
			var got []string
			list, _ := p["errors"].([]any)
			for _, e := range list {
				m := e.(map[string]any)
				if m["message"] == "" || slices.ContainsFunc(slices.Collect(maps.Keys(m)), func(k string) bool { return k != "field" && k != "message" }) {
					t.Errorf("entry %v", m)
				}
				got = append(got, m["field"].(string))
			}
			if strings.Join(got, ",") != tc.fields && tc.fields != "*" {
				t.Errorf("fields %q, want %q", got, tc.fields)
			}
			if allow := rec.Header().Values("Allow"); tc.status == 405 && !slices.Equal(allow, []string{"GET", "POST"}) {
				t.Errorf("Allow %q", allow)
			}
		})
	}
	_, err := IfMatch{IfMatch: "nonsense"}.Revision(true)
	if e := FromError(err); e.fields[0].Field != "header.If-Match" {
		t.Errorf("If-Match field %q", e.fields[0].Field)
	}
}

// Web bundles up to 0.4 read this code from the old envelope to refresh the
// token of a queued offline change instead of dropping it.
func TestCSRFErrorHasTheOldEnvelopeToo(t *testing.T) {
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	WriteError(rec, r.WithContext(obs.WithRequestID(r.Context(), "abc")), Errorf(403, codeCSRF, "reload"))
	var p struct {
		Error struct{ Code, Message string }
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil || p.Error.Code != "csrf_invalid" || p.Error.Message != "reload" {
		t.Fatalf("%v %s", err, rec.Body)
	}
}
