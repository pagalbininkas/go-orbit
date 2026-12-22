# The filter language

One expression language selects items everywhere: saved views, `find_items` and `GET /api/v1/items?filter=`, and a
webhook persona's `when`. An expression is true or false for each item.

```text
status != "done" && labels.project == "home" && due_at < today() + days(7)
```

The syntax is that of [expr-lang](https://expr-lang.org). Orbit does not evaluate the expression: it parses it and
translates a fixed subset to a parameterised SQL `WHERE` clause. Anything outside the subset is rejected with a
message and a position, never run as a slow scan. An expression is at most 2000 bytes.

Check an expression without saving anything with `validate_filter` (`POST /api/v1/filters/validate`). The Edit
View drawer does this as you type.

Pulse rules use a different, evaluated expression language over events. See
[`contracts/pulse.md`](../contracts/pulse.md).

## Fields

| Field | Type | Notes |
|---|---|---|
| `title` | text | |
| `body` | text | The Markdown notes. |
| `status` | text | `open`, `in_progress`, `done`, `archived`. Any other value is rejected. |
| `source` | text | `user`, `mcp`, `pulse`, `telegram`, `api`. |
| `visibility` | text | `private`, `household`. |
| `owner` | user id | Compare with `==` or `!=` only, usually to `me()`. |
| `created_at`, `updated_at` | time | Always set. |
| `due_at`, `start_at`, `end_at` | time | May be missing (`nil`). |
| `completed_at` | time | Set while the status is `done`. |
| `triaged_at` | time | `nil` while the item is in the Inbox. |
| `labels.<key>` | text or number | One label. Text when compared with text, a number when compared with a number. `labels["key"]` is the same. |
| `tags` | set | Use `"x" in tags`. |
| `mentions` | set | Use `"handle" in mentions`. |
| `has_attachments` | boolean | The item has at least one file. |
| `has_place` | boolean | The item has a place. |
| `has_reminders` | boolean | The item has at least one reminder, in any state. |
| `all_day` | boolean | |

## Operators

| Operator | Works on | Notes |
|---|---|---|
| `==`, `!=` | every field | See [missing values](#missing-values-and-) for `!=`. |
| `<`, `<=`, `>`, `>=` | times, numbers, text | |
| `&&` or `and`, `\|\|` or `or`, `!` or `not`, `( )` | booleans | |
| `in [..]`, `not in [..]` | text fields, `labels.<key>` | The list is a literal of all text or all numbers. |
| `"x" in tags`, `"x" not in tags` | `tags`, `mentions` | The left side is a text literal. A leading `#` or `@` is ignored. |
| `contains`, `startsWith`, `endsWith` | text fields, `labels.<key>` | Case-insensitive for all of Unicode: `title contains "ąžuolas"` matches "Ąžuolas". |
| `+`, `-` | a time and a duration | `today() + days(7)`, `now() - hours(2)`. |
| `nil` | fields that may be missing | `due_at == nil`, `labels.trip != nil`. |

## Functions

| Function | Value |
|---|---|
| `now()` | The current time. |
| `today()` | The start of today in `locale.timezone`. |
| `me()` | The caller's user id. |
| `minutes(n)`, `hours(n)`, `days(n)`, `weeks(n)` | A duration. |

Times also compare with string literals: an RFC 3339 time (`"2027-03-01T09:00:00Z"`) or a date (`"2027-03-01"`).

## Missing values and `!=`

A comparison with a missing value is **false**. That includes `!=`.

| Expression | Matches |
|---|---|
| `due_at < now()` | Items that have a due time in the past. Items without a due time do not match. |
| `labels.urgency == "low"` | Items whose `urgency` is `low`. |
| `labels.urgency != "low"` | Items that **have** an `urgency` label set to something else. Items without the label do not match. |
| `!(labels.urgency == "low")` | Every item except those with `urgency=low`, **including** items without the label. |
| `labels.urgency == nil` | Items without the label. |
| `labels.urgency != nil` | Items with the label, whatever its value. |
| `due_at != "2026-12-08"` | Items with another due date. Items without one do not match. |

So `!=` means "has a value, and it is different". To get the complement of an equality, negate it: `!(x == y)`.

The filter builder's "is not" on a label writes `labels.x != "v"`, so it leaves unlabelled items out. Switch to the
Expression tab and write `!(labels.x == "v")` to include them.

Tags and booleans have no missing state: `!("bulk" in tags)` and `"bulk" not in tags` both match items without
the tag.

## Examples

Status and triage:

```text
status == "open"
status in ["open", "in_progress"]
status not in ["done", "archived"]
triaged_at == nil && status != "done" && status != "archived"
not (status == "done" or status == "archived") and labels.project == "work"
```

The fourth line is the built-in Inbox.

Dates:

```text
due_at < today() + days(1) && status != "done"
due_at >= today() && due_at < today() + weeks(1)
due_at < now() && status in ["open", "in_progress"]
due_at > now() + minutes(90)
due_at == nil && start_at == nil && triaged_at != nil
start_at >= "2027-03-01" && start_at < "2027-03-15"
completed_at > now() - days(7)
due_at < today() - days(30) && status == "open"
all_day && due_at >= today()
```

In order: due today or overdue; due this week; overdue; due more than 90 minutes from now; triaged with no date
(Anytime); starting in the first half of March 2027; completed in the last 7 days; open and more than 30 days
overdue; all-day items from today on.

Labels:

```text
labels.project == "home"
labels.urgency in ["high", "medium"]
labels.urgency != "low"
!(labels.urgency == "low")
labels.trip != nil
labels.project == nil
labels.qty >= 2
labels.project contains "ho"
```

Tags, mentions and text:

```text
"groceries" in tags
"groceries" in tags && !("bulk" in tags)
"partner" in mentions
title contains "passport"
title startsWith "Call" || body contains "phone"
title endsWith "?"
```

Attachments, places, reminders:

```text
has_attachments && !has_reminders
has_place && status != "done"
```

People and sources:

```text
owner == me()
owner != me() && visibility == "household"
created_at > now() - hours(24) && source == "mcp"
source in ["pulse", "telegram"] && triaged_at == nil
```

Every example above was checked against `POST /api/v1/filters/validate`.

## What is rejected

| Expression | Answer |
|---|---|
| `title matches "^a"` | Regular expressions are not supported; use `contains`, `startsWith` or `endsWith`. |
| `len(tags) > 0` | Unknown function. Only the functions in the table above exist. |
| `labels == "home"` | Use `labels.<key>`. |
| `priority == "high"` | Unknown field. Custom fields are labels: `labels.priority == "high"`. |
| `status == "finished"` | Not one of the status values. |
| `due_at ? 1 : 2`, `tags[0]`, `{a: 1}`, `title?.x` | Conditionals, indexing, map literals and optional chaining are not supported. |

A rejected filter is `422 invalid_filter` with a message and `position`, an offset into the expression in
UTF-16 code units (what JavaScript string indexes use).

## Sorting and other narrowing

Sorting is not part of the expression. A view has a `sort`, and list calls take `sort=field:asc|desc` with the
fields `created_at`, `updated_at`, `due_at`, `start_at`, `title`, `sort_key`, `labels.<key>`, `distance` (with
`near`) and `relevance` (with `q`). Enum label keys sort by the order of their values, number keys numerically.

Full-text search (`q`), location (`near`) and a view (`view`) combine with `filter` in `find_items` and
`GET /api/v1/items`. See [mcp.md](mcp.md#find_items) and [`contracts/core-api.md`](../contracts/core-api.md).
