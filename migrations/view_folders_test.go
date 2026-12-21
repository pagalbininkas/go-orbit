package migrations_test

import (
	"context"
	"encoding/json"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/changes"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/store"
	"github.com/aurimasniekis/go-orbit/internal/views"
	"github.com/aurimasniekis/go-orbit/migrations"
	"github.com/aurimasniekis/go-x/clock"
)

// viewFoldersVersion is the 17-digit version of the view folders migration
// (looked up, so a restamp before merge needs no test change).
func viewFoldersVersion(t *testing.T) string {
	t.Helper()
	names, err := fs.Glob(migrations.Main(), "*_create_view_folders_up.sql")
	if err != nil || len(names) != 1 {
		t.Fatalf("view folders migration: %v %v", names, err)
	}
	return names[0][:17]
}

// TestViewFoldersMigrationKeepsViews upgrades a v0.1.0 database, and one
// with every migration before view folders (all of the OAuth schema), holding
// custom, shared and personalised views: afterwards every view and
// preference is at the top level (folder_id NULL), list-views returns
// exactly what it returns for the same rows on a new database, and folders
// work, shared ones included.
func TestViewFoldersMigrationKeepsViews(t *testing.T) {
	version := viewFoldersVersion(t)
	// v0.2.0 shipped view folders with OAuth: the folders migration comes
	// after every OAuth migration, so a database that has them all can still
	// take it. Later releases add migrations after it.
	if version <= "20261217010000000" {
		t.Fatalf("view folders migration %s must be newer than every OAuth migration", version)
	}
	for name, base := range map[string]string{"v0.1.0": "20261213000000000", "before view folders": version} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "orbit.db")
			seed := func(db *store.DB) {
				t.Helper()
				for _, q := range []string{
					`INSERT INTO users (id, username, role, created_at, updated_at) VALUES ('usr_ann', 'ann', 'admin', 1, 1), ('usr_bob', 'bob', 'member', 1, 1)`,
					`INSERT INTO views (id, owner_id, slug, name, filter, position, shared_with, created_at, updated_at, revision) VALUES
					('viw_a1', 'usr_ann', 'mine', 'Mine', 'status != "done"', 2, '[]', 5, 6, 3),
					('viw_a2', 'usr_ann', 'family', 'Family', '', 1, '["usr_bob"]', 5, 5, 1),
					('viw_b1', 'usr_bob', 'bobs', 'Bob''s', 'tags has "x"', 0, '["usr_ann"]', 7, 7, 2)`,
					`INSERT INTO view_prefs (view_id, user_id, position, layout, created_at, updated_at, revision) VALUES
					('viw_00000000000000000000000002', 'usr_ann', NULL, 'board', 8, 9, 2),
					('viw_b1', 'usr_ann', 5, NULL, 8, 8, 1)`,
				} {
					if _, err := db.W.ExecContext(ctx, q); err != nil {
						t.Fatalf("%s: %v", q, err)
					}
				}
			}
			// The service reads folder_id, so the reference is the same rows on a new database.
			fresh, err := store.Open(ctx, store.Options{Path: filepath.Join(t.TempDir(), "fresh.db"), Migrations: migrations.Main()})
			if err != nil {
				t.Fatal(err)
			}
			seed(fresh)
			before := listViews(t, fresh)
			fresh.Close()

			db, err := store.Open(ctx, store.Options{Path: path, Migrations: upTo(t, base)})
			if err != nil {
				t.Fatal(err)
			}
			seed(db)
			db.Close()

			db, err = store.Open(ctx, store.Options{Path: path, Migrations: migrations.Main()})
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if after := listViews(t, db); after != before {
				t.Fatalf("list-views changed:\nbefore %s\nafter  %s", before, after)
			}
			var views, prefs, placed, folders int
			if err := db.R.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM views), (SELECT count(*) FROM view_prefs),
				(SELECT count(*) FROM views WHERE folder_id IS NOT NULL) + (SELECT count(*) FROM view_prefs WHERE folder_id IS NOT NULL),
				(SELECT count(*) FROM view_folders) + (SELECT count(*) FROM view_folder_prefs)`).Scan(&views, &prefs, &placed, &folders); err != nil {
				t.Fatal(err)
			}
			if views != 7 || prefs != 2 || placed != 0 || folders != 0 {
				t.Fatalf("after upgrade: %d views, %d prefs, %d placed, %d folders", views, prefs, placed, folders)
			}
			checkFoldersWork(t, db)
		})
	}
}

// checkFoldersWork shares a folder holding a view and files a view in it on
// an upgraded database: the recipient sees both.
func checkFoldersWork(t *testing.T, db *store.DB) {
	t.Helper()
	svc := views.New(domain.Deps{DB: db, Clock: clock.NewFake(time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)), Changes: changes.NewHub(), Loc: time.UTC})
	ann := auth.WithPrincipal(context.Background(), &auth.Principal{Kind: auth.KindUser, UserID: "usr_ann"})
	bob := auth.WithPrincipal(context.Background(), &auth.Principal{Kind: auth.KindUser, UserID: "usr_bob"})
	f, err := svc.CreateFolder(ann, views.FolderInput{Name: "Family", SharedWith: []string{"usr_bob"}})
	if err != nil {
		t.Fatal(err)
	}
	cur, err := svc.Get(ann, "viw_a1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Update(ann, cur.ID, cur.Revision, views.ViewInput{Name: cur.Name, Filter: cur.Filter, FolderID: &f.ID}); err != nil {
		t.Fatal(err)
	}
	folders, err := svc.ListFolders(bob)
	if err != nil || len(folders) != 1 || folders[0].ID != f.ID || !folders[0].ShareRoot || folders[0].ViewCount != 1 {
		t.Fatalf("bob's folders: %+v %v", folders, err)
	}
	if v, err := svc.Get(bob, "viw_a1"); err != nil || v.FolderID == nil || *v.FolderID != f.ID {
		t.Fatalf("bob's view: %+v %v", v, err)
	}
}

func listViews(t *testing.T, db *store.DB) string {
	t.Helper()
	svc := views.New(domain.Deps{DB: db, Clock: clock.NewFake(time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)), Changes: changes.NewHub(), Loc: time.UTC})
	var out []string
	for _, uid := range []string{"usr_ann", "usr_bob"} {
		ctx := auth.WithPrincipal(context.Background(), &auth.Principal{Kind: auth.KindUser, UserID: uid})
		list, err := svc.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(list)
		out = append(out, string(b))
	}
	return strings.Join(out, "\n")
}

// TestViewFoldersSchema pins the rules the schema enforces itself: no folder
// is its own parent, deleting a folder unfiles views and preferences (a
// backstop: the service moves them first) and removes placements of it.
func TestViewFoldersSchema(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, store.Options{Path: filepath.Join(t.TempDir(), "orbit.db"), Migrations: migrations.Main()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(q string) error {
		_, err := db.W.ExecContext(ctx, q)
		return err
	}
	for _, q := range []string{
		`INSERT INTO users (id, username, role, created_at, updated_at) VALUES ('usr_ann', 'ann', 'admin', 1, 1), ('usr_bob', 'bob', 'member', 1, 1)`,
		`INSERT INTO view_folders (id, owner_id, name, created_at, updated_at) VALUES ('vfd_a', 'usr_ann', 'A', 1, 1), ('vfd_b', 'usr_bob', 'B', 1, 1)`,
		`INSERT INTO views (id, owner_id, slug, name, folder_id, created_at, updated_at) VALUES ('viw_1', 'usr_ann', 'one', 'One', 'vfd_a', 1, 1)`,
		`INSERT INTO view_prefs (view_id, user_id, folder_id, created_at, updated_at) VALUES ('viw_1', 'usr_bob', 'vfd_b', 1, 1)`,
		`INSERT INTO view_folder_prefs (folder_id, user_id, parent_id, created_at, updated_at) VALUES ('vfd_a', 'usr_bob', 'vfd_b', 1, 1)`,
	} {
		if err := exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := exec(`UPDATE view_folders SET parent_id = id WHERE id = 'vfd_a'`); err == nil {
		t.Error("a folder became its own parent")
	}
	if err := exec(`INSERT INTO views (id, owner_id, slug, name, folder_id, created_at, updated_at) VALUES ('viw_2', 'usr_ann', 'two', 'Two', 'vfd_x', 1, 1)`); err == nil {
		t.Error("a view in a missing folder was accepted")
	}
	if err := exec(`DELETE FROM view_folders WHERE id = 'vfd_b'`); err != nil {
		t.Fatal(err)
	}
	var prefFolder, placeParent *string
	if err := db.R.QueryRowContext(ctx, `SELECT (SELECT folder_id FROM view_prefs), (SELECT parent_id FROM view_folder_prefs)`).Scan(&prefFolder, &placeParent); err != nil ||
		prefFolder != nil || placeParent != nil {
		t.Fatalf("after deleting B: prefs folder %v, placement parent %v, %v", prefFolder, placeParent, err)
	}
	if err := exec(`DELETE FROM view_folders WHERE id = 'vfd_a'`); err != nil {
		t.Fatal(err)
	}
	var viewFolder *string
	var placements int
	if err := db.R.QueryRowContext(ctx, `SELECT (SELECT folder_id FROM views WHERE id = 'viw_1'), (SELECT count(*) FROM view_folder_prefs)`).Scan(&viewFolder, &placements); err != nil ||
		viewFolder != nil || placements != 0 {
		t.Fatalf("after deleting A: view folder %v, %d placements, %v", viewFolder, placements, err)
	}
}
