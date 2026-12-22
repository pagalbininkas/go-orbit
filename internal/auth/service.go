package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/obs"
	"github.com/aurimasniekis/go-orbit/internal/platform/ratelimit"
	"github.com/aurimasniekis/go-orbit/internal/store"
	"github.com/aurimasniekis/go-x/clock"
)

// Options configure the service.
type Options struct {
	PublicURL        string
	SecureCookies    bool
	PasswordMinBytes int
	PasswordLogin    bool
	RequireTOTP      bool
	IdleTimeout      time.Duration
	AbsoluteTimeout  time.Duration
	ReauthWindow     time.Duration
	RateLimit        int
	RateWindow       time.Duration
	// BreakGlassUser re-enables password sign-in for this one administrator
	// while password login is otherwise disabled (orbit serve --break-glass-admin).
	BreakGlassUser string
	OIDC           *OIDCOptions
	// OAuth configures the OAuth authorization server for MCP (defaults
	// apply when nil).
	OAuth *OAuthOptions
}

// Service implements authentication and authorisation.
type Service struct {
	db      *store.DB
	clock   clock.Clock
	o       Options
	log     *slog.Logger
	metrics *obs.Metrics
	acct    *ratelimit.Bucket
	addr    *ratelimit.Bucket
	oidc    *oidcClient
	// userCreated runs inside the transaction that creates a user.
	userCreated []func(ctx context.Context, tx *store.Tx, now time.Time, u User) error
	// Client metadata document resolutions in flight, and the fetcher used
	// when the options name none.
	cimdMu      sync.Mutex
	cimdCalls   map[string]*cimdCall
	cimdDefault *MetadataFetcher
}

// OnUserCreated registers fn to run inside every user-creating transaction
// (for example to create the user's person). Call it before serving.
func (s *Service) OnUserCreated(fn func(ctx context.Context, tx *store.Tx, now time.Time, u User) error) {
	s.userCreated = append(s.userCreated, fn)
}

// Errors safe to show to users.
var (
	ErrInvalidCredentials    = errors.New("the username or password is incorrect")
	ErrPasswordLoginDisabled = errors.New("password sign-in is disabled; sign in with single sign-on")
	ErrInvalidCode           = errors.New("the code is incorrect or has expired")
	ErrReauthRequired        = errors.New("confirm your password or authenticator code to continue; this action needs a recent sign-in")
	ErrNotFound              = errors.New("not found")
	ErrLastAdmin             = errors.New("at least one active administrator must remain")
	ErrTOTPRequired          = errors.New("two-factor authentication is required by configuration and cannot be turned off")
	ErrTOTPAlreadyEnabled    = errors.New("an authenticator is already enrolled; turn it off before enrolling a new one")
	ErrRevisionMismatch      = errors.New("the object was modified since it was read")
)

// RateLimitedError carries the retry delay.
type RateLimitedError struct{ RetryAfter time.Duration }

func (e RateLimitedError) Error() string {
	return fmt.Sprintf("too many sign-in attempts; try again in %s", e.RetryAfter.Round(time.Second))
}

// ValidationError names an invalid field.
type ValidationError struct{ Field, Message string }

func (e ValidationError) Error() string { return e.Field + ": " + e.Message }

// ForbiddenError explains a refused action.
type ForbiddenError struct{ Message string }

func (e ForbiddenError) Error() string { return e.Message }

// New creates the service.
func New(db *store.DB, clk clock.Clock, o Options, log *slog.Logger, m *obs.Metrics) *Service {
	// RateLimit attempts per RateWindow per account (four times that per
	// client address), refilled evenly: one attempt back every
	// RateWindow/RateLimit.
	limit, window := max(o.RateLimit, 1), o.RateWindow
	if window <= 0 {
		window = 15 * time.Minute
	}
	s := &Service{
		db: db, clock: clk, o: o, log: log, metrics: m,
		acct: ratelimit.NewEvery(window/time.Duration(limit), limit, clk.Now),
		addr: ratelimit.NewEvery(window/time.Duration(limit*4), limit*4, clk.Now),
	}
	if o.OIDC != nil {
		s.oidc = &oidcClient{o: *o.OIDC}
	}
	return s
}

// Options returns the service options.
func (s *Service) Options() Options { return s.o }

// PasswordLoginAllowed reports whether a password sign-in may be attempted
// for username ("" checks the global setting).
func (s *Service) PasswordLoginAllowed(username string) bool {
	if s.o.PasswordLogin {
		return true
	}
	return s.o.BreakGlassUser != "" && (username == "" || strings.EqualFold(username, s.o.BreakGlassUser))
}

func (s *Service) now() time.Time { return s.clock.Now() }

func ms(t time.Time) int64 { return t.UnixMilli() }

func fromMS(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := time.UnixMilli(v.Int64).UTC()
	return &t
}

func sha256Hex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// randomToken returns n random bytes base64url-encoded.
func randomToken(n int) string {
	return base64.RawURLEncoding.EncodeToString(randomBytes(n))
}

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

func randomBase32(n int) string { return strings.ToLower(b32.EncodeToString(randomBytes(n))) }

func init() {
	// Fail fast if the system has no entropy source.
	var b [1]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
}

func (s *Service) count(kind, outcome string) {
	if s.metrics != nil {
		s.metrics.AuthEvents.WithLabelValues(kind, outcome).Inc()
	}
}

// tx runs fn in a write transaction.
func (s *Service) tx(ctx context.Context, fn func(*store.Tx) error) error { return s.db.Tx(ctx, fn) }
