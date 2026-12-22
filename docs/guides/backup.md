# Backup and restore

`orbit backup <file>` takes a consistent snapshot while the server runs. `orbit restore <file>` puts one back while
the server is stopped. Both read the same configuration as `serve` (`--config`, `--set`, `ORBIT_*`), so they find
the database (`database.path`), the attachment files (`storage.path`) and the secret key.

## What a backup contains

| Path | Contents |
|---|---|
| `<file>` | The SQLite database (an online backup: consistent, no need to stop the server). |
| `<file>.json` | Manifest: server version, schema version, size, SHA-256, and what the companions hold. |
| `<file>.secret-key` | The generated secrets key (`orbit.secret-key` beside the database), mode 0600. |
| `<file>.blobs/` | The attachment files (and thumbnails) the snapshot references, in the store's layout. |

The secrets key seals webhook signing secrets and headers, calendar credentials, the web push key and authenticator
secrets. **Without the key Orbit does not start on a restored database**
([a lost secrets key](security.md#a-lost-secrets-key)), so keep `<file>.secret-key` as private as the database and store it
together with it.

When the key comes from configuration (`secrets.key` or `secrets.key_file`), it is not in the data directory and
the backup does not copy it. The manifest says `"secret_key": "external"` and the command prints a NOTE: back that
key up where you keep it. With no key yet (a server that never started) the manifest says `"absent"`.

Attachment files deleted between the snapshot and the copy are listed under `blobs.missing` in the manifest and
reported as a warning. Files no row references (leftovers of a crash) are not copied.

```sh
orbit backup /backups/orbit-2026-12-08.db
# backup written to /backups/orbit-2026-12-08.db (schema 20261212040000000, 2097152 bytes, sha256 …)
# secret key copied to /backups/orbit-2026-12-08.db.secret-key (keep it as private as the database)
# attachments: 214 files (512000000 bytes) copied to /backups/orbit-2026-12-08.db.blobs
```

The destination and its companions must not exist yet.

### Not in a backup

- The configuration: `orbit.yaml`, `.env` and environment variables.
- Operator secrets that live outside the database: the OIDC client secret, the Telegram bot token and webhook
  secret, the Google client secret, the Pulse `.creds` file, and a secrets key that you supply yourself.

Keep those where you keep your other deployment secrets.

### In a container

Run the backup as a second container on the same volume and write to a mounted directory. Pass the same `ORBIT_*`
variables as the server (here the storage path from [install.md](install.md#docker)):

```sh
docker run --rm -v orbit-data:/data -v "$PWD/backups:/backups" -e ORBIT_STORAGE_PATH=/data/blobs \
  ghcr.io/aurimasniekis/orbit:dev backup /backups/orbit-2026-12-08.db
```

The user in the image is 65532, so the mounted directory must be writable by it.

## Restore

1. Stop the server.
2. Run `orbit restore <file>` with the configuration of the server you restore into.
3. Start the server. Newer migrations, if any, apply on start, also to a backup made by an older version
   ([upgrade.md](upgrade.md)).

The restore refuses while a server is running. `orbit serve` (and `orbit demo`) holds an exclusive lock on
`<database.path>.lock` for as long as it runs; `restore` and `migrate` take the same lock and fail when it is held.
The lock goes away with the process, so a crash leaves nothing to clean up. Do not delete the file while Orbit
runs. A server of an older release takes no such lock (before an upgrade, `serve` and `migrate` look for one; see
[upgrade.md](upgrade.md#upgrade)), so on Linux and macOS `restore` also asks the operating
system whether another process holds SQLite's lock on the database file, without opening the database. Neither check
reaches across machines, so stop a server on another host yourself when the database is on a network file system.

On Windows, stop the server before you restore. There is no lock file there, and `restore` can only check by opening
the database with SQLite. That check refuses a sound database that a server has open, but when the file is damaged
SQLite cannot tell whether it is in use, and the restore goes on.

The restore keeps the current files under new names (`<path>.replaced-<UTC timestamp>`), then installs the backup's
database, secret key and attachment directory. The database is `<database.path>` and its `-wal` and `-shm` files;
each one that exists is kept, also when the others are missing. A current database that is corrupt or is not a
database at all is kept the same way. On Linux and macOS the files are renamed, so their contents do not change. On
Windows they are copied before the check opens the database, and the originals are removed after it passes, so the
disk needs room for that copy. If a restore fails part way, the message names what was already moved or copied.
Remove the `.replaced-*` files once the restored server works.

- If the manifest lists a secret key or attachment files whose companions are missing, the restore stops before
  replacing anything.
- If the backup carries a generated key but the target uses `secrets.key` / `secrets.key_file`, the key is still
  restored beside the database, and the command tells you to point the setting at it (or unset the setting).
- If the backup was taken with an external key, the command reminds you to configure the same key.
- An older, database-only backup (no companions) restores the database only.

The restore path is covered by `internal/ops/bundle_test.go` (key and attachments come back, replaced files are
kept, a manifest that lists a missing key is refused).
