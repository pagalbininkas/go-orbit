# Security

How Orbit authenticates people and programs, what it limits, where it will and will not connect to, how it stores
secrets, and what it records. Configuration keys are in [configuration.md](configuration.md).

## Users, roles and visibility

- Sign-in is by **username** and password.
- Two roles:

  | Role | Permissions |
  |---|---|
  | `admin` | Every permission. |
  | `member` | `items.read`, `items.write`, `settings.read`, `tokens.manage` (own tokens). |

- Permissions: `items.read`, `items.write`, `automations.manage`, `settings.read`, `settings.write`,
  `tokens.manage`, `users.manage`, `audit.read`. Every API operation needs exactly one.
- The first administrator is created on the server with `orbit admin bootstrap`. Further users are created under
  Settings → Users (`users.manage`).
- **Items are private to their owner.** Another user sees an item only when its visibility is `household` or when
  it mentions them. Whoever can see an item can also change it. Other users' private items answer 404.
- Label keys are shared by all users. Views belong to their creator and to the users in `shared_with`. Pulse rules
  and calendar accounts are per user.

## Passwords

- Argon2id (64 MiB memory, 3 passes, 2 threads), stored in PHC format.
- `auth.password_min_bytes` minimum (default 12; despite the name it counts characters, not bytes), 1024 bytes maximum. No composition rules.
- Changing your password ends your other sessions. An administrator reset ends all of that user's sessions.
- Lost administrator password: `orbit admin set-password --username NAME` on the server. The new password is read
  from `ORBIT_ADMIN_PASSWORD`, a no-echo prompt or standard input, never from the command line.

## Two-factor authentication

- TOTP (RFC 6238: SHA-1, 6 digits, 30 seconds). Enrol under Settings → Security.
- Ten recovery codes are shown once at enrolment and stored as hashes. Each works once. They can be regenerated.
- A code is accepted **once**: a code for the same or an earlier 30-second step than the last accepted one is
  refused, across sessions and re-authentication.
- `auth.require_totp: true` limits every password session without an authenticator to the enrolment endpoints.
  Sessions signed in through OIDC are not asked for an Orbit code: the identity provider is responsible for the
  second factor.

## Sessions

- Sessions are server-side. The cookie holds a random token; the server stores its hash.
- The cookie is `__Host-orbit_session`: `HttpOnly`, `Secure`, `SameSite=Lax`. With `auth.cookie_secure: false`
  (plain-HTTP loopback development only) the `__Host-` prefix and `Secure` are dropped.
- `auth.session_idle_timeout` (default 30m) and `auth.session_absolute_timeout` (default 12h) are checked on every
  request. Ending a session, disabling a user or changing a password takes effect on the next request. An open live
  stream (`GET /api/v1/watch`) ends within a poll interval.
- **CSRF.** A state-changing request with the cookie must come from the origin of `http.public_url` and carry the
  session's `X-CSRF-Token` (from `GET /api/v1/session`). Bearer-token requests are exempt.

### Re-authentication

Sensitive actions need a sign-in or re-authentication within `auth.reauth_window` (default 10m). The UI asks for
your password or authenticator code and retries. The API answers `403 reauth_required`. The actions:

- creating an API token;
- creating, changing or deleting a user;
- approving an app's connection request (OAuth consent);
- creating, changing or deleting a static OAuth client, and rotating its secret;
- disabling TOTP and regenerating recovery codes;
- unlinking an OIDC identity;
- creating a Telegram link code.

API tokens skip interactive steps by design. Operations that must not be automated are closed to tokens altogether
(below).

## OIDC (optional)

One provider, configured with `auth.oidc.*`. Register the redirect address
`<http.public_url>/api/v1/auth/oidc/callback` with the provider.

```yaml
auth:
  oidc:
    enabled: true
    issuer: "https://id.example.com"
    client_id: "orbit"
    client_secret_file: /run/secrets/oidc_client_secret   # or ORBIT_AUTH_OIDC_CLIENT_SECRET
    display_name: "Example SSO"
```

- Authorisation code flow with PKCE. The identity is stored as the provider's issuer and subject, not the e-mail.
- **Linking is explicit.** A signed-in user links their identity under Settings → Security. An unknown identity is
  refused unless `auth.oidc.allow_provisioning: true`, which creates a `member`.
- `auth.password_login: false` turns password sign-in off for everyone, and the sign-in page redirects to the
  provider. Linking alone never disables passwords.

**Status.** OIDC is tested against a local stub provider only.

### Break-glass

If the identity provider is down while password sign-in is off:

```shell
orbit serve --break-glass-admin NAME
```

This re-enables password sign-in for that one administrator. It is logged at start and the sign-ins are audited
with the method `break_glass`. Restart without the flag afterwards.

## API tokens

- Format `orb_<8 base32 characters>_<43 base64url characters>`. The fixed prefix makes tokens easy for secret
  scanners to find. Only a SHA-256 hash is stored, plus the prefix and the last four characters.
- A token is shown once, at creation. No expiry by default; set one with `--expires 90d` or in the UI.
- Grants must be a subset of the creator's permissions. At use, the effective permissions are the grants that the
  owner's **current** role still holds. A disabled owner disables the token.
- A **root** token carries every permission. It can be created only by an administrator session, by another root
  token or with the CLI. Treat it as an administrator password without a second factor.
- Revocation is immediate.

```shell
orbit admin token create --username you --name grafana --grants items.read --expires 90d
orbit admin token create --username you --name terraform --root
```

Give each integration its own token with the fewest grants. To rotate: create the new token, switch the consumer,
revoke the old one.

### What tokens cannot do

| Operation | Why it needs a browser session |
|---|---|
| Subscribe a browser to web push | The subscription receives the user's notifications. |
| Create a Telegram link code | The linked chat then acts as the user. |
| Open the live change stream | Session only. |
| Use MCP as a browser session | The reverse: MCP accepts **only** tokens, so an assistant always acts with explicit grants. |

### OAuth for MCP apps

With `mcp.oauth.enabled`, apps such as ChatGPT connect with OAuth 2.1 instead of a pasted API token
([mcp.md](mcp.md)). The model:

- **Consent is always shown.** Every connection is approved by a signed-in user (a recent sign-in, like creating an
  API token) in the browser that started it; the request is tied to that browser by a cookie that is cleared after the
  decision, and to the first user who opens it. A token or a half-signed-in session cannot approve.
- **Tokens.** Access tokens (`orb_at_`, 1 hour), refresh tokens (`orb_rt_`, 30 days idle) and static client secrets
  (`orb_cs_`) are opaque; only SHA-256 hashes are stored, and the prefixes are redacted from logs. Codes are single
  use (a second use revokes the connection). Refresh tokens rotate; presenting a rotated one revokes the connection.
  A connection lasts at most `mcp.oauth.grant_max_age`.
- **Audience.** An access token is bound to the MCP resource (`<http.public_url>/api/v1/mcp`). The auth middleware
  accepts it on that exact path (not on a path that only decodes to it, such as `/api/v1/mc%70`) and on the calls
  the MCP endpoint makes in-process for the same connection, and nowhere else: on any other route it is
  anonymous. Such a route answers `401` with the usual error body and **no** `WWW-Authenticate` header: only the MCP
  endpoint tells a client how to authenticate, so a token meant for MCP is never offered as a credential for the
  rest of the API. The MCP endpoint's `WWW-Authenticate` names the resource metadata, and carries
  `error="invalid_token"` only when a Bearer token was sent and refused.
- **Upload links.** A grant that creates a link with `create_upload` lets its app upload one file to one item, from outside `/mcp`:
  the link's own `orb_up_` token is the only credential (stored as a hash, used once, valid 15 minutes). It is re-checked at
  upload time: the connection must still be live, and the grant must still include `items.write` and see the item, or the file is refused.
- **Permissions.** `users.manage`, `tokens.manage`, `audit.read` and `settings.write` can never be granted, so an
  app cannot mint tokens or read the audit log. Effective permissions are the connection's, narrowed at every call by
  `mcp.oauth.scopes`, the app's own scopes (static clients) and the user's current role. Token responses and the
  connected-apps list show the narrowed set.
- **Clients.** A client is public (PKCE with S256 is required) or, for static clients only, confidential with a
  generated secret. Dynamic registration and metadata documents create unverified clients; consent shows that and
  the document's host, because name and home page are the app's own claims. Static clients are shown as verified. Metadata documents are fetched through the outbound policy below
  (public addresses only), at most 500 unconnected clients (5 per exact host name; subdomains count separately) are kept, and a `client_id` URL with dot
  segments, including percent-encoded ones, is refused.
- **Limits.** Authorization, token and revocation requests are limited per client address; failed client
  authentications are limited per client and address (10 a minute), which also locks that client out from that address
  for a while; consent decisions per user; registrations per address per hour. Behind a proxy or a tunnel set
  `http.trusted_proxies`, or these budgets are shared by everyone.
- **Revoking.** **Settings → Connected apps** disconnects an app at once. An administrator's password reset or
  disabling an account disconnects that user's apps; the user's own password change does not. Deleting a client
  (needs a recent sign-in) removes its connections.

Over MCP, a webhook persona's signing secret is never returned, and rotating it is not a tool
([mcp.md](mcp.md#what-is-not-available-over-mcp)).

## Rate limits

| What | Limit |
|---|---|
| Password and TOTP attempts, per account | `auth.sign_in_rate_limit` per `auth.sign_in_rate_window` (default 5 per 15 minutes). One attempt comes back every window ÷ limit. |
| The same, per client address | Four times the account limit. IPv6 clients are grouped by /64. |
| MCP tool calls, per token | 120 per minute, bursts of 60. |
| Link preview fetches, per user | `links.per_minute` (default 20). Cached previews do not count. |
| Telegram link attempts, per chat | 5, then one more every 2 minutes. |

Sign-in, the TOTP step, re-authentication and the current-password check of a password change share one budget. An
attempt is counted **before** the password is checked, so parallel guesses cannot exceed the budget; a success
gives its attempt back. Over the limit the answer is 429 with `retry_after_seconds` and a `Retry-After` header. Unknown usernames and
wrong passwords get the same answer.

Behind a reverse proxy, set `http.trusted_proxies`. Otherwise every client appears to come from the proxy and
shares one address budget.

The limits are kept in memory, for at most 100,000 keys per limit. When that many keys are all partly used up, further
new keys share one budget, so a flood of new addresses or usernames does not reset anyone's lockout.

## Outbound requests (SSRF policy)

Orbit makes HTTP requests to addresses that users supply. All of them go through one policy
(`internal/platform/netpolicy`):

| Request | Triggered by |
|---|---|
| Attachment download | `attach` / `POST /api/v1/attachments/upload` with `url` |
| Link preview | A URL in an item |
| Webhook delivery | Mentioning a webhook persona |
| CalDAV | A user's calendar account |
| Web push | A browser's push subscription endpoint |
| OAuth client metadata document | An app connecting with a URL as its `client_id` |

The policy:

- **Public addresses only.** Loopback, private ranges (`10/8`, `172.16/12`, `192.168/16`, IPv6 unique-local),
  carrier-grade NAT, link-local, multicast, reserved and documentation ranges are refused. So are IPv6 forms that
  embed such an IPv4 address (NAT64, 6to4, Teredo, IPv4-mapped), local-use NAT64 (`64:ff9b:1::/48`) and addresses
  with a zone.
- **Checked at connect time**, on the resolved address. A host name that resolves to a private address is refused,
  and so is a change of DNS answer between the check and the connection (DNS rebinding).
- **Redirects are re-checked.** Webhook deliveries follow none. Link previews follow at most 5.
- Only `http` and `https`; web push endpoints and OAuth client metadata documents must be `https`. URLs with
  credentials are refused. No environment proxy is used.
- Link previews send no cookies or credentials, read at most 1 MiB and give up after 5 seconds.
- Web push endpoints must also be on a known push service (FCM, Mozilla autopush, Apple, Windows) or in
  `push.allowed_hosts`.

### The `*_allowed_cidrs` settings

Two settings open private ranges, each for one purpose:

| Key | Opens private ranges for |
|---|---|
| `webhooks.allowed_cidrs` | Webhook personas, for example a bot on your LAN. |
| `calendar.allowed_cidrs` | CalDAV servers, for example a home Nextcloud or Radicale. |

```yaml
webhooks:
  allowed_cidrs: ["192.168.1.0/24"]
calendar:
  allowed_cidrs: ["192.168.1.0/24"]
```

- A listed range allows private, loopback and carrier-grade NAT addresses inside it, and documentation and other
  special-purpose ranges that are not publicly routable.
- **IPv6 forms of a private, loopback or carrier-grade NAT IPv4 address** (NAT64 `64:ff9b::/96`, 6to4 `2002::/16`,
  IPv4-compatible `::/96` and Teredo `2001::/32`) are allowed only when the IPv4 address they carry is in a listed
  range. Listing the IPv6 range, or `::/0`, does not open them.
- Teredo and IPv6 addresses outside `2000::/3` are refused unless listed; NAT64 (`64:ff9b::/96`) of a public IPv4
  address is allowed. Local-use NAT64 (`64:ff9b:1::/48`) has its own rule, below.
- **Local-use NAT64** (`64:ff9b:1::/48`) does not say where its IPv4 address is, so Orbit reads it in each RFC 6052
  layout (`/48`, `/56`, `/64` and `/96`). A `/48`, `/56` or `/64` reading that starts with 0 or with 240 and above
  is ignored as padding; the `/96` reading (the last 32 bits) always counts. Such an address is refused unless listed
  IPv4 ranges hold **every** reading, public ones included. Listing an IPv6 range, or `::/0`, does not open it.
  `64:ff9b:1:a00:0:100:808:808` reads as `10.0.0.1` (`/48`) and `8.8.8.8` (`/96`), so it needs both, for example
  `10.0.0.0/8` and `8.8.8.8/32`. A reading that is a metadata, link-local, multicast or other never-allowed address
  refuses it whatever is listed. That includes `0.0.0.0/8` in the `/96` reading, so an address whose last 32 bits are
  zero is never reachable.
- A listed range never opens multicast, `0.0.0.0/8`, `240.0.0.0/4` or unspecified addresses.
- **Link-local and cloud metadata addresses stay blocked even when a listed range contains them**:
  `169.254.0.0/16`, `fe80::/10` and the metadata addresses of the large clouds.
- The settings do not affect each other, and they do not affect attachment downloads or link previews, which are
  always public-only.
- List the smallest range that works. Every user who can create a persona (`automations.manage`) or a calendar
  account can then reach those addresses through Orbit.

CalDAV has two more rules. The password is sent only to the scheme, host and port that the user entered (an
upgrade from http to https on the same host is allowed); a redirect or discovery answer that points elsewhere ends
the setup with an error that names the address. Plain-http server URLs are accepted only for local-network hosts.

Connections that the operator configures (the OIDC issuer, Pulse, the Telegram Bot API, Google's endpoints) are not
user-supplied and are not subject to the policy.

## Secrets at rest

Secrets that Orbit must be able to read back are sealed with AES-256-GCM (`internal/platform/secretbox`, on go-x
`keyring`) before they are stored:

- webhook persona signing secrets and static header values;
- CalDAV passwords and Google refresh tokens;
- the web push (VAPID) private key;
- authenticator (TOTP) secrets.

Each kind of secret has its own data key. The data keys are stored in the database, wrapped by the secrets key, which
is not. A sealed value is bound to its column and row and does not open anywhere else.

The secrets key is 32 bytes:

- from `ORBIT_SECRETS_KEY` (base64 or hex), or the file named by `secrets.key_file`; or
- when neither is set, generated on first start and written to **`orbit.secret-key`** beside the database, mode
  0600. Orbit logs a warning when it does this.

**Back the key up with the database.** `orbit backup` copies the generated key next to the snapshot
([backup.md](backup.md)); a key that you supply yourself is not copied, so keep it where you keep your other
secrets. Orbit does not start with a missing or different key while the database holds sealed secrets, so that a wrong
setting cannot do damage: put the original key back.

### A lost secrets key

Without the key, the sealed secrets are gone; items, attachments and everything else are not affected. To start with
a new key, remove the sealed secrets. This also **turns two-factor sign-in off** for every user (except in the case
below the statements). With Orbit stopped, and after a copy of the database file, run in `sqlite3 <database.path>`:

```sql
DELETE FROM keyring_keys;
DELETE FROM keyring_canary;
DELETE FROM push_vapid;
DELETE FROM calendar_oauth_states;
DELETE FROM totp_enrollments;
UPDATE people SET secret_enc = '', prev_secret_enc = NULL, headers_enc = NULL, header_names = '[]' WHERE kind = 'webhook';
UPDATE calendar_accounts SET credentials_enc = '';
UPDATE users SET totp_secret = NULL, totp_enabled_at = NULL;
```

If the key was already lost at the first start after an upgrade from 0.4 or older, authenticator secrets are not
sealed yet: leave out the `DELETE FROM totp_enrollments` and `UPDATE users` statements, and two-factor sign-in keeps
working. That is the case when `SELECT count(*) FROM keyring_keys;` gives 0 before you run the statements.

Start Orbit, then rotate the secret of each webhook persona and set its `headers` again, enter the password of CalDAV
accounts again, reconnect Google accounts, enable push in every browser and add the authenticators again.

### Stored as hashes, or not at all

Secrets that Orbit only needs to verify are stored as hashes and cannot be recovered: passwords (Argon2id),
session tokens, API tokens, recovery codes, Telegram link codes and static OAuth client secrets (Orbit generates
these and shows them once, on create and on rotate; it keeps the hash and the last four characters).

Operator secrets (the OIDC client secret, the Telegram bot token and webhook secret, the Google client secret) are
read from the environment or a file at start and are never written to the database. A secret in the YAML file or on
the command line is a configuration error ([configuration.md](configuration.md#secrets)).

The database and the attachment files are not encrypted as a whole. Protect the data directory with file
permissions and disk encryption.

## What is logged and audited

### Logs

Structured logs (JSON by default) go to standard error. Each request line (`http.request`) has the method, the path,
the matched route pattern, status, size, duration and request id. The access log does not record query strings,
headers or request and response bodies. A path can hold record ids and label keys. The credentials that travel in a
path (an upload link's token, a connection request's id) are replaced by `[REDACTED]`.

Redaction is applied to every log line and to audit details: values of fields named like `token`, `secret`,
`password`, `api_key`, `authorization` or `cookie` become `[REDACTED]`, and so does anything that
looks like a credential wherever it appears: an Orbit token (`orb_…`), a webhook secret (`whsec_…`), a Telegram bot
token, a bearer token, the common API key formats, a JSON Web Token, a private key or a password in a URL. A key
recognized only by its prefix (such as `glpat-`) keeps the prefix: `glpat-[REDACTED]`. Errors from the Telegram and Pulse clients are reported without URLs, paths or
credentials.

A 5xx answer to a client carries a generic message and the request id only. The cause is in the log under that id.

### Audit log

The audit log records who did what: the actor, the token id for token calls, the channel (`http`, `mcp`, `cli`,
`pulse`, `telegram`, `system`), the client address, the request id, the action and its target. Read it at
`GET /api/v1/audit` or with the `list_audit` tool (permission `audit.read`).

Recorded:

- sign-in success and failure, the second-factor step, re-authentication, sign-out, session revocation;
- password changes and resets, TOTP enable and disable, recovery-code regeneration, OIDC link and unlink;
- user create, update, role change and delete; token create and revoke;
- OAuth client register, update, secret rotation, delete and eviction; failed client authentications; connection
  approvals, denials and revocations; reused codes and refresh tokens; token issues (the client and grant, never the
  token);
- every state change to items, attachments, views, label keys, reminders, people and personas, Pulse rules,
  calendar accounts and promotions, push subscriptions, Telegram links and notification preferences;
- every state-changing call made with an API token (`api.write`), and denied ones.

Not recorded: reads. Never written: passwords, codes, token values, signing secrets, header values, credentials.

### Events and metrics

- Pulse events carry identifiers, states, titles, labels and tags. Notes are left out unless
  `events.pulse.include_body` is true; places, file names and file contents are never included
  ([`contracts/events.md`](../contracts/events.md)).
- Metrics are served on the management listener without authentication. Their labels are route patterns, status
  classes, job names, tool names and outcomes, never user data. Keep the listener on loopback
  ([install.md](install.md#the-management-listener)).

## Browser hardening

Every response carries a Content-Security-Policy that allows scripts, fonts and connections from Orbit's own origin
only, with one exception: `connect-src` also lists the public Iconify API hosts (`api.iconify.design` and
`api2.iconify.design`), which the browser queries for icons outside the built-in set ([views.md](views.md#icons)).
Orbit's server does not proxy or cache them, and scripts, styles, images and frames stay closed to them.
Icons outside the built-in set load from the public Iconify API; the policy allows only those two hosts, and only in
`connect-src`. Every response also carries `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`,
`X-Frame-Options: DENY`, `Cross-Origin-Opener-Policy: same-origin` and a `Permissions-Policy` that denies camera, microphone and
geolocation. Attachments are served with `Content-Security-Policy: sandbox` and `nosniff`, and are offered for
download unless they are raster images, audio, video, PDF or plain text. Markdown notes are sanitised before they
are rendered.

## Checklist for a public instance

- [ ] `http.public_url` is the HTTPS address; `auth.cookie_secure` is true.
- [ ] `http.trusted_proxies` lists the reverse proxy.
- [ ] `http.management_listen` is on loopback and not routed by the proxy.
- [ ] Every administrator has TOTP, or `auth.require_totp` is true.
- [ ] The secrets key is backed up with the database.
- [ ] Assistants have their own tokens with `items.read,items.write`, not root tokens.
- [ ] If OAuth is on: `http.public_url` is the https address apps use, `http.trusted_proxies` lists the proxy or tunnel,
      and `mcp.oauth.redirect_hosts` is set to the hosts you expect (for example `chatgpt.com`, plus `localhost` for local apps).
- [ ] `webhooks.allowed_cidrs` and `calendar.allowed_cidrs` are empty or as narrow as possible.
