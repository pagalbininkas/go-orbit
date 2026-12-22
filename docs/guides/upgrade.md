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

To apply migrations as a separate step, for example in a deployment job, run `orbit migrate`. It applies what is
pending and exits. It takes the same configuration as `serve` (`--config`, `--set`, `ORBIT_*`).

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
