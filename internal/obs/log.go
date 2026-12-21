// Package obs provides structured logging with secret redaction and
// request/job correlation, Prometheus metrics and health endpoints.
package obs

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"regexp"

	"github.com/aurimasniekis/go-x/logger"
	"github.com/aurimasniekis/go-x/redact"
)

// Redacted replaces secret-looking values.
const Redacted = redact.Redacted

// redactor masks secrets in logs and audit details: go-x/redact's rules plus
// Orbit's own key names and credential formats.
var redactor = redact.New(
	// Matched anywhere in a key (go-x only matches "token" as a suffix).
	redact.WithKeys("token", "secret", "password", "passwd", "api_key", "apikey", "authorization",
		"cookie", "credential", "private_key", "access_key", "refresh"),
	// OAuth authorization codes: whole key names only, so status_code stays.
	redact.WithExactKeys("code", "authorization_code"),
	redact.WithPatterns(
		regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/=-]{8,}`),
		regexp.MustCompile(`sk-(?:ant-|proj-|or-)?[A-Za-z0-9_-]{12,}`),
		regexp.MustCompile(`(?i)bot[0-9]{5,}:[A-Za-z0-9_-]{20,}`), // Telegram bot tokens in Bot API URLs
		regexp.MustCompile(`(?i)(?:api[_-]?key|token|secret|password|\bcode_verifier|\bcode)=(?P<secret>[^&\s"']+)`),
		regexp.MustCompile(`(?:user|team)-[A-Za-z0-9]{20,}`),
		regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}`),
		regexp.MustCompile(`xai-[A-Za-z0-9]{20,}`),
		regexp.MustCompile(`AIza[0-9A-Za-z_-]{30,}`),
		regexp.MustCompile(`orb_[a-z2-7]{8}_[A-Za-z0-9_-]{16,}`),     // Orbit API tokens
		regexp.MustCompile(`orb_(?:at|rt|cs|up)_[A-Za-z0-9_-]{16,}`), // Orbit OAuth access/refresh tokens, client secrets, upload links
		regexp.MustCompile(`whsec_[A-Za-z0-9_-]{16,}`),               // Orbit webhook signing secrets
	),
)

// RedactString masks secret-looking substrings.
func RedactString(s string) string { return redactor.Text(s) }

// RedactJSON encodes v as JSON with secrets masked: values under sensitive
// keys and credentials inside strings. The result is always valid JSON.
func RedactJSON(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	// Redact the decoded tree, not the text, so masking cannot break the JSON
	// and no value's own marshaling can hide a field from the redactor.
	var tree any
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if err := d.Decode(&tree); err != nil {
		return nil, err
	}
	return json.Marshal(redactor.ReplaceAttr(nil, slog.Any("details", tree)).Value.Any())
}

// NewLogger creates a logger with stable field names and redaction. format is
// "json" (default) or "text".
func NewLogger(w io.Writer, level slog.Level, format string) *slog.Logger {
	if format != "text" {
		format = "json"
	}
	log, lv, err := logger.New(w, logger.Config{Format: format},
		logger.WithService("orbit", ""), logger.WithRedactor(redactor), logger.WithReplaceAttr(normalizeAttr))
	if err != nil {
		panic(err) // the level and format are valid by construction
	}
	lv.Set(level)
	return log
}

// normalizeAttr writes times in UTC and errors as their (redacted) text, so
// an error that marshals itself cannot write fields nothing has scanned. It
// runs after the redactor.
func normalizeAttr(_ []string, a slog.Attr) slog.Attr {
	if a.Key == slog.TimeKey && a.Value.Kind() == slog.KindTime {
		return slog.Time(slog.TimeKey, a.Value.Time().UTC())
	}
	if a.Value.Kind() == slog.KindAny {
		if err, ok := a.Value.Any().(error); ok {
			return slog.String(a.Key, redactor.Text(err.Error()))
		}
	}
	return a
}

// WithJob marks ctx as belonging to one background job run. Background log
// lines carry job and job_id where request lines carry request_id.
func WithJob(ctx context.Context, job, jobID string) context.Context {
	return logger.WithAttrs(ctx, slog.String("job", job), slog.String("job_id", jobID))
}

// WithRequestID stores a request ID on the context; log lines carry it as
// request_id.
func WithRequestID(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return logger.WithAttrs(ctx, slog.String("request_id", id))
}

// RequestID returns the context request ID.
func RequestID(ctx context.Context) string {
	for _, a := range logger.Attrs(ctx) {
		if a.Key == "request_id" {
			return a.Value.String()
		}
	}
	return ""
}

// ParseLevel parses debug|info|warn|error; anything else is info.
func ParseLevel(s string) slog.Level { return logger.ParseLevelLenient(s) }
