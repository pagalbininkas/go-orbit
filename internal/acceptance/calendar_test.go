package acceptance_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-ical"

	"github.com/aurimasniekis/go-orbit/internal/app"
	"github.com/aurimasniekis/go-orbit/internal/apptest"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/config"
	"github.com/aurimasniekis/go-orbit/internal/platform/netpolicy"
)

type calLinkT struct {
	AccountID    string     `json:"account_id"`
	Provider     string     `json:"provider"`
	CalendarID   string     `json:"calendar_id"`
	CalendarName string     `json:"calendar_name"`
	State        string     `json:"state"`
	HTMLURL      string     `json:"html_url"`
	LastSyncedAt *time.Time `json:"last_synced_at"`
	Error        string     `json:"error"`
}

type calItemT struct {
	ID       string    `json:"id"`
	Title    string    `json:"title"`
	Revision int64     `json:"revision"`
	Calendar *calLinkT `json:"calendar"`
}

type calAccountT struct {
	ID                  string `json:"id"`
	Provider            string `json:"provider"`
	DisplayName         string `json:"display_name"`
	Username            string `json:"username"`
	DefaultCalendarID   string `json:"default_calendar_id"`
	DefaultCalendarName string `json:"default_calendar_name"`
	Status              string `json:"status"`
	LastError           string `json:"last_error"`
	Links               int    `json:"links"`
	Calendars           []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"calendars"`
	Revision int64 `json:"revision"`
}

// calendarEnv starts an instance whose calendar clients may reach loopback
// fakes, with logs captured.
func calendarEnv(t *testing.T, cfg func(*config.Config), opts ...apptest.Option) (*apptest.Env, *lockedBuffer) {
	logs := &lockedBuffer{}
	e := start(t, append(opts, apptest.WithOptions(func(o *app.Options) {
		o.FetchPolicy = netpolicy.Policy{PrivateCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}
		o.Log = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}), apptest.WithConfig(func(c *config.Config) {
		c.Calendar.MaxAttempts = 3
		if cfg != nil {
			cfg(c)
		}
	}))...)
	e.App.Svc.Calendar.Rand = func() float64 { return 0.5 }
	return e, logs
}

func syncCalendar(t *testing.T, e *apptest.Env) {
	t.Helper()
	if err := e.App.RunJob(context.Background(), "calendar.sync"); err != nil {
		t.Fatal(err)
	}
}

func getCalItem(t *testing.T, c *apptest.Client, id string) calItemT {
	t.Helper()
	var it calItemT
	c.MustDo(http.MethodGet, "/items/"+id, nil, 200, &it)
	return it
}

func davObjectPath(itemID string) string {
	return "/dav/calendars/ann/personal/orbit-" + itemID + ".ics"
}

// parseEvent parses an iCalendar object with an independent parser and
// returns its only event. It also checks line endings and folding.
func parseEvent(t *testing.T, body string) ical.Event {
	t.Helper()
	for _, line := range strings.Split(strings.TrimSuffix(body, "\r\n"), "\r\n") {
		if len(line) > 75 || strings.Contains(line, "\n") {
			t.Fatalf("line not folded at 75 octets or not CRLF: %q", line)
		}
	}
	cal, err := ical.NewDecoder(strings.NewReader(body)).Decode()
	if err != nil {
		t.Fatalf("parse: %v\n%s", err, body)
	}
	evs := cal.Events()
	if len(evs) != 1 {
		t.Fatalf("%d events", len(evs))
	}
	return evs[0]
}

func propText(t *testing.T, ev ical.Event, name string) string {
	t.Helper()
	p := ev.Props.Get(name)
	if p == nil {
		return ""
	}
	s, err := p.Text()
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return s
}

func requestsSince(f *fakeCalDAV, n int) []string {
	var out []string
	for _, r := range f.requests()[n:] {
		s := r.Method + " " + r.Path
		if r.IfMatch != "" {
			s += " If-Match:" + r.IfMatch
		}
		if r.IfNoneMatch != "" {
			s += " If-None-Match:" + r.IfNoneMatch
		}
		out = append(out, s)
	}
	return out
}

func createDAVAccount(t *testing.T, c *apptest.Client, f *fakeCalDAV) calAccountT {
	t.Helper()
	var acct calAccountT
	c.MustDo(http.MethodPost, "/calendar/accounts", map[string]any{"server_url": f.URL, "username": davUser, "password": davPass}, 201, &acct)
	return acct
}

func TestCalDAVPromoteSyncAndUnpromote(t *testing.T) {
	e, logs := calendarEnv(t, nil)
	dav := newFakeCalDAV(t)

	// Wrong password: 422 on password, nothing stored.
	if r := e.Admin.Do(http.MethodPost, "/calendar/accounts", map[string]any{"server_url": dav.URL, "username": davUser, "password": "wrong"}); r.Status != 422 ||
		!strings.Contains(string(r.Body), `"password"`) {
		t.Fatalf("wrong password: %d %s", r.Status, r.Body)
	}
	// Discovery through /.well-known/caldav, the principal and the home set.
	acct := createDAVAccount(t, e.Admin, dav)
	if acct.Provider != "caldav" || acct.Status != "active" || acct.DisplayName != "127.0.0.1" || len(acct.Calendars) != 2 ||
		acct.Calendars[0].Name != "Personal" || acct.Calendars[1].Name != "Work" || acct.DefaultCalendarID != "/dav/calendars/ann/personal/" ||
		acct.DefaultCalendarName != "Personal" {
		t.Fatalf("account %+v", acct)
	}
	if got := requestsSince(dav, 0); !strings.HasPrefix(strings.Join(got, "|"), "PROPFIND /.well-known/caldav") {
		t.Fatalf("discovery did not start at .well-known: %v", got)
	}

	// Promotion needs a time.
	noTime := createItem(t, e.Admin, map[string]any{"title": "Someday"})
	if r := e.Admin.Do(http.MethodPost, "/items/"+noTime.ID+"/calendar", map[string]any{}); r.Status != 422 {
		t.Fatalf("promote without a time: %d %s", r.Status, r.Body)
	}

	long := strings.Repeat("Žąsų ėžeras, ", 12)
	var it calItemT
	e.Admin.MustDo(http.MethodPost, "/items", map[string]any{"title": "Dinner, with Ann; Bob", "body_md": "Bring wine\\cheese\n" + long,
		"start_at": "2026-11-20T17:00:00Z", "end_at": "2026-11-20T19:30:00Z", "place": map[string]any{"name": "Cafe, Old Town", "address": "Main st 1"},
		"reminders": []map[string]any{{"offset": "-15m", "anchor": "start_at"}}}, 201, &it)
	if it.Calendar != nil {
		t.Fatalf("new item on a calendar: %+v", it.Calendar)
	}
	var promoted calItemT
	r := e.Admin.MustDo(http.MethodPost, "/items/"+it.ID+"/calendar", map[string]any{}, 200, &promoted)
	if c := promoted.Calendar; c == nil || c.State != "pending" || c.Provider != "caldav" || c.AccountID != acct.ID || c.CalendarName != "Personal" ||
		promoted.Revision != it.Revision || r.Header.Get("ETag") != `"r1"` {
		t.Fatalf("promoted %+v %+v", promoted, promoted.Calendar)
	}
	n := len(dav.requests())
	syncCalendar(t, e)
	path := davObjectPath(it.ID)
	if got := requestsSince(dav, n); len(got) != 1 || got[0] != "PUT "+path+" If-None-Match:*" {
		t.Fatalf("create requests %v", got)
	}
	obj, ok := dav.object(path)
	if !ok {
		t.Fatal("no event stored")
	}
	ev := parseEvent(t, obj.body)
	host, _ := url.Parse(e.Cfg.HTTP.PublicURL)
	start, _ := ev.DateTimeStart(time.UTC)
	end, _ := ev.DateTimeEnd(time.UTC)
	if uid := propText(t, ev, ical.PropUID); uid != "orbit-"+it.ID+"@"+host.Hostname() {
		t.Fatalf("UID %q", uid)
	}
	if !start.Equal(time.Date(2026, 11, 20, 17, 0, 0, 0, time.UTC)) || !end.Equal(time.Date(2026, 11, 20, 19, 30, 0, 0, time.UTC)) {
		t.Fatalf("times %v %v", start, end)
	}
	if s := propText(t, ev, ical.PropSummary); s != "Dinner, with Ann; Bob" {
		t.Fatalf("summary %q", s)
	}
	if l := propText(t, ev, ical.PropLocation); l != "Cafe, Old Town, Main st 1" {
		t.Fatalf("location %q", l)
	}
	desc := propText(t, ev, ical.PropDescription)
	if !strings.HasPrefix(desc, "Bring wine\\cheese\n"+strings.TrimSpace(long)) || !strings.HasSuffix(desc, "/today?item="+it.ID) {
		t.Fatalf("description %q", desc)
	}
	if !strings.Contains(obj.body, `Dinner\, with Ann\; Bob`) || !strings.Contains(obj.body, `wine\\cheese\n`) {
		t.Fatalf("escaping:\n%s", obj.body)
	}
	if seq := ev.Props.Get(ical.PropSequence).Value; seq != "0" {
		t.Fatalf("sequence %q", seq)
	}
	if len(ev.Children) != 1 || ev.Children[0].Name != ical.CompAlarm || ev.Children[0].Props.Get(ical.PropTrigger).Value != "-PT15M" {
		t.Fatalf("alarm %+v", ev.Children)
	}
	got := getCalItem(t, e.Admin, it.ID)
	if c := got.Calendar; c == nil || c.State != "synced" || c.LastSyncedAt == nil || c.Error != "" {
		t.Fatalf("after sync %+v", got.Calendar)
	}

	// An edit to the title updates with If-Match and SEQUENCE 1.
	e.Admin.MustDo(http.MethodPatch, "/items/"+it.ID, map[string]any{"title": "Dinner moved"}, 200, nil, "If-Match", "*")
	if c := getCalItem(t, e.Admin, it.ID).Calendar; c.State != "pending" {
		t.Fatalf("after edit %+v", c)
	}
	n = len(dav.requests())
	syncCalendar(t, e)
	if got := requestsSince(dav, n); len(got) != 1 || got[0] != "PUT "+path+" If-Match:"+obj.etag {
		t.Fatalf("update requests %v", got)
	}
	obj, _ = dav.object(path)
	if ev = parseEvent(t, obj.body); ev.Props.Get(ical.PropSequence).Value != "1" || propText(t, ev, ical.PropSummary) != "Dinner moved" {
		t.Fatalf("updated event:\n%s", obj.body)
	}

	// Edits the event does not show queue nothing.
	e.Admin.MustDo(http.MethodPatch, "/items/"+it.ID, map[string]any{"tags": []string{"social"}}, 200, nil, "If-Match", "*")
	n = len(dav.requests())
	syncCalendar(t, e)
	if got := requestsSince(dav, n); len(got) != 0 || getCalItem(t, e.Admin, it.ID).Calendar.State != "synced" {
		t.Fatalf("tag edit wrote %v", got)
	}

	// 412: the event changed in the calendar; the ETag is read again and
	// the write retried once.
	dav.touch(path)
	changed, _ := dav.object(path)
	e.Admin.MustDo(http.MethodPatch, "/items/"+it.ID, map[string]any{"title": "Dinner at 7"}, 200, nil, "If-Match", "*")
	n = len(dav.requests())
	syncCalendar(t, e)
	if got := requestsSince(dav, n); len(got) != 3 || got[0] != "PUT "+path+" If-Match:"+obj.etag || got[1] != "PROPFIND "+path ||
		got[2] != "PUT "+path+" If-Match:"+changed.etag {
		t.Fatalf("412 recovery %v", got)
	}
	obj, _ = dav.object(path)
	if ev = parseEvent(t, obj.body); ev.Props.Get(ical.PropSequence).Value != "2" {
		t.Fatalf("sequence after 412: %s", obj.body)
	}

	// A transient failure backs off and retries.
	dav.failNext(http.MethodPut, http.StatusServiceUnavailable)
	e.Admin.MustDo(http.MethodPatch, "/items/"+it.ID, map[string]any{"all_day": true}, 200, nil, "If-Match", "*")
	syncCalendar(t, e)
	if c := getCalItem(t, e.Admin, it.ID).Calendar; c.State != "pending" || !strings.Contains(c.Error, "503") {
		t.Fatalf("after 503 %+v", c)
	}
	n = len(dav.requests())
	syncCalendar(t, e) // not due yet
	if got := requestsSince(dav, n); len(got) != 0 {
		t.Fatalf("retried early %v", got)
	}
	e.Clock.Advance(31 * time.Second)
	syncCalendar(t, e)
	obj, _ = dav.object(path)
	ev = parseEvent(t, obj.body)
	if p := ev.Props.Get(ical.PropDateTimeStart); p.ValueType() != ical.ValueDate || p.Value != "20261120" ||
		ev.Props.Get(ical.PropDateTimeEnd).Value != "20261121" {
		t.Fatalf("all-day event:\n%s", obj.body)
	}
	if c := getCalItem(t, e.Admin, it.ID).Calendar; c.State != "synced" || c.Error != "" {
		t.Fatalf("after retry %+v", c)
	}

	// Completing marks the title.
	e.Admin.MustDo(http.MethodPost, "/items/"+it.ID+"/complete", nil, 200, nil)
	syncCalendar(t, e)
	obj, _ = dav.object(path)
	if s := propText(t, parseEvent(t, obj.body), ical.PropSummary); s != "✓ Dinner at 7" {
		t.Fatalf("completed summary %q", s)
	}

	// The event was deleted in the calendar: an update recreates it (412 on
	// If-Match, then 404 on the ETag read; or a plain 404).
	for _, plain404 := range []bool{false, true} {
		dav.mu.Lock()
		dav.missing4 = plain404
		dav.mu.Unlock()
		dav.remove(path)
		e.Admin.MustDo(http.MethodPatch, "/items/"+it.ID, map[string]any{"title": "Dinner again " + map[bool]string{true: "b", false: "a"}[plain404]}, 200, nil,
			"If-Match", "*")
		n = len(dav.requests())
		syncCalendar(t, e)
		reqs := requestsSince(dav, n)
		if last := reqs[len(reqs)-1]; last != "PUT "+path+" If-None-Match:*" {
			t.Fatalf("recreate (404=%v) %v", plain404, reqs)
		}
		if _, ok := dav.object(path); !ok || getCalItem(t, e.Admin, it.ID).Calendar.State != "synced" {
			t.Fatalf("not recreated (404=%v)", plain404)
		}
	}

	// Losing its times moves the link to error and leaves the event alone.
	e.Admin.MustDo(http.MethodPatch, "/items/"+it.ID, map[string]any{"start_at": nil, "end_at": nil}, 200, nil, "If-Match", "*")
	n = len(dav.requests())
	syncCalendar(t, e)
	c := getCalItem(t, e.Admin, it.ID).Calendar
	if c.State != "error" || !strings.Contains(c.Error, "no start or due time") || len(requestsSince(dav, n)) != 0 {
		t.Fatalf("lost times %+v %v", c, requestsSince(dav, n))
	}
	if _, ok := dav.object(path); !ok {
		t.Fatal("event deleted when the item lost its times")
	}
	e.Admin.MustDo(http.MethodPatch, "/items/"+it.ID, map[string]any{"due_at": "2026-11-21T10:00:00Z", "all_day": false}, 200, nil, "If-Match", "*")
	syncCalendar(t, e)
	if c := getCalItem(t, e.Admin, it.ID).Calendar; c.State != "synced" {
		t.Fatalf("times back %+v", c)
	}

	// Unpromote deletes the event.
	var un calItemT
	e.Admin.MustDo(http.MethodDelete, "/items/"+it.ID+"/calendar", nil, 200, &un)
	if un.Calendar == nil || un.Calendar.State != "deleting" {
		t.Fatalf("unpromoted %+v", un.Calendar)
	}
	n = len(dav.requests())
	syncCalendar(t, e)
	if got := requestsSince(dav, n); len(got) != 1 || got[0] != "DELETE "+path {
		t.Fatalf("delete requests %v", got)
	}
	if _, ok := dav.object(path); ok || getCalItem(t, e.Admin, it.ID).Calendar != nil {
		t.Fatal("event or link left after unpromote")
	}
	if r := e.Admin.Do(http.MethodDelete, "/items/"+it.ID+"/calendar", nil); r.Status != 404 {
		t.Fatalf("unpromote again: %d", r.Status)
	}

	// Deleting a promoted item deletes its event, into the Work calendar this time.
	other := createItem(t, e.Admin, map[string]any{"title": "Dentist", "due_at": "2026-11-25T08:00:00Z"})
	e.Admin.MustDo(http.MethodPost, "/items/"+other.ID+"/calendar", map[string]any{"account_id": acct.ID, "calendar_id": "/dav/calendars/ann/work/"}, 200, nil)
	if r := e.Admin.Do(http.MethodPost, "/items/"+other.ID+"/calendar", map[string]any{"calendar_id": "/dav/calendars/ann/personal/"}); r.Status != 409 {
		t.Fatalf("promote to a second calendar: %d", r.Status)
	}
	if r := e.Admin.Do(http.MethodPost, "/items/"+other.ID+"/calendar", map[string]any{"calendar_id": "/dav/calendars/ann/tasks/"}); r.Status != 422 {
		t.Fatalf("promote to a task list: %d", r.Status)
	}
	syncCalendar(t, e)
	workPath := "/dav/calendars/ann/work/orbit-" + other.ID + ".ics"
	if obj, ok := dav.object(workPath); !ok || !strings.Contains(obj.body, "DTEND:20261125T090000Z") {
		t.Fatalf("work event %v %q", ok, obj.body)
	}
	e.Admin.MustDo(http.MethodDelete, "/items/"+other.ID, nil, 204, nil)
	syncCalendar(t, e)
	if _, ok := dav.object(workPath); ok {
		t.Fatal("event of a deleted item kept")
	}
	var links int
	_ = e.App.DB.R.QueryRow(`SELECT count(*) FROM calendar_links`).Scan(&links)
	if links != 0 {
		t.Fatalf("%d links left", links)
	}

	// 401: the account needs reauthentication and nothing is retried until
	// its password is updated.
	third := createItem(t, e.Admin, map[string]any{"title": "Gym", "start_at": "2026-11-22T06:00:00Z"})
	e.Admin.MustDo(http.MethodPost, "/items/"+third.ID+"/calendar", nil, 200, nil)
	dav.setPassword("rotated-pass-5e6f7a8b")
	n = len(dav.requests())
	syncCalendar(t, e)
	var a2 calAccountT
	e.Admin.MustDo(http.MethodGet, "/calendar/accounts/"+acct.ID, nil, 200, &a2)
	if a2.Status != "needs_reauth" || !strings.Contains(a2.LastError, "401") || len(requestsSince(dav, n)) != 1 {
		t.Fatalf("after 401 %+v %v", a2, requestsSince(dav, n))
	}
	if c := getCalItem(t, e.Admin, third.ID).Calendar; c.State != "pending" {
		t.Fatalf("link after 401 %+v", c)
	}
	e.Clock.Advance(10 * time.Minute) // past any backoff, within the session idle timeout
	n = len(dav.requests())
	syncCalendar(t, e)
	if got := requestsSince(dav, n); len(got) != 0 {
		t.Fatalf("retried with refused credentials %v", got)
	}
	fourth := createItem(t, e.Admin, map[string]any{"title": "Haircut", "due_at": "2026-11-23T09:00:00Z"})
	if r := e.Admin.Do(http.MethodPost, "/items/"+fourth.ID+"/calendar", nil); r.Status != 409 || !strings.Contains(r.Message, "reconnect") {
		t.Fatalf("promote into a refused account: %d %s", r.Status, r.Body)
	}
	a2 = calAccountT{}
	e.Admin.MustDo(http.MethodPatch, "/calendar/accounts/"+acct.ID, map[string]any{"password": "rotated-pass-5e6f7a8b"}, 200, &a2, "If-Match", "*")
	if a2.Status != "active" || a2.LastError != "" {
		t.Fatalf("after new password %+v", a2)
	}
	syncCalendar(t, e)
	if _, ok := dav.object(davObjectPath(third.ID)); !ok {
		t.Fatal("not written after the account was fixed")
	}

	// Integrations status lists the account; secrets are nowhere.
	var st struct {
		Calendar struct {
			CalDAV   struct{ Configured bool } `json:"caldav"`
			Google   struct{ Configured bool } `json:"google"`
			Accounts []struct{ ID, Status string }
		} `json:"calendar"`
	}
	e.Admin.MustDo(http.MethodGet, "/integrations/status", nil, 200, &st)
	if !st.Calendar.CalDAV.Configured || st.Calendar.Google.Configured || len(st.Calendar.Accounts) != 1 || st.Calendar.Accounts[0].Status != "active" {
		t.Fatalf("integrations %+v", st.Calendar)
	}
	assertNoCalendarSecrets(t, e, logs, []string{davPass, "rotated-pass-5e6f7a8b"}, "/calendar/accounts", "/calendar/accounts/"+acct.ID,
		"/items/"+third.ID)

	// Accounts are private to their user.
	bob := e.NewMember("bob")
	if r := bob.Do(http.MethodGet, "/calendar/accounts/"+acct.ID, nil); r.Status != 404 {
		t.Fatalf("bob reads the account: %d", r.Status)
	}
	bobItem := createItem(t, bob, map[string]any{"title": "Bob's", "due_at": "2026-11-25T08:00:00Z"})
	if r := bob.Do(http.MethodPost, "/items/"+bobItem.ID+"/calendar", map[string]any{"account_id": acct.ID}); r.Status != 404 {
		t.Fatalf("bob promotes into the admin's account: %d", r.Status)
	}
	if r := bob.Do(http.MethodPost, "/items/"+bobItem.ID+"/calendar", nil); r.Status != 409 {
		t.Fatalf("bob without accounts: %d", r.Status)
	}

	// Disconnecting removes the links; events stay.
	e.Admin.MustDo(http.MethodDelete, "/calendar/accounts/"+acct.ID, nil, 204, nil)
	if getCalItem(t, e.Admin, third.ID).Calendar != nil {
		t.Fatal("link kept after the account was deleted")
	}
	if _, ok := dav.object(davObjectPath(third.ID)); !ok {
		t.Fatal("disconnecting deleted an event")
	}
	acts := strings.Join(e.AuditActions(), ",")
	for _, a := range []string{"calendar.account.create", "calendar.account.update", "calendar.account.needs_reauth", "calendar.account.delete",
		"item.calendar.promote", "item.calendar.unpromote"} {
		if !strings.Contains(acts, a+":") {
			t.Errorf("no %s audit entry", a)
		}
	}
}

// assertNoCalendarSecrets checks that no secret appears in any table's text
// columns (audit included), in the logs or in the given responses.
func assertNoCalendarSecrets(t *testing.T, e *apptest.Env, logs *lockedBuffer, secrets []string, paths ...string) {
	t.Helper()
	for _, name := range tableNames(t, e) {
		for col, v := range tableText(e, name) {
			for _, sec := range secrets {
				if strings.Contains(v, sec) {
					t.Errorf("secret stored in plain text in %s.%s", name, col)
				}
			}
		}
	}
	paths = append(paths, "/integrations/status", "/audit?limit=500", "/items")
	for _, p := range paths {
		r := e.Admin.Do(http.MethodGet, p, nil)
		for _, sec := range secrets {
			if bytes.Contains(r.Body, []byte(sec)) {
				t.Errorf("secret in GET %s", p)
			}
		}
	}
	for _, sec := range secrets {
		if strings.Contains(logs.String(), sec) {
			t.Error("secret in the logs")
		}
	}
}

func TestCalDAVPrivateServersNeedAllowedCIDRs(t *testing.T) {
	dav := newFakeCalDAV(t)
	// Default policy: public destinations only.
	e := start(t)
	if r := e.Admin.Do(http.MethodPost, "/calendar/accounts", map[string]any{"server_url": dav.URL, "username": davUser, "password": davPass}); r.Status != 422 ||
		!strings.Contains(r.Message, "calendar.allowed_cidrs") {
		t.Fatalf("loopback server accepted: %d %s", r.Status, r.Body)
	}
	if len(dav.requests()) != 0 {
		t.Fatal("a refused server was contacted")
	}
	// Listed private ranges are reachable; metadata addresses never are.
	e2 := start(t, apptest.WithConfig(func(c *config.Config) { c.Calendar.AllowedCIDRs = []string{"127.0.0.0/8", "169.254.0.0/16"} }))
	createDAVAccount(t, e2.Admin, dav)
	if r := e2.Admin.Do(http.MethodPost, "/calendar/accounts", map[string]any{"server_url": "http://169.254.169.254/", "username": "x",
		"password": "y"}); r.Status != 422 {
		t.Fatalf("metadata server accepted: %d %s", r.Status, r.Body)
	}
}

func googleEnv(t *testing.T, g *fakeGoogle) (*apptest.Env, *lockedBuffer) {
	return calendarEnv(t, func(c *config.Config) {
		c.Calendar.Google = config.CalendarGoogle{ClientID: gClientID, ClientSecret: gClientSecret, AuthURL: g.URL + "/o/oauth2/v2/auth",
			TokenURL: g.URL + "/token", RevokeURL: g.URL + "/revoke", APIBaseURL: g.URL + "/calendar/v3"}
	})
}

// connectGoogle runs the browser flow and returns the callback's redirect.
func connectGoogle(t *testing.T, c *apptest.Client, g *fakeGoogle) (code, state string) {
	t.Helper()
	r := c.Do(http.MethodGet, "/calendar/google/connect", nil)
	if r.Status != http.StatusFound {
		t.Fatalf("connect: %d %s", r.Status, r.Body)
	}
	return g.approve(t, r.Header.Get("Location"))
}

func callback(t *testing.T, c *apptest.Client, q url.Values) string {
	t.Helper()
	r := c.Do(http.MethodGet, "/calendar/google/callback?"+q.Encode(), nil)
	if r.Status != http.StatusFound {
		t.Fatalf("callback: %d %s", r.Status, r.Body)
	}
	return r.Header.Get("Location")
}

func TestGoogleConnectPromoteAndDisconnect(t *testing.T) {
	// Without a client id and secret, Google is not configured.
	plain := start(t)
	if r := plain.Admin.Do(http.MethodGet, "/calendar/google/connect", nil); r.Status != 409 || !strings.Contains(r.Message, "calendar.google.client_id") {
		t.Fatalf("unconfigured connect: %d %s", r.Status, r.Body)
	}

	g := newFakeGoogle(t)
	e, logs := googleEnv(t, g)
	var st struct {
		Calendar struct {
			Google struct{ Configured bool } `json:"google"`
		} `json:"calendar"`
	}
	e.Admin.MustDo(http.MethodGet, "/integrations/status", nil, 200, &st)
	if !st.Calendar.Google.Configured {
		t.Fatal("google not configured")
	}
	// API tokens cannot start the flow.
	tok := e.CreateToken("assistant", false, auth.PermItemsRead, auth.PermItemsWrite, auth.PermSettingsRead)
	if r := e.WithToken(tok).Do(http.MethodGet, "/calendar/google/connect", nil); r.Status != 403 {
		t.Fatalf("token connect: %d", r.Status)
	}

	// A forged state is refused without a token exchange.
	code, _ := connectGoogle(t, e.Admin, g)
	if loc := callback(t, e.Admin, url.Values{"state": {"forged"}, "code": {code}}); loc != "/settings/calendar?error=state" {
		t.Fatalf("forged state: %s", loc)
	}
	// The state belongs to the session that started the flow.
	bob := e.NewMember("bob")
	code, state := connectGoogle(t, e.Admin, g)
	if loc := callback(t, bob, url.Values{"state": {state}, "code": {code}}); loc != "/settings/calendar?error=state" {
		t.Fatalf("other session: %s", loc)
	}
	if grants, _, _, _ := g.snapshot(); len(grants) != 0 {
		t.Fatalf("token requests for refused callbacks: %v", grants)
	}
	// Denied consent.
	_, state = connectGoogle(t, e.Admin, g)
	if loc := callback(t, e.Admin, url.Values{"state": {state}, "error": {"access_denied"}}); loc != "/settings/calendar?error=denied" {
		t.Fatalf("denied: %s", loc)
	}

	// The real flow: PKCE verified by the token endpoint.
	code, state = connectGoogle(t, e.Admin, g)
	loc := callback(t, e.Admin, url.Values{"state": {state}, "code": {code}})
	if !strings.HasPrefix(loc, "/settings/calendar?connected=cal_") {
		t.Fatalf("connected: %s", loc)
	}
	id := strings.TrimPrefix(loc, "/settings/calendar?connected=")
	// A replayed state is refused.
	if loc := callback(t, e.Admin, url.Values{"state": {state}, "code": {code}}); loc != "/settings/calendar?error=state" {
		t.Fatalf("replayed state: %s", loc)
	}
	var acct calAccountT
	e.Admin.MustDo(http.MethodGet, "/calendar/accounts/"+id, nil, 200, &acct)
	if acct.Provider != "google" || acct.Username != "ann@example.com" || acct.DefaultCalendarID != "ann@example.com" || len(acct.Calendars) != 2 ||
		acct.Status != "active" {
		t.Fatalf("google account %+v", acct)
	}

	it := createItem(t, e.Admin, map[string]any{"title": "Flight to Riga", "body_md": "Gate B", "start_at": "2026-11-28T06:40:00Z",
		"reminders": []map[string]any{{"offset": "-2h", "anchor": "start_at"}}})
	e.Admin.MustDo(http.MethodPost, "/items/"+it.ID+"/calendar", map[string]any{"account_id": id}, 200, nil)
	syncCalendar(t, e)
	evID := "orbit" + hex.EncodeToString([]byte(it.ID))
	ev, ok := g.event("ann@example.com", evID)
	if !ok || ev.Summary != "Flight to Riga" || !strings.HasPrefix(ev.Description, "Gate B\n\nOpen in Orbit: ") || ev.Start.DateTime != "2026-11-28T06:40:00Z" ||
		ev.End.DateTime != "2026-11-28T07:40:00Z" || ev.Start.TimeZone != "Europe/Vilnius" || ev.Reminders.UseDefault ||
		len(ev.Reminders.Overrides) != 1 || ev.Reminders.Overrides[0].Minutes != 120 {
		t.Fatalf("google event %+v (ok %v)", ev, ok)
	}
	c := getCalItem(t, e.Admin, it.ID).Calendar
	if c == nil || c.State != "synced" || c.Provider != "google" || !strings.HasPrefix(c.HTMLURL, "https://calendar.google.com/") {
		t.Fatalf("item calendar %+v", c)
	}

	// The access token expired: it is refreshed and the update sent with If-Match.
	g.expireAccessTokens()
	e.Admin.MustDo(http.MethodPatch, "/items/"+it.ID, map[string]any{"title": "Flight to Riga (moved)"}, 200, nil, "If-Match", "*")
	syncCalendar(t, e)
	grants, _, _, apiReqs := g.snapshot()
	if grants[len(grants)-1] != "refresh_token" {
		t.Fatalf("no refresh: %v", grants)
	}
	if last := apiReqs[len(apiReqs)-1]; last != "PUT /calendar/v3/calendars/ann@example.com/events/"+evID+" "+ev.ETag {
		t.Fatalf("update request %q", last)
	}
	if ev, _ = g.event("ann@example.com", evID); ev.Summary != "Flight to Riga (moved)" {
		t.Fatalf("not updated %+v", ev)
	}

	// Unpromote deletes; promoting again recreates under the same id.
	e.Admin.MustDo(http.MethodDelete, "/items/"+it.ID+"/calendar", nil, 200, nil)
	syncCalendar(t, e)
	if _, ok := g.event("ann@example.com", evID); ok {
		t.Fatal("event kept after unpromote")
	}
	e.Admin.MustDo(http.MethodPost, "/items/"+it.ID+"/calendar", map[string]any{"calendar_id": "family#x@group.calendar.google.com"}, 200, nil)
	syncCalendar(t, e)
	if _, ok := g.event("family#x@group.calendar.google.com", evID); !ok {
		t.Fatal("not created in the family calendar")
	}
	if c := getCalItem(t, e.Admin, it.ID).Calendar; c.CalendarName != "Family" || c.State != "synced" {
		t.Fatalf("family %+v", c)
	}

	// Disconnecting revokes the refresh token at Google.
	e.Admin.MustDo(http.MethodDelete, "/calendar/accounts/"+id, nil, 204, nil)
	_, revoked, issued, _ := g.snapshot()
	if len(revoked) != 1 || !strings.HasPrefix(revoked[0], "1//refresh") {
		t.Fatalf("revoked %v", revoked)
	}
	assertNoCalendarSecrets(t, e, logs, append(issued, gClientSecret), "/calendar/accounts")
}

func TestGoogleRefusedRefreshNeedsReauth(t *testing.T) {
	g := newFakeGoogle(t)
	e, _ := googleEnv(t, g)
	code, state := connectGoogle(t, e.Admin, g)
	id := strings.TrimPrefix(callback(t, e.Admin, url.Values{"state": {state}, "code": {code}}), "/settings/calendar?connected=")
	it := createItem(t, e.Admin, map[string]any{"title": "Call mum", "due_at": "2026-11-16T18:00:00Z"})
	e.Admin.MustDo(http.MethodPost, "/items/"+it.ID+"/calendar", nil, 200, nil)
	// The user revoked Orbit's access at Google.
	g.mu.Lock()
	g.refresh = map[string]bool{}
	g.mu.Unlock()
	g.expireAccessTokens()
	syncCalendar(t, e)
	var acct calAccountT
	e.Admin.MustDo(http.MethodGet, "/calendar/accounts/"+id, nil, 200, &acct)
	if acct.Status != "needs_reauth" || !strings.Contains(acct.LastError, "reconnect") {
		t.Fatalf("after refused refresh %+v", acct)
	}
	// Reconnecting the account makes it active and writes the event.
	r := e.Admin.Do(http.MethodGet, "/calendar/google/connect?account_id="+id, nil)
	code, state = g.approve(t, r.Header.Get("Location"))
	if loc := callback(t, e.Admin, url.Values{"state": {state}, "code": {code}}); loc != "/settings/calendar?connected="+id {
		t.Fatalf("reconnect: %s", loc)
	}
	syncCalendar(t, e)
	if _, ok := g.event("ann@example.com", "orbit"+hex.EncodeToString([]byte(it.ID))); !ok {
		t.Fatal("not written after reconnecting")
	}
}

func TestMCPPromotesItems(t *testing.T) {
	e, _ := calendarEnv(t, nil)
	dav := newFakeCalDAV(t)
	createDAVAccount(t, e.Admin, dav)
	cs := mcpSession(t, e, e.CreateToken("assistant", false, auth.PermItemsRead, auth.PermItemsWrite, auth.PermSettingsRead))
	var accounts struct {
		Items []calAccountT `json:"items"`
	}
	callTool(t, cs, "list_calendar_accounts", map[string]any{}, &accounts)
	if len(accounts.Items) != 1 {
		t.Fatalf("accounts %+v", accounts)
	}
	it := createItem(t, e.Admin, map[string]any{"title": "Board meeting", "start_at": "2026-11-18T12:00:00Z", "end_at": "2026-11-18T13:00:00Z"})
	var got calItemT
	callTool(t, cs, "promote_item", map[string]any{"id": it.ID, "body": map[string]any{}}, &got)
	if got.Calendar == nil || got.Calendar.State != "pending" {
		t.Fatalf("promote_item %+v", got.Calendar)
	}
	syncCalendar(t, e)
	if _, ok := dav.object(davObjectPath(it.ID)); !ok {
		t.Fatal("not written")
	}
	callTool(t, cs, "unpromote_item", map[string]any{"id": it.ID}, &got)
	if got.Calendar == nil || got.Calendar.State != "deleting" {
		t.Fatalf("unpromote_item %+v", got.Calendar)
	}
}
