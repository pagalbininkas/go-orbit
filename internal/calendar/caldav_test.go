package calendar

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/aurimasniekis/go-orbit/internal/platform/netpolicy"
)

func TestCredentialsMayGo(t *testing.T) {
	for _, tc := range []struct {
		origin, to string
		want       bool
	}{
		{"https://dav.example.com", "https://dav.example.com/dav/", true},
		{"https://dav.example.com", "https://DAV.example.com:443/x", true},
		{"http://nas.local:5232", "http://nas.local:5232/user/", true},
		{"http://nas.local", "https://nas.local/dav/", true}, // upgrade
		{"https://dav.example.com", "http://dav.example.com/dav/", false},
		{"https://dav.example.com", "https://other.example.com/dav/", false},
		{"https://dav.example.com", "https://dav.example.com:8443/dav/", false},
		{"https://example.com", "https://dav.example.com/", false},
	} {
		o, _ := url.Parse(tc.origin)
		u, _ := url.Parse(tc.to)
		if got := credentialsMayGo(o, u); got != tc.want {
			t.Errorf("%s -> %s: %v, want %v", tc.origin, tc.to, got, tc.want)
		}
	}
}

func TestLocalServer(t *testing.T) {
	for host, want := range map[string]bool{
		"127.0.0.1": true, "192.168.1.20": true, "10.0.0.5": true, "::1": true, "localhost": true, "nas": true,
		"nas.local": true, "radicale.home.arpa": true, "dav.lan": true, "cal.internal": true,
		"8.8.8.8": false, "caldav.example.com": false, "example.local.example.com": false,
	} {
		if got := localServer(host); got != want {
			t.Errorf("%s: %v, want %v", host, got, want)
		}
	}
}

// davFake is a CalDAV server that answers discovery PROPFINDs; every
// request's Authorization header is recorded.
type davFake struct {
	*httptest.Server
	mu    sync.Mutex
	auths []string
	h     func(w http.ResponseWriter, r *http.Request)
}

func newDavFake(t *testing.T) *davFake {
	f := &davFake{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.auths = append(f.auths, r.Header.Get("Authorization"))
		f.mu.Unlock()
		if f.h != nil {
			f.h(w, r)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *davFake) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.auths...)
}

func multistatusWith(prop string) string {
	return `<?xml version="1.0"?><d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"><d:response><d:href>/</d:href>` +
		`<d:propstat><d:prop>` + prop + `</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`
}

// TestDiscoveryKeepsCredentialsOnOrigin (QRY-06): a redirect, a principal
// href or a home-set href on another server ends discovery, and that server
// never receives the password.
func TestDiscoveryKeepsCredentialsOnOrigin(t *testing.T) {
	policy := netpolicy.Policy{PrivateCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}, AllowHTTP: true}
	for _, tc := range []struct {
		name string
		h    func(other string) func(w http.ResponseWriter, r *http.Request)
		want string
	}{
		{"redirect", func(other string) func(w http.ResponseWriter, r *http.Request) {
			return func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, other+"/dav/", http.StatusMovedPermanently)
			}
		}, "redirected to"},
		{"principal", func(other string) func(w http.ResponseWriter, r *http.Request) {
			return func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = w.Write([]byte(multistatusWith(`<d:current-user-principal><d:href>` + other + `/principals/ann/</d:href></d:current-user-principal>`)))
			}
		}, "principal on"},
		{"home set", func(other string) func(w http.ResponseWriter, r *http.Request) {
			return func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusMultiStatus)
				if strings.Contains(r.URL.Path, "principals") {
					_, _ = w.Write([]byte(multistatusWith(`<c:calendar-home-set><d:href>` + other + `/calendars/ann/</d:href></c:calendar-home-set>`)))
					return
				}
				_, _ = w.Write([]byte(multistatusWith(`<d:current-user-principal><d:href>/principals/ann/</d:href></d:current-user-principal>`)))
			}
		}, "calendar home on"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin, other := newDavFake(t), newDavFake(t)
			origin.h = tc.h(other.URL)
			_, err := DiscoverCalDAV(context.Background(), &http.Client{}, policy, origin.URL+"/dav/", "ann", "app-password")
			if err == nil || !strings.Contains(safeMessage(err), tc.want) {
				t.Fatalf("discovery: %v", err)
			}
			if len(origin.requests()) == 0 || origin.requests()[0] == "" {
				t.Fatal("the origin was not asked with credentials")
			}
			if got := other.requests(); len(got) != 0 {
				t.Fatalf("the other server received %d requests", len(got))
			}
		})
	}
}
