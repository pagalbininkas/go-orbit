package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/aurimasniekis/go-x/keyring"
	"github.com/aurimasniekis/go-x/sqlkeystore"

	"github.com/aurimasniekis/go-orbit/internal/platform/secretbox"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// SecretKeyFile is the generated key's file name, beside the database.
const SecretKeyFile = "orbit.secret-key"

const lostKeyHint = "configure the original secrets.key or secrets.key_file, or put " + SecretKeyFile +
	" back beside the database; if the key is lost, see \"A lost secrets key\" in the security guide"

// secretKey returns the server key: secrets.key (environment or
// secrets.key_file) or, without one, the key in SecretKeyFile beside the
// database (0600). That file is generated on first start, but not when the
// database already holds sealed values: a new key could not open them.
func (a *App) secretKey(inUse bool) ([]byte, error) {
	if k := a.Cfg.Secrets.Key; k != "" {
		key, err := secretbox.ParseKey(k)
		if err != nil {
			return nil, fmt.Errorf("secrets.key: %w", err)
		}
		return key, nil
	}
	path := filepath.Join(filepath.Dir(a.Cfg.Database.Path), SecretKeyFile)
	if inUse {
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			return nil, errors.New("the database holds sealed secrets, but their key is missing: " + lostKeyHint)
		}
	}
	key, created, err := secretbox.LoadOrCreate(path)
	if err != nil {
		return nil, err
	}
	if created {
		a.Log.Warn("secrets.key_generated", "path", path,
			"hint", "back this file up with the database; without it stored secrets cannot be read. Set secrets.key or secrets.key_file to manage it yourself")
	}
	return key, nil
}

// openSecrets loads the keyring that seals secrets stored in the database,
// and seals again what Orbit 0.4 and older stored.
//
// That happens once, after a backup, in one transaction; the database file is
// then rewritten (vacuumIfDue). A start that is interrupted anywhere leaves the
// old values, or the new ones, and the next start does what is left. Before
// anything is written, the key must open at
// least one of the old sealed values: with a wrong key the keyring would be
// bound to it and the old values lost to the right one.
//
// With noUpgrade, a database that still needs its first keys for old values is
// refused, and whatever else is left to seal or VACUUM stays for the server.
func (a *App) openSecrets(ctx context.Context, noUpgrade bool) (*secretbox.Box, error) {
	if err := sqlkeystore.Verify(ctx, a.DB.SQLite()); err != nil {
		return nil, err
	}
	var keys int
	if err := a.DB.R.QueryRowContext(ctx, `SELECT count(*) FROM keyring_keys`).Scan(&keys); err != nil {
		return nil, err
	}
	old, err := unsealed(ctx, a.DB.R)
	if err != nil {
		return nil, err
	}
	if noUpgrade && keys == 0 && len(old) > 0 {
		return nil, fmt.Errorf("database %s: %w", filepath.Base(a.DB.Path()), store.ErrUpgradeNeeded)
	}
	sealed := 0
	for _, v := range old {
		if secretbox.LegacySealed(v.field, v.stored) {
			sealed++
		}
	}
	key, err := a.secretKey(keys > 0 || sealed > 0)
	if err != nil {
		return nil, err
	}
	legacy, err := secretbox.NewLegacy(key)
	if err != nil {
		return nil, err
	}
	if keys == 0 && len(old) > 0 {
		if sealed > 0 && !opensAny(legacy, old) {
			return nil, errors.New("the database's secrets were sealed with another key: " + lostKeyHint)
		}
		if a.Cfg.Database.BackupBeforeMigrate {
			if err := a.DB.BackupBefore(ctx, "keyring", a.Log); err != nil {
				return nil, err
			}
		}
	}
	box, err := secretbox.Load(ctx, sqlkeystore.New(a.DB.SQLite()), key, a.Clock.Now)
	if errors.Is(err, keyring.ErrWrongWrapper) {
		return nil, fmt.Errorf("the database's secrets were sealed with another key: %s (%w)", lostKeyHint, err)
	}
	if err != nil {
		return nil, err
	}
	if noUpgrade {
		return box, nil
	}
	if len(old) > 0 {
		if err := a.reseal(ctx, legacy, box); err != nil {
			return nil, fmt.Errorf("seal stored secrets with the keyring: %w", err)
		}
	}
	if err := a.vacuumIfDue(ctx); err != nil {
		return nil, err
	}
	return box, nil
}

// reseal replaces every value from Orbit 0.4 and older with one sealed by
// box. A value the key cannot open stays as it is: it was unreadable before.
func (a *App) reseal(ctx context.Context, legacy *secretbox.Legacy, box *secretbox.Box) error {
	// Overwrite the old values in the file: some were not sealed at all.
	if _, err := a.DB.W.ExecContext(ctx, `PRAGMA secure_delete = ON`); err != nil {
		return err
	}
	var done int
	var unreadable map[string]int
	err := a.DB.Tx(ctx, func(tx *store.Tx) error {
		done, unreadable = 0, map[string]int{}
		old, err := unsealed(ctx, tx)
		if err != nil {
			return err
		}
		for _, v := range old {
			plain, err := legacy.Open(v.field, v.id, v.stored)
			if err != nil {
				unreadable[v.field.String()]++
				continue
			}
			sealed, err := box.Seal(v.field, v.id, plain)
			if err != nil {
				return err
			}
			f := v.field
			if _, err := tx.ExecContext(ctx, `UPDATE `+f.Table+` SET `+f.Column+` = ? WHERE `+f.IDColumn+` = ?`, sealed, v.id); err != nil {
				return fmt.Errorf("%s: %w", f, err)
			}
			done++
		}
		if done > 0 {
			// Recorded with the new values, so that a start stopped before
			// the VACUUM leaves it to the next one.
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO vacuum_due(id) VALUES (1)`); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if _, err := a.DB.W.ExecContext(ctx, `PRAGMA secure_delete = OFF`); err != nil {
		return err
	}
	if done > 0 {
		a.Log.InfoContext(ctx, "secrets.resealed", "values", done)
	}
	for f, n := range unreadable {
		a.Log.WarnContext(ctx, "secrets.unreadable", "column", f, "values", n,
			"hint", "sealed with another key; rotate the persona's secret or reconnect the calendar account")
	}
	return nil
}

// vacuumIfDue rewrites the database file once after the upgrade: the keyring
// migration marks it due when there are users, and so does a re-seal. Text
// that 0.4 and older deleted or replaced, authenticator secrets among it, is
// still in the file's free space, where only a VACUUM removes it. A failure does not stop
// the start: the VACUUM stays due, and the next start tries again.
func (a *App) vacuumIfDue(ctx context.Context) error {
	var due int
	if err := a.DB.R.QueryRowContext(ctx, `SELECT count(*) FROM vacuum_due`).Scan(&due); err != nil {
		return err
	}
	if due == 0 {
		return nil
	}
	if a.beforeVacuum != nil {
		if err := a.beforeVacuum(); err != nil {
			return err
		}
	}
	if err := a.vacuum(ctx); err != nil {
		a.Log.WarnContext(ctx, "secrets.vacuum_failed", "err", err,
			"hint", "old secrets can still be read in the database file. Free disk space (twice the size of the database, "+
				"beside it and in TMPDIR), stop other processes that use the database, and restart Orbit to try again")
	}
	return nil
}

func (a *App) vacuum(ctx context.Context) error {
	// The pragmas of rewrite hold for one connection only.
	conn, err := a.DB.W.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if err := rewrite(ctx, conn); err != nil {
		return err
	}
	// The old pages stay in the database file and its WAL until a checkpoint,
	// which reports a reader in its way as a result, not as an error.
	var busy, frames, moved int
	if err := conn.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &frames, &moved); err != nil {
		return err
	}
	if busy != 0 {
		return errors.New("the checkpoint was blocked by another process")
	}
	_, err = conn.ExecContext(ctx, `DELETE FROM vacuum_due`)
	return err
}

// rewrite runs VACUUM with its temporary copy of the database in a file:
// sqlitedb sets temp_store to MEMORY, which would hold the copy in RAM. The
// setting is back when rewrite returns, also after an error.
func rewrite(ctx context.Context, conn store.Execer) (err error) {
	if _, err := conn.ExecContext(ctx, `PRAGMA temp_store = FILE`); err != nil {
		return err
	}
	defer func() {
		_, restore := conn.ExecContext(context.WithoutCancel(ctx), `PRAGMA temp_store = MEMORY`)
		err = errors.Join(err, restore)
	}()
	_, err = conn.ExecContext(ctx, `VACUUM`)
	return err
}

func opensAny(l *secretbox.Legacy, old []storedSecret) bool {
	for _, v := range old {
		if !secretbox.LegacySealed(v.field, v.stored) {
			continue
		}
		if _, err := l.Open(v.field, v.id, v.stored); err == nil {
			return true
		}
	}
	return false
}

// storedSecret is a value that the keyring did not seal.
type storedSecret struct {
	field      secretbox.Field
	id, stored string
}

func unsealed(ctx context.Context, q store.Execer) ([]storedSecret, error) {
	var out []storedSecret
	for _, f := range secretbox.Fields() {
		vs, err := store.Query(ctx, q, func(sc store.Scanner) (storedSecret, error) {
			v := storedSecret{field: f}
			err := sc.Scan(&v.id, &v.stored)
			return v, err
		}, `SELECT `+f.IDColumn+`, `+f.Column+` FROM `+f.Table+` WHERE `+f.Column+` <> '' AND substr(`+f.Column+`, 1, ?) <> ?`,
			len(secretbox.Prefix), secretbox.Prefix)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		out = append(out, vs...)
	}
	return out, nil
}
