# Connecting an assistant over MCP

Orbit serves the [Model Context Protocol](https://modelcontextprotocol.io) in two ways:

- **Streamable HTTP** at `POST /api/v1/mcp` (stateless, JSON responses). On by default; `mcp.enabled: false` turns it
  off.
- **stdio** with `orbit mcp stdio`, a local bridge that forwards each call to a running Orbit over HTTP.

Every tool is an API operation. A call is validated against the tool's JSON Schema and then sent through the same
router as a browser request, with your token. Permissions, validation, rate limits and the audit log are therefore
the same as for the UI, and nothing the UI can do with items is missing. The full tool list is in
[`docs/reference/mcp-tools.md`](../reference/mcp-tools.md) (generated; also printed by `orbit mcp tools`).

## 1. Create a token

Browser sessions cannot use MCP. A token is always required.

```shell
orbit admin token create --username you --name claude --grants items.read,items.write
orbit admin token create --username you --name claude-readonly --grants items.read --expires 90d
```

The token (`orb_<8 characters>_<43 characters>`) is printed once on standard output. You can also create one in the
web UI under **MCP** or **Settings → Tokens**.

![The MCP screen: the server URL, a Create token for an assistant button, a Claude Code snippet with a token placeholder, and the agent inbox with Approve buttons](../../site/public/screenshots/mcp.png "The MCP screen: connection snippets and the items assistants captured")

### Grants

A token acts for its owner and is limited to its grants.

| Grant | Allows |
|---|---|
| `items.read` | Read items, attachments, views, labels and people. |
| `items.write` | Create and change items, attachments, views and labels; reminders; calendar promotion. |
| `automations.manage` | Manage Pulse rules and webhook personas; read webhook deliveries. |
| `settings.read` | Read settings and integration status. |
| `settings.write` | Change settings. |
| `tokens.manage` | Create, list and revoke your own API tokens. |
| `users.manage` | Create users, change roles and disable accounts. |
| `audit.read` | Read the audit log. |

- A token cannot hold a permission its creator does not hold.
- At use, the effective permissions are the grants that the owner's **current** role still has. Demoting or
  disabling the owner takes effect on the token's next call.
- `--root` creates a token with every permission. Keep root tokens for Terraform and administration, not assistants.
- For an everyday assistant, `items.read,items.write` is enough. Add `settings.read` if it should check which
  integrations are connected.

Each tool's description starts with `[read-only]`, `[changes data]` or `[DESTRUCTIVE — removes or reverses data]`,
names the permission it needs, and carries the matching MCP annotations. A call without the permission returns a
`forbidden` tool error that names it.

## 2a. Streamable HTTP clients

```json
{
  "mcpServers": {
    "orbit": {
      "type": "http",
      "url": "https://orbit.example.com/api/v1/mcp",
      "headers": { "Authorization": "Bearer orb_xxxxxxxx_…" }
    }
  }
}
```

A request without a token answers `401 unauthenticated`. With OAuth off the header is `WWW-Authenticate: Bearer realm="orbit"`;
with OAuth on it names the protected resource metadata instead (section 3).

## 2b. Local stdio clients

```json
{
  "mcpServers": {
    "orbit": {
      "command": "orbit",
      "args": ["mcp", "stdio"],
      "env": { "ORBIT_ENDPOINT": "http://127.0.0.1:8080", "ORBIT_TOKEN_FILE": "/path/to/token" }
    }
  }
}
```

| Setting | Meaning |
|---|---|
| `ORBIT_ENDPOINT` or `--endpoint URL` | Base URL of the running Orbit. Default `http://127.0.0.1:8080`. |
| `ORBIT_TOKEN` | The API token. |
| `ORBIT_TOKEN_FILE` | A file that holds the token. Used when `ORBIT_TOKEN` is empty. |

The token is never read from the command line. The bridge needs no database access and no configuration file.

## 3. Connect ChatGPT and other OAuth apps

Apps such as ChatGPT cannot be given a token to paste. They connect with OAuth 2.1 (authorization code with PKCE): the
app sends you to Orbit, you sign in, and a consent page asks which permissions to grant. OAuth is **off** by default;
API tokens work either way. Everything below happens only for the MCP endpoint: an OAuth access token is accepted at
`/api/v1/mcp` and nowhere else.

### What the deployment needs

- `mcp.oauth.enabled: true` (with `mcp.enabled`), and an `http.public_url` that is the **https** address the app
  reaches, with no path, for example `https://orbit.example.com`. Orbit derives every OAuth address (issuer, token
  endpoint, the resource the tokens are valid for) from it, never from the request's `Host` header. Plain http is
  accepted only for `localhost`, `127.0.0.1` and `[::1]` (local development).
- The address must be reachable from the internet, by the app's servers (ChatGPT) or by your browser (local apps).
  A reverse proxy or a tunnel is fine; see [install.md](install.md). Orbit must see the real client address for its
  rate limits, so list the proxy or tunnel's address range in `http.trusted_proxies`. Orbit logs the warning
  `oauth.proxies_untrusted` at start when OAuth is on, `http.public_url` is https and `http.trusted_proxies` is empty:
  every app would then share one address budget.
- Configuration keys are in [configuration.md](configuration.md#mcp); the security model is in
  [security.md](security.md#oauth-for-mcp-apps).

### Connecting

1. Open **MCP** in the web UI. The *Connect ChatGPT and other apps* card shows whether OAuth is on, the server URL to
   give the app (`https://…/api/v1/mcp`) and the permissions an app can be granted.
2. In the app, add Orbit as an MCP connector with that URL and choose OAuth as the authentication. ChatGPT finds
   everything else from the URL: Orbit answers a call without a token with `401` and a `WWW-Authenticate` header that
   points at its protected resource metadata (`/.well-known/oauth-protected-resource/api/v1/mcp`).
3. Orbit sends you to sign in (a new sign-in is required to approve), then shows the app, where it will send you and
   the permissions it asks for. Untick what you do not want to give it; `items.read` is required. Approve.
4. The app is connected. It is listed in **Settings → Connected apps** with its permissions, when it connected and
   when it last called. **Disconnect** ends its access at once; the app's next call is `401` and it asks you to connect
   again.

![Settings, Connected apps: one app with its permissions, when it connected and when it last called, and a Disconnect button](../../site/public/screenshots/connected-apps.png "Connected apps: each connection with its permissions, and Disconnect")

This has been exercised with a fake OAuth client in the test suite; it has not been verified against ChatGPT itself
yet (see [Known limits](../../README.md#known-limits)).

### The consent page

The app sends you to Orbit's **Connect** page
(`/connect`), after you sign in if you are not already. The page shows:

- **Who is asking**: the app's name and, for an app that registered itself, an *Unverified app* badge, because anyone
  can register an app under any name. Apps an administrator added show *Added by an administrator*.
- **Where you will be sent** after you decide, with a warning when the app runs on your own device (localhost).
- **What it may do**, as checkboxes. `items.read` is always needed and cannot be unticked. The app's requested
  permissions start ticked, as do the ones you granted it before. Untick what you do not want to give; Orbit grants only
  the ticked permissions. Permissions an app can never receive (user, token, audit and settings-write access) are listed
  as not available to apps.

**Approve** needs a recent sign-in; Orbit asks for your password or authenticator code if yours is older than
`auth.reauth_window`. **Deny** tells the app you refused. A request that expired, was already decided or was started in
another browser shows *This request has expired*: start again from the app.

### How an app is identified

| Kind | How it comes to exist | Shown on the consent page as |
|---|---|---|
| Client ID metadata document | The app's `client_id` is an https URL (ChatGPT: `https://chatgpt.com/oauth/client.json`). Orbit fetches the document from public addresses only (https, no redirects, 5 seconds, 16 KiB) when a connection starts, checks that it names itself and allows a public client, and caches it as its HTTP headers say, between 5 minutes and 24 hours. Needs `mcp.oauth.client_metadata_documents`. | The host of the document prominently. The name and home page are the app's own words. |
| Dynamic registration | The app calls `POST /oauth/register`. Public clients only; limited per address per hour. Needs `mcp.oauth.dynamic_registration`. | **Unverified**. |
| Static client | An administrator adds it (below). | **Verified**. |

Whatever the kind, nobody gets access without consent: a client grants nothing by itself.

- A dynamically registered app that registers again gets a **new** client, so what you granted before is not
  remembered: its next consent page starts from the full request again. Metadata document and static clients keep
  their identity, and so their remembered permissions.
- Dynamic registration is capped: at most 500 registered clients that nobody has connected. When the cap is reached,
  Orbit makes room by removing the oldest of them that is more than 15 minutes old; if every one is younger, the
  registration is refused with `429` until some age or an administrator deletes them. Clients nobody uses are removed
  after `mcp.oauth.unused_client_ttl` anyway. Metadata document clients have the same cap, and at most 5 unconnected
  ones per host (the exact host name: subdomains count separately).
- With `mcp.oauth.redirect_hosts` set, every redirect URI's host must be listed, **including loopback**: a local app
  that redirects to `http://127.0.0.1:…` or `http://localhost:…` needs `localhost` or `127.0.0.1` in the list.
  Loopback redirects may use any port.

### Permissions and consent

- The consent page offers the permissions the app asked for (`scope`), within `mcp.oauth.scopes` and what your role
  holds. `users.manage`, `tokens.manage`, `audit.read` and `settings.write` can never be granted to an app. An app
  therefore cannot create or read tokens, manage users or read the audit log.
- Each approval creates a **new** connection. The next consent for the same app pre-selects what you granted before.
  If the app now asks for more (a step-up, for example it needs `items.write` after connecting with `items.read`),
  the new permission is ticked too, so the app does not loop; a permission you **unticked** earlier stays unticked
  until you tick it.
- What a token can do at any moment is the connection's permissions narrowed by the allowlist, the app's own scopes
  (static clients) and your **current** role. Taking `items.write` off `mcp.oauth.scopes` or demoting the user
  takes effect on the next call, and the token response shows the narrowed list.
- Lifetimes: access tokens 1 hour, refresh tokens 30 days when unused (each use issues a new one; using an old one
  again disconnects the app), a connection at most 90 days. All three are configurable.

### Static clients

For an app you trust, or one that cannot register itself, an administrator adds a client in **Settings → OAuth
clients** or with the CLI. Creating, rotating and deleting need a recent sign-in.

```shell
orbit admin oauth-client create --name "My assistant" --redirect-uri https://app.example.com/callback --scopes items.read,items.write
orbit admin oauth-client create --name "Server app" --redirect-uri https://app.example.com/callback --confidential
orbit admin oauth-client list
orbit admin oauth-client rotate-secret --id ocl_…
orbit admin oauth-client delete --id ocl_…
```

![Settings, OAuth clients: two static clients, one public and one with a secret, with Rotate secret and Delete, and the list of apps that registered themselves](../../site/public/screenshots/oauth-clients.png "OAuth clients: static clients and the apps that registered themselves")

- A **public** client proves itself with PKCE only. A **confidential** one also has a secret (`orb_cs_…`) that Orbit
  generates and shows **once**, on create and on rotate, with a copy button in the web UI; Orbit keeps only a hash and
  the last four characters. A lost secret is rotated, not recovered. Which kind a client is cannot be changed later.
- Omitting `--scopes` (or `scopes` in the API) stores a **snapshot** of `mcp.oauth.scopes` as it is when the client
  is created. Permissions added to the allowlist later are not picked up: update the client to add them.
- Changing redirect URIs or scopes drops the client's pending authorization requests, so the app starts over under
  the new rules. Narrowing scopes applies to existing connections at their next call.
- The same operations are in the API (`/api/v1/oauth/clients`); they are browser-session and CLI operations, not
  MCP tools. The **Terraform provider does not manage OAuth clients yet** (see [terraform.md](terraform.md)).
- **Registered by apps** on the same page lists dynamic and metadata document clients, with **Delete** and
  **Delete unused**, which removes those nobody has connected.

## The tools made for assistants

The generated tools mirror the API (`create_item`, `update_item`, `list_views`, …). Four operations have names and
shapes chosen for an assistant's most common actions. They are ordinary API operations too.

### `capture`

Saves free text. The first line becomes the title and the rest Markdown notes. Tokens are extracted and removed
from the title: `key=value` (or `key="two words"`) sets a label, `#tag` adds a tag, `@handle` mentions a person.
URLs stay in the text. The grammar is in [composer.md](composer.md#tokens) and
[`contracts/parse.md`](../contracts/parse.md).

```json
{ "body": { "text": "Fix leaky faucet #plumbing urgency=high @partner\nThe cold tap drips when fully closed." } }
```

`capture` does not read dates from the text. To set a time, use `create_item` with `due_at`, `start_at` or `end_at`
as RFC 3339 strings, or call `update_item` afterwards. `parse_text` shows how a text would be read without saving it.

### `find_items`

Searches the items the token's owner can see. All arguments are optional and combine:

| Argument | Meaning |
|---|---|
| `filter` | A filter expression ([filters.md](filters.md)), for example `status != "done" && labels.project == "home"`. |
| `q` | Full-text search over title and notes. Every word must match, as a prefix. |
| `view` | A view id or slug: `inbox`, `today`, `upcoming`, `anytime` or a custom view. Applies its filter and sort. |
| `near` | `lat,lng,radius_m`: only items with a place within the radius (1 to 100000 m), nearest first. |
| `sort` | `field:asc` or `field:desc`. Fields: `created_at`, `updated_at`, `due_at`, `start_at`, `title`, `sort_key`, `labels.<key>`, `distance` (with `near`), `relevance` (with `q`). |
| `limit`, `cursor` | Page size (default 50, at most 500) and the `next_cursor` of the previous page. |

### `attach`

Stores a file and attaches it to an item.

```json
{ "body": { "item_id": "itm_01…", "filename": "receipt.jpg", "content_base64": "…" } }
```

```json
{ "body": { "item_id": "itm_01…", "url": "https://example.com/manual.pdf" } }
```

- Up to 25 MiB (less when `storage.max_upload_bytes` is lower). The type is sniffed from the content. Images get a
  thumbnail.
- `url` is fetched by Orbit from public addresses only. Private, loopback, link-local and cloud metadata addresses
  are refused with 422.
- Without `item_id` the upload waits to be linked: pass its id in `attachment_ids` on `capture` or `create_item`.
  An upload that is never linked is deleted after 24 hours.
- For a file larger than a few KB, or one on the user's disk, use `create_upload` instead: its bytes never pass through a tool call.

### `create_upload`

Creates a single-use upload link for one file. The file's bytes never go through a tool call: the assistant sends them
from a shell with the `curl` command that comes back. Use it for any file larger than a few KB, and for a file on the
user's disk.

```json
{ "body": { "item_id": "itm_01…", "filename": "receipt.jpg", "size": 612344 } }
```

| Field in `body` | Meaning |
|---|---|
| `item_id` | Required. The item to attach the file to. It must be visible to the token's owner. |
| `filename` | The name to show. Without it the name comes from the upload URL, or is `attachment`. |
| `content_type` | The declared type. The server sniffs the content; this only tells audio from video in shared containers. |
| `size` | The exact size in bytes. An upload of any other size is refused, and nothing is stored. Omit it to accept any size up to the limit. |

The reply (201) is the link:

```json
{
  "upload_id": "upl_01…",
  "item_id": "itm_01…",
  "url": "https://orbit.example.com/api/v1/uploads/orb_up_…",
  "method": "PUT",
  "expires_at": "2026-12-20T14:15:00Z",
  "max_bytes": 612344,
  "curl": "curl --fail-with-body --upload-file 'receipt.jpg' 'https://orbit.example.com/api/v1/uploads/orb_up_…'"
}
```

- `url` is on the server's `http.public_url`. Its token is the only credential the upload needs, so treat the URL as a
  secret until it is used.
- `max_bytes` is `size` when one was given, else `storage.max_upload_bytes`.
- `expires_at` is 15 minutes after creation.

**Sending the file.** Run the `curl` command from the directory of the file. When `filename` was given, the command
names the local file that way, so change the path if the file is elsewhere. When it was not, the command sends `./FILE`
to `url/`, and curl adds the file's own name to the URL. You can also send the raw bytes yourself: `PUT` (or `POST`)
them to `url`, or to `url/<file name>`. The `Content-Type` header is used only when the link has no `content_type`.
An `Authorization` header is ignored.

On success the reply (201) is the stored attachment: its `id`, `filename`, `mime_type` (sniffed from the content),
`size_bytes` and `thumb_url` (null when there is no thumbnail). A refused upload returns the API's error (a problem document) as JSON;
with the `curl` command, curl prints it and exits non-zero.

- **One request.** The first request that presents the link uses it up, whatever the outcome. A refused upload cannot
  be retried with the same link: create a new one.
- **Same limits as browser uploads.** `storage.max_upload_bytes` (100 MiB by default), the type is sniffed from the
  content, and images get a thumbnail. Declaring `size` makes the limit exact.
- **Acts as its creator.** The upload uses the token, app connection or session that created the link, with its
  permissions at the time of the upload: it must still hold `items.write` and still see the item. Revoking that token or
  app connection, or disabling its user, makes the link unusable.
- **Audit.** `upload_link.create` is recorded when the link is made. The upload is recorded as `attachment.upload`
  with the `upload_id`.

| Status and code | When | Meaning |
|---|---|---|
| 404 `not_found` | create, upload | `item_id` is not an item you can see, or it was deleted or trashed after the link was made. |
| 413 `too_large` | create, upload | `size` is above the upload limit; or, without `size`, the file is larger than the limit. Nothing is stored. |
| 404 `upload_link_not_found` | upload | There is no link at this address. Check that the URL was copied in full. |
| 410 `upload_link_used` | upload | The link was already used by an earlier request. |
| 410 `upload_link_expired` | upload | More than 15 minutes have passed since the link was created. |
| 422 `size_mismatch` | upload | The file is not the declared `size`, shorter or longer. |
| 422 `wrong_item` | upload | An `item_id` query parameter names an item other than the link's. |
| 422 `validation_failed` | upload | The file is empty (field `body`). |
| 403 `upload_link_revoked` | upload | The token, app connection or session that created the link is no longer valid, or its user is disabled. |
| 403 `forbidden` | upload | The creator no longer has `items.write`. |

Creation errors are tool errors. The upload errors come back from the `curl` request, not from an MCP call. Every
refusal after the link is used (the size, item, credential and permission checks) also uses the link up.

## Arguments and results

- Path and query parameters are top-level arguments (`id`, `filter`, `view`, …). The request body goes in `body`.
- Updates accept `if_match`: the item's ETag from a previous read, as `r1` or `"r1"` (both are accepted; revisions
  start at 1, so `r0` is rejected). Without it the update overwrites concurrent changes (`*`). Send it when the user
  may be editing the same item.
- Results are the API's JSON, as `structuredContent` and as text.
- Errors are tool errors: `{ "error": { "code", "message", "status", "details", "request_id" } }`. For example an
  invalid filter is `invalid_filter` with `details.position`.
- Calls are limited to 120 per minute per token (bursts of 60). Over the limit a call returns `rate_limited` with
  the time to wait.

### Idempotency key

`capture` and `create_item` accept `idempotency_key`: 1 to 255 printable ASCII characters that you choose. Use one
whenever a call may be retried, so a timeout does not create the item twice.

```json
{ "idempotency_key": "chat-7f3a-msg-12", "body": { "text": "Book dentist #health" } }
```

- The same key with the same request, from the same token, within 24 hours returns the item that the first call
  created. Nothing is written again.
- The same key with a different request is a `409 idempotency_key_reused` error.
- A key whose item was deleted (or is in the trash) is also 409. Keys can be reused after 24 hours.

## Resources

| URI | Contents |
|---|---|
| `orbit://label-keys` | Every label key with its display name, type, defined values and the values in use with counts. |
| `orbit://views` | The built-in and custom views with their filters and item counts. |
| `orbit://view-folders` | The user's folders of views, flat and in tree order, with depth and view counts. |
| `orbit://people` | Everyone who can be mentioned: users and webhook personas. |
| `orbit://summary` | Version, timezone and which integrations are enabled. No secrets. |

Read `orbit://label-keys` before labelling. It lets the assistant reuse `urgency=high` instead of inventing
`priority=urgent`. The server's instructions tell the assistant to do this.

## What an assistant's items look like

- `source` is `mcp` (over HTTP and over the stdio bridge) and the audit log records `via: mcp` with the token id.
- New items are **untriaged**: they land in the Inbox for you to review. `triage_item` moves one out.
- The open view in your browser updates without a refresh.
- Mentioning a person shares the item with them and notifies them. Mentioning a webhook persona sends the item to
  its URL ([webhooks.md](webhooks.md)).

## Location: the assistant asks, Orbit answers

Orbit does no geofencing and never tracks a device. Items can carry a `place` (`name`, `address`, `lat`, `lng`).
An assistant that knows where you are calls `find_items` with `near` and decides what to tell you.

Save an item with a place (`create_item`):

```json
{ "body": { "title": "Return library books", "labels": { "project": "errands" },
            "place": { "name": "Central Library", "lat": 54.6872, "lng": 25.2797 } } }
```

Later, from a location-aware assistant (a phone assistant, a car, a shortcut that passes coordinates):

```json
{ "near": "54.6869,25.2801,500", "filter": "status != \"done\" && status != \"archived\"" }
```

The result is the open items within 500 m, nearest first. The same query over the API is
`GET /api/v1/items?near=54.6869,25.2801,500`. How often to ask, and when to interrupt you, is the assistant's
decision. A reminder at a time is Orbit's job; a reminder at a place is the assistant's.

## What is not available over MCP

The browser-only operations below also include the OAuth ones: consent, connected apps and client management.

These operations exist in the API but are not tools, on purpose:

| Operation | Reason |
|---|---|
| Subscribing a browser to web push | A subscription receives the user's notifications. Browser session only. |
| Creating a Telegram link code | The code links a chat that then acts as the user. Browser session with a recent sign-in only. |
| Rotating a webhook persona's secret | A secret must not enter an assistant's context. `create_person` over MCP returns the persona without its secret and a `secret_notice`. |
| Sign-in, user and token management, raw browser uploads (`POST /attachments`), the live change stream | Browser-only operations. |

## Example prompts

- "Save this to Orbit: call the plumber about the kitchen tap, urgency high, project home."
- "What is in my Orbit inbox? Triage the ones that are clearly groceries into the grocery list."
- "What is due today and what is overdue?" (uses `view=today`)
- "Add milk, eggs and oat flakes to my groceries with the right aisle." (reads `orbit://label-keys` for the aisle
  values first)
- "Find my notes about the Tokyo trip and attach this booking confirmation to the hotel item."
- "Remind me about the passport renewal 3 days before it is due." (`create_reminder` with `offset: "-3d"`)
- "I am at 54.6869, 25.2801. Is there anything on my list I can do within 500 metres?"
- "Put the dentist appointment on my calendar." (`promote_item`; needs a connected calendar account)
- "Mark the electricity bill as paid." (`complete_item`)

## Checking what an assistant did

The **MCP** screen in the web UI lists connected tokens and recent activity. The same data is in the audit log:
`GET /api/v1/audit?via=mcp` (permission `audit.read`). State-changing calls are recorded; reads are not.
An upload through a link from `create_upload` is audited twice: `upload_link.create` when the link is made, and
`attachment.upload` with the `upload_id` when the file arrives, acting as the link's creator.
The metric `orbit_mcp_tool_calls_total{tool,outcome}` counts calls on the management listener. Each tool call also
runs as a request inside Orbit, so it shows in the access log and in `orbit_http_requests_total{route,method,code}`
([metrics](install.md#metrics)).
