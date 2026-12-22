package acceptance_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-orbit/internal/auth"
)

// MCP clients send their own Origin (Claude, ChatGPT, or Orbit's address behind
// a proxy that rewrites Host): a bearer token is enough, a cookie never is.
func TestMCPAcceptsAnyOriginWithAToken(t *testing.T) {
	e := start(t, oauthOn(nil))
	tokens := map[string]string{
		"API token":   e.CreateToken("agent", false, auth.PermItemsRead),
		"OAuth token": connectOAuth(t, e, auth.PermItemsRead).access,
	}
	headers := map[string][2]string{
		"claude.ai":         {"Origin", "https://claude.ai"},
		"chatgpt.com":       {"Origin", "https://chatgpt.com"},
		"other public host": {"Origin", "https://orbit.example.com"},
		"cross-site fetch":  {"Sec-Fetch-Site", "cross-site"},
	}
	const body = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	for name, h := range headers {
		for kind, token := range tokens {
			t.Run(name+"/"+kind, func(t *testing.T) {
				req, err := http.NewRequest(http.MethodPost, e.Server.URL+"/api/v1/mcp", strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Accept", "application/json, text/event-stream")
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set(h[0], h[1])
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Errorf("status %d", resp.StatusCode)
				}
			})
		}
	}
	t.Run("cookie only", func(t *testing.T) {
		r := e.Admin.Do(http.MethodPost, "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
		if r.Status != http.StatusUnauthorized {
			t.Errorf("status %d: %s", r.Status, r.Body)
		}
	})
}
