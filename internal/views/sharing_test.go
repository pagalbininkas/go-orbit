package views

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// shareFixture is ann's tree, partly shared with bob:
//
//	Family (shared with bob)
//	  Trips
//	    Flights (ann's view)
//	  Cid's (cid's view shared with ann, filed here by ann)
//	Secret (private)
//	  Direct (ann's view shared with bob directly)
//	Private (ann's view at the top level)
type shareFixture struct {
	family, trips, secret *Folder
	flights, cids, direct *View
	private               *View
}

func newShareFixture(t *testing.T, e *folderEnv) *shareFixture {
	t.Helper()
	x := &shareFixture{}
	var err error
	if x.family, err = e.svc.CreateFolder(e.ann, FolderInput{Name: "Family", SharedWith: []string{"usr_bob"}}); err != nil {
		t.Fatal(err)
	}
	x.trips = e.folder(t, e.ann, "Trips", x.family.ID)
	x.secret = e.folder(t, e.ann, "Secret", "")
	x.flights = e.viewIn(t, e.ann, "Flights", x.trips.ID)
	cid := e.as("usr_cid")
	x.cids = e.view(t, cid, "Cid's", "usr_ann")
	if _, err := e.svc.Arrange(e.ann, Arrangement{FolderID: x.family.ID, Views: []string{x.cids.ID}}); err != nil {
		t.Fatal(err)
	}
	if x.direct, err = e.svc.Create(e.ann, ViewInput{Name: "Direct", FolderID: &x.secret.ID, SharedWith: []string{"usr_bob"}}); err != nil {
		t.Fatal(err)
	}
	x.private = e.view(t, e.ann, "Private")
	return x
}

func (e *folderEnv) as(uid string) context.Context { return e.svcCtx(uid) }

func (e *folderEnv) viewIn(t *testing.T, ctx context.Context, name, folder string) *View {
	t.Helper()
	v, err := e.svc.Create(ctx, ViewInput{Name: name, FolderID: &folder})
	if err != nil {
		t.Fatalf("create view %s: %v", name, err)
	}
	return v
}

func viewNames(list []View) string {
	var out []string
	for _, v := range list {
		if !v.System {
			out = append(out, v.Name+"@"+deref(v.FolderID))
		}
	}
	return strings.Join(out, ",")
}

func TestSharedFolderRecipientSees(t *testing.T) {
	e := newFolderEnv(t)
	x := newShareFixture(t, e)

	list, err := e.svc.ListFolders(e.bob)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(list); got != "Family(0)\n  Trips(1)" {
		t.Fatalf("bob's tree:\n%s", got)
	}
	fam, trips := list[0], list[1]
	if !fam.ShareRoot || fam.ParentID != nil || trips.ShareRoot || deref(trips.ParentID) != x.family.ID || trips.Depth != 2 {
		t.Fatalf("roots: %+v %+v", fam, trips)
	}
	if len(fam.SharedWith) != 0 || fam.OwnerID != "usr_ann" || fam.Subtree != nil {
		t.Fatalf("recipient sees sharing details: %+v", fam)
	}
	// The owner sees the third person's view in Family; bob does not.
	if l, _ := e.svc.ListFolders(e.ann); !strings.HasPrefix(names(l), "Family(1)\n  Trips(1)") || len(l[0].SharedWith) != 1 {
		t.Fatalf("ann's tree:\n%s", names(l))
	}
	views, err := e.svc.List(e.bob)
	if err != nil {
		t.Fatal(err)
	}
	// The direct share stays at bob's top level: ann's private folder never shows.
	if got := viewNames(views); got != "Flights@"+x.trips.ID+",Direct@" {
		t.Fatalf("bob's views: %s", got)
	}
	got, err := e.svc.GetFolder(e.bob, x.trips.ID)
	if err != nil || len(got.Path) != 1 || got.Path[0].ID != x.family.ID || got.Depth != 2 {
		t.Fatalf("trips for bob: %+v %v", got, err)
	}
	if in, err := e.svc.ListIn(e.bob, x.trips.ID); err != nil || viewNames(in) != "Flights@"+x.trips.ID {
		t.Fatalf("list-views folder=trips: %s %v", viewNames(in), err)
	}
	if in, _ := e.svc.ListIn(e.bob, x.family.ID); len(in) != 0 {
		t.Fatalf("bob sees %s in Family", viewNames(in))
	}
	for name, err := range map[string]error{
		"secret folder": func() error { _, err := e.svc.GetFolder(e.bob, x.secret.ID); return err }(),
		"cid's view":    func() error { _, err := e.svc.Get(e.bob, x.cids.ID); return err }(),
		"private view":  func() error { _, err := e.svc.Get(e.bob, x.private.ID); return err }(),
		"list secret":   func() error { _, err := e.svc.ListIn(e.bob, x.secret.ID); return err }(),
	} {
		if errCode(err) != "not_found" {
			t.Errorf("%s: %v", name, err)
		}
	}
	if v, err := e.svc.Get(e.bob, x.flights.ID); err != nil || deref(v.FolderID) != x.trips.ID {
		t.Fatalf("flights for bob: %+v %v", v, err)
	}
	// Other people a view is shared with are the owner's business.
	cur, _ := e.svc.Get(e.ann, x.flights.ID)
	if _, err := e.svc.Update(e.ann, x.flights.ID, cur.Revision, ViewInput{Name: "Flights", FolderID: &x.trips.ID, SharedWith: []string{"usr_cid"}}); err != nil {
		t.Fatal(err)
	}
	if v, _ := e.svc.Get(e.bob, x.flights.ID); len(v.SharedWith) != 0 {
		t.Fatalf("bob sees shared_with %v", v.SharedWith)
	}
	if v, _ := e.svc.Get(e.bob, x.direct.ID); !slices.Equal(v.SharedWith, []string{"usr_bob"}) {
		t.Fatalf("bob sees direct shared_with %v", v.SharedWith)
	}
	// cid is in nobody's share: nothing.
	if l, _ := e.svc.ListFolders(e.as("usr_cid")); len(l) != 0 {
		t.Fatalf("cid sees %s", names(l))
	}
}

func TestSharedFolderIsReadOnlyForRecipient(t *testing.T) {
	e := newFolderEnv(t)
	x := newShareFixture(t, e)
	mine := e.folder(t, e.bob, "Mine", "")
	bobs := e.viewIn(t, e.bob, "Bob's", mine.ID)
	fam, _ := e.svc.GetFolder(e.bob, x.family.ID)
	flights, _ := e.svc.Get(e.bob, x.flights.ID)
	for _, tc := range []struct {
		name string
		do   func() error
		want string
	}{
		{"file own view into shared", func() error {
			_, err := e.svc.Update(e.bob, bobs.ID, bobs.Revision, ViewInput{Name: bobs.Name, FolderID: &x.trips.ID})
			return err
		}, "folder_not_yours"},
		{"create view in shared", func() error {
			_, err := e.svc.Create(e.bob, ViewInput{Name: "x", FolderID: &x.trips.ID})
			return err
		}, "folder_not_yours"},
		{"create subfolder in shared", func() error {
			_, err := e.svc.CreateFolder(e.bob, FolderInput{Name: "x", ParentID: &x.trips.ID})
			return err
		}, "folder_not_yours"},
		{"rename share root", func() error {
			_, err := e.svc.UpdateFolder(e.bob, x.family.ID, fam.Revision, FolderInput{Name: "Mine now"})
			return err
		}, "conflict"},
		{"reshare share root", func() error {
			_, err := e.svc.UpdateFolder(e.bob, x.family.ID, fam.Revision, FolderInput{Name: "Family", SharedWith: []string{"usr_cid"}})
			return err
		}, "conflict"},
		{"move inner folder", func() error {
			_, err := e.svc.UpdateFolder(e.bob, x.trips.ID, 0, FolderInput{Name: "Trips", ParentID: ptr("")})
			return err
		}, "conflict"},
		{"delete share root", func() error { _, err := e.svc.DeleteFolder(e.bob, x.family.ID, 0, false); return err }, "conflict"},
		{"delete inner", func() error { _, err := e.svc.DeleteFolder(e.bob, x.trips.ID, 0, true); return err }, "conflict"},
		{"edit view inside", func() error {
			_, err := e.svc.Update(e.bob, x.flights.ID, flights.Revision, ViewInput{Name: "Mine"})
			return err
		}, "conflict"},
		{"refile view inside", func() error {
			_, err := e.svc.Update(e.bob, x.flights.ID, flights.Revision, ViewInput{Name: flights.Name, Filter: flights.Filter, Layout: flights.Layout,
				FolderID: &mine.ID})
			return err
		}, "folder_not_yours"},
		{"delete view inside", func() error { return e.svc.Delete(e.bob, x.flights.ID, 0) }, "conflict"},
		{"arrange view inside", func() error {
			_, err := e.svc.Arrange(e.bob, Arrangement{FolderID: mine.ID, Views: []string{x.flights.ID}})
			return err
		}, "folder_not_yours"},
		{"arrange inner folder", func() error {
			_, err := e.svc.Arrange(e.bob, Arrangement{FolderID: mine.ID, Folders: []string{x.trips.ID}})
			return err
		}, "folder_not_yours"},
		{"arrange into shared", func() error {
			_, err := e.svc.Arrange(e.bob, Arrangement{FolderID: x.trips.ID, Views: []string{bobs.ID}})
			return err
		}, "folder_not_yours"},
		{"place into shared", func() error {
			_, err := e.svc.UpdateFolder(e.bob, mine.ID, 0, FolderInput{Name: "Mine", ParentID: &x.trips.ID})
			return err
		}, "folder_not_yours"},
		{"secret id", func() error {
			_, err := e.svc.UpdateFolder(e.bob, x.secret.ID, 0, FolderInput{Name: "x"})
			return err
		}, "not_found"},
		{"secret as target", func() error {
			_, err := e.svc.Arrange(e.bob, Arrangement{FolderID: x.secret.ID, Views: []string{bobs.ID}})
			return err
		}, "not_found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.do(); errCode(err) != tc.want {
				t.Fatalf("got %v (%s), want %s", err, errCode(err), tc.want)
			}
		})
	}
	// The order-views call skips views inside a share: the owner's order stays.
	if _, err := e.svc.Order(e.bob, []string{bobs.ID, x.flights.ID}); err != nil {
		t.Fatal(err)
	}
	if n := e.scalar(t, `SELECT count(*) FROM view_prefs WHERE view_id = ? AND user_id = 'usr_bob'`, x.flights.ID); n != "0" {
		t.Fatalf("bob's order was saved for a view inside the share: %s", n)
	}
}

func TestRecipientPlacesShareRoot(t *testing.T) {
	e := newFolderEnv(t)
	x := newShareFixture(t, e)
	mine := e.folder(t, e.bob, "Mine", "")
	annBefore, _ := e.svc.ListFolders(e.ann)
	before, _ := e.svc.GetFolder(e.bob, x.family.ID)

	if _, err := e.svc.Arrange(e.bob, Arrangement{FolderID: mine.ID, Folders: []string{x.family.ID}}); err != nil {
		t.Fatal(err)
	}
	list, _ := e.svc.ListFolders(e.bob)
	if got := names(list); got != "Mine(0)\n  Family(0)\n    Trips(1)" {
		t.Fatalf("bob's tree:\n%s", got)
	}
	trips, _ := e.svc.GetFolder(e.bob, x.trips.ID)
	if len(trips.Path) != 2 || trips.Path[0].ID != mine.ID || trips.Path[1].ID != x.family.ID || trips.Depth != 3 {
		t.Fatalf("path %+v", trips.Path)
	}
	fam, _ := e.svc.GetFolder(e.bob, x.family.ID)
	if fam.Revision <= before.Revision || deref(fam.ParentID) != mine.ID {
		t.Fatalf("placement: rev %d -> %d, parent %v", before.Revision, fam.Revision, fam.ParentID)
	}
	// The owner sees no trace of it.
	if annAfter, _ := e.svc.ListFolders(e.ann); !slices.EqualFunc(annBefore, annAfter, func(a, b Folder) bool {
		return a.ID == b.ID && a.Revision == b.Revision && deref(a.ParentID) == deref(b.ParentID) && a.Position == b.Position
	}) {
		t.Fatal("ann's folders changed")
	}
	if n := e.scalar(t, `SELECT count(*) FROM changes WHERE type = 'view_folder' AND id = ? AND scope <> 'usr_bob'`, x.family.ID); n != "1" {
		t.Fatalf("placement change rows visible beyond bob: %s (only the create row is ann's)", n)
	}
	// Back to the top level with update-view-folder: the recipient's ETag guards it.
	if _, err := e.svc.UpdateFolder(e.bob, x.family.ID, before.Revision, FolderInput{Name: "Family", ParentID: ptr("")}); errCode(err) != "revision" {
		t.Fatalf("stale placement: %v", err)
	}
	moved, err := e.svc.UpdateFolder(e.bob, x.family.ID, fam.Revision, FolderInput{Name: "Family", ParentID: ptr("")})
	if err != nil || moved.ParentID != nil || moved.Revision != fam.Revision+1 {
		t.Fatalf("to top: %+v %v", moved, err)
	}
	// A new folder of bob's goes after the placed share root, never on its position.
	next := e.folder(t, e.bob, "Next", "")
	if next.Position <= moved.Position || next.Position <= mine.Position {
		t.Fatalf("positions: mine %d family %d next %d", mine.Position, moved.Position, next.Position)
	}
	// An unplaced share root sits after bob's own folders.
	other, err := e.svc.CreateFolder(e.as("usr_cid"), FolderInput{Name: "Aaa", SharedWith: []string{"usr_bob"}})
	if err != nil {
		t.Fatal(err)
	}
	list, _ = e.svc.ListFolders(e.bob)
	if last := list[len(list)-1]; last.ID != other.ID || !last.ShareRoot || last.Position <= next.Position {
		t.Fatalf("unplaced root:\n%s", names(list))
	}
}

func TestFolderShareChangesAccess(t *testing.T) {
	e := newFolderEnv(t)
	x := newShareFixture(t, e)
	// Moving the view out of the share takes it from bob.
	if _, err := e.svc.Arrange(e.ann, Arrangement{FolderID: x.secret.ID, Views: []string{x.flights.ID}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Get(e.bob, x.flights.ID); errCode(err) != "not_found" {
		t.Fatalf("moved out: %v", err)
	}
	// A view both directly shared and in the share shows once, inside the share.
	if _, err := e.svc.Arrange(e.ann, Arrangement{FolderID: x.trips.ID, Views: []string{x.direct.ID}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.svc.List(e.bob); viewNames(got) != "Direct@"+x.trips.ID {
		t.Fatalf("bob's views: %s", viewNames(got))
	}

	// Nested shares: Trips shared too; bob still sees Family as the only root.
	trips, _ := e.svc.GetFolder(e.ann, x.trips.ID)
	if _, err := e.svc.UpdateFolder(e.ann, x.trips.ID, trips.Revision, FolderInput{Name: "Trips", SharedWith: []string{"usr_bob"}}); err != nil {
		t.Fatal(err)
	}
	mine := e.folder(t, e.bob, "Mine", "")
	if l, _ := e.svc.ListFolders(e.bob); names(l) != "Mine(0)\nFamily(0)\n  Trips(1)" || l[2].ShareRoot {
		t.Fatalf("nested:\n%s", names(l))
	}
	// Trips is not a root while Family is shared: bob cannot place it.
	if _, err := e.svc.Arrange(e.bob, Arrangement{FolderID: mine.ID, Folders: []string{x.trips.ID}}); errCode(err) != "folder_not_yours" {
		t.Fatalf("place inner: %v", err)
	}
	seq := e.scalar(t, `SELECT max(seq) FROM changes`)
	fam, _ := e.svc.GetFolder(e.ann, x.family.ID)
	if _, err := e.svc.UpdateFolder(e.ann, x.family.ID, fam.Revision, FolderInput{Name: "Family"}); err != nil {
		t.Fatal(err)
	}
	if v := e.scalar(t, `SELECT CASE scope WHEN '' THEN 'household' ELSE 'private' END FROM changes WHERE seq > ? AND id = ?`, seq, x.family.ID); v != "household" {
		t.Fatalf("unshare change row: %s", v)
	}
	l, _ := e.svc.ListFolders(e.bob)
	if names(l) != "Mine(0)\nTrips(1)" || !l[1].ShareRoot || l[1].ParentID != nil {
		t.Fatalf("after unsharing Family:\n%s", names(l))
	}
	if _, err := e.svc.GetFolder(e.bob, x.family.ID); errCode(err) != "not_found" {
		t.Fatalf("family after unshare: %v", err)
	}
	// Trips is now bob's root to place; unsharing it too removes everything.
	if _, err := e.svc.Arrange(e.bob, Arrangement{FolderID: mine.ID, Folders: []string{x.trips.ID}}); err != nil {
		t.Fatal(err)
	}
	trips, _ = e.svc.GetFolder(e.ann, x.trips.ID)
	if _, err := e.svc.UpdateFolder(e.ann, x.trips.ID, trips.Revision, FolderInput{Name: "Trips"}); err != nil {
		t.Fatal(err)
	}
	if l, _ := e.svc.ListFolders(e.bob); names(l) != "Mine(0)" {
		t.Fatalf("after unsharing all:\n%s", names(l))
	}
	// The direct share still holds, and bob's dormant placement shows nowhere.
	if got, _ := e.svc.List(e.bob); viewNames(got) != "Direct@" {
		t.Fatalf("bob's views: %s", viewNames(got))
	}
	if n, _ := nextFolderPosition(context.Background(), e.db.R, "usr_bob", mine.ID, ""); n != 0 {
		t.Fatalf("a stale placement counts in Mine: next position %d", n)
	}
}

func TestViewChangesInSharedFolderReachHousehold(t *testing.T) {
	e := newFolderEnv(t)
	x := newShareFixture(t, e)
	second := e.viewIn(t, e.ann, "Second", x.trips.ID)
	vis := func(id string, after string) string {
		return e.scalar(t, `SELECT group_concat(CASE scope WHEN '' THEN 'household' ELSE 'private' END) FROM changes WHERE seq > ? AND id = ?`, after, id)
	}
	seq := e.scalar(t, `SELECT max(seq) FROM changes`)
	if _, err := e.svc.Order(e.ann, []string{second.ID, x.flights.ID}); err != nil {
		t.Fatal(err)
	}
	if got := vis(second.ID, seq); got != "household" {
		t.Errorf("order: %s", got)
	}
	// Arranging renumbers the unlisted sibling: announced too.
	seq = e.scalar(t, `SELECT max(seq) FROM changes`)
	third := e.viewIn(t, e.ann, "Third", x.trips.ID)
	if _, err := e.svc.Arrange(e.ann, Arrangement{FolderID: x.trips.ID, Views: []string{third.ID}}); err != nil {
		t.Fatal(err)
	}
	if got := vis(second.ID, seq); got != "household" {
		t.Errorf("renumbered: %s", got)
	}
	seq = e.scalar(t, `SELECT max(seq) FROM changes`)
	cur, _ := e.svc.Get(e.ann, second.ID)
	if err := e.svc.Delete(e.ann, second.ID, cur.Revision); err != nil {
		t.Fatal(err)
	}
	if got := vis(second.ID, seq); got != "household" {
		t.Errorf("delete: %s", got)
	}
	// A private view stays private.
	seq = e.scalar(t, `SELECT max(seq) FROM changes`)
	cur, _ = e.svc.Get(e.ann, x.private.ID)
	if err := e.svc.Delete(e.ann, x.private.ID, cur.Revision); err != nil {
		t.Fatal(err)
	}
	if got := vis(x.private.ID, seq); got != "private" {
		t.Errorf("private delete: %s", got)
	}
}

func TestDeleteFolderWithViews(t *testing.T) {
	e := newFolderEnv(t)
	x := newShareFixture(t, e)
	// Family > Trips > Deep, own views at each level, cid's view and a shared
	// folder of bob's placed by ann deep inside.
	deep := e.folder(t, e.ann, "Deep", x.trips.ID)
	top := e.viewIn(t, e.ann, "Top", x.family.ID)
	low := e.viewIn(t, e.ann, "Low", deep.ID)
	cidsDeep := e.view(t, e.as("usr_cid"), "Cid deep", "usr_ann")
	if _, err := e.svc.Arrange(e.ann, Arrangement{FolderID: deep.ID, Views: []string{cidsDeep.ID}}); err != nil {
		t.Fatal(err)
	}
	bobsShared, err := e.svc.CreateFolder(e.bob, FolderInput{Name: "Bob's", SharedWith: []string{"usr_ann"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Arrange(e.ann, Arrangement{FolderID: deep.ID, Folders: []string{bobsShared.ID}}); err != nil {
		t.Fatal(err)
	}
	parent := e.folder(t, e.ann, "Parent", "")
	fam, _ := e.svc.GetFolder(e.ann, x.family.ID)
	if _, err := e.svc.Arrange(e.ann, Arrangement{FolderID: parent.ID, Folders: []string{x.family.ID}}); err != nil {
		t.Fatal(err)
	}
	fam, _ = e.svc.GetFolder(e.ann, fam.ID)
	if fam.Subtree.OwnViews != 3 || fam.Subtree.OtherViews != 2 || fam.Subtree.Folders != 2 {
		t.Fatalf("subtree %+v", fam.Subtree)
	}

	// A stale revision changes nothing.
	count := func() string {
		return e.scalar(t, `SELECT (SELECT count(*) FROM views) || ':' || (SELECT count(*) FROM view_folders)`)
	}
	was := count()
	if _, err := e.svc.DeleteFolder(e.ann, fam.ID, fam.Revision+1, true); errCode(err) != "revision" || count() != was {
		t.Fatalf("stale: %v %s", err, count())
	}
	seq := e.scalar(t, `SELECT max(seq) FROM changes`)
	res, err := e.svc.DeleteFolder(e.ann, fam.ID, fam.Revision, true)
	if err != nil {
		t.Fatal(err)
	}
	sorted := func(s []string) []string { s = slices.Clone(s); slices.Sort(s); return s }
	if !slices.Equal(res.DeletedFolders, []string{fam.ID, x.trips.ID, deep.ID}) ||
		!slices.Equal(sorted(res.DeletedViews), sorted([]string{x.flights.ID, top.ID, low.ID})) ||
		!slices.Equal(res.MovedFolders, []string{bobsShared.ID}) ||
		!slices.Equal(sorted(res.MovedViews), sorted([]string{x.cids.ID, cidsDeep.ID})) {
		t.Fatalf("summary %+v", res)
	}
	for _, tc := range []struct{ q, id, want string }{
		{`SELECT count(*) FROM views WHERE id IN (?, ?, ?)`, "", "0"},
		{`SELECT folder_id FROM view_prefs WHERE view_id = ? AND user_id = 'usr_ann'`, x.cids.ID, parent.ID},
		{`SELECT parent_id FROM view_folder_prefs WHERE folder_id = ? AND user_id = 'usr_ann'`, bobsShared.ID, parent.ID},
		{`SELECT count(*) FROM view_folders WHERE owner_id = 'usr_ann'`, "", "2"},
		{`SELECT count(*) FROM event_outbox WHERE type = 'orbit.view.deleted.v1'`, "", "3"},
		{`SELECT count(*) FROM event_outbox WHERE type = 'orbit.view_folder.deleted.v1'`, "", "3"},
		{`SELECT count(*) FROM audit_log WHERE action = 'view.delete'`, "", "3"},
		{`SELECT details FROM audit_log WHERE action = 'view_folder.delete'`, "",
			`{"deleted_folders":3,"deleted_views":3,"mode":"delete_views","moved_folders":1,"moved_views":2}`},
		{`SELECT group_concat(DISTINCT CASE scope WHEN '' THEN 'household' ELSE 'private' END) FROM changes WHERE seq > ? AND action = 'deleted'`, seq, "household"},
	} {
		args := []any{}
		switch {
		case strings.Contains(tc.q, "IN (?, ?, ?)"):
			args = []any{x.flights.ID, top.ID, low.ID}
		case tc.id != "":
			args = []any{tc.id}
		}
		if got := e.scalar(t, tc.q, args...); got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.q, got, tc.want)
		}
	}
	// Bob lost the folder and its views; his own folder is untouched.
	if l, _ := e.svc.ListFolders(e.bob); names(l) != "Bob's(0)" {
		t.Fatalf("bob after delete:\n%s", names(l))
	}
	if _, err := e.svc.Get(e.bob, x.direct.ID); err != nil {
		t.Fatalf("direct share: %v", err)
	}
}

func TestDeleteFolderWithViewsCap(t *testing.T) {
	e := newFolderEnv(t)
	f := e.folder(t, e.ann, "Big", "")
	sub := e.folder(t, e.ann, "Sub", f.ID)
	for i := range MaxFolderDeleteViews + 1 {
		folder := f.ID
		if i%2 == 1 {
			folder = sub.ID
		}
		e.exec(t, `INSERT INTO views (id, owner_id, slug, name, folder_id, created_at, updated_at) VALUES (?, 'usr_ann', ?, 'v', ?, 1, 1)`,
			fmt.Sprintf("viw_cap%04d", i), fmt.Sprintf("v%d", i), folder)
	}
	f, _ = e.svc.GetFolder(e.ann, f.ID)
	if _, err := e.svc.DeleteFolder(e.ann, f.ID, f.Revision, true); errCode(err) != "folder_too_large" {
		t.Fatalf("cap: %v", err)
	}
	if n := e.scalar(t, `SELECT (SELECT count(*) FROM views WHERE owner_id = 'usr_ann') || ':' || (SELECT count(*) FROM view_folders)`); n != "201:2" {
		t.Fatalf("after refusal: %s", n)
	}
	// Without delete_views the same folder moves everything up.
	res, err := e.svc.DeleteFolder(e.ann, f.ID, f.Revision, false)
	if err != nil || len(res.MovedViews) != 101 || len(res.MovedFolders) != 1 || len(res.DeletedViews) != 0 {
		t.Fatalf("move: %d %d %v", len(res.MovedViews), len(res.MovedFolders), err)
	}
}
