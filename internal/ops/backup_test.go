package ops

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-orbit/internal/store"
	"github.com/aurimasniekis/go-orbit/internal/store/storetest/v040"
	"github.com/aurimasniekis/go-orbit/migrations"
)

func TestBackupRestoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "orbit.db")
	db, err := store.Open(ctx, store.Options{Path: path, Migrations: migrations.Main()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.W.ExecContext(ctx, `INSERT INTO settings(key,value,updated_at) VALUES ('k','before',0)`); err != nil {
		t.Fatal(err)
	}
	bak := filepath.Join(dir, "b.db")
	m, err := Backup(ctx, path, bak, "test")
	if err != nil {
		t.Fatal(err)
	}
	if m.SchemaVersion == 0 || m.SHA256 == "" {
		t.Fatalf("manifest %+v", m)
	}
	if _, err := db.W.ExecContext(ctx, `UPDATE settings SET value='after' WHERE key='k'`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	moved, err := Restore(ctx, bak, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(moved); err != nil {
		t.Fatalf("previous database not kept: %v", err)
	}
	db, err = store.Open(ctx, store.Options{Path: path, Migrations: migrations.Main()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var v string
	if err := db.R.QueryRowContext(ctx, `SELECT value FROM settings WHERE key='k'`).Scan(&v); err != nil || v != "before" {
		t.Fatalf("restored value %q %v", v, err)
	}
}

// TestBackupRestoreKeepsViewFolders: a backup holds view folders with their
// sharing, a recipient's placement of a shared folder and the folders of
// views and of a recipient's view preferences; a restore brings back
// exactly those rows.
func TestBackupRestoreKeepsViewFolders(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "orbit.db")
	db, err := store.Open(ctx, store.Options{Path: path, Migrations: migrations.Main()})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO users (id, username, role, created_at, updated_at) VALUES ('usr_ann', 'ann', 'admin', 1, 1), ('usr_bob', 'bob', 'member', 1, 1)`,
		`INSERT INTO view_folders (id, owner_id, parent_id, name, icon, position, shared_with, created_at, updated_at, revision) VALUES
			('vfd_family', 'usr_ann', NULL, 'Family', 'house', 0, '["usr_bob"]', 1, 2, 3),
			('vfd_trips', 'usr_ann', 'vfd_family', 'Trips', '', 1, '[]', 1, 1, 1),
			('vfd_bobs', 'usr_bob', NULL, 'Bob''s', '', 0, '[]', 1, 1, 1)`,
		`INSERT INTO view_folder_prefs (folder_id, user_id, parent_id, position, created_at, updated_at, revision) VALUES ('vfd_family', 'usr_bob', 'vfd_bobs', 2, 1, 1, 4)`,
		`INSERT INTO views (id, owner_id, slug, name, folder_id, shared_with, created_at, updated_at) VALUES
			('viw_flights', 'usr_ann', 'flights', 'Flights', 'vfd_trips', '[]', 1, 1),
			('viw_direct', 'usr_ann', 'direct', 'Direct', NULL, '["usr_bob"]', 1, 1)`,
		`INSERT INTO view_prefs (view_id, user_id, folder_id, position, created_at, updated_at) VALUES ('viw_direct', 'usr_bob', 'vfd_bobs', 1, 1, 1)`,
	} {
		if _, err := db.W.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	const dump = `SELECT (SELECT group_concat(id || ':' || owner_id || ':' || coalesce(parent_id, '-') || ':' || name || ':' || position || ':' || shared_with || ':' || revision, ' ')
			FROM (SELECT * FROM view_folders ORDER BY id)) || ' | ' ||
		(SELECT group_concat(folder_id || ':' || user_id || ':' || coalesce(parent_id, '-') || ':' || position || ':' || revision, ' ') FROM view_folder_prefs) || ' | ' ||
		(SELECT group_concat(id || ':' || coalesce(folder_id, '-'), ' ') FROM (SELECT * FROM views WHERE NOT system ORDER BY id)) || ' | ' ||
		(SELECT group_concat(view_id || ':' || user_id || ':' || coalesce(folder_id, '-'), ' ') FROM view_prefs WHERE folder_id IS NOT NULL)`
	var before string
	if err := db.R.QueryRowContext(ctx, dump).Scan(&before); err != nil {
		t.Fatal(err)
	}
	bak := filepath.Join(dir, "b.db")
	if _, err := Backup(ctx, path, bak, "test"); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`DELETE FROM view_folders WHERE id = 'vfd_family'`, `UPDATE view_prefs SET folder_id = NULL`} {
		if _, err := db.W.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	if _, err := Restore(ctx, bak, path); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(ctx, store.Options{Path: path, Migrations: migrations.Main()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var after string
	if err := db.R.QueryRowContext(ctx, dump).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before || !strings.Contains(after, "vfd_family:usr_bob:vfd_bobs:2:4") {
		t.Fatalf("restored folders differ:\nbefore %s\nafter  %s", before, after)
	}
}

// TestRestoreOverDamagedDatabase: a current database SQLite cannot read is
// what a restore is for. It is moved aside byte for byte.
func TestRestoreOverDamagedDatabase(t *testing.T) {
	ctx := context.Background()
	src := filepath.Join(t.TempDir(), "orbit.db")
	db, err := store.Open(ctx, store.Options{Path: src, Migrations: migrations.Main()})
	if err != nil {
		t.Fatal(err)
	}
	bak := filepath.Join(t.TempDir(), "b.db")
	if _, err := Backup(ctx, src, bak, "test"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	good, err := os.ReadFile(bak)
	if err != nil {
		t.Fatal(err)
	}
	// The header stays valid, the schema on the first page does not.
	corrupt := bytes.Clone(good)
	copy(corrupt[100:4096], bytes.Repeat([]byte{0xa5}, 4096))

	for name, damaged := range map[string][]byte{
		"not a database": bytes.Repeat([]byte("garbage "), 1024),
		"corrupt":        corrupt,
		"truncated":      good[:len(good)/2],
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "orbit.db")
			if err := os.WriteFile(path, damaged, 0o600); err != nil {
				t.Fatal(err)
			}
			moved, err := Restore(ctx, bak, path)
			if err != nil {
				t.Fatal(err)
			}
			if kept, err := os.ReadFile(moved); err != nil || !bytes.Equal(kept, damaged) {
				t.Fatalf("damaged database not kept as it was: %q %v", moved, err)
			}
			if _, err := Verify(ctx, path); err != nil {
				t.Fatalf("restored database: %v", err)
			}
		})
	}
}

func TestVerifyDetectsTampering(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "orbit.db")
	db, err := store.Open(ctx, store.Options{Path: path, Migrations: migrations.Main()})
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	bak := filepath.Join(dir, "b.db")
	if _, err := Backup(ctx, path, bak, "test"); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(bak, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte("x"))
	f.Close()
	if _, err := Verify(ctx, bak); err == nil {
		t.Fatal("tampered backup verified")
	}
}

// Backup, verify and restore open the file a path names, as sqlitedb does, also
// where a URI would be cut or decoded.
func TestBackupOpensThePlainPath(t *testing.T) {
	for _, name := range []string{"a#b.db", "a%20b.db", "a?b.db"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			path, bak := filepath.Join(dir, name), filepath.Join(dir, "bak-"+name)
			if name == "a?b.db" {
				path = filepath.Join(dir, "orbit.db") // sqlitedb refuses "?"; a backup may still be named so
			}
			db, err := store.Open(ctx, store.Options{Path: path, Migrations: migrations.Main()})
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			m, err := Backup(ctx, path, bak, "test")
			if err != nil {
				t.Fatal(err)
			}
			if v, err := Verify(ctx, bak); err != nil || v != m.SchemaVersion {
				t.Fatalf("verify: %d %v", v, err)
			}
			restored := filepath.Join(dir, "restored", name)
			for range 2 { // the second restore checks that the first copy is not in use
				if _, err := Restore(ctx, bak, restored); err != nil {
					t.Fatal(err)
				}
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				if n := e.Name(); n == "a" || n == "bak-a" || n == "a b.db" || n == "bak-a b.db" {
					t.Fatalf("opened another file: %q", n)
				}
			}
		})
	}
}

// TestBackupOfOldDatabases: backup and verify read the schema version of a
// database of Orbit 0.4.0, of one whose adoption stopped after the rename
// and of an upgraded one; each backup restores and then upgrades.
func TestBackupOfOldDatabases(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(t *testing.T, path string)
		old     bool
	}{
		"0.4.0": {func(*testing.T, string) {}, true},
		"interrupted adoption": {func(t *testing.T, path string) {
			db, err := sql.Open("sqlite", "file:"+path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec(`ALTER TABLE schema_migrations RENAME TO schema_migrations_v0`); err != nil {
				t.Fatal(err)
			}
		}, true},
		"upgraded": {func(t *testing.T, path string) {
			db, err := store.Open(context.Background(), store.Options{Path: path, Migrations: migrations.Main()})
			if err != nil {
				t.Fatal(err)
			}
			db.Close()
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			path, bak := filepath.Join(dir, "orbit.db"), filepath.Join(dir, "b.db")
			v040.Write(t, path)
			tc.prepare(t, path)
			m, err := Backup(ctx, path, bak, "test")
			if err != nil {
				t.Fatal(err)
			}
			if (m.SchemaVersion == v040.Version) != tc.old || m.SchemaVersion < v040.Version {
				t.Fatalf("schema version %d", m.SchemaVersion)
			}
			if v, err := Verify(ctx, bak); err != nil || v != m.SchemaVersion {
				t.Fatalf("verify: %d %v", v, err)
			}
			restored := filepath.Join(dir, "restored", "orbit.db")
			if _, err := Restore(ctx, bak, restored); err != nil {
				t.Fatal(err)
			}
			db, err := store.Open(ctx, store.Options{Path: restored, Migrations: migrations.Main(), BackupBeforeMigrate: true})
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var items, found int
			if err := db.R.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM items), (SELECT count(*) FROM items_fts WHERE items_fts MATCH 'passport')`).Scan(&items, &found); err != nil {
				t.Fatal(err)
			}
			if v, err := db.SchemaVersion(ctx); err != nil || v <= v040.Version || items != 67 || found != 1 {
				t.Fatalf("after the restore: schema %d %v, %d items, %d found", v, err, items, found)
			}
		})
	}
}
