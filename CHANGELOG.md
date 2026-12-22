# Changelog

All notable changes to Orbit are recorded here. The format follows [Keep a Changelog](https://keepachangelog.com/),
and versions follow [Semantic Versioning](https://semver.org/). Release notes for tagged versions are also
generated from Conventional Commits by the release workflow.

## Unreleased

Stage A of moving Orbit onto [go-x](https://github.com/aurimasniekis/go-x) modules: clock, ids, retry delays, rate
limits, web UI serving, the command line, password hashing, TOTP, logging and redaction. Stage A2 builds the outbound
(SSRF) policy on go-x netpolicy. Stage B moves the database onto go-x sqlitedb and sqlmigrate, the background jobs onto
go-x jobs, and upgrades the SQLite driver to modernc.org/sqlite 1.64. Stage C moves the HTTP middleware, the
listeners, the health endpoints and the metrics onto go-x httpmw, httpserver, health and metrics. Stage E seals stored
secrets with go-x keyring. Stage D moves the API errors onto go-x apperr and humakit, and the MCP server onto go-x
mcpserver: **the format of API errors changes** (below). Stage F moves the event outbox and the change feed behind live
updates onto go-x outbox and changefeed. Stored passwords, authenticator secrets and recovery codes keep working.

**The first start converts the migrations table** and, by default, writes a `.pre-<version>.bak` copy first. Going back
to 0.4 or older after that is not supported: restore a backup made before the upgrade
(see the upgrade guide).

**The first start also seals stored secrets again**, after the backup copy, and seals authenticator (TOTP) secrets,
which were stored in the clear. It then rewrites the database file (`VACUUM`) so that old secrets do not stay in its free
space; this needs free disk space of up to twice the size of the database. If it fails, Orbit starts, warns and tries
again at the next start. Start with the same `secrets.key`, `secrets.key_file` or `orbit.secret-key` as before.
Backup copies made before the upgrade still hold authenticator secrets in the clear: delete the `.pre-*.bak` files once
the new version works.

### Breaking for API clients

- **Error bodies.** Every error under `/api/v1` is an RFC 9457 problem document with `Content-Type:
  application/problem+json`. Codes, statuses and messages are the same; they moved:

  | Before | Now |
  |---|---|
  | `error.code` | `code` |
  | `error.message` | `detail` |
  | `error.request_id` | `request_id` |
  | `error.details.fields` | `errors`, entries of `field` and `message` |
  | `error.details.position`, `.expressions`, `.current_etag`, `.retry_after_seconds` | the same names at the top level |

  `location` is gone from the field entries; where it was the only name (`header.If-Match`, `header.Idempotency-Key`,
  `query.folder`), it is now in `field`. Update the Terraform provider to a version that reads this format, and
  any script that reads `error`. The OAuth endpoints are unchanged. In the OpenAPI document, `ProblemError` replaces
  `Error` and `ErrorInfo`.
- **MCP tool errors** keep their shape, codes and messages, with two changes: field entries lost `location` (as above),
  and a rate-limited call has new wording and a `retry_after` member (seconds).
- **`orbit mcp stdio` from 0.4.1 and older** loses the reason for every tool error against this server: update `orbit`
  on every machine that runs the bridge.
- **Open web UI tabs** loaded before the upgrade show "Request failed (HTTP …)" instead of the reason until they are
  reloaded. Changes queued offline before the upgrade are sent as usual.
- **MCP over HTTP** refuses JSON-RPC batches (400).

### Breaking for monitoring

- **Metric labels.** `orbit_http_requests_total` has `code="2xx"` (the status class) instead of `status="200"`.
  `orbit_jobs_total` has `result` instead of `outcome`, and its value `cancelled` is now `canceled`. Edit dashboards and
  alerts that use them. A job that fails on a deadline now counts as `result="timeout"` (before:
  `outcome="error"`), so an alert on failed jobs has to match `timeout` as well as `error`.
- **`/readyz` body.** `checks` is a list of `{name, status, required, code, duration_ms}` instead of an object, and
  `checked_at` is new. `status` is `ready`, `degraded`, `failed`, `starting` or `stopping` (`not_ready` is now
  `failed`, `shutting_down` is now `stopping`, and a failing optional check now makes it `degraded`). Status codes are
  unchanged.
- **Access log.** `path` (the requested path) replaces `route`, with the route pattern in `pattern`; `duration_ms` has
  a fraction; a request that panicked is logged too, with `status` 0 and `panicked`. Paths can hold record ids and
  label keys; upload tokens and connection request ids are redacted, and a request that matched no route or only a
  catch-all one (web UI files among them) is logged with `path` `[REDACTED]`.

### Changes to check

- **Live updates** (`GET /api/v1/watch`) have a new format, asked for with `?live=1` or `?after=<seq>`: `type` instead of
  `kind`, `at` in Unix milliseconds, `scope`, and the events `position`, `gap` and `end`. Without these parameters the
  stream keeps the 0.4 format, so tabs open during the upgrade go on updating; a later version removes that.
- An open live stream follows a changed role at once: a user who loses `automations.manage` is no longer told about
  webhook deliveries, and one who gains it is. Before, the role at the start of the stream counted.
- The tables `event_outbox` and `changes` have new columns, which matters only if you read the database yourself. Waiting
  and failed events keep their ids and order.
- Log messages about events that could not be published now come from go-x: `outbox: publish failed, will retry` and
  `outbox: message dead-lettered` replace `events.publish_failed` and `events.publish_gave_up`, with `id` instead of
  `event_id`. A publish that shutdown interrupts no longer counts as a failed attempt.
- A 429 answer also has a `Retry-After` header, and a 405 answer under `/api/v1` has an error body and `Allow`.
- MCP: tools carry the `idempotentHint` and `openWorldHint` annotations and `mcpserver/class` and `mcpserver/permission`
  in `_meta`. An answer over 8 MiB is a `too_large` tool error. A failed resource read gives the status only.
  `orbit mcp` no longer follows redirects: give it the server's final address.

- Behind a trusted proxy, a malformed `X-Forwarded-For` entry now gives the last valid hop (before: the proxy that
  connected), an entry may carry a port, and when every hop is trusted the left-most one is the client. Rate limits and
  the audit log use this address. Never list a range that clients can connect from in `http.trusted_proxies`
  (above all `0.0.0.0/0` or `::/0`): such a client chooses its own address and can avoid the sign-in limits. Orbit
  warns at start about a `/0` range.
- A client's `X-Request-ID` of 1 to 64 characters is kept (before: 8 to 64).
- Responses also send `Cross-Origin-Resource-Policy: same-origin`, and `Permissions-Policy` also denies `payment`
  and `usb`.
- A panic after a response has started drops the connection instead of appending an error body (an MCP tool call
  gets an `internal` error). At shutdown,
  requests still running after `http.shutdown_timeout` are canceled and their connections closed.
- `/healthz` and `/readyz` answers are sent with `Cache-Control: no-store`; `/readyz` reuses a result for one second.
- Orbit does not start when the secrets key is missing or not the one the stored secrets were sealed with. Before, it
  could start and fail later. The security guide says what to do when the key is lost.
- `auth.password_min_bytes` now counts **characters, not bytes** (the key keeps its name). A short password with
  non-ASCII letters that met the old minimum keeps working, but is refused the next time it is set.
- A new password must be valid UTF-8 without unassigned code points, and a password that is not valid UTF-8 no longer
  signs in; reset it with `orbit admin set-password`.
- `orbit healthcheck` prints `ok` instead of `ready`, accepts any 2xx answer and takes `-timeout`.
- Web UI files that are neither content-hashed nor the shell, service worker or manifest are cached for one hour.
  Requests for dot files are answered 404.
- Logs and audit details redact more: fields named like `dsn`, JSON Web Tokens, passwords in URLs and
  `Authorization` or `Cookie` header lines. Some keys keep their prefix (`glpat-[REDACTED]`).
- When a rate limit already tracks 100,000 keys, new keys share one budget instead of pushing out older ones.
- `webhooks.allowed_cidrs` and `calendar.allowed_cidrs` no longer open multicast, `0.0.0.0/8` or `240.0.0.0/4`
  addresses, even when a listed range contains them.
- Teredo and IPv6 addresses outside `2000::/3` are refused by default, apart from NAT64 (`64:ff9b::/96`) of a public
  IPv4 address.
- Webhook delivery errors give one generic reason for a blocked address.
- Responses to requests to user-supplied addresses may have at most 64 KiB of headers.
- More cloud metadata addresses (`fd20:ce::254`, `fd00:42::42`, `fd00:c1::a9fe:a9fe`) stay blocked even when a listed
  range contains them. The AWS IPv6 metadata block grew from `fd00:ec2::254` to `fd00:ec2::/32`, and that whole block
  stays blocked too.
- Special-purpose ranges inside `2000::/3` (`3fff::/20`, `2001:2::/48`, ORCHID `2001:10::/28` and `2001:20::/28`) and
  `192.88.99.0/24` are refused by default.
- Applied migrations are recorded with a checksum; a migration file that changed after it was applied is refused at
  start. The old table is kept as `schema_migrations_v0`.
- `database.path` may not contain `?`, `#` or `%`, or start with `:` or `file:`. Orbit 0.4 and older read the path as
  a URI: they cut it at `?` or `#` and decoded `%xx`, so with `data/a#b.db` the data is in `data/a`, and with
  `data/a%20b.db` in `data/a b.db`. With Orbit stopped, move that file (and its `-wal` and `-shm` files) to a name
  without these characters before you start the new version.
- A write that finds the database busy, also at commit, is tried again (up to three attempts) instead of failing at once.
- A background job that panics is logged (`job.panicked`) and counted as an error, and runs again at its next
  interval, instead of stopping Orbit.
- Local-use NAT64 addresses (`64:ff9b:1::/48`) are read in every RFC 6052 layout and open only when
  `allowed_cidrs` IPv4 ranges hold every reading; a listed IPv6 range such as `::/0` no longer opens them.

### Fixes

- Before an upgrade, `serve` and `migrate` now check on Linux and macOS whether another process has the database open,
  such as a running server of 0.4.1 or older, which takes no lock. `serve` waits up to 30 seconds and then refuses;
  `migrate` refuses at once. Windows has no such check: stop the old server yourself.
- `orbit admin` says that a file which is not an Orbit database is not one, instead of that it needs an upgrade, and
  names `orbit migrate` when it cannot read a database.
- `orbit admin` no longer upgrades an existing database: with migrations pending, or secrets of 0.4 and older not yet
  sealed, it refuses and changes nothing, so a command from a newer version cannot break a server that still runs. It
  leaves re-sealing and the `VACUUM` to `serve` and `migrate`. Orbit 0.4.1 and older hold no database lock: stop them
  yourself before you run `serve` or `migrate`.
- `orbit restore` no longer replaces the database under a running server that happens to be idle. `serve` and
  `demo` now hold a lock on `<database.path>.lock`, and `restore` and `migrate` refuse while it is held. A second
  server on the same database refuses to start.
- `orbit restore` over a corrupt current database no longer fails with "is in use". The damaged file is kept
  (`.replaced-*`) and the backup is installed. On Windows, stop the server first: there a damaged database that a
  server still has open is not detected.
- `orbit restore` keeps a `-wal` or `-shm` file left without its database, instead of applying the old `-wal` to
  the restored one, and checking whether the database is in use no longer deletes a `-wal`.
- `orbit restore` no longer reports attachment files or a secret key as moved when the rename failed.
- Offline cache: a quick reload after a change no longer keeps showing the old list (for example, an item restored
  from the Trash missing from Anytime). Restored lists show at once and are fetched again.
- Offline cache: a list whose refetch failed (the server cannot be reached) stays in the stored copy with its last
  loaded data, so it is still there after a reload.

## 0.4.1 - 2026-12-20

### Features

- An item's place is a link to Google Maps in the web UI (cards, table cells and the item sheet): coordinates when
  the place has them, else the address, else the name. It opens in a new tab.
- Assistants can attach a file too large for a tool call, or one on the user's disk: the `create_upload` MCP tool
  (`POST /api/v1/attachments/upload-links`) returns a single-use URL and a `curl` command that sends the file there.
  The link lasts 15 minutes and takes one request.

## 0.4.0 - 2026-12-14

### Features

- Icon style: views, folders, label keys and people's avatars store how their icon is drawn, as `icon_style`:
  a colour (a palette token such as `urgent`, or a custom `#rrggbb`), a rotation of 0, 90, 180 or 270 degrees and a
  horizontal or vertical flip. The API, MCP tools and OpenAPI document carry it; an update without `icon_style` keeps
  the current one. Styled icons are drawn so everywhere in the web UI (sidebar, palette, pages, cards, labels,
  avatars); token colours follow the theme. The icon pickers (small and full, for views, folders, label keys and
  people) have a Style row: palette colour swatches or a custom `#rrggbb` (colour chooser and text field, with a
  low-contrast warning that does not block), rotation, flips and Reset style, with a live preview.
- Icons: both icon pickers open on your recent icons (any set) instead of Orbit's built-in set, and typing searches
  every Iconify icon, built-in matches first. The full browser starts on Recent with "Search all icons"; Orbit stays
  as one set in the sidebar. Offline, the pickers fall back to recent and built-in icons.

### Fixes

- Sidebar: **New view** and **New folder** moved from rows under the views into a **+** menu beside the **Views**
  title.
- Views: the Edit view panel closes when you navigate to another view or page. With unsaved edits it asks first
  (**Keep editing** or **Discard**), also on **Discard**, **Close** and Escape; a clean draft closes silently.
- Views: a second Back while that question is open keeps the draft and the one dialog instead of dropping it.
- Confirm dialogs start with focus on the cancel button, so Enter no longer confirms a destructive action.
- Sidebar: the **+** beside **Views** is a 44 px target on touch screens.

## 0.3.1 - 2026-12-14

### Features

- Folders: a folder page opens on **All items**, every item matching any view in the folder or below, each once. The
  list of subfolders and views moved to a second tab, **Views** (`?tab=views`, formerly **Contents**).

## 0.3.0 - 2026-12-14

### Features

- Icons: views, folders, label keys and avatars can use any Iconify icon (`tabler:plane`, `simple-icons:github`),
  chosen in a new icon browser with sets, categories, search and recent icons. Built-in icon names keep working
  unchanged. Icons beyond the built-in set are loaded by the browser from the public Iconify API; the content security
  policy allows `api.iconify.design` and `api2.iconify.design` for connections only.

## 0.2.2 - 2026-12-11

### Security

- Built with Go 1.27.5, which fixes several standard library vulnerabilities.

## 0.2.1 - 2026-12-10

### Fixes

- Sidebar: the drag handles of views inside a folder sit on their own row, indented with the folder, instead of at
  the sidebar's left edge.

## 0.2.0 - 2026-12-09

### OAuth for MCP apps

- Apps such as ChatGPT can connect to the MCP endpoint with OAuth 2.1 (authorization code with PKCE, protected
  resource and authorization server metadata, token refresh with rotation and revocation). Off by default
  (`mcp.oauth.enabled`); API tokens work as before. Access tokens are accepted on the MCP endpoint only.
- Clients: dynamic registration, client ID metadata documents and static clients added by an administrator
  (`orbit admin oauth-client`, **Settings → OAuth clients**), with a secret shown once for confidential ones.
- A consent page at `/connect`. What you granted an app before is remembered, as are permissions you declined.
  **Settings → Connected apps** lists connections and disconnects them; the MCP screen shows the OAuth status.
- Permissions that can never be granted to an app: `users.manage`, `tokens.manage`, `audit.read`, `settings.write`.
- Hardening: unconnected clients are capped and the oldest are evicted, metadata document clients are capped per
  host, failed client authentications are limited per client, the binding cookie is cleared after a decision and
  percent-encoded paths and dot segments are refused.
- A new migration adds `oauth_consents.declined`.

### Trash

- Deleting an item moves it to its owner's trash instead of deleting it. A trashed item is hidden from every list,
  search, view, count, feed and MCP tool, its reminders and notifications stop, its calendar event is removed, and
  people it was shared with lose access until it is restored.
- New operations (and MCP tools): `list-trash`, `restore-item`, `delete-forever` and `empty-trash`. The owner
  sees and acts on their trash; whoever deleted a household item also sees it and can restore it, so Undo works for
  everyone, but only the owner deletes it for good. Restoring puts the item back as it was; reminders whose time
  passed in the trash do not fire late.
- The web UI has a Trash screen (sidebar, and More on a phone) with Restore, Delete forever and Empty trash, a
  **Moved to trash** toast with Undo after a delete, and a banner with Restore on a trashed item. Deleting no longer
  waits for the Undo window; the item is in the trash at once and Undo restores it.
- Pending webhook deliveries for a trashed item are marked dead when the worker claims them, like notifications.
- Items are deleted for good, with their attachments, `trash.retention` (default 30 days) after they were trashed.
- New events `item.trashed` and `item.restored`. Items carry `trashed_at`, `trashed_by` and `purge_at`.
- **Behaviour change:** `item.deleted` used to be emitted when an item was deleted. It now means the item was deleted
  for good (delete-forever, empty-trash or the purge). Deleting an item emits `item.trashed` instead, so a webhook,
  Pulse rule or script that reacts to `item.deleted` must also listen for `item.trashed` to see deletions as before.

### Views

- **View folders.** File views into nested folders (up to four levels, 200 per person) with icons and a
  description, in the sidebar, on the phone Views tab and on a folder page (`/folders/<id>`). Move things with
  **Move to…**, reorder siblings by dragging, and file a view from the Edit view drawer. Over the API and as MCP
  tools: `list_view_folders`, `get_view_folder`, `create_view_folder`, `update_view_folder`,
  `delete_view_folder`, `arrange_views`, plus `folder_id` on views and the `orbit://view-folders` resource.
- **Share a folder.** A folder's `shared_with` shares every view and folder in it, read-only, now and later;
  moving a view or folder in or out shares or unshares it. A share, unshare or move records one change for the
  folder only, so the web app refetches the folders, views and All items when it sees a `view_folder` change.
- **All items.** A folder page has an All items tab, and `find_items` takes `folder`: the items matching any view
  in the folder or below, each once, with each filter read as the viewer (`me()` is the viewer).
- **Delete with views.** Deleting a folder moves its contents up by default. `delete_views=true` (the dialog's
  "Also delete the N views inside") deletes the folder, its subfolders and your views in them; views shared with
  you are only moved.
- `order_views` skips views inside a folder shared with you without an error; `arrange_views` refuses them with 422.
- Not yet: dragging a row into another folder (use Move to…), editor roles on shared folders, and the Terraform
  provider's folder resource.

### Upgrade notes

- Production databases upgrading from v0.1.0 apply the new migrations in order and need nothing else.
- **Development databases** created from the `work` branch before 2026-12-09 hold an earlier, since replaced folders
  migration under its old stamp and must be recreated (`orbit demo` data directories can simply be deleted).

### Fixes

- `if_match` and `If-Match` accept an unquoted revision (`r1`) and reject `r0`.
- OIDC sign-in returns to the page that asked for it.
- Installed iOS 26/27 web app: no blurred band over the top of the screen, and the app fills the screen from launch
  instead of only after opening another screen. Remove Orbit from the Home Screen and add it again to pick up the
  new status bar style. Open any page with `?debug=viewport` to show the viewport sizes if it still looks wrong.
- An image that makes the thumbnail decoder panic is stored without a thumbnail instead of failing the upload.
- Dependency updates.

## 0.1.0 - 2026-12-09

The first version. Everything below is new.

### Capture

- Items with a title, Markdown notes, status (`open`, `in_progress`, `done`, `archived`), labels, tags, mentions,
  due / start / end times, an all-day flag, a place and a visibility (`private` or `household`).
- A composer with inline tokens (`key=value`, `#tag`, `@mention`, URLs), natural-language dates, chips,
  suggestions, paste and drop uploads and a saved draft.
- A capture grammar shared by the browser and the server, held together by one set of test vectors.
- Attachments: images with thumbnails, audio with duration and waveform, PDFs and other files, with range requests
  and safe content headers.
- Link previews for URLs in items, cached and rate limited (API and MCP; not shown in the web UI yet).
- Full-text search with relevance ranking, a search page and item results in the command palette.
- An Inbox for untriaged items from assistants, Pulse, Telegram and the API.

### Views

- Built-in Inbox, Today, Upcoming and Anytime views with per-user presentation.
- Custom views with a filter, layout, grouping, sort, visible fields, options, sharing and ordering.
- A filter language (expr-lang syntax compiled to SQL) with a builder and an expression editor.
- Seven layouts: list, board, table, gallery, timeline, aisle and grid.
- Label keys as custom fields (text, enum, number, date, duration) with ordered, coloured values.
- Quick filter chips and five view templates.
- Live updates over server-sent events.

### Assistants

- An MCP server over streamable HTTP and stdio, with tools generated from the API operations.
- The `capture`, `find_items` and `attach` tools, and four read-only resources.
- Location queries (`near`) for assistant-driven location reminders.
- Idempotency keys on item creation.
- An MCP screen with connection snippets, tokens and recent activity.

### Reminders and notifications

- Reminders at an absolute time or an offset from the due or start time, with snooze.
- A notification outbox with retries, per-user channel preferences and a delivery list.
- Web push with actions and a badge count.
- A Telegram bot: chat linking by one-time code, notifications with buttons, capture by message with attachments,
  polling and webhook modes.
- An installable PWA with an offline write queue and a persisted cache.

### Automations

- Pulse: an outbox publisher for Orbit's events, and inbound rules with sandboxed expressions, durable consumers,
  an event log, a dry run and a status view.
- People and webhook personas: mentions share and notify; mentioning a persona sends the item as HMAC-signed JSON
  with retries, a delivery log, redelivery, test sends and secret rotation.
- A Terraform provider (separate repository) for label keys, views, personas, API tokens and Pulse rules.

### Calendar

- One-way promotion of items to events in CalDAV calendars and Google Calendar, kept in step with the item.

### Administration and security

- Username and password sign-in with Argon2id, TOTP with recovery codes, optional OIDC with a break-glass flag.
- Server-side sessions, CSRF protection, re-authentication for sensitive actions and sign-in rate limits.
- Roles `admin` and `member`, API tokens with grants and root tokens.
- An audit log of every state change, with the channel it came through.
- An outbound network policy for every user-supplied address, with allow-lists for private webhook and CalDAV
  hosts.
- Secrets sealed at rest with AES-256-GCM.
- Configuration from YAML, `.env`, environment and flags, with generated examples; secrets from the environment or
  files only.
- Prometheus metrics and health checks on a separate management listener.
- Online backup and restore of the database, the secret key and the attachment files.
- An offline demo command with sample data.
- A distroless, non-root container image.

### Known limits

See "Known limits" in the [README](README.md#known-limits).
