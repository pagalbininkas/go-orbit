package acceptance_test

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/apptest"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/query"
	"github.com/aurimasniekis/go-x/changefeed"
)

// sharedTree is ann's tree in the sharing tests:
//
//	Hidden (private)
//	  Family (shared with bob)
//	    Trips
//	      Flights   ann's view: title startsWith "trip"
//	    Mine        ann's view: owner == me()
//	    Cid's       cid's view shared with ann, filed here by ann
//	  Secret        ann's view
type sharedTree struct {
	ann, bob, cid               *apptest.Client
	annID, bobID, cidID         string
	hidden, family, trips       folderDTO
	flights, mine, cids, secret placedView
}

func newSharedTree(t *testing.T) (*apptest.Env, *sharedTree) {
	t.Helper()
	e := start(t)
	x := &sharedTree{ann: e.Admin, bob: e.NewMember("bob"), cid: e.NewMember("cid")}
	x.annID, x.bobID, x.cidID = userID(t, e, "admin"), userID(t, e, "bob"), userID(t, e, "cid")
	x.ann.MustDo(http.MethodPost, "/view-folders", map[string]any{"name": "Hidden"}, 201, &x.hidden)
	x.ann.MustDo(http.MethodPost, "/view-folders", map[string]any{"name": "Family", "parent_id": x.hidden.ID, "shared_with": []string{x.bobID}}, 201, &x.family)
	x.ann.MustDo(http.MethodPost, "/view-folders", map[string]any{"name": "Trips", "parent_id": x.family.ID}, 201, &x.trips)
	x.ann.MustDo(http.MethodPost, "/views", map[string]any{"name": "Flights", "filter": `title startsWith "trip"`, "folder_id": x.trips.ID}, 201, &x.flights)
	x.ann.MustDo(http.MethodPost, "/views", map[string]any{"name": "Mine", "filter": `owner == me()`, "folder_id": x.family.ID}, 201, &x.mine)
	x.ann.MustDo(http.MethodPost, "/views", map[string]any{"name": "Secret", "filter": `title == "secret"`, "folder_id": x.hidden.ID}, 201, &x.secret)
	x.cid.MustDo(http.MethodPost, "/views", map[string]any{"name": "Cid's", "filter": `title startsWith "cid"`, "shared_with": []string{x.annID}}, 201, &x.cids)
	x.ann.MustDo(http.MethodPut, "/views/arrange", map[string]any{"folder_id": x.family.ID, "views": []string{x.cids.ID}}, 200, nil)
	return e, x
}

var idRE = regexp.MustCompile(`\b(vfd|viw|usr)_[0-9a-z]+`)

// TestFolderShareLeaks: everything bob can read about a folder shared with
// him names only what is inside the share (plus his own things, the
// built-in views and the owner's user id): never the private folder above
// it, the owner's other views, or a third person's view the owner filed in
// the shared folder.
func TestFolderShareLeaks(t *testing.T) {
	e, x := newSharedTree(t)
	var bobsFolder folderDTO
	x.bob.MustDo(http.MethodPost, "/view-folders", map[string]any{"name": "Bob's"}, 201, &bobsFolder)

	allowed := map[string]bool{x.family.ID: true, x.trips.ID: true, x.flights.ID: true, x.mine.ID: true, bobsFolder.ID: true,
		x.annID: true, x.bobID: true}
	var system string
	if err := e.App.DB.R.QueryRow(`SELECT group_concat(id) FROM views WHERE system`).Scan(&system); err != nil {
		t.Fatal(err)
	}
	for _, id := range strings.Split(system, ",") {
		allowed[id] = true
	}
	reads := []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/view-folders", nil},
		{http.MethodGet, "/view-folders/" + x.family.ID, nil},
		{http.MethodGet, "/view-folders/" + x.trips.ID, nil},
		{http.MethodGet, "/views", nil},
		{http.MethodGet, "/views?folder=" + x.family.ID, nil},
		{http.MethodGet, "/views?folder=" + x.trips.ID, nil},
		{http.MethodGet, "/views?folder=root", nil},
		{http.MethodGet, "/views/" + x.flights.ID, nil},
		{http.MethodGet, "/items?folder=" + x.family.ID, nil},
		{http.MethodPut, "/views/arrange", map[string]any{"folder_id": bobsFolder.ID, "folders": []string{x.family.ID}}},
		{http.MethodGet, "/view-folders/" + x.trips.ID, nil}, // after placing: path through bob's folder
	}
	for _, r := range reads {
		resp := x.bob.Do(r.method, r.path, r.body)
		if resp.Status != 200 {
			t.Fatalf("%s %s: %d %s", r.method, r.path, resp.Status, resp.Body)
		}
		body := string(resp.Body)
		for _, id := range idRE.FindAllString(body, -1) {
			if !allowed[id] {
				t.Errorf("%s %s leaks %s", r.method, r.path, id)
			}
		}
		for _, name := range []string{"Hidden", "Secret", "Cid's", x.cidID} {
			if strings.Contains(body, name) {
				t.Errorf("%s %s leaks %q", r.method, r.path, name)
			}
		}
	}
	var fam folderDTO
	x.bob.MustDo(http.MethodGet, "/view-folders/"+x.family.ID, nil, 200, &fam)
	if fam.ParentID == nil || *fam.ParentID != bobsFolder.ID || fam.Depth != 2 || len(fam.SharedWith) != 0 || fam.Subtree != nil ||
		len(fam.Path) != 1 || fam.Path[0].ID != bobsFolder.ID {
		t.Fatalf("bob's family: %+v", fam)
	}
	// The owner sees no trace of bob's placement.
	var annFam folderDTO
	x.ann.MustDo(http.MethodGet, "/view-folders/"+x.family.ID, nil, 200, &annFam)
	if annFam.ParentID == nil || *annFam.ParentID != x.hidden.ID || annFam.Revision != x.family.Revision || strings.Contains(fmt.Sprint(annFam), bobsFolder.ID) {
		t.Fatalf("ann's family: %+v", annFam)
	}
	// Bob reaches a view inside through find_items view=.
	if r := x.bob.Do(http.MethodGet, "/items?view="+x.flights.ID, nil); r.Status != 200 {
		t.Fatalf("find_items view: %d", r.Status)
	}
}

// TestFolderShareRecipientRules: what a recipient may not do, with the
// status codes of the design (422 folder_not_yours, 409 for owner-only
// changes, 404 for what they cannot see).
func TestFolderShareRecipientRules(t *testing.T) {
	_, x := newSharedTree(t)
	var mine folderDTO
	x.bob.MustDo(http.MethodPost, "/view-folders", map[string]any{"name": "Mine"}, 201, &mine)
	var own placedView
	x.bob.MustDo(http.MethodPost, "/views", map[string]any{"name": "Own"}, 201, &own)
	for _, tc := range []struct {
		name         string
		method, path string
		body         map[string]any
		want         int
		code         string
	}{
		{"file own view", http.MethodPut, "/views/" + own.ID, map[string]any{"name": "Own", "folder_id": x.trips.ID}, 422, "folder_not_yours"},
		{"create view inside", http.MethodPost, "/views", map[string]any{"name": "x", "folder_id": x.trips.ID}, 422, "folder_not_yours"},
		{"create subfolder", http.MethodPost, "/view-folders", map[string]any{"name": "x", "parent_id": x.family.ID}, 422, "folder_not_yours"},
		{"arrange into share", http.MethodPut, "/views/arrange", map[string]any{"folder_id": x.trips.ID, "views": []string{own.ID}}, 422, "folder_not_yours"},
		{"arrange inner folder", http.MethodPut, "/views/arrange", map[string]any{"folder_id": mine.ID, "folders": []string{x.trips.ID}}, 422, "folder_not_yours"},
		{"arrange view inside", http.MethodPut, "/views/arrange", map[string]any{"views": []string{x.flights.ID}}, 422, "folder_not_yours"},
		{"rename root", http.MethodPut, "/view-folders/" + x.family.ID, map[string]any{"name": "Ours"}, 409, ""},
		{"rename inner", http.MethodPut, "/view-folders/" + x.trips.ID, map[string]any{"name": "Ours"}, 409, ""},
		{"edit view inside", http.MethodPut, "/views/" + x.flights.ID, map[string]any{"name": "Ours"}, 409, ""},
		{"delete root", http.MethodDelete, "/view-folders/" + x.family.ID, nil, 409, ""},
		{"delete inner with views", http.MethodDelete, "/view-folders/" + x.trips.ID + "?delete_views=true", nil, 409, ""},
		{"delete view inside", http.MethodDelete, "/views/" + x.flights.ID, nil, 409, ""},
		{"read hidden", http.MethodGet, "/view-folders/" + x.hidden.ID, nil, 404, ""},
		{"change hidden", http.MethodPut, "/view-folders/" + x.hidden.ID, map[string]any{"name": "x"}, 404, ""},
		{"delete hidden", http.MethodDelete, "/view-folders/" + x.hidden.ID, nil, 404, ""},
		{"items of hidden", http.MethodGet, "/items?folder=" + x.hidden.ID, nil, 404, ""},
		{"view of hidden", http.MethodGet, "/views/" + x.secret.ID, nil, 404, ""},
		{"cid's view", http.MethodGet, "/views/" + x.cids.ID, nil, 404, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := x.bob.Do(tc.method, tc.path, tc.body, "If-Match", "*")
			if r.Status != tc.want || (tc.code != "" && r.Code != tc.code) {
				t.Fatalf("%d %s %s", r.Status, r.Code, r.Body)
			}
		})
	}
}

// TestFolderShareLifecycle: moving a view out takes it from the recipient
// (unless shared directly), nested shares, unsharing, the change feed and
// the recipient's ETag.
func TestFolderShareLifecycle(t *testing.T) {
	e, x := newSharedTree(t)
	feed := func() []changefeed.Change { return visibleChanges(t, e, x.bobID, false) }
	has := func(list []changefeed.Change, kind, id string) bool {
		return slices.ContainsFunc(list, func(c changefeed.Change) bool { return c.Type == kind && c.ID == id })
	}
	if !has(feed(), "view_folder", x.family.ID) {
		t.Fatal("bob's feed misses the share")
	}

	// Out of the share: gone for bob; a directly shared view stays.
	var direct placedView
	x.ann.MustDo(http.MethodPost, "/views", map[string]any{"name": "Direct", "folder_id": x.trips.ID, "shared_with": []string{x.bobID}}, 201, &direct)
	x.ann.MustDo(http.MethodPut, "/views/arrange", map[string]any{"folder_id": x.hidden.ID, "views": []string{x.flights.ID, direct.ID}}, 200, nil)
	if r := x.bob.Do(http.MethodGet, "/views/"+x.flights.ID, nil); r.Status != 404 {
		t.Fatalf("moved out: %d", r.Status)
	}
	var d placedView
	x.bob.MustDo(http.MethodGet, "/views/"+direct.ID, nil, 200, &d)
	if d.FolderID != nil {
		t.Fatalf("direct share shows the owner's folder: %+v", d.FolderID)
	}

	// Nested share: Trips shared too; unsharing Family leaves Trips as bob's root.
	var trips folderDTO
	x.ann.MustDo(http.MethodPut, "/view-folders/"+x.trips.ID, map[string]any{"name": "Trips", "shared_with": []string{x.bobID}}, 200, &trips, "If-Match", "*")
	var list struct{ Items []folderDTO }
	x.bob.MustDo(http.MethodGet, "/view-folders", nil, 200, &list)
	if len(list.Items) != 2 || list.Items[0].ID != x.family.ID || list.Items[1].Depth != 2 {
		t.Fatalf("nested: %+v", list.Items)
	}
	before := len(feed())
	x.ann.MustDo(http.MethodPut, "/view-folders/"+x.family.ID, map[string]any{"name": "Family"}, 200, nil, "If-Match", "*")
	if after := feed(); len(after) <= before || after[len(after)-1].Type != "view_folder" || after[len(after)-1].ID != x.family.ID {
		t.Fatal("bob's feed misses the unshare")
	}
	x.bob.MustDo(http.MethodGet, "/view-folders", nil, 200, &list)
	if len(list.Items) != 1 || list.Items[0].ID != x.trips.ID || list.Items[0].ParentID != nil || list.Items[0].Depth != 1 {
		t.Fatalf("after unsharing family: %+v", list.Items)
	}
	if r := x.bob.Do(http.MethodGet, "/view-folders/"+x.family.ID, nil); r.Status != 404 {
		t.Fatalf("family after unshare: %d", r.Status)
	}

	// Bob's placement changes his ETag, and an old ETag is refused.
	var mine, root folderDTO
	x.bob.MustDo(http.MethodPost, "/view-folders", map[string]any{"name": "Mine"}, 201, &mine)
	r := x.bob.MustDo(http.MethodGet, "/view-folders/"+x.trips.ID, nil, 200, &root)
	etag := r.Header.Get("ETag")
	r = x.bob.MustDo(http.MethodPut, "/view-folders/"+x.trips.ID, map[string]any{"name": "Trips", "parent_id": mine.ID}, 200, &root, "If-Match", etag)
	if r.Header.Get("ETag") == etag || root.ParentID == nil || *root.ParentID != mine.ID {
		t.Fatalf("placed: %s %+v", r.Header.Get("ETag"), root)
	}
	if r := x.bob.Do(http.MethodPut, "/view-folders/"+x.trips.ID, map[string]any{"name": "Trips", "parent_id": ""}, "If-Match", etag); r.Status != 412 {
		t.Fatalf("stale placement: %d", r.Status)
	}
}

// TestDeleteFolderWithViewsOverHTTP: delete_views=true deletes the folder,
// its subfolders and the owner's views at every depth; a view shared with
// the owner and a shared folder they placed inside move to the parent; the
// recipient loses the folder; the summary lists exactly the ids.
func TestDeleteFolderWithViewsOverHTTP(t *testing.T) {
	e, x := newSharedTree(t)
	var bobsShare folderDTO
	x.bob.MustDo(http.MethodPost, "/view-folders", map[string]any{"name": "Bob's", "shared_with": []string{x.annID}}, 201, &bobsShare)
	x.ann.MustDo(http.MethodPut, "/views/arrange", map[string]any{"folder_id": x.trips.ID, "folders": []string{bobsShare.ID}}, 200, nil)
	var fam folderDTO
	r := x.ann.MustDo(http.MethodGet, "/view-folders/"+x.family.ID, nil, 200, &fam)
	if fam.Subtree.OwnViews != 2 || fam.Subtree.OtherViews != 1 || fam.Subtree.Folders != 1 {
		t.Fatalf("subtree %+v", fam.Subtree)
	}
	if r := x.ann.Do(http.MethodDelete, "/view-folders/"+x.family.ID+"?delete_views=true", nil, "If-Match", rev(fam.Revision+1)); r.Status != 412 {
		t.Fatalf("stale: %d", r.Status)
	}
	var out struct {
		DeletedFolders []string `json:"deleted_folders"`
		DeletedViews   []string `json:"deleted_views"`
		MovedFolders   []string `json:"moved_folders"`
		MovedViews     []string `json:"moved_views"`
	}
	x.ann.MustDo(http.MethodDelete, "/view-folders/"+x.family.ID+"?delete_views=true", nil, 200, &out, "If-Match", r.Header.Get("ETag"))
	slices.Sort(out.DeletedViews)
	wantViews := []string{x.flights.ID, x.mine.ID}
	slices.Sort(wantViews)
	if !slices.Equal(out.DeletedFolders, []string{x.family.ID, x.trips.ID}) || !slices.Equal(out.DeletedViews, wantViews) ||
		!slices.Equal(out.MovedFolders, []string{bobsShare.ID}) || !slices.Equal(out.MovedViews, []string{x.cids.ID}) {
		t.Fatalf("summary %+v", out)
	}
	var cid placedView
	x.ann.MustDo(http.MethodGet, "/views/"+x.cids.ID, nil, 200, &cid)
	if cid.FolderID == nil || *cid.FolderID != x.hidden.ID {
		t.Fatalf("cid's view: %+v", cid.FolderID)
	}
	var placed folderDTO
	x.ann.MustDo(http.MethodGet, "/view-folders/"+bobsShare.ID, nil, 200, &placed)
	if placed.ParentID == nil || *placed.ParentID != x.hidden.ID {
		t.Fatalf("bob's share: %+v", placed.ParentID)
	}
	for _, id := range []string{x.flights.ID, x.mine.ID} {
		if r := x.ann.Do(http.MethodGet, "/views/"+id, nil); r.Status != 404 {
			t.Fatalf("%s still there: %d", id, r.Status)
		}
	}
	var list struct{ Items []folderDTO }
	x.bob.MustDo(http.MethodGet, "/view-folders", nil, 200, &list)
	if len(list.Items) != 1 || list.Items[0].ID != bobsShare.ID {
		t.Fatalf("bob after delete: %+v", list.Items)
	}
	var n int
	if err := e.App.DB.R.QueryRow(`SELECT count(*) FROM audit_log WHERE action = 'view.delete'`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("view.delete audit rows: %d %v", n, err)
	}
}

// TestFolderAllItems: list-items folder= ORs the filters of every view in
// the folder and below, lists each item once, reads each filter as the
// caller (me() is the recipient), never shows the owner's private items,
// and pages with the cursor.
func TestFolderAllItems(t *testing.T) {
	e, x := newSharedTree(t)
	for _, it := range []map[string]any{
		{"title": "trip to Rome", "visibility": "household"},
		{"title": "trip private"}, // ann's own, private
		{"title": "secret", "visibility": "household"},
		{"title": "cid note", "visibility": "household"},
	} {
		createItem(t, x.ann, it)
	}
	createItem(t, x.bob, map[string]any{"title": "trip bob"}) // matches Flights and Mine (for bob): listed once
	createItem(t, x.bob, map[string]any{"title": "bob's chores"})
	set := func(c *apptest.Client, q url.Values) []string {
		var out []string
		for {
			p := listItems(t, c, q)
			out = append(out, titles(p)...)
			if p.NextCursor == "" {
				break
			}
			q.Set("cursor", p.NextCursor)
		}
		slices.Sort(out)
		return out
	}
	// Bob: Flights (trip…) and Mine (his items); never ann's private item, not cid's view.
	if got := set(x.bob, url.Values{"folder": {x.family.ID}}); !slices.Equal(got, []string{"bob's chores", "trip bob", "trip to Rome"}) {
		t.Fatalf("bob's all items: %q", got)
	}
	// Ann: her own items via Mine, every trip she sees, cid's view she filed there.
	if got := set(x.ann, url.Values{"folder": {x.family.ID}, "limit": {"1"}}); !slices.Equal(got, []string{"cid note", "secret", "trip private", "trip to Rome"}) {
		t.Fatalf("ann's all items: %q", got)
	}
	if got := set(x.bob, url.Values{"folder": {x.trips.ID}, "filter": {`title != "trip bob"`}}); !slices.Equal(got, []string{"trip to Rome"}) {
		t.Fatalf("trips with a filter: %q", got)
	}
	// An empty folder lists nothing.
	var empty folderDTO
	x.bob.MustDo(http.MethodPost, "/view-folders", map[string]any{"name": "Empty"}, 201, &empty)
	if got := set(x.bob, url.Values{"folder": {empty.ID}}); len(got) != 0 {
		t.Fatalf("empty folder: %q", got)
	}
	// A filter that no longer compiles is skipped.
	if _, err := e.App.DB.W.Exec(`UPDATE views SET filter = 'nope ==' WHERE id = ?`, x.mine.ID); err != nil {
		t.Fatal(err)
	}
	if got := set(x.bob, url.Values{"folder": {x.family.ID}}); !slices.Equal(got, []string{"trip bob", "trip to Rome"}) {
		t.Fatalf("broken filter: %q", got)
	}
	if r := x.bob.Do(http.MethodGet, "/items?folder="+x.family.ID+"&view=inbox", nil); r.Status != 422 {
		t.Fatalf("view and folder: %d", r.Status)
	}
	// 51 views: too many.
	var big folderDTO
	x.ann.MustDo(http.MethodPost, "/view-folders", map[string]any{"name": "Big"}, 201, &big)
	for i := range 51 {
		if _, err := e.App.DB.W.Exec(`INSERT INTO views (id, owner_id, slug, name, filter, folder_id, created_at, updated_at) VALUES (?, ?, ?, 'v', '', ?, 1, 1)`,
			fmt.Sprintf("viw_big%02d", i), x.annID, fmt.Sprintf("big-%d", i), big.ID); err != nil {
			t.Fatal(err)
		}
	}
	if r := x.ann.Do(http.MethodGet, "/items?folder="+big.ID, nil); r.Status != 422 || r.Code != "folder_too_large" {
		t.Fatalf("51 views: %d %s", r.Status, r.Code)
	}
}

// TestFolderAllItemsScales: 20,000 items and a folder with 50 views of
// maximal filters (labels, tags, text and time): the query stays within
// SQLite's limits, and pages 1 and 5 are within the per-page budget.
func TestFolderAllItemsScales(t *testing.T) {
	e := apptest.Start(t)
	owner := userID(t, e, "admin")
	tx, err := e.App.DB.W.Begin()
	if err != nil {
		t.Fatal(err)
	}
	now := e.Clock.Now().UnixMilli()
	if _, err := tx.Exec(`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < 19999)
		INSERT INTO items(id, owner_id, title, body_md, source, triaged_at, created_at, updated_at)
		SELECT printf('itm_scale%05d', i), ?, printf('Item %05d', i), 'body', 'user', ?, ? + i, ? + i FROM n`,
		owner, now, now, now); err != nil {
		t.Fatal(err)
	}
	var folder string
	if err := tx.QueryRow(`SELECT 'vfd_scale'`).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO view_folders (id, owner_id, name, created_at, updated_at) VALUES (?, ?, 'Scale', 1, 1)`, folder, owner); err != nil {
		t.Fatal(err)
	}
	for v := range 50 {
		var terms []string
		for i := 0; ; i++ {
			var term string
			switch i % 4 {
			case 0:
				term = fmt.Sprintf(`labels.k%d == "v%d"`, i, v)
			case 1:
				term = fmt.Sprintf(`"t%d" in tags`, i)
			case 2:
				term = fmt.Sprintf(`title contains "%d%d"`, v, i)
			default:
				term = fmt.Sprintf(`due_at < today() + days(%d)`, i)
			}
			// As large as a saved filter can be: 2000 characters or the term limit.
			if next := strings.Join(append(terms, term), " || "); len(next) > 2000 || query.Validate(next) != nil {
				break
			}
			terms = append(terms, term)
		}
		if _, err := tx.Exec(`INSERT INTO views (id, owner_id, slug, name, filter, folder_id, created_at, updated_at) VALUES (?, ?, ?, 'v', ?, ?, 1, 1)`,
			fmt.Sprintf("viw_scale%02d", v), owner, fmt.Sprintf("scale-%d", v), strings.Join(terms, " || "), folder); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	pageBudget := time.Second * raceSlowdown
	q := url.Values{"folder": {folder}, "limit": {"50"}}
	seen := map[string]bool{}
	for page := 1; page <= 5; page++ {
		start := time.Now()
		p := listItems(t, e.Admin, q)
		took := time.Since(start)
		t.Logf("page %d: %s", page, took)
		if (page == 1 || page == 5) && took > pageBudget {
			t.Fatalf("page %d took %s (budget %s)", page, took, pageBudget)
		}
		if len(p.Items) != 50 || p.NextCursor == "" {
			t.Fatalf("page %d: %d items", page, len(p.Items))
		}
		for _, it := range p.Items {
			if seen[it.ID] {
				t.Fatalf("page %d repeats %s", page, it.ID)
			}
			seen[it.ID] = true
		}
		q.Set("cursor", p.NextCursor)
	}
}

// TestMCPFolderSharing: find_items takes folder, and the tool descriptions
// say that moving into a shared folder shares and how deleting works.
func TestMCPFolderSharing(t *testing.T) {
	e, x := newSharedTree(t)
	createItem(t, x.ann, map[string]any{"title": "trip to Oslo", "visibility": "household"})
	cs := mcpSession(t, e, e.CreateToken("assistant", false, auth.PermItemsRead, auth.PermItemsWrite))
	var page itemPage
	callTool(t, cs, "find_items", map[string]any{"folder": x.family.ID}, &page)
	if !slices.Contains(titles(page), "trip to Oslo") {
		t.Fatalf("find_items folder: %q", titles(page))
	}
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range tools.Tools {
		switch tl.Name {
		case "update_view", "create_view", "update_view_folder", "arrange_views":
			if !strings.Contains(tl.Description+fmt.Sprint(tl.InputSchema), "shares") {
				t.Errorf("%s does not say that moving into a shared folder shares", tl.Name)
			}
		case "delete_view_folder":
			if !strings.Contains(fmt.Sprint(tl.InputSchema), "delete_views") || !strings.Contains(tl.Description, "never deletes views") {
				t.Errorf("delete_view_folder: %s", tl.Description)
			}
		}
	}
}
