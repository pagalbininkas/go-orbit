# Calendar promotion

An item can be promoted to an event in a calendar: a CalDAV calendar (iCloud, Fastmail, Nextcloud, Radicale, …) or
Google Calendar. Sync is **one way**: Orbit writes the event and keeps it up to date. Edits made in the calendar are
overwritten by the next change to the item, and nothing is read back. Conventions are those of `core-api.md`:
- paths are under `/api/v1`;
- times are RFC 3339 UTC;
- updates take `If-Match: "r<revision>"` (or `*`);
- errors are problem documents ("Errors" there).

Setting up accounts is described in `../guides/calendar.md`.

## Calendar account

```json
{ "id": "cal_01…",
  "provider": "caldav",                      // caldav | google
  "display_name": "caldav.fastmail.com",     // CalDAV default: the server's host; Google: "Google (<email>)"
  "server_url": "https://caldav.fastmail.com", // CalDAV only, as entered
  "username": "ann@fastmail.com",            // Google: the account's e-mail address
  "default_calendar_id": "/dav/calendars/user/ann@fastmail.com/Default/",
  "default_calendar_name": "Personal",
  "calendars": [ { "id": "/dav/calendars/user/…/Default/", "name": "Personal", "primary": false } ],
  "status": "active",                        // active | needs_reauth
  "last_error": "…",                         // omitted when empty; sanitised
  "last_checked_at": "…",                    // when the calendars were last read
  "links": 3,                                // items promoted into this account
  "created_at": "…", "updated_at": "…", "revision": 2 }
```

- **Accounts are personal.** Each belongs to the user who connected it. Other users, admins included, get 404 for
  it, and they cannot promote items into it.
- **Calendars** lists the account's writable event calendars as of the last check. CalDAV task lists (VTODO-only
  collections) and read-only calendars are left out. On Google only calendars the account can write to are listed.
  A calendar id is the collection path on a CalDAV server and the calendar id on Google; the primary Google
  calendar's id is the account's e-mail address.
- **Secrets.** The CalDAV password and the Google refresh token are sealed with the instance secret key and stored
  only in `calendar_accounts.credentials_enc`. Access tokens are held in memory only. These secrets and
  `calendar.google.client_secret` never appear in any of these:
  - responses
  - MCP results
  - audit details
  - events or logs
  - error messages
- **Status.** `needs_reauth` means the provider refused the credentials:
  - CalDAV: HTTP 401.
  - Google: the token endpoint refused the refresh token (`invalid_grant`, or a 400/401 answer), or the API
    answered 401 even after a fresh access token.

  From then on nothing is sent to the provider for this account. Queued writes stay queued, and promote-item into
  the account is 409. Updating the password (CalDAV) or reconnecting (Google) makes the account `active` and
  re-queues its pending writes immediately. `test-calendar-account` with good credentials does the same.

## Item `calendar` field

Every item carries `calendar`. It is `null` when the item is not on a calendar, and otherwise:

```json
"calendar": { "account_id": "cal_01…", "provider": "caldav", "calendar_id": "/dav/calendars/ann/personal/",
              "calendar_name": "Personal",
              "state": "synced",                       // pending | synced | error | deleting
              "html_url": "https://calendar.google.com/…", // Google only; omitted otherwise
              "last_synced_at": "…",                   // null until the first successful write
              "error": "…" }                           // omitted when empty; sanitised
```

| state      | meaning                                                                                       |
|------------|-----------------------------------------------------------------------------------------------|
| `pending`  | A write is queued (after promotion or a change). `error` holds the last transient failure while it retries. |
| `synced`   | The event matches the item.                                                                   |
| `error`    | Writing failed and will not be retried until the item changes or is promoted again. One cause is losing its times: "the item has no start or due time any more; add one to update the calendar event (the event was left as it was)". |
| `deleting` | Unpromoted (or the item was deleted); the event is being removed. When it is gone the link is dropped and `calendar` becomes `null`. |

Promotion, unpromotion and every link state change are recorded on the change feed as an `updated` change of the
item. Clients refetch the item to see the new `calendar` value. These changes do **not** bump the item's
`revision`, so the ETag a client holds stays valid. Calendar accounts stream as `kind: "calendar_account"`
(created, updated — including status changes from sync — and deleted) to their owner only.

## The event

| Event          | From the item                                                                                                  |
|----------------|----------------------------------------------------------------------------------------------------------------|
| UID            | `orbit-<item id>@<host of http.public_url>`                                                                     |
| SUMMARY        | `title`. With `calendar.completed: mark` (the default), a `done` item's title gets a `✓ ` prefix.               |
| DESCRIPTION    | `body_md` as plain text (the Markdown source), a blank line, then `Open in Orbit: <public_url>/today?item=<id>` |
| DTSTART/DTEND  | `start_at` → `end_at`. If `end_at` is missing or before `start_at`: `start_at` + `calendar.default_duration`. With only `due_at`: `due_at` + `calendar.default_duration`. |
| all day        | When `all_day` is set: DATE values (no time) for the start day in `locale.timezone`. `end_at` names the last day, inclusive; written as the exclusive DTEND. The event is TRANSPARENT (free). |
| LOCATION       | `place.name, place.address`; GEO from `place.lat`/`lng`                                                          |
| alarm          | The item's first offset reminder (e.g. `-15m` before `start_at`) as a display alarm, relative to the event start |
| URL            | the link back to the item                                                                                       |

- **CalDAV.** Timed events are written in UTC (`DTSTART:20261120T170000Z`), so no VTIMEZONE is needed.
  - TEXT values are escaped (`\\ \; \, \n`), and lines are folded at 75 octets with CRLF.
  - SEQUENCE starts at 0 and goes up by one with every update.
  - The object is `<calendar>/orbit-<item id>.ics`. A create uses `If-None-Match: *`, and an update uses `If-Match`
    with the stored ETag.
- **Google.** Timed events carry `dateTime` and `timeZone` (`locale.timezone`), and all-day events carry `date`.
  - The event id is `orbit` + hex(item id), so a retried create cannot make a duplicate.
  - Updates use `If-Match` with the event's etag. The alarm becomes a `popup` reminder override; without one the
    calendar's default reminders apply.

Only changes the event shows queue a write. Those are the title, notes, times, all-day flag, place, the first offset
reminder, and completion when `calendar.completed: mark`. Adding, changing or deleting a reminder (through the
reminder operations or update-item) queues the write in the same transaction, so the alarm follows at once.
Changing tags, labels or priority sends nothing.

Telegram reminders offer an "Add to calendar" button when the user has an active account with a default calendar
and the item has a due or start time and no event yet (`notifications.md`); a tap promotes the item with the
account's defaults, re-checked at the tap.

### Sync rules

- **Background writes.** Promotion writes the link in the item's transaction. The `calendar.sync` job (every
  `calendar.poll_interval`) then does the remote call. Jobs claim links with a lease, so no two workers write the
  same item.
- **Ordering.** A change made while a write is in flight is not lost. The link keeps a generation counter, and a
  write only marks the link `synced` if no newer change was queued meanwhile.
- **Transient failures.** Network errors, 408, 429, 5xx, and Google 403 rate limits are retried with backoff. The
  delay starts at 30 s, doubles each time up to 1 h, and has ±20 % jitter. `Retry-After` is honoured. After
  `calendar.max_attempts` attempts the link goes to `error`.
- **Precondition failed (412).** The event was changed in the calendar. Orbit reads its current ETag once and
  retries the write, overwriting the change.
- **Remote 404/410 on update.** The event was deleted in the calendar, so it is created again. On delete, 404/410
  counts as success.
- **Auth failure.** The account goes to `needs_reauth` (see above). The link stays `pending` and is not retried.
- **Losing times.** An item that loses both `start_at` and `due_at` moves its link to `error`. The event is left in
  the calendar. Adding a time back queues an update.
- **Deleting the item** queues the event's deletion. Deleting an **account** drops its links but leaves the events
  in the calendar; unpromote items first to remove them.

## Operations

| id                                | method + path                              | permission      | MCP tool                          |
|-----------------------------------|--------------------------------------------|-----------------|-----------------------------------|
| `list-calendar-accounts`          | `GET /calendar/accounts`                   | `settings.read` | `list_calendar_accounts` (read)   |
| `get-calendar-account`            | `GET /calendar/accounts/{id}`              | `settings.read` | `get_calendar_account` (read)     |
| `create-calendar-account`         | `POST /calendar/accounts`                  | `items.write`   | `create_calendar_account` (write) |
| `update-calendar-account`         | `PATCH /calendar/accounts/{id}`            | `items.write`   | `update_calendar_account` (write) |
| `delete-calendar-account`         | `DELETE /calendar/accounts/{id}`           | `items.write`   | `delete_calendar_account` (destructive) |
| `list-calendar-account-calendars` | `GET /calendar/accounts/{id}/calendars`    | `settings.read` | `list_calendar_account_calendars` (read) |
| `test-calendar-account`           | `POST /calendar/accounts/{id}/test`        | `items.write`   | `test_calendar_account` (write)   |
| `promote-item`                    | `POST /items/{id}/calendar`                | `items.write`   | `promote_item` (write)            |
| `unpromote-item`                  | `DELETE /items/{id}/calendar`              | `items.write`   | `unpromote_item` (destructive)    |

Accounts are personal data that every member may manage for themselves. Writes therefore need `items.write`, the
permission members hold, rather than an admin permission. Reads need `settings.read`.

- **create-calendar-account** (CalDAV only; 201). Body: `{server_url, username, password, display_name?,
  default_calendar_id?}`. The server is discovered:
  1. The URL as given, then `/.well-known/caldav`, then `/`.
  2. `current-user-principal`, then `calendar-home-set`, then the calendar list.

  PROPFIND redirects are followed (at most 5, each target checked by the network policy). The password (HTTP
  Basic) goes only to the server that was entered: the same scheme, host and port, or an upgrade from http to https
  on the same host. A redirect, principal href or calendar-home-set href that points at another host or port, or
  back to plain http after https, ends discovery with a 422 naming that address; the user enters it as the server
  URL if they trust it. The stored calendar home is therefore always on the entered server. A plain `http://`
  server URL is accepted only for a server on the local network (a loopback or private address, `localhost`, a
  single-label name, or a `.local`, `.lan`, `.home.arpa` or `.internal` name); anything else must use https.
  Failures are 422:
  - Wrong credentials: on `password`.
  - Unreachable server, no CalDAV service, a URL refused by the network policy, plain http to a public server, or
    a redirect or href off the entered server: on `server_url`.
  - No writable event calendar: on `server_url`.
- **update-calendar-account** (`If-Match` required). Body fields are all optional: `display_name`,
  `default_calendar_id` (must be one of the account's calendars), and for CalDAV only `server_url`, `username` and
  `password`. Changing any CalDAV credential field runs discovery again with the new values; on success the account
  becomes `active` and its queued writes are re-armed.
- **delete-calendar-account** (204, `If-Match` optional). For Google the refresh token is revoked at Google first;
  this is best effort, and a failed revoke does not block the delete.
- **list-calendar-account-calendars** reads the calendars from the provider now and remembers them.
  - 409 if the credentials are refused (the account becomes `needs_reauth`).
  - 503 if the provider cannot be reached.
- **test-calendar-account** → `{ok, status, error?, calendars}`. It signs in and lists calendars. A refused login
  sets `needs_reauth`, and a working one sets `active`.
- **promote-item** → the item (200). The body is optional: `{account_id?, calendar_id?}`, defaulting to your first
  account and its default calendar. `If-Match` (the item's ETag) is optional.
  - 422 when the item has neither `start_at` nor `due_at` (on `start_at`), or when `calendar_id` is not one of the
    account's writable event calendars.
  - 409 when:
    - you have no calendar account;
    - the account needs reauthentication;
    - the item is already on a different account or calendar (unpromote first).

  Promoting again to the same calendar re-queues a write, which is how an `error` link is retried. A `synced` link
  with nothing changed is left alone.
- **unpromote-item** → the item (200) with `calendar.state: "deleting"`. 404 when the item is not on a calendar.

### Browser-only routes

- `GET /api/v1/calendar/google/connect[?account_id=cal_…]` needs a signed-in browser session with `items.write`.
  API tokens get 403.
  - It redirects (302) to Google's consent screen. The request uses the authorisation-code flow with PKCE (S256),
    `access_type=offline` and `prompt=consent`.
  - Scopes: `https://www.googleapis.com/auth/calendar.events` and
    `https://www.googleapis.com/auth/calendar.calendarlist.readonly`.
  - `account_id` reconnects that Google account.
  - Without `calendar.google.client_id`/`client_secret` it returns 409 `conflict` and a message naming the keys.
- `GET /api/v1/calendar/google/callback` is the redirect URI to register at Google:
  `<http.public_url>/api/v1/calendar/google/callback`.
  - The `state` is single-use, expires after 10 minutes, and is bound to the user **and session** that started the
    flow. Only its hash is stored, and the PKCE verifier is stored sealed.
  - The callback redirects to `/settings/calendar?connected=<account id>`, or to `/settings/calendar?error=<code>`
    where code is one of:
    - `sign_in`: no session.
    - `state`: unknown, expired, replayed, or another session's state.
    - `denied`: the user declined.
    - `scope`: the calendar scope was not granted.
    - `no_refresh_token`: Google sent no refresh token.
    - `failed`: the token exchange or the calendar list failed.
  - Connecting the same Google user again reconnects the existing account instead of adding a second one.

## Integrations status

`GET /integrations/status` gains:

```json
"calendar": { "caldav": {"configured": true}, "google": {"configured": false},
              "accounts": [ {"id": "cal_01…", "provider": "caldav", "display_name": "…", "status": "active"} ] }
```

`accounts` lists the caller's own accounts.

## Audit

| action                         | target            | details                                    |
|--------------------------------|-------------------|--------------------------------------------|
| `calendar.account.create`      | calendar_account  | provider, server_host (CalDAV), calendars  |
| `calendar.account.update`      | calendar_account  | fields (names only)                        |
| `calendar.account.reconnect`   | calendar_account  | provider                                   |
| `calendar.account.needs_reauth`| calendar_account  | (none)                                     |
| `calendar.account.delete`      | calendar_account  | provider, links (count), revoked (Google)  |
| `item.calendar.promote`        | item              | account_id, provider                       |
| `item.calendar.unpromote`      | item              | account_id                                 |

## Configuration

| key                              | default                                          | meaning |
|----------------------------------|--------------------------------------------------|---------|
| `calendar.poll_interval`         | `5s`                                             | How often the sync job looks for due writes. |
| `calendar.max_attempts`          | `8`                                              | Attempts (1–50) before a link goes to `error`. |
| `calendar.default_duration`      | `1h`                                             | Length (1m–24h) of events from items with only `due_at`, or no valid `end_at`. |
| `calendar.completed`             | `mark`                                           | `mark`: prefix done items' titles with `✓ `; `keep`: leave the title. |
| `calendar.allowed_cidrs`         | `[]`                                             | Private ranges CalDAV servers may be on (e.g. `192.168.1.0/24` for a home Nextcloud). Loopback, private and link-local addresses are refused otherwise. Cloud metadata addresses are always refused. |
| `calendar.google.client_id`      | `""`                                             | Google OAuth client id. Google is available when this and the secret are set. |
| `calendar.google.client_secret`  | `""`                                             | Secret; env `ORBIT_CALENDAR_GOOGLE_CLIENT_SECRET` only, or `client_secret_file`. |
| `calendar.google.client_secret_file` | `""`                                         | File holding the client secret. |
| `calendar.google.auth_url`       | `https://accounts.google.com/o/oauth2/v2/auth`   | Overridable for tests. |
| `calendar.google.token_url`      | `https://oauth2.googleapis.com/token`            | Overridable for tests. |
| `calendar.google.revoke_url`     | `https://oauth2.googleapis.com/revoke`           | Overridable for tests. |
| `calendar.google.api_base_url`   | `https://www.googleapis.com/calendar/v3`         | Overridable for tests. |

All outbound calendar requests go through the instance's guarded HTTP client, which checks every connection
against the network policy plus `calendar.allowed_cidrs`.
