package auth

import (
	"context"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/audit"
	"github.com/aurimasniekis/go-orbit/internal/platform/netpolicy"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// Client ID Metadata Documents (draft-ietf-oauth-client-id-metadata-document,
// the MCP 2026-07-28 preferred registration). A client whose client_id is an
// https URL publishes its metadata at that URL; ChatGPT uses
// https://chatgpt.com/oauth/client.json. Orbit fetches the document when the
// client starts an authorization request, through netpolicy (public
// addresses only, https only, no redirects, time and size caps), validates
// it and keeps it in oauth_clients as a cimd client. The copy is reused until
// its HTTP cache lifetime ends, clamped to [CIMDMinCache, CIMDMaxCache]; a
// refetch that fails for a transient reason (network, timeout, 5xx) still
// uses a copy fetched less than CIMDMaxCache ago. logo_uri, client_uri and
// jwks_uri are never fetched.

// Limits of metadata document fetches and of their cache.
const (
	CIMDMinCache = 5 * time.Minute
	CIMDMaxCache = 24 * time.Hour
	CIMDMaxBytes = 16 << 10
	CIMDTimeout  = 5 * time.Second
	// cimdMaxUnused caps metadata document clients that hold no grant, and
	// cimdMaxUnusedPerHost those of one host, so that one domain cannot use
	// up the room of everyone else. At a cap a new document takes the place
	// of the oldest unused one older than OAuthUnusedEvictAfter; when there
	// is none, it is refused until the purge job or time makes room. A host is
	// the exact host name of the document URL: subdomains count separately,
	// so only the global cap and eviction bound a domain's many subdomains.
	cimdMaxUnused        = 500
	cimdMaxUnusedPerHost = 5
)

// ClientMetadataError explains why a metadata document client cannot be
// used. Reason is a short text without secrets, shown on Orbit's error page.
type ClientMetadataError struct {
	Reason string
	// Transient is set for failures that may pass (network errors,
	// timeouts, 429 and 5xx answers).
	Transient bool
	Err       error
}

func (e *ClientMetadataError) Error() string {
	if e.Err != nil {
		return "client metadata document: " + e.Reason + ": " + e.Err.Error()
	}
	return "client metadata document: " + e.Reason
}

func (e *ClientMetadataError) Unwrap() error { return e.Err }

func cimdErr(reason string) *ClientMetadataError { return &ClientMetadataError{Reason: reason} }

// IsMetadataClientID reports whether a client_id names a metadata document
// (an https URL) rather than a registered client (ocl_...).
func IsMetadataClientID(clientID string) bool { return strings.HasPrefix(clientID, "https://") }

// checkMetadataURL applies the draft's rules for a client_id URL: https,
// a host, a path, no fragment, no user information, no dot segments, at
// most 2 KiB.
func checkMetadataURL(raw string) error {
	if len(raw) > 2048 {
		return cimdErr("the client_id URL is longer than 2048 characters")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Opaque != "" {
		return cimdErr("the client_id is not a valid https URL")
	}
	if strings.Contains(raw, "#") || u.User != nil {
		return cimdErr("the client_id URL must not contain a fragment or user information")
	}
	if u.Path == "" || u.Path == "/" {
		return cimdErr("the client_id URL must have a path")
	}
	for _, seg := range strings.Split(u.EscapedPath(), "/") {
		// Percent-encoded dots (%2e, %2E) are dot segments too: a server or
		// proxy may decode them.
		dec, err := url.PathUnescape(seg)
		if err != nil {
			return cimdErr("the client_id is not a valid https URL")
		}
		if dec == "." || dec == ".." {
			return cimdErr("the client_id URL must not contain . or .. path segments")
		}
	}
	return nil
}

// MetadataFetcher fetches client ID metadata documents. Every connection
// is checked by Policy (the zero value allows public addresses only);
// redirects are not followed.
type MetadataFetcher struct {
	Policy netpolicy.Policy
	// RootCAs replaces the system roots (tests serve documents from
	// httptest TLS servers).
	RootCAs *x509.CertPool
	// Timeout bounds the whole fetch (default CIMDTimeout).
	Timeout time.Duration
	// MaxBytes caps the document (default CIMDMaxBytes).
	MaxBytes int64

	once   sync.Once
	client *http.Client
}

func (f *MetadataFetcher) timeout() time.Duration {
	if f.Timeout > 0 {
		return f.Timeout
	}
	return CIMDTimeout
}

func (f *MetadataFetcher) httpClient() *http.Client {
	f.once.Do(func() {
		t := f.timeout()
		tr := f.Policy.Transport(t)
		tr.TLSClientConfig.RootCAs = f.RootCAs
		tr.MaxResponseHeaderBytes = 32 << 10
		f.client = &http.Client{Transport: tr, Timeout: t, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
	})
	return f.client
}

// Fetch GETs a metadata document and returns its body and response headers.
// Errors are *ClientMetadataError.
func (f *MetadataFetcher) Fetch(ctx context.Context, rawURL string) ([]byte, http.Header, error) {
	maxBytes := f.MaxBytes
	if maxBytes <= 0 {
		maxBytes = CIMDMaxBytes
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" {
		return nil, nil, cimdErr("the client_id is not an https URL")
	}
	if err := f.Policy.CheckURL(u); err != nil {
		return nil, nil, &ClientMetadataError{Reason: "the client_id URL does not point to a public address", Err: err}
	}
	ctx, cancel := context.WithTimeout(ctx, f.timeout())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, nil, cimdErr("the client_id is not a valid URL")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Orbit/1 (OAuth client metadata)")
	resp, err := f.httpClient().Do(req) //nolint:gosec // destination checked by the policy on every dial
	if err != nil {
		if netpolicy.Refused(err) {
			return nil, nil, &ClientMetadataError{Reason: "the client_id URL does not point to a public address", Err: err}
		}
		return nil, nil, &ClientMetadataError{Reason: "Orbit could not fetch the app's metadata document", Transient: true, Err: err}
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return nil, nil, cimdErr("the metadata document URL redirects; Orbit does not follow redirects")
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return nil, nil, &ClientMetadataError{Reason: "the app's metadata document server answered HTTP " + strconv.Itoa(resp.StatusCode), Transient: true}
	default:
		return nil, nil, cimdErr("the app's metadata document server answered HTTP " + strconv.Itoa(resp.StatusCode))
	}
	if mt, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err != nil || (mt != "application/json" && !strings.HasSuffix(mt, "+json")) {
		return nil, nil, cimdErr("the metadata document is not served as application/json")
	}
	if resp.ContentLength > maxBytes {
		return nil, nil, cimdErr(fmt.Sprintf("the metadata document is larger than %d KiB", maxBytes>>10))
	}
	body, err := io.ReadAll(netpolicy.LimitReader(resp.Body, maxBytes))
	if errors.Is(err, netpolicy.ErrTooLarge) {
		return nil, nil, cimdErr(fmt.Sprintf("the metadata document is larger than %d KiB", maxBytes>>10))
	}
	if err != nil {
		return nil, nil, &ClientMetadataError{Reason: "Orbit could not read the app's metadata document", Transient: true, Err: err}
	}
	return body, resp.Header, nil
}

// cimdCacheTTL is how long a fetched document is used: Cache-Control
// max-age (minus Age), else Expires relative to Date, clamped to
// [CIMDMinCache, CIMDMaxCache]. no-store and no-cache, and an answer without
// either header, give the minimum.
func cimdCacheTTL(h http.Header, now time.Time) time.Duration {
	ttl := time.Duration(-1)
	for _, d := range strings.Split(strings.ToLower(strings.Join(h.Values("Cache-Control"), ",")), ",") {
		d = strings.TrimSpace(d)
		switch {
		case d == "no-store" || d == "no-cache":
			return CIMDMinCache
		case strings.HasPrefix(d, "max-age="):
			if n, err := strconv.ParseInt(strings.Trim(strings.TrimPrefix(d, "max-age="), "\""), 10, 64); err == nil && n >= 0 && ttl < 0 {
				ttl = time.Duration(min(n, int64(CIMDMaxCache/time.Second))) * time.Second
			}
		}
	}
	if ttl >= 0 {
		if age, err := strconv.ParseInt(h.Get("Age"), 10, 64); err == nil && age > 0 {
			ttl -= time.Duration(min(age, int64(CIMDMaxCache/time.Second))) * time.Second
		}
	} else if exp := h.Get("Expires"); exp != "" {
		ttl = 0
		if t, err := http.ParseTime(exp); err == nil {
			base := now
			if d, err := http.ParseTime(h.Get("Date")); err == nil {
				base = d
			}
			ttl = t.Sub(base)
		}
	}
	return min(max(ttl, CIMDMinCache), CIMDMaxCache)
}

// clientMetadataDoc is the part of a metadata document Orbit reads. Other
// members (logo_uri, jwks_uri, scope, ...) are kept in the stored metadata
// but never used or fetched.
type clientMetadataDoc struct {
	ClientID          string          `json:"client_id"`
	ClientName        string          `json:"client_name"`
	ClientURI         string          `json:"client_uri"`
	RedirectURIs      []string        `json:"redirect_uris"`
	GrantTypes        []string        `json:"grant_types"`
	ResponseTypes     []string        `json:"response_types"`
	AuthMethod        *string         `json:"token_endpoint_auth_method"`
	AuthMethods       []string        `json:"token_endpoint_auth_methods_supported"`
	ClientSecret      json.RawMessage `json:"client_secret"`
	ClientSecretUntil json.RawMessage `json:"client_secret_expires_at"`
}

var sharedSecretMethods = []string{OAuthAuthSecretBasic, OAuthAuthSecretPost, "client_secret_jwt"}

// parseClientMetadata validates a fetched document for clientID and returns
// the client to store. Redirect URIs Orbit would refuse (not https or
// loopback http, or a host outside mcp.oauth.redirect_hosts) are dropped;
// at least one must remain.
func (s *Service) parseClientMetadata(clientID string, body []byte) (OAuthClientInput, error) {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(body, &probe); err != nil || probe == nil {
		return OAuthClientInput{}, cimdErr("the metadata document is not a JSON object")
	}
	var d clientMetadataDoc
	if err := json.Unmarshal(body, &d); err != nil {
		return OAuthClientInput{}, cimdErr("a member of the metadata document has the wrong type")
	}
	if d.ClientID != clientID {
		return OAuthClientInput{}, cimdErr("the document's client_id does not match its URL")
	}
	if d.ClientSecret != nil || d.ClientSecretUntil != nil {
		return OAuthClientInput{}, cimdErr("the metadata document must not contain a client secret")
	}
	name := cleanName(d.ClientName)
	if name == "" || len([]rune(name)) > 100 {
		return OAuthClientInput{}, cimdErr("the metadata document needs a client_name of 1-100 characters")
	}
	// The client may list several methods (ChatGPT lists none and
	// private_key_jwt, preferring the latter); Orbit accepts public clients
	// only, so none must be among them.
	methods := d.AuthMethods
	if len(methods) == 0 {
		methods = []string{OAuthAuthNone}
		if d.AuthMethod != nil {
			methods = []string{*d.AuthMethod}
		}
	}
	if d.AuthMethod != nil && slices.Contains(sharedSecretMethods, *d.AuthMethod) {
		return OAuthClientInput{}, cimdErr("a metadata document client must not use a shared client secret")
	}
	if !slices.Contains(methods, OAuthAuthNone) {
		return OAuthClientInput{}, cimdErr("the app must support token_endpoint_auth_method none (a public client with PKCE)")
	}
	if len(d.GrantTypes) > 0 && !slices.Contains(d.GrantTypes, "authorization_code") {
		return OAuthClientInput{}, cimdErr("the app's grant_types do not include authorization_code")
	}
	if len(d.ResponseTypes) > 0 && !slices.Contains(d.ResponseTypes, "code") {
		return OAuthClientInput{}, cimdErr("the app's response_types do not include code")
	}
	if len(d.RedirectURIs) == 0 {
		return OAuthClientInput{}, cimdErr("the metadata document lists no redirect_uris")
	}
	var redirects []string
	var firstErr error
	for _, r := range d.RedirectURIs {
		if err := s.ValidRedirectURI(r); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if !slices.Contains(redirects, r) {
			redirects = append(redirects, r)
		}
	}
	if len(redirects) == 0 {
		var ve ValidationError
		reason := "none of the app's redirect_uris is allowed"
		if errors.As(firstErr, &ve) {
			reason += ": " + ve.Message
		}
		return OAuthClientInput{}, cimdErr(reason)
	}
	if len(redirects) > 10 {
		return OAuthClientInput{}, cimdErr("the metadata document lists more than 10 redirect_uris")
	}
	clientURI := ""
	if u, err := url.Parse(d.ClientURI); err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && len(d.ClientURI) <= 2048 {
		clientURI = d.ClientURI
	}
	return OAuthClientInput{Kind: OAuthKindCIMD, ClientID: clientID, Name: name, ClientURI: clientURI, RedirectURIs: redirects,
		AuthMethod: OAuthAuthNone, Metadata: body}, nil
}

// cimdCall is one metadata document resolution others may wait for.
type cimdCall struct {
	done chan struct{}
	c    *OAuthClient
	err  error
}

func (s *Service) metadataFetcher() *MetadataFetcher {
	if f := s.oauthOpts().MetadataFetcher; f != nil {
		return f
	}
	s.cimdMu.Lock()
	defer s.cimdMu.Unlock()
	if s.cimdDefault == nil {
		s.cimdDefault = &MetadataFetcher{}
	}
	return s.cimdDefault
}

// ResolveOAuthClient returns the client an authorization request names. A
// registered client is read from the store. An https client_id is a
// metadata document client: with mcp.oauth.client_metadata_documents on,
// its document is fetched (or the cached copy reused) and validated, and the
// stored client created or updated. Errors are ErrNotFound for an unknown
// client and *ClientMetadataError for a document Orbit cannot use.
func (s *Service) ResolveOAuthClient(ctx context.Context, clientID string) (*OAuthClient, error) {
	if !IsMetadataClientID(clientID) {
		return s.OAuthClientByClientID(ctx, clientID)
	}
	if !s.oauthOpts().ClientMetadataDocuments {
		return nil, ErrNotFound
	}
	if err := checkMetadataURL(clientID); err != nil {
		return nil, err
	}
	c, _, _, err := s.cachedMetadataClient(ctx, clientID)
	if err != nil || c != nil {
		return c, err
	}
	// One fetch per document at a time; concurrent requests share it.
	s.cimdMu.Lock()
	if s.cimdCalls == nil {
		s.cimdCalls = map[string]*cimdCall{}
	}
	if call, ok := s.cimdCalls[clientID]; ok {
		s.cimdMu.Unlock()
		select {
		case <-call.done:
			return call.c, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &cimdCall{done: make(chan struct{})}
	s.cimdCalls[clientID] = call
	s.cimdMu.Unlock()
	defer func() {
		s.cimdMu.Lock()
		delete(s.cimdCalls, clientID)
		s.cimdMu.Unlock()
		close(call.done)
	}()
	// A fetch that finished between the first read and taking the lead has
	// stored the document: look again before fetching a second time.
	c, found, fetched, err := s.cachedMetadataClient(ctx, clientID)
	if err != nil || c != nil {
		call.c, call.err = c, err
		return c, err
	}
	call.c, call.err = s.refreshMetadataClient(context.WithoutCancel(ctx), clientID, found, fetched)
	return call.c, call.err
}

// cachedMetadataClient returns the stored client of a metadata document
// when its copy is still fresh. Otherwise it returns nil and whether a
// (stale) copy exists and when it was fetched.
func (s *Service) cachedMetadataClient(ctx context.Context, clientID string) (c *OAuthClient, found bool, fetched sql.NullInt64, err error) {
	var until sql.NullInt64
	err = s.db.R.QueryRowContext(ctx, `SELECT fetched_at, cache_until FROM oauth_clients WHERE client_id = ? AND kind = 'cimd'`, clientID).Scan(&fetched, &until)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, false, sql.NullInt64{}, nil
	case err != nil:
		return nil, false, sql.NullInt64{}, err
	case until.Valid && s.now().UnixMilli() < until.Int64:
		c, err = s.OAuthClientByClientID(ctx, clientID)
		return c, true, fetched, err
	}
	return nil, true, fetched, nil
}

// refreshMetadataClient fetches and stores a metadata document. found
// reports a stored client, fetched when its copy was fetched.
func (s *Service) refreshMetadataClient(ctx context.Context, clientID string, found bool, fetched sql.NullInt64) (*OAuthClient, error) {
	host := ""
	if u, err := url.Parse(clientID); err == nil {
		host = u.Hostname()
	}
	fail := func(err error) (*OAuthClient, error) {
		var ce *ClientMetadataError
		if errors.As(err, &ce) && s.log != nil {
			s.log.WarnContext(ctx, "oauth.cimd.refused", "client_host", host, "reason", ce.Reason, "transient", ce.Transient)
		}
		return nil, err
	}
	full := &ClientMetadataError{Reason: "too many apps are waiting for approval; try again later", Transient: true}
	if !found {
		// Look before fetching; the insert below checks again, atomically.
		ok, err := s.cimdRoom(ctx, s.db.R, false, clientID, s.now())
		if err != nil {
			return nil, err
		}
		if !ok {
			return fail(full)
		}
	}
	body, hdr, err := s.metadataFetcher().Fetch(ctx, clientID)
	now := s.now()
	if err != nil {
		var ce *ClientMetadataError
		// A transient failure keeps a recent copy in use.
		if errors.As(err, &ce) && ce.Transient && fetched.Valid && now.UnixMilli() < fetched.Int64+CIMDMaxCache.Milliseconds() {
			if s.log != nil {
				s.log.WarnContext(ctx, "oauth.cimd.stale", "client_host", host, "reason", ce.Reason)
			}
			return s.OAuthClientByClientID(ctx, clientID)
		}
		return fail(err)
	}
	in, err := s.parseClientMetadata(clientID, body)
	if err != nil {
		return fail(err)
	}
	until := now.Add(cimdCacheTTL(hdr, now))
	in.FetchedAt, in.CacheUntil = &now, &until
	if !found {
		c, _, err := s.CreateOAuthClient(ctx, in)
		if errors.Is(err, ErrOAuthRegistrationFull) {
			return fail(full)
		}
		var ve ValidationError
		if errors.As(err, &ve) && ve.Field == "client_id" {
			// Another instance stored it first.
			return s.OAuthClientByClientID(ctx, clientID)
		}
		if errors.As(err, &ve) {
			return fail(cimdErr("the metadata document is not valid: " + ve.Message))
		}
		return c, err
	}
	err = s.tx(ctx, func(tx *store.Tx) error {
		old, err := s.oauthClient(ctx, tx, `client_id = ?`, clientID)
		if err != nil {
			return err
		}
		var changes []string
		if old.Name != in.Name {
			changes = append(changes, "client_name")
		}
		if old.ClientURI != in.ClientURI {
			changes = append(changes, "client_uri")
		}
		redirectsChanged := !slices.Equal(old.RedirectURIs, in.RedirectURIs)
		if redirectsChanged {
			changes = append(changes, "redirect_uris")
		}
		changed := len(changes) > 0
		bump := 0
		if changed {
			bump = 1
		}
		if _, err := tx.ExecContext(ctx, `UPDATE oauth_clients SET client_name = ?, client_uri = ?, redirect_uris = ?, metadata = ?,
			fetched_at = ?, cache_until = ?, updated_at = CASE WHEN ? = 1 THEN ? ELSE updated_at END, revision = revision + ?
			WHERE id = ?`, in.Name, in.ClientURI, jsonList(in.RedirectURIs), string(in.Metadata), ms(now), ms(until),
			bump, ms(now), bump, old.ID); err != nil {
			return err
		}
		if !changed {
			return nil
		}
		if redirectsChanged {
			// Requests started under the old redirect URIs are dropped, as when
			// an administrator changes a static client's.
			if _, err := tx.ExecContext(ctx, `DELETE FROM oauth_requests WHERE client_ref = ? AND decided_at IS NULL`, old.ID); err != nil {
				return err
			}
		}
		return audit.Record(ctx, tx, now, audit.Entry{Action: "oauth.client.update", TargetKind: "oauth_client", TargetID: old.ID,
			Details: updateAuditDetails(old.ClientID, in.Name, changes, in.RedirectURIs, nil)})
	})
	if err != nil {
		return nil, err
	}
	return s.OAuthClientByClientID(ctx, clientID)
}

// cimdRoom reports whether another unused metadata document client of
// clientID's host fits under the caps (see cimdMaxUnused), making room by
// eviction when evict is set.
func (s *Service) cimdRoom(ctx context.Context, q store.Execer, evict bool, clientID string, now time.Time) (bool, error) {
	ok, err := s.unusedClientRoom(ctx, q, evict, OAuthKindCIMD, nil, cimdMaxUnused, now)
	if err != nil || !ok {
		return false, err
	}
	u, err := url.Parse(clientID)
	if err != nil || u.Hostname() == "" {
		return true, nil //nolint:nilerr // checkMetadataURL already vetted clientID; nothing to count per host
	}
	host := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(strings.ToLower(u.Hostname()))
	return s.unusedClientRoom(ctx, q, evict, OAuthKindCIMD, []string{"https://" + host + "/%", "https://" + host + ":%"}, cimdMaxUnusedPerHost, now)
}

// admitUnusedClient makes room for a new dynamic or metadata document
// client inside the transaction that inserts it, or fails with
// ErrOAuthRegistrationFull.
func (s *Service) admitUnusedClient(ctx context.Context, q store.Execer, kind, clientID string, now time.Time) error {
	var ok bool
	var err error
	if kind == OAuthKindCIMD {
		ok, err = s.cimdRoom(ctx, q, true, clientID, now)
	} else {
		ok, err = s.unusedClientRoom(ctx, q, true, kind, nil, OAuthMaxUnusedClients, now)
	}
	if err != nil {
		return err
	}
	if !ok {
		return ErrOAuthRegistrationFull
	}
	return nil
}
