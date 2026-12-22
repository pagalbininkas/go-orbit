package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/aurimasniekis/go-x/sqlmigrate"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// ErrUpgradeNeeded is returned when Options.NoUpgrade is set and the database
// is from an older version.
var ErrUpgradeNeeded = errors.New("the database needs an upgrade, which this command does not do: " +
	"stop every Orbit server that uses it, then run `orbit migrate` or start the new version")

var errNotOrbit = errors.New("not an Orbit database")

// OpenFile opens the file that sqlitedb opens for path: the absolute plain
// path, character for character. It is passed as an escaped URI because query
// parameters such as mode=ro need one; unescaped, SQLite would cut the name at
// "?" or "#" and decode %xx.
func OpenFile(path, query string) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	name := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(abs)
	return sql.Open("sqlite", "file:"+name+"?"+query)
}

// CheckUpgraded fails for a database that holds tables and that Open would
// migrate or refuse, with ErrUpgradeNeeded when it has pending migrations. It
// reads through a read-only connection, before the database is opened for
// writing, so that a refused database stays as it is. A missing or empty
// database passes: there is nothing to upgrade. The functions in also run on
// the same connection once the migrations are in order.
func CheckUpgraded(ctx context.Context, path string, fsys fs.FS, also ...func(context.Context, Execer) error) (err error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && info.Size() == 0) {
		return nil
	}
	if err != nil {
		return err
	}
	name := filepath.Base(path)
	db, err := OpenFile(path, fmt.Sprintf("mode=ro&_pragma=busy_timeout(%d)", busyTimeout.Milliseconds()))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	var tables int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table'`).Scan(&tables); err != nil {
		return readError(name, err)
	}
	if tables == 0 {
		return nil
	}
	migs, err := sqlmigrate.Load(fsys)
	if err != nil {
		return err
	}
	// Only Orbit's own database can need an upgrade: it has a migrations table
	// that holds, once anything is recorded, the first migration.
	applied, err := recorded(ctx, db)
	var serr *sqlite.Error
	switch {
	case errors.Is(err, errNoMigrations), errors.As(err, &serr) && serr.Code() == sqlite3.SQLITE_ERROR:
		return fmt.Errorf("database %s: %w", name, errNotOrbit)
	case err != nil:
		return readError(name, err)
	case len(applied) > 0 && len(migs) > 0 && applied[0].Version != migs[0].Version:
		return fmt.Errorf("database %s: %w", name, errNotOrbit)
	}
	old, err := isLegacy(ctx, db)
	if err != nil {
		return readError(name, err)
	}
	if old {
		return fmt.Errorf("database %s: %w", name, ErrUpgradeNeeded)
	}
	m, err := sqlmigrate.New(migs)
	if err != nil {
		return err
	}
	st, err := m.Status(ctx, db)
	if err != nil {
		return readError(name, err)
	}
	err = st.Err()
	if err == nil && len(st.Pending) > 0 {
		err = ErrUpgradeNeeded
	}
	for _, f := range also {
		if err == nil {
			err = f(ctx, db)
		}
	}
	if err != nil {
		return fmt.Errorf("database %s: %w", name, err)
	}
	return nil
}

// readError explains a failed read-only check. A writer can recover what a
// reader cannot, such as the journal a crash left behind.
func readError(name string, err error) error {
	var serr *sqlite.Error
	if errors.As(err, &serr) && serr.Code()&0xff == sqlite3.SQLITE_NOTADB {
		return fmt.Errorf("database %s: %w: %w", name, errNotOrbit, err)
	}
	return fmt.Errorf("database %s: the read-only check failed: %w (stop every Orbit server that uses it, "+
		"then run `orbit migrate`, which opens it for writing)", name, err)
}
