package auth

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/aurimasniekis/go-x/auth/otp"

	"github.com/aurimasniekis/go-orbit/internal/audit"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

const recoveryCodeCount = 10

// TOTPEnrollment is returned when enrolment starts. The secret is shown to the
// user once to add to an authenticator app.
type TOTPEnrollment struct {
	Secret     string `json:"secret" doc:"Base32 secret to enter into an authenticator app."`
	OTPAuthURL string `json:"otpauth_url" doc:"otpauth:// URI for QR codes."`
}

// StartTOTPEnrollment generates a pending secret for the user.
func (s *Service) StartTOTPEnrollment(ctx context.Context, userID string) (*TOTPEnrollment, error) {
	u, err := s.userByID(ctx, s.db.R, userID)
	if err != nil {
		return nil, err
	}
	if u.TOTPEnabled {
		return nil, ErrTOTPAlreadyEnabled
	}
	raw, err := authenticator.NewSecret(nil)
	if err != nil {
		return nil, err
	}
	secret := otp.EncodeSecret(raw)
	uri, err := authenticator.URI(raw, "Orbit", u.Username)
	if err != nil {
		return nil, err
	}
	if _, err := s.db.W.ExecContext(ctx, `INSERT INTO totp_enrollments(user_id, secret, created_at) VALUES (?, ?, ?)
		ON CONFLICT(user_id) DO UPDATE SET secret = excluded.secret, created_at = excluded.created_at`, userID, secret, ms(s.now())); err != nil {
		return nil, err
	}
	return &TOTPEnrollment{Secret: secret, OTPAuthURL: uri}, nil
}

// ConfirmTOTPEnrollment verifies a code against the pending secret, enables
// TOTP and returns recovery codes. The codes are shown once and stored hashed.
// The current session is marked as having passed the second factor.
func (s *Service) ConfirmTOTPEnrollment(ctx context.Context, userID, sessionID, code string) ([]string, error) {
	now := s.now()
	var codes []string
	err := s.tx(ctx, func(tx *store.Tx) error {
		var secret string
		var created int64
		if err := tx.QueryRowContext(ctx, `SELECT secret, created_at FROM totp_enrollments WHERE user_id = ?`, userID).Scan(&secret, &created); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ValidationError{"code", "start enrolment first"}
			}
			return err
		}
		if now.Sub(time.UnixMilli(created)) > 15*time.Minute {
			return ValidationError{"code", "enrolment expired; start again"}
		}
		step, ok := totpStep(secret, code, now)
		if !ok {
			return ErrInvalidCode
		}
		// The confirming code counts as used.
		if _, err := tx.ExecContext(ctx, `UPDATE users SET totp_secret = ?, totp_enabled_at = ?, totp_last_step = ?, updated_at = ?, revision = revision + 1
			WHERE id = ? AND totp_enabled_at IS NULL`, secret, ms(now), step, ms(now), userID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM totp_enrollments WHERE user_id = ?`, userID); err != nil {
			return err
		}
		var err error
		if codes, err = replaceRecoveryCodes(ctx, tx, userID); err != nil {
			return err
		}
		if sessionID != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET second_factor_ok = 1, auth_at = ? WHERE id = ?`, ms(now), sessionID); err != nil {
				return err
			}
		}
		return audit.Record(ctx, tx, now, audit.Entry{Action: "auth.totp.enable", TargetKind: "user", TargetID: userID})
	})
	return codes, err
}

// DisableTOTP removes the authenticator and recovery codes. It is refused
// when configuration requires 2FA.
func (s *Service) DisableTOTP(ctx context.Context, userID string) error {
	if s.o.RequireTOTP {
		return ErrTOTPRequired
	}
	now := s.now()
	return s.tx(ctx, func(tx *store.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE users SET totp_secret = NULL, totp_enabled_at = NULL, updated_at = ?, revision = revision + 1 WHERE id = ?`, ms(now), userID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM recovery_codes WHERE user_id = ?`, userID); err != nil {
			return err
		}
		return audit.Record(ctx, tx, now, audit.Entry{Action: "auth.totp.disable", TargetKind: "user", TargetID: userID})
	})
}

// RegenerateRecoveryCodes replaces the user's recovery codes.
func (s *Service) RegenerateRecoveryCodes(ctx context.Context, userID string) ([]string, error) {
	now := s.now()
	var codes []string
	err := s.tx(ctx, func(tx *store.Tx) error {
		u, err := s.userByID(ctx, tx, userID)
		if err != nil {
			return err
		}
		if !u.TOTPEnabled {
			return ValidationError{"totp", "enrol an authenticator first"}
		}
		if codes, err = replaceRecoveryCodes(ctx, tx, userID); err != nil {
			return err
		}
		return audit.Record(ctx, tx, now, audit.Entry{Action: "auth.recovery_codes.regenerate", TargetKind: "user", TargetID: userID})
	})
	return codes, err
}

func replaceRecoveryCodes(ctx context.Context, tx *store.Tx, userID string) ([]string, error) {
	if _, err := tx.ExecContext(ctx, `DELETE FROM recovery_codes WHERE user_id = ?`, userID); err != nil {
		return nil, err
	}
	codes := make([]string, recoveryCodeCount)
	for i := range codes {
		raw := randomBase32(10) // 16 base32 chars, 80 bits
		codes[i] = raw[:4] + "-" + raw[4:8] + "-" + raw[8:12] + "-" + raw[12:16]
		if _, err := tx.ExecContext(ctx, `INSERT INTO recovery_codes(user_id, code_hash) VALUES (?, ?)`, userID, sha256Hex(normalizeRecovery(codes[i]))); err != nil {
			return nil, err
		}
	}
	return codes, nil
}

func normalizeRecovery(c string) string {
	return strings.ToLower(strings.NewReplacer("-", "", " ", "").Replace(strings.TrimSpace(c)))
}

// authenticator is the TOTP setting: 6 digits, 30-second steps, one step of
// clock skew either way, 20-byte secrets.
var authenticator otp.TOTP

// totpStep checks code against the time steps around now and returns the step
// it matched. The replay guard is useTOTPStep, so every step of the window is
// accepted here.
func totpStep(secret, code string, now time.Time) (int64, bool) {
	raw, err := otp.DecodeSecret(secret)
	if err != nil {
		return 0, false
	}
	return authenticator.Verify(raw, strings.TrimSpace(code), now, 0)
}

// useTOTPStep records step as the user's last accepted TOTP step, or fails
// with ErrInvalidCode when a code of that step or a later one was already
// accepted: a code works once (RFC 6238 section 5.2). The conditional update
// makes concurrent uses of one code race safely.
func useTOTPStep(ctx context.Context, tx *store.Tx, userID string, step int64) error {
	res, err := tx.ExecContext(ctx, `UPDATE users SET totp_last_step = ? WHERE id = ? AND coalesce(totp_last_step, -1) < ?`, step, userID, step)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrInvalidCode
	}
	return nil
}

// checkCode accepts a TOTP code or consumes a recovery code.
func (s *Service) checkCode(ctx context.Context, tx *store.Tx, u *userRow, code string, now time.Time) (string, error) {
	if !u.TOTPEnabled {
		return "", ErrInvalidCode
	}
	if step, ok := totpStep(u.totpSecret.String, code, now); ok {
		if err := useTOTPStep(ctx, tx, u.ID, step); err != nil {
			return "", err
		}
		return "totp", nil
	}
	norm := normalizeRecovery(code)
	if len(norm) != 16 {
		return "", ErrInvalidCode
	}
	want := sha256Hex(norm)
	match, err := matchRecoveryCode(ctx, tx, u.ID, want)
	if err != nil {
		return "", err
	}
	if match == 0 {
		return "", ErrInvalidCode
	}
	if _, err := tx.ExecContext(ctx, `UPDATE recovery_codes SET used_at = ? WHERE id = ?`, ms(now), match); err != nil {
		return "", err
	}
	return "recovery_code", nil
}

// RecoveryCodesRemaining counts unused recovery codes.
func (s *Service) RecoveryCodesRemaining(ctx context.Context, userID string) (int, error) {
	var n int
	err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM recovery_codes WHERE user_id = ? AND used_at IS NULL`, userID).Scan(&n)
	return n, err
}

func matchRecoveryCode(ctx context.Context, tx *store.Tx, userID, want string) (int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, code_hash FROM recovery_codes WHERE user_id = ? AND used_at IS NULL`, userID)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var match int64
	for rows.Next() {
		var id int64
		var h string
		if err := rows.Scan(&id, &h); err != nil {
			return 0, err
		}
		// Compare every row so timing does not reveal which code matched.
		if subtle.ConstantTimeCompare([]byte(h), []byte(want)) == 1 {
			match = id
		}
	}
	return match, rows.Err()
}
