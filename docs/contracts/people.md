# People, mentions and webhook deliveries

Shapes and operations for People & Bots. Conventions are those of `core-api.md`: paths are under `/api/v1`, times
are RFC 3339 UTC, updates need `If-Match: "r<revision>"` (or `*`), and errors are problem documents (`core-api.md`, "Errors"). The
receiver side (signature verification, retries) is described in `../guides/webhooks.md`.

## Person

```json
{ "id": "per_01…", "handle": "home-bot", "display_name": "Home bot",
  "kind": "webhook",                     // human | webhook
  "user_id": "usr_01…",                  // humans only; omitted for personas
  "color": "mcp",                        // neutral | primary | time | location | urgent | mcp (token names)
  "icon": "bot",                         // lucide name or Iconify "set:name", "" = initials
  "icon_style": { "color": "", "rotate": 0, "h_flip": false, "v_flip": false },   // tints and turns the icon only (core-api.md, Icon style)
  "webhook": {                           // null for humans
    "url": "https://hooks.example.com/orbit",   // callers without automations.manage get "https://hooks.example.com/…"
    "url_redacted": false,               // true when url was shortened to scheme and host for the caller
    "enabled": true,
    "when": "labels.room != nil",        // filter expression; "" = every item
    "header_names": ["X-Api-Key"],       // values are secret: write-only, never returned
    "disabled_reason": "the receiver answered 410 Gone on 2026-12-08T13:20:00Z",   // omitted when empty
    "previous_secret_expires_at": "…"    // during the 24 h after a rotation; omitted otherwise
  },
  "created_at": "…", "updated_at": "…", "revision": 1 }
```

- **Humans.** Every user has exactly one human person. It is created in the same transaction as the user, and
  any user without one gets it at startup. The handle comes from the username: lower-case, with characters outside
  `a-z 0-9 _ . -` turned into `-`, and `-2`, `-3` … added when the handle is taken. The display name is the user's
  display name, or the username. Humans cannot be deleted on their own (409); they go with their user.
- **Webhook personas** are created by people with `automations.manage`. A new persona's colour defaults to `mcp`.
- **Handles** follow the mention grammar: 1–48 characters from `a-z 0-9 _ . -`, starting and ending with a letter,
  digit or `_`, unique across people. `me` is reserved. Input may include `@` and upper case; it is normalised.
- **Secrets.** The signing secret (`whsec_…`) appears only in the REST responses of `create-person` and
  `rotate-person-secret`, in a `secret` field next to the person. Static header values are never returned. Neither
  appears in audit entries, events, logs, deliveries or MCP responses, and both are encrypted at rest. Over MCP,
  `create_person` returns the person with `secret` empty and a `secret_notice` saying to read the secret by rotating
  it in the web UI or the REST API; `rotate-person-secret` is not an MCP tool (a secret must not enter an
  assistant's context, and a rotation whose new secret nobody sees would break the receiver).

## Mentions

An item mentions a handle when the handle is in its `mentions` field or appears as an `@handle` token in its title
or notes (`parse.md` grammar). Items keep `mentions` exactly as sent; tokens in the text are not copied into it.
Each time an item is created or updated, in the same transaction:

- **A newly mentioned human** can read and change the item, just as they can with household items. This lasts
  while the mention lasts: removing the mention removes the access. They also get a `mention` notification
  (`<actor> mentioned you`, the item title, a Done action) unless they are the one who mentioned themselves.
- **A newly mentioned webhook persona** gets a queued delivery, provided it is enabled and the item matches its
  `when`. A persona that is skipped fires on the first later save where both hold.
- An `item.mentioned` event is written for each new mention (`events.md`), and an `item.mention` audit entry.

"Newly" means once per mention: later edits do not fire again, but removing the mention and adding it back does.
Handles that match no person are stored on the item and returned by `list-mentions`, and fire nothing.

Visibility everywhere (lists, search, facets, attachments, `GET /watch`) is: own items, household items, and items
that mention you. The change stream also tells a user when a mention of them is removed, or the item is deleted, so
the UI can drop it. Access is checked when a change is read, so a replay (`Last-Event-ID`) after the mention was
removed shows only that last notice, not the earlier changes. People changes stream as `kind: "person"` to everyone.
Delivery changes (queued, claimed, each attempt's result, redelivered) stream as `kind: "webhook_delivery"` only to
users with `automations.manage`.

## Delivery

```json
{ "id": "dlv_01…", "person_id": "per_01…", "handle": "home-bot",
  "person_handle": "home-bot", "display_name": "Home bot",   // the persona as it is now
  "item_id": "itm_01…", "item_title": "Turn on the hallway lights",   // the item's current title; null once deleted
  "event_id": "evt_01…",                 // envelope id; the same for redeliveries
  "event_type": "orbit.item.mentioned.v1",
  "status": "pending",                   // pending | sending | delivered | dead
  "attempts": 1, "max_attempts": 10,
  "next_attempt_at": "…",                // null unless pending/sending
  "last_attempt_at": "…", "delivered_at": null,
  "response_status": 500,                // null when no response arrived
  "latency_ms": 132,
  "error": "HTTP 500",                   // sanitised: never a URL, header value or secret
  "redelivery_of": "dlv_01…",            // omitted unless this is a redelivery
  "created_at": "…", "updated_at": "…", "revision": 2 }
```

`get-webhook-delivery` adds:

```json
{ "request": { "method": "POST",
               "headers": { "Content-Type": "application/json", "User-Agent": "orbit/1.2.0", "Orbit-Event": "orbit.item.mentioned.v1",
                            "Orbit-Delivery": "dlv_01…", "X-Api-Key": "[secret]" },   // no Orbit-Signature
               "body": "{\"id\":\"evt_01…\",…}" },      // the exact signed body (a string)
  "response_body": "…first 4 KiB…",
  "attempt_log": [ { "at": "…", "status": 500, "latency_ms": 132, "error": "HTTP 500" } ] }   // last 50
```

The body is `{ id, type, time, test?, person: {id, handle, display_name}, actor: {kind, user_id?, handle?,
display_name?, via}, item }`. `item` is the item at the moment of the mention, as `get-item` returns it, with
absolute attachment URLs. Delivery records can contain any item's content, so only `automations.manage` can read
them.

## Operations

| Operation | Method and path | Permission | MCP tool | Notes |
|---|---|---|---|---|
| list-people | `GET /people?kind=&prefix=` | items.read | `list_people` (read) | `{ items }`, humans first then by handle; `prefix` matches handle or display name |
| get-person | `GET /people/{id}` | items.read | `get_person` (read) | `{id}` = `per_…`, handle (with or without `@`) or `me` |
| create-person | `POST /people` | automations.manage | `create_person` (write) | body `{ handle, display_name?, color?, icon?, url, enabled? (true), when?, headers? }` → 201 Person + `secret` (over MCP: `secret` empty, `secret_notice` set) |
| update-person | `PATCH /people/{id}` | automations.manage | `update_person` (write) | any of `handle, display_name, color, icon`, and for personas `url, enabled, when, headers` (replaces all; `{}` removes all). Enabling clears `disabled_reason`. Webhook fields on a human: 422. If-Match required |
| update-my-person | `PATCH /people/me` | items.write | `update_my_person` (write) | `{ handle?, display_name?, color?, icon? }` for the caller's human person. If-Match required |
| delete-person | `DELETE /people/{id}` | automations.manage | `delete_person` (destructive) | personas only (humans 409); deletes its delivery history. If-Match optional |
| rotate-person-secret | `POST /people/{id}/rotate-secret` | automations.manage | — (not on MCP) | → Person + new `secret`; the old secret also signs for 24 h. If-Match optional |
| test-person | `POST /people/{id}/test` | automations.manage | `test_person` (write) | body `{ item_id? }` → `{ ok, status_code?, latency_ms, error?, response_body, delivery_id }`; synchronous, sends even when disabled, `test: true` with the sample item, not stored |
| preview-person-payload | `GET /people/{id}/preview?item_id=` | automations.manage | `preview_person_payload` (read) | → `{ method, headers, body }`: exact body (a string) and headers without `Orbit-Signature`, header values `[secret]`; sample item without `item_id` |
| list-webhook-deliveries | `GET /webhook-deliveries?person=&status=&item_id=&cursor=&limit=` | automations.manage | `list_webhook_deliveries` (read) | newest first, `{ items, next_cursor }`. `status`: `pending` (queued, never attempted), `retrying` (pending after at least one failed attempt), `sending`, `delivered`, `dead`; the record's own `status` stays one of the four stored values |
| get-webhook-delivery | `GET /webhook-deliveries/{id}` | automations.manage | `get_webhook_delivery` (read) | detail shape above |
| redeliver-webhook-delivery | `POST /webhook-deliveries/{id}/redeliver` | automations.manage | `redeliver_webhook_delivery` (write) | → 201 new delivery with the same body and `event_id`; 409 when the persona is disabled |
| list-mentions (changed) | `GET /mentions?prefix=` | items.read | `list_mentions` (read) | see below |

Validation errors are 422 `validation_failed` with one entry in `errors` per field. An invalid `when` is 422 `invalid_filter`, with
`position` (UTF-16 units) as for views. A URL that is not public http(s), or that contains credentials, is
422 on field `url`.

### list-mentions

`{ items: [{ handle, count, person_id?, display_name?, kind? }] }`. It returns every person whose handle or display
name matches `prefix`, plus the other handles used on items you can see. People come first, then entries sorted by
use (most first) and handle. `count` counts the visible items whose `mentions` field holds the handle; people that
no item mentions have `count: 0`. Unknown handles have no `person_id`, `display_name` or `kind`.

MCP resource `orbit://people` returns `list-people`.

## Configuration

| Key | Default | Meaning |
|---|---|---|
| `secrets.key` (`ORBIT_SECRETS_KEY`, env only) / `secrets.key_file` | generated | 32-byte key (base64 or hex) that seals stored secrets. Without one, `orbit.secret-key` (0600) is generated next to the database on first start; back it up with the database |
| `webhooks.poll_interval` | `5s` | how often the delivery worker runs |
| `webhooks.max_attempts` | `10` | attempts before `dead` (1–50) |
| `webhooks.retention` | `720h` | how long delivered and dead deliveries are kept |

Jobs: `webhooks.deliver` (claims due deliveries; sends at most 4 at a time, 10 s timeout each) and
`webhooks.prune` (every 6 h).
