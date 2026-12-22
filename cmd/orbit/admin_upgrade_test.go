package main

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-orbit/internal/app"
	"github.com/aurimasniekis/go-orbit/internal/store/storetest/v040"
)

// v040Env points the commands at a 0.4.0 database with a secret in every
// column that can hold one, and returns its path.
func v040Env(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	db := filepath.Join(dir, "orbit.db")
	v040.WriteSecrets(t, db)
	t.Setenv("ORBIT_DATABASE_PATH", db)
	t.Setenv("ORBIT_STORAGE_PATH", filepath.Join(dir, "blobs"))
	t.Setenv("ORBIT_SECRETS_KEY", v040.Key)
	t.Setenv("ORBIT_ADMIN_PASSWORD", "new password 1")
	return db
}

func query(t *testing.T, db, q string, args ...any) (out string) {
	t.Helper()
	c, err := sql.Open("sqlite", "file:"+db)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.QueryRowContext(t.Context(), q, args...).Scan(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

// checkAdminRefused runs every kind of admin command and fails unless each is
// refused and leaves the database, its copies and the key file as they were.
func checkAdminRefused(t *testing.T, db string) {
	t.Helper()
	dir := filepath.Dir(db)
	// SQLite's own -wal and -shm files come and go with any reader.
	files := func() []string {
		names, err := filepath.Glob(filepath.Join(dir, "*"))
		if err != nil {
			t.Fatal(err)
		}
		return slices.DeleteFunc(names, func(n string) bool {
			return strings.HasSuffix(n, "-wal") || strings.HasSuffix(n, "-shm")
		})
	}
	read := func() []byte {
		b, err := os.ReadFile(db)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	wantFiles, want := files(), read()
	username := query(t, db, `SELECT username FROM users WHERE id = ?`, v040.UserID)
	for _, args := range [][]string{
		{"admin", "bootstrap", "--username", "other"},
		{"admin", "token", "create", "--username", username, "--name", "cli", "--root"},
		{"admin", "set-password", "--username", username},
		{"admin", "oauth-client", "list"},
	} {
		out, errs, code := runCLI(t, args...)
		if code != 1 || out != "" || !strings.Contains(errs, "needs an upgrade") || !strings.Contains(errs, "orbit migrate") {
			t.Fatalf("%v: %d %s %s", args, code, out, errs)
		}
		if got := files(); !slices.Equal(got, wantFiles) {
			t.Fatalf("%v: files %v, want %v", args, got, wantFiles)
		}
		if !bytes.Equal(read(), want) {
			t.Fatalf("%v changed the database", args)
		}
	}
}

func TestAdminRefusesOldDatabase(t *testing.T) {
	t.Run("0.4.0", func(t *testing.T) {
		checkAdminRefused(t, v040Env(t))
	})
	// As a server leaves it: in WAL mode, which the fixture, a backup, is not.
	t.Run("0.4.0 in WAL mode", func(t *testing.T) {
		db := v040Env(t)
		query(t, db, `PRAGMA journal_mode = WAL`)
		checkAdminRefused(t, db)
	})
	// A first start with the wrong key migrates and stops before the keys.
	t.Run("migrated, secrets not sealed", func(t *testing.T) {
		db := v040Env(t)
		t.Setenv("ORBIT_SECRETS_KEY", "ICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICA=")
		if _, errs, code := runCLI(t, "migrate"); code != 1 || !strings.Contains(errs, "another key") {
			t.Fatalf("migrate: %d %s", code, errs)
		}
		t.Setenv("ORBIT_SECRETS_KEY", v040.Key)
		if n := query(t, db, `SELECT count(*) FROM keyring_keys`); n != "0" {
			t.Fatalf("keys: %s", n)
		}
		checkAdminRefused(t, db)
	})
}

// What the upgrade can leave behind does not block the admin commands, which
// also leave it to the server.
func TestAdminOnUpgradedDatabaseWithLeftovers(t *testing.T) {
	db := v040Env(t)
	const dead = "v1.k000000000000.AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	const secret = `SELECT secret_enc FROM people WHERE id = ?`
	query(t, db, `UPDATE people SET secret_enc = ? WHERE id = ? RETURNING id`, dead, v040.WebhookID)
	if _, errs, code := runCLI(t, "migrate"); code != 0 {
		t.Fatalf("migrate: %d %s", code, errs)
	}
	query(t, db, `INSERT INTO vacuum_due(id) VALUES (1) RETURNING id`)
	// Readable, and still in the old format, so that a re-seal would show.
	query(t, db, `UPDATE users SET totp_secret = ? WHERE id = ? RETURNING id`, v040.TOTPSeed, v040.UserID)

	username := query(t, db, `SELECT username FROM users WHERE id = ?`, v040.UserID)
	out, errs, code := runCLI(t, "admin", "token", "create", "--username", username, "--name", "cli", "--root")
	if code != 0 || !strings.HasPrefix(out, "orb_") {
		t.Fatalf("token create: %d %s %s", code, out, errs)
	}
	if got := query(t, db, secret, v040.WebhookID); got != dead {
		t.Errorf("the unreadable value changed: %s", got)
	}
	if got := query(t, db, `SELECT totp_secret FROM users WHERE id = ?`, v040.UserID); got != v040.TOTPSeed {
		t.Error("admin sealed a value")
	}
	if n := query(t, db, `SELECT count(*) FROM vacuum_due`); n != "1" {
		t.Errorf("admin ran the VACUUM")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(db), app.SecretKeyFile)); err == nil {
		t.Error("a key file appeared beside a configured key")
	}
}

// An empty file is a new database too.
func TestAdminBootstrapsEmptyFile(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	db := filepath.Join(dir, "orbit.db")
	if err := os.WriteFile(db, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ORBIT_DATABASE_PATH", db)
	t.Setenv("ORBIT_ADMIN_PASSWORD", "bootstrap password 1")
	if out, errs, code := runCLI(t, "admin", "bootstrap", "--username", "owner"); code != 0 {
		t.Fatalf("bootstrap: %d %s %s", code, out, errs)
	}
}
