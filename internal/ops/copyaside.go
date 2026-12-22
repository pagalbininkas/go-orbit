package ops

import (
	"context"
	"errors"
	"fmt"
	"os"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/aurimasniekis/go-orbit/internal/store"
)

// copyAside is setAside where the operating system cannot be asked about
// SQLite's locks (Windows), so the check has to open the database. Opening it
// can change or delete its files, so they are copied to old first. The copies
// are what is kept: they are removed again when the check refuses, and the
// originals are removed when it passes. It returns old when it kept any.
//
// The check does not see every user of a damaged file, so the server must be
// stopped first. The code is built everywhere so that it can be tested.
func copyAside(ctx context.Context, path, old string) (string, error) {
	var copied []string // suffixes
	// drop removes the copies, putting back an original that went missing.
	drop := func() {
		for _, suf := range copied {
			if _, err := os.Lstat(path + suf); errors.Is(err, os.ErrNotExist) {
				_ = os.Rename(old+suf, path+suf)
			} else {
				_ = os.Remove(old + suf)
			}
		}
	}
	for _, suf := range databaseFiles {
		if _, err := os.Stat(path + suf); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := copyFile(path+suf, old+suf); err != nil {
			if !errors.Is(err, os.ErrExist) {
				_ = os.Remove(old + suf) // a partial copy
			}
			drop()
			// A running server's locks can stop the copy.
			return "", fmt.Errorf("copy current database aside (it is unreadable or in use; stop the server before restoring): %w", err)
		}
		copied = append(copied, suf)
	}
	if err := assertNotInUseSQLite(ctx, path); err != nil {
		drop()
		return "", err
	}
	if len(copied) == 0 {
		return "", nil
	}
	for _, suf := range databaseFiles {
		if err := os.Remove(path + suf); err != nil && !errors.Is(err, os.ErrNotExist) {
			return old, fmt.Errorf("remove current database (it is copied to %s): %w", old, err)
		}
	}
	return old, nil
}

// assertNotInUseSQLite refuses a database another connection has open, for a
// process that does not take the lock of store.Lock (an older server, an admin
// command). In WAL mode BEGIN EXCLUSIVE alone succeeds beside an idle
// connection; with locking_mode=EXCLUSIVE it needs the file to itself. A file
// SQLite cannot read (not a database, or corrupt) passes: replacing it is what
// a restore is for.
func assertNotInUseSQLite(ctx context.Context, path string) error {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	db, err := store.OpenFile(path, "_pragma=busy_timeout(0)")
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.ExecContext(ctx, `PRAGMA locking_mode=EXCLUSIVE; BEGIN EXCLUSIVE; COMMIT;`)
	if err == nil {
		return nil
	}
	var serr *sqlite.Error
	if errors.As(err, &serr) {
		switch serr.Code() & 0xff { // the primary result code
		case sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED:
			return fmt.Errorf("database %s is in use; stop the server before restoring: %w", path, err)
		case sqlite3.SQLITE_NOTADB, sqlite3.SQLITE_CORRUPT:
			return nil
		}
	}
	return fmt.Errorf("check that database %s is not in use: %w", path, err)
}
