// Package config loads Orbit's typed configuration from built-in defaults, one
// optional YAML file, environment variables and command-line overrides, in
// increasing order of precedence.
//
// Every key has a dotted path (http.listen) and a matching environment
// variable ORBIT_<UPPER_PATH> with dots replaced by underscores
// (ORBIT_HTTP_LISTEN). Secret values are never accepted from the YAML file:
// fields tagged secret:"true" can only come from the environment, or from the
// file named by their sibling *_file key.
package config

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// EnvPrefix is prepended to every environment variable name.
const EnvPrefix = "ORBIT_"

// Config is the complete typed configuration.
type Config struct {
	HTTP     HTTP     `yaml:"http"`
	Log      Log      `yaml:"log"`
	Database Database `yaml:"database"`
	Locale   Locale   `yaml:"locale"`
	Storage  Storage  `yaml:"storage"`
	Auth     Auth     `yaml:"auth"`
	MCP      MCP      `yaml:"mcp"`
	Events   Events   `yaml:"events"`
	Secrets  Secrets  `yaml:"secrets"`
	Webhooks Webhooks `yaml:"webhooks"`
	Notify   Notify   `yaml:"notify"`
	Push     Push     `yaml:"push"`
	Telegram Telegram `yaml:"telegram"`
	Calendar Calendar `yaml:"calendar"`
	Links    Links    `yaml:"links"`
	Trash    Trash    `yaml:"trash"`
}

// Trash configures the trash deleted items land in.
type Trash struct {
	Retention time.Duration `yaml:"retention" desc:"How long a deleted item stays in its owner's trash before it is deleted for good, with its attachments. At least 1h."`
}

// Links configures link previews (POST /links/preview).
type Links struct {
	Previews  bool `yaml:"previews" desc:"Fetch link previews (title, description, image) for URLs users paste. Pages are fetched from public addresses only, without cookies or credentials."`
	PerMinute int  `yaml:"per_minute" desc:"Link preview fetches allowed per user per minute (cached previews do not count)."`
}

// Notify configures reminders and the notification outbox.
type Notify struct {
	ReminderInterval time.Duration `yaml:"reminder_interval" desc:"How often due reminders are fired."`
	PollInterval     time.Duration `yaml:"poll_interval" desc:"How often the delivery worker looks for due notifications."`
	MaxAttempts      int           `yaml:"max_attempts" desc:"Attempts, with exponential backoff, before a notification is marked dead."`
	Retention        time.Duration `yaml:"retention" desc:"How long sent and dead notifications are kept."`
}

// Push configures web push notifications.
type Push struct {
	Enabled      bool     `yaml:"enabled" desc:"Deliver notifications by web push. The VAPID key pair is generated on first start and sealed with secrets.key."`
	Subject      string   `yaml:"subject" desc:"VAPID contact sent to push services: an https URL or an e-mail address. Empty uses http.public_url when it is https, otherwise orbit@localhost."`
	AllowedHosts []string `yaml:"allowed_hosts" desc:"Push service hosts accepted for subscriptions besides FCM, Mozilla autopush, Apple web push and Windows WNS, e.g. a self-hosted UnifiedPush server: exact names or *.example.com."`
}

// Telegram configures the Telegram bot.
type Telegram struct {
	Enabled           bool          `yaml:"enabled" desc:"Run the Telegram bot: account linking, notifications with buttons and capture of messages into the Inbox."`
	BotToken          string        `yaml:"bot_token" secret:"true" desc:"Bot token from BotFather (environment only)."`
	BotTokenFile      string        `yaml:"bot_token_file" desc:"File containing telegram.bot_token."`
	Mode              string        `yaml:"mode" desc:"How updates arrive: polling (long-poll getUpdates) or webhook (POST /api/v1/telegram/webhook; needs an https http.public_url)."`
	WebhookSecret     string        `yaml:"webhook_secret" secret:"true" desc:"Secret token Telegram sends with every webhook call, 1-256 characters A-Z a-z 0-9 _ - (environment only; webhook mode)."`
	WebhookSecretFile string        `yaml:"webhook_secret_file" desc:"File containing telegram.webhook_secret."`
	APIBaseURL        string        `yaml:"api_base_url" desc:"Bot API base URL."`
	PollTimeout       time.Duration `yaml:"poll_timeout" desc:"Long-poll timeout for getUpdates (polling mode), at most 50s."`
}

// HTTP configures listeners and request limits.
type HTTP struct {
	Listen           string        `yaml:"listen" desc:"Main listener address for the API and web UI."`
	ManagementListen string        `yaml:"management_listen" desc:"Separate unauthenticated listener for /metrics, /healthz and /readyz. Keep it on loopback. Empty serves them on the main listener."`
	PublicURL        string        `yaml:"public_url" desc:"Externally visible base URL, used for cookies, CSRF origin checks and OAuth redirects."`
	ReadTimeout      time.Duration `yaml:"read_timeout" desc:"Maximum duration for reading an entire request."`
	WriteTimeout     time.Duration `yaml:"write_timeout" desc:"Maximum duration before timing out writes of a response."`
	IdleTimeout      time.Duration `yaml:"idle_timeout" desc:"Keep-alive idle timeout."`
	ShutdownTimeout  time.Duration `yaml:"shutdown_timeout" desc:"Grace period for in-flight requests on shutdown."`
	MaxBodyBytes     int64         `yaml:"max_body_bytes" desc:"Default maximum request body size in bytes."`
	TrustedProxies   []string      `yaml:"trusted_proxies" desc:"CIDR ranges of reverse proxies whose X-Forwarded-For is trusted for client addresses (rate limits, audit)."`
}

// Log configures structured logging.
type Log struct {
	Level  string `yaml:"level" desc:"Log level: debug, info, warn or error."`
	Format string `yaml:"format" desc:"Log format: json or text."`
}

// Database configures SQLite storage.
type Database struct {
	Path                string `yaml:"path" desc:"SQLite database file path: a plain path without ?, # or %, not starting with : or file:."`
	BackupBeforeMigrate bool   `yaml:"backup_before_migrate" desc:"Write <path>.pre-<version>.bak before applying migrations to an existing database."`
}

// Locale configures how dates are interpreted.
type Locale struct {
	Timezone string `yaml:"timezone" desc:"IANA timezone that defines 'today' for smart views and reminders."`
}

// Storage configures where attachments are kept.
type Storage struct {
	Path           string `yaml:"path" desc:"Directory for attachment files and thumbnails."`
	MaxUploadBytes int64  `yaml:"max_upload_bytes" desc:"Maximum size of one uploaded attachment in bytes."`
}

// Auth configures sign-in, sessions and OIDC.
type Auth struct {
	PasswordMinBytes       int           `yaml:"password_min_bytes" desc:"Minimum password length in characters, not bytes. No composition rules apply."`
	PasswordLogin          bool          `yaml:"password_login" desc:"Allow password sign-in. When false and OIDC is enabled, the sign-in page redirects to the OIDC provider."`
	RequireTOTP            bool          `yaml:"require_totp" desc:"Require every user to enrol TOTP before reaching protected pages."`
	SessionIdleTimeout     time.Duration `yaml:"session_idle_timeout" desc:"Sign out a session after this much inactivity."`
	SessionAbsoluteTimeout time.Duration `yaml:"session_absolute_timeout" desc:"Sign out a session this long after sign-in regardless of activity."`
	ReauthWindow           time.Duration `yaml:"reauth_window" desc:"How recent a sign-in must be for sensitive actions (credentials, tokens, users)."`
	CookieSecure           bool          `yaml:"cookie_secure" desc:"Mark session cookies Secure. Disable only for plain-http loopback development."`
	SignInRateLimit        int           `yaml:"sign_in_rate_limit" desc:"Password and TOTP attempts allowed per account within sign_in_rate_window (four times as many per client address); one comes back every window/limit and a success gives its attempt back."`
	SignInRateWindow       time.Duration `yaml:"sign_in_rate_window" desc:"Window for sign_in_rate_limit."`
	OIDC                   OIDC          `yaml:"oidc"`
}

// OIDC configures the optional single OIDC provider.
type OIDC struct {
	Enabled           bool     `yaml:"enabled" desc:"Enable OIDC sign-in."`
	Issuer            string   `yaml:"issuer" desc:"OIDC issuer URL."`
	ClientID          string   `yaml:"client_id" desc:"OIDC client id."`
	ClientSecret      string   `yaml:"client_secret" secret:"true" desc:"OIDC client secret (environment only)."`
	ClientSecretFile  string   `yaml:"client_secret_file" desc:"File containing the OIDC client secret."`
	Scopes            []string `yaml:"scopes" desc:"Scopes requested from the provider."`
	DisplayName       string   `yaml:"display_name" desc:"Provider name shown on the sign-in button."`
	AllowProvisioning bool     `yaml:"allow_provisioning" desc:"Create a member user for an unknown OIDC identity. Default false: unlinked identities are refused."`
}

// MCP configures the Model Context Protocol server.
type MCP struct {
	Enabled bool  `yaml:"enabled" desc:"Serve MCP over streamable HTTP at /api/v1/mcp."`
	OAuth   OAuth `yaml:"oauth"`
}

// OAuth configures OAuth 2.1 authorization for the MCP server, so assistants
// such as ChatGPT can connect with a sign-in and a consent page instead of a
// pasted API token. Orbit is both the authorization server and the resource.
type OAuth struct {
	Enabled                 bool          `yaml:"enabled" desc:"Let MCP clients connect with OAuth 2.1 (authorization code with PKCE). Needs mcp.enabled and an https http.public_url with no path, query or fragment (plain http only on a loopback address). API tokens keep working."`
	Scopes                  []string      `yaml:"scopes" desc:"Permissions an OAuth app may be granted; the user picks among them on the consent page. users.manage, tokens.manage, audit.read and settings.write can never be granted to an app."`
	ClientMetadataDocuments bool          `yaml:"client_metadata_documents" desc:"Accept OAuth client ID metadata documents (an https client_id that Orbit fetches from public addresses). ChatGPT uses this."`
	DynamicRegistration     bool          `yaml:"dynamic_registration" desc:"Accept dynamic client registration (POST /oauth/register) for public clients. Deprecated by the MCP specification but still needed by many clients."`
	RedirectHosts           []string      `yaml:"redirect_hosts" desc:"Host names clients may redirect to, e.g. chatgpt.com or *.example.com. Empty accepts any https host (and loopback for local clients)."`
	AccessTokenTTL          time.Duration `yaml:"access_token_ttl" desc:"Lifetime of an OAuth access token (5m to 24h)."`
	RefreshTokenTTL         time.Duration `yaml:"refresh_token_ttl" desc:"How long an unused refresh token stays valid (1h to 8760h); each use issues a new one."`
	GrantMaxAge             time.Duration `yaml:"grant_max_age" desc:"Longest a connected app stays connected before the user must approve it again (0 = no limit)."`
	RegistrationRateLimit   int           `yaml:"registration_rate_limit" desc:"Dynamic client registrations allowed per client address per hour."`
	UnusedClientTTL         time.Duration `yaml:"unused_client_ttl" desc:"How long a registered client that nobody has approved is kept."`
}

// Events configures event publishing.
type Events struct {
	Pulse Pulse `yaml:"pulse"`
}

// Pulse configures publishing to Pulse (NATS JetStream).
type Pulse struct {
	Enabled      bool          `yaml:"enabled" desc:"Publish events to Pulse."`
	URL          string        `yaml:"url" desc:"Pulse NATS URL (tls://host:port)."`
	CredsFile    string        `yaml:"creds_file" desc:"NATS .creds file with a publish grant."`
	CAFile       string        `yaml:"ca_file" desc:"Optional CA bundle for the Pulse TLS connection."`
	Source       string        `yaml:"source" desc:"CloudEvents source attribute for published events."`
	PollInterval time.Duration `yaml:"poll_interval" desc:"How often the publisher checks the outbox."`
	MaxAttempts  int           `yaml:"max_attempts" desc:"Attempts before an event is marked failed."`
	Retention    time.Duration `yaml:"retention" desc:"How long published outbox rows are kept."`
	IncludeBody  bool          `yaml:"include_body" desc:"Put item notes (body_md) into item event payloads. Off by default: the bus stores payloads in plain form."`
	LogKeep      int           `yaml:"log_keep" desc:"How many Pulse event log rows (inbound events handled by rules) are kept; older rows are pruned."`
	LogPayload   int           `yaml:"log_payload_bytes" desc:"Bytes of each inbound event's payload kept in the Pulse event log."`
}

// Secrets configures the key that seals secrets stored in the database.
type Secrets struct {
	Key     string `yaml:"key" secret:"true" desc:"32-byte key (base64 or hex) that seals secrets stored in the database, such as webhook signing secrets (environment only). When empty and key_file is unset, a key is generated on first start in orbit.secret-key beside the database; back it up with the database."`
	KeyFile string `yaml:"key_file" desc:"File containing secrets.key."`
}

// Webhooks configures delivery to webhook personas.
type Webhooks struct {
	PollInterval time.Duration `yaml:"poll_interval" desc:"How often the delivery worker looks for due webhook deliveries."`
	MaxAttempts  int           `yaml:"max_attempts" desc:"Attempts, with exponential backoff, before a webhook delivery is marked dead."`
	Retention    time.Duration `yaml:"retention" desc:"How long delivered and dead webhook deliveries are kept."`
	AllowedCIDRs []string      `yaml:"allowed_cidrs" desc:"Private address ranges (CIDR) webhook personas may reach, e.g. a LAN bot at 192.168.1.0/24. Link-local and cloud metadata addresses stay blocked."`
}

// Defaults returns the built-in defaults.
func Defaults() Config {
	return Config{
		HTTP: HTTP{
			Listen:           "127.0.0.1:8080",
			ManagementListen: "127.0.0.1:9090",
			PublicURL:        "http://127.0.0.1:8080",
			ReadTimeout:      30 * time.Second,
			WriteTimeout:     60 * time.Second,
			IdleTimeout:      120 * time.Second,
			ShutdownTimeout:  15 * time.Second,
			MaxBodyBytes:     1 << 20,
		},
		Log:      Log{Level: "info", Format: "json"},
		Database: Database{Path: "data/orbit.db", BackupBeforeMigrate: true},
		Locale:   Locale{Timezone: "Europe/Vilnius"},
		Storage:  Storage{Path: "data/blobs", MaxUploadBytes: 100 << 20},
		Auth: Auth{
			PasswordMinBytes:       12,
			PasswordLogin:          true,
			SessionIdleTimeout:     30 * time.Minute,
			SessionAbsoluteTimeout: 12 * time.Hour,
			ReauthWindow:           10 * time.Minute,
			CookieSecure:           true,
			SignInRateLimit:        5,
			SignInRateWindow:       15 * time.Minute,
			OIDC: OIDC{
				Scopes:      []string{"openid", "profile", "email"},
				DisplayName: "Single sign-on",
			},
		},
		MCP: MCP{Enabled: true, OAuth: OAuth{
			Scopes:                  []string{"items.read", "items.write", "settings.read"},
			ClientMetadataDocuments: true,
			DynamicRegistration:     true,
			AccessTokenTTL:          time.Hour,
			RefreshTokenTTL:         30 * 24 * time.Hour,
			GrantMaxAge:             90 * 24 * time.Hour,
			RegistrationRateLimit:   10,
			UnusedClientTTL:         24 * time.Hour,
		}},
		Events: Events{Pulse: Pulse{
			Source:       "orbit",
			PollInterval: 2 * time.Second,
			MaxAttempts:  20,
			Retention:    7 * 24 * time.Hour,
			LogKeep:      1000,
			LogPayload:   16 << 10,
		}},
		Webhooks: Webhooks{PollInterval: 5 * time.Second, MaxAttempts: 10, Retention: 30 * 24 * time.Hour},
		Notify:   Notify{ReminderInterval: 15 * time.Second, PollInterval: 5 * time.Second, MaxAttempts: 8, Retention: 30 * 24 * time.Hour},
		Push:     Push{Enabled: true},
		Telegram: Telegram{Mode: "polling", APIBaseURL: "https://api.telegram.org", PollTimeout: 25 * time.Second},
		Calendar: calendarDefaults(),
		Links:    Links{Previews: true, PerMinute: 20},
		Trash:    Trash{Retention: 30 * 24 * time.Hour},
	}
}

// Validate reports every problem in c joined into one error.
func (c *Config) Validate() error {
	var errs []error
	add := func(key, format string, a ...any) {
		errs = append(errs, fmt.Errorf("%s: %s", key, fmt.Sprintf(format, a...)))
	}
	if c.HTTP.Listen == "" {
		add("http.listen", "must not be empty")
	}
	if c.HTTP.ManagementListen != "" && c.HTTP.ManagementListen == c.HTTP.Listen {
		add("http.management_listen", "must differ from http.listen (leave empty to serve on the main listener)")
	}
	if !strings.HasPrefix(c.HTTP.PublicURL, "http://") && !strings.HasPrefix(c.HTTP.PublicURL, "https://") {
		add("http.public_url", "must start with http:// or https://")
	}
	for _, p := range c.HTTP.TrustedProxies {
		if _, err := netip.ParsePrefix(p); err != nil {
			add("http.trusted_proxies", "invalid CIDR %q", p)
		}
	}
	if c.HTTP.MaxBodyBytes < 1024 {
		add("http.max_body_bytes", "must be at least 1024")
	}
	for k, d := range map[string]time.Duration{
		"http.read_timeout": c.HTTP.ReadTimeout, "http.write_timeout": c.HTTP.WriteTimeout,
		"http.idle_timeout": c.HTTP.IdleTimeout, "http.shutdown_timeout": c.HTTP.ShutdownTimeout,
		"auth.session_idle_timeout": c.Auth.SessionIdleTimeout, "auth.session_absolute_timeout": c.Auth.SessionAbsoluteTimeout,
		"auth.reauth_window": c.Auth.ReauthWindow, "auth.sign_in_rate_window": c.Auth.SignInRateWindow,
	} {
		if d <= 0 {
			add(k, "must be a positive duration")
		}
	}
	switch c.Log.Level {
	case "debug", "info", "warn", "error":
	default:
		add("log.level", "must be one of debug, info, warn, error (got %q)", c.Log.Level)
	}
	switch c.Log.Format {
	case "json", "text":
	default:
		add("log.format", "must be json or text (got %q)", c.Log.Format)
	}
	switch p := c.Database.Path; {
	case p == "":
		add("database.path", "must not be empty")
	case strings.HasPrefix(p, "file:"):
		add("database.path", "must be a plain file path, not a %q URI (got %q)", "file:", p)
	case strings.HasPrefix(p, ":"):
		add("database.path", "must not start with %q (got %q)", ":", p)
	case strings.ContainsAny(p, "?#%"):
		add("database.path", "%s", uriPathProblem(p))
	}
	if _, err := time.LoadLocation(c.Locale.Timezone); err != nil || c.Locale.Timezone == "" {
		add("locale.timezone", "unknown IANA timezone %q", c.Locale.Timezone)
	}
	if c.Auth.PasswordMinBytes < 8 {
		add("auth.password_min_bytes", "must be at least 8")
	}
	if c.Auth.SessionAbsoluteTimeout < c.Auth.SessionIdleTimeout {
		add("auth.session_absolute_timeout", "must not be shorter than auth.session_idle_timeout")
	}
	if c.Auth.SignInRateLimit < 1 {
		add("auth.sign_in_rate_limit", "must be at least 1")
	}
	if !c.Auth.PasswordLogin && !c.Auth.OIDC.Enabled {
		add("auth.password_login", "cannot be false unless auth.oidc.enabled is true")
	}
	if o := c.Auth.OIDC; o.Enabled {
		if o.Issuer == "" {
			add("auth.oidc.issuer", "required when OIDC is enabled")
		}
		if o.ClientID == "" {
			add("auth.oidc.client_id", "required when OIDC is enabled")
		}
		if o.ClientSecret == "" {
			add("auth.oidc.client_secret", "required when OIDC is enabled (set %sAUTH_OIDC_CLIENT_SECRET or auth.oidc.client_secret_file)", EnvPrefix)
		}
		if !containsString(o.Scopes, "openid") {
			add("auth.oidc.scopes", "must include openid")
		}
	}
	if c.Storage.Path == "" {
		add("storage.path", "must not be empty")
	}
	if c.Storage.MaxUploadBytes < 1024 {
		add("storage.max_upload_bytes", "must be at least 1024")
	}
	if p := c.Events.Pulse; p.Enabled {
		if !strings.HasPrefix(p.URL, "tls://") && !strings.HasPrefix(p.URL, "nats://") {
			add("events.pulse.url", "must be a tls:// (or nats:// for local testing) URL")
		}
		if p.CredsFile == "" {
			add("events.pulse.creds_file", "required when Pulse is enabled")
		}
		if p.Source == "" {
			add("events.pulse.source", "must not be empty")
		}
		if p.MaxAttempts < 1 {
			add("events.pulse.max_attempts", "must be at least 1")
		}
		if p.PollInterval <= 0 {
			add("events.pulse.poll_interval", "must be a positive duration")
		}
	}
	if c.Secrets.Key != "" && !validSecretKey(c.Secrets.Key) {
		add("secrets.key", "must be 32 bytes encoded as base64 or hex")
	}
	if c.Trash.Retention < time.Hour {
		add("trash.retention", "must be at least 1h")
	}
	if w := c.Webhooks; w.PollInterval <= 0 || w.Retention <= 0 {
		add("webhooks", "poll_interval and retention must be positive durations")
	}
	for _, h := range c.Push.AllowedHosts {
		name := strings.TrimPrefix(h, "*.")
		if name == "" || strings.ContainsAny(name, "/:@ *") {
			add("push.allowed_hosts", "invalid host %q: use a host name such as push.example.com or *.example.com", h)
		}
	}
	for _, p := range c.Webhooks.AllowedCIDRs {
		if _, err := netip.ParsePrefix(p); err != nil {
			add("webhooks.allowed_cidrs", "invalid CIDR %q", p)
		}
	}
	if p := c.Events.Pulse; p.LogKeep < 1 || p.LogKeep > 1_000_000 {
		add("events.pulse.log_keep", "must be between 1 and 1000000")
	}
	if p := c.Events.Pulse; p.LogPayload < 0 || p.LogPayload > 1<<20 {
		add("events.pulse.log_payload_bytes", "must be between 0 and 1048576")
	}
	if c.Links.PerMinute < 1 || c.Links.PerMinute > 600 {
		add("links.per_minute", "must be between 1 and 600")
	}
	if w := c.Webhooks; w.MaxAttempts < 1 || w.MaxAttempts > 50 {
		add("webhooks.max_attempts", "must be between 1 and 50")
	}
	errs = append(errs, c.validateOAuth()...)
	errs = append(errs, c.validateNotify()...)
	errs = append(errs, c.validateCalendar()...)
	return joinSorted(errs)
}

// uriPathProblem explains why a database.path with "?", "#" or "%" is refused.
// Orbit 0.4 and older opened "file:"+path, which SQLite reads as a URI: the
// name ends at the first "?" or "#" and %xx stands for a byte. Such a database
// is therefore not in the file the path names, and opening that file would
// silently start an empty one, so the message says where the data is.
func uriPathProblem(path string) string {
	msg := fmt.Sprintf(`must not contain "?", "#" or "%%" (got %q)`, path)
	old := path
	if i := strings.IndexAny(old, "?#"); i >= 0 {
		old = old[:i]
	}
	var b strings.Builder
	for i := 0; i < len(old); i++ {
		if old[i] == '%' && i+2 < len(old) {
			if c, err := hex.DecodeString(old[i+1 : i+3]); err == nil {
				b.Write(c)
				i += 2
				continue
			}
		}
		b.WriteByte(old[i])
	}
	old = b.String()
	if old == "" || strings.HasSuffix(old, "/") {
		return msg // names no file, so 0.4 kept no database there
	}
	return msg + fmt.Sprintf(`: Orbit 0.4 and older read it as a URI and kept this database in %q. `+
		`With Orbit stopped, move that file (and its -wal and -shm files, if any) to a name without these characters, `+
		`set database.path to it, and keep orbit.secret-key from %q, if there is one, beside it`, old, filepath.Dir(path))
}

// oauthGrantable lists the permissions mcp.oauth.scopes may name; oauthNever
// are known permissions an app can never hold (they would let it mint API
// tokens that escape OAuth revocation, manage users or read the audit log).
var (
	oauthGrantable = []string{"items.read", "items.write", "automations.manage", "settings.read"}
	oauthNever     = []string{"users.manage", "tokens.manage", "audit.read", "settings.write", "root"}
)

// validateOAuth checks mcp.oauth.
func (c *Config) validateOAuth() []error {
	var errs []error
	add := func(key, format string, a ...any) {
		errs = append(errs, fmt.Errorf("%s: %s", key, fmt.Sprintf(format, a...)))
	}
	o := c.MCP.OAuth
	if o.Enabled {
		if !c.MCP.Enabled {
			add("mcp.oauth.enabled", "needs mcp.enabled")
		}
		if !httpsOrLoopback(c.HTTP.PublicURL) {
			add("mcp.oauth.enabled", "needs an https http.public_url (plain http is allowed only for localhost, 127.0.0.1 and [::1])")
		} else if p, err := url.Parse(c.HTTP.PublicURL); err == nil && (strings.Trim(p.EscapedPath(), "/") != "" || p.RawQuery != "" || p.ForceQuery || p.Fragment != "" || strings.Contains(c.HTTP.PublicURL, "#")) {
			// RFC 8414 discovery inserts /.well-known/ before the issuer's path, so a path issuer can't be found.
			add("mcp.oauth.enabled", "needs an http.public_url with no path, query or fragment (the OAuth issuer is the origin)")
		}
	}
	if len(o.Scopes) == 0 || !containsString(o.Scopes, "items.read") {
		add("mcp.oauth.scopes", "must include items.read")
	}
	seenScope := map[string]bool{}
	for _, s := range o.Scopes {
		switch {
		case seenScope[s]:
			add("mcp.oauth.scopes", "%q is listed twice", s)
		case containsString(oauthNever, s):
			add("mcp.oauth.scopes", "%q can never be granted to an app", s)
		case !containsString(oauthGrantable, s):
			add("mcp.oauth.scopes", "unknown permission %q (allowed: %s)", s, strings.Join(oauthGrantable, ", "))
		}
		seenScope[s] = true
	}
	seenHost := map[string]bool{}
	for _, h := range o.RedirectHosts {
		switch {
		case !validRedirectHost(h):
			add("mcp.oauth.redirect_hosts", "invalid host %q: use a host name such as chatgpt.com, or *.example.com for its subdomains", h)
		case seenHost[strings.ToLower(h)]:
			add("mcp.oauth.redirect_hosts", "%q is listed twice", h)
		}
		seenHost[strings.ToLower(h)] = true
	}
	if o.AccessTokenTTL < 5*time.Minute || o.AccessTokenTTL > 24*time.Hour {
		add("mcp.oauth.access_token_ttl", "must be between 5m and 24h")
	}
	if o.RefreshTokenTTL < time.Hour || o.RefreshTokenTTL > 8760*time.Hour {
		add("mcp.oauth.refresh_token_ttl", "must be between 1h and 8760h")
	}
	if o.GrantMaxAge < 0 {
		add("mcp.oauth.grant_max_age", "must be 0 (no limit) or a positive duration")
	}
	if o.RegistrationRateLimit < 1 || o.RegistrationRateLimit > 1000 {
		add("mcp.oauth.registration_rate_limit", "must be between 1 and 1000")
	}
	if o.UnusedClientTTL < time.Hour {
		add("mcp.oauth.unused_client_ttl", "must be at least 1h")
	}
	return errs
}

var hostLabelRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// validRedirectHost accepts a DNS host name (chatgpt.com) or a wildcard for
// the subdomains of a name with at least two labels (*.example.com, not
// *.com). Labels are 1-63 letters, digits and inner hyphens.
func validRedirectHost(h string) bool {
	name, wildcard := strings.CutPrefix(strings.ToLower(h), "*.")
	if name == "" || len(name) > 253 {
		return false
	}
	labels := strings.Split(name, ".")
	if wildcard && len(labels) < 2 {
		return false
	}
	for _, l := range labels {
		if !hostLabelRE.MatchString(l) {
			return false
		}
	}
	return true
}

// httpsOrLoopback reports whether u is an https URL with a host, or an http
// URL whose host is a loopback name or address.
func httpsOrLoopback(u string) bool {
	p, err := url.Parse(u)
	if err != nil || p.User != nil || p.Hostname() == "" {
		return false
	}
	switch p.Scheme {
	case "https":
		return true
	case "http":
		h := p.Hostname()
		return h == "localhost" || h == "127.0.0.1" || h == "::1"
	}
	return false
}

var telegramSecretRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,256}$`)

// validateNotify checks notify, push and telegram.
func (c *Config) validateNotify() []error {
	var errs []error
	add := func(key, format string, a ...any) {
		errs = append(errs, fmt.Errorf("%s: %s", key, fmt.Sprintf(format, a...)))
	}
	n := c.Notify
	for _, d := range []struct {
		key string
		v   time.Duration
	}{{"notify.reminder_interval", n.ReminderInterval}, {"notify.poll_interval", n.PollInterval}, {"notify.retention", n.Retention}} {
		if d.v <= 0 {
			add(d.key, "must be a positive duration")
		}
	}
	if n.MaxAttempts < 1 || n.MaxAttempts > 50 {
		add("notify.max_attempts", "must be between 1 and 50")
	}
	if s := c.Push.Subject; s != "" && !strings.HasPrefix(s, "https://") && (!strings.Contains(s, "@") || strings.ContainsAny(s, " \t:")) {
		add("push.subject", "must be an https URL or an e-mail address")
	}
	t := c.Telegram
	if t.Mode != "polling" && t.Mode != "webhook" {
		add("telegram.mode", "must be polling or webhook (got %q)", t.Mode)
	}
	if t.PollTimeout < 0 || t.PollTimeout > 50*time.Second {
		add("telegram.poll_timeout", "must be between 0s and 50s")
	}
	if !t.Enabled {
		return errs
	}
	if t.BotToken == "" {
		add("telegram.bot_token", "required when Telegram is enabled (set %sTELEGRAM_BOT_TOKEN or telegram.bot_token_file)", EnvPrefix)
	}
	if !strings.HasPrefix(t.APIBaseURL, "https://") && !strings.HasPrefix(t.APIBaseURL, "http://") {
		add("telegram.api_base_url", "must be an http(s) URL")
	}
	if t.Mode == "webhook" {
		if !telegramSecretRE.MatchString(t.WebhookSecret) {
			add("telegram.webhook_secret", "required in webhook mode: 1-256 characters A-Z a-z 0-9 _ - (set %sTELEGRAM_WEBHOOK_SECRET or telegram.webhook_secret_file)", EnvPrefix)
		}
		if !strings.HasPrefix(c.HTTP.PublicURL, "https://") {
			add("telegram.mode", "webhook needs an https http.public_url")
		}
	}
	return errs
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// Error lists every configuration problem.
type Error struct {
	Problems []string
}

func (e *Error) Error() string {
	return "invalid configuration:\n  - " + strings.Join(e.Problems, "\n  - ")
}

func joinSorted(errs []error) error {
	if len(errs) == 0 {
		return nil
	}
	out := &Error{}
	for _, e := range errs {
		var ce *Error
		if errors.As(e, &ce) {
			out.Problems = append(out.Problems, ce.Problems...)
			continue
		}
		out.Problems = append(out.Problems, e.Error())
	}
	sortStrings(out.Problems)
	return out
}
