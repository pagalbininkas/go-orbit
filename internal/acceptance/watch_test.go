package acceptance_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-x/changefeed"

	"github.com/aurimasniekis/go-orbit/internal/apptest"
	"github.com/aurimasniekis/go-orbit/internal/changes"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

type sseEvent struct {
	ID    string
	Event string
	Data  string
}

type stream struct {
	t      *testing.T
	events chan sseEvent
	done   chan struct{}
}

// openWatch follows the live changes from now on, as a page that has just
// loaded does. The first event is the position.
func openWatch(t *testing.T, c *apptest.Client) *stream {
	t.Helper()
	return openStream(t, c, "/watch?live=1")
}

// openStream opens the stream at path and parses events in the background. The
// response body is closed when the test ends.
func openStream(t *testing.T, c *apptest.Client, path string, hdr ...string) *stream {
	t.Helper()
	resp := c.Raw(http.MethodGet, path, nil, hdr...)
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		resp.Body.Close()
		t.Fatalf("watch: %d %v", resp.StatusCode, resp.Header)
	}
	s := &stream{t: t, events: make(chan sseEvent, 100), done: make(chan struct{})}
	t.Cleanup(func() { resp.Body.Close() })
	go func() {
		defer close(s.done)
		sc := bufio.NewScanner(resp.Body)
		var ev sseEvent
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if ev.Event != "" {
					s.events <- ev
				}
				ev = sseEvent{}
			case strings.HasPrefix(line, "id: "):
				ev.ID = line[4:]
			case strings.HasPrefix(line, "event: "):
				ev.Event = line[7:]
			case strings.HasPrefix(line, "data: "):
				ev.Data = line[6:]
			}
		}
	}()
	return s
}

// next returns the next event, failing after a timeout.
func (s *stream) next() sseEvent {
	s.t.Helper()
	select {
	case ev := <-s.events:
		return ev
	case <-time.After(5 * time.Second):
		s.t.Fatal("no event within 5s")
	}
	return sseEvent{}
}

// none asserts that no event arrives for a short while.
func (s *stream) none() {
	s.t.Helper()
	select {
	case ev := <-s.events:
		s.t.Fatalf("unexpected event %+v", ev)
	case <-time.After(300 * time.Millisecond):
	}
}

type change struct {
	Seq    int64  `json:"seq"`
	Type   string `json:"type"`
	ID     string `json:"id"`
	Action string `json:"action"`
}

func (s *stream) change() change {
	s.t.Helper()
	ev := s.next()
	if ev.Event != "change" {
		s.t.Fatalf("want a change, got %+v", ev)
	}
	var c change
	if err := json.Unmarshal([]byte(ev.Data), &c); err != nil {
		s.t.Fatal(err)
	}
	return c
}

func TestWatchStreamsVisibleChanges(t *testing.T) {
	e := start(t)
	bob := e.NewMember("bob")
	admin := openWatch(t, e.Admin)
	bobs := openWatch(t, bob)
	for _, s := range []*stream{admin, bobs} {
		if ev := s.next(); ev.Event != "position" {
			t.Fatalf("first event %+v", ev)
		}
	}

	private := createItem(t, e.Admin, map[string]any{"title": "Private"})
	c := admin.change()
	if c.Type != "item" || c.ID != private.ID || c.Action != "created" || c.Seq == 0 {
		t.Fatalf("change %+v", c)
	}
	bobs.none() // bob may not learn about the admin's private item

	shared := createItem(t, e.Admin, map[string]any{"title": "Shared", "visibility": "household"})
	if c := admin.change(); c.ID != shared.ID {
		t.Fatalf("admin change %+v", c)
	}
	if c := bobs.change(); c.ID != shared.ID || c.Action != "created" {
		t.Fatalf("bob change %+v", c)
	}
	// Making a household item private is still announced to bob (he must drop it).
	e.Admin.MustDo(http.MethodPatch, "/items/"+shared.ID, map[string]any{"visibility": "private"}, 200, nil, "If-Match", "*")
	if c := bobs.change(); c.ID != shared.ID || c.Action != "updated" {
		t.Fatalf("bob change %+v", c)
	}
	admin.change()
	e.Admin.MustDo(http.MethodDelete, "/items/"+private.ID, nil, 204, nil)
	last := admin.change()
	if last.Action != "deleted" {
		t.Fatalf("delete change %+v", last)
	}
	bobs.none()

	// Resuming from an earlier id replays what was missed (the private
	// item's creation is the first of the last three changes).
	resumed := openStream(t, e.Admin, "/watch?after="+strconv.FormatInt(c.Seq, 10))
	var seqs []int64
	for range 3 {
		seqs = append(seqs, resumed.change().Seq)
	}
	if seqs[2] != last.Seq {
		t.Fatalf("replayed %v, last %d", seqs, last.Seq)
	}
	resumed.none()

	// Shutdown ends open streams.
	e.App.Svc.Deps.Changes.Close()
	select {
	case <-admin.done:
	case <-time.After(5 * time.Second):
		t.Fatal("stream still open after shutdown")
	}
}

func TestWatchIsForBrowserSessions(t *testing.T) {
	e := start(t)
	tok := e.WithToken(e.CreateToken("agent", true))
	resp := tok.Raw(http.MethodGet, "/watch", nil)
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("token watch: %d", resp.StatusCode)
	}
	resp = e.NewBrowser().Raw(http.MethodGet, "/watch", nil)
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("anonymous watch: %d", resp.StatusCode)
	}
}

// visibleChanges returns the retained changes that a user may be told about.
func visibleChanges(t *testing.T, e *apptest.Env, userID string, manage bool) []changefeed.Change {
	t.Helper()
	all, err := changefeed.Since(t.Context(), e.App.DB.R, 0, 10_000)
	if err != nil {
		t.Fatal(err)
	}
	v := changes.Viewer{UserID: userID, Manage: func(context.Context) (bool, error) { return manage, nil }}
	return slices.DeleteFunc(all, func(c changefeed.Change) bool {
		ok, err := v.Allowed(t.Context(), e.App.DB.R, c)
		if err != nil {
			t.Fatal(err)
		}
		return !ok
	})
}

// record writes one change row as a service does, and wakes the streams.
func record(t *testing.T, e *apptest.Env, c changes.Change) {
	t.Helper()
	d := e.App.Svc.Deps
	if err := d.Tx(t.Context(), func(tx *store.Tx, now time.Time) error { return changes.Record(t.Context(), tx, now, c) }); err != nil {
		t.Fatal(err)
	}
}

// TestWatchTellsOnlyWhoMaySee records every kind of audience and checks what
// each user's stream says, live and replayed, in today's and the 0.4 format.
func TestWatchTellsOnlyWhoMaySee(t *testing.T) {
	e := start(t)
	bob, carol := e.NewMember("bob"), e.NewMember("carol")
	admin, bobID := userID(t, e, "admin"), userID(t, e, "bob")
	it := createItem(t, e.Admin, map[string]any{"title": "For Bob", "mentions": []string{"bob"}})
	from := strconv.FormatInt(lastSeq(t, e), 10)
	clients := map[string]*apptest.Client{"admin": e.Admin, "bob": bob, "carol": carol}
	live, live04 := map[string]*stream{}, map[string]*stream{}
	for name, c := range clients {
		live[name], live04[name] = openWatch(t, c), openStream(t, c, "/watch")
		live[name].next()
		live04[name].next()
	}

	for _, c := range []changes.Change{
		{Kind: "label_key", ID: "everyone"},
		{Kind: "view", ID: "household", OwnerID: admin, Household: true},
		{Kind: "view", ID: "admins-own", OwnerID: admin},
		{Kind: "push_subscription", ID: "bobs-own", OwnerID: bobID},
		{Kind: "item", ID: it.ID, OwnerID: admin},       // mentions bob
		{Kind: "item", ID: "private", OwnerID: admin},   // mentions nobody
		{Kind: "attachment", ID: it.ID, OwnerID: admin}, // a mention opens items only
		{Kind: "webhook_delivery", ID: "delivery"},      // automations.manage only
		{Kind: "label_key", ID: "last"},
	} {
		c.Action = changes.Updated
		record(t, e, c)
	}
	want := map[string][]string{
		"admin": {"everyone", "household", "admins-own", it.ID, "private", it.ID, "delivery", "last"},
		"bob":   {"everyone", "household", "bobs-own", it.ID, "last"},
		"carol": {"everyone", "household", "last"},
	}
	read := func(s *stream) (ids []string) {
		for {
			ev := s.next()
			if ev.Event == "ready" {
				continue
			}
			var c change
			if err := json.Unmarshal([]byte(ev.Data), &c); err != nil || ev.Event != "change" {
				t.Fatalf("event %+v", ev)
			}
			ids = append(ids, c.ID)
			if c.ID == "last" {
				return ids
			}
		}
	}
	for name, c := range clients {
		for how, s := range map[string]*stream{"live": live[name], "replayed": openStream(t, c, "/watch?after="+from),
			"live, 0.4": live04[name], "replayed, 0.4": openStream(t, c, "/watch?last_event_id="+from)} {
			if got := read(s); !slices.Equal(got, want[name]) {
				t.Errorf("%s, %s: %v, want %v", name, how, got, want[name])
			}
		}
	}
}

// TestWatchFollowsPermissionChanges: what an open stream may say follows the
// user's role and the item's mentions as they are now.
func TestWatchFollowsPermissionChanges(t *testing.T) {
	e := start(t)
	carol := e.NewMember("carol")
	carolID, admin := userID(t, e, "carol"), userID(t, e, "admin")
	role := func(r string) {
		e.Admin.MustDo(http.MethodPatch, "/users/"+carolID, map[string]any{"role": r}, 200, nil, "If-Match", "*")
	}
	s := openWatch(t, carol)
	s.next()
	delivery := func(id string) {
		record(t, e, changes.Change{Kind: "webhook_delivery", ID: id, Action: changes.Updated})
	}
	everyone := func(id string) { record(t, e, changes.Change{Kind: "label_key", ID: id, Action: changes.Updated}) }
	expect := func(id string) {
		t.Helper()
		if c := s.change(); c.ID != id {
			t.Fatalf("got %+v, want %s", c, id)
		}
	}
	delivery("as-member")
	everyone("1")
	expect("1")
	role("admin")
	delivery("as-admin")
	expect("as-admin")
	role("member")
	delivery("after-demotion")
	everyone("2")
	expect("2")

	it := createItem(t, e.Admin, map[string]any{"title": "Private"})
	everyone("3")
	expect("3")
	e.Admin.MustDo(http.MethodPatch, "/items/"+it.ID, map[string]any{"mentions": []string{"carol"}}, 200, nil, "If-Match", "*")
	expect(it.ID)
	e.Admin.MustDo(http.MethodPatch, "/items/"+it.ID, map[string]any{"mentions": []string{}}, 200, nil, "If-Match", "*")
	expect(it.ID) // told once that it is gone
	record(t, e, changes.Change{Kind: "item", ID: it.ID, Action: changes.Updated, OwnerID: admin})
	everyone("4")
	expect("4")

	// Disabling the user ends the stream.
	e.Admin.MustDo(http.MethodPatch, "/users/"+carolID, map[string]any{"disabled": true}, 200, nil, "If-Match", "*")
	if ev := s.next(); ev.Event != "end" || !strings.Contains(ev.Data, "unauthenticated") {
		t.Fatalf("after disabling: %+v", ev)
	}
	select {
	case <-s.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the stream outlived its user")
	}
}

// pruned leaves a feed whose older changes are gone: only the newest of the
// old ones, and what came after it.
func pruned(t *testing.T) (*apptest.Env, *apptest.Client, int64) {
	t.Helper()
	e := start(t)
	for _, title := range []string{"Old", "Older", "Oldest"} {
		createItem(t, e.Admin, map[string]any{"title": title})
	}
	e.Clock.Advance(8 * 24 * time.Hour)
	if err := e.App.RunJob(t.Context(), "changes.prune"); err != nil {
		t.Fatal(err)
	}
	oldest := lastSeq(t, e)
	if n := countRows(t, e, `SELECT count(*) FROM changes`); n != 1 {
		t.Fatalf("%d changes left, want the newest only", n)
	}
	return e, e.SignIn("admin", apptest.AdminPassword), oldest
}

func TestWatchReportsAGap(t *testing.T) {
	e, c, oldest := pruned(t)
	s := openStream(t, c, "/watch?after=1")
	if ev := s.next(); ev.Event != "gap" || ev.Data != fmt.Sprintf(`{"after":1,"oldest":%d}`, oldest) {
		t.Fatalf("want a gap, got %+v", ev)
	}
	if ch := s.change(); ch.Seq != oldest {
		t.Fatalf("after the gap %+v", ch)
	}
	later := createItem(t, c, map[string]any{"title": "Later"})
	if ch := s.change(); ch.ID != later.ID || ch.Seq != oldest+1 {
		t.Fatalf("live after the gap %+v", ch)
	}
	// Right before the oldest change nothing is missing.
	if ch := openStream(t, c, "/watch?after="+strconv.FormatInt(oldest-1, 10)).change(); ch.Seq != oldest {
		t.Fatalf("resume at the edge %+v", ch)
	}
	// A position from before a restore of an older backup.
	if ev := openStream(t, c, "/watch?after=9999").next(); ev.Event != "gap" || ev.Data != fmt.Sprintf(`{"after":9999,"oldest":%d}`, lastSeq(t, e)+1) {
		t.Fatalf("position beyond the feed: %+v", ev)
	}
	for _, bad := range []string{"x", "-1", "1.5"} {
		if r := c.Do(http.MethodGet, "/watch?after="+bad, nil); r.Status != 422 {
			t.Errorf("after=%s: %d", bad, r.Status)
		}
	}
}

// TestWatchServesTabsOf04: a web UI loaded before the upgrade keeps its stream
// format: ready, change with kind and a time as text, reset.
func TestWatchServesTabsOf04(t *testing.T) {
	e := start(t)
	ready := func(s *stream) {
		t.Helper()
		if ev := s.next(); ev.Event != "ready" || ev.Data != fmt.Sprintf(`{"seq":%d}`, lastSeq(t, e)) {
			t.Fatalf("first event %+v", ev)
		}
	}
	first := createItem(t, e.Admin, map[string]any{"title": "Before"})
	seq := lastSeq(t, e)
	s := openStream(t, e.Admin, "/watch")
	ready(s)
	s.none()
	it := createItem(t, e.Admin, map[string]any{"title": "After"})
	want := fmt.Sprintf(`{"seq":%d,"kind":"item","id":%q,"action":"created","at":"2026-11-15T09:00:00Z"}`, seq+1, it.ID)
	if ev := s.next(); ev.Event != "change" || ev.ID != strconv.FormatInt(seq+1, 10) || ev.Data != want {
		t.Fatalf("change %+v, want %s", ev, want)
	}
	// Reconnecting with the old position, in the query or the header.
	for _, s := range []*stream{openStream(t, e.Admin, "/watch?last_event_id="+strconv.FormatInt(seq-1, 10)),
		openStream(t, e.Admin, "/watch", "Last-Event-ID", strconv.FormatInt(seq-1, 10))} {
		ready(s)
		for _, id := range []string{first.ID, it.ID} {
			if ev := s.next(); ev.Event != "change" || !strings.Contains(ev.Data, id) {
				t.Fatalf("replay %+v, want %s", ev, id)
			}
		}
	}
	// A position it cannot have starts at the newest change, as before.
	s = openStream(t, e.Admin, "/watch?last_event_id=x")
	ready(s)
	s.none()
	// One the feed does not reach asks for a full refetch.
	s = openStream(t, e.Admin, "/watch?last_event_id=9999")
	ready(s)
	if ev := s.next(); ev.Event != "reset" || ev.Data != "{}" {
		t.Fatalf("beyond the feed: %+v", ev)
	}
	later := createItem(t, e.Admin, map[string]any{"title": "Later"})
	if ev := s.next(); ev.Event != "change" || !strings.Contains(ev.Data, later.ID) {
		t.Fatalf("after the reset: %+v", ev)
	}
	// Signing out ends it without an event it does not know.
	c := e.SignIn("admin", apptest.AdminPassword)
	s = openStream(t, c, "/watch")
	ready(s)
	c.MustDo(http.MethodPost, "/auth/sign-out", nil, 204, nil)
	select {
	case <-s.done:
	case <-time.After(6 * time.Second):
		t.Fatal("the stream outlived its session")
	}
	if len(s.events) != 0 {
		t.Fatalf("unexpected event %+v", <-s.events)
	}
}

func TestWatchResetsTabsOf04AfterPruning(t *testing.T) {
	_, c, oldest := pruned(t)
	s := openStream(t, c, "/watch", "Last-Event-ID", "1")
	for _, want := range []string{"ready", "reset", "change"} {
		if ev := s.next(); ev.Event != want || (want == "change" && ev.ID != strconv.FormatInt(oldest, 10)) {
			t.Fatalf("got %+v, want %s", ev, want)
		}
	}
}
