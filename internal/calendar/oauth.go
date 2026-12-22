package calendar

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"time"

	"golang.org/x/oauth2"

	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/changes"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/platform/ids"
	"github.com/aurimasniekis/go-orbit/internal/platform/secretbox"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// stateTTL is how long a Google authorisation request may take.
const stateTTL = 10 * time.Minute

// ErrGoogleNotConfigured is returned by connect without an OAuth client.
var ErrGoogleNotConfigured = domain.Conflict("Google Calendar is not configured on this server: set calendar.google.client_id and calendar.google.client_secret")

// OAuthError is a failed Google callback; Code goes into the redirect.
type OAuthError struct {
	// Code: sign_in, state, denied, failed, scope, no_refresh_token.
	Code string
}

func (e *OAuthError) Error() string { return "google connect failed: " + e.Code }

func stateHash(state string) string {
	sum := sha256.Sum256([]byte("calendar-oauth-state|" + state))
	return hex.EncodeToString(sum[:])
}

func verifierAAD(hash string) string { return "calendar_oauth_state|" + hash + "|verifier" }

// GoogleConnectURL starts the authorisation-code flow with PKCE for the
// caller's browser session and returns Google's consent URL. accountID
// reconnects that Google account instead of adding one.
func (s *Service) GoogleConnectURL(ctx context.Context, accountID string) (string, error) {
	if !s.o.Google.Configured() {
		return "", ErrGoogleNotConfigured
	}
	p := auth.FromContext(ctx)
	if p.Kind != auth.KindUser || p.SessionID == "" {
		return "", domain.Conflict("connecting Google Calendar needs a browser session")
	}
	if accountID != "" {
		r, err := s.get(ctx, s.DB.R, accountID)
		if err != nil {
			return "", err
		}
		if r.Provider != ProviderGoogle {
			return "", domain.Invalid("account_id", "is not a Google account")
		}
	}
	state := base64.RawURLEncoding.EncodeToString(secretbox.Random(32))
	verifier := oauth2.GenerateVerifier()
	h := stateHash(state)
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM calendar_oauth_states WHERE expires_at <= ? OR session_id = ?`, domain.MS(now), p.SessionID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO calendar_oauth_states(state_hash, user_id, session_id, account_id, verifier_enc, expires_at, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, h, p.UserID, p.SessionID, accountID, s.o.Box.Seal([]byte(verifier), verifierAAD(h)),
			domain.MS(now.Add(stateTTL)), domain.MS(now))
		return err
	})
	if err != nil {
		return "", err
	}
	return s.o.Google.oauth().AuthCodeURL(state, oauth2.AccessTypeOffline, oauth2.ApprovalForce, oauth2.S256ChallengeOption(verifier)), nil
}

// GoogleCallback finishes the flow: the state must have been issued to this
// session and not expired; the code is exchanged with the PKCE verifier, the
// refresh token sealed and the account created (or reconnected). It returns
// the account id.
func (s *Service) GoogleCallback(ctx context.Context, state, code, errParam string) (string, error) {
	p := auth.FromContext(ctx)
	if p.Kind != auth.KindUser || p.SessionID == "" {
		return "", &OAuthError{Code: "sign_in"}
	}
	if state == "" {
		return "", &OAuthError{Code: "state"}
	}
	h := stateHash(state)
	var userID, sessionID, accountID, verifierEnc string
	var expires int64
	err := s.Tx(ctx, func(tx *store.Tx, _ time.Time) error {
		err := tx.QueryRowContext(ctx, `SELECT user_id, session_id, account_id, verifier_enc, expires_at FROM calendar_oauth_states WHERE state_hash = ?`, h).
			Scan(&userID, &sessionID, &accountID, &verifierEnc, &expires)
		if err != nil {
			return err
		}
		// Single use, whatever happens next.
		_, err = tx.ExecContext(ctx, `DELETE FROM calendar_oauth_states WHERE state_hash = ?`, h)
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", &OAuthError{Code: "state"}
	}
	if err != nil {
		return "", err
	}
	if userID != p.UserID || sessionID != p.SessionID || !s.Clock.Now().Before(domain.FromMS(expires)) {
		return "", &OAuthError{Code: "state"}
	}
	if errParam != "" {
		return "", &OAuthError{Code: "denied"}
	}
	if !s.o.Google.Configured() {
		return "", &OAuthError{Code: "failed"}
	}
	verifier, err := s.o.Box.Open(verifierEnc, verifierAAD(h))
	if err != nil || code == "" {
		return "", &OAuthError{Code: "failed"}
	}
	g := &Google{cfg: s.o.Google, client: s.client, tokens: &tokenCache{}}
	tok, err := s.o.Google.oauth().Exchange(g.oauthCtx(ctx), code, oauth2.VerifierOption(string(verifier)))
	if err != nil {
		s.o.Log.WarnContext(ctx, "calendar.google_exchange_failed", "err", safeMessage(oauthError(ctx, err)))
		return "", &OAuthError{Code: "failed"}
	}
	if scope, _ := tok.Extra("scope").(string); scope != "" && !slices.Contains(strings.Fields(scope), GoogleScopes[0]) {
		return "", &OAuthError{Code: "scope"}
	}
	if tok.RefreshToken == "" {
		return "", &OAuthError{Code: "no_refresh_token"}
	}
	g.refresh, g.accountID = tok.RefreshToken, "pending"
	g.tokens.put(g.accountID, tok)
	cals, err := g.ListCalendars(ctx)
	if err != nil {
		s.o.Log.WarnContext(ctx, "calendar.google_list_failed", "err", safeMessage(err))
		return "", &OAuthError{Code: "failed"}
	}
	if len(cals) == 0 {
		return "", &OAuthError{Code: "failed"}
	}
	primary, _ := pickCalendar("", cals)
	email := primary.ID
	if !strings.Contains(email, "@") {
		email = ""
	}
	return s.saveGoogle(ctx, p.UserID, accountID, email, tok, cals)
}

// PruneStates deletes expired Google authorisation requests (the
// calendar.prune job).
func (s *Service) PruneStates(ctx context.Context) error {
	_, err := s.DB.W.ExecContext(ctx, `DELETE FROM calendar_oauth_states WHERE expires_at <= ?`, domain.MS(s.Clock.Now()))
	return err
}

// saveGoogle stores a connected Google account: the reconnected one, an
// existing account of the same Google user, or a new one.
func (s *Service) saveGoogle(ctx context.Context, userID, accountID, email string, tok *oauth2.Token, cals []Calendar) (string, error) {
	var id string
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		var cur *accountRow
		var err error
		switch {
		case accountID != "":
			cur, err = s.get(ctx, tx, accountID)
			if err != nil {
				return err
			}
		case email != "":
			cur, err = scanAccount(tx.QueryRowContext(ctx, `SELECT `+accountCols+` FROM calendar_accounts a WHERE a.user_id = ? AND a.provider = 'google'
				AND a.username = ?`, userID, email))
			if errors.Is(err, sql.ErrNoRows) {
				cur, err = nil, nil
			}
			if err != nil {
				return err
			}
		}
		if cur != nil {
			id = cur.ID
			def, ok := pickCalendar(cur.DefaultCalendarID, cals)
			if !ok {
				def, _ = pickCalendar("", cals)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE calendar_accounts SET credentials_enc = ?, username = ?, calendars_json = ?, default_calendar_id = ?,
				default_calendar_name = ?, status = 'active', last_error = '', last_checked_at = ?, updated_at = ?, revision = revision + 1 WHERE id = ?`,
				s.o.Box.Seal([]byte(tok.RefreshToken), credAAD(id)), email, jsonText(cals), def.ID, def.Name, domain.MS(now), domain.MS(now), id); err != nil {
				return err
			}
			if err := s.rearm(ctx, tx, now, id); err != nil {
				return err
			}
			if err := domain.Audit(ctx, tx, now, "calendar.account.reconnect", "calendar_account", id, map[string]any{"provider": ProviderGoogle}); err != nil {
				return err
			}
			return recordAccount(ctx, tx, now, changes.Updated, id, userID)
		}
		id = ids.NewAt(ids.CalAccount, now)
		def, _ := pickCalendar("", cals)
		display := "Google Calendar"
		if email != "" {
			display = "Google (" + email + ")"
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO calendar_accounts(id, user_id, provider, display_name, username, credentials_enc, default_calendar_id,
			default_calendar_name, calendars_json, last_checked_at, created_at, updated_at) VALUES (?, ?, 'google', ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, userID, display, email, s.o.Box.Seal([]byte(tok.RefreshToken), credAAD(id)), def.ID, def.Name, jsonText(cals), domain.MS(now),
			domain.MS(now), domain.MS(now)); err != nil {
			return err
		}
		if err := domain.Audit(ctx, tx, now, "calendar.account.create", "calendar_account", id, map[string]any{"provider": ProviderGoogle,
			"calendars": len(cals)}); err != nil {
			return err
		}
		return recordAccount(ctx, tx, now, changes.Created, id, userID)
	})
	if err != nil {
		return "", err
	}
	s.tokens.put(id, tok)
	return id, nil
}
