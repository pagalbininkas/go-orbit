package migrations_test

import (
	"context"
	"io/fs"
	"path/filepath"
	"slices"
	"testing"
	"testing/fstest"
	"time"

	"github.com/aurimasniekis/go-x/changefeed"

	"github.com/aurimasniekis/go-orbit/internal/changes"
	"github.com/aurimasniekis/go-orbit/internal/store"
	"github.com/aurimasniekis/go-orbit/migrations"
)

// upTo returns the main migrations older than version (a 17-digit prefix).
func upTo(t *testing.T, version string) fs.FS {
	t.Helper()
	out := fstest.MapFS{}
	err := fs.WalkDir(migrations.Main(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || path[:17] >= version {
			return err
		}
		b, err := fs.ReadFile(migrations.Main(), path)
		out[path] = &fstest.MapFile{Data: b}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestRelaxChangeKindsKeepsRowsAndCounter upgrades a database with change
// rows (the newest one pruned) across the changes rebuild: rows and their
// sequence numbers survive, the AUTOINCREMENT counter is not reset (a pruned
// number is never reused), and any well-formed kind is accepted.
func TestRelaxChangeKindsKeepsRowsAndCounter(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "orbit.db")
	db, err := store.Open(ctx, store.Options{Path: path, Migrations: upTo(t, "20261210020000000")})
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"item", "view", "person", "rule"} {
		if _, err := db.W.ExecContext(ctx, `INSERT INTO changes (kind, id, action, at, owner_id, visibility) VALUES (?, ?, 'created', 7, NULL, 'household')`,
			k, k+"_1"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.W.ExecContext(ctx, `DELETE FROM changes WHERE seq = 4`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W.ExecContext(ctx, `INSERT INTO changes (kind, id, action, at) VALUES ('reminder', 'x', 'created', 1)`); err == nil {
		t.Fatal("the old CHECK accepted a kind it does not list")
	}
	db.Close()

	db, err = store.Open(ctx, store.Options{Path: path, Migrations: upTo(t, "20261222030000000")})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var rows, maxSeq int
	var vis string
	if err := db.R.QueryRowContext(ctx, `SELECT count(*), max(seq), min(visibility) FROM changes`).Scan(&rows, &maxSeq, &vis); err != nil {
		t.Fatal(err)
	}
	if rows != 3 || maxSeq != 3 || vis != "household" {
		t.Fatalf("after the rebuild: %d rows, max seq %d, visibility %q", rows, maxSeq, vis)
	}
	var tables int
	_ = db.R.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE name IN ('changes_new', 'changes_at')`).Scan(&tables)
	if tables != 1 {
		t.Fatalf("schema objects: %d (want the index only)", tables)
	}

	kinds := []string{"pulse_rule", "pulse_event", "webhook_delivery", "reminder", "notification_prefs", "telegram_link", "push_subscription"}
	for i, k := range kinds {
		var seq int
		if err := db.W.QueryRowContext(ctx, `INSERT INTO changes (kind, id, action, at) VALUES (?, 'x', 'updated', 9) RETURNING seq`, k).Scan(&seq); err != nil {
			t.Fatalf("%s: %v", k, err)
		}
		if seq != 5+i {
			t.Fatalf("%s got seq %d, want %d (the pruned number 4 must not be reused)", k, seq, 5+i)
		}
	}
	for _, bad := range []string{"", "Item", "pulse-rule", "a b", "averyveryveryverylongkindnamethatistoolong"} {
		if _, err := db.W.ExecContext(ctx, `INSERT INTO changes (kind, id, action, at) VALUES (?, 'x', 'created', 1)`, bad); err == nil {
			t.Fatalf("kind %q accepted", bad)
		}
	}
}

// TestChangesMoveToChangefeed: every change keeps its sequence number and its
// audience, and the counter goes on after the newest number ever used, also
// when that row, or every row, was pruned.
func TestChangesMoveToChangefeed(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		prune string
		want  []changefeed.Change
	}{
		"rows": {`DELETE FROM changes WHERE seq IN (1, 7)`, []changefeed.Change{
			{Seq: 2, At: 20, Scope: "", Type: "label_key", ID: "nobodys", Action: "updated"},
			{Seq: 3, At: 30, Scope: "usr_a", Type: "item", ID: "private", Action: "deleted"},
			{Seq: 4, At: 40, Scope: "", Type: "view", ID: "shared", Action: "created"},
			{Seq: 5, At: 50, Scope: "usr_b", Type: "reminder", ID: "bobs", Action: "created"},
			{Seq: 6, At: 60, Scope: "", Type: "person", ID: "all", Action: "created"},
		}},
		"all pruned": {`DELETE FROM changes`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "orbit.db")
			db, err := store.Open(ctx, store.Options{Path: path, Migrations: upTo(t, "20261222030000000")})
			if err != nil {
				t.Fatal(err)
			}
			for _, q := range []string{`INSERT INTO changes (kind, id, action, at, owner_id, visibility) VALUES
				('item', 'pruned', 'created', 10, 'usr_a', 'private'), ('label_key', 'nobodys', 'updated', 20, NULL, 'private'),
				('item', 'private', 'deleted', 30, 'usr_a', 'private'), ('view', 'shared', 'created', 40, 'usr_a', 'household'),
				('reminder', 'bobs', 'created', 50, 'usr_b', 'private'), ('person', 'all', 'created', 60, NULL, 'household'),
				('item', 'pruned', 'created', 70, 'usr_a', 'private')`, tc.prune} {
				if _, err := db.W.ExecContext(ctx, q); err != nil {
					t.Fatal(err)
				}
			}
			db.Close()

			if db, err = store.Open(ctx, store.Options{Path: path, Migrations: migrations.Main()}); err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := changefeed.Verify(ctx, db.R); err != nil {
				t.Fatal(err)
			}
			got, err := changefeed.Since(ctx, db.R, 0, 100)
			if err != nil || !slices.Equal(got, tc.want) {
				t.Fatalf("after the upgrade %+v %v", got, err)
			}
			if err := db.Tx(ctx, func(tx *store.Tx) error {
				return changes.Record(ctx, tx, time.UnixMilli(80), changes.Change{Kind: "item", ID: "new", Action: changes.Created, OwnerID: "usr_a"})
			}); err != nil {
				t.Fatal(err)
			}
			if n, err := changefeed.Latest(ctx, db.R); err != nil || n != 8 {
				t.Fatalf("the next change got number %d, want 8 (%v)", n, err)
			}
		})
	}
}
