# AGENTS.md — working in go-orbit

Orbit is a personal life-capture app (tasks, reminders, groceries, travel, notes, ideas): one Go binary on SQLite
with an embedded React UI, and an MCP server with full parity with the UI.

**Read first:** `docs/README.md` is the index, contracts are in `docs/contracts/` (`core-api.md`, `parse.md`,
`notifications.md`, `people.md`, `pulse.md`, `calendar.md`, `events.md`), durable decisions in `docs/DECISIONS.md`,
the visual system in `docs/design/DESIGN.md`.

## Ground rules
- Work on a branch and open a pull request against `main`; never push to `main` directly.
- **Truthful status.** Do not claim a capability works without a recorded check. What Orbit does not do is listed
  in `README.md` ("Known limits"); keep that list honest.
- **Every mutation** goes through a service: validate → `If-Match` → write → audit → change feed → outbox, in
  one transaction. HTTP handlers only translate; MCP reaches services through the same HTTP operations.
- **Every API operation** is an `api.Op` with one permission and an MCP class (`MCPRead`, `MCPWrite`,
  `MCPDestructive`), or `MCPNone` when it must stay browser-only (auth, raw uploads, SSE, push subscribe, Telegram
  link codes, persona secret rotation). Tests fail on an operation without a permission.
- **Secrets never leave the secret path.** Not in logs, errors, events, metric labels, audit details, MCP
  responses or argv.
- **Outbound requests to user-supplied addresses** go through `internal/platform/netpolicy`. No bare `http.Client`.
- **Offline tests.** No network in tests; use fakes and fixtures.
- **Not an MVP UI.** No unstyled inputs, no hover-only actions, every screen works at 390 px wide and in the
  installed iOS PWA.

## Layout
- `cmd/orbit`: commands (`serve`, `demo`, `admin`, `mcp`, `config`, `migrate`, `backup`, `restore`, `healthcheck`,
  `openapi`). Extra commands register in `extraCommands`.
- `internal/app`: wiring. Feature slices are the **explicit ordered `features` list in `wire.go`** (`core`, `notify`,
  `people`, `calendar`, `pulse`, `links`); each names the slices it `needs`, and `checkFeatureOrder` rejects a wrong
  order. No `init()` registration. A slice's `wire` function adds its service, its operations (`registrars`) and
  its browser routes; with a nil `App` it only registers operations, for OpenAPI generation.
- `internal/api` (operation registry, errors, middleware), `internal/httpapi` (handlers), `internal/mcp` (tools
  generated from the registry).
- Services: `items`, `labels`, `views`, `attachments`, `people`, `webhooks`, `reminders`, `notify`, `push`,
  `telegram`, `calendar`, `rules` (Pulse rules), `events` (outbox, Pulse connection), `links`, `changes`, `audit`.
- `internal/query` (filter → SQL), `internal/parse` (capture grammar; vectors in `testdata/parse-vectors.json`).
- `internal/auth`, `internal/authapi`; `internal/platform` (`ids`, `netpolicy`, `ratelimit`, `reqmeta`,
  `secretbox`); `internal/store`, `internal/config`, `internal/obs`, `internal/ops` (backup).
- Tests: `internal/acceptance` (black-box, `apptest.Start`), `internal/pulsetest` (embedded NATS), `web/e2e`.
- `web`: the React UI, built into `internal/webui/dist` and embedded.
- `site`: the documentation website (VitePress, `make site`). Its pages include files from `docs/`,
  `README.md` and `CHANGELOG.md` instead of copying them, and `site/reference/api.md` is generated from
  `api/openapi.yaml` at build time. `site/.vitepress/config.mts` maps the relative links between docs to site pages.

## Conventions
- Shared building blocks come from `github.com/aurimasniekis/go-x` modules, tagged versions only (no `replace`, no
  pseudo-versions): clock, ulid, backoff, ratelimit, spa, cli, auth/password, auth/otp, logger, netpolicy, redact,
  sqlitedb, sqlmigrate, jobs, httpmw, httpserver, health, metrics, keyring, sqlkeystore, apperr, humakit, mcpserver,
  outbox, changefeed (with pubsub and sse).
- A new column for a secret that must be read back needs a `Field` in `internal/platform/secretbox/fields.go`; seal and
  open it with `secretbox.Box`, never store it in the clear.
- Go 1.27, stdlib first; tests with stdlib `testing`, table-driven `t.Run`, `httptest`, fake clock,
  `apptest.Start`. No testify, cobra, ORM or sqlc.
- Migrations: append-only `migrations/main/<17-digit timestamp>_<snake>_up.sql`; never edit a shipped one.
  Tables are `STRICT`; timestamps are INTEGER unix milliseconds UTC; mutable rows carry `revision`.
- Write transactions run through `store.DB.Tx` and take `*store.Tx` (or `store.Execer`); never `BeginTx` on the writer.
  The exception is go-x sqlmigrate (`Up`, `ImportLegacy`), which begins a plain transaction; that is harmless because
  its first statement writes, so it waits for the lock.
  The function runs again when SQLite is busy: reset every captured result at its top and log in `tx.AfterCommit`.
  `internal/store/storetest` makes commits fail as busy.
- IDs: prefixed ULIDs from `internal/platform/ids` (prefixes are public contract).
- API: huma operations under `/api/v1`, errors are problem+json (`api.Errorf` and its `With…` methods; a new code goes in the
  table of `internal/api/errors_test.go`), cursor
  pagination, `ETag`/`If-Match`.
- Generated files, each drift-tested; never hand-edit: `api/openapi.yaml` and `web/src/lib/api/schema.gen.ts`
  (`make gen`), `orbit.example.yaml` and `.env.example` (`make gen-config`), `docs/reference/mcp-tools.md`
  (`go test ./internal/mcp -update`), `docs/contracts/events.md` (`go test ./internal/app -run Catalog -update`).
- A new config key needs a `desc` tag and validation in `internal/config`; a secret is env or `*_file` only.
- UI: hand-owned components on Radix + Tailwind v4, themed only through semantic tokens in
  `web/src/styles/tokens.css`; TanStack Router (file routes) / Query / Store / Form / Table; lucide icons
  at `strokeWidth={1.75}`. Global keys go through `useShortcut` (`web/src/lib/shortcuts.ts`); update
  `docs/reference/keyboard-shortcuts.md` with them.
- Docs: plain, precise English; every command and config key shown must exist. Update the guide in `docs/guides/`
  when behaviour changes.
  A new file under `docs/` needs a one-line include page in `site/`, an entry in the link tables and the sidebar of
  `site/.vitepress/config.mts`, and a row in `docs/README.md`. Screenshots live in `site/public/screenshots/` and are
  shown from the guides as plain images; `make site` fails on a dead link or a missing or unused screenshot.
- Commits: Conventional Commits.
