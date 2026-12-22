# Pulse rules, event log and status

Orbit publishes its own events to Pulse (catalog: `events.md`) and consumes other systems' events through
**rules**. A rule subscribes to a subject filter and, for each event whose `when` expression is true, creates an
item or changes one for the rule's owner. All operations need the `automations.manage` permission; rules,
log entries and status are the caller's own (`404` for someone else's rule).

Operator setup (client grants, config keys): `docs/guides/pulse.md`.

## Operations

| Operation | Method and path | MCP | Notes |
|---|---|---|---|
| list-pulse-rules | `GET /pulse/rules` | read | your rules, oldest first |
| get-pulse-rule | `GET /pulse/rules/{id}` | read | `ETag: "r<revision>"` |
| create-pulse-rule | `POST /pulse/rules` | write | `201`; `422 invalid_expression` with positions |
| update-pulse-rule | `PUT /pulse/rules/{id}` | write | full replacement; `If-Match` required (`428` without, `412` stale) |
| delete-pulse-rule | `DELETE /pulse/rules/{id}` | destructive | `204`; the log rows stay until pruned |
| dry-run-pulse-rule | `POST /pulse/rules/dry-run` | read | writes nothing |
| list-pulse-events | `GET /pulse/events` | read | `?rule_id=&outcome=&limit=&cursor=`, newest first |
| get-pulse-event | `GET /pulse/events/{id}` | read | adds the stored payload |
| get-pulse-status | `GET /pulse/status` | read | connection, consumers, outbox |

Every rule write is audited (`pulse_rule.create|update|delete`), appears in the change feed (kind
`pulse_rule`) and publishes `orbit.pulse_rule.{created,updated,deleted}.v1`, in the same transaction.

## Rule

```jsonc
{
  "id": "rul_01…",
  "owner_id": "usr_01…",            // items are created and changed for this user (the creator)
  "name": "Review requests",
  "description": "",
  "enabled": true,
  "subject": "evt.github.pr.>",     // Pulse subject filter
  "when": "payload.requested_reviewer == \"me\"",   // boolean expression; "" = always
  "action": "create_item",          // create_item | update_item
  "target": { "by": "label", "label_key": "tracking", "expr": "payload.tracking" },  // update_item only
  "fallback_create": false,         // update_item: create when no target is found (needs a title field)
  "fields": { "title": "\"Review: \" + payload.pull_request.title" },               // item field -> expression
  "durable_name": "orbit-rules-3f9c0a1b2c4d",       // durable consumer name for this subject (see the guide)
  "created_at": "…", "updated_at": "…", "revision": 1
}
```

- **subject** must start with `evt.`; tokens are `a-z 0-9 _ -`, `*` matches one token and a final `>` one or
  more. The second token (the domain) must be a literal other than `orbit`: a rule can never match Orbit's own
  `evt.orbit.>` events (`evt.>` and `evt.*.…` are rejected). Without a final `>` the filter needs at least
  `evt.<domain>.<entity>.<action>`.
- **fields** keys: `title`, `body`, `status`, `labels` (object), `tags` (list), `mentions` (list), `due_at`,
  `start_at`, `end_at` (a time, RFC 3339 text or unix seconds or milliseconds), `all_day`, `place` (text or
  `{name, address, lat, lng}`), `visibility`, `triaged` (bool). A field whose expression yields `nil` is left
  unset. `create_item` (and `fallback_create`) needs `title`.
- **target.by**: `item_id` (the expression yields an item id), `source_event_id` (the id of the Pulse event that
  created the item), `label` (the value of `label_key` on the item, a correlation key). The newest item the
  owner can see wins.
- Expressions compile when the rule is saved: a problem answers `422` with code `invalid_expression` and
  `expressions: [{field, message, position, line, column}]` (`field` is `when`, `target` or
  `fields.<name>`; `position` in UTF-16 code units). Other problems are `422 validation_failed`.
- Compiled programs are cached per rule id and revision and swapped in atomically after a save; an event is
  handled by the rule set that was current when it arrived.

## Expressions

expr-lang over the received event:

| Name | Type | |
|---|---|---|
| `subject` | string | `evt.github.pr.review_requested` |
| `tokens` | list of string | the subject split on `.` |
| `type` | string | CloudEvents type, e.g. `github.pr.review_requested.v1` |
| `source` | string | the publishing client |
| `id` | string | the event id |
| `time` | time | event time (`time + duration("24h")` works) |
| `payload` | any | the body parsed as JSON; text when it is not JSON |

Helpers: `default(v, fallback)` (fallback when `v` is nil or `""`), `json(v, "a.b[0].c")` (nil when a step is
missing), `parseTime(v)` / `parseTime(text, layout)` (RFC 3339, `YYYY-MM-DD`, date-time without zone as UTC,
unix seconds or milliseconds; Go layouts), `formatTime(t, layout)`, `unix(t)`, `truncate(text, n)` (runes),
`slug(text)` (tag-safe: `a-z 0-9 _ -`, at most 48).

Pure builtins are available (`len`, `filter`, `map`, `any`, `all`, `count`, `upper`, `lower`, `trim`, `split`,
`replace`, `join`, `hasPrefix`, `duration`, `keys`, `values`, `first`, `last`, `int`, `string`, …). There is no
`now`, `date`, `timezone`, `fromJSON`, `fromBase64` or `repeat`, and no I/O of any kind.

Limits: 4096 characters and 256 syntax nodes per expression; regular expression literals up to 256
characters (dynamic patterns are rejected); `matches` reads at most 64 KB of text (longer text is a runtime error:
shorten it first with `truncate()`); at most 10 000 loop steps per evaluation (each iteration of `map`, `filter`,
`count`, `all`, `reduce`, … and each `matches` is a step; more is a runtime error); a memory budget of 200 000 VM
units per evaluation (it also bounds range lengths); 100 ms per evaluation, counted from when it gets an evaluation
slot. 8 evaluations run at once for live events (an event that waits more than 100 ms for a slot is retried, never
failed) and 2 more for dry runs, so previews cannot hold up live rules. An evaluation past its time is stopped at
its next loop step and its slot freed. A runtime error or a timeout is a permanent error for that event.

## Handling an event

For each enabled rule whose subject matches:

1. If the rule already handled this event id → `duplicate` (acknowledged, nothing changes).
2. The owner must still exist, be enabled and hold `automations.manage`; otherwise → `error`.
3. `when` false → `skipped`.
4. Fields are computed; a failure → `error` with the field and position.
5. `create_item`: an item with `source: "pulse"`, untriaged (Inbox) unless `triaged` is true, and
   `source_meta: {event_id, rule_id, subject, type, event_source}`. `update_item`: the target is found and patched
   (labels merged, tags and mentions added, other present fields replaced); no target and no
   `fallback_create` → `skipped`.
6. The item write and the log row (`matched`) commit in one transaction, audited as the owner with `via: pulse`.

Idempotency: one non-duplicate log row per (rule, event id), enforced by a unique index; a created item also
gets `source_event_id = pulse:<rule id>:<event id>`. Redelivery never duplicates while the log row is kept (see
pruning). Permanent errors (expressions, validation, a missing owner) are logged and acknowledged as terminal;
transient ones (database busy, evaluator busy) are left for Pulse to redeliver.

When Pulse is disabled, or the connection or creds are missing, nothing is consumed: rules can still be created,
edited and dry-run, and status says `not_connected`.

## Event log

```jsonc
{
  "id": "pev_01…", "rule_id": "rul_01…", "event_id": "01J…", "subject": "evt.github.pr.review_requested",
  "type": "github.pr.review_requested.v1", "source": "github-bridge", "event_time": "…",
  "outcome": "matched",            // matched | skipped | error | duplicate
  "action": "created",             // created | updated | "" (not matched)
  "item_id": "itm_01…", "error": "", "received_at": "…",
  // get-pulse-event only:
  "payload": "{…}", "payload_truncated": false
}
```

The payload is kept up to `events.pulse.log_payload_bytes` (default 16 KiB; `0` keeps none). A prune job keeps
the newest `events.pulse.log_keep` rows (default 1000). New rows appear on `GET /watch` as type `pulse_event` for
the owner.

## Dry run

`POST /pulse/rules/dry-run` with a rule (`rule_id`, or a draft `rule` in the create shape) and an event (a
pasted `event: {subject, id?, type?, source?, time?, payload}`, or `event_log_id` of a logged event whose payload
was not truncated). Nothing is written.

```jsonc
{
  "subject_match": true,
  "when": true,                     // null without a when, or when it failed
  "when_error": null,
  "fields": { "title": { "value": "Review: Fix login" }, "due_at": { "value": null, "error": { "message": "…", "position": 12 } } },
  "target": { "value": "1Z9", "found": true, "item_id": "itm_01…" },   // update_item
  "outcome": "would_create",        // would_create | would_update | skipped | error | no_match
  "reason": "",
  "item": { "title": "Review: Fix login", "labels": { "source": "github" }, "triaged": false, "source": "pulse", … },
  "expressions": [],                // draft compile problems with positions
  "already_handled": false          // the saved rule already handled this event id
}
```

For `update_item` the `item` is the target as it would be after the change. `item.validation_error` says why
saving would fail.

## Status

`GET /pulse/status`:

```jsonc
{
  "enabled": true, "state": "connected", "connected": true,
  "server": "pulse.example.net",    // host only
  "client_name": "orbit",           // events.pulse.source
  "include_body": false,
  "last_error": "", "last_error_at": null,      // redacted: no creds, paths or tokens
  "consumers": [{ "filter": "evt.github.pr.>", "durable_name": "orbit-rules-3f9c0a1b2c4d", "rules": ["rul_01…"],
                  "running": true, "pending": 0, "ack_pending": 0, "error": "" }],
  "outbox": { "pending": 0, "published": 12, "failed": 0 },
  "rules": { "total": 3, "enabled": 2, "broken": {} }
}
```

`GET /integrations/status` reports Pulse `connected` only when the shared connection is up and the last outbox
drain succeeded.

## Worked example: a GitHub review request becomes an item

A bridge publishes `evt.github.pr.review_requested` with type `github.pr.review_requested.v1` and a body like
`{"requested_reviewer": "me", "repository": "Owner/Repo", "pull_request": {"title": "Fix login", "html_url":
"https://github.com/owner/repo/pull/7"}}`.

```json
{
  "name": "Review requests",
  "subject": "evt.github.pr.>",
  "action": "create_item",
  "when": "type == \"github.pr.review_requested.v1\" && payload.requested_reviewer == \"me\"",
  "fields": {
    "title":  "\"Review: \" + payload.pull_request.title",
    "body":   "payload.pull_request.html_url",
    "labels": "{\"source\": \"github\", \"repo\": slug(payload.repository), \"url\": payload.pull_request.html_url}",
    "tags":   "[\"review\"]",
    "due_at": "time + duration(\"24h\")"
  }
}
```

The item is `Review: Fix login` in the Inbox with labels `source=github`, `repo=owner-repo` and the PR URL, tag
`review`, due a day after the event, `source: "pulse"`. A redelivery of the same event id is logged as
`duplicate` and creates nothing.

## Worked example: a delivered package closes its item

A shop publishes `evt.shop.package.shipped` (`{"tracking": "1Z9", "item": "Boots"}`) and later
`evt.shop.package.delivered` (`{"tracking": "1Z9"}`). One rule creates the item with the tracking number as a
correlation label; a second one finds it by that label:

```json
{ "name": "Shipped", "subject": "evt.shop.package.shipped", "action": "create_item",
  "fields": { "title": "\"Package: \" + payload.item", "labels": "{\"tracking\": payload.tracking}" } }
```

```json
{ "name": "Delivered", "subject": "evt.shop.package.delivered", "action": "update_item",
  "target": { "by": "label", "label_key": "tracking", "expr": "payload.tracking" },
  "fields": { "status": "\"done\"", "tags": "[\"delivered\"]", "triaged": "true" } }
```

The delivered event marks the item done, adds the tag and takes it out of the Inbox (`action: updated`). A
delivery for an unknown tracking number is `skipped` ("no item …"); set `fallback_create` (with a `title`
field) to create one instead.
