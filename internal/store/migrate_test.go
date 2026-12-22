package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/aurimasniekis/go-x/sqlmigrate"

	"github.com/aurimasniekis/go-orbit/internal/store/storetest/v040"
	"github.com/aurimasniekis/go-orbit/migrations"
)

func rawOpen(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func rawExec(t *testing.T, path string, stmts ...string) {
	t.Helper()
	db := rawOpen(t, path)
	defer db.Close()
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

func list(t *testing.T, db *sql.DB, q string, args ...any) []string {
	t.Helper()
	out, err := Query(context.Background(), db, func(sc Scanner) (string, error) {
		var s string
		return s, sc.Scan(&s)
	}, q, args...)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return out
}

// dump returns every row of every table that Orbit 0.4.0 had, by table, but
// for the two that have new columns since (internal/events and
// migrations/changes_test.go check those).
func dump(t *testing.T, db *sql.DB, cols map[string]string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for table, c := range cols {
		out[table] = strings.Join(list(t, db, `SELECT json_array(`+c+`) AS r FROM `+table+` ORDER BY r`), "\n")
	}
	return out
}

func tableColumns(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	cols := map[string]string{}
	for _, table := range list(t, db, `SELECT name FROM sqlite_master WHERE type = 'table' AND sql NOT LIKE 'CREATE VIRTUAL%'
		AND name NOT LIKE 'items_fts%' AND name NOT LIKE 'sqlite_%'
		AND name NOT IN ('schema_migrations', 'event_outbox', 'changes')`) {
		var c []string
		for _, n := range list(t, db, `SELECT name FROM pragma_table_info(?)`, table) {
			c = append(c, fmt.Sprintf(`CASE typeof(%[1]q) WHEN 'blob' THEN hex(%[1]q) ELSE %[1]q END`, n))
		}
		cols[table] = strings.Join(c, ", ")
	}
	return cols
}

func search(t *testing.T, db *sql.DB, q string) []string {
	t.Helper()
	return list(t, db, `SELECT i.title FROM items_fts f JOIN items i ON i.rowid = f.rowid WHERE items_fts MATCH ? ORDER BY i.title`, q)
}

func openMain(t *testing.T, path string, backup bool) (*DB, string) {
	t.Helper()
	var logs bytes.Buffer
	db, err := Open(context.Background(), Options{Path: path, Migrations: migrations.Main(), BackupBeforeMigrate: backup, Log: slog.New(slog.NewTextHandler(&logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db, logs.String()
}

func baks(t *testing.T, path string) []string {
	t.Helper()
	m, err := filepath.Glob(path + ".pre-*")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

const firstAfterV040 = 20261220020000000

// TestUpgradeV040: a database of Orbit 0.4.0 with data is adopted and
// upgraded, also when an earlier start stopped half-way, keeps its rows and
// search results, and has nothing left to do on the second start.
func TestUpgradeV040(t *testing.T) {
	for name, prepare := range map[string][]string{
		"clean": nil,
		"interrupted after the rename": {
			`ALTER TABLE schema_migrations RENAME TO schema_migrations_v0`},
		"interrupted, then started with the old version": {
			`ALTER TABLE schema_migrations RENAME TO schema_migrations_v0`,
			`CREATE TABLE schema_migrations(version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at INTEGER NOT NULL) STRICT`},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "orbit.db")
			v040.Write(t, path)
			raw := rawOpen(t, path)
			cols := tableColumns(t, raw)
			before, found := dump(t, raw, cols), search(t, raw, "tokyo")
			history := list(t, raw, `SELECT version || ' ' || name || ' ' || applied_at FROM schema_migrations ORDER BY version`)
			raw.Close()
			if len(cols) < 40 || strings.Count(before["items"], "\n") != 66 || len(found) < 3 || len(history) != 29 {
				t.Fatalf("fixture: %d tables, %d search results, %d migrations", len(cols), len(found), len(history))
			}
			rawExec(t, path, prepare...)

			db, logs := openMain(t, path, true)
			if err := db.VerifyPragmas(ctx); err != nil {
				t.Fatal(err)
			}
			if after := dump(t, db.R, cols); !maps.Equal(before, after) {
				for table := range before {
					if before[table] != after[table] {
						t.Errorf("table %s changed", table)
					}
				}
			}
			if got := search(t, db.R, "tokyo"); strings.Join(got, "|") != strings.Join(found, "|") {
				t.Fatalf("search: %v, was %v", got, found)
			}
			// The history keeps its times, in the new table and the old one.
			for _, table := range []string{"schema_migrations", "schema_migrations_v0"} {
				got := list(t, db.R, `SELECT version || ' ' || name || ' ' || applied_at FROM `+table+` WHERE version <= ? ORDER BY version`, v040.Version)
				if strings.Join(got, "|") != strings.Join(history, "|") {
					t.Fatalf("%s: %v", table, got)
				}
			}
			if n := list(t, db.R, `SELECT count(*) FROM schema_migrations WHERE checksum = ''`)[0]; n != "0" {
				t.Fatalf("%s migrations without a checksum", n)
			}
			if v, err := db.SchemaVersion(ctx); err != nil || v < firstAfterV040 {
				t.Fatalf("schema version %d %v", v, err)
			}
			if !strings.Contains(logs, "db.migration.adopted") || !strings.Contains(logs, "db.migration.applied") {
				t.Fatalf("logs: %s", logs)
			}
			bak := fmt.Sprintf("%s.pre-%d.bak", path, firstAfterV040)
			if got := baks(t, path); len(got) != 1 || got[0] != bak {
				t.Fatalf("backups %v", got)
			}
			if v, err := SchemaVersion(ctx, rawOpen(t, bak)); err != nil || v != v040.Version {
				t.Fatalf("backup schema version %d %v", v, err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}

			if _, logs = openMain(t, path, true); logs != "" || len(baks(t, path)) != 1 {
				t.Fatalf("the second start did something: %s %v", logs, baks(t, path))
			}
		})
	}
}

// TestAdoptionBackupIsNeverSkipped: a copy left by an earlier upgrade has
// the name the adoption would use; both are kept.
func TestAdoptionBackupIsNeverSkipped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "orbit.db")
	v040.Write(t, path)
	stale := fmt.Sprintf("%s.pre-%d.bak", path, firstAfterV040)
	if err := os.WriteFile(stale, []byte("earlier"), 0o600); err != nil {
		t.Fatal(err)
	}
	openMain(t, path, true)
	if b, err := os.ReadFile(stale); err != nil || string(b) != "earlier" {
		t.Fatalf("the earlier copy changed: %q %v", b, err)
	}
	next := fmt.Sprintf("%s.pre-%d-2.bak", path, firstAfterV040)
	if v, err := SchemaVersion(context.Background(), rawOpen(t, next)); err != nil || v != v040.Version {
		t.Fatalf("adoption backup: %d %v", v, err)
	}
}

func TestAdoptionWithoutBackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "orbit.db")
	v040.Write(t, path)
	if openMain(t, path, false); len(baks(t, path)) != 0 {
		t.Fatalf("backups %v with backup_before_migrate off", baks(t, path))
	}
}

// TestRefusedMigrations: a database with newer, unknown or out-of-order
// migrations is refused by name, in the old format and in the new one, and
// is left as it was.
func TestRefusedMigrations(t *testing.T) {
	file := func(n int) *fstest.MapFile {
		return &fstest.MapFile{Data: fmt.Appendf(nil, "CREATE TABLE t%d(a INTEGER) STRICT;", n)}
	}
	files := func(ns ...int) fstest.MapFS {
		fs := fstest.MapFS{}
		for _, n := range ns {
			fs[fmt.Sprintf("1000000000000000%d_t%d_up.sql", n, n)] = file(n)
		}
		return fs
	}
	for name, tc := range map[string]struct {
		applied, known []int
		want           error
		version        string
	}{
		"newer":        {[]int{1, 3}, []int{1}, sqlmigrate.ErrTooNew, "10000000000000003"},
		"unknown":      {[]int{1, 2, 3}, []int{1, 3}, sqlmigrate.ErrUnknown, "10000000000000002"},
		"out of order": {[]int{1, 3}, []int{1, 2, 3}, sqlmigrate.ErrOutOfOrder, "10000000000000002"},
	} {
		for _, format := range []string{"old", "new"} {
			t.Run(name+"/"+format, func(t *testing.T) {
				ctx := context.Background()
				path := filepath.Join(t.TempDir(), "x.db")
				db, err := Open(ctx, Options{Path: path, Migrations: files(tc.applied...)})
				if err != nil {
					t.Fatal(err)
				}
				db.Close()
				if format == "old" {
					rawExec(t, path, `ALTER TABLE schema_migrations RENAME TO n`,
						`CREATE TABLE schema_migrations(version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at INTEGER NOT NULL) STRICT`,
						`INSERT INTO schema_migrations SELECT version, name, applied_at FROM n`, `DROP TABLE n`)
				}
				const state = `SELECT coalesce(sql, name) FROM sqlite_master UNION ALL SELECT version || name FROM schema_migrations`
				before := list(t, rawOpen(t, path), state)
				_, err = Open(ctx, Options{Path: path, Migrations: files(tc.known...), BackupBeforeMigrate: true})
				if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.version) || !strings.Contains(err.Error(), "x.db") {
					t.Fatalf("got %v, want %v naming %s", err, tc.want, tc.version)
				}
				t.Log(err)
				if after := list(t, rawOpen(t, path), state); strings.Join(after, "|") != strings.Join(before, "|") || len(baks(t, path)) != 0 {
					t.Fatalf("a refused start changed the database: %v, was %v", after, before)
				}
			})
		}
	}
}

func TestSchemaVersionNeedsAnOrbitDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	rawExec(t, path, `CREATE TABLE other(a)`)
	if _, err := SchemaVersion(context.Background(), rawOpen(t, path)); err == nil {
		t.Fatal("a database without migrations has a version")
	}
}
