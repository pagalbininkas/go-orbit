# Filter language

One expression language selects items in saved views, in `find_items` and `GET /api/v1/items?filter=`, and in a
webhook bot's `when`. This page is the short normative statement from the
[core API contract](/reference/contracts/core-api#filter-language). The [filters guide](/guide/filters) explains
every field, operator and function with examples, and lists what is rejected.

<!--@include: ../../docs/contracts/core-api.md#filter-language-->

Check an expression without saving anything with `validate_filter` (`POST /api/v1/filters/validate`). A filter
that does not compile is `422 invalid_filter` with a message and `position`.

Pulse rules use a different, evaluated expression language over events: see the
[Pulse contract](/reference/contracts/pulse#expressions).
