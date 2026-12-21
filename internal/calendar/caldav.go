package calendar

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/emersion/go-webdav/caldav"

	"github.com/aurimasniekis/go-orbit/internal/platform/netpolicy"
)

const caldavName = "the CalDAV server"

// maxDAVBody bounds PROPFIND responses read into memory.
const maxDAVBody = 4 << 20

// CalDAVAccount is what a CalDAV provider needs.
type CalDAVAccount struct {
	// HomeURL is the calendar home set (absolute URL).
	HomeURL  string
	Username string
	Password string
}

// CalDAV talks to one account on a CalDAV server. Every request carries HTTP
// basic authentication and goes through the network-policy client.
type CalDAV struct {
	acct   CalDAVAccount
	home   *url.URL
	client *http.Client
}

// NewCalDAV returns a provider for an account whose home set is known.
func NewCalDAV(acct CalDAVAccount, client *http.Client) (*CalDAV, error) {
	u, err := url.Parse(acct.HomeURL)
	if err != nil || u.Host == "" {
		return nil, &Error{Kind: KindPermanent, Msg: "the account's calendar home is not a valid URL; edit the account"}
	}
	return &CalDAV{acct: acct, home: u, client: noRedirect(client)}, nil
}

// noRedirect returns a copy of hc that does not follow redirects: net/http
// would replay PUT and PROPFIND as GET after a 301 or 302 and report the
// GET's status. Discovery follows PROPFIND redirects itself.
func noRedirect(hc *http.Client) *http.Client {
	c := *hc
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &c
}

// String never reveals the password.
func (c *CalDAV) String() string { return "caldav(" + c.home.Host + ")" }

// transportError hides transport errors, whose text contains URLs.
func transportError(ctx context.Context, err error) *Error {
	switch {
	case netpolicy.Refused(err):
		return &Error{Kind: KindBlocked, Msg: "the calendar server's address is not allowed (a private, local or cloud metadata address; " +
			"private ranges can be allowed with calendar.allowed_cidrs)"}
	case ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded):
		return &Error{Kind: KindTransient, Msg: "the calendar server did not answer in time"}
	}
	return &Error{Kind: KindTransient, Msg: "the calendar server could not be reached"}
}

// davResponse is a WebDAV answer with its body already read and closed.
type davResponse struct {
	StatusCode int
	Header     http.Header
}

// do sends a request with basic authentication and returns the response
// with its body read (up to maxDAVBody).
func (c *CalDAV) do(ctx context.Context, method string, target *url.URL, body []byte, hdr map[string]string) (davResponse, []byte, error) {
	return davRequest(ctx, c.client, method, target, body, hdr, c.acct.Username, c.acct.Password)
}

func davRequest(ctx context.Context, hc *http.Client, method string, target *url.URL, body []byte, hdr map[string]string, user, pass string) (davResponse, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, target.String(), bytes.NewReader(body))
	if err != nil {
		return davResponse{}, nil, &Error{Kind: KindPermanent, Msg: "the calendar URL is not valid"}
	}
	req.SetBasicAuth(user, pass)
	req.Header.Set("User-Agent", "Orbit (calendar promotion)")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := hc.Do(req) //nolint:gosec // destination checked by the network policy on every dial
	if err != nil {
		return davResponse{}, nil, transportError(ctx, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, maxDAVBody))
	return davResponse{StatusCode: resp.StatusCode, Header: resp.Header}, b, nil
}

func ok2xx(code int) bool { return code >= 200 && code <= 299 }

// eventURL is where an item's event lives: the stored href, or
// orbit-<item id>.ics in the calendar collection.
func (c *CalDAV) eventURL(ref Ref) *url.URL {
	p := ref.RemoteID
	if p == "" {
		p = strings.TrimRight(ref.CalendarID, "/") + "/orbit-" + ref.ItemID + ".ics"
	}
	return c.home.ResolveReference(&url.URL{Path: p})
}

// put writes body with a precondition and returns the status and new ETag.
func (c *CalDAV) put(ctx context.Context, u *url.URL, body []byte, cond, value string) (int, string, error) {
	hdr := map[string]string{"Content-Type": "text/calendar; charset=utf-8"}
	if cond != "" {
		hdr[cond] = value
	}
	resp, _, err := c.do(ctx, http.MethodPut, u, body, hdr)
	if err != nil {
		return 0, "", err
	}
	return resp.StatusCode, resp.Header.Get("ETag"), nil
}

// PutEvent creates the event with If-None-Match: * or updates it with
// If-Match: <stored ETag>. A 412 refetches the ETag once and retries; an
// update of a resource that is gone recreates it.
func (c *CalDAV) PutEvent(ctx context.Context, ref Ref, ev Event) (Remote, error) {
	u := c.eventURL(ref)
	body := ICS(ev)
	var st int
	var etag string
	var err error
	create := func() (int, string, error) { return c.put(ctx, u, body, "If-None-Match", "*") }
	if ref.RemoteID == "" {
		st, etag, err = create()
	} else if ref.ETag != "" {
		st, etag, err = c.put(ctx, u, body, "If-Match", ref.ETag)
	} else {
		st, etag, err = c.put(ctx, u, body, "", "")
	}
	if err != nil {
		return Remote{}, err
	}
	switch st {
	case http.StatusNotFound, http.StatusGone:
		st, etag, err = create()
	case http.StatusPreconditionFailed:
		// Changed (or created) by someone else since: read its ETag and
		// overwrite once; one-way sync means Orbit's version wins.
		cur, found, ferr := c.fetchETag(ctx, u)
		switch {
		case ferr != nil:
			return Remote{}, ferr
		case !found:
			st, etag, err = create()
		default:
			st, etag, err = c.put(ctx, u, body, "If-Match", cur)
		}
	}
	if err != nil {
		return Remote{}, err
	}
	if !ok2xx(st) {
		return Remote{}, c.statusError(st)
	}
	if etag == "" {
		// Some servers do not return the ETag of a stored object.
		if cur, found, ferr := c.fetchETag(ctx, u); ferr == nil && found {
			etag = cur
		}
	}
	return Remote{ID: u.Path, ETag: etag}, nil
}

// DeleteEvent deletes the event; 404 and 410 count as deleted.
func (c *CalDAV) DeleteEvent(ctx context.Context, ref Ref) error {
	resp, _, err := c.do(ctx, http.MethodDelete, c.eventURL(ref), nil, nil)
	if err != nil {
		return err
	}
	if ok2xx(resp.StatusCode) || resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return nil
	}
	return c.statusError(resp.StatusCode)
}

func (c *CalDAV) statusError(st int) *Error {
	e := statusError(caldavName, st, 0)
	if st == http.StatusForbidden {
		e.Msg = "the CalDAV server refused to change this calendar (HTTP 403); check that the calendar is writable"
	}
	return e
}

// multistatus is the subset of a WebDAV multistatus response Orbit reads.
type multistatus struct {
	Responses []struct {
		Href      string `xml:"DAV: href"`
		Propstats []struct {
			Status string `xml:"DAV: status"`
			Prop   struct {
				Principal *struct {
					Href string `xml:"DAV: href"`
				} `xml:"DAV: current-user-principal"`
				HomeSet *struct {
					Href []string `xml:"DAV: href"`
				} `xml:"urn:ietf:params:xml:ns:caldav calendar-home-set"`
				ETag string `xml:"DAV: getetag"`
			} `xml:"DAV: prop"`
		} `xml:"DAV: propstat"`
	} `xml:"DAV: response"`
}

const (
	propfindPrincipal = `<?xml version="1.0" encoding="utf-8"?><d:propfind xmlns:d="DAV:"><d:prop><d:current-user-principal/></d:prop></d:propfind>`
	propfindHomeSet   = `<?xml version="1.0" encoding="utf-8"?><d:propfind xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"><d:prop><c:calendar-home-set/></d:prop></d:propfind>`
	propfindETag      = `<?xml version="1.0" encoding="utf-8"?><d:propfind xmlns:d="DAV:"><d:prop><d:getetag/></d:prop></d:propfind>`
)

// defaultPort is u's port, or the scheme's default.
func defaultPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

// credentialsMayGo reports whether the password given for the server at
// origin may be sent to u: the same scheme, host and port, or an upgrade
// from http to https on the same host. A downgrade to http or another host
// (a redirect, a principal or home-set href) never gets it; the user enters
// that server's URL themselves if they trust it.
func credentialsMayGo(origin, u *url.URL) bool {
	if !strings.EqualFold(u.Hostname(), origin.Hostname()) {
		return false
	}
	switch {
	case strings.EqualFold(u.Scheme, origin.Scheme):
		return defaultPort(u) == defaultPort(origin)
	case strings.EqualFold(origin.Scheme, "http") && strings.EqualFold(u.Scheme, "https"):
		return true
	}
	return false
}

// offOrigin is the error for a URL the password may not follow.
func offOrigin(what string, u *url.URL) *Error {
	return &Error{Kind: KindPermanent, Msg: what + " " + u.Scheme + "://" + u.Host + "; Orbit sends the password only to the server you entered " +
		"(and never over plain http once https was used). Enter that address as the server URL if you trust it."}
}

// propfind sends a Depth: 0 PROPFIND, following redirects itself (net/http
// would turn PROPFIND into GET), each target checked by policy and kept on
// origin (credentialsMayGo).
func propfind(ctx context.Context, hc *http.Client, policy netpolicy.Policy, origin, target *url.URL, body, user, pass string) (*url.URL, int, *multistatus, error) {
	for range netpolicy.MaxRedirects + 1 {
		resp, b, err := davRequest(ctx, hc, "PROPFIND", target, []byte(body),
			map[string]string{"Depth": "0", "Content-Type": "application/xml; charset=utf-8"}, user, pass)
		if err != nil {
			return target, 0, nil, err
		}
		switch resp.StatusCode {
		case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
			if resp.Header.Get("Location") == "" {
				return target, resp.StatusCode, nil, nil
			}
			loc, perr := target.Parse(resp.Header.Get("Location"))
			if perr != nil {
				return target, resp.StatusCode, nil, &Error{Kind: KindPermanent, Status: resp.StatusCode, Msg: "the CalDAV server redirected to an invalid URL"}
			}
			if !credentialsMayGo(origin, loc) || !credentialsMayGo(target, loc) {
				return target, resp.StatusCode, nil, offOrigin("the CalDAV server redirected to", loc)
			}
			if err := policy.CheckURL(loc); err != nil {
				return target, 0, nil, transportError(ctx, err)
			}
			target = loc
			continue
		case http.StatusMultiStatus:
			var ms multistatus
			if err := xml.Unmarshal(b, &ms); err != nil {
				return target, resp.StatusCode, nil, &Error{Kind: KindPermanent, Status: resp.StatusCode, Msg: "the server's answer is not a valid WebDAV response; is this a CalDAV URL?"}
			}
			return target, resp.StatusCode, &ms, nil
		default:
			return target, resp.StatusCode, nil, nil
		}
	}
	return target, 0, nil, &Error{Kind: KindPermanent, Msg: "the CalDAV server redirected too many times"}
}

// fetchETag reads the current ETag of an object; found is false on 404/410.
func (c *CalDAV) fetchETag(ctx context.Context, u *url.URL) (etag string, found bool, err error) {
	resp, b, err := c.do(ctx, "PROPFIND", u, []byte(propfindETag), map[string]string{"Depth": "0", "Content-Type": "application/xml; charset=utf-8"})
	if err != nil {
		return "", false, err
	}
	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return "", false, nil
	case resp.StatusCode != http.StatusMultiStatus:
		return "", false, c.statusError(resp.StatusCode)
	}
	var ms multistatus
	if xml.Unmarshal(b, &ms) == nil {
		for _, r := range ms.Responses {
			for _, ps := range r.Propstats {
				if ps.Prop.ETag != "" {
					return ps.Prop.ETag, true, nil
				}
			}
		}
	}
	return "", true, nil
}

// statusClient adds basic authentication to go-webdav's requests and keeps
// the last HTTP status (go-webdav's error types are internal).
type statusClient struct {
	hc         *http.Client
	user, pass string
	mu         sync.Mutex
	last       int
}

func (s *statusClient) Do(req *http.Request) (*http.Response, error) {
	req.SetBasicAuth(s.user, s.pass)
	req.Header.Set("User-Agent", "Orbit (calendar promotion)")
	resp, err := s.hc.Do(req) //nolint:gosec // destination checked by the network policy on every dial
	if err == nil {
		s.mu.Lock()
		s.last = resp.StatusCode
		s.mu.Unlock()
	}
	return resp, err
}

func (s *statusClient) status() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

// ListCalendars lists the event calendars in the home set (calendars that
// only hold tasks are skipped).
func (c *CalDAV) ListCalendars(ctx context.Context) ([]Calendar, error) {
	return listCalDAV(ctx, c.client, c.home, c.acct.Username, c.acct.Password)
}

func listCalDAV(ctx context.Context, hc *http.Client, home *url.URL, user, pass string) ([]Calendar, error) {
	sc := &statusClient{hc: hc, user: user, pass: pass}
	origin := &url.URL{Scheme: home.Scheme, Host: home.Host, Path: "/"}
	cl, err := caldav.NewClient(sc, origin.String())
	if err != nil {
		return nil, &Error{Kind: KindPermanent, Msg: "the calendar home is not a valid URL"}
	}
	list, err := cl.FindCalendars(ctx, home.Path)
	if err != nil && len(list) == 0 {
		var e *Error
		if errors.As(err, &e) {
			return nil, e
		}
		if st := sc.status(); st != 0 && !ok2xx(st) && st != http.StatusMultiStatus {
			return nil, statusError(caldavName, st, 0)
		}
		var ue *url.Error
		if errors.As(err, &ue) {
			return nil, transportError(ctx, ue.Err)
		}
		return nil, &Error{Kind: KindPermanent, Msg: "the CalDAV server's calendar list could not be read"}
	}
	out := []Calendar{}
	for _, k := range list {
		if k.ReadOnly || len(k.SupportedComponentSet) > 0 && !slices.Contains(k.SupportedComponentSet, "VEVENT") {
			continue
		}
		name := k.Name
		if name == "" {
			name = path.Base(strings.TrimRight(k.Path, "/"))
		}
		out = append(out, Calendar{ID: k.Path, Name: name})
	}
	slices.SortFunc(out, func(a, b Calendar) int { return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)) })
	return out, nil
}

// Discovery is the result of finding an account's calendars.
type Discovery struct {
	HomeURL   string
	Calendars []Calendar
}

// DiscoverCalDAV finds the calendar home set and calendars of an account
// (RFC 6764): the URL itself, then /.well-known/caldav, then the server root
// are asked for the current user principal, whose calendar-home-set is then
// listed. A URL that already is the home set (or a calendar in it) works too.
func DiscoverCalDAV(ctx context.Context, hc *http.Client, policy netpolicy.Policy, rawURL, user, pass string) (*Discovery, error) {
	base, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || base.Host == "" {
		return nil, &Error{Kind: KindPermanent, Msg: "the server URL is not valid"}
	}
	hc = noRedirect(hc)
	var candidates []*url.URL
	if base.Path != "" && base.Path != "/" {
		candidates = append(candidates, base)
	}
	candidates = append(candidates, base.ResolveReference(&url.URL{Path: "/.well-known/caldav"}), base.ResolveReference(&url.URL{Path: "/"}))
	var lastErr error = &Error{Kind: KindPermanent, Msg: "no CalDAV service was found at this URL; check the server URL"}
	for _, cand := range candidates {
		at, st, ms, err := propfind(ctx, hc, policy, base, cand, propfindPrincipal, user, pass)
		if err != nil {
			if k := errorKind(err); k == KindBlocked || k == KindTransient && st == 0 {
				return nil, err
			}
			lastErr = err
			continue
		}
		if st == http.StatusUnauthorized {
			return nil, statusError(caldavName, st, 0)
		}
		if ms == nil {
			continue
		}
		principal := ""
		for _, r := range ms.Responses {
			for _, ps := range r.Propstats {
				if ps.Prop.Principal != nil && ps.Prop.Principal.Href != "" {
					principal = ps.Prop.Principal.Href
				}
			}
		}
		if principal == "" {
			continue
		}
		pu, err := at.Parse(principal)
		if err != nil {
			continue
		}
		if !credentialsMayGo(base, pu) || !credentialsMayGo(at, pu) {
			return nil, offOrigin("the CalDAV server named a principal on", pu)
		}
		if err := policy.CheckURL(pu); err != nil {
			return nil, transportError(ctx, err)
		}
		home, err := homeSet(ctx, hc, policy, base, pu, user, pass)
		if err != nil {
			return nil, err
		}
		cals, err := listCalDAV(ctx, hc, home, user, pass)
		if err != nil {
			return nil, err
		}
		return &Discovery{HomeURL: home.String(), Calendars: cals}, nil
	}
	return nil, lastErr
}

func homeSet(ctx context.Context, hc *http.Client, policy netpolicy.Policy, origin, principal *url.URL, user, pass string) (*url.URL, error) {
	at, st, ms, err := propfind(ctx, hc, policy, origin, principal, propfindHomeSet, user, pass)
	if err != nil {
		return nil, err
	}
	if ms == nil {
		return nil, statusError(caldavName, st, 0)
	}
	for _, r := range ms.Responses {
		for _, ps := range r.Propstats {
			if ps.Prop.HomeSet != nil && len(ps.Prop.HomeSet.Href) > 0 {
				u, err := at.Parse(strings.TrimSpace(ps.Prop.HomeSet.Href[0]))
				if err != nil {
					break
				}
				if !credentialsMayGo(origin, u) || !credentialsMayGo(at, u) {
					return nil, offOrigin("the CalDAV server put the calendar home on", u)
				}
				if err := policy.CheckURL(u); err != nil {
					return nil, transportError(ctx, err)
				}
				return u, nil
			}
		}
	}
	return nil, &Error{Kind: KindPermanent, Msg: "the CalDAV server did not name a calendar home for this user"}
}
