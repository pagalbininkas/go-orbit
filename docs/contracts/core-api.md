# Core API contract

The shapes the backend serves and the web UI, MCP tools and Terraform provider consume. All paths are under
`/api/v1`. Times are RFC 3339 UTC strings, or `null`. Lists return `{ "items": [...], "next_cursor": "..." }`.
Updates need `If-Match: "r<revision>"` (or `*`). The quotes are optional: `r3` and `"r3"` are the same, and a weak `W/"r3"` is accepted. This is lenient on purpose (RFC 9110 requires quotes) so MCP agents that send the bare revision still work; anything else is `422` with the expected form.

## Errors

Every error is an RFC 9457 problem document (`Content-Type: application/problem+json`), from any path under `/api/v1`
except the OAuth endpoints, whose error format is set by their RFCs:

```json
{
  "type": "about:blank", "title": "Unprocessable Entity", "status": 422,
  "code": "invalid_filter",               // stable; branch on this
  "detail": "filter: unexpected token",   // readable text, may change
  "errors": [ { "field": "filter", "message": "unexpected token" } ],
  "position": 9,
  "request_id": "req_…"                   // the same as the X-Request-ID header
}
```

- `errors` lists the invalid fields, when there are any: a body field by its path (`title`, `place.lat`), a query
  parameter by its name, and `header.If-Match`, `header.Idempotency-Key` or `query.folder` for those.
- `position` (`invalid_filter`) is an offset in UTF-16 code units. `expressions` (`invalid_expression`) lists the
  expressions of a Pulse rule that do not compile. `current_etag` (`revision_mismatch`) is the current ETag, when known.
  `retry_after_seconds` (`rate_limited`) is the time to wait; the `Retry-After` header has the same number.
- With `csrf_invalid` only, a second copy of the code and message is sent as `error: { code, message }`, for web UI tabs
  loaded before the format changed. Do not use it: it will be removed.

## Item

```json
{
  "id": "itm_01…", "owner_id": "usr_01…",
  "title": "Fix leaky kitchen faucet", "body_md": "…markdown…",
  "status": "open",                       // open | in_progress | done | archived
  "labels": { "project": "home", "urgency": "high" },
  "tags": ["plumbing"], "mentions": ["partner", "home-bot"],
  "due_at": null, "start_at": null, "end_at": null, "all_day": false,
  "place": { "name": "Trader Joe's", "address": "…", "lat": 54.68, "lng": 25.27 },   // or null
  "source": "user",                       // user | mcp | pulse | telegram | api
  "source_meta": { "agent": "claude" },
  "source_event_id": "evt_…",             // only on items created from an event (idempotency key); omitted otherwise
  "triaged_at": null, "completed_at": null,
  "visibility": "private",                // private | household
  "sort_key": "",                         // manual order key (lexicographic) for drag and drop
  "attachments": [ Attachment ], "reminders": [ Reminder ], "calendar": null,
  "links": [ { "url": "https://example.com/tap", "title": "Kitchen tap repair", "site": "Example", "image": "https://…" } ],
  "trashed_at": null,                     // set while the item is in the trash (see "Trash")
  "trashed_by": "usr_01…",                // who trashed it; omitted when not trashed
  "purge_at": "…",                        // trashed_at + trash.retention; omitted when not trashed
  "created_at": "…", "updated_at": "…", "revision": 3
}
```

- Label keys match `[a-z][a-z0-9_]{0,31}`; values are strings up to 200 chars. Tags match `[a-z0-9][a-z0-9_-]{0,47}`
  (stored lower-case, without `#`). Mentions are person handles without `@`.
- `source` is set by the server from the caller (browser session → `user`, API token over MCP → `mcp`, other
  token → `api`); Pulse and Telegram set their own. A token call that sends `X-Orbit-Via: mcp` (the stdio
  bridge, `orbit mcp`, does) counts as MCP: `source: mcp` and audit `via: mcp`. Sessions ignore the header.
- Setting `status` to `done` sets `completed_at`; leaving `done` clears it. Items created by `mcp`, `api`, `pulse`,
  `telegram` start untriaged (`triaged_at: null`), items created by `user` start triaged.
- Visibility: a user sees their own items, every `household` item and every item that mentions them (by `@handle`
  in the title or notes, or in `mentions`; see `people.md`), and may change and delete all of these. Other users'
  `private` items answer 404. Items in the trash are hidden from everyone but their owner (see "Trash").
- `reminders` are the item's reminders (shape and rules in `notifications.md`); create-item accepts
  `reminders: [{ at | offset, anchor?, channels? }]` and update-item replaces them (entries with `id` are kept,
  others added, the rest deleted). Completing or archiving an item cancels its reminders; moving `due_at` /
  `start_at` moves offset reminders in the same transaction. `calendar` is the item's calendar event link, or
  `null` when it is not on a calendar (`calendar.md`).
- `links` lists the http(s) URLs in the title and notes (in order, at most 10, duplicates by normalised URL
  dropped; `url` as written) with the cached preview's `title`, `site` and `image` when one was fetched (fields
  omitted otherwise). Reading items never fetches; `preview-link` fills the cache (see "Link previews"). `[]` when
  the item has no URLs.
- Writes are atomic: the item row, the label/tag/mention index rows, the search index, new label keys, the audit
  entry, the change-feed row and the outbox events (`item.created`, `item.updated`, `item.completed`,
  `item.trashed`, `item.restored`, `item.deleted`; see `events.md`) commit together.

| Operation | Method and path | Notes |
|---|---|---|
| list-items | `GET /items` | `filter` (expression), `q` (full-text, every word must match as a prefix; accents ignored), `view` (id or slug: applies its filter, and its sort unless `sort` is given), `folder` (a view folder id, not with `view`: items matching any of the caller's views in that folder or below, each once; see View folders), `near` (`lat,lng,radius_m`, radius 1–100000, wrapping at ±180° longitude; sorts nearest first unless `sort` is given), `sort` (`field:asc|desc`, field = created_at, updated_at, due_at, start_at, title, sort_key, `labels.<key>` (enum keys by value order, numbers numerically), `distance` with `near`, or `relevance` with `q`), `cursor`, `limit`. With `q` and no `sort`, results are ranked by `relevance:desc` (SQLite FTS5 bm25; a title match weighs 10× a notes match; ties by id), also over a view's own sort and the `near` distance default. `relevance` without `q` is 422. A filter that does not compile is 422 `invalid_filter` with `position`; a cursor from another sort order is 422 (relevance cursors are stable while the matching items do not change). |
| create-item | `POST /items` | body: any writable Item field, plus `attachment_ids` (the caller's own unlinked uploads). Optional `Idempotency-Key` header (see below). 201, or 200 on a replay. |
| capture-item | `POST /items/capture` | `{ "text": "…", "attachment_ids": [] }` — first line is the title; `key=value`, `#tag`, `@mention` tokens are extracted and removed from the title (grammar: `parse.md`). 422 when nothing but tokens is left for the title. Optional `Idempotency-Key` header. 201, or 200 on a replay. |
| parse-text | `POST /items/parse` | `{ "text" }` → `{ title, body_md, labels, tags, mentions, urls, tokens: [{kind, start, end, text, key, value}] }`, no write; offsets in UTF-16 code units |
| get-item | `GET /items/{id}` | |
| update-item | `PATCH /items/{id}` | partial: only present fields change; `labels`, `tags`, `mentions` replace the whole set; `set_labels` / `unset_labels`, `add_tags` / `remove_tags` change parts; `null` clears `due_at`, `start_at`, `end_at`, `place`; `triaged: true/false` moves the item out of / back into the Inbox. If-Match required. |
| complete-item | `POST /items/{id}/complete` | status `done` (same as update-item with `status: "done"`); If-Match optional |
| delete-item | `DELETE /items/{id}` | moves the item to its owner's trash (see "Trash"); `409 item_trashed` when it is there already; If-Match optional |
| triage-item | `POST /items/{id}/triage` | marks triaged (leaves Inbox); no change when already triaged; If-Match optional |
| reopen-item | `POST /items/{id}/reopen` | status `open` from `done` or `archived` (same as update-item with `status: "open"`): clears `completed_at`, re-arms reminders that have not fired, audits `item.reopen`, emits `item.updated`. An `open` or `in_progress` item is returned unchanged (same revision). If-Match optional. MCP `reopen_item`. |

**Idempotency-Key** (create-item, capture-item; MCP argument `idempotency_key` on `create_item` and `capture`):
1–255 printable ASCII characters chosen by the client (e.g. an offline queue id). Keys are scoped to the caller: a
user's key covers all their sessions, a token's key only that token. Within 24 hours, the same key with the same
operation and body returns the item it created with **200**, `ETag` and `Idempotent-Replayed: true` (the item as it
is now; nothing is written, audited or emitted); a first request answers **201**. The same key with another body
or the other operation is **409 `idempotency_key_reused`**; a key whose item was deleted (or is in the trash) is 409 too. A malformed key
is 422. Keys expire after 24 hours (pruned hourly) and may then be reused.

### Trash

Deleting an item moves it to its owner's trash; nothing is lost until the purge. While an item is in the trash:

- It is absent from every read path except get-item and the trash operations: list-items (filters, `q`, views,
  `near`), view and label counts, tags and mentions, reminders (they do not fire), notifications (pending ones are
  never sent), calendar events (the event is removed), webhook deliveries (`item_title` is `null`, redelivery is
  409, and a pending delivery is marked dead when the worker claims it), MCP tools and resources. People it was shared with (household, mentions) get 404, and so do its
  attachments and reminders. `internal/acceptance/trash_leak_test.go` checks every operation.
- get-item returns it to its owner and to whoever deleted it, with `trashed_at`, `trashed_by` and `purge_at`. Every change to it, by its owner,
  is `409 item_trashed`.
- The change feed reports it `deleted` when trashed and `created` when restored.

The purge (`items.trash.purge`, hourly) deletes items trashed more than `trash.retention` (default `720h`) ago for
good, with their attachments (their files go with the next `attachments.purge`), index and full-text rows, in
batches of 100; it audits `item.purge` and emits `item.deleted`. Orbit has no sub-items, so nothing else moves
with an item.

| Operation | Method and path | Notes |
|---|---|---|
| list-trash | `GET /trash` | the trashed items the caller owns or deleted, most recently trashed first; `cursor`, `limit`; the page also carries `total` (the whole trash) and `owned` (what empty-trash deletes) |
| restore-item | `POST /items/{id}/restore` | puts the item back as it was; reminders whose time passed meanwhile become `fired` without a notification; the calendar event comes back if its account still exists. `409 item_not_trashed` for a live item. Audits `item.restore`, emits `item.restored`. If-Match optional. |
| delete-forever | `DELETE /trash/{id}` | deletes a trashed item for good; `409 item_not_trashed` for a live item. Audits `item.delete`, emits `item.deleted`. If-Match optional. |
| empty-trash | `DELETE /trash` | deletes every item the caller has in the trash for good → `{ "deleted": n }`. Audits `item.delete` per item and `trash.empty`. |

The owner sees a trashed item, restores it and deletes it for good. A household member who deleted it sees it in
list-trash and get-item and can restore it (so Undo works), but delete-forever and empty-trash only act on items
they own (delete-forever on someone else's item is 404). delete-item audits `item.trash` and emits `item.trashed`.

## Attachment

```json
{ "id": "att_01…", "item_id": "itm_01…", "kind": "image", "filename": "sink-pipe.jpg", "mime_type": "image/jpeg",
  "size_bytes": 1830211, "sha256": "…",
  "meta": { "width": 1200, "height": 800, "duration_sec": 42, "waveform": [0.1, 0.4] },
  "url": "/api/v1/attachments/att_01…/content", "thumb_url": "/api/v1/attachments/att_01…/thumb",
  "created_at": "…", "updated_at": "…", "revision": 1 }
```

`kind`: image | audio | video | pdf | file (derived from the MIME type). `mime_type` is sniffed from the content;
the declared type only tells audio from video in shared containers. `thumb_url` is null when there is none
(images get a JPEG or PNG thumbnail, at most 640 px, EXIF orientation applied; images over 24 megapixels get none,
and at most two images are decoded at a time).
An attachment is visible to whoever can see its item; an unlinked upload only to its uploader; the attachments of a
trashed item only to the item's owner, read-only.

| Operation | Method and path | Notes |
|---|---|---|
| upload (browser) | `POST /attachments?filename=…&item_id=…` | raw body, `Content-Type` = file type; `item_id` optional (unattached uploads are linked by `attachment_ids` on create, and purged after 24 h if never linked). Session + CSRF or a token; up to `storage.max_upload_bytes`, else 413 `too_large`. Returns 201 with the Attachment. Not an OpenAPI operation. |
| upload-attachment (MCP/API) | `POST /attachments/upload` | JSON `{ item_id?, filename?, mime_type?, content_base64 }` (standard or URL-safe base64, `data:` prefix accepted) or `{ item_id?, filename?, url }` (fetched through the SSRF guard: private, loopback, link-local and metadata addresses are 422). Up to 25 MiB (or the upload limit if lower). MCP name `attach`. |
| create-upload-link (MCP: create_upload) | `POST /attachments/upload-links` | JSON `{ item_id, filename?, content_type?, size? }`. Returns 201 with `{ upload_id, item_id, url, method, expires_at, max_bytes, curl }`. The link takes one request and lasts 15 minutes. `item_id` must be visible (404 otherwise); a `size` above the limit is 413 `too_large`. Needs `items.write`. |
| upload to a link | `PUT` or `POST /uploads/{token}[/{filename}]` | raw body; the token is the only credential (an `Authorization` header is ignored). An `item_id` query parameter must name the link's item. Same limits as browser uploads. Returns 201 with the Attachment. Refusals: 404 `upload_link_not_found`, 410 `upload_link_used` or `upload_link_expired`, 422 `size_mismatch` or `wrong_item`, 403 `upload_link_revoked`. Not OpenAPI operations; the MCP guide lists the errors. |
| list-attachments | `GET /attachments?item_id=…` | an item's attachments, or the caller's unlinked uploads without `item_id` → `{ items }` |
| get-attachment | `GET /attachments/{id}` | metadata |
| content / thumb | `GET /attachments/{id}/content`, `/thumb` | bytes with Range and conditional GET; `Content-Disposition: inline` only for raster images, audio, video, PDF and plain text, else `attachment` (the filename is sanitised: path separators, quotes and control characters become `_`, at most 200 characters; non-ASCII names are sent as RFC 2231 `filename*`); `?download=1` forces download; `X-Content-Type-Options: nosniff`, `Cache-Control: private, max-age=86400`, and `Content-Security-Policy: sandbox` — except inline PDFs, which get `script-src 'none'; object-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'self'` and `X-Frame-Options: SAMEORIGIN` instead, because browsers' built-in PDF viewers refuse to render in a sandboxed document. Not OpenAPI operations. |
| update-attachment-meta | `PATCH /attachments/{id}` | `{ meta }` merge, `null` deletes a key; `width`, `height`, `duration_sec` numbers ≥ 0, `waveform` up to 1024 numbers 0..1. If-Match required. |
| delete-attachment | `DELETE /attachments/{id}` | bytes are removed by the hourly purge job |

A daily job (`attachments.sweep`) also removes blob files that no attachment row references (left by a crash
between writing the bytes and the row) once they are older than 24 hours, including interrupted `.tmp-*` writes.

## Icons

Views, view folders, label keys and people carry an `icon` string: empty (the default icon), a bare lucide name
(`flame`) or an Iconify name `set:name` (`tabler:plane`, `simple-icons:github`). The accepted shape is
`^(?:[a-z0-9]+(?:-[a-z0-9]+)*:)?[a-z0-9]+(?:-[a-z0-9]+)*$`, at most 128 characters (a value an earlier version
stored, up to 64 characters of `[a-z0-9-]`, stays valid); anything else is 422. The server does not check that the
icon exists: the browser draws built-in names itself and loads other names from the public Iconify API, showing a
dashed circle for one it cannot find.

## Icon style

Next to its `icon`, every view, view folder (and each folder in a folder's `path`), label key and person carries
`icon_style`: how the icon is drawn. It is always returned, with every field spelled out:

```json
"icon": "tabler:plane",
"icon_style": { "color": "urgent", "rotate": 90, "h_flip": false, "v_flip": false }
```

| Field | Values | Default |
|---|---|---|
| `color` | a colour token (`neutral`, `primary`, `time`, `location`, `urgent`, `mcp`, the palette of label values and avatars) or a custom `#rrggbb` (`^#[0-9a-fA-F]{6}$`, stored as sent) | `""`: the colour of the surrounding text |
| `rotate` | `0`, `90`, `180` or `270`: degrees clockwise | `0` |
| `h_flip` | mirror horizontally | `false` |
| `v_flip` | mirror vertically | `false` |

Writes (`create-view`, `update-view`, `create-view-folder`, `update-view-folder`, `create-label-key`,
`update-label-key`, `create-person`, `update-person`, `update-my-person`, and the MCP tools of the same names):

- **Omitted** `icon_style` is the default on create and **unchanged** on update, also on the full-replacement `PUT`s.
  A client that does not know the field (an older UI, Terraform configuration without it) never wipes a style.
- **Sent**, it replaces the whole style: fields left out of the object take their default, so `{}` resets it.
- Validation is 422 `validation_failed` on `icon_style.color` or `icon_style.rotate`; an unknown field inside the
  object (`size`) is refused too.
- A change bumps the entity's `revision` (and so its `ETag`), and is a normal `updated` change-feed entry and
  event. On a built-in view the style is shared, like its name and icon. On a view or folder shared with you,
  sending a different style is 409, as for any other field only the owner may change.
- For a person, `color` stays the avatar colour (the round badge and initials); `icon_style.color` tints the icon
  glyph only.

The style applies to whatever icon is drawn, the default one included. The browser maps a token to a theme variable
(the readable foreground of that accent), so token colours follow the theme; a custom colour is used as is. Lucide
icons are transformed with CSS, Iconify icons with Iconify's own `rotate`/`hFlip`/`vFlip`; flips apply before the
rotation in both. Iconify icons with their own colours (brand logos, emoji) ignore `color`.

**What is not stored.** The Iconify component's `width`/`height` and `inline` are layout: the place that draws an
icon (a sidebar row, a page title, an avatar) decides its size and alignment, so one entity's icon fits every place
it appears. `mode` (svg, mask, background) is how the browser renders, not how the icon looks. Rotations other
than quarter turns are not offered: Iconify supports only quarter turns.

**Storage.** One `icon_style` TEXT column per table, a JSON object with default fields left out (`{}` is the
default), checked with `json_valid`. See [DECISIONS.md](../DECISIONS.md#icon-style-is-one-object-next-to-the-icon).

## Label key

```json
{ "id": "lbk_01…", "key": "urgency", "name": "Urgency", "type": "enum",   // text | enum | number | date | duration
  "icon": "flame", "icon_style": { "color": "", "rotate": 0, "h_flip": false, "v_flip": false },   // see Icon style
  "values": [ { "value": "high", "name": "High", "color": "urgent" },
              { "value": "medium", "name": "Medium", "color": "time" } ],
  "position": 0, "item_count": 12, "revision": 1, "created_at": "…", "updated_at": "…" }
```

Created automatically (type `text`, name = title-cased key) the first time an item uses a new key. `values` order
is the group and sort order. `color` is a token name: neutral | primary | time | location | urgent | mcp.
Label keys are shared by all users; `item_count` and value counts only count items the caller can see.
Operations: `list-label-keys` (`?include_values=true` adds `known_values: [{ value, count }]`, the values in use),
`get-label-key` (by key or id), `create-label-key` (a duplicate key is 422), `update-label-key` (PUT; `key` cannot
change, 422), `delete-label-key` (does not remove the label from items), `list-label-values`
`GET /label-keys/{key}/values` → `{ items: [{ value, count }] }` (facets, for autocomplete), `list-tags`
`GET /tags?prefix=` → `{ items: [{ tag, count }] }`, `list-mentions` `GET /mentions?prefix=` →
`{ items: [{ handle, count, person_id?, display_name?, kind? }] }` (people first, then other handles in use; see
`people.md`).

## View

```json
{ "id": "viw_01…", "owner_id": "usr_01…",   // null for system views
  "slug": "diy", "name": "DIY & Making", "icon": "hammer", "description": "",
  "icon_style": { "color": "#c2410c", "rotate": 0, "h_flip": false, "v_flip": false },   // see Icon style
  "filter": "labels.project == \"diy\" && status != \"done\"",
  "layout": "gallery",                  // list | board | table | gallery | timeline | aisle | grid
  "group_by": "labels.urgency",         // "" | status | labels.<key> | due (today/this week/later) | source
  "sort": "created_at:desc",
  "visible_fields": ["labels.effort", "tags", "due_at", "attachments", "source"],
  "options": { "show_done": false, "card_cover": true, "columns": [] },
  "system": false, "position": 3, "shared_with": [], "item_count": 12,
  "personalized": false,                // built-in views: the caller saved their own presentation
  "revision": 1, "created_at": "…", "updated_at": "…" }
```

Seeded system views (cannot be deleted, 409; their slug and `system` flag never change, every other field can):
`inbox` (`triaged_at == nil && status != "done" && status != "archived"`), `today` (not done/archived and due or
starting before tomorrow), `upcoming` (not done/archived and due or starting tomorrow or later, grouped by `due`),
`anytime` (triaged, no due or start date, not done/archived). On a system view, `layout`, `group_by`, `sort`,
`visible_fields` and `options` are per user: update-view saves them for the caller only (`personalized: true`), while
`name`, `icon`, `description`, `filter` and `position` change for everyone. A system view's revision (and ETag)
includes the caller's preference revision, so either kind of change makes an old ETag stale.
`reset-view-preferences` (`DELETE /views/{id}/preferences`) drops the caller's presentation (no change when there is
none). Custom views belong to their creator and are visible to the users in `shared_with`;
only the creator may change or delete them (409 for others). Filters are validated on write (422
`invalid_filter` with `position`); `item_count` counts the items the caller can see; `sort: relevance` is
422 on a view (it needs a search). Lists order system views first (by their position), then custom views by
`position` — the caller's own position for a view shared with them, once they ordered it — then name, then id.
Operations: `list-views` (→ `{ items }`), `get-view` (by id or slug; the caller's own view wins over a system or
shared view with the same slug), `create-view` (new views go last), `update-view` (PUT), `delete-view`,
`order-views` (`PUT /views/order` `{ "ids": [id or slug, …] }`, 1–200 custom views the caller can see, each once:
they get positions 1..n — the caller's own views for everyone who sees them, shared views for the caller only;
built-in, unknown, invisible or repeated ids are 422; returns `{ items }` as list-views), `reset-view-preferences`,
and `validate-filter`: `POST /filters/validate` `{ "filter" }` → `{ "ok": true }` or
`{ "ok": false, "message", "position" }`.

### View folders

```json
{ "id": "vfd_01…", "owner_id": "usr_01…", "parent_id": null,   // null at the top level
  "name": "Travel", "icon": "plane", "description": "", "position": 0,
  "icon_style": { "color": "location", "rotate": 0, "h_flip": false, "v_flip": false },   // see Icon style
  "shared_with": [], "share_root": false, "depth": 1,          // shared_with: owner only
  "view_count": 3,                                             // views directly inside that the caller sees
  "path": [], "subtree": { "folders": 2, "own_views": 5, "other_views": 1, "shared_out_views": 2 },
  "revision": 1, "created_at": "…", "updated_at": "…" }
```

Folders organise the views in the sidebar: a tree up to 4 levels deep (a top-level folder has `depth` 1), at most 200
folders per user, names 1–80 characters (not unique). A view's `folder_id` is the caller's own placement (null at the top
level and for built-in views, which cannot be filed). `path` (the folders above, top level first, each `{id, name, icon, icon_style}`) and `subtree` (counts at
any depth: `folders`, the caller's `own_views`, `other_views` shared with the caller and filed there, and
`shared_out_views`, the own views shared with others) come with `get-view-folder` only; `subtree` only for the owner.
Operations (`items.read`; the rest `items.write`):
`list-view-folders` (→ `{ items }` flat, in tree order), `get-view-folder`, `create-view-folder` (last among its
siblings, 201), `update-view-folder` (PUT, `If-Match` required), `delete-view-folder` (`If-Match`, 200, MCP
destructive) and `arrange-views`. Update replaces name, icon, description and `shared_with`; an omitted `parent_id` or
`position` keeps the place, `parent_id: ""` moves to the top level, and a move puts the folder last in its new parent
unless it sends a `position` that differs from the current one (a full PUT that sends the current position back does not
undo the move; the same holds for `update-view` and `folder_id`). Errors: 422 `folder_cycle` (into itself or below),
`folder_too_deep`, `too_many_folders`, `folder_not_yours`; 404 for a folder or parent that does not exist or is
not visible. By default deleting never deletes views: the subfolders and views (including views shared with the owner that
they filed there, and shared folders they placed there) move to the parent, after what is there, each with a revision
bump, change row and event. With `?delete_views=true` the folder, every folder below it and the owner's views in any of
them are deleted (each view with its own `view.delete` audit row, change row and `view.deleted` event; more than 200
views is 422 `folder_too_large` and changes nothing); views shared with the owner and shared folders they placed inside
are only moved to the parent. The response is `{ "deleted_folders", "deleted_views", "moved_folders", "moved_views" }`
(ids only, all of them ones the caller could see); the audit row `view_folder.delete` has the `mode` and the counts.

**Sharing.** A folder's `shared_with` (owner only, validated like a view's: existing users, not the owner, at most 50)
shares it with everything inside: user U sees a folder they own or one whose `shared_with`, or an ancestor's, lists
them; U sees a custom view they own, one whose `shared_with` lists them, or one whose owner filed it (`views.folder_id`)
in a folder U sees. Views a third person shared with the owner and the owner filed in the folder are the owner's own
placement and are never passed on. Moving a view or folder into a shared folder shares it; moving it out stops that.
Recipients are readers: inside a share every change is 409 (only the owner) or 422 `folder_not_yours` (filing a view,
creating a folder, arranging), and a folder they cannot see is 404. A recipient's `share_root` (a shared folder whose
parent they cannot see) is listed where they placed it — `parent_id` is their own folder or null, never the owner's —
and they may change only its `parent_id` (one of their folders, or `""`) and `position`, for themselves, through
`update-view-folder` or `arrange-views`; its ETag is the folder revision plus their placement's. Inside a share they see
the owner's structure and order, `path` stops at their own folders, `depth` counts in their tree (it can pass 4),
`shared_with` is empty and `subtree` absent. A view both shared directly and inside a share is shown once, inside it.
Changes to a shared folder, and to views inside one, are recorded with household visibility so recipients' clients
refetch; household members who are not recipients see only the id and the action, as for shared views.

**All items.** `list-items` with `folder` returns the items the caller can see that match the filter of at least one
custom view they see in that folder or any folder below it in their tree (for a recipient: the owner's views in the
share; for the owner: their views and the views shared with them that they filed there), each item once. Every filter
is compiled as the caller's (`me()` is the caller), a filter that no longer compiles is skipped, and a folder with no
views lists nothing. More than 50 views is 422 `folder_too_large`; `folder` with `view` is 422. It combines with
`filter`, `q`, `near`, `sort` and the cursor; the default sort is `created_at:desc` (never a view's).

`arrange-views` (`PUT /views/arrange`) takes `{ "folder_id": "" | "vfd_…", "folders": [ids], "views": [ids or slugs] }`
(at most 200 of each, at least one in all) and makes them the children of that folder in this order, with positions 1..n
per kind, moving any that were elsewhere, in one transaction with one `view.arrange` audit row. The caller's other
siblings in the target (their own folders and views, and views shared with them that they see there) follow the listed
ones at n+1.. in the order the lists show them (position, then name, then id); only rows whose position changes are
written. Built-in, unknown or repeated ids are 422, and the target must be one of the caller's own folders. Own views
and folders move for everyone; views shared with the caller and their share roots are filed and positioned for the
caller only; anything inside a folder shared with the caller is 422 `folder_not_yours`. It returns
`{ views, folders }` as the two list operations. `list-views` takes `folder` (a folder id, or `root`) to list the views
directly in one folder. `order-views` keeps working: positions only matter among siblings (it skips views inside a
folder shared with the caller, which keep the owner's order).

### Filter language

<!-- #region filter-language -->
expr-lang syntax (parsed with the expr-lang parser, compiled to parameterised SQL; never evaluated). Supported:
`==`, `!=`, `<`, `<=`, `>`, `>=`, `&&` / `and`, `||` / `or`, `!` / `not`, parentheses, `in` / `not in` with a list
literal, `contains`, `startsWith`, `endsWith` (case-insensitive for all of Unicode: `title contains "ąžuolas"`
matches "Ąžuolas"), `nil`. Identifiers: `title`, `body`, `status`,
`source`, `visibility`, `owner`, `created_at`, `updated_at`, `due_at`, `start_at`, `end_at`, `completed_at`,
`triaged_at`, `labels.<key>` (string, or number when compared with a number), `tags` and `mentions` (use
`"x" in tags`), `has_attachments`, `has_place`, `has_reminders`, `all_day`.
Functions: `now()`, `today()` (start of today in the configured timezone), `me()` (the caller's user id, for
`owner == me()`), `minutes(n)`, `hours(n)`, `days(n)`, `weeks(n)`; times compare with `+` / `-` durations, e.g.
`due_at < today() + days(7)`, or with RFC 3339 / `YYYY-MM-DD` string literals. A comparison with a missing value
is false, `!=` included (`due_at < now()` skips items without a due date; `labels.x != "a"` matches only items
that have `labels.x`, set to something else; `due_at != "2026-12-08"` only items with another due date). Negate
an equality for the complement: `!(labels.x == "a")` also matches items without `labels.x`. Anything else is rejected with a message and a position in UTF-16 code units.
<!-- #endregion filter-language -->

## Live changes

`GET /watch` (SSE, browser session only: tokens get 403, use list-items with `sort=updated_at:desc`) is a go-x
changefeed stream. The client says where to start:

- `?live=1`: at the newest change. The first event is `position` with `{"seq":123}`, to resume from.
- `?after=123`: with the first change after 123. Anything but a non-negative integer is a 422.

Events:

- `id: 123`, `event: change`,
  `data: {"seq":123,"at":1796720400000,"scope":"usr_…","type":"item","id":"itm_…","action":"created|updated|deleted"}`.
  `at` is in Unix milliseconds. `scope` is the user a private change belongs to, absent when everyone is told.
- `event: gap`, `data: {"after":12,"oldest":40}`: changes after 12 are no longer in the feed (it keeps 7 days), or the
  database was restored from an older backup. The client refetches everything; the stream goes on with change 40, so the
  position to resume from is 39.
- `event: end`, `data: {"reason":"unauthenticated"}`: the session is signed out, revoked or expired, or its user
  disabled. The stream closes. The reason is `error` when the session could not be checked: reconnect.

Types are lowercase words; clients ignore types they do not know. Sent today: item,
attachment, view, view_folder, label_key, person, pulse_rule, pulse_event (a new Pulse event log row, `pulse.md`), reminder
(created, updated — rescheduled, snoozed, fired — and deleted; visible like its item), notification_prefs (the
caller's own preferences changed; `id` is the user id), telegram_link (the caller's chat linked or unlinked),
push_subscription (the caller's browser subscribed, re-subscribed or unsubscribed), calendar_account (the caller's
calendar accounts) and webhook_delivery (queued, claimed, retried, delivered or dead; only to users who hold
`automations.manage` when the change is sent; pruned deliveries are not announced). A user receives
changes to objects they can see, plus changes that made an object invisible to them (an item turned private,
a view unshared) so they can drop it. The change carries no content: refetch the object (or list) it names.
A comment is sent every 25 s. The stream ends when the server shuts down; clients reconnect.

A request with neither `live=1` nor `after` gets the stream of Orbit 0.4, for tabs that were open during the
upgrade: `ready` with `{"seq":123}` first, `change` with `kind` instead of `type` and `at` as RFC 3339 text,
`reset` instead of `gap`, and no `end`. It resumes from `Last-Event-ID` or `?last_event_id=`. Do not build on it: a
later version removes it.

## Link previews

`preview-link` (`POST /links/preview`, permission `items.read`, MCP read tool `preview_link`) `{ "url" }` →

```json
{ "url": "https://example.com/tap", "final_url": "https://www.example.com/tap", "status": "ok",   // ok | failed
  "title": "Kitchen tap repair", "description": "…", "site_name": "Example",
  "image": "https://www.example.com/cover.jpg", "favicon": "https://www.example.com/favicon.png",
  "error": "",                     // failed: blocked | timeout | unreachable | http_error | not_html
  "cached": false, "fetched_at": "…", "expires_at": "…" }
```

The URL is normalised (scheme and host lower-cased, default port and fragment dropped) and must be http(s) without
credentials, ≤ 2048 characters (else 422). A cached preview is returned while fresh: 7 days for a success, 1 hour
for a failure. Otherwise the page is fetched once (concurrent requests share the fetch) through the outbound network
policy — public addresses only, every redirect (at most 5) re-checked, no environment proxy — with only
`User-Agent: orbit/<version>` and `Accept` headers (no cookies, no credentials), a 5 s limit for the whole exchange,
and at most 1 MiB of the body read. Only `text/html` and `application/xhtml+xml` responses are read. The title is
`og:title`, then `twitter:title`, then `<title>`; the description `og:description`, `twitter:description`, then
`<meta name=description>`; the site `og:site_name` (else the host without `www.`); the image `og:image` /
`twitter:image`; the favicon the first `rel=icon` (else `apple-touch-icon`); image and icon URLs are resolved
against the final URL (or `<base href>`) and kept only when http(s). Charsets: UTF-8, or Latin-1 / Windows-1252
when declared. Failures are a 200 with `status: "failed"` and a fixed reason (never the transport error); a literal
private, loopback or metadata address is `blocked` without a request or cache entry. Fetches (not cache hits) are
limited per user to `links.per_minute` (default 20; 429 `rate_limited` with `retry_after_seconds`). With
`links.previews: false` the operation is 404 `link_previews_disabled`. The cache is shared by all users; a daily job
drops expired failures and successes expired for more than 90 days (items keep showing a stale success until then).
Previews are not audited beyond the `api.write` row every token POST gets.

## Reminders, notifications, web push, Telegram

See `notifications.md`: reminder operations (`/items/{id}/reminders`, `/reminders/{id}`, snooze), the notification
outbox and preferences (`/notifications`), web push (`/push/…`), the Telegram bot (`/telegram/…`) and
`GET /integrations/status`.

## Session and auth

`GET /session` → `{ authenticated, user, permissions, limit, csrf_token, auth_config }`;
`X-CSRF-Token` on unsafe requests; sign-in by **username** and password, then TOTP; OIDC through
`/auth/oidc/start`; API tokens `orb_…` as `Authorization: Bearer`.

Authentication and the operation's permission are checked before the request body is read: an anonymous call is
401 and a caller without the permission 403 (a denied token write is audited `api.write:denied`) whatever the body
holds. A 5xx answer carries only a generic message and the `request_id`; the cause is logged server-side
(`api.internal_error` with the operation and request id).

Password guesses are rate limited per account (`auth.sign_in_rate_limit` attempts per `auth.sign_in_rate_window`, one attempt
coming back every window/limit) and per client address (four times that). An attempt is counted before the
password is checked, so concurrent guesses cannot exceed the budget; a success gives its attempt back. Sign-in,
the TOTP step, re-authentication and change-password (the current password) share the budget; over it they are
429 with `retry_after_seconds`. A TOTP code is accepted once: a code for the same or an earlier 30-second
step than the last accepted one is refused, across sessions and re-authentication. Changing a user's role and
password in one update-user is atomic (a rejected password changes nothing). A live stream (`GET /watch`) ends
within a poll interval once its session is signed out or revoked.
