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
)

// ErrUpgradeNeeded is returned when Options.NoUpgrade is set and the database
// is from an older version.
var ErrUpgradeNeeded = errors.New("the database needs an upgrade, which this command does not do: " +
	"stop every Orbit server that uses it, then run `orbit migrate` or start the new version")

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

// checkUpgraded fails for a database that holds tables and that Open would
// migrate or refuse. It reads through a read-only connection, before the
// database is opened for writing, so that a refused database stays as it is.
// A missing or empty database passes: there is nothing to upgrade.
func checkUpgraded(ctx context.Context, path string, fsys fs.FS) (err error) {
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
		return fmt.Errorf("database %s: %w", name, err)
	}
	if tables == 0 {
		return nil
	}
	old, err := isLegacy(ctx, db)
	if err != nil {
		return fmt.Errorf("database %s: %w", name, err)
	}
	if old {
		return fmt.Errorf("database %s: %w", name, ErrUpgradeNeeded)
	}
	migs, err := sqlmigrate.Load(fsys)
	if err != nil {
		return err
	}
	m, err := sqlmigrate.New(migs)
	if err != nil {
		return err
	}
	st, err := m.Status(ctx, db)
	if err == nil {
		err = st.Err()
	}
	if err == nil && len(st.Pending) > 0 {
		err = ErrUpgradeNeeded
	}
	if err != nil {
		return fmt.Errorf("database %s: %w", name, err)
	}
	return nil
}
