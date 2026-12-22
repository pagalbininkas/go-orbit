package auth

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/aurimasniekis/go-x/auth/otp"

	"github.com/aurimasniekis/go-orbit/internal/store"
	"github.com/aurimasniekis/go-orbit/migrations"
	"github.com/aurimasniekis/go-x/clock"
	"github.com/aurimasniekis/go-x/sqlitedb"
)

const testPassword = "correct horse battery"

func newTestService(t *testing.T, opts ...sqlitedb.Option) (*Service, *clock.Fake, context.Context, *User) {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(ctx, store.Options{Path: t.TempDir() + "/orbit.db", Migrations: migrations.Main(), SQLite: opts})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	clk := clock.NewFake(time.Date(2026, 11, 15, 9, 0, 0, 0, time.UTC))
	s := New(db, clk, Options{PasswordMinBytes: 8, PasswordLogin: true, IdleTimeout: 24 * time.Hour, AbsoluteTimeout: 720 * time.Hour,
		ReauthWindow: 10 * time.Minute, RateLimit: 5, RateWindow: 15 * time.Minute}, nil, nil)
	sys := WithPrincipal(ctx, System)
	u, err := s.CreateUser(sys, CreateUserInput{Username: "ann", DisplayName: "Ann", Role: RoleAdmin, Password: testPassword})
	if err != nil {
		t.Fatal(err)
	}
	return s, clk, sys, u
}

// parallel runs n calls of f at once and counts the errors by kind.
func parallel(n int, f func() error) (invalid, limited, other int) {
	var mu sync.Mutex
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			err := f()
			var rl RateLimitedError
			mu.Lock()
			defer mu.Unlock()
			switch {
			case errors.As(err, &rl):
				limited++
			case errors.Is(err, ErrInvalidCredentials), errors.Is(err, ErrInvalidCode):
				invalid++
			default:
				other++
			}
		}()
	}
	close(start)
	wg.Wait()
	return invalid, limited, other
}

// TestSignInBurstStaysWithinLimit: concurrent wrong passwords get exactly
// the budget of guesses, not one each (AUTH-01).
func TestSignInBurstStaysWithinLimit(t *testing.T) {
	s, clk, ctx, _ := newTestService(t)
	invalid, limited, other := parallel(40, func() error {
		_, _, err := s.SignIn(ctx, "ann", "wrong password")
		return err
	})
	if invalid != 5 || limited != 35 || other != 0 {
		t.Fatalf("invalid %d, limited %d, other %d; want 5 guesses", invalid, limited, other)
	}
	// Locked out even with the right password.
	if _, _, err := s.SignIn(ctx, "ann", testPassword); !errors.As(err, new(RateLimitedError)) {
		t.Fatalf("right password while locked: %v", err)
	}
	// One attempt comes back every window/limit = 3 minutes (AUTH-09).
	clk.Advance(3*time.Minute - time.Second)
	if _, _, err := s.SignIn(ctx, "ann", testPassword); !errors.As(err, new(RateLimitedError)) {
		t.Fatalf("refilled too early: %v", err)
	}
	clk.Advance(time.Second)
	if _, _, err := s.SignIn(ctx, "ann", testPassword); err != nil {
		t.Fatalf("after one refill: %v", err)
	}
	// A success gives its attempt back.
	if _, _, err := s.SignIn(ctx, "ann", testPassword); err != nil {
		t.Fatalf("second success: %v", err)
	}
}

func enableTOTP(t *testing.T, s *Service, clk *clock.Fake, ctx context.Context, u *User) string {
	t.Helper()
	en, err := s.StartTOTPEnrollment(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ConfirmTOTPEnrollment(ctx, u.ID, "", code(t, en.Secret, clk.Now())); err != nil {
		t.Fatal(err)
	}
	clk.Advance(30 * time.Second) // the confirming code is used
	return en.Secret
}

func code(t *testing.T, secret string, at time.Time) string {
	t.Helper()
	raw, err := otp.DecodeSecret(secret)
	if err != nil {
		t.Fatal(err)
	}
	return authenticator.Code(raw, authenticator.Step(at))
}

func TestSecondFactorBurstStaysWithinLimit(t *testing.T) {
	s, clk, ctx, u := newTestService(t)
	enableTOTP(t, s, clk, ctx, u)
	_, info, err := s.SignIn(ctx, "ann", testPassword)
	if err != nil {
		t.Fatal(err)
	}
	invalid, limited, other := parallel(40, func() error { return s.VerifySecondFactor(ctx, info.ID, u.ID, "000000") })
	if invalid != 5 || limited != 35 || other != 0 {
		t.Fatalf("invalid %d, limited %d, other %d; want 5 guesses", invalid, limited, other)
	}
}

// TestTOTPCodeReplayRefused: a code is accepted once, for any session or
// re-authentication (AUTH-10).
func TestTOTPCodeReplayRefused(t *testing.T) {
	s, clk, ctx, u := newTestService(t)
	secret := enableTOTP(t, s, clk, ctx, u)
	_, a, err := s.SignIn(ctx, "ann", testPassword)
	if err != nil {
		t.Fatal(err)
	}
	_, b, err := s.SignIn(ctx, "ann", testPassword)
	if err != nil {
		t.Fatal(err)
	}
	c := code(t, secret, clk.Now())
	if err := s.VerifySecondFactor(ctx, a.ID, u.ID, c); err != nil {
		t.Fatal(err)
	}
	if err := s.VerifySecondFactor(ctx, b.ID, u.ID, c); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("replayed code on another session: %v", err)
	}
	if err := s.Reauthenticate(ctx, a.ID, u.ID, "", c); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("replayed code for re-auth: %v", err)
	}
	// The previous step's code (inside the skew) is refused too, the next one works.
	if err := s.VerifySecondFactor(ctx, b.ID, u.ID, code(t, secret, clk.Now().Add(-30*time.Second))); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("older code: %v", err)
	}
	clk.Advance(30 * time.Second)
	if err := s.VerifySecondFactor(ctx, b.ID, u.ID, code(t, secret, clk.Now())); err != nil {
		t.Fatalf("next code: %v", err)
	}
	// Concurrent uses of one fresh code: exactly one wins (after the
	// failures above have refilled).
	clk.Advance(15 * time.Minute)
	fresh := code(t, secret, clk.Now())
	invalid, limited, other := parallel(4, func() error { return s.Reauthenticate(ctx, a.ID, u.ID, "", fresh) })
	if other != 1 || invalid != 3 || limited != 0 {
		t.Fatalf("concurrent reuse: %d ok, %d invalid, %d limited", other, invalid, limited)
	}
}

// TestChangePasswordIsRateLimited: the current-password check counts like a
// sign-in attempt (AUTH-05).
func TestChangePasswordIsRateLimited(t *testing.T) {
	s, _, ctx, u := newTestService(t)
	for i := range 5 {
		var ve ValidationError
		if err := s.ChangePassword(ctx, u.ID, "", "guess", "new password 123"); !errors.As(err, &ve) {
			t.Fatalf("attempt %d: %v", i, err)
		}
	}
	if err := s.ChangePassword(ctx, u.ID, "", testPassword, "new password 123"); !errors.As(err, new(RateLimitedError)) {
		t.Fatalf("over the limit: %v", err)
	}
}
