package acceptance_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/apptest"
)

func getRemItem(t *testing.T, c *apptest.Client, id string) remItem {
	t.Helper()
	var it remItem
	c.MustDo(http.MethodGet, "/items/"+id, nil, 200, &it)
	return it
}

func firedEvents(t *testing.T, e *apptest.Env) []map[string]any {
	t.Helper()
	rows, err := e.App.DB.R.Query(`SELECT subject, payload FROM event_outbox WHERE type = 'orbit.reminder.fired.v1' ORDER BY rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var subject, payload string
		_ = rows.Scan(&subject, &payload)
		var env struct {
			Data map[string]any `json:"data"`
		}
		_ = json.Unmarshal([]byte(payload), &env)
		env.Data["_subject"] = subject
		out = append(out, env.Data)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func sameTime(a *time.Time, b time.Time) bool { return a != nil && a.Equal(b) }

func TestRemindersScheduleRecomputeFireSnoozeAndCancel(t *testing.T) {
	e := pulseEnv(t, &recordingSink{})
	// A token: the test moves the clock past the session idle timeout.
	c := e.WithToken(e.CreateToken("reminders", true))
	t0 := e.Clock.Now()
	due := t0.Add(2 * time.Hour)
	var it remItem
	c.MustDo(http.MethodPost, "/items", map[string]any{"title": "Pay rent", "due_at": due, "reminders": []map[string]any{
		{"offset": "-15m"}, {"at": t0.Add(20 * time.Minute), "channels": []string{"web_push", "pulse"}}}}, 201, &it)
	if len(it.Reminders) != 2 {
		t.Fatalf("reminders %+v", it.Reminders)
	}
	rel, abs := it.Reminders[0], it.Reminders[1]
	if rel.Offset != "-15m" || rel.Anchor != "due_at" || !sameTime(rel.FireAt, due.Add(-15*time.Minute)) || rel.State != "scheduled" ||
		!slices.Equal(rel.Channels, []string{"telegram", "web_push", "pulse"}) {
		t.Fatalf("offset reminder %+v", rel)
	}
	if !sameTime(abs.FireAt, t0.Add(20*time.Minute)) || !slices.Equal(abs.Channels, []string{"web_push", "pulse"}) || abs.Anchor != "" {
		t.Fatalf("absolute reminder %+v", abs)
	}

	// Moving due_at moves the offset reminder in the same write.
	c.MustDo(http.MethodPatch, "/items/"+it.ID, map[string]any{"due_at": due.Add(3 * time.Hour)}, 200, &it, "If-Match", "*")
	if !sameTime(it.Reminders[0].FireAt, due.Add(3*time.Hour-15*time.Minute)) || !sameTime(it.Reminders[1].FireAt, t0.Add(20*time.Minute)) {
		t.Fatalf("after due change %+v", it.Reminders)
	}
	// Clearing due_at leaves it unscheduled; setting it again schedules it.
	c.MustDo(http.MethodPatch, "/items/"+it.ID, map[string]any{"due_at": nil}, 200, &it, "If-Match", "*")
	if it.Reminders[0].State != "unscheduled" || it.Reminders[0].NextFireAt != nil {
		t.Fatalf("without due %+v", it.Reminders[0])
	}
	c.MustDo(http.MethodPatch, "/items/"+it.ID, map[string]any{"due_at": due.Add(3 * time.Hour)}, 200, &it, "If-Match", "*")

	// has_reminders is a real filter now.
	createItem(t, c, map[string]any{"title": "No reminders"})
	if got := titles(listItems(t, c, url.Values{"filter": {"has_reminders"}})); !slices.Equal(got, []string{"Pay rent"}) {
		t.Fatalf("has_reminders: %v", got)
	}

	// Nothing is due yet.
	runJob(t, e, "reminders.fire")
	if n := len(firedEvents(t, e)); n != 0 {
		t.Fatalf("fired early: %d", n)
	}
	e.Clock.Advance(21 * time.Minute)
	runJob(t, e, "reminders.fire")
	runJob(t, e, "reminders.fire") // a second run fires nothing new
	ev := firedEvents(t, e)
	if len(ev) != 1 || ev[0]["id"] != abs.ID || ev[0]["item_id"] != it.ID || ev[0]["title"] != "Pay rent" || ev[0]["snoozed"] != false ||
		ev[0]["_subject"] != "evt.orbit.reminder.fired."+abs.ID {
		t.Fatalf("fired events %v", ev)
	}
	it = getRemItem(t, c, it.ID)
	if it.Reminders[1].State != "fired" || !sameTime(it.Reminders[1].FiredAt, e.Clock.Now()) || it.Reminders[0].State != "scheduled" {
		t.Fatalf("after firing %+v", it.Reminders)
	}

	// Snoozing a fired reminder re-arms it.
	var r reminder
	c.MustDo(http.MethodPost, "/reminders/"+abs.ID+"/snooze", map[string]any{"duration": "1h"}, 200, &r)
	if r.State != "snoozed" || r.FiredAt != nil || !sameTime(r.NextFireAt, e.Clock.Now().Add(time.Hour)) {
		t.Fatalf("snoozed %+v", r)
	}
	if resp := c.Do(http.MethodPost, "/reminders/"+abs.ID+"/snooze", map[string]any{"duration": "1h", "until": t0}); resp.Status != 422 {
		t.Fatalf("both until and duration: %d", resp.Status)
	}
	if resp := c.Do(http.MethodPost, "/reminders/"+abs.ID+"/snooze", map[string]any{"until": t0}); resp.Status != 422 {
		t.Fatalf("until in the past: %d", resp.Status)
	}
	e.Clock.Advance(61 * time.Minute)
	runJob(t, e, "reminders.fire")
	if ev = firedEvents(t, e); len(ev) != 2 || ev[1]["snoozed"] != true {
		t.Fatalf("snoozed fire %v", ev)
	}

	// update-reminder needs If-Match and checks it.
	if resp := c.Do(http.MethodPatch, "/reminders/"+rel.ID, map[string]any{"offset": "-30m"}); resp.Status != 428 {
		t.Fatalf("no If-Match: %d", resp.Status)
	}
	if resp := c.Do(http.MethodPatch, "/reminders/"+rel.ID, map[string]any{"offset": "-30m"}, "If-Match", `"r99"`); resp.Status != 412 {
		t.Fatalf("stale If-Match: %d", resp.Status)
	}
	cur := getRemItem(t, c, it.ID).Reminders[0]
	c.MustDo(http.MethodPatch, "/reminders/"+rel.ID, map[string]any{"offset": "-30m"}, 200, &r, "If-Match", `"r`+itoa64(cur.Revision)+`"`)
	if r.Offset != "-30m" || !sameTime(r.FireAt, due.Add(3*time.Hour-30*time.Minute)) {
		t.Fatalf("updated %+v", r)
	}

	// Completing cancels pending reminders; reopening re-arms them.
	c.MustDo(http.MethodPost, "/items/"+it.ID+"/complete", nil, 200, &it)
	if it.Reminders[0].State != "cancelled" || it.Reminders[0].NextFireAt != nil {
		t.Fatalf("after complete %+v", it.Reminders[0])
	}
	if resp := c.Do(http.MethodPost, "/reminders/"+rel.ID+"/snooze", map[string]any{"duration": "1h"}); resp.Status != 409 {
		t.Fatalf("snooze on a done item: %d", resp.Status)
	}
	c.MustDo(http.MethodPatch, "/items/"+it.ID, map[string]any{"status": "open"}, 200, &it, "If-Match", "*")
	if it.Reminders[0].State != "scheduled" || it.Reminders[0].NextFireAt == nil {
		t.Fatalf("after reopen %+v", it.Reminders[0])
	}
	c.MustDo(http.MethodPost, "/items/"+it.ID+"/complete", nil, 200, nil)
	e.Clock.Advance(6 * time.Hour)
	runJob(t, e, "reminders.fire")
	if n := len(firedEvents(t, e)); n != 2 {
		t.Fatalf("a cancelled reminder fired: %d events", n)
	}

	// Trashing the item hides its reminders; deleting it for good deletes them.
	c.MustDo(http.MethodDelete, "/items/"+it.ID, nil, 204, nil)
	if resp := c.Do(http.MethodGet, "/reminders/"+rel.ID, nil); resp.Status != 404 {
		t.Fatalf("reminder of a trashed item: %d", resp.Status)
	}
	c.MustDo(http.MethodDelete, "/trash/"+it.ID, nil, 204, nil)
	if n := countRows(t, e, `SELECT count(*) FROM reminders`); n != 0 {
		t.Fatalf("%d reminders left", n)
	}
}

func TestReminderReplaceValidationAndAccess(t *testing.T) {
	e := start(t)
	c := e.Admin
	t0 := e.Clock.Now()
	var it remItem
	c.MustDo(http.MethodPost, "/items", map[string]any{"title": "Dentist", "visibility": "private", "reminders": []map[string]any{
		{"offset": "-1d"}, {"at": t0.Add(time.Hour)}}}, 201, &it)
	keep, drop := it.Reminders[0], it.Reminders[1]
	if keep.State != "unscheduled" {
		t.Fatalf("offset without due_at: %+v", keep)
	}

	// PATCH reminders: listed ids are kept, new entries added, the rest deleted.
	c.MustDo(http.MethodPatch, "/items/"+it.ID, map[string]any{"due_at": t0.Add(48 * time.Hour), "reminders": []map[string]any{
		{"id": keep.ID, "offset": "-2h"}, {"at": t0.Add(3 * time.Hour), "channels": []string{"telegram"}}}}, 200, &it, "If-Match", "*")
	if len(it.Reminders) != 2 || it.Reminders[0].ID != keep.ID || it.Reminders[0].Offset != "-2h" ||
		!sameTime(it.Reminders[0].FireAt, t0.Add(46*time.Hour)) || it.Reminders[1].ID == drop.ID || it.Reminders[1].Channels[0] != "telegram" {
		t.Fatalf("replaced %+v", it.Reminders)
	}
	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"unknown id", map[string]any{"reminders": []map[string]any{{"id": drop.ID, "offset": "-1h"}}}},
		{"at and offset", map[string]any{"reminders": []map[string]any{{"offset": "-1h", "at": t0}}}},
		{"bad offset", map[string]any{"reminders": []map[string]any{{"offset": "soon"}}}},
		{"bad channel", map[string]any{"reminders": []map[string]any{{"offset": "-1h", "channels": []string{"sms"}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if r := c.Do(http.MethodPatch, "/items/"+it.ID, tc.body, "If-Match", "*"); r.Status != 422 {
				t.Fatalf("status %d: %s", r.Status, r.Body)
			}
		})
	}
	if n := len(getRemItem(t, c, it.ID).Reminders); n != 2 {
		t.Fatalf("a rejected patch changed reminders: %d", n)
	}

	// create-reminder relative to start_at stays unscheduled until start_at is set.
	var r reminder
	c.MustDo(http.MethodPost, "/items/"+it.ID+"/reminders", map[string]any{"offset": "-10m", "anchor": "start_at"}, 201, &r)
	if r.State != "unscheduled" || r.Anchor != "start_at" {
		t.Fatalf("created %+v", r)
	}
	c.MustDo(http.MethodPatch, "/items/"+it.ID, map[string]any{"start_at": t0.Add(5 * time.Hour)}, 200, nil, "If-Match", "*")
	c.MustDo(http.MethodGet, "/reminders/"+r.ID, nil, 200, &r)
	if r.State != "scheduled" || !sameTime(r.FireAt, t0.Add(5*time.Hour-10*time.Minute)) {
		t.Fatalf("after start_at %+v", r)
	}
	var list struct{ Items []reminder }
	c.MustDo(http.MethodGet, "/items/"+it.ID+"/reminders", nil, 200, &list)
	if len(list.Items) != 3 {
		t.Fatalf("list %d", len(list.Items))
	}
	c.MustDo(http.MethodDelete, "/reminders/"+r.ID, nil, 204, nil)

	// snooze-item adds a one-off reminder when none has fired.
	c.MustDo(http.MethodPost, "/items/"+it.ID+"/snooze", map[string]any{"duration": "1h"}, 200, &r)
	if !sameTime(r.At, t0.Add(time.Hour)) || r.State != "scheduled" || len(r.Channels) != 3 {
		t.Fatalf("snooze-item %+v", r)
	}

	// Another member cannot see or touch a private item's reminders.
	m := e.NewMember("bob")
	for _, req := range []struct{ method, path string }{
		{http.MethodGet, "/items/" + it.ID + "/reminders"}, {http.MethodGet, "/reminders/" + keep.ID},
		{http.MethodPost, "/reminders/" + keep.ID + "/snooze"}, {http.MethodDelete, "/reminders/" + keep.ID},
	} {
		if resp := m.Do(req.method, req.path, map[string]any{"duration": "1h"}); resp.Status != 404 {
			t.Fatalf("%s %s as another user: %d", req.method, req.path, resp.Status)
		}
	}
}

func TestRemindersNeverFireTwice(t *testing.T) {
	e := pulseEnv(t, &recordingSink{})
	c := e.WithToken(e.CreateToken("burst", true))
	at := e.Clock.Now().Add(time.Minute)
	const n = 30
	for i := range n {
		createItem(t, c, map[string]any{"title": "Burst " + itoa64(int64(i)), "reminders": []map[string]any{{"at": at}}})
	}
	e.Clock.Advance(2 * time.Minute)
	var wg sync.WaitGroup
	var mu sync.Mutex
	total := 0
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fired, err := e.App.Svc.Notifications.Reminders.FireDue(sysCtx(t))
			if err != nil {
				t.Error(err)
			}
			mu.Lock()
			total += fired
			mu.Unlock()
		}()
	}
	wg.Wait()
	if total != n {
		t.Fatalf("fired %d times, want %d", total, n)
	}
	if got := len(firedEvents(t, e)); got != n {
		t.Fatalf("%d reminder.fired events, want %d", got, n)
	}
	if got := countRows(t, e, `SELECT count(*) FROM reminders WHERE fired_at IS NULL OR next_fire_at IS NOT NULL`); got != 0 {
		t.Fatalf("%d reminders not fired once", got)
	}
}
