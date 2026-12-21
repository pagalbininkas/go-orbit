package acceptance_test

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/app"
	"github.com/aurimasniekis/go-orbit/internal/apptest"
	"github.com/aurimasniekis/go-orbit/internal/audit"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/config"
	"github.com/aurimasniekis/go-orbit/internal/platform/netpolicy"
)

// ---------- reminders ----------

type reminder struct {
	ID           string     `json:"id"`
	ItemID       string     `json:"item_id"`
	At           *time.Time `json:"at"`
	Offset       string     `json:"offset"`
	Anchor       string     `json:"anchor"`
	Channels     []string   `json:"channels"`
	FireAt       *time.Time `json:"fire_at"`
	SnoozedUntil *time.Time `json:"snoozed_until"`
	FiredAt      *time.Time `json:"fired_at"`
	NextFireAt   *time.Time `json:"next_fire_at"`
	State        string     `json:"state"`
	Revision     int64      `json:"revision"`
}

type remItem struct {
	item
	Reminders []reminder `json:"reminders"`
}

type notification struct {
	ID         string   `json:"id"`
	Channel    string   `json:"channel"`
	TargetID   string   `json:"target_id"`
	Kind       string   `json:"kind"`
	Title      string   `json:"title"`
	Body       string   `json:"body"`
	ItemID     string   `json:"item_id"`
	ReminderID string   `json:"reminder_id"`
	Actions    []string `json:"actions"`
	Status     string   `json:"status"`
	Attempts   int      `json:"attempts"`
	LastError  string   `json:"last_error"`
}

func sysCtx(t *testing.T) context.Context {
	return audit.WithVia(auth.WithPrincipal(t.Context(), auth.System), "system")
}

func runJob(t *testing.T, e *apptest.Env, name string) {
	t.Helper()
	if err := e.App.RunJob(sysCtx(t), name); err != nil {
		t.Fatalf("job %s: %v", name, err)
	}
}

func countRows(t *testing.T, e *apptest.Env, q string, args ...any) int {
	t.Helper()
	var n int
	if err := e.App.DB.R.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func loopbackFetch() apptest.Option {
	return apptest.WithOptions(func(o *app.Options) {
		o.FetchPolicy = netpolicy.Policy{PrivateCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}
	})
}

// ---------- fake push service ----------

type pushRequest struct {
	Path   string
	Header http.Header
	Body   []byte
}

type fakePush struct {
	srv      *httptest.Server
	mu       sync.Mutex
	reqs     []pushRequest
	statuses []int // answered in order; 201 when empty
}

func newFakePush(t *testing.T) *fakePush {
	f := &fakePush{}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.reqs = append(f.reqs, pushRequest{Path: r.URL.Path, Header: r.Header.Clone(), Body: b})
		code := http.StatusCreated
		if len(f.statuses) > 0 {
			code, f.statuses = f.statuses[0], f.statuses[1:]
		}
		f.mu.Unlock()
		w.WriteHeader(code)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakePush) requests() []pushRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]pushRequest{}, f.reqs...)
}

func (f *fakePush) answer(codes ...int) {
	f.mu.Lock()
	f.statuses = append(f.statuses, codes...)
	f.mu.Unlock()
}

// browserKeys is a browser's push subscription key material.
type browserKeys struct {
	priv *ecdh.PrivateKey
	auth []byte
}

func newBrowserKeys(t *testing.T) browserKeys {
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	a := make([]byte, 16)
	_, _ = rand.Read(a)
	return browserKeys{priv: k, auth: a}
}

func (k browserKeys) subscription(endpoint, label string) map[string]any {
	return map[string]any{"endpoint": endpoint, "label": label, "keys": map[string]string{
		"p256dh": base64.RawURLEncoding.EncodeToString(k.priv.PublicKey().Bytes()),
		"auth":   base64.RawURLEncoding.EncodeToString(k.auth)}}
}

// decrypt opens an RFC 8291 aes128gcm push message.
func (k browserKeys) decrypt(t *testing.T, body []byte) map[string]any {
	t.Helper()
	if len(body) < 86 {
		t.Fatalf("push body too short: %d", len(body))
	}
	salt, idLen := body[:16], int(body[20])
	serverKey, ct := body[21:21+idLen], body[21+idLen:]
	pub, err := ecdh.P256().NewPublicKey(serverKey)
	if err != nil {
		t.Fatal(err)
	}
	shared, err := k.priv.ECDH(pub)
	if err != nil {
		t.Fatal(err)
	}
	info := append(append([]byte("WebPush: info\x00"), k.priv.PublicKey().Bytes()...), serverKey...)
	ikm, _ := hkdf.Key(sha256.New, shared, k.auth, string(info), 32)
	cek, _ := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	nonce, _ := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12)
	block, _ := aes.NewCipher(cek)
	g, _ := cipher.NewGCM(block)
	plain, err := g.Open(nil, nonce, ct, nil)
	if err != nil {
		t.Fatalf("decrypt push: %v", err)
	}
	plain = plain[:bytes.LastIndexByte(plain, 2)]
	var out map[string]any
	if err := json.Unmarshal(plain, &out); err != nil {
		t.Fatalf("push payload %q: %v", plain, err)
	}
	return out
}

// ---------- fake Telegram Bot API ----------

const tgToken = "123456789:AAtest-token-for-orbit-tests-000000"

type tgCall struct {
	Method string
	Params map[string]any
}

type fakeTelegram struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	calls    []tgCall
	updates  []map[string]any
	files    map[string][]byte
	failSend []int // status codes for the next sendMessage calls
	nextMsg  int64
}

func newFakeTelegram(t *testing.T) *fakeTelegram {
	f := &fakeTelegram{t: t, files: map[string][]byte{}, nextMsg: 100}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeTelegram) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if rest, ok := strings.CutPrefix(r.URL.Path, "/file/bot"+tgToken+"/"); ok {
		f.mu.Lock()
		b, found := f.files[rest]
		f.mu.Unlock()
		if !found {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b)
		return
	}
	method, ok := strings.CutPrefix(r.URL.Path, "/bot"+tgToken+"/")
	if !ok {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"ok":false,"error_code":401,"description":"Unauthorized"}`))
		return
	}
	var params map[string]any
	_ = json.NewDecoder(r.Body).Decode(&params)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, tgCall{Method: method, Params: params})
	ok200 := func(result any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result})
	}
	switch method {
	case "getMe":
		ok200(map[string]any{"id": 999, "is_bot": true, "first_name": "Orbit", "username": "orbit_test_bot"})
	case "getUpdates":
		ups := f.updates
		f.updates = nil
		if ups == nil {
			ups = []map[string]any{}
		}
		ok200(ups)
	case "sendMessage":
		if len(f.failSend) > 0 {
			code := f.failSend[0]
			f.failSend = f.failSend[1:]
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": code, "description": "Internal Server Error",
				"parameters": map[string]any{"retry_after": 0}})
			return
		}
		f.nextMsg++
		ok200(map[string]any{"message_id": f.nextMsg, "chat": map[string]any{"id": params["chat_id"], "type": "private"}})
	case "getFile":
		id, _ := params["file_id"].(string)
		b, found := f.files["files/"+id]
		if !found {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": 400, "description": "Bad Request: invalid file_id"})
			return
		}
		ok200(map[string]any{"file_id": id, "file_path": "files/" + id, "file_size": len(b)})
	default:
		ok200(true)
	}
}

func (f *fakeTelegram) push(updates ...map[string]any) {
	f.mu.Lock()
	f.updates = append(f.updates, updates...)
	f.mu.Unlock()
}

func (f *fakeTelegram) addFile(id string, b []byte) {
	f.mu.Lock()
	f.files["files/"+id] = b
	f.mu.Unlock()
}

// take returns and forgets the recorded calls of the given methods.
func (f *fakeTelegram) take(methods ...string) []tgCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out, keep []tgCall
	for _, c := range f.calls {
		match := len(methods) == 0
		for _, m := range methods {
			match = match || c.Method == m
		}
		if match {
			out = append(out, c)
		} else {
			keep = append(keep, c)
		}
	}
	f.calls = keep
	return out
}

func telegramEnv(t *testing.T, f *fakeTelegram, mode string, extra ...apptest.Option) *apptest.Env {
	opts := append([]apptest.Option{apptest.WithConfig(func(c *config.Config) {
		c.Telegram = config.Telegram{Enabled: true, BotToken: tgToken, Mode: mode, APIBaseURL: f.srv.URL, PollTimeout: 0,
			WebhookSecret: "hook_secret-123"}
		c.Storage.MaxUploadBytes = 64 << 10
	})}, extra...)
	return start(t, opts...)
}

func tgMessage(updateID, chatID, fromID, messageID int64, fields map[string]any) map[string]any {
	msg := map[string]any{"message_id": messageID, "date": 1, "chat": map[string]any{"id": chatID, "type": "private"},
		"from": map[string]any{"id": fromID, "is_bot": false, "first_name": "Ann", "username": "ann"}}
	for k, v := range fields {
		msg[k] = v
	}
	return map[string]any{"update_id": updateID, "message": msg}
}

func tgCallback(updateID, chatID, fromID, messageID int64, data string) map[string]any {
	return map[string]any{"update_id": updateID, "callback_query": map[string]any{"id": "cb" + itoa64(updateID), "data": data,
		"from":    map[string]any{"id": fromID, "is_bot": false, "first_name": "Ann"},
		"message": map[string]any{"message_id": messageID, "date": 1, "text": "Pay rent\nDue soon", "chat": map[string]any{"id": chatID, "type": "private"}}}}
}

func itoa64(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
