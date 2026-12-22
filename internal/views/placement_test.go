package views

import (
	"testing"
)

func folderOf(v *View) string { return deref(v.FolderID) }

func inputOf(v *View) ViewInput {
	return ViewInput{Slug: v.Slug, Name: v.Name, Icon: v.Icon, Description: v.Description, Filter: v.Filter, Layout: v.Layout, GroupBy: v.GroupBy,
		Sort: v.Sort, VisibleFields: v.VisibleFields, Options: v.Options, SharedWith: v.SharedWith}
}

func TestViewPlacementOwner(t *testing.T) {
	e := newFolderEnv(t)
	travel := e.folder(t, e.ann, "Travel", "")
	japan := e.folder(t, e.ann, "Japan", travel.ID)
	bobs := e.folder(t, e.bob, "Bob's", "")

	loose := e.view(t, e.ann, "Loose")
	in := ViewInput{Name: "Flights", FolderID: ptr(japan.ID)}
	flights, err := e.svc.Create(e.ann, in)
	if err != nil || folderOf(flights) != japan.ID || flights.Position <= loose.Position {
		t.Fatalf("create in folder: %+v %v", flights, err)
	}
	if got, _ := e.svc.Get(e.ann, flights.ID); folderOf(got) != japan.ID {
		t.Fatalf("get: folder %q", folderOf(got))
	}

	for _, tc := range []struct {
		name, folder, want string
	}{
		{"unknown folder", "vfd_nope", "not_found"},
		{"someone else's folder is not found either", bobs.ID, "not_found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := e.svc.Create(e.ann, ViewInput{Name: "x", FolderID: ptr(tc.folder)}); errCode(err) != tc.want {
				t.Fatalf("create: %v", err)
			}
			if _, err := e.svc.Update(e.ann, flights.ID, 0, ViewInput{Name: "Flights", FolderID: ptr(tc.folder)}); errCode(err) != tc.want {
				t.Fatalf("update: %v", err)
			}
		})
	}

	// A full PUT without folder_id (an older client) keeps the folder.
	cur, _ := e.svc.Get(e.ann, flights.ID)
	up := inputOf(cur)
	up.Description = "renamed"
	got, err := e.svc.Update(e.ann, flights.ID, cur.Revision, up)
	if err != nil || folderOf(got) != japan.ID || got.Revision != cur.Revision+1 || got.Position != cur.Position {
		t.Fatalf("old-style put: %+v %v", got, err)
	}

	// Moving to another folder bumps the revision and puts the view last there.
	e.svc.Update(e.ann, loose.ID, 0, ViewInput{Name: "Loose", FolderID: ptr(travel.ID)})
	up = inputOf(got)
	up.FolderID = ptr(travel.ID)
	moved, err := e.svc.Update(e.ann, flights.ID, got.Revision, up)
	if err != nil || folderOf(moved) != travel.ID || moved.Revision != got.Revision+1 {
		t.Fatalf("move: %+v %v", moved, err)
	}
	l, _ := e.svc.Get(e.ann, loose.ID)
	if moved.Position <= l.Position {
		t.Fatalf("moved view at %d, before %d", moved.Position, l.Position)
	}
	// A position given with the move wins.
	up.FolderID, up.Position = ptr(japan.ID), ptr(0)
	if moved, err = e.svc.Update(e.ann, flights.ID, moved.Revision, up); err != nil || moved.Position != 0 || folderOf(moved) != japan.ID {
		t.Fatalf("move with position: %+v %v", moved, err)
	}
	// "" is the top level.
	up.FolderID, up.Position = ptr(""), nil
	if moved, err = e.svc.Update(e.ann, flights.ID, moved.Revision, up); err != nil || moved.FolderID != nil {
		t.Fatalf("move to top: %+v %v", moved, err)
	}
	if n := e.scalar(t, `SELECT count(*) FROM audit_log WHERE action = 'view.update' AND target_id = ? AND details LIKE '%folder_id%'`, flights.ID); n != "3" {
		t.Fatalf("move audit rows: %s", n)
	}
}

func TestViewPlacementSystemViews(t *testing.T) {
	e := newFolderEnv(t)
	f := e.folder(t, e.ann, "Travel", "")
	today, err := e.svc.Get(e.ann, "today")
	if err != nil || today.FolderID != nil {
		t.Fatalf("today: %+v %v", today, err)
	}
	in := inputOf(today)
	in.FolderID = ptr(f.ID)
	if _, err := e.svc.Update(e.ann, "today", today.Revision, in); errCode(err) != "validation:folder_id" {
		t.Fatalf("system view into folder: %v", err)
	}
	in.FolderID = ptr("")
	if _, err := e.svc.Update(e.ann, "today", today.Revision, in); err != nil {
		t.Fatalf("system view at top level: %v", err)
	}
}

func TestViewPlacementSharedIsPerUser(t *testing.T) {
	e := newFolderEnv(t)
	annF := e.folder(t, e.ann, "Ann's", "")
	annG := e.folder(t, e.ann, "Ann's other", "")
	bobF := e.folder(t, e.bob, "Bob's", "")
	v, err := e.svc.Create(e.ann, ViewInput{Name: "Shared", SharedWith: []string{"usr_bob"}, FolderID: ptr(annF.ID)})
	if err != nil {
		t.Fatal(err)
	}

	// The recipient does not see the owner's folder.
	bv, err := e.svc.Get(e.bob, v.ID)
	if err != nil || bv.FolderID != nil {
		t.Fatalf("bob sees folder %q: %v", folderOf(bv), err)
	}

	// The recipient files it in their own folder: the owner's placement and revision stay.
	in := inputOf(bv)
	in.FolderID = ptr(bobF.ID)
	filed, err := e.svc.Update(e.bob, v.ID, bv.Revision, in)
	if err != nil || folderOf(filed) != bobF.ID || filed.Revision <= bv.Revision {
		t.Fatalf("bob files: %+v %v", filed, err)
	}
	av, _ := e.svc.Get(e.ann, v.ID)
	if folderOf(av) != annF.ID || av.Revision != v.Revision {
		t.Fatalf("ann's view changed: folder %q rev %d", folderOf(av), av.Revision)
	}
	// The old ETag is stale for bob.
	if _, err := e.svc.Update(e.bob, v.ID, bv.Revision, in); errCode(err) != "revision" {
		t.Fatalf("stale: %v", err)
	}

	// The owner moving it does not move it for the recipient.
	ain := inputOf(av)
	ain.FolderID = ptr(annG.ID)
	if av, err = e.svc.Update(e.ann, v.ID, av.Revision, ain); err != nil || folderOf(av) != annG.ID {
		t.Fatalf("ann moves: %v", err)
	}
	if bv, _ = e.svc.Get(e.bob, v.ID); folderOf(bv) != bobF.ID {
		t.Fatalf("bob's placement followed ann: %q", folderOf(bv))
	}
	if vc, _ := e.svc.ListFolders(e.bob); names(vc) != "Bob's(1)" {
		t.Fatalf("bob's folders: %s", names(vc))
	}

	for _, tc := range []struct {
		name string
		mod  func(*ViewInput)
		want string
	}{
		{"owner's folder", func(in *ViewInput) { in.FolderID = ptr(annF.ID) }, "not_found"},
		{"unknown folder", func(in *ViewInput) { in.FolderID = ptr("vfd_nope") }, "not_found"},
		{"changing the name", func(in *ViewInput) { in.Name = "Mine now" }, "conflict"},
		{"changing the filter", func(in *ViewInput) { in.Filter = "status == \"open\"" }, "conflict"},
		{"changing shared_with", func(in *ViewInput) { in.SharedWith = []string{"usr_bob", "usr_cid"} }, "conflict"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bv, _ := e.svc.Get(e.bob, v.ID)
			in := inputOf(bv)
			tc.mod(&in)
			if _, err := e.svc.Update(e.bob, v.ID, bv.Revision, in); errCode(err) != tc.want {
				t.Fatalf("got %v, want %s", err, tc.want)
			}
		})
	}

	// Back to the top level for bob only; a position is kept as bob's own.
	bv, _ = e.svc.Get(e.bob, v.ID)
	in = inputOf(bv)
	in.FolderID, in.Position = ptr(""), ptr(7)
	if bv, err = e.svc.Update(e.bob, v.ID, bv.Revision, in); err != nil || bv.FolderID != nil || bv.Position != 7 {
		t.Fatalf("bob to top: %+v %v", bv, err)
	}
	if av, _ = e.svc.Get(e.ann, v.ID); folderOf(av) != annG.ID || av.Position == 7 {
		t.Fatalf("ann's view after bob's move: %+v", av)
	}
	// An unchanged body is a no-op.
	if same, err := e.svc.Update(e.bob, v.ID, bv.Revision, inputOf(bv)); err != nil || same.Revision != bv.Revision {
		t.Fatalf("no-op: %+v %v", same, err)
	}
	// The recipient's changes are private to them in the change feed.
	if n := e.scalar(t, `SELECT count(*) FROM changes WHERE id = ? AND scope = 'usr_bob'`, v.ID); n != "2" {
		t.Fatalf("bob's change rows: %s", n)
	}
}

func TestViewMoveIntoSharedFolderIsAnnounced(t *testing.T) {
	e := newFolderEnv(t)
	shared, err := e.svc.CreateFolder(e.ann, FolderInput{Name: "Family", SharedWith: []string{"usr_bob"}})
	if err != nil {
		t.Fatal(err)
	}
	inner := e.folder(t, e.ann, "Inner", shared.ID)
	v := e.view(t, e.ann, "Private")
	in := inputOf(v)
	in.FolderID = ptr(inner.ID)
	if _, err := e.svc.Update(e.ann, v.ID, v.Revision, in); err != nil {
		t.Fatal(err)
	}
	vis := func() string {
		return e.scalar(t, `SELECT CASE scope WHEN '' THEN 'household' ELSE 'private' END FROM changes WHERE type = 'view' AND id = ? ORDER BY seq DESC LIMIT 1`, v.ID)
	}
	if got := vis(); got != "household" {
		t.Fatalf("move in: %s", got)
	}
	cur, _ := e.svc.Get(e.ann, v.ID)
	in.FolderID = ptr("")
	if _, err := e.svc.Update(e.ann, v.ID, cur.Revision, in); err != nil {
		t.Fatal(err)
	}
	if got := vis(); got != "household" {
		t.Fatalf("move out: %s", got)
	}
	cur, _ = e.svc.Get(e.ann, v.ID)
	in.Description = "x"
	if _, err := e.svc.Update(e.ann, v.ID, cur.Revision, in); err != nil {
		t.Fatal(err)
	}
	if got := vis(); got != "private" {
		t.Fatalf("edit at top level: %s", got)
	}
	created, err := e.svc.Create(e.ann, ViewInput{Name: "New inside", FolderID: ptr(inner.ID)})
	if err != nil {
		t.Fatal(err)
	}
	if got := e.scalar(t, `SELECT CASE scope WHEN '' THEN 'household' ELSE 'private' END FROM changes WHERE type = 'view' AND id = ?`, created.ID); got != "household" {
		t.Fatalf("create inside: %s", got)
	}
}
