package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/aurimasniekis/go-x/changefeed"
	"github.com/aurimasniekis/go-x/sse"
	"github.com/go-chi/chi/v5"

	"github.com/aurimasniekis/go-orbit/internal/api"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/changes"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// Watch serves GET /watch: a Server-Sent Events stream of changes the
// signed-in user may see.
type Watch struct {
	DB  *store.DB
	Hub *changes.Hub
	// Heartbeat is the interval of keep-alive comments (default 25 s).
	Heartbeat time.Duration
	// Poll is the interval at which a stream looks for changes written by
	// other processes and re-checks its session (default 2 s).
	Poll time.Duration
	// SessionCan reports whether a session is still valid and its user holds
	// the permission now. The stream ends once items.read is gone.
	SessionCan func(ctx context.Context, sessionID string, perm auth.Permission) (bool, error)
}

// MountBrowserRoutes adds the stream.
func (h *Watch) MountBrowserRoutes(r chi.Router) { r.Get("/watch", h.ServeHTTP) }

// ServeHTTP streams the change feed as go-x changefeed does
// (docs/contracts/core-api.md "Live changes"): ?live=1 starts at the newest
// change, ?after=N resumes after a sequence number. A request with neither
// comes from a web UI of 0.4 or older and gets the events that one knows.
func (h *Watch) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := auth.FromContext(r.Context())
	if p.Kind != auth.KindUser {
		if !p.Authenticated() {
			api.WriteError(w, r, api.Unauthorized())
		} else {
			api.WriteError(w, r, api.Forbidden("the change stream is for browser sessions; API clients poll list-items with sort=updated_at:desc"))
		}
		return
	}
	if _, ok := guard(w, r, auth.PermItemsRead); !ok {
		return
	}
	ctx, end := context.WithCancel(r.Context())
	defer end()
	r = r.WithContext(ctx)
	if q := r.URL.Query(); q.Get("after") == "" && q.Get("live") != "1" {
		newest, err := changefeed.Latest(ctx, h.DB.R)
		if err != nil {
			api.WriteError(w, r, api.Internal())
			return
		}
		w, r = &stream04{ResponseWriter: w, newest: newest}, request04(r, newest)
	} else if n, err := strconv.ParseInt(q.Get("after"), 10, 64); q.Has("after") && (err != nil || n < 0) {
		api.WriteError(w, r, api.Invalid("after must be a sequence number", api.Field("after", "must be a non-negative integer")))
		return
	}

	rc := http.NewResponseController(w)
	// The stream outlives the server's read and write timeouts.
	_ = rc.SetWriteDeadline(time.Time{})
	_ = rc.SetReadDeadline(time.Time{})
	go func() {
		select {
		case <-h.Hub.Done():
			end()
		case <-ctx.Done():
		}
	}()

	viewer := changes.Viewer{UserID: p.UserID, Manage: func(ctx context.Context) (bool, error) {
		return h.SessionCan(ctx, p.SessionID, auth.PermAutomate)
	}}
	visible := func(ctx context.Context, c changefeed.Change) bool {
		if ctx.Err() != nil {
			return false
		}
		ok, err := viewer.Allowed(ctx, h.DB.R, c)
		if err != nil {
			// Skipping the change would lose it. The stream ends instead,
			// before anything newer is sent: the client resumes before it.
			end()
			return false
		}
		return ok
	}
	heartbeat, poll := h.Heartbeat, h.Poll
	if heartbeat <= 0 {
		heartbeat = 25 * time.Second
	}
	if poll <= 0 {
		poll = 2 * time.Second
	}
	session := func(*http.Request) sse.Guard {
		return sse.Guard{Every: poll, Check: func(ctx context.Context) error {
			ok, err := h.SessionCan(ctx, p.SessionID, auth.PermItemsRead)
			if err == nil && !ok {
				err = sse.ErrUnauthenticated
			}
			return err
		}}
	}
	changefeed.Handler(h.DB.R, h.Hub.Bus(), changefeed.WithFilter(visible), changefeed.WithGuard(session),
		changefeed.WithHeartbeat(heartbeat), changefeed.WithPollEvery(poll)).ServeHTTP(w, r)
}

// request04 translates the request of a 0.4 web UI: the position is in
// Last-Event-ID or ?last_event_id=, and without a usable one the stream starts
// at the newest change.
func request04(r *http.Request, newest int64) *http.Request {
	last := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	if last == "" {
		last = r.URL.Query().Get("last_event_id")
	}
	after, err := strconv.ParseInt(last, 10, 64)
	if err != nil || after < 0 {
		after = newest
	}
	r = r.Clone(r.Context())
	r.URL.RawQuery = url.Values{"after": {strconv.FormatInt(after, 10)}}.Encode()
	return r
}

// stream04 rewrites the stream for a web UI of 0.4 or older. Such a tab stays
// open across the upgrade and would ignore the new events, showing old data
// without a sign of it. It gets ready first, reset instead of gap, and changes
// with kind and a time as text. The change feed writes one frame at a time.
//
// Remove it, with request04, once tabs of 0.4 cannot be around any more.
type stream04 struct {
	http.ResponseWriter
	newest int64
	buf    []byte
}

func (s *stream04) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func (s *stream04) WriteHeader(status int) {
	s.ResponseWriter.WriteHeader(status)
	if status == http.StatusOK {
		_, _ = fmt.Fprintf(s.ResponseWriter, "retry: 3000\nevent: ready\ndata: {\"seq\":%d}\n\n", s.newest)
	}
}

func (s *stream04) Write(b []byte) (int, error) {
	s.buf = append(s.buf, b...)
	for {
		i := bytes.Index(s.buf, []byte("\n\n"))
		if i < 0 {
			return len(b), nil
		}
		frame := frame04(string(s.buf[:i]))
		s.buf = s.buf[i+2:]
		if frame == "" {
			continue
		}
		if _, err := s.ResponseWriter.Write([]byte(frame + "\n\n")); err != nil {
			return 0, err
		}
	}
}

// frame04 translates one frame; "" drops it.
func frame04(frame string) string {
	var event, data string
	for line := range strings.Lines(frame) {
		line = strings.TrimSuffix(line, "\n")
		if v, ok := strings.CutPrefix(line, "event: "); ok {
			event = v
		} else if v, ok := strings.CutPrefix(line, "data: "); ok {
			data = v
		}
	}
	switch event {
	case "":
		return frame // a comment
	case changefeed.EventGap:
		return "event: reset\ndata: {}"
	case changefeed.EventChange:
		var c changefeed.Change
		if json.Unmarshal([]byte(data), &c) != nil {
			return ""
		}
		b, _ := json.Marshal(struct {
			Seq    int64     `json:"seq"`
			Kind   string    `json:"kind"`
			ID     string    `json:"id"`
			Action string    `json:"action"`
			At     time.Time `json:"at"`
		}{c.Seq, c.Type, c.ID, c.Action, time.UnixMilli(c.At).UTC()})
		return fmt.Sprintf("id: %d\nevent: change\ndata: %s", c.Seq, b)
	}
	return "" // end: the connection closes, and the tab checks its session
}
