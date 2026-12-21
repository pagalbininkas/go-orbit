package auth

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-x/auth/otp"
	"github.com/aurimasniekis/go-x/auth/password"
)

// These values were written by Orbit 0.4.0 to its database; they must keep
// working.
const (
	hash040     = "$argon2id$v=19$m=65536,t=3,p=2$bv8E14toWsKjpIxGuqz41A$p17Cg18j1ummURblozALky/py9wteq8Tib3Z+sDJTlk"
	secret040   = "ERBKLMYT356CDAVFEQVIEBGKUE3VF342"
	recovery040 = "utur-5non-2qdd-bask" // Orbit's alphabet has o, i and l
	codeHash040 = "8f95dde29ef80bfb656182c48ce0f26d61791a8da816e83d3417006188d13b8f"
	// "pässwörd": 8 characters in 10 bytes, accepted at a minimum of 10 bytes.
	shortHash040 = "$argon2id$v=19$m=65536,t=3,p=2$G9RsNCswP3B48G2X9LoQ1g$oJgcUOiGY/tAvj9FaHM+dlbHHoqz8xDOSmE61zUterw"
)

func TestCredentialsFrom040StillWork(t *testing.T) {
	s, clk, ctx, u := newTestService(t)
	if _, err := s.db.W.ExecContext(ctx, `UPDATE users SET password_hash = ?, totp_secret = ?, totp_enabled_at = ? WHERE id = ?`,
		hash040, secret040, ms(clk.Now()), u.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.W.ExecContext(ctx, `INSERT INTO recovery_codes(user_id, code_hash) VALUES (?, ?)`, u.ID, codeHash040); err != nil {
		t.Fatal(err)
	}
	_, info, err := s.SignIn(ctx, "ann", testPassword)
	if err != nil {
		t.Fatalf("password: %v", err)
	}
	if err := s.VerifySecondFactor(ctx, info.ID, u.ID, code(t, secret040, clk.Now())); err != nil {
		t.Fatalf("authenticator code: %v", err)
	}
	clk.Advance(time.Minute)
	if err := s.VerifySecondFactor(ctx, info.ID, u.ID, recovery040); err != nil {
		t.Fatalf("recovery code: %v", err)
	}
}

// The minimum counts characters, and applies to new passwords only.
func TestPasswordMinimumCountsCharacters(t *testing.T) {
	const pw = "pässwörd" // 8 characters, 10 bytes
	if ok, rehash := VerifyPassword(shortHash040, pw); !ok || rehash {
		t.Fatalf("stored short password: ok %v, rehash %v", ok, rehash)
	}
	var short PasswordTooShortError
	if _, err := HashPassword(pw, 10); !errors.As(err, &short) || short.Min != 10 {
		t.Fatalf("10 bytes passed a minimum of 10 characters: %v", err)
	}
	if _, err := HashPassword(pw, 8); err != nil {
		t.Fatal(err)
	}
	if _, err := HashPassword("", 1); !errors.As(err, &short) {
		t.Fatalf("empty password: %v", err)
	}
	if _, err := HashPassword(strings.Repeat("a", PasswordMaxBytes+1), 8); !errors.Is(err, ErrPasswordTooLong) {
		t.Fatalf("long password: %v", err)
	}
	if _, err := HashPassword("nul\x00 byte password", 8); !errors.Is(err, ErrPasswordInvalid) {
		t.Fatalf("NUL byte: %v", err)
	}
}

// A hash with older parameters is replaced at sign-in even when the password
// is shorter than today's minimum.
func TestRehashAtSignInIgnoresMinimum(t *testing.T) {
	s, _, ctx, u := newTestService(t)
	s.o.PasswordMinBytes = 64
	old := weakHash(t, testPassword)
	if _, err := s.db.W.ExecContext(ctx, `UPDATE users SET password_hash = ? WHERE id = ?`, old, u.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.SignIn(ctx, "ann", testPassword); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := s.db.R.QueryRowContext(ctx, `SELECT password_hash FROM users WHERE id = ?`, u.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if ok, rehash := VerifyPassword(stored, testPassword); stored == old || !ok || rehash {
		t.Fatalf("not rehashed: ok %v, rehash %v", ok, rehash)
	}
}

func weakHash(t *testing.T, pw string) string {
	t.Helper()
	h, err := password.New(password.WithParams(password.OWASPMinimumParams()))
	if err != nil {
		t.Fatal(err)
	}
	out, err := h.Hash(t.Context(), pw)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// The enrolment URI names Orbit and carries the secret an app needs.
func TestTOTPEnrollmentURI(t *testing.T) {
	s, _, ctx, u := newTestService(t)
	en, err := s.StartTOTPEnrollment(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := "otpauth://totp/Orbit:ann?secret=" + en.Secret + "&issuer=Orbit&algorithm=SHA1&digits=6&period=30"
	if raw, err := otp.DecodeSecret(en.Secret); err != nil || len(raw) != 20 || en.OTPAuthURL != want {
		t.Fatalf("secret %d bytes (%v), uri %s", len(raw), err, en.OTPAuthURL)
	}
}
