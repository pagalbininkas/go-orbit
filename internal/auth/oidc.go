package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/aurimasniekis/go-orbit/internal/audit"
	"github.com/aurimasniekis/go-orbit/internal/platform/ids"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// OIDCOptions configure the single OIDC provider.
type OIDCOptions struct {
	Issuer            string
	ClientID          string
	ClientSecret      string
	Scopes            []string
	RedirectURL       string
	DisplayName       string
	AllowProvisioning bool
}

type oidcClient struct {
	o        OIDCOptions
	mu       sync.Mutex
	provider *oidc.Provider
	verifier *oidc.IDTokenVerifier
	conf     *oauth2.Config
}

// OIDC errors safe to show.
var (
	ErrOIDCDisabled  = errors.New("single sign-on is not configured")
	ErrOIDCState     = errors.New("the sign-in request expired or was already used; start again")
	ErrOIDCUnlinked  = errors.New("this single sign-on identity is not linked to a Orbit user; sign in with a password and link it from your profile, or ask an administrator")
	ErrOIDCLinkTaken = errors.New("this single sign-on identity is already linked to another user")
)

// OIDCEnabled reports whether a provider is configured.
func (s *Service) OIDCEnabled() bool { return s.oidc != nil }

// OIDCDisplayName returns the sign-in button label.
func (s *Service) OIDCDisplayName() string {
	if s.oidc == nil {
		return ""
	}
	return s.oidc.o.DisplayName
}

func (c *oidcClient) init(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.provider != nil {
		return nil
	}
	p, err := oidc.NewProvider(ctx, c.o.Issuer)
	if err != nil {
		return fmt.Errorf("oidc discovery: %w", err)
	}
	c.provider = p
	c.verifier = p.Verifier(&oidc.Config{ClientID: c.o.ClientID})
	c.conf = &oauth2.Config{ClientID: c.o.ClientID, ClientSecret: c.o.ClientSecret, Endpoint: p.Endpoint(), RedirectURL: c.o.RedirectURL, Scopes: c.o.Scopes}
	return nil
}

// OIDCStart begins an authorisation-code flow with PKCE, state and nonce.
// purpose is "login" or "link" (userID required for link). next is the path
// a login returns to; it is kept only when SafeNext accepts it. It returns the
// provider URL and the raw state, which the caller binds to a cookie.
func (s *Service) OIDCStart(ctx context.Context, purpose, userID, next string) (redirect, state string, err error) {
	if s.oidc == nil {
		return "", "", ErrOIDCDisabled
	}
	if err := s.oidc.init(ctx); err != nil {
		return "", "", err
	}
	state = randomToken(24)
	nonce := randomToken(24)
	verifier := oauth2.GenerateVerifier()
	var uid any
	if purpose == "link" {
		uid = userID
	}
	var nx any
	if safe, ok := SafeNext(next); ok && purpose == "login" {
		nx = safe
	}
	if _, err := s.db.W.ExecContext(ctx, `INSERT INTO oidc_flows(state_hash, nonce, verifier, purpose, user_id, next, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		sha256Hex(state), nonce, verifier, purpose, uid, nx, ms(s.now().Add(10*time.Minute))); err != nil {
		return "", "", err
	}
	u := s.oidc.conf.AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier))
	return u, state, nil
}

// OIDCResult is the outcome of a callback.
type OIDCResult struct {
	Purpose string
	Token   string // new session token for login
	Session *SessionInfo
	UserID  string
	Next    string // validated same-origin path to continue to after a login; empty means the default
}

// OIDCCallback completes the flow: it checks the state (and that it matches
// the browser's state cookie), exchanges the code with the PKCE verifier and
// verifies the ID token's signature, issuer, audience, expiry and nonce. A
// login succeeds only for an identity explicitly linked by subject, unless
// provisioning is enabled.
func (s *Service) OIDCCallback(ctx context.Context, state, cookieState, code string) (*OIDCResult, error) {
	if s.oidc == nil {
		return nil, ErrOIDCDisabled
	}
	if err := s.oidc.init(ctx); err != nil {
		return nil, err
	}
	if state == "" || state != cookieState {
		return nil, ErrOIDCState
	}
	var nonce, verifier, purpose string
	var userID, next sql.NullString
	var exp int64
	err := s.tx(ctx, func(tx *store.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT nonce, verifier, purpose, user_id, next, expires_at FROM oidc_flows WHERE state_hash = ?`, sha256Hex(state)).
			Scan(&nonce, &verifier, &purpose, &userID, &next, &exp); err != nil {
			return ErrOIDCState
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM oidc_flows WHERE state_hash = ?`, sha256Hex(state))
		return err
	})
	if err != nil {
		return nil, err
	}
	if s.now().UnixMilli() > exp {
		return nil, ErrOIDCState
	}
	tok, err := s.oidc.conf.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		s.auditDirect(ctx, audit.Entry{Action: "auth.oidc", Outcome: audit.Failed, Details: map[string]any{"stage": "exchange"}})
		return nil, errors.New("the identity provider rejected the sign-in")
	}
	rawID, _ := tok.Extra("id_token").(string)
	idt, err := s.oidc.verifier.Verify(ctx, rawID)
	if err != nil || idt.Nonce != nonce {
		s.auditDirect(ctx, audit.Entry{Action: "auth.oidc", Outcome: audit.Failed, Details: map[string]any{"stage": "verify"}})
		return nil, errors.New("the identity token could not be verified")
	}
	var claims struct {
		Email             string `json:"email"`
		PreferredUsername string `json:"preferred_username"`
		Name              string `json:"name"`
	}
	_ = idt.Claims(&claims)
	switch purpose {
	case "link":
		if err := s.linkIdentity(ctx, userID.String, idt.Issuer, idt.Subject, claims.Email); err != nil {
			return nil, err
		}
		return &OIDCResult{Purpose: "link", UserID: userID.String}, nil
	default:
		res, err := s.oidcLogin(ctx, idt.Issuer, idt.Subject, claims.Email, claims.PreferredUsername, claims.Name)
		if err != nil {
			return nil, err
		}
		// Checked again on the way out: the stored value is only trusted once SafeNext agrees.
		if safe, ok := SafeNext(next.String); ok {
			res.Next = safe
		}
		return res, nil
	}
}

func (s *Service) linkIdentity(ctx context.Context, userID, issuer, subject, email string) error {
	now := s.now()
	return s.tx(ctx, func(tx *store.Tx) error {
		var other string
		err := tx.QueryRowContext(ctx, `SELECT user_id FROM oidc_links WHERE issuer = ? AND subject = ?`, issuer, subject).Scan(&other)
		switch {
		case err == nil && other == userID:
			return nil
		case err == nil:
			return ErrOIDCLinkTaken
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		id := ids.NewAt(ids.OIDCLink, now)
		if _, err := tx.ExecContext(ctx, `INSERT INTO oidc_links(id, user_id, issuer, subject, email, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
			id, userID, issuer, subject, nullStr(email), ms(now)); err != nil {
			return err
		}
		actx := audit.WithActor(ctx, audit.Actor{ID: userID, Kind: string(KindUser)})
		return audit.Record(actx, tx, now, audit.Entry{Action: "auth.oidc.link", TargetKind: "user", TargetID: userID, Details: map[string]any{"link_id": id}})
	})
}

func (s *Service) oidcLogin(ctx context.Context, issuer, subject, email, preferred, name string) (*OIDCResult, error) {
	var userID string
	err := s.db.R.QueryRowContext(ctx, `SELECT user_id FROM oidc_links WHERE issuer = ? AND subject = ?`, issuer, subject).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		if !s.oidc.o.AllowProvisioning {
			s.count("oidc_sign_in", "unlinked")
			s.auditDirect(ctx, audit.Entry{Action: "auth.sign_in", Outcome: audit.Denied, Details: map[string]any{"method": "oidc", "reason": "unlinked_identity"}})
			return nil, ErrOIDCUnlinked
		}
		uname := preferred
		if uname == "" || !usernameRE.MatchString(uname) {
			uname = "sso-" + randomBase32(5)[:8]
		}
		u, err := s.CreateUser(WithPrincipal(ctx, System), CreateUserInput{Username: uname, DisplayName: name, Role: RoleMember})
		if err != nil {
			return nil, err
		}
		if err := s.linkIdentity(ctx, u.ID, issuer, subject, email); err != nil {
			return nil, err
		}
		userID = u.ID
	} else if err != nil {
		return nil, err
	}
	u, err := s.userByID(ctx, s.db.R, userID)
	if err != nil || u.Disabled {
		return nil, ErrOIDCUnlinked
	}
	tok, info, err := s.createSession(ctx, u, "oidc", true)
	if err != nil {
		return nil, err
	}
	s.count("oidc_sign_in", "success")
	return &OIDCResult{Purpose: "login", Token: tok, Session: info, UserID: u.ID}, nil
}

// OIDCLink is a linked identity.
type OIDCLink struct {
	ID        string    `json:"id"`
	Issuer    string    `json:"issuer"`
	Subject   string    `json:"subject"`
	Email     string    `json:"email,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// ListOIDCLinks returns the user's linked identities.
func (s *Service) ListOIDCLinks(ctx context.Context, userID string) ([]OIDCLink, error) {
	return store.Query(ctx, s.db.R, func(r store.Scanner) (OIDCLink, error) {
		var l OIDCLink
		var email sql.NullString
		var created int64
		err := r.Scan(&l.ID, &l.Issuer, &l.Subject, &email, &created)
		l.Email, l.CreatedAt = email.String, time.UnixMilli(created).UTC()
		return l, err
	}, `SELECT id, issuer, subject, email, created_at FROM oidc_links WHERE user_id = ? ORDER BY created_at`, userID)
}

// UnlinkOIDC removes a linked identity. A user without a password keeps at
// least one link so they can still sign in.
func (s *Service) UnlinkOIDC(ctx context.Context, userID, linkID string) error {
	now := s.now()
	return s.tx(ctx, func(tx *store.Tx) error {
		u, err := s.userByID(ctx, tx, userID)
		if err != nil {
			return err
		}
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM oidc_links WHERE user_id = ?`, userID).Scan(&n); err != nil {
			return err
		}
		if !u.passwordHash.Valid && n <= 1 {
			return ForbiddenError{"set a password before removing your only single sign-on link"}
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM oidc_links WHERE id = ? AND user_id = ?`, linkID, userID)
		if err != nil {
			return err
		}
		if k, _ := res.RowsAffected(); k == 0 {
			return ErrNotFound
		}
		return audit.Record(ctx, tx, now, audit.Entry{Action: "auth.oidc.unlink", TargetKind: "user", TargetID: userID, Details: map[string]any{"link_id": linkID}})
	})
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}
