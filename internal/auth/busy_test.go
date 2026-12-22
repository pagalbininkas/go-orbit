package auth

import (
	"context"
	"slices"
	"testing"

	"github.com/aurimasniekis/go-orbit/internal/store/storetest"
)

func newBusyOAuthEnv(t *testing.T) (*oauthEnv, *storetest.BusyCommits) {
	busy := &storetest.BusyCommits{}
	return newOAuthEnv(t, busy.Options()...), busy
}

func (e *oauthEnv) exec(q string, args ...any) {
	e.t.Helper()
	if _, err := e.s.db.W.Exec(q, args...); err != nil {
		e.t.Fatal(err)
	}
}

func (e *oauthEnv) tokenRows() (n int) {
	e.t.Helper()
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM oauth_tokens`).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// TestOAuthTokensSurviveABusyCommit: with the first commit refused as busy,
// a code exchange and a refresh each issue one pair of tokens and one audit
// row, and the tokens returned are the ones stored.
func TestOAuthTokensSurviveABusyCommit(t *testing.T) {
	e, busy := newBusyOAuthEnv(t)
	ctx := context.Background()
	c := e.client()
	verifier, challenge := pkce()
	d, err := e.s.ApproveOAuthRequest(e.session(e.admin), e.request(c, "items.read", challenge), []Permission{PermItemsRead})
	if err != nil {
		t.Fatal(err)
	}
	var tok *OAuthTokenResponse
	for i, step := range []func() (*OAuthTokenResponse, error){
		func() (*OAuthTokenResponse, error) {
			return e.s.ExchangeOAuthCode(ctx, c, OAuthCodeExchange{Code: d.Code, RedirectURI: testRedirect, CodeVerifier: verifier})
		},
		func() (*OAuthTokenResponse, error) {
			return e.s.RefreshOAuthToken(ctx, c, OAuthRefresh{RefreshToken: tok.RefreshToken})
		},
	} {
		before := storetest.Records(t, e.s.db.R)
		busy.Arm(nil)
		tok, err = step()
		if n := busy.Disarm(); err != nil || n != 1 {
			t.Fatalf("step %d: %v, %d busy commits", i, err, n)
		}
		after := storetest.Records(t, e.s.db.R)
		if after != [3]int64{before[0] + 1, before[1], before[2]} || e.auditCount("oauth.token.issue") != i+1 || e.tokenRows() != 2*(i+1) {
			t.Fatalf("step %d: rows %v, were %v; %d tokens", i, after, before, e.tokenRows())
		}
		if _, err := e.s.AuthenticateOAuthToken(ctx, tok.AccessToken); err != nil {
			t.Fatalf("step %d: the returned token is not the stored one: %v", i, err)
		}
	}
}

// TestOAuthReuseSeenOnlyBeforeABusyCommit: an attempt that was rolled back
// found the credential used; the one that counts did not, so its result
// carries no trace of the first.
func TestOAuthReuseSeenOnlyBeforeABusyCommit(t *testing.T) {
	ctx := context.Background()
	t.Run("code", func(t *testing.T) {
		e, busy := newBusyOAuthEnv(t)
		cn := e.connect(e.admin)
		busy.Arm(func() { e.exec(`UPDATE oauth_codes SET used_at = NULL`) })
		tok, err := e.s.ExchangeOAuthCode(ctx, cn.client, OAuthCodeExchange{Code: cn.decision.Code, RedirectURI: testRedirect, CodeVerifier: cn.verifier})
		if n := busy.Disarm(); n != 1 || err != nil || tok == nil {
			t.Fatalf("%v %v, %d busy commits", tok, err, n)
		}
		if e.grantRevoked(cn.decision.GrantID) != "" || e.auditCount("oauth.code.reused") != 0 {
			t.Fatal("the rolled back attempt left something behind")
		}
	})
	t.Run("refresh token", func(t *testing.T) {
		e, busy := newBusyOAuthEnv(t)
		cn := e.connect(e.admin)
		in := OAuthRefresh{RefreshToken: cn.tokens.RefreshToken}
		if _, err := e.s.RefreshOAuthToken(ctx, cn.client, in); err != nil {
			t.Fatal(err)
		}
		busy.Arm(func() { e.exec(`UPDATE oauth_tokens SET rotated_at = NULL`) })
		tok, err := e.s.RefreshOAuthToken(ctx, cn.client, in)
		if n := busy.Disarm(); n != 1 || err != nil || tok == nil {
			t.Fatalf("%v %v, %d busy commits", tok, err, n)
		}
		if e.grantRevoked(cn.decision.GrantID) != "" || e.auditCount("oauth.refresh.reused") != 0 {
			t.Fatal("the rolled back attempt left something behind")
		}
	})
	t.Run("reuse", func(t *testing.T) {
		e, busy := newBusyOAuthEnv(t)
		cn := e.connect(e.admin)
		busy.Arm(nil)
		_, err := e.s.ExchangeOAuthCode(ctx, cn.client, OAuthCodeExchange{Code: cn.decision.Code, RedirectURI: testRedirect, CodeVerifier: cn.verifier})
		if n := busy.Disarm(); n != 1 || oauthCode(err) != OAuthInvalidGrant {
			t.Fatalf("%v, %d busy commits", err, n)
		}
		if e.auditCount("oauth.code.reused") != 1 || e.auditCount("oauth.grant.revoke") != 1 {
			t.Fatal("reuse not audited exactly once")
		}
	})
}

// TestOAuthConsentSeenOnlyBeforeABusyCommit: a remembered consent that is
// gone when the transaction runs again does not preselect anything.
func TestOAuthConsentSeenOnlyBeforeABusyCommit(t *testing.T) {
	e, busy := newBusyOAuthEnv(t)
	c := e.client()
	_, challenge := pkce()
	if _, err := e.s.ApproveOAuthRequest(e.session(e.admin), e.request(c, "items.read items.write", challenge), []Permission{PermItemsRead}); err != nil {
		t.Fatal(err)
	}
	id := e.request(c, "items.read items.write", challenge)
	busy.Arm(func() { e.exec(`DELETE FROM oauth_consents`) })
	r, err := e.s.GetOAuthRequest(e.session(e.admin), id)
	if n := busy.Disarm(); err != nil || n != 1 {
		t.Fatalf("%v, %d busy commits", err, n)
	}
	if !slices.Contains(r.Preselected, PermItemsWrite) {
		t.Fatalf("preselected %v from a consent that is gone", r.Preselected)
	}
}
