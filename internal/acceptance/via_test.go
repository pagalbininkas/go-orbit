package acceptance_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-x/mcpserver"

	"github.com/aurimasniekis/go-orbit/internal/apptest"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/config"
	"github.com/aurimasniekis/go-orbit/internal/mcp"
)

// TestStdioMCPRecordsTheChannel: the stdio bridge (mcp.Remote) marks its
// calls, so items it captures say source=mcp and the audit says via=mcp. The
// header is honoured for API tokens only.
func TestStdioMCPRecordsTheChannel(t *testing.T) {
	e := start(t)
	tok := e.CreateToken("agent", true)
	itemVia := func(id string) string {
		t.Helper()
		var via string
		if err := e.App.DB.R.QueryRow(`SELECT via FROM audit_log WHERE action = 'item.create' AND target_id = ?`, id).Scan(&via); err != nil {
			t.Fatal(err)
		}
		return via
	}

	remote := mcp.Remote(e.Server.URL, &http.Client{Transport: bearer{tok, http.DefaultTransport}, Timeout: 10 * time.Second})
	resp, err := remote.Do(context.Background(), mcpserver.Request{Method: http.MethodPost, Path: "/items",
		Header: http.Header{"Content-Type": {"application/json"}}, Body: []byte(`{"title":"From the stdio bridge"}`)})
	if err != nil || resp.Status != 201 {
		t.Fatalf("create through the bridge: %d %v %s", resp.Status, err, resp.Body)
	}
	var it item
	if err := json.Unmarshal(resp.Body, &it); err != nil {
		t.Fatal(err)
	}
	if it.Source != "mcp" || itemVia(it.ID) != "mcp" {
		t.Fatalf("bridge item source %q via %q", it.Source, itemVia(it.ID))
	}

	// The same token without the header is a plain API call.
	plain := e.WithToken(tok)
	var api item
	plain.MustDo(http.MethodPost, "/items", map[string]any{"title": "Plain API"}, 201, &api)
	if api.Source != "api" || itemVia(api.ID) == "mcp" {
		t.Fatalf("plain token item source %q via %q", api.Source, itemVia(api.ID))
	}

	// A browser session cannot claim the MCP channel.
	var web item
	e.Admin.MustDo(http.MethodPost, "/items", map[string]any{"title": "From the browser"}, 201, &web, auth.ViaHeader, "mcp")
	if web.Source != "user" || itemVia(web.ID) == "mcp" {
		t.Fatalf("browser item source %q via %q", web.Source, itemVia(web.ID))
	}
}

// TestWebhookAllowedCIDRs: webhooks.allowed_cidrs lets personas reach a
// listed private range (here loopback, without any test policy override),
// while metadata addresses stay blocked even when listed.
func TestWebhookAllowedCIDRs(t *testing.T) {
	e := start(t, apptest.WithConfig(func(c *config.Config) {
		c.Webhooks.AllowedCIDRs = []string{"127.0.0.0/8", "169.254.0.0/16"}
	}))
	rcv := newReceiver(t)
	createPersona(t, e.Admin, map[string]any{"handle": "lan-bot", "url": rcv.URL})
	createItem(t, e.Admin, map[string]any{"title": "Ping @lan-bot"})
	deliver(t, e)
	list := deliveries(t, e.Admin, nil)
	if len(list) != 1 || list[0].Status != "delivered" || len(rcv.received()) != 1 {
		t.Fatalf("deliveries %+v (received %d)", list, len(rcv.received()))
	}
	for _, u := range []string{"http://169.254.169.254/latest/meta-data", "http://10.0.0.5/hook"} {
		r := e.Admin.Do(http.MethodPost, "/people", map[string]any{"handle": "meta-bot", "url": u})
		if r.Status != 422 || !strings.Contains(r.Message, "url") {
			t.Fatalf("%s: %d %s", u, r.Status, r.Body)
		}
	}
}
