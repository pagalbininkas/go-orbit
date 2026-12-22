//go:build unix

package ops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
)

// SQLite's lock bytes in the main database file: the pending byte, the reserved
// byte and the 510 shared bytes. A connection in WAL mode holds a lock in this
// range for as long as it is open, also when it is idle.
const (
	sqliteLockStart = 0x40000000
	sqliteLockLen   = 512
)

// rename is os.Rename; a test replaces it to fail part way through setAside.
var rename = os.Rename

// setAside refuses when another process has the database at path open, and
// otherwise renames its files to old. It returns old when it moved any.
//
// The database is never opened with SQLite here: opening it can change or
// delete its -wal, and SQLite can report a damaged file before it notices that
// the file is in use.
func setAside(_ context.Context, path, old string) (string, error) {
	if err := assertUnlocked(path); err != nil {
		return "", err
	}
	var done []string
	for _, suf := range databaseFiles {
		err := rename(path+suf, old+suf)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			if len(done) == 0 {
				return "", fmt.Errorf("move current database aside: %w", err)
			}
			return old, fmt.Errorf("move current database aside (already moved: %s): %w", strings.Join(done, ", "), err)
		}
		done = append(done, path+suf+" to "+old+suf)
	}
	if len(done) == 0 {
		return "", nil
	}
	return old, nil
}

// assertUnlocked refuses a database that another process has open; see InUse.
func assertUnlocked(path string) error {
	held, err := InUse(path)
	if err != nil {
		return err
	}
	if held {
		return fmt.Errorf("database %s is in use; stop the server before restoring", path)
	}
	return nil
}

// InUse asks the operating system whether another process holds one of SQLite's
// locks on the database at path: it has it open. A missing database is not in
// use. The query takes no lock and writes nothing. It does not see locks of
// this process, and closing the file drops them, so the caller must not have
// the database open. On Windows it cannot be asked and InUse reports false.
func InUse(path string) (bool, error) {
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err == nil && !fi.Mode().IsRegular() {
		err = errors.New("not a regular file")
	}
	if err != nil {
		return false, fmt.Errorf("check that database %s is not in use: %w", path, err)
	}
	f, err := os.Open(path) //nolint:gosec // data path
	if err != nil {
		return false, fmt.Errorf("check that database %s is not in use: %w", path, err)
	}
	defer f.Close()
	lock := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: io.SeekStart, Start: sqliteLockStart, Len: sqliteLockLen}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_GETLK, &lock); err != nil {
		return false, fmt.Errorf("check that database %s is not in use: %w", path, err)
	}
	return lock.Type != syscall.F_UNLCK, nil
}
