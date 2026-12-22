# Installing Orbit

Orbit is one static binary. It serves the API and the web UI, runs the background jobs and stores everything in one
data directory. This guide covers the binary, the container image, the reverse proxy and the listeners.
Configuration keys are in [configuration.md](configuration.md).

## 1. Build the binary

Needs Go 1.27 and pnpm 11 (Node 24 or newer).

```shell
make build          # builds the web UI, then bin/orbit (CGO disabled)
bin/orbit version
```

`make build-go` skips the web build and embeds whatever is already in `internal/webui/dist`.

## 2. Configure

```shell
cp orbit.example.yaml orbit.yaml
orbit config check
```

`orbit serve` reads `orbit.yaml` from the working directory when it exists. Use `--config FILE` or `ORBIT_CONFIG` for
another path. The settings that matter for a first install:

| Key | Set it to |
|---|---|
| `http.public_url` | The address people open, for example `https://orbit.example.com`. Cookies, CSRF origin checks, OAuth redirects and links in notifications use it. |
| `http.listen` | The address the proxy forwards to. Default `127.0.0.1:8080`. |
| `http.trusted_proxies` | The proxy's address range, so rate limits and the audit log see the real client address. |
| `database.path` | The SQLite file. Default `data/orbit.db`, relative to the working directory. |
| `storage.path` | The attachment directory. Default `data/blobs`. |
| `locale.timezone` | The IANA timezone that defines "today". Default `Europe/Vilnius`. |

Secrets (OIDC client secret, Telegram bot token, Google client secret, the secrets key) are never read from the YAML
file. Set the environment variable or the `*_file` key. See [configuration.md](configuration.md#secrets).

## 3. Create the first administrator

```shell
ORBIT_ADMIN_PASSWORD='…' orbit admin bootstrap --username you --display-name "Your Name"
```

On a new installation the command creates the database, then the user, and prints the sign-in address. It refuses when
any user exists.
Without `ORBIT_ADMIN_PASSWORD` it prompts on a terminal (twice, without echo) or reads one line from standard input.
The password is never taken from the command line.

Related commands:

```shell
orbit admin set-password --username you                          # reset a password; ends that user's sessions
orbit admin token create --username you --name ci --grants items.read --expires 90d
orbit admin token create --username you --name terraform --root  # every administrative permission
orbit admin oauth-client create --name "My assistant" --redirect-uri https://app.example.com/callback --confidential
orbit admin oauth-client list                                    # also update, rotate-secret and delete; see --help
```

`orbit admin` creates a new database but never upgrades an existing one. After you move to a new version, start the
server or run `orbit migrate` first ([upgrade.md](upgrade.md)); until then these commands refuse.

## 4. Run

```shell
orbit serve
```

`orbit serve` applies pending migrations at start. With `database.backup_before_migrate: true` (the default) it
first writes `<database.path>.pre-<version>.bak`. `orbit migrate` applies migrations and exits.

Orbit stops cleanly on `SIGTERM` or `SIGINT` and gives in-flight requests `http.shutdown_timeout` to finish.

A systemd unit:

```ini
[Unit]
Description=Orbit
After=network-online.target

[Service]
User=orbit
WorkingDirectory=/var/lib/orbit
Environment=ORBIT_CONFIG=/etc/orbit/orbit.yaml
EnvironmentFile=-/etc/orbit/orbit.env
ExecStart=/usr/local/bin/orbit serve
Restart=on-failure
NoNewPrivileges=true
ProtectSystem=strict
ReadWritePaths=/var/lib/orbit

[Install]
WantedBy=multi-user.target
```

## The data directory

Everything Orbit writes lives beside the database and under `storage.path`:

| Path (defaults) | Contents |
|---|---|
| `data/orbit.db`, `-wal`, `-shm` | The SQLite database in WAL mode. |
| `data/orbit.secret-key` | The generated key that seals stored secrets. Only present when `secrets.key` and `secrets.key_file` are unset. Mode 0600. |
| `data/blobs/` | Attachment files and thumbnails. |
| `data/orbit.db.pre-<version>.bak` | The copy made before a migration. |

Back up all of it with `orbit backup` ([backup.md](backup.md)). The database without the secret key cannot decrypt
webhook secrets, calendar credentials or the web push key.

Keep the directory on a local file system. SQLite in WAL mode does not work reliably on network file systems. Orbit
creates the generated key file with a hard link: if the file system has none, set `secrets.key` or `secrets.key_file`.

## Docker

The image is built from [`deploy/Dockerfile`](../../deploy/Dockerfile): a static binary on distroless, running as
user 65532, with `/data` as the volume and working directory.

```shell
make docker        # builds ghcr.io/aurimasniekis/orbit:dev
```

Create the administrator, then start the server:

```shell
docker run --rm -i -v orbit-data:/data -e ORBIT_ADMIN_PASSWORD \
  ghcr.io/aurimasniekis/orbit:dev admin bootstrap --username you

docker run -d --name orbit --restart unless-stopped \
  -p 127.0.0.1:8080:8080 \
  -v orbit-data:/data \
  -e ORBIT_HTTP_PUBLIC_URL=https://orbit.example.com \
  -e ORBIT_HTTP_TRUSTED_PROXIES=172.17.0.0/16 \
  -e ORBIT_STORAGE_PATH=/data/blobs \
  ghcr.io/aurimasniekis/orbit:dev
```

The image sets these defaults:

| Variable | Value in the image |
|---|---|
| `ORBIT_HTTP_LISTEN` | `:8080` |
| `ORBIT_HTTP_MANAGEMENT_LISTEN` | `127.0.0.1:9090` (inside the container) |
| `ORBIT_DATABASE_PATH` | `/data/orbit.db` |
| `ORBIT_STORAGE_PATH` | `/data/blobs` |

Notes:

- The image sets `ORBIT_STORAGE_PATH=/data/blobs`, so attachments sit beside the database in the volume. Pass the
  same value to every command, because `backup` and `restore` read it too.
- To use a YAML file, mount it read-only and set `ORBIT_CONFIG`:
  `-v ./orbit.yaml:/etc/orbit/orbit.yaml:ro -e ORBIT_CONFIG=/etc/orbit/orbit.yaml`.
- Mount secrets as files and point the `*_file` keys at them, for example
  `-v ./telegram-token:/run/secrets/telegram:ro -e ORBIT_TELEGRAM_BOT_TOKEN_FILE=/run/secrets/telegram`.
- The image has a health check: `orbit healthcheck` probes `http://127.0.0.1:9090/readyz` inside the container.
- The image has no shell. Run one-off commands as a new container on the same volume, as with `admin bootstrap`
  above, and with the server's configuration and image. An `admin` command from a newer image does not upgrade the
  database: if the upgrade is still to do, it refuses until the new version has started or `migrate` has run
  ([upgrade.md](upgrade.md)).

## Reverse proxy with TLS

Orbit does not terminate TLS. Put a proxy in front of it and set `http.public_url` to the HTTPS address. Several
features need a public HTTPS address: web push on iOS, the Telegram webhook mode, OIDC and Google Calendar callbacks.

The proxy must:

- forward to `http.listen` and keep the `Host` header;
- send `X-Forwarded-For`, and be listed in `http.trusted_proxies` (the client address, used for rate limits and the
  audit log, is the right-most entry that a trusted proxy did not add);
- not buffer `GET /api/v1/watch` (a server-sent event stream that stays open);
- allow request bodies up to `storage.max_upload_bytes` (100 MiB by default) on `POST /api/v1/attachments`.

Never list a range that clients can connect from in `http.trusted_proxies`, and never `0.0.0.0/0` or `::/0`. Orbit
believes the `X-Forwarded-For` of every listed address, so such a client chooses its own address and can avoid the
sign-in limits (the audit log records the forged address too). Orbit warns at start (`http.trusted_proxies_any`)
about a `/0` range.

Caddy:

```caddyfile
orbit.example.com {
	reverse_proxy 127.0.0.1:8080
}
```

nginx:

```nginx
server {
    listen 443 ssl;
    server_name orbit.example.com;
    # ssl_certificate and ssl_certificate_key go here.

    client_max_body_size 100m;

    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    }

    location /api/v1/watch {
        proxy_pass http://127.0.0.1:8080;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_buffering off;
        proxy_read_timeout 1h;
    }
}
```

With the proxy on the same host:

```yaml
http:
  listen: "127.0.0.1:8080"
  public_url: "https://orbit.example.com"
  trusted_proxies: ["127.0.0.1/32"]
```

Keep `auth.cookie_secure: true` (the default). With it, the session cookie is `__Host-orbit_session` and browsers
send it over HTTPS only. Turn it off only for plain-HTTP loopback development.

### The public URL

`http.public_url` must be exactly what the browser shows, scheme and port included. Orbit uses it for:

- the CSRF origin check on every state-changing browser request;
- the OIDC redirect (`<public_url>/api/v1/auth/oidc/callback`) and the Google Calendar redirect
  (`<public_url>/api/v1/calendar/google/callback`);
- the Telegram webhook address (`<public_url>/api/v1/telegram/webhook`) and the "Open in Orbit" links;
- the web push contact, when `push.subject` is empty and the URL is HTTPS.

If sign-in works but every change answers 403, the browser's origin does not match `http.public_url`.

## The management listener

`/metrics` (Prometheus), `/healthz` (liveness) and `/readyz` (readiness) are served without authentication on a
separate listener, `http.management_listen`, default `127.0.0.1:9090`. Keep it on loopback or a private network and
do not route it through the public proxy.

```shell
orbit healthcheck                                    # probes http://127.0.0.1:9090/readyz, prints "ok"
orbit healthcheck --url http://10.0.0.5:9090/readyz
```

Setting `http.management_listen` to an empty string serves the three paths on the main listener instead. The demo
does this. On a public instance that would expose the metrics, so keep the separate listener.

### `/readyz`

The status code is 200 while Orbit can serve and 503 when it cannot. The body names each check:

```json
{
  "status": "degraded",
  "checks": [
    {"name": "database", "status": "ok", "required": true, "duration_ms": 0.08},
    {"name": "pulse", "status": "degraded", "required": false, "code": "check_failed", "duration_ms": 0.01}
  ],
  "checked_at": "2026-12-22T09:00:00Z"
}
```

- `status`: `ready` or `degraded` (200); `failed`, `starting` or `stopping` (503). `checks` is empty while starting or
  stopping.
- A check's `status`: `ok`, `degraded` (an optional check failed) or `failed` (a required one did). A check that did
  not pass has a short `code`; the error itself is in the log (`health check failed` or `health check degraded`).
- A result is reused for up to one second.

The `pulse` check is there when Pulse is enabled. A Pulse outage is reported but does not stop Orbit: events wait in
the outbox.

### Metrics

| Metric | Labels |
|---|---|
| `orbit_http_requests_total` | `route`, `method`, `code` (status class: `2xx`, `4xx`, …) |
| `orbit_http_request_duration_seconds` | `route`, `method` |
| `orbit_http_inflight_requests` | |
| `orbit_jobs_total` | `job`, `result` (`ok`, `error`, `canceled`, `timeout`) |
| `orbit_job_duration_seconds` | `job` |
| `orbit_job_last_success_timestamp_seconds` | `job` |
| `orbit_ready` | 1 while serving, 0 once shutdown begins |
| `orbit_build_info` | `version`, `revision`, `goversion` |
| `orbit_errors_total` | `kind` |
| `orbit_auth_events_total` | `kind`, `outcome` |
| `orbit_mcp_tool_calls_total` | `tool`, `outcome` |
| `orbit_events_published_total` | `outcome` |
| `orbit_events_pending`, `orbit_events_failed` | |

The Go runtime (`go_*`), process (`process_*`) and scrape handler (`promhttp_*`) metrics are exported too.

## Upgrading

Take a backup, replace the binary or the image, and start it: migrations apply at start. The steps, the automatic
copy made before a migration and how to go back are in [upgrade.md](upgrade.md).

## Next

- [security.md](security.md): two-factor authentication, OIDC, tokens, outbound network policy.
- [backup.md](backup.md) and [upgrade.md](upgrade.md): backups, restores and new versions.
- [mcp.md](mcp.md): connect an assistant.
- [pwa-ios.md](pwa-ios.md): install on an iPhone and enable push.
