# Upgrading

An upgrade replaces the binary or the container image with a newer version ([install.md](install.md)). The steps
are the same for both.

## Upgrade

1. Read the [release notes](../../CHANGELOG.md) of the version you move to.
2. Take a backup while the server runs: `orbit backup <file>` ([backup.md](backup.md)). It contains the database,
   the generated secret key and the attachment files.
3. Stop the server.
4. Replace the binary, or the image.
5. Start it. `orbit serve` applies pending database migrations before it listens. Check `/readyz` on the management
   listener, or run `orbit healthcheck`.

Nothing answers, `/healthz` and `/readyz` included, until a long first start is finished (the backup copy, the
migrations and, from 0.4 and older, the `VACUUM`), so give an orchestrator that restarts unhealthy containers enough
time.

To apply migrations as a separate step, for example in a deployment job, run `orbit migrate`. It applies what is
pending and exits. It takes the same configuration as `serve` (`--config`, `--set`, `ORBIT_*`). Stop the server
first: `orbit migrate` refuses while one is running on the database.

**Orbit 0.4.1 and older hold no lock that says so. Stop such a server yourself before you run `serve` or `migrate` of
the new version.** As a safeguard, on Linux and macOS both ask the operating system, when an upgrade is due, whether
another process has the database open. Any open connection counts, also a running `orbit backup` or a `sqlite3` shell.
`serve` waits up to 30 seconds for it to close and then refuses; `migrate` refuses at once. The refused database is
not changed. A database that needs no upgrade is not checked. This is a check, not a lock: an older server that starts
right after it is not noticed, and it does not reach across machines on a network file system. **On Windows there is
no check**: an old server that still runs has its database upgraded under it.

With the Docker image, run it as a new container on the server's volume, with the same configuration (the names are
those of [install.md](install.md#docker)):

```shell
docker stop orbit
docker run --rm -v orbit-data:/data ghcr.io/aurimasniekis/orbit:dev migrate
```

`orbit admin` never upgrades an existing database. While migrations are pending, or the secrets of 0.4 and older are
not sealed yet, every `admin` command refuses and leaves the database as it is: upgrade with `serve` or `migrate` first.
This also holds for an `admin` command run in a new container from a newer image.

## What migrations do

- Migrations are append-only SQL files embedded in the binary. Each runs once and is recorded in the database.
- Before the first pending migration is applied to an existing database, Orbit writes a copy of the database to
  `<database.path>.pre-<version>.bak`, where `<version>` is that migration's number. Set
  `database.backup_before_migrate: false` to switch this off. The copy holds the database only, not the secret key
  or the attachment files, so it does not replace step 2.
- An existing copy with the same name is kept, not overwritten. Remove old `.pre-*.bak` files once the new
  version works.

### From 0.4 and older: a new migrations table

Versions after 0.4 keep the list of applied migrations in a new format, with a checksum of each file. The first start
of the new version converts it, before it applies any new migration:

1. It checks the recorded migrations. A database that is newer than the binary, or that holds a migration the binary
   does not know, is refused and left as it was.
2. It writes a `.pre-<version>.bak` copy, unless `database.backup_before_migrate` is off, also when there is nothing
   else to apply; `<version>` is then the last applied migration. If that name is taken, a number is added
   (`.pre-<version>-2.bak`), so this copy is always made.
3. It renames the table `schema_migrations` to `schema_migrations_v0` and copies its rows into the new
   `schema_migrations`. The old table stays; do not delete it. A start that is interrupted here is finished by the
   next one.

### From 0.4 and older: stored secrets are sealed again

Versions after 0.4 seal stored secrets in a new format, with data keys that `secrets.key` protects
([security.md](security.md#secrets-at-rest)). The first start converts the secrets of webhook personas, calendar
accounts and web push. It also seals authenticator (TOTP) secrets, which 0.4 and older stored in the clear.
Authenticators, webhooks, calendars and push keep working.

- **Start the new version with the same `secrets.key`, `secrets.key_file` or `orbit.secret-key` as before.** With
  another key, or without one, it stops before it changes a secret. The migrations have run by then, so do not go back
  to the old version without restoring its backup; correct the key and start again.
- The `.pre-<version>.bak` copy is written first. If the migrations ran in an earlier start that made none, a
  `.pre-keyring.bak` copy is written instead. `database.backup_before_migrate: false` switches both off.
- An interrupted start is finished by the next one.
- The first start then rewrites the database file (`VACUUM`): 0.4 and older left replaced and removed text, such as
  authenticator secrets, in the file's free space. **This needs free disk space of up to twice the size of the
  database**, for a temporary copy in the temporary directory (`TMPDIR`, by default `/var/tmp` or `/tmp`) and for the
  new pages beside the database, in addition to the `.bak` copy. If it fails, for example because the disk is full or
  another process uses the database, Orbit starts all the same, logs `secrets.vacuum_failed` and tries again at each
  start until it succeeds. Until then the old secrets can still be read in the database file.
- A value that the key cannot open stays as it is, with the warning `secrets.unreadable` in the log.
- The `.bak` copies, and backups made by 0.4 and older, still hold authenticator secrets in the clear. Delete the
  copies once the new version works, and keep older backups private.

### From 0.4 and older: events and live updates

Two migrations rebuild the event outbox and the change feed, after the `.pre-<version>.bak` copy. Nothing needs to be
done:

- Events that wait for Pulse are published after the upgrade, in the same order and with the same ids. An event that was
  sent just before the old version stopped, and not yet recorded as sent, is sent again with its id; Pulse drops the
  repeat within its deduplication window. Failed events are kept.
- Queued webhook deliveries are not touched: body, event id and signature stay the same.
- Open tabs reconnect and catch up on what changed during the upgrade. A tab still on the 0.4 web UI keeps getting live
  updates until it is reloaded.

### From 0.4 and older: `?`, `#` or `%` in `database.path`

Versions after 0.4 refuse such a path ([configuration.md](configuration.md#database-path)). If yours has one, your data
is not in the file the path names: move it as described there before you start the new version.

## Going back

Going back always means restoring a backup made before the upgrade. An older binary refuses to start on a database
with a migration it does not know. Version 0.4 and older cannot use a database whose migrations table was converted
(see above) either, and may not notice at once: do not start them on it. To go back to the older version:

1. Stop the server.
2. Put the older binary or image back.
3. Restore the backup you took before the upgrade with `orbit restore <file>` ([backup.md](backup.md#restore)). The
   restore moves the current files aside; it does not delete them.
4. Start the server.

Changes made after that backup are lost, so take it immediately before the upgrade.

## After the upgrade

- The web app does not replace itself in the middle of your work. When the new version has been downloaded, it
  offers to reload ([pwa-ios.md](pwa-ios.md#updates)).
- If the release notes name new configuration keys, `orbit config check` validates your configuration against the
  new version, and `orbit config env` lists every variable with its default.
