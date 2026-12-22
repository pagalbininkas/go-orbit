// Package ops implements online backup and offline restore of the Orbit
// database, its generated secret key and its attachment files (bundle.go).
//
// A backup is a single SQLite file written with VACUUM INTO, which is
// consistent while the server is running, plus a JSON manifest next to it
// (<file>.json) with checksum, size, schema version and server version.
// Restore requires the server to be stopped: it verifies the checksum and
// SQLite integrity, moves the current database (and its WAL/SHM files) aside
// and installs the backup. Newer migrations are applied on next start.
package ops

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/store"

	_ "modernc.org/sqlite" // database/sql driver
)

// FormatVersion of the backup manifest.
const FormatVersion = 1

// Manifest describes a backup file.
type Manifest struct {
	Format        int       `json:"format"`
	CreatedAt     time.Time `json:"created_at"`
	ServerVersion string    `json:"server_version"`
	SchemaVersion int64     `json:"schema_version"`
	SHA256        string    `json:"sha256"`
	Bytes         int64     `json:"bytes"`
	// SecretKey is included, external or absent (full backups only).
	SecretKey string `json:"secret_key,omitempty"`
	// Blobs describes the copied attachment files (full backups only).
	Blobs *BlobManifest `json:"blobs,omitempty"`
}

// openSQLite opens the file that sqlitedb opens for path: the absolute plain
// path, character for character. It is passed as an escaped URI because query
// parameters such as mode=ro need one; unescaped, SQLite would cut the name at
// "?" or "#" and decode %xx.
func openSQLite(path, query string) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	name := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(abs)
	return sql.Open("sqlite", "file:"+name+"?"+query)
}

func openRO(path string) (*sql.DB, error) {
	return openSQLite(path, "mode=ro&_pragma=busy_timeout(10000)")
}

// Backup writes a consistent snapshot of the database at src to dst and a
// manifest to dst+".json". dst must not exist.
func Backup(ctx context.Context, src, dst, serverVersion string) (*Manifest, error) {
	if _, err := os.Stat(src); err != nil {
		return nil, fmt.Errorf("database %s: %w", src, err)
	}
	if err := store.CreatePrivate(dst); err != nil {
		return nil, fmt.Errorf("backup target %s: %w", dst, err)
	}
	db, err := openSQLite(src, "_pragma=busy_timeout(10000)")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, dst); err != nil {
		_ = os.Remove(dst)
		return nil, fmt.Errorf("snapshot: %w", err)
	}
	m, err := describe(ctx, dst)
	if err != nil {
		return nil, err
	}
	m.ServerVersion = serverVersion
	b, _ := json.MarshalIndent(m, "", "  ")
	if err := os.WriteFile(dst+".json", b, 0o600); err != nil {
		return nil, err
	}
	return m, nil
}

func describe(ctx context.Context, path string) (*Manifest, error) {
	sum, n, err := fileSHA256(path)
	if err != nil {
		return nil, err
	}
	db, err := openRO(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	v, err := store.SchemaVersion(ctx, db)
	if err != nil {
		return nil, fmt.Errorf("read schema version: %w", err)
	}
	return &Manifest{Format: FormatVersion, CreatedAt: time.Now().UTC(), SchemaVersion: v, SHA256: sum, Bytes: n}, nil
}

func fileSHA256(path string) (string, int64, error) {
	f, err := os.Open(path) //nolint:gosec // operator-supplied path
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// Verify checks a backup's manifest checksum (when present) and SQLite
// integrity, returning its schema version.
func Verify(ctx context.Context, path string) (int64, error) {
	if b, err := os.ReadFile(path + ".json"); err == nil { //nolint:gosec // operator-supplied path
		var m Manifest
		if err := json.Unmarshal(b, &m); err != nil {
			return 0, fmt.Errorf("manifest: %w", err)
		}
		sum, _, err := fileSHA256(path)
		if err != nil {
			return 0, err
		}
		if sum != m.SHA256 {
			return 0, errors.New("backup checksum does not match its manifest")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	db, err := openRO(path)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	var res string
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&res); err != nil {
		return 0, fmt.Errorf("integrity check: %w", err)
	}
	if res != "ok" {
		return 0, fmt.Errorf("integrity check failed: %s", res)
	}
	return store.SchemaVersion(ctx, db)
}

// Restore installs the backup at src as the database at dst. The current
// database files are renamed to <dst>.replaced-<timestamp>[-wal|-shm]; the
// new name is returned. The server must not be running.
func Restore(ctx context.Context, src, dst string) (string, error) {
	if _, err := Verify(ctx, src); err != nil {
		return "", fmt.Errorf("verify backup: %w", err)
	}
	if err := assertNotInUse(dst); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return "", err
	}
	var moved string
	if _, err := os.Stat(dst); err == nil {
		moved = fmt.Sprintf("%s.replaced-%s", dst, time.Now().UTC().Format("20060102T150405Z"))
		for _, suf := range []string{"", "-wal", "-shm"} {
			if err := os.Rename(dst+suf, moved+suf); err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", fmt.Errorf("move current database aside: %w", err)
			}
		}
	}
	tmp := dst + ".restoring"
	_ = os.Remove(tmp)
	if err := copyFile(src, tmp); err != nil {
		return moved, err
	}
	if err := os.Rename(tmp, dst); err != nil {
		return moved, err
	}
	return moved, nil
}

// assertNotInUse refuses to restore over a database another process holds
// open for writing, detected by taking an exclusive lock.
func assertNotInUse(path string) error {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	db, err := openSQLite(path, "_pragma=busy_timeout(0)")
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.Exec(`BEGIN EXCLUSIVE; COMMIT;`); err != nil {
		return fmt.Errorf("database %s is in use; stop the server before restoring: %w", path, err)
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src) //nolint:gosec // operator-supplied path
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // data path
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
