package acceptance_test

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/apptest"
)

type trashItem struct {
	ID        string     `json:"id"`
	Title     string     `json:"title"`
	Revision  int64      `json:"revision"`
	TrashedAt *time.Time `json:"trashed_at"`
	TrashedBy string     `json:"trashed_by"`
	PurgeAt   *time.Time `json:"purge_at"`
	Reminders []struct {
		ID      string     `json:"id"`
		State   string     `json:"state"`
		FiredAt *time.Time `json:"fired_at"`
	} `json:"reminders"`
}

type trashPage struct {
	Items      []trashItem `json:"items"`
	Total      int         `json:"total"`
	Owned      int         `json:"owned"`
	NextCursor string      `json:"next_cursor"`
}

func listTrash(t *testing.T, c *apptest.Client, q string) trashPage {
	t.Helper()
	var p trashPage
	c.MustDo(http.MethodGet, "/trash"+q, nil, 200, &p)
	return p
}

func trashIDs(p trashPage) []string {
	var out []string
	for _, it := range p.Items {
		out = append(out, it.ID)
	}
	return out
}

func TestTrashRestoreAndDeleteForever(t *testing.T) {
	e := start(t)
	bob := e.NewMember("bob")
	now := e.Clock.Now()
	var it trashItem
	e.Admin.MustDo(http.MethodPost, "/items", map[string]any{"title": "Call the plumber", "visibility": "household",
		"reminders": []map[string]any{{"at": now.Add(30 * time.Minute)}, {"at": now.Add(48 * time.Hour)}}}, 201, &it)

	// A household member may delete it; it lands in the owner's trash.
	if r := bob.Do(http.MethodDelete, "/items/"+it.ID, nil, "If-Match", `"r9"`); r.Status != 412 {
		t.Fatalf("stale delete: %d", r.Status)
	}
	bob.MustDo(http.MethodDelete, "/items/"+it.ID, nil, 204, nil)
	if r := bob.Do(http.MethodDelete, "/items/"+it.ID, nil); r.Status != 409 || r.Code != "item_trashed" {
		t.Fatalf("bob deletes a trashed item again: %d", r.Status)
	}
	if r := e.Admin.Do(http.MethodDelete, "/items/"+it.ID, nil); r.Status != 409 || r.Code != "item_trashed" {
		t.Fatalf("owner deletes a trashed item again: %d %s", r.Status, r.Body)
	}
	// Whoever trashed it sees it in their own trash too.
	if p := listTrash(t, bob, ""); len(p.Items) != 1 || p.Items[0].ID != it.ID {
		t.Fatalf("bob's trash %v", trashIDs(p))
	}
	p := listTrash(t, e.Admin, "")
	if len(p.Items) != 1 || p.Items[0].ID != it.ID {
		t.Fatalf("owner's trash %v", trashIDs(p))
	}
	got := p.Items[0]
	if got.TrashedAt == nil || !got.TrashedAt.Equal(now) || got.PurgeAt == nil || !got.PurgeAt.Equal(now.Add(30*24*time.Hour)) ||
		got.TrashedBy == "" || got.Revision != it.Revision+1 {
		t.Fatalf("trashed %+v", got)
	}
	// Only the owner deletes it for good.
	if r := bob.Do(http.MethodDelete, "/trash/"+it.ID, nil); r.Status != 404 {
		t.Fatalf("bob deletes the owner's trashed item for good: %d %s", r.Status, r.Body)
	}

	// The first reminder comes due while the item is in the trash: it does
	// not fire, then or after the restore.
	e.Clock.Advance(time.Hour)
	runJob(t, e, "reminders.fire")
	if n := len(firedEvents(t, e)); n != 0 {
		t.Fatalf("a trashed item's reminder fired: %d", n)
	}
	e.Admin = e.SignIn("admin", apptest.AdminPassword) // the sessions idled out
	bob = e.SignIn("bob", "bob has a long password")
	if r := e.Admin.Do(http.MethodPost, "/items/"+it.ID+"/restore", nil, "If-Match", `"r1"`); r.Status != 412 {
		t.Fatalf("stale restore: %d", r.Status)
	}
	var back trashItem
	e.Admin.MustDo(http.MethodPost, "/items/"+it.ID+"/restore", nil, 200, &back)
	if back.TrashedAt != nil || back.PurgeAt != nil || back.Title != it.Title || len(back.Reminders) != 2 {
		t.Fatalf("restored %+v", back)
	}
	if back.Reminders[0].State != "fired" || back.Reminders[1].State != "scheduled" {
		t.Fatalf("reminders after restore %+v", back.Reminders)
	}
	runJob(t, e, "reminders.fire")
	if n := len(firedEvents(t, e)); n != 0 {
		t.Fatalf("a missed reminder fired after the restore: %d", n)
	}
	if page := listItems(t, bob, url.Values{}); len(page.Items) != 1 || page.Items[0].ID != it.ID {
		t.Fatalf("restored item not back in bob's list: %+v", page.Items)
	}
	if r := e.Admin.Do(http.MethodPost, "/items/"+it.ID+"/restore", nil); r.Status != 409 || r.Code != "item_not_trashed" {
		t.Fatalf("restore of a live item: %d %s", r.Status, r.Body)
	}
	if r := e.Admin.Do(http.MethodDelete, "/trash/"+it.ID, nil); r.Status != 409 || r.Code != "item_not_trashed" {
		t.Fatalf("delete-forever of a live item: %d %s", r.Status, r.Body)
	}

	// Delete forever.
	e.Admin.MustDo(http.MethodDelete, "/items/"+it.ID, nil, 204, nil)
	if r := e.Admin.Do(http.MethodDelete, "/trash/"+it.ID, nil, "If-Match", `"r1"`); r.Status != 412 {
		t.Fatalf("stale delete-forever: %d", r.Status)
	}
	e.Admin.MustDo(http.MethodDelete, "/trash/"+it.ID, nil, 204, nil)
	if r := e.Admin.Do(http.MethodGet, "/items/"+it.ID, nil); r.Status != 404 {
		t.Fatalf("deleted for good: %d", r.Status)
	}
	if n := countRows(t, e, `SELECT count(*) FROM reminders`); n != 0 {
		t.Fatalf("%d reminders left", n)
	}

	acts := strings.Join(e.AuditActions(), ",")
	for _, a := range []string{"item.trash:success", "item.restore:success", "item.delete:success"} {
		if !strings.Contains(acts, a) {
			t.Fatalf("audit %s missing: %s", a, acts)
		}
	}
}

func TestTrashListPagesAndEmpties(t *testing.T) {
	e := start(t)
	bob := e.NewMember("bob")
	var ids []string
	for i := range 5 {
		it := createItem(t, e.Admin, map[string]any{"title": fmt.Sprintf("Old note %d", i)})
		e.Admin.MustDo(http.MethodDelete, "/items/"+it.ID, nil, 204, nil)
		ids = append(ids, it.ID)
		e.Clock.Advance(time.Minute)
	}
	bobs := createItem(t, bob, map[string]any{"title": "Bob's note"})
	bob.MustDo(http.MethodDelete, "/items/"+bobs.ID, nil, 204, nil)

	// Newest first, paged.
	var seen []string
	cursor := ""
	for range 5 {
		p := listTrash(t, e.Admin, "?limit=2&cursor="+url.QueryEscape(cursor))
		seen = append(seen, trashIDs(p)...)
		if cursor = p.NextCursor; cursor == "" {
			break
		}
	}
	want := slices.Clone(ids)
	slices.Reverse(want)
	if !slices.Equal(seen, want) {
		t.Fatalf("trash pages %v, want %v", seen, want)
	}
	if r := e.Admin.Do(http.MethodGet, "/trash?cursor=bogus", nil); r.Status != 422 {
		t.Fatalf("bad cursor: %d", r.Status)
	}

	var out struct {
		Deleted int `json:"deleted"`
	}
	e.Admin.MustDo(http.MethodDelete, "/trash", nil, 200, &out)
	if out.Deleted != 5 || len(listTrash(t, e.Admin, "").Items) != 0 {
		t.Fatalf("emptied %d", out.Deleted)
	}
	// Another user's trash is untouched.
	if p := listTrash(t, bob, ""); len(p.Items) != 1 {
		t.Fatalf("bob's trash after the admin emptied theirs: %v", trashIDs(p))
	}
	if !slices.Contains(e.AuditActions(), "trash.empty:success") {
		t.Fatal("no trash.empty audit")
	}
	e.Admin.MustDo(http.MethodDelete, "/trash", nil, 200, &out)
	if out.Deleted != 0 {
		t.Fatalf("second empty deleted %d", out.Deleted)
	}
}

func TestTrashPurgeAfterRetention(t *testing.T) {
	e := start(t)
	e.Admin = e.WithToken(e.CreateToken("purge", true)) // a session would idle out
	keep := createItem(t, e.Admin, map[string]any{"title": "Still here"})
	var trashed []string
	for i := range 105 { // more than one purge batch
		it := createItem(t, e.Admin, map[string]any{"title": fmt.Sprintf("Scratch %d", i)})
		e.Admin.MustDo(http.MethodDelete, "/items/"+it.ID, nil, 204, nil)
		trashed = append(trashed, it.ID)
	}
	status, _, body := rawUpload(t, e.Admin, url.Values{"item_id": {trashed[0]}, "filename": {"a.png"}}, "image/png", testPNG(t, 8, 8))
	if status != 404 {
		t.Fatalf("upload to a trashed item: %d %s", status, body)
	}
	late := createItem(t, e.Admin, map[string]any{"title": "Trashed later"})
	status, _, body = rawUpload(t, e.Admin, url.Values{"item_id": {late.ID}, "filename": {"a.png"}}, "image/png", testPNG(t, 8, 8))
	if status != 201 {
		t.Fatalf("upload: %d %s", status, body)
	}
	e.Clock.Advance(24 * time.Hour)
	e.Admin.MustDo(http.MethodDelete, "/items/"+late.ID, nil, 204, nil)

	// Day 29 for the first batch: nothing is purged yet.
	e.Clock.Advance(28 * 24 * time.Hour)
	runJob(t, e, "items.trash.purge")
	if n := countRows(t, e, `SELECT count(*) FROM items WHERE trashed_at IS NOT NULL`); n != 106 {
		t.Fatalf("%d trashed items before the retention", n)
	}
	// Day 30: the first 105 go; the one trashed a day later stays.
	e.Clock.Advance(24 * time.Hour)
	runJob(t, e, "items.trash.purge")
	if n := countRows(t, e, `SELECT count(*) FROM items WHERE trashed_at IS NOT NULL`); n != 1 {
		t.Fatalf("%d trashed items after the retention", n)
	}
	if n := countRows(t, e, `SELECT count(*) FROM items_fts WHERE item_id = ?`, trashed[0]); n != 0 {
		t.Fatal("full-text row left behind")
	}
	if r := e.Admin.Do(http.MethodGet, "/items/"+keep.ID, nil); r.Status != 200 {
		t.Fatalf("live item: %d", r.Status)
	}
	// Idempotent: a second run has nothing to do.
	runJob(t, e, "items.trash.purge")
	if n := countRows(t, e, `SELECT count(*) FROM audit_log WHERE action = 'item.purge'`); n != 105 {
		t.Fatalf("%d purge audit entries", n)
	}
	// The last one goes with its file.
	before := blobCount(t, e)
	e.Clock.Advance(24 * time.Hour)
	runJob(t, e, "items.trash.purge")
	runJob(t, e, "attachments.purge")
	if n := countRows(t, e, `SELECT count(*) FROM items WHERE trashed_at IS NOT NULL`); n != 0 {
		t.Fatalf("%d trashed items left", n)
	}
	if after := blobCount(t, e); before == 0 || after != 0 {
		t.Fatalf("blobs %d -> %d", before, after)
	}
}

func TestTrashWatchAndRecipients(t *testing.T) {
	e := start(t)
	bob := e.NewMember("bob")
	it := createItem(t, e.Admin, map[string]any{"title": "Plan the trip", "mentions": []string{"bob"}})
	admin, bobs := openWatch(t, e.Admin), openWatch(t, bob)
	for _, s := range []*stream{admin, bobs} {
		if ev := s.next(); ev.Event != "position" {
			t.Fatalf("first event %+v", ev)
		}
	}
	e.Admin.MustDo(http.MethodDelete, "/items/"+it.ID, nil, 204, nil)
	for name, s := range map[string]*stream{"admin": admin, "bob": bobs} {
		if c := s.change(); c.ID != it.ID || c.Action != "deleted" {
			t.Fatalf("%s trash change %+v", name, c)
		}
	}
	if r := bob.Do(http.MethodGet, "/items/"+it.ID, nil); r.Status != 404 {
		t.Fatalf("recipient reads a trashed item: %d", r.Status)
	}
	e.Admin.MustDo(http.MethodPost, "/items/"+it.ID+"/restore", nil, 200, nil)
	for name, s := range map[string]*stream{"admin": admin, "bob": bobs} {
		if c := s.change(); c.ID != it.ID || c.Action != "created" {
			t.Fatalf("%s restore change %+v", name, c)
		}
	}
	if r := bob.Do(http.MethodGet, "/items/"+it.ID, nil); r.Status != 200 {
		t.Fatalf("recipient after restore: %d", r.Status)
	}
}

func TestTrashTakesTheEventOffTheCalendarAndRestoreBringsItBack(t *testing.T) {
	e, _ := calendarEnv(t, nil)
	dav := newFakeCalDAV(t)
	createDAVAccount(t, e.Admin, dav)
	var it calItemT
	e.Admin.MustDo(http.MethodPost, "/items", map[string]any{"title": "Dentist", "start_at": "2026-11-20T17:00:00Z"}, 201, &it)
	e.Admin.MustDo(http.MethodPost, "/items/"+it.ID+"/calendar", map[string]any{}, 200, nil)
	syncCalendar(t, e)
	path := davObjectPath(it.ID)
	if _, ok := dav.object(path); !ok {
		t.Fatal("no event after promotion")
	}
	e.Admin.MustDo(http.MethodDelete, "/items/"+it.ID, nil, 204, nil)
	syncCalendar(t, e)
	if _, ok := dav.object(path); ok {
		t.Fatal("a trashed item's event is still on the calendar")
	}
	if got := getCalItem(t, e.Admin, it.ID); got.Calendar != nil {
		t.Fatalf("trashed item still linked: %+v", got.Calendar)
	}
	e.Admin.MustDo(http.MethodPost, "/items/"+it.ID+"/restore", nil, 200, nil)
	if got := getCalItem(t, e.Admin, it.ID); got.Calendar == nil || got.Calendar.State != "pending" {
		t.Fatalf("restored item's calendar %+v", got.Calendar)
	}
	syncCalendar(t, e)
	if _, ok := dav.object(path); !ok {
		t.Fatal("restoring the item did not put its event back")
	}
	if got := getCalItem(t, e.Admin, it.ID); got.Calendar == nil || got.Calendar.State != "synced" {
		t.Fatalf("restored item's calendar after sync %+v", got.Calendar)
	}
}

// Whoever moved an item to the trash can read and restore it (the undo
// toast works for household members); nobody else can, and emptying the
// trash only touches the caller's own items.
func TestTrashRestoreByWhoTrashedIt(t *testing.T) {
	e := start(t)
	bob := e.NewMember("bob")
	carol := e.NewMember("carol")
	it := createItem(t, e.Admin, map[string]any{"title": "Shared shopping", "visibility": "household"})
	bob.MustDo(http.MethodDelete, "/items/"+it.ID, nil, 204, nil)

	var got trashItem
	bob.MustDo(http.MethodGet, "/items/"+it.ID, nil, 200, &got)
	if got.TrashedAt == nil || got.TrashedBy == "" {
		t.Fatalf("get-item by who trashed it: %+v", got)
	}
	if r := carol.Do(http.MethodGet, "/items/"+it.ID, nil); r.Status != 404 {
		t.Fatalf("a third member reads the trashed item: %d", r.Status)
	}
	if r := carol.Do(http.MethodPost, "/items/"+it.ID+"/restore", nil); r.Status != 404 {
		t.Fatalf("a third member restores: %d", r.Status)
	}
	// Bob's empty-trash leaves the owner's item alone.
	var out struct{ Deleted int }
	bob.MustDo(http.MethodDelete, "/trash", nil, 200, &out)
	if out.Deleted != 0 || len(listTrash(t, e.Admin, "").Items) != 1 {
		t.Fatalf("bob emptied the owner's trash: %d", out.Deleted)
	}
	var back trashItem
	bob.MustDo(http.MethodPost, "/items/"+it.ID+"/restore", nil, 200, &back)
	if back.TrashedAt != nil {
		t.Fatalf("restored %+v", back)
	}
	if len(listTrash(t, bob, "").Items) != 0 || len(listTrash(t, e.Admin, "").Items) != 0 {
		t.Fatal("the restored item is still in a trash")
	}
}

// Anyone who can see an item can trash it, a mentioned user included (that
// predates the trash). They see it in their Trash and can restore it, but
// not delete it for good; its owner can do all three.
func TestTrashMentionedUserTrashesAndRestores(t *testing.T) {
	e := start(t)
	bob := e.NewMember("bob")
	it := createItem(t, e.Admin, map[string]any{"title": "Plan the trip", "mentions": []string{"bob"}})
	bob.MustDo(http.MethodDelete, "/items/"+it.ID, nil, 204, nil)

	p := listTrash(t, bob, "")
	if len(p.Items) != 1 || p.Items[0].ID != it.ID || p.Total != 1 || p.Owned != 0 {
		t.Fatalf("mentioned user's trash %+v", p)
	}
	if r := bob.Do(http.MethodDelete, "/trash/"+it.ID, nil); r.Status != 404 {
		t.Fatalf("a mentioned user deletes for good: %d", r.Status)
	}
	var back trashItem
	bob.MustDo(http.MethodPost, "/items/"+it.ID+"/restore", nil, 200, &back)
	if back.TrashedAt != nil {
		t.Fatalf("restored %+v", back)
	}
	bob.MustDo(http.MethodGet, "/items/"+it.ID, nil, 200, nil)

	// The owner trashes it again; the mentioned user no longer sees it.
	e.Admin.MustDo(http.MethodDelete, "/items/"+it.ID, nil, 204, nil)
	if r := bob.Do(http.MethodPost, "/items/"+it.ID+"/restore", nil); r.Status != 404 {
		t.Fatalf("a mentioned user restores the owner's trashed item: %d", r.Status)
	}
	e.Admin.MustDo(http.MethodPost, "/items/"+it.ID+"/restore", nil, 200, nil)
}

// The counts cover the whole trash, not the page that was read.
func TestTrashCountsIgnorePaging(t *testing.T) {
	e := start(t)
	bob := e.NewMember("bob")
	for i := range 3 {
		it := createItem(t, e.Admin, map[string]any{"title": fmt.Sprintf("own %d", i)})
		e.Admin.MustDo(http.MethodDelete, "/items/"+it.ID, nil, 204, nil)
	}
	other := createItem(t, bob, map[string]any{"title": "bob's", "visibility": "household"})
	e.Admin.MustDo(http.MethodDelete, "/items/"+other.ID, nil, 204, nil)
	p := listTrash(t, e.Admin, "?limit=1")
	if len(p.Items) != 1 || p.NextCursor == "" || p.Total != 4 || p.Owned != 3 {
		t.Fatalf("first page %+v", p)
	}
	p = listTrash(t, e.Admin, "?limit=1&cursor="+url.QueryEscape(p.NextCursor))
	if p.Total != 4 || p.Owned != 3 {
		t.Fatalf("second page %+v", p)
	}
}
