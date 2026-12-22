package views

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/api"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/changes"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/events"
	"github.com/aurimasniekis/go-orbit/internal/store"
	"github.com/aurimasniekis/go-orbit/migrations"
	"github.com/aurimasniekis/go-x/clock"
	"github.com/aurimasniekis/go-x/sqlitedb"
)

type folderEnv struct {
	svc      *Service
	db       *store.DB
	ann, bob context.Context
	sys      context.Context
}

func newFolderEnv(t *testing.T, opts ...sqlitedb.Option) *folderEnv {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(ctx, store.Options{Path: t.TempDir() + "/orbit.db", Migrations: migrations.Main(), SQLite: opts})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, u := range []string{"usr_ann", "usr_bob", "usr_cid"} {
		if _, err := db.W.ExecContext(ctx, `INSERT INTO users (id, username, role, created_at, updated_at) VALUES (?, ?, 'member', 1, 1)`, u, u[4:]); err != nil {
			t.Fatal(err)
		}
	}
	clk := clock.NewFake(time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC))
	e := &folderEnv{db: db, svc: New(domain.Deps{DB: db, Clock: clk, Events: &events.Recorder{Enabled: true, Source: "test"},
		Changes: changes.NewHub(), Loc: time.UTC})}
	e.ann = auth.WithPrincipal(ctx, &auth.Principal{Kind: auth.KindUser, UserID: "usr_ann"})
	e.bob = auth.WithPrincipal(ctx, &auth.Principal{Kind: auth.KindUser, UserID: "usr_bob"})
	e.sys = auth.WithPrincipal(ctx, &auth.Principal{Kind: auth.KindSystem})
	return e
}

func (e *folderEnv) folder(t *testing.T, ctx context.Context, name, parent string) *Folder {
	t.Helper()
	in := FolderInput{Name: name}
	if parent != "" {
		in.ParentID = &parent
	}
	f, err := e.svc.CreateFolder(ctx, in)
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	return f
}

func (e *folderEnv) view(t *testing.T, ctx context.Context, name string, shared ...string) *View {
	t.Helper()
	v, err := e.svc.Create(ctx, ViewInput{Name: name, SharedWith: shared})
	if err != nil {
		t.Fatalf("create view %s: %v", name, err)
	}
	return v
}

func (e *folderEnv) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := e.db.W.ExecContext(context.Background(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func (e *folderEnv) scalar(t *testing.T, q string, args ...any) string {
	t.Helper()
	var s *string
	if err := e.db.R.QueryRowContext(context.Background(), q, args...).Scan(&s); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if s == nil {
		return "<nil>"
	}
	return *s
}

func ptr[T any](v T) *T { return &v }

func errCode(err error) string {
	var ae *api.Error
	if errors.As(err, &ae) {
		return ae.Code()
	}
	var ve domain.ValidationError
	if errors.As(err, &ve) {
		return "validation:" + ve.Fields[0].Field
	}
	var nf domain.NotFoundError
	if errors.As(err, &nf) {
		return "not_found"
	}
	var ce domain.ConflictError
	if errors.As(err, &ce) {
		return "conflict"
	}
	if errors.Is(err, domain.ErrRevisionMismatch) {
		return "revision"
	}
	if err == nil {
		return ""
	}
	return err.Error()
}

func names(list []Folder) string {
	var b []string
	for _, f := range list {
		b = append(b, strings.Repeat("  ", f.Depth-1)+f.Name+"("+strconv.Itoa(f.ViewCount)+")")
	}
	return strings.Join(b, "\n")
}

func TestFolderTreeOrderDepthAndCounts(t *testing.T) {
	e := newFolderEnv(t)
	travel := e.folder(t, e.ann, "Travel", "")
	home := e.folder(t, e.ann, "home", "")
	japan := e.folder(t, e.ann, "Japan", travel.ID)
	e.folder(t, e.ann, "Alps", travel.ID)
	tokyo := e.folder(t, e.ann, "Tokyo", japan.ID)
	if japan.Depth != 2 || tokyo.Depth != 3 || len(tokyo.Path) != 2 || tokyo.Path[0].ID != travel.ID || tokyo.Path[1].ID != japan.ID {
		t.Fatalf("tokyo %+v", tokyo)
	}
	if travel.Position != 0 || home.Position != 1 || japan.Position != 0 || *japan.ParentID != travel.ID || travel.ParentID != nil {
		t.Fatalf("positions: travel %d home %d japan %d", travel.Position, home.Position, japan.Position)
	}
	// Two of ann's views and one view bob shared with her (filed through her prefs).
	v1, v2 := e.view(t, e.ann, "Sushi"), e.view(t, e.ann, "Ramen")
	shared := e.view(t, e.bob, "Bob's list", "usr_ann")
	e.exec(t, `UPDATE views SET folder_id = ? WHERE id IN (?, ?)`, japan.ID, v1.ID, v2.ID)
	e.exec(t, `INSERT INTO view_prefs (view_id, user_id, folder_id, created_at, updated_at) VALUES (?, 'usr_ann', ?, 1, 1)`, shared.ID, japan.ID)
	// Bob's own placement of his view is not counted for ann.
	bobs := e.folder(t, e.bob, "Bob's", "")
	e.exec(t, `UPDATE views SET folder_id = ? WHERE id = ?`, bobs.ID, shared.ID)

	list, err := e.svc.ListFolders(e.ann)
	if err != nil {
		t.Fatal(err)
	}
	// Siblings order by position first: Travel (0) before home (1).
	want := "Travel(0)\n  Japan(3)\n    Tokyo(0)\n  Alps(0)\nhome(0)"
	if got := names(list); got != want {
		t.Fatalf("ann's tree:\n%s\nwant:\n%s", got, want)
	}
	if bl, _ := e.svc.ListFolders(e.bob); names(bl) != "Bob's(1)" {
		t.Fatalf("bob's tree: %s", names(bl))
	}
	if g, err := e.svc.GetFolder(e.ann, japan.ID); err != nil || g.ViewCount != 3 || g.Depth != 2 {
		t.Fatalf("get japan %+v %v", g, err)
	}
	// Equal positions fall back to the name, case-insensitively.
	e.exec(t, `UPDATE view_folders SET position = 0 WHERE owner_id = 'usr_ann' AND parent_id IS NULL`)
	list, _ = e.svc.ListFolders(e.ann)
	if list[0].Name != "home" {
		t.Fatalf("name order: %s", names(list))
	}
	// The system principal sees every folder.
	if all, _ := e.svc.ListFolders(e.sys); len(all) != 6 {
		t.Fatalf("system sees %d folders", len(all))
	}
}

func TestFolderValidation(t *testing.T) {
	e := newFolderEnv(t)
	many := make([]string, 51)
	for i := range many {
		many[i] = "usr_x" + strconv.Itoa(i)
	}
	for _, tc := range []struct {
		name string
		in   FolderInput
		want string
	}{
		{"empty name", FolderInput{Name: "  "}, "validation:name"},
		{"long name", FolderInput{Name: strings.Repeat("é", 81)}, "validation:name"},
		{"bad icon", FolderInput{Name: "a", Icon: "Folder Open"}, "validation:icon"},
		{"long description", FolderInput{Name: "a", Description: strings.Repeat("x", 501)}, "validation:description"},
		{"negative position", FolderInput{Name: "a", Position: ptr(-1)}, "validation:position"},
		{"unknown user", FolderInput{Name: "a", SharedWith: []string{"usr_nobody"}}, "validation:shared_with"},
		{"owner", FolderInput{Name: "a", SharedWith: []string{"usr_bob", "usr_ann"}}, "validation:shared_with"},
		{"more than 50", FolderInput{Name: "a", SharedWith: many}, "validation:shared_with"},
		{"unknown parent", FolderInput{Name: "a", ParentID: ptr("vfd_nope")}, "not_found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := e.svc.CreateFolder(e.ann, tc.in); errCode(err) != tc.want {
				t.Fatalf("got %v (%s), want %s", err, errCode(err), tc.want)
			}
		})
	}
	if _, err := e.svc.CreateFolder(e.sys, FolderInput{Name: "a"}); errCode(err) != "validation:owner" {
		t.Fatalf("system create: %v", err)
	}
	// Valid shares are stored, de-duplicated, in order.
	f, err := e.svc.CreateFolder(e.ann, FolderInput{Name: " Family ", Icon: "folder-heart", SharedWith: []string{"usr_cid", "usr_bob", "usr_cid"}})
	if err != nil || f.Name != "Family" || !slices.Equal(f.SharedWith, []string{"usr_cid", "usr_bob"}) {
		t.Fatalf("shared folder %+v %v", f, err)
	}
	if e.scalar(t, `SELECT shared_with FROM view_folders WHERE id = ?`, f.ID) != `["usr_cid","usr_bob"]` {
		t.Fatal("shared_with not stored")
	}
}

func TestUnsharedFolderIsOwnerOnly(t *testing.T) {
	e := newFolderEnv(t)
	// A folder nobody shares with bob does not exist for him.
	f, err := e.svc.CreateFolder(e.ann, FolderInput{Name: "Family", SharedWith: []string{"usr_cid"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.GetFolder(e.bob, f.ID); errCode(err) != "not_found" {
		t.Fatalf("bob get: %v", err)
	}
	if l, _ := e.svc.ListFolders(e.bob); len(l) != 0 {
		t.Fatalf("bob lists %s", names(l))
	}
	if _, err := e.svc.UpdateFolder(e.bob, f.ID, 0, FolderInput{Name: "x"}); errCode(err) != "not_found" {
		t.Fatalf("bob update: %v", err)
	}
	if _, err := e.svc.DeleteFolder(e.bob, f.ID, 0, false); errCode(err) != "not_found" {
		t.Fatalf("bob delete: %v", err)
	}
	// Another user's folder as a parent: not found, never "not yours".
	if _, err := e.svc.CreateFolder(e.bob, FolderInput{Name: "x", ParentID: &f.ID}); errCode(err) != "not_found" {
		t.Fatalf("bob create in ann's: %v", err)
	}
	mine := e.folder(t, e.bob, "Mine", "")
	if _, err := e.svc.UpdateFolder(e.bob, mine.ID, 0, FolderInput{Name: "Mine", ParentID: &f.ID}); errCode(err) != "not_found" {
		t.Fatalf("bob move into ann's: %v", err)
	}
	// The system principal can see both, and still cannot mix owners.
	if _, err := e.svc.UpdateFolder(e.sys, mine.ID, 0, FolderInput{Name: "Mine", ParentID: &f.ID}); errCode(err) != "folder_not_yours" {
		t.Fatalf("system cross-owner move: %v", err)
	}
	if got, _ := e.svc.GetFolder(e.bob, mine.ID); got.ParentID != nil {
		t.Fatal("bob's folder moved")
	}
}

func TestFolderCycleAndDepth(t *testing.T) {
	e := newFolderEnv(t)
	a := e.folder(t, e.ann, "A", "")
	b := e.folder(t, e.ann, "B", a.ID)
	c := e.folder(t, e.ann, "C", b.ID)
	d := e.folder(t, e.ann, "D", c.ID)
	if d.Depth != 4 {
		t.Fatalf("depth %d", d.Depth)
	}
	if _, err := e.svc.CreateFolder(e.ann, FolderInput{Name: "E", ParentID: &d.ID}); errCode(err) != "folder_too_deep" {
		t.Fatalf("fifth level: %v", err)
	}
	x := e.folder(t, e.ann, "X", "")
	y := e.folder(t, e.ann, "Y", x.ID) // X is a 2-level subtree
	move := func(f *Folder, parent string) error {
		cur, err := e.svc.GetFolder(e.ann, f.ID)
		if err != nil {
			t.Fatal(err)
		}
		_, err = e.svc.UpdateFolder(e.ann, f.ID, cur.Revision, FolderInput{Name: cur.Name, ParentID: &parent})
		return err
	}
	for _, tc := range []struct {
		name   string
		folder *Folder
		parent string
		want   string
	}{
		{"into itself", a, a.ID, "folder_cycle"},
		{"into its child", a, b.ID, "folder_cycle"},
		{"into a descendant", a, d.ID, "folder_cycle"},
		{"2-level subtree under depth 3", x, c.ID, "folder_too_deep"},
		{"3-level subtree under depth 2", b, y.ID, "folder_too_deep"},
		{"2-level subtree under depth 2", x, b.ID, ""},
		{"back to the top level", x, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := move(tc.folder, tc.parent); errCode(err) != tc.want {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
	if got, _ := e.svc.GetFolder(e.ann, a.ID); got.ParentID != nil || got.Revision != 1 {
		t.Fatalf("a changed: %+v", got)
	}
}

func TestFolderLimit(t *testing.T) {
	e := newFolderEnv(t)
	for i := range MaxFolders {
		e.exec(t, `INSERT INTO view_folders (id, owner_id, name, created_at, updated_at) VALUES (?, 'usr_ann', 'f', 1, 1)`, "vfd_"+strconv.Itoa(i))
	}
	if _, err := e.svc.CreateFolder(e.ann, FolderInput{Name: "one more"}); errCode(err) != "too_many_folders" {
		t.Fatalf("201st folder: %v", err)
	}
	if _, err := e.svc.CreateFolder(e.bob, FolderInput{Name: "bob's first"}); err != nil {
		t.Fatalf("the limit is per user: %v", err)
	}
}

func TestUpdateFolder(t *testing.T) {
	e := newFolderEnv(t)
	a, b := e.folder(t, e.ann, "A", ""), e.folder(t, e.ann, "B", "")
	e.folder(t, e.ann, "B1", b.ID)
	if _, err := e.svc.UpdateFolder(e.ann, a.ID, a.Revision+1, FolderInput{Name: "A"}); errCode(err) != "revision" {
		t.Fatalf("stale revision: %v", err)
	}
	// Omitted parent and position keep the place.
	got, err := e.svc.UpdateFolder(e.ann, b.ID, b.Revision, FolderInput{Name: "Bee", Icon: "plane", Description: "d", SharedWith: []string{"usr_bob"}})
	if err != nil || got.Name != "Bee" || got.Icon != "plane" || got.Position != b.Position || got.ParentID != nil || got.Revision != 2 ||
		!slices.Equal(got.SharedWith, []string{"usr_bob"}) {
		t.Fatalf("rename %+v %v", got, err)
	}
	// Moving puts it last in the new parent; an explicit position wins.
	got, err = e.svc.UpdateFolder(e.ann, a.ID, 0, FolderInput{Name: "A", ParentID: &b.ID})
	if err != nil || deref(got.ParentID) != b.ID || got.Position != 1 || got.Depth != 2 || len(got.Path) != 1 {
		t.Fatalf("move %+v %v", got, err)
	}
	got, err = e.svc.UpdateFolder(e.ann, a.ID, 0, FolderInput{Name: "A", Position: ptr(7)})
	if err != nil || got.Position != 7 || deref(got.ParentID) != b.ID {
		t.Fatalf("reposition %+v %v", got, err)
	}
	// A full replace without shared_with stops sharing (the same as views).
	got, err = e.svc.UpdateFolder(e.ann, b.ID, 0, FolderInput{Name: "Bee"})
	if err != nil || len(got.SharedWith) != 0 {
		t.Fatalf("unshare %+v %v", got, err)
	}
	// Sharing changes reach everyone in the change feed (recipients gain or lose access); other changes stay private.
	vis := e.scalar(t, `SELECT group_concat(audience, ',') FROM (SELECT CASE scope WHEN '' THEN 'household' ELSE 'private' END AS audience FROM changes WHERE type = 'view_folder' AND id = ? ORDER BY seq)`, b.ID)
	if vis != "private,household,household" {
		t.Fatalf("change visibility of B: %s", vis)
	}
	if n := e.scalar(t, `SELECT count(*) FROM event_outbox WHERE type = 'orbit.view_folder.updated.v1'`); n != "4" {
		t.Fatalf("%s updated events", n)
	}
	if n := e.scalar(t, `SELECT count(*) FROM audit_log WHERE action = 'view_folder.update'`); n != "4" {
		t.Fatalf("%s audit rows", n)
	}
	if p := e.scalar(t, `SELECT payload FROM event_outbox WHERE type = 'orbit.view_folder.created.v1' LIMIT 1`); strings.Contains(p, "name") {
		t.Fatalf("event payload carries more than ids: %s", p)
	}
}

func TestDeleteFolderMovesContentUp(t *testing.T) {
	e := newFolderEnv(t)
	top := e.folder(t, e.ann, "Top", "")
	sibling := e.folder(t, e.ann, "Sibling", top.ID)
	doomed := e.folder(t, e.ann, "Doomed", top.ID)
	sub1, sub2 := e.folder(t, e.ann, "Sub 1", doomed.ID), e.folder(t, e.ann, "Sub 2", doomed.ID)
	deep := e.folder(t, e.ann, "Deep", sub1.ID)
	// Ann's views: one already in Top, two in Doomed (out of name order by position).
	inTop, v1, v2 := e.view(t, e.ann, "In top"), e.view(t, e.ann, "Zebra"), e.view(t, e.ann, "Alpha")
	e.exec(t, `UPDATE views SET folder_id = ?, position = 4 WHERE id = ?`, top.ID, inTop.ID)
	e.exec(t, `UPDATE views SET folder_id = ?, position = 1 WHERE id = ?`, doomed.ID, v1.ID)
	e.exec(t, `UPDATE views SET folder_id = ?, position = 2 WHERE id = ?`, doomed.ID, v2.ID)
	// A view bob shares with ann that she filed in Doomed, between her two.
	shared := e.view(t, e.bob, "Shared", "usr_ann")
	e.exec(t, `INSERT INTO view_prefs (view_id, user_id, folder_id, position, created_at, updated_at) VALUES (?, 'usr_ann', ?, 1, 1, 1)`, shared.ID, doomed.ID)
	// A view cid no longer shares with ann: its dormant preference is not reported.
	gone := e.view(t, e.svcCtx("usr_cid"), "Gone")
	e.exec(t, `INSERT INTO view_prefs (view_id, user_id, folder_id, position, created_at, updated_at) VALUES (?, 'usr_ann', ?, 0, 1, 1)`, gone.ID, doomed.ID)
	// Bob's own view and preferences are not ann's to move.
	bobsView := e.view(t, e.bob, "Bob's")

	if _, err := e.svc.DeleteFolder(e.ann, doomed.ID, doomed.Revision+5, false); errCode(err) != "revision" {
		t.Fatalf("stale delete: %v", err)
	}
	res, err := e.svc.DeleteFolder(e.ann, doomed.ID, doomed.Revision, false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.MovedFolders, []string{sub1.ID, sub2.ID}) {
		t.Fatalf("moved folders %v", res.MovedFolders)
	}
	// Ordered by position then name: Zebra (1), Shared (prefs 1, "S" < "Z"), Alpha (2).
	if !slices.Equal(res.MovedViews, []string{shared.ID, v1.ID, v2.ID}) {
		t.Fatalf("moved views %v (shared %s, zebra %s, alpha %s)", res.MovedViews, shared.ID, v1.ID, v2.ID)
	}
	list, _ := e.svc.ListFolders(e.ann)
	if got := names(list); got != "Top(4)\n  Sibling(0)\n  Sub 1(0)\n    Deep(0)\n  Sub 2(0)" {
		t.Fatalf("tree after delete:\n%s", got)
	}
	for _, tc := range []struct{ q, id, want string }{
		{`SELECT parent_id || ':' || position || ':' || revision FROM view_folders WHERE id = ?`, sub1.ID, top.ID + ":1:2"},
		{`SELECT parent_id || ':' || position || ':' || revision FROM view_folders WHERE id = ?`, sub2.ID, top.ID + ":2:2"},
		{`SELECT parent_id || ':' || revision FROM view_folders WHERE id = ?`, deep.ID, sub1.ID + ":1"},
		{`SELECT parent_id || ':' || position FROM view_folders WHERE id = ?`, sibling.ID, top.ID + ":0"},
		{`SELECT folder_id || ':' || position || ':' || revision FROM views WHERE id = ?`, v1.ID, top.ID + ":6:2"},
		{`SELECT folder_id || ':' || position || ':' || revision FROM views WHERE id = ?`, v2.ID, top.ID + ":7:2"},
		{`SELECT folder_id || ':' || position || ':' || revision FROM view_prefs WHERE view_id = ? AND user_id = 'usr_ann'`, shared.ID, top.ID + ":5:2"},
		{`SELECT folder_id FROM view_prefs WHERE view_id = ? AND user_id = 'usr_ann'`, gone.ID, "<nil>"},
		{`SELECT coalesce(folder_id, 'root') || ':' || revision FROM views WHERE id = ?`, shared.ID, "root:1"},
		{`SELECT coalesce(folder_id, 'root') || ':' || revision FROM views WHERE id = ?`, bobsView.ID, "root:1"},
		{`SELECT count(*) FROM view_folders WHERE id = ?`, doomed.ID, "0"},
	} {
		if got := e.scalar(t, tc.q, tc.id); got != tc.want {
			t.Errorf("%s [%s]: got %s, want %s", tc.q, tc.id, got, tc.want)
		}
	}
	if got := e.scalar(t, `SELECT details FROM audit_log WHERE action = 'view_folder.delete'`); got != `{"deleted_folders":1,"deleted_views":0,"mode":"move","moved_folders":2,"moved_views":3}` {
		t.Errorf("audit %s", got)
	}
	for typ, want := range map[string]string{"orbit.view_folder.deleted.v1": "1", "orbit.view.updated.v1": "2"} {
		if n := e.scalar(t, `SELECT count(*) FROM event_outbox WHERE type = ?`, typ); n != want {
			t.Errorf("%s: %s events, want %s", typ, n, want)
		}
	}
	// Deleting a top-level folder moves its content to the top level.
	top, _ = e.svc.GetFolder(e.ann, top.ID)
	if _, err := e.svc.DeleteFolder(e.ann, top.ID, top.Revision, false); err != nil {
		t.Fatal(err)
	}
	if n := e.scalar(t, `SELECT count(*) FROM views WHERE folder_id IS NOT NULL`); n != "0" {
		t.Fatalf("%s views still in a folder", n)
	}
	list, _ = e.svc.ListFolders(e.ann)
	if got := names(list); got != "Sibling(0)\nSub 1(0)\n  Deep(0)\nSub 2(0)" {
		t.Fatalf("tree after deleting top:\n%s", got)
	}
}

func (e *folderEnv) svcCtx(uid string) context.Context {
	return auth.WithPrincipal(context.Background(), &auth.Principal{Kind: auth.KindUser, UserID: uid})
}

func TestDeleteFolderMovesPlacedSharedFolders(t *testing.T) {
	e := newFolderEnv(t)
	mine := e.folder(t, e.bob, "Mine", "")
	parent := e.folder(t, e.bob, "Parent", "")
	e.exec(t, `UPDATE view_folders SET parent_id = ? WHERE id = ?`, parent.ID, mine.ID)
	theirs, err := e.svc.CreateFolder(e.ann, FolderInput{Name: "Theirs", SharedWith: []string{"usr_bob"}})
	if err != nil {
		t.Fatal(err)
	}
	e.exec(t, `INSERT INTO view_folder_prefs (folder_id, user_id, parent_id, position, created_at, updated_at) VALUES (?, 'usr_bob', ?, 0, 1, 1)`,
		theirs.ID, mine.ID)
	mine, _ = e.svc.GetFolder(e.bob, mine.ID)
	res, err := e.svc.DeleteFolder(e.bob, mine.ID, mine.Revision, false)
	if err != nil || !slices.Equal(res.MovedFolders, []string{theirs.ID}) {
		t.Fatalf("delete %+v %v", res, err)
	}
	if got := e.scalar(t, `SELECT parent_id || ':' || revision FROM view_folder_prefs WHERE folder_id = ?`, theirs.ID); got != parent.ID+":2" {
		t.Fatalf("placement %s", got)
	}
	if got, _ := e.svc.GetFolder(e.ann, theirs.ID); got == nil || got.Revision != 1 {
		t.Fatal("the shared folder itself changed")
	}
}

func TestDeletingUserCascadesFolders(t *testing.T) {
	e := newFolderEnv(t)
	f := e.folder(t, e.ann, "A", "")
	e.folder(t, e.ann, "B", f.ID)
	bobsView := e.view(t, e.bob, "Bob's", "usr_ann")
	e.exec(t, `INSERT INTO view_prefs (view_id, user_id, folder_id, created_at, updated_at) VALUES (?, 'usr_ann', ?, 1, 1)`, bobsView.ID, f.ID)
	e.exec(t, `DELETE FROM users WHERE id = 'usr_ann'`)
	if n := e.scalar(t, `SELECT count(*) FROM view_folders`); n != "0" {
		t.Fatalf("%s folders left", n)
	}
	if n := e.scalar(t, `SELECT count(*) FROM view_prefs`); n != "0" {
		t.Fatalf("%s prefs left", n)
	}
	if n := e.scalar(t, `SELECT count(*) FROM views WHERE id = ?`, bobsView.ID); n != "1" {
		t.Fatal("bob's view went with ann")
	}
}
