package authapi

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/api"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/platform/ratelimit"
	"github.com/aurimasniekis/go-orbit/internal/platform/reqmeta"
)

// RegisterPath is the dynamic client registration endpoint (RFC 7591).
const RegisterPath = "/oauth/register"

// Registration serves POST /oauth/register: open registration of public
// OAuth clients. It is a plain handler speaking the OAuth wire format (JSON
// client metadata in, RFC 7591 errors out), not Orbit's problem documents.
type Registration struct {
	Auth *auth.Service
	// Enabled is mcp.enabled, mcp.oauth.enabled and
	// mcp.oauth.dynamic_registration together; when false the endpoint
	// answers 404.
	Enabled bool
	// PerHour is mcp.oauth.registration_rate_limit: registrations (valid or
	// not) allowed per client address (IPv6 grouped by /64) per hour.
	PerHour int
	Now     func() time.Time
	Log     *slog.Logger

	once sync.Once
	lim  *ratelimit.Bucket
}

func (g *Registration) limiter() *ratelimit.Bucket {
	g.once.Do(func() {
		n := max(g.PerHour, 1)
		g.lim = ratelimit.NewEvery(time.Hour/time.Duration(n), n, g.Now)
	})
	return g.lim
}

// RegistrationResponse is the RFC 7591 §3.2.1 answer. No client secret and
// no registration access token: clients are public and RFC 7592 management
// is not offered.
type RegistrationResponse struct {
	ClientID                string   `json:"client_id"`
	ClientIDIssuedAt        int64    `json:"client_id_issued_at"`
	ClientName              string   `json:"client_name"`
	ClientURI               string   `json:"client_uri,omitempty"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
}

func (g *Registration) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !g.Enabled {
		api.WriteError(w, r, api.NotFound("endpoint"))
		return
	}
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Methods", "POST, OPTIONS")
	h.Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
	h.Set("Cache-Control", "no-store")
	h.Set("Pragma", "no-cache")
	if r.Method == http.MethodOptions {
		h.Set("Access-Control-Max-Age", "600")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	ip := reqmeta.From(r.Context()).IP
	if ok, wait := g.limiter().Allow("a:" + reqmeta.RateKey(ip)); !ok {
		h.Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		registrationError(w, http.StatusTooManyRequests, auth.OAuthInvalidClientMetadata, "too many registrations from this address; retry later")
		return
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		registrationError(w, http.StatusBadRequest, auth.OAuthInvalidClientMetadata, "the request must be application/json")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, auth.OAuthRegistrationMaxBytes))
	if err != nil {
		registrationError(w, http.StatusBadRequest, auth.OAuthInvalidClientMetadata, "the registration request must be at most 16 KiB")
		return
	}
	c, err := g.Auth.RegisterOAuthClient(r.Context(), body, ip)
	var oe *auth.OAuthError
	switch {
	case errors.As(err, &oe):
		registrationError(w, http.StatusBadRequest, oe.Code, oe.Description)
		return
	case errors.Is(err, auth.ErrOAuthRegistrationFull):
		h.Set("Retry-After", "3600")
		registrationError(w, http.StatusTooManyRequests, "temporarily_unavailable", err.Error())
		return
	case err != nil:
		if g.Log != nil {
			g.Log.ErrorContext(r.Context(), "oauth.register_failed", "err", err.Error())
		}
		registrationError(w, http.StatusInternalServerError, "server_error", "internal error; try again later")
		return
	}
	h.Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(RegistrationResponse{ClientID: c.ClientID, ClientIDIssuedAt: c.CreatedAt.Unix(),
		ClientName: c.Name, ClientURI: c.ClientURI, RedirectURIs: c.RedirectURIs, GrantTypes: c.GrantTypes,
		ResponseTypes: []string{"code"}, TokenEndpointAuthMethod: c.AuthMethod})
}

// registrationError writes an RFC 7591 §3.2.2 error body.
func registrationError(w http.ResponseWriter, status int, code, desc string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "error_description": desc})
}
