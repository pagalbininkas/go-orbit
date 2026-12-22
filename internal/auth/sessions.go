package auth

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/audit"
	"github.com/aurimasniekis/go-orbit/internal/platform/ids"
	"github.com/aurimasniekis/go-orbit/internal/platform/reqmeta"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// Session is a web session as shown to its user.
type Session struct {
	ID             string    `json:"id"`
	Method         string    `json:"method" enum:"password,oidc,break_glass"`
	CreatedAt      time.Time `json:"created_at"`
	LastSeenAt     time.Time `json:"last_seen_at"`
	ExpiresAt      time.Time `json:"expires_at" doc:"Absolute expiry; the session also ends after the idle timeout."`
	IP             string    `json:"ip,omitempty"`
	UserAgent      string    `json:"user_agent,omitempty"`
	Current        bool      `json:"current"`
	SecondFactorOK bool      `json:"second_factor_ok"`
	userID         string
	authAt         time.Time
	csrf           string
	revoked        bool
}

// SessionInfo is the validated session attached to a request.
type SessionInfo struct {
	ID        string
	UserID    string
	CSRFToken string
	Method    string
	Limit     LimitReason
}

const sessionCols = `id, user_id, method, second_factor_ok, csrf_token, created_at, auth_at, last_seen_at, absolute_expires, ip, user_agent, revoked_at`

func scanSession(sc store.Scanner) (*Session, error) {
	var s Session
	var sfa int
	var created, authAt, seen, abs int64
	var ip, ua sql.NullString
	var revoked sql.NullInt64
	if err := sc.Scan(&s.ID, &s.userID, &s.Method, &sfa, &s.csrf, &created, &authAt, &seen, &abs, &ip, &ua, &revoked); err != nil {
		return nil, err
	}
	s.SecondFactorOK = sfa == 1
	s.CreatedAt = time.UnixMilli(created).UTC()
	s.authAt = time.UnixMilli(authAt).UTC()
	s.LastSeenAt = time.UnixMilli(seen).UTC()
	s.ExpiresAt = time.UnixMilli(abs).UTC()
	s.IP, s.UserAgent = ip.String, ua.String
	s.revoked = revoked.Valid
	return &s, nil
}

func rateKeyUser(username string) string { return "u:" + strings.ToLower(strings.TrimSpace(username)) }

// reserve takes one attempt from the account's and the client address's
// budgets before a credential is checked, so concurrent requests cannot all
// pass a check made before the first failure is recorded. The returned
// refund gives the attempt back when the credential was right (successes do
// not count against the budget).
func (s *Service) reserve(ctx context.Context, username string) (refund func(), err error) {
	uk, ak := rateKeyUser(username), "a:"+reqmeta.RateKey(reqmeta.From(ctx).IP)
	refundUser, wait, ok := s.acct.Reserve(uk)
	if !ok {
		return nil, RateLimitedError{RetryAfter: wait}
	}
	refundAddr, wait, ok := s.addr.Reserve(ak)
	if !ok {
		refundUser()
		return nil, RateLimitedError{RetryAfter: wait}
	}
	return func() {
		refundUser()
		refundAddr()
	}, nil
}

// SignIn verifies a username and password and creates a session. Unknown
// users and wrong passwords produce the same error and take the same time.
func (s *Service) SignIn(ctx context.Context, username, password string) (string, *SessionInfo, error) {
	if !s.PasswordLoginAllowed(username) {
		return "", nil, ErrPasswordLoginDisabled
	}
	refund, err := s.reserve(ctx, username)
	if err != nil {
		s.count("sign_in", "rate_limited")
		s.auditDirect(ctx, audit.Entry{Action: "auth.sign_in", Outcome: audit.Denied, Details: map[string]any{"username": username, "reason": "rate_limited"}})
		return "", nil, err
	}
	u, err := s.userByName(ctx, s.db.R, strings.TrimSpace(username))
	ok := false
	if err == nil && u.passwordHash.Valid && !u.Disabled {
		var rehash bool
		ok, rehash = VerifyPassword(u.passwordHash.String, password)
		if ok && rehash {
			if h, err := HashPassword(password, 1); err == nil {
				_, _ = s.db.W.ExecContext(ctx, `UPDATE users SET password_hash = ? WHERE id = ?`, h, u.ID)
			}
		}
	} else {
		VerifyDummy(password)
	}
	if !ok {
		s.count("sign_in", "failure")
		s.auditDirect(ctx, audit.Entry{Action: "auth.sign_in", Outcome: audit.Failed, ActorID: "anonymous", ActorKind: "anonymous",
			Details: map[string]any{"username": username}})
		return "", nil, ErrInvalidCredentials
	}
	refund()
	method := "password"
	if !s.o.PasswordLogin {
		method = "break_glass"
	}
	tok, info, err := s.createSession(ctx, u, method, !u.TOTPEnabled)
	if err != nil {
		return "", nil, err
	}
	s.count("sign_in", "success")
	return tok, info, nil
}

func (s *Service) createSession(ctx context.Context, u *userRow, method string, secondFactorOK bool) (string, *SessionInfo, error) {
	now := s.now()
	tok := randomToken(32)
	id := ids.NewAt(ids.Session, now)
	m := reqmeta.From(ctx)
	csrf := randomToken(24)
	sfa := 0
	if secondFactorOK {
		sfa = 1
	}
	err := s.tx(ctx, func(tx *store.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sessions(id, token_hash, user_id, method, second_factor_ok, csrf_token, created_at, auth_at,
			last_seen_at, absolute_expires, ip, user_agent) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, sha256Hex(tok), u.ID, method, sfa, csrf, ms(now), ms(now), ms(now), ms(now.Add(s.o.AbsoluteTimeout)), m.IP, m.UserAgent); err != nil {
			return err
		}
		actx := audit.WithActor(ctx, audit.Actor{ID: u.ID, Kind: string(KindUser)})
		details := map[string]any{"method": method, "session_id": id}
		if !secondFactorOK {
			details["second_factor"] = "pending"
		}
		if method == "break_glass" {
			details["break_glass"] = true
		}
		return audit.Record(actx, tx, now, audit.Entry{Action: "auth.sign_in", TargetKind: "user", TargetID: u.ID, Details: details})
	})
	if err != nil {
		return "", nil, err
	}
	info := &SessionInfo{ID: id, UserID: u.ID, CSRFToken: csrf, Method: method, Limit: s.limitFor(u, method, secondFactorOK)}
	return tok, info, nil
}

func (s *Service) limitFor(u *userRow, method string, secondFactorOK bool) LimitReason {
	switch {
	case !secondFactorOK:
		return LimitSecondFactor
	case s.o.RequireTOTP && !u.TOTPEnabled && method != "oidc":
		return LimitTOTPEnrollment
	}
	return LimitNone
}

// ErrSessionInvalid means the cookie does not name a live session.
var ErrSessionInvalid = errors.New("session expired or signed out")

// ValidateSession resolves a session cookie value. It enforces revocation,
// idle and absolute expiry, and the user's current state, so ending a
// session or disabling a user takes effect on the next request.
func (s *Service) ValidateSession(ctx context.Context, token string, touch bool) (*Principal, *SessionInfo, error) {
	if token == "" || len(token) > 128 {
		return nil, nil, ErrSessionInvalid
	}
	sess, err := scanSession(s.db.R.QueryRowContext(ctx, `SELECT `+sessionCols+` FROM sessions WHERE token_hash = ?`, sha256Hex(token)))
	if err != nil {
		return nil, nil, ErrSessionInvalid
	}
	now := s.now()
	if sess.revoked || !now.Before(sess.ExpiresAt) || now.Sub(sess.LastSeenAt) > s.o.IdleTimeout {
		return nil, nil, ErrSessionInvalid
	}
	u, err := s.userByID(ctx, s.db.R, sess.userID)
	if err != nil || u.Disabled {
		return nil, nil, ErrSessionInvalid
	}
	if sess.Method == "break_glass" && !s.PasswordLoginAllowed(u.Username) {
		return nil, nil, ErrSessionInvalid
	}
	if touch && now.Sub(sess.LastSeenAt) > 30*time.Second {
		_, _ = s.db.W.ExecContext(ctx, `UPDATE sessions SET last_seen_at = ? WHERE id = ? AND revoked_at IS NULL`, ms(now), sess.ID)
	}
	limit := s.limitFor(u, sess.Method, sess.SecondFactorOK)
	p := &Principal{Kind: KindUser, UserID: u.ID, Username: u.Username, Role: u.Role, Perms: permSet(RolePermissions(u.Role)),
		AuthMethod: sess.Method, SessionID: sess.ID, Limit: limit, AuthAt: sess.authAt}
	return p, &SessionInfo{ID: sess.ID, UserID: u.ID, CSRFToken: sess.csrf, Method: sess.Method, Limit: limit}, nil
}

// VerifySecondFactor accepts a TOTP code or a recovery code for a session
// that signed in with a password, lifting the second-factor limit.
func (s *Service) VerifySecondFactor(ctx context.Context, sessionID, userID, code string) error {
	u, err := s.userByID(ctx, s.db.R, userID)
	if err != nil {
		return err
	}
	refund, err := s.reserve(ctx, u.Username)
	if err != nil {
		return err
	}
	now := s.now()
	err = s.tx(ctx, func(tx *store.Tx) error {
		method, err := s.checkCode(ctx, tx, u, code, now)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET second_factor_ok = 1, auth_at = ? WHERE id = ? AND user_id = ?`, ms(now), sessionID, userID); err != nil {
			return err
		}
		return audit.Record(ctx, tx, now, audit.Entry{Action: "auth.second_factor", TargetKind: "user", TargetID: userID, Details: map[string]any{"method": method}})
	})
	if err != nil {
		if errors.Is(err, ErrInvalidCode) {
			s.count("second_factor", "failure")
			s.auditDirect(ctx, audit.Entry{Action: "auth.second_factor", Outcome: audit.Failed, TargetKind: "user", TargetID: userID})
		} else {
			refund()
		}
		return err
	}
	refund()
	s.count("second_factor", "success")
	return nil
}

// Reauthenticate refreshes the session's authentication time after the user
// proves their identity again with their password or an authenticator code.
func (s *Service) Reauthenticate(ctx context.Context, sessionID, userID, password, code string) error {
	u, err := s.userByID(ctx, s.db.R, userID)
	if err != nil {
		return err
	}
	refund, err := s.reserve(ctx, u.Username)
	if err != nil {
		return err
	}
	now := s.now()
	ok := false
	step := int64(-1)
	switch {
	case password != "" && u.passwordHash.Valid:
		ok, _ = VerifyPassword(u.passwordHash.String, password)
	case code != "" && u.TOTPEnabled:
		step, ok = s.userTOTPStep(ctx, u, code, now)
	}
	if !ok {
		s.auditDirect(ctx, audit.Entry{Action: "auth.reauth", Outcome: audit.Failed, TargetKind: "user", TargetID: userID})
		return ErrInvalidCredentials
	}
	err = s.tx(ctx, func(tx *store.Tx) error {
		if step >= 0 {
			if err := useTOTPStep(ctx, tx, userID, step); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET auth_at = ? WHERE id = ? AND user_id = ?`, ms(now), sessionID, userID); err != nil {
			return err
		}
		return audit.Record(ctx, tx, now, audit.Entry{Action: "auth.reauth", TargetKind: "user", TargetID: userID})
	})
	if errors.Is(err, ErrInvalidCode) {
		s.auditDirect(ctx, audit.Entry{Action: "auth.reauth", Outcome: audit.Failed, TargetKind: "user", TargetID: userID,
			Details: map[string]any{"reason": "code_reused"}})
		return ErrInvalidCredentials
	}
	if err == nil {
		refund()
	}
	return err
}

// SignOut ends one session.
func (s *Service) SignOut(ctx context.Context, sessionID string) error {
	now := s.now()
	return s.tx(ctx, func(tx *store.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`, ms(now), sessionID); err != nil {
			return err
		}
		return audit.Record(ctx, tx, now, audit.Entry{Action: "auth.sign_out", TargetKind: "session", TargetID: sessionID})
	})
}

// ListSessions returns the user's live sessions, newest first.
func (s *Service) ListSessions(ctx context.Context, userID, currentID string) ([]Session, error) {
	now := s.now()
	rows, err := store.Query(ctx, s.db.R, func(r store.Scanner) (Session, error) {
		ss, err := scanSession(r)
		if err != nil {
			return Session{}, err
		}
		return *ss, nil
	}, `SELECT `+sessionCols+` FROM sessions WHERE user_id = ? AND revoked_at IS NULL AND absolute_expires > ? ORDER BY created_at DESC`,
		userID, ms(now))
	if err != nil {
		return nil, err
	}
	out := rows[:0]
	for _, ss := range rows {
		if now.Sub(ss.LastSeenAt) > s.o.IdleTimeout {
			continue
		}
		ss.Current = ss.ID == currentID
		out = append(out, ss)
	}
	return out, nil
}

// RevokeSession ends one of the user's sessions. It takes effect on that
// session's next request.
func (s *Service) RevokeSession(ctx context.Context, userID, sessionID string) error {
	now := s.now()
	return s.tx(ctx, func(tx *store.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE sessions SET revoked_at = ? WHERE id = ? AND user_id = ? AND revoked_at IS NULL`, ms(now), sessionID, userID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return audit.Record(ctx, tx, now, audit.Entry{Action: "auth.session.revoke", TargetKind: "session", TargetID: sessionID})
	})
}

func (s *Service) revokeUserSessions(ctx context.Context, tx *store.Tx, userID, exceptID string, now time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE sessions SET revoked_at = ? WHERE user_id = ? AND id != ? AND revoked_at IS NULL`, ms(now), userID, exceptID)
	return err
}

// PurgeSessions deletes long-expired session rows and OIDC flows.
func (s *Service) PurgeSessions(ctx context.Context) error {
	cutoff := ms(s.now().Add(-7 * 24 * time.Hour))
	if _, err := s.db.W.ExecContext(ctx, `DELETE FROM sessions WHERE absolute_expires < ? OR revoked_at < ?`, cutoff, cutoff); err != nil {
		return err
	}
	_, err := s.db.W.ExecContext(ctx, `DELETE FROM oidc_flows WHERE expires_at < ?`, ms(s.now()))
	return err
}

// auditDirect records an entry outside a business transaction (failures).
func (s *Service) auditDirect(ctx context.Context, e audit.Entry) {
	if err := audit.Record(ctx, s.db.W, s.now(), e); err != nil {
		s.log.WarnContext(ctx, "audit.write_failed", "action", e.Action, "err", err)
	}
}

// SessionCan reports whether a session may still be used and its user's role,
// as it is now, holds perm. A session may be used while it is not revoked
// (signed out or ended from settings), within its absolute lifetime, and its
// user not disabled. Long-lived streams re-check it while they run.
func (s *Service) SessionCan(ctx context.Context, sessionID string, perm Permission) (bool, error) {
	var role string
	err := s.db.R.QueryRowContext(ctx, `SELECT u.role FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.id = ? AND s.revoked_at IS NULL AND s.absolute_expires > ? AND u.disabled_at IS NULL`, sessionID, ms(s.now())).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && slices.Contains(RolePermissions(Role(role)), perm), err
}
