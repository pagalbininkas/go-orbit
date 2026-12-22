package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/aurimasniekis/go-x/sqlmigrate"
)

const (
	migrationsTable = sqlmigrate.DefaultTable
	// legacyTable is where the migrations table of Orbit 0.4 and older
	// (version, name, applied_at) is kept once sqlmigrate has taken over.
	legacyTable = "schema_migrations_v0"
)

// migrate applies the pending migrations of fsys, adopting the migrations
// table of Orbit 0.4 and older first. It refuses, before it changes
// anything, a database with newer, unknown or out-of-order migrations.
func (db *DB) migrate(ctx context.Context, fsys fs.FS, backup bool, log *slog.Logger) error {
	name := filepath.Base(db.Path())
	migs, err := sqlmigrate.Load(fsys)
	if err != nil {
		return err
	}
	m, err := sqlmigrate.New(migs)
	if err != nil {
		return err
	}
	if err := db.adoptLegacy(ctx, m, migs, backup, log); err != nil {
		return fmt.Errorf("database %s: %w", name, err)
	}
	st, err := m.Status(ctx, db.W)
	if err != nil {
		return fmt.Errorf("database %s: %w", name, err)
	}
	if err := st.Err(); err != nil {
		return fmt.Errorf("database %s: %w", name, err)
	}
	if backup && len(st.Applied) > 0 && len(st.Pending) > 0 {
		// A copy from an earlier attempt, or from the adoption, is kept.
		dst := backupPath(db.Path(), strconv.FormatInt(st.Pending[0].Version, 10))
		if _, err := os.Stat(dst); errors.Is(err, fs.ErrNotExist) {
			if err := db.snapshot(ctx, dst, log); err != nil {
				return err
			}
		}
	}
	res, err := m.Up(ctx, db.W)
	for _, r := range res.Applied {
		log.InfoContext(ctx, "db.migration.applied", "db", name, "version", r.Version, "name", r.Name)
	}
	if err != nil {
		return fmt.Errorf("database %s: %w", name, err)
	}
	return nil
}

// adoptLegacy moves the history of an old-format migrations table to
// sqlmigrate's: a backup, a rename of the old table, an import. The rename
// and the import are separate transactions, so the import runs whenever the
// renamed table exists: it adds only what is missing, and a start that was
// interrupted between the two is finished by the next one.
func (db *DB) adoptLegacy(ctx context.Context, m *sqlmigrate.Migrator, migs []sqlmigrate.Migration, backup bool, log *slog.Logger) error {
	old, err := isLegacy(ctx, db.W)
	if err != nil {
		return err
	}
	if old {
		st, err := legacyStatus(ctx, db.W, migs)
		if err != nil {
			return err
		}
		if err := st.Err(); err != nil {
			return err
		}
		if backup && len(st.Applied) > 0 {
			version := st.Current
			if len(st.Pending) > 0 {
				version = st.Pending[0].Version
			}
			// Going back needs this copy, and one with the same name may be
			// left from an earlier upgrade: never settle for that one.
			dst, err := freeBackupPath(db.Path(), strconv.FormatInt(version, 10))
			if err != nil {
				return err
			}
			if err := db.snapshot(ctx, dst, log); err != nil {
				return err
			}
		}
		if err := db.Tx(ctx, func(tx *Tx) error { return renameLegacy(ctx, tx) }); err != nil {
			return fmt.Errorf("rename the old migrations table: %w", err)
		}
	}
	kept, err := tableExists(ctx, db.W, legacyTable)
	if err != nil || !kept {
		return err
	}
	n, err := m.ImportLegacy(ctx, db.W, legacyTable, sqlmigrate.WithLegacyTimeUnit(sqlmigrate.UnitMilliseconds))
	if err != nil {
		return err
	}
	if n > 0 {
		log.InfoContext(ctx, "db.migration.adopted", "db", filepath.Base(db.Path()), "migrations", n)
	}
	return nil
}

// renameLegacy moves the old-format table out of sqlmigrate's way.
func renameLegacy(ctx context.Context, tx *Tx) error {
	// Checked again under the write lock: another process may have done it.
	if old, err := isLegacy(ctx, tx); err != nil || !old {
		return err
	}
	kept, err := tableExists(ctx, tx, legacyTable)
	if err != nil {
		return err
	}
	stmts := []string{`ALTER TABLE ` + migrationsTable + ` RENAME TO ` + legacyTable}
	if kept {
		// An older binary started after an interrupted adoption and created
		// its table again: fold it into the one already kept.
		stmts = []string{
			`INSERT OR IGNORE INTO ` + legacyTable + `(version, name, applied_at) SELECT version, name, applied_at FROM ` + migrationsTable,
			`DROP TABLE ` + migrationsTable,
		}
	}
	for _, q := range stmts {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

// legacyStatus compares the recorded migrations of a database that is still
// in the old format with the known ones, as sqlmigrate does for its own.
func legacyStatus(ctx context.Context, q Execer, migs []sqlmigrate.Migration) (*sqlmigrate.Status, error) {
	applied, err := recorded(ctx, q)
	if err != nil {
		return nil, err
	}
	st := &sqlmigrate.Status{Applied: applied}
	if n := len(applied); n > 0 {
		st.Current = applied[n-1].Version
	}
	known, done := map[int64]bool{}, map[int64]bool{}
	for _, mig := range migs {
		known[mig.Version] = true
		st.Latest = max(st.Latest, mig.Version)
	}
	for _, r := range applied {
		done[r.Version] = true
		switch {
		case known[r.Version]:
		case r.Version > st.Latest:
			st.TooNew = append(st.TooNew, r)
		default:
			st.Unknown = append(st.Unknown, r)
		}
	}
	for _, mig := range migs {
		switch {
		case done[mig.Version]:
		case mig.Version < st.Current:
			st.OutOfOrder = append(st.OutOfOrder, mig)
		default:
			st.Pending = append(st.Pending, mig)
		}
	}
	return st, nil
}

var errNoMigrations = errors.New("no " + migrationsTable + " table: not an Orbit database")

// recorded returns the applied migrations, oldest first, from the migrations
// table and the one kept from before sqlmigrate. Reading both makes the
// answer right for either format and for a database whose adoption was
// interrupted. A database with neither table is an error.
func recorded(ctx context.Context, q Execer) ([]sqlmigrate.Record, error) {
	var from string
	for _, t := range []string{migrationsTable, legacyTable} {
		ok, err := tableExists(ctx, q, t)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if from != "" {
			from += " UNION ALL "
		}
		from += "SELECT version, name, applied_at FROM " + t
	}
	if from == "" {
		return nil, errNoMigrations
	}
	return Query(ctx, q, func(sc Scanner) (sqlmigrate.Record, error) {
		var r sqlmigrate.Record
		var at int64
		err := sc.Scan(&r.Version, &r.Name, &at)
		r.AppliedAt = time.UnixMilli(at).UTC()
		return r, err
	}, "SELECT version, min(name), min(applied_at) FROM ("+from+") GROUP BY version ORDER BY version")
}

// SchemaVersion returns the newest applied migration of an Orbit database of
// any version, 0 when none is.
func SchemaVersion(ctx context.Context, q Execer) (int64, error) {
	applied, err := recorded(ctx, q)
	if err != nil || len(applied) == 0 {
		return 0, err
	}
	return applied[len(applied)-1].Version, nil
}

// SchemaVersion returns the newest applied migration version.
func (db *DB) SchemaVersion(ctx context.Context) (int64, error) { return SchemaVersion(ctx, db.R) }

func tableExists(ctx context.Context, q Execer, name string) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&n)
	return n > 0, err
}

// isLegacy reports whether the migrations table has the format of Orbit 0.4
// and older, which records no checksum.
func isLegacy(ctx context.Context, q Execer) (bool, error) {
	var cols, sums int
	err := q.QueryRowContext(ctx, `SELECT count(*), count(CASE WHEN name = 'checksum' THEN 1 END) FROM pragma_table_info('`+migrationsTable+`')`).Scan(&cols, &sums)
	return cols > 0 && sums == 0, err
}

func (db *DB) snapshot(ctx context.Context, dst string, log *slog.Logger) error {
	if err := db.db.Snapshot(ctx, dst); err != nil {
		return fmt.Errorf("pre-migration backup: %w", err)
	}
	db.backedUp = true
	log.InfoContext(ctx, "db.migration.backup", "path", dst)
	return nil
}

// BackupBefore writes <path>.pre-<step>.bak before a change to the data that
// is not a migration, unless Open has already written a copy.
func (db *DB) BackupBefore(ctx context.Context, step string, log *slog.Logger) error {
	if db.backedUp {
		return nil
	}
	dst, err := freeBackupPath(db.Path(), step)
	if err != nil {
		return err
	}
	return db.snapshot(ctx, dst, log)
}

func backupPath(path, step string) string { return path + ".pre-" + step + ".bak" }

// freeBackupPath is backupPath, with a number added while the name is taken.
func freeBackupPath(path, step string) (string, error) {
	dst := backupPath(path, step)
	for i := 2; ; i++ {
		if _, err := os.Stat(dst); errors.Is(err, fs.ErrNotExist) {
			return dst, nil
		} else if err != nil {
			return "", fmt.Errorf("pre-migration backup: %w", err)
		}
		dst = backupPath(path, fmt.Sprintf("%s-%d", step, i))
	}
}
