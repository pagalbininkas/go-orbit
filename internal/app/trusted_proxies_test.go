package app

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func TestWarnTrustAllProxies(t *testing.T) {
	for name, tc := range map[string]struct {
		proxies  []string
		warnings int
	}{
		"none":      {nil, 0},
		"one proxy": {[]string{"127.0.0.1/32", "10.0.0.0/8"}, 0},
		"any IPv4":  {[]string{"0.0.0.0/0"}, 1},
		"both":      {[]string{"0.0.0.0/0", "::/0"}, 2},
		"host bits": {[]string{"10.1.2.3/0"}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			a := &App{Log: slog.New(slog.NewTextHandler(&buf, nil))}
			a.Cfg.HTTP.TrustedProxies = tc.proxies
			a.warnTrustAllProxies()
			if got := strings.Count(buf.String(), "http.trusted_proxies_any"); got != tc.warnings {
				t.Errorf("%d warnings, want %d: %s", got, tc.warnings, buf.String())
			}
		})
	}
}
