package authapi

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/api"
	"github.com/aurimasniekis/go-orbit/internal/auth"
)

// OAuthConsentClient describes the app asking for access.
type OAuthConsentClient struct {
	ClientID string `json:"client_id"`
	Name     string `json:"client_name" doc:"Chosen by the app itself; show it as plain text."`
	Kind     string `json:"kind" enum:"dcr,cimd,static" doc:"dcr: registered itself (unverified); cimd: identified by its metadata document URL; static: added by an administrator."`
	// Host is the host of the client's metadata document (cimd) or empty.
	Host          string `json:"client_id_host,omitempty" doc:"For a metadata document client, the host serving its document (who the app really is)."`
	ClientURIHost string `json:"client_uri_host,omitempty" doc:"Host of the app's home page as it declared it; never fetched."`
	Verified      bool   `json:"verified" doc:"True for clients an administrator added; dynamically registered apps are unverified."`
}

// OAuthScopeInfo is one permission on the consent page.
type OAuthScopeInfo struct {
	Name        auth.Permission `json:"name"`
	Description string          `json:"description"`
	Available   bool            `json:"available" doc:"False when your account does not hold this permission; it cannot be granted."`
	Required    bool            `json:"required" doc:"Must stay selected to connect (items.read)."`
}

// OAuthConsent is what the consent page shows for an authorization request.
type OAuthConsent struct {
	Client       OAuthConsentClient `json:"client"`
	Account      SessionUser        `json:"account" doc:"The Orbit account the app will act for."`
	RedirectURI  string             `json:"redirect_uri"`
	RedirectHost string             `json:"redirect_host" doc:"Where your browser goes after you decide."`
	LoopbackOnly bool               `json:"loopback_only" doc:"Every redirect URI of the app points at this device (localhost): it is a local program."`
	Resource     string             `json:"resource"`
	// RequestedScopes is everything the app asked for.
	RequestedScopes []string `json:"requested_scopes" doc:"Everything the app asked for."`
	// Scopes are the requested permissions that may be granted to apps.
	Scopes []OAuthScopeInfo `json:"scopes" doc:"The requested permissions that apps may be granted (mcp.oauth.scopes); the user picks among them."`
	// DroppedScopes are requested scopes apps can never get here.
	DroppedScopes []string `json:"dropped_scopes" doc:"Requested but not available to apps on this server; they will not be granted."`
	// PreselectedScopes are the scopes to tick initially.
	PreselectedScopes []auth.Permission `json:"preselected_scopes" doc:"Every available scope the first time. Later: what you granted this app before, plus requested scopes you have not declined before (a new permission is ticked, one you unticked stays unticked)."`
	ExpiresAt         time.Time         `json:"expires_at"`
}

// OAuthClientCreated is a static client with its secret, returned once on
// create and on rotate.
type OAuthClientCreated struct {
	auth.OAuthClient
	Secret string `json:"client_secret,omitempty" doc:"Confidential clients: the client secret (orb_cs_…). Shown only now; Orbit keeps a hash."`
}

// OAuthRedirect tells the browser where to go after a decision. It is built
// from the redirect URI registered for the app, never from request input.
type OAuthRedirect struct {
	RedirectTo string `json:"redirect_to" doc:"Navigate the browser here (the app's registered redirect URI with code or error, state and iss)."`
}

func (h *Handlers) oauthOn() error {
	if !h.OAuth.Enabled {
		return api.Errorf(http.StatusNotFound, "oauth_disabled", "OAuth for MCP clients is not enabled on this server (mcp.oauth.enabled)")
	}
	return nil
}

func (h *Handlers) registerOAuth(a *api.API) {
	tags := []string{"OAuth"}
	type reqIn struct {
		ID      string `path:"id" minLength:"1" maxLength:"128" doc:"The request id from the consent page URL (/connect?request=…)."`
		Browser string `cookie:"orbit_oauth_req" doc:"Set by /oauth/authorize; ties the request to the browser that started it."`
	}
	type consentOut struct{ Body OAuthConsent }
	api.Register(a, api.Op{ID: "get-oauth-request", Method: http.MethodGet, Path: "/oauth/requests/{id}", Summary: "Show an app's connection request",
		Description: "For the consent page. The first view binds the request to the signed-in user; nobody else can see or decide it. " +
			"Expired or decided requests answer 410 oauth_request_gone. Browser sessions only.",
		Tags: tags, Permission: auth.PermTokensManage},
		func(ctx context.Context, in *reqIn) (*consentOut, error) {
			if err := h.oauthOn(); err != nil {
				return nil, err
			}
			req, err := h.Auth.GetOAuthRequest(auth.WithOAuthBrowser(ctx, in.Browser), in.ID)
			if err != nil {
				return nil, err
			}
			out := &consentOut{Body: h.consent(ctx, req)}
			return out, nil
		})

	type approveIn struct {
		ID      string `path:"id" minLength:"1" maxLength:"128"`
		Browser string `cookie:"orbit_oauth_req"`
		Body    struct {
			Scopes []auth.Permission `json:"scopes" minItems:"1" maxItems:"16" doc:"The permissions you grant, a subset of the request's available scopes; items.read is required."`
		}
	}
	// A decision ends the request: the browser binding cookie goes with it.
	type redirectOut struct {
		SetCookie []http.Cookie `header:"Set-Cookie"`
		Body      OAuthRedirect
	}
	api.Register(a, api.Op{ID: "approve-oauth-request", Method: http.MethodPost, Path: "/oauth/requests/{id}/approve", Summary: "Connect the app",
		Description: "Grants the chosen permissions and returns where to send the browser, with a single-use authorization code. " +
			"Needs a recent sign-in. Each approval creates a new connection; the chosen permissions are pre-selected next time.",
		Tags: tags, Permission: auth.PermTokensManage, Reauth: true, MaxBodyBytes: 4096},
		func(ctx context.Context, in *approveIn) (*redirectOut, error) {
			if err := h.oauthOn(); err != nil {
				return nil, err
			}
			if err := h.consentLimit(ctx); err != nil {
				return nil, err
			}
			d, err := h.Auth.ApproveOAuthRequest(auth.WithOAuthBrowser(ctx, in.Browser), in.ID, in.Body.Scopes)
			if err != nil {
				return nil, err
			}
			v := url.Values{"code": {d.Code}, "iss": {h.OAuth.Issuer}}
			if d.State != "" {
				v.Set("state", d.State)
			}
			return &redirectOut{SetCookie: []http.Cookie{h.clearBrowserCookie(in.ID)}, Body: OAuthRedirect{RedirectTo: withQuery(d.RedirectURI, v)}}, nil
		})
	api.Register(a, api.Op{ID: "deny-oauth-request", Method: http.MethodPost, Path: "/oauth/requests/{id}/deny", Summary: "Refuse the app",
		Description: "The app is told access_denied.", Tags: tags, Permission: auth.PermTokensManage},
		func(ctx context.Context, in *reqIn) (*redirectOut, error) {
			if err := h.oauthOn(); err != nil {
				return nil, err
			}
			if err := h.consentLimit(ctx); err != nil {
				return nil, err
			}
			d, err := h.Auth.DenyOAuthRequest(auth.WithOAuthBrowser(ctx, in.Browser), in.ID)
			if err != nil {
				return nil, err
			}
			v := url.Values{"error": {"access_denied"}, "error_description": {"the user refused the connection"}, "iss": {h.OAuth.Issuer}}
			if d.State != "" {
				v.Set("state", d.State)
			}
			return &redirectOut{SetCookie: []http.Cookie{h.clearBrowserCookie(in.ID)}, Body: OAuthRedirect{RedirectTo: withQuery(d.RedirectURI, v)}}, nil
		})

	type grantsIn struct {
		All bool `query:"all" doc:"List every user's connected apps (needs users.manage)."`
	}
	type grantsOut struct {
		Body struct {
			Items []auth.OAuthGrant `json:"items"`
		}
	}
	api.Register(a, api.Op{ID: "list-oauth-grants", Method: http.MethodGet, Path: "/oauth/grants", Summary: "List connected apps",
		Description: "Your active OAuth connections (grants), newest first.", Tags: tags, Permission: auth.PermTokensManage},
		func(ctx context.Context, in *grantsIn) (*grantsOut, error) {
			p := auth.FromContext(ctx)
			owner := p.UserID
			if in.All {
				if !p.Can(auth.PermUsersManage) {
					return nil, api.Forbidden("listing every user's connected apps needs users.manage")
				}
				owner = ""
			}
			items, err := h.Auth.ListOAuthGrants(ctx, owner)
			if err != nil {
				return nil, err
			}
			out := &grantsOut{}
			out.Body.Items = items
			return out, nil
		})
	type idIn struct {
		ID string `path:"id" maxLength:"64"`
	}
	api.Register(a, api.Op{ID: "revoke-oauth-grant", Method: http.MethodDelete, Path: "/oauth/grants/{id}", Summary: "Disconnect an app",
		Description: "Revokes the grant and its tokens at once; the app's next call fails and it must be connected again. " +
			"Administrators (users.manage) may disconnect any user's app.",
		Tags: tags, Permission: auth.PermTokensManage, Status: http.StatusNoContent},
		func(ctx context.Context, in *idIn) (*struct{}, error) {
			p := auth.FromContext(ctx)
			owner := p.UserID
			if p.Can(auth.PermUsersManage) {
				owner = ""
			}
			return nil, h.Auth.RevokeOAuthGrant(ctx, in.ID, owner)
		})

	type clientsOut struct {
		Body struct {
			Items []auth.OAuthClient `json:"items"`
		}
	}
	api.Register(a, api.Op{ID: "list-oauth-clients", Method: http.MethodGet, Path: "/oauth/clients", Summary: "List OAuth clients",
		Description: "Every registered OAuth client (dynamic, metadata document and static), newest first. Secrets are never returned.",
		Tags:        tags, Permission: auth.PermUsersManage},
		func(ctx context.Context, _ *empty) (*clientsOut, error) {
			items, err := h.Auth.ListOAuthClients(ctx)
			if err != nil {
				return nil, err
			}
			out := &clientsOut{}
			out.Body.Items = items
			return out, nil
		})
	type clientOut struct {
		ETag string `header:"ETag"`
		Body auth.OAuthClient
	}
	type createdOut struct {
		ETag string `header:"ETag"`
		Body OAuthClientCreated
	}
	type createIn struct {
		Body struct {
			Name         string            `json:"client_name" minLength:"1" maxLength:"100" doc:"Shown to users on the consent page."`
			ClientURI    string            `json:"client_uri,omitempty" maxLength:"2048" doc:"The app's home page; shown as a host, never fetched."`
			RedirectURIs []string          `json:"redirect_uris" minItems:"1" maxItems:"10" doc:"Matched exactly. https, or http on localhost, 127.0.0.1 or [::1] (any port); hosts must pass mcp.oauth.redirect_hosts."`
			Scopes       []auth.Permission `json:"scopes,omitempty" maxItems:"16" doc:"Permissions the client may be granted, within mcp.oauth.scopes; must include items.read. Omitted or empty: stores a snapshot of mcp.oauth.scopes as it is now, so later additions to that list are not picked up (update the client to add them)."`
			AuthMethod   string            `json:"token_endpoint_auth_method,omitempty" enum:"none,client_secret_basic,client_secret_post" doc:"none (default) makes a public client; client_secret_basic or client_secret_post a confidential one, whose secret Orbit generates. Cannot be changed later."`
		}
	}
	api.Register(a, api.Op{ID: "create-oauth-client", Method: http.MethodPost, Path: "/oauth/clients", Summary: "Create a static OAuth client",
		Description: "Registers an app an administrator trusts (shown as verified on the consent page). For a confidential client the " +
			"server generates the client secret and returns it only now; it is stored as a hash. Users still consent to every connection.",
		Tags: tags, Permission: auth.PermUsersManage, Reauth: true, Status: http.StatusCreated, MaxBodyBytes: 32 << 10},
		func(ctx context.Context, in *createIn) (*createdOut, error) {
			c, secret, err := h.Auth.CreateOAuthClient(ctx, auth.OAuthClientInput{Kind: auth.OAuthKindStatic, Name: in.Body.Name,
				ClientURI: in.Body.ClientURI, RedirectURIs: in.Body.RedirectURIs, Scopes: in.Body.Scopes, AuthMethod: in.Body.AuthMethod})
			if err != nil {
				return nil, err
			}
			return &createdOut{ETag: api.ETag(c.Revision), Body: OAuthClientCreated{OAuthClient: *c, Secret: secret}}, nil
		})
	api.Register(a, api.Op{ID: "get-oauth-client", Method: http.MethodGet, Path: "/oauth/clients/{id}", Summary: "Get an OAuth client",
		Description: "Any kind of client, by its ocl_ id. Secrets are never returned.", Tags: tags, Permission: auth.PermUsersManage},
		func(ctx context.Context, in *idIn) (*clientOut, error) {
			c, err := h.Auth.OAuthClientByID(ctx, in.ID)
			if err != nil {
				return nil, err
			}
			return &clientOut{ETag: api.ETag(c.Revision), Body: *c}, nil
		})
	type updateIn struct {
		ID string `path:"id" maxLength:"64"`
		api.IfMatch
		Body struct {
			Name         *string           `json:"client_name,omitempty" minLength:"1" maxLength:"100"`
			ClientURI    *string           `json:"client_uri,omitempty" maxLength:"2048" doc:"An empty string removes it."`
			RedirectURIs []string          `json:"redirect_uris,omitempty" minItems:"1" maxItems:"10" doc:"Replaces the list."`
			Scopes       []auth.Permission `json:"scopes,omitempty" minItems:"1" maxItems:"16" doc:"Replaces the list; must include items.read. Narrowing applies to existing connections at their next call."`
		}
	}
	api.Register(a, api.Op{ID: "update-oauth-client", Method: http.MethodPatch, Path: "/oauth/clients/{id}", Summary: "Update a static OAuth client",
		Description: "Changes a static client's name, home page, redirect URIs or scopes; omitted fields stay. Whether it is confidential " +
			"cannot change (create a new client instead). Changing redirect URIs or scopes drops the client's pending authorization requests. " +
			"Dynamic and metadata document clients cannot be changed.",
		Tags: tags, Permission: auth.PermUsersManage, Reauth: true, MaxBodyBytes: 32 << 10},
		func(ctx context.Context, in *updateIn) (*clientOut, error) {
			rev, err := in.Revision(true)
			if err != nil {
				return nil, err
			}
			c, err := h.Auth.UpdateOAuthClient(ctx, in.ID, auth.OAuthClientUpdate{Name: in.Body.Name, ClientURI: in.Body.ClientURI,
				RedirectURIs: in.Body.RedirectURIs, Scopes: in.Body.Scopes, Revision: rev})
			if err != nil {
				return nil, err
			}
			return &clientOut{ETag: api.ETag(c.Revision), Body: *c}, nil
		})
	type rotateIn struct {
		ID string `path:"id" maxLength:"64"`
		api.IfMatch
	}
	api.Register(a, api.Op{ID: "rotate-oauth-client-secret", Method: http.MethodPost, Path: "/oauth/clients/{id}/rotate-secret",
		Summary: "Rotate a static client's secret",
		Description: "Generates a new secret for a confidential static client and returns it only now; the old one stops working at once. " +
			"Existing connections keep working. If-Match is optional.",
		Tags: tags, Permission: auth.PermUsersManage, Reauth: true},
		func(ctx context.Context, in *rotateIn) (*createdOut, error) {
			rev, err := in.Revision(false)
			if err != nil {
				return nil, err
			}
			c, secret, err := h.Auth.RotateOAuthClientSecret(ctx, in.ID, rev)
			if err != nil {
				return nil, err
			}
			return &createdOut{ETag: api.ETag(c.Revision), Body: OAuthClientCreated{OAuthClient: *c, Secret: secret}}, nil
		})
	api.Register(a, api.Op{ID: "delete-oauth-client", Method: http.MethodDelete, Path: "/oauth/clients/{id}", Summary: "Delete an OAuth client",
		Description: "Removes the client with every connection, token and pending request it has. Needs a recent sign-in.",
		Tags:        tags, Permission: auth.PermUsersManage, Reauth: true, Status: http.StatusNoContent},
		func(ctx context.Context, in *idIn) (*struct{}, error) {
			return nil, h.Auth.DeleteOAuthClient(ctx, in.ID)
		})
}

// consentLimit rate-limits consent decisions per user.
func (h *Handlers) consentLimit(ctx context.Context) error {
	if ok, wait := h.limits().consent.Allow("u:" + auth.FromContext(ctx).UserID); !ok {
		return api.TooMany("too many connection decisions; wait a minute").WithRetryAfter(wait)
	}
	return nil
}

// consent turns a stored request into the consent page's view.
func (h *Handlers) consent(ctx context.Context, req *auth.OAuthRequest) OAuthConsent {
	c := req.Client
	out := OAuthConsent{
		Client: OAuthConsentClient{ClientID: c.ClientID, Name: c.Name, Kind: c.Kind, Verified: c.Kind == auth.OAuthKindStatic,
			ClientURIHost: hostOf(c.ClientURI)},
		RedirectURI: req.RedirectURI, RedirectHost: hostOf(req.RedirectURI), Resource: req.Resource,
		RequestedScopes: req.RequestedScopes, Scopes: []OAuthScopeInfo{}, DroppedScopes: []string{},
		PreselectedScopes: req.Preselected, ExpiresAt: req.ExpiresAt, LoopbackOnly: len(c.RedirectURIs) > 0,
	}
	if out.RequestedScopes == nil {
		out.RequestedScopes = []string{}
	}
	if out.PreselectedScopes == nil {
		out.PreselectedScopes = []auth.Permission{}
	}
	if c.Kind == auth.OAuthKindCIMD {
		out.Client.Host = hostOf(c.ClientID)
	}
	for _, r := range c.RedirectURIs {
		if u, err := url.Parse(r); err != nil || !auth.IsLoopbackHost(u.Hostname()) {
			out.LoopbackOnly = false
		}
	}
	for _, p := range req.Scopes {
		out.Scopes = append(out.Scopes, OAuthScopeInfo{Name: p, Description: auth.PermissionDescriptions[p],
			Available: !slices.Contains(req.Unavailable, p), Required: p == auth.PermItemsRead})
	}
	for _, r := range req.RequestedScopes {
		if !slices.Contains(req.Scopes, auth.Permission(r)) {
			out.DroppedScopes = append(out.DroppedScopes, r)
		}
	}
	p := auth.FromContext(ctx)
	out.Account = SessionUser{ID: p.UserID, Username: p.Username, Role: p.Role}
	if u, err := h.Auth.GetUser(ctx, p.UserID); err == nil {
		out.Account = SessionUser{ID: u.ID, Username: u.Username, DisplayName: u.DisplayName, Role: u.Role, TOTPEnabled: u.TOTPEnabled, PasswordSet: u.PasswordSet}
	}
	return out
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}
