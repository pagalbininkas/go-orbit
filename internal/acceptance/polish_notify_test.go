package acceptance_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/app"
	"github.com/aurimasniekis/go-orbit/internal/apptest"
	"github.com/aurimasniekis/go-orbit/internal/changes"
	"github.com/aurimasniekis/go-orbit/internal/config"
	"github.com/aurimasniekis/go-orbit/internal/platform/netpolicy"
)

// feedKinds returns "kind:action" of every change row since seq, in order.
func feedKinds(t *testing.T, e *apptest.Env, after int64) []string {
	t.Helper()
	rows, err := e.App.DB.R.Query(`SELECT kind || ':' || action FROM changes WHERE seq > ? ORDER BY seq`, after)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func lastSeq(t *testing.T, e *apptest.Env) int64 {
	t.Helper()
	var n int64
	if err := e.App.DB.R.QueryRow(`SELECT coalesce(max(seq), 0) FROM changes`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestDeliveryListShapeAndRetryingFilter covers the delivery rows' item title
// and persona names, the pending/retrying split, url_redacted on people and
// the webhook_delivery change kind (managers only).
func TestDeliveryListShapeAndRetryingFilter(t *testing.T) {
	e, _ := webhookEnv(t)
	rcv := newReceiver(t)
	rcv.status.Store(500)
	createPersona(t, e.Admin, map[string]any{"handle": "flaky", "display_name": "Flaky Bot", "url": rcv.URL + "/hook/path"})
	seq := lastSeq(t, e)
	it := createItem(t, e.Admin, map[string]any{"title": "Ping the bot", "mentions": []string{"flaky"}})

	type row struct {
		ID           string  `json:"id"`
		Handle       string  `json:"handle"`
		PersonHandle string  `json:"person_handle"`
		DisplayName  string  `json:"display_name"`
		ItemTitle    *string `json:"item_title"`
		Status       string  `json:"status"`
		Attempts     int     `json:"attempts"`
	}
	list := func(status string) []row {
		t.Helper()
		var p struct{ Items []row }
		e.Admin.MustDo(http.MethodGet, "/webhook-deliveries?"+url.Values{"status": {status}}.Encode(), nil, 200, &p)
		return p.Items
	}
	all := list("")
	if len(all) != 1 || all[0].PersonHandle != "flaky" || all[0].Handle != "flaky" || all[0].DisplayName != "Flaky Bot" ||
		all[0].ItemTitle == nil || *all[0].ItemTitle != "Ping the bot" {
		t.Fatalf("delivery rows %+v", all)
	}
	if got := list("pending"); len(got) != 1 {
		t.Fatalf("never attempted is pending: %+v", got)
	}
	if got := list("retrying"); len(got) != 0 {
		t.Fatalf("retrying before an attempt: %+v", got)
	}
	if feed := feedKinds(t, e, seq); !slices.Contains(feed, "webhook_delivery:created") {
		t.Fatalf("feed %v", feed)
	}
	deliver(t, e)
	if got := list("pending"); len(got) != 0 {
		t.Fatalf("a failed delivery is not pending any more: %+v", got)
	}
	if got := list("retrying"); len(got) != 1 || got[0].Status != "pending" || got[0].Attempts != 1 {
		t.Fatalf("retrying %+v", got)
	}
	if r := e.Admin.Do(http.MethodGet, "/webhook-deliveries?status=bogus", nil); r.Status != 422 {
		t.Fatalf("unknown status: %d", r.Status)
	}

	// Only users with automations.manage receive webhook_delivery changes.
	bob := e.NewMember("bob")
	var bobID string
	if err := e.App.DB.R.QueryRow(`SELECT id FROM users WHERE username = 'bob'`).Scan(&bobID); err != nil {
		t.Fatal(err)
	}
	has := func(list []changes.Change) bool {
		return slices.ContainsFunc(list, func(c changes.Change) bool { return c.Kind == changes.KindWebhookDelivery })
	}
	member, _ := changes.Visible(context.Background(), e.App.DB.R, bobID, false, 0, 500)
	manager, _ := changes.Visible(context.Background(), e.App.DB.R, bobID, true, 0, 500)
	if has(member) || !has(manager) {
		t.Fatalf("webhook_delivery visibility: member %v, manager %v", has(member), has(manager))
	}

	// The item's title is null once the item is gone.
	e.Admin.MustDo(http.MethodDelete, "/items/"+it.ID, nil, 204, nil)
	if got := list(""); len(got) != 1 || got[0].ItemTitle != nil {
		t.Fatalf("deleted item title %+v", got)
	}

	// People say when the URL is shortened for the caller.
	type pw struct {
		Handle  string `json:"handle"`
		Webhook *struct {
			URL         string `json:"url"`
			URLRedacted bool   `json:"url_redacted"`
		} `json:"webhook"`
	}
	var mine, theirs pw
	e.Admin.MustDo(http.MethodGet, "/people/flaky", nil, 200, &mine)
	bob.MustDo(http.MethodGet, "/people/flaky", nil, 200, &theirs)
	if mine.Webhook == nil || mine.Webhook.URLRedacted || !strings.HasSuffix(mine.Webhook.URL, "/hook/path") {
		t.Fatalf("manager sees %+v", mine.Webhook)
	}
	if theirs.Webhook == nil || !theirs.Webhook.URLRedacted || strings.Contains(theirs.Webhook.URL, "/hook/path") {
		t.Fatalf("member sees %+v", theirs.Webhook)
	}
}

// TestNotificationPrefsPulseAndChangeKinds covers the pulse switch,
// notification_prefs and reminder change kinds and Telegram's link_count.
func TestNotificationPrefsPulseAndChangeKinds(t *testing.T) {
	e := start(t)
	c := e.Admin
	type prefs struct {
		Telegram bool  `json:"telegram"`
		WebPush  bool  `json:"web_push"`
		Pulse    bool  `json:"pulse"`
		Revision int64 `json:"revision"`
	}
	var p prefs
	c.MustDo(http.MethodGet, "/notifications/preferences", nil, 200, &p)
	if !p.Pulse || !p.Telegram || !p.WebPush || p.Revision != 0 {
		t.Fatalf("defaults %+v", p)
	}
	seq := lastSeq(t, e)
	c.MustDo(http.MethodPut, "/notifications/preferences", map[string]any{"telegram": true, "web_push": false, "pulse": false}, 200, &p)
	if p.Pulse || p.WebPush || !p.Telegram || p.Revision != 1 {
		t.Fatalf("after put %+v", p)
	}
	// Omitting pulse keeps it.
	c.MustDo(http.MethodPut, "/notifications/preferences", map[string]any{"telegram": false, "web_push": true}, 200, &p)
	if p.Pulse || !p.WebPush || p.Telegram {
		t.Fatalf("omitted pulse %+v", p)
	}
	if feed := feedKinds(t, e, seq); !slices.Equal(feed, []string{"notification_prefs:updated", "notification_prefs:updated"}) {
		t.Fatalf("prefs feed %v", feed)
	}

	// Reminder operations record reminder changes (and the item's).
	it := createItem(t, c, map[string]any{"title": "Dentist", "due_at": e.Clock.Now().Add(48 * time.Hour)})
	seq = lastSeq(t, e)
	var rem reminder
	c.MustDo(http.MethodPost, "/items/"+it.ID+"/reminders", map[string]any{"offset": "-1h"}, 201, &rem)
	c.MustDo(http.MethodDelete, "/reminders/"+rem.ID, nil, 204, nil)
	feed := feedKinds(t, e, seq)
	for _, want := range []string{"reminder:created", "item:updated", "reminder:deleted"} {
		if !slices.Contains(feed, want) {
			t.Fatalf("reminder feed %v lacks %s", feed, want)
		}
	}

	var st struct {
		Links     int    `json:"links"`
		LinkCount int    `json:"link_count"`
		LinksURL  string `json:"links_url"`
	}
	c.MustDo(http.MethodGet, "/telegram/status", nil, 200, &st)
	if st.Links != 0 || st.LinkCount != 0 || st.LinksURL != "/api/v1/telegram/links" {
		t.Fatalf("telegram status %+v", st)
	}
}

// TestTelegramCalendarButtonAndLinkRateLimit covers "Add to calendar" on
// reminder messages, its tap (as the linked user), the reminder → calendar
// re-sync, telegram_link changes and the per-chat link attempt limit.
func TestTelegramCalendarButtonAndLinkRateLimit(t *testing.T) {
	f := newFakeTelegram(t)
	dav := newFakeCalDAV(t)
	e := telegramEnv(t, f, "polling", apptest.WithOptions(func(o *app.Options) {
		o.FetchPolicy = netpolicy.Policy{PrivateCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}
		o.Log = slog.New(slog.DiscardHandler)
	}), apptest.WithConfig(func(c *config.Config) { c.Calendar.MaxAttempts = 3 }))
	c := e.Admin
	poll := func(updates ...map[string]any) {
		t.Helper()
		f.push(updates...)
		runJob(t, e, "telegram.poll")
	}
	var code struct {
		Code string `json:"code"`
	}
	c.MustDo(http.MethodPost, "/telegram/link-codes", nil, 201, &code)
	seq := lastSeq(t, e)
	poll(tgMessage(1, annChat, annUser, 1, map[string]any{"text": "/start " + code.Code}))
	onlyReply(t, f, annChat, "Linked to Orbit as admin.")
	f.take()
	if feed := feedKinds(t, e, seq); !slices.Contains(feed, "telegram_link:created") {
		t.Fatalf("link feed %v", feed)
	}

	// Without a calendar account a reminder has the three usual buttons.
	now := e.Clock.Now()
	first := createItem(t, c, map[string]any{"title": "Before calendar", "due_at": now.Add(time.Hour),
		"reminders": []map[string]any{{"offset": "-58m"}}})
	e.Clock.Advance(3 * time.Minute)
	runJob(t, e, "reminders.fire")
	if msgs := f.sent(); len(msgs) != 1 || len(msgs[0].Buttons) != 3 {
		t.Fatalf("reminder without calendar %+v", msgs)
	}
	_ = first

	createDAVAccount(t, c, dav)
	now = e.Clock.Now()
	timed := createItem(t, c, map[string]any{"title": "Vet visit", "due_at": now.Add(time.Hour),
		"reminders": []map[string]any{{"offset": "-58m"}}})
	untimed := createItem(t, c, map[string]any{"title": "Call mum", "reminders": []map[string]any{{"at": now.Add(2 * time.Minute)}}})
	e.Clock.Advance(3 * time.Minute)
	runJob(t, e, "reminders.fire")
	msgs := f.sent()
	if len(msgs) != 2 {
		t.Fatalf("messages %+v", msgs)
	}
	var calTap string
	for _, m := range msgs {
		switch {
		case strings.Contains(m.Text, "Vet visit"):
			calTap = m.Buttons["Add to calendar"]
			if calTap == "" || len(m.Buttons) != 4 {
				t.Fatalf("timed reminder buttons %+v", m.Buttons)
			}
		case strings.Contains(m.Text, "Call mum"):
			if _, ok := m.Buttons["Add to calendar"]; ok {
				t.Fatalf("an item without a time offers the calendar: %+v", m.Buttons)
			}
		}
	}
	_ = untimed

	// A tap from another chat is refused; the linked chat's tap promotes.
	poll(tgCallback(20, strangerChat, 9, 101, calTap))
	if a := f.answers(); len(a) != 1 || a[0] != "This chat is not linked to Orbit." {
		t.Fatalf("stranger tap %q", a)
	}
	poll(tgCallback(21, annChat, annUser, 102, calTap))
	if a := f.answers(); len(a) != 1 || a[0] != "Added to your calendar" {
		t.Fatalf("calendar tap %q", a)
	}
	f.take()
	syncCalendar(t, e)
	if it := getCalItem(t, c, timed.ID); it.Calendar == nil || it.Calendar.State != "synced" {
		t.Fatalf("promoted item %+v", it.Calendar)
	}

	// The first offset reminder is the event's alarm: changing it through the
	// reminder operations re-syncs the event; adding a later one does not.
	var rems struct{ Items []reminder }
	c.MustDo(http.MethodGet, "/items/"+timed.ID+"/reminders", nil, 200, &rems)
	var rem reminder
	c.MustDo(http.MethodPost, "/items/"+timed.ID+"/reminders", map[string]any{"offset": "-10m"}, 201, &rem)
	if it := getCalItem(t, c, timed.ID); it.Calendar == nil || it.Calendar.State != "synced" {
		t.Fatalf("a second reminder changed the alarm: %+v", it.Calendar)
	}
	c.MustDo(http.MethodPatch, "/reminders/"+rems.Items[0].ID, map[string]any{"offset": "-30m"}, 200, nil, "If-Match", "*")
	if it := getCalItem(t, c, timed.ID); it.Calendar == nil || it.Calendar.State != "pending" {
		t.Fatalf("an alarm change did not queue a calendar write: %+v", it.Calendar)
	}

	// Link attempts are limited per chat: 5, then a wait.
	for i := range 5 {
		poll(tgMessage(int64(100+i), strangerChat, 9, int64(10+i), map[string]any{"text": "/link WRONGCODE" + itoa64(int64(i))}))
		onlyReply(t, f, strangerChat, "not valid or has expired")
	}
	poll(tgMessage(110, strangerChat, 9, 30, map[string]any{"text": "/link WRONGCODE9"}))
	onlyReply(t, f, strangerChat, "Too many link attempts")
	// Another chat is not affected.
	poll(tgMessage(111, bobChat, bobUser, 31, map[string]any{"text": "/link WRONGCODE"}))
	onlyReply(t, f, bobChat, "not valid or has expired")
	e.Clock.Advance(3 * time.Minute)
	poll(tgMessage(112, strangerChat, 9, 32, map[string]any{"text": "/link WRONGCODE"}))
	onlyReply(t, f, strangerChat, "not valid or has expired")
}
