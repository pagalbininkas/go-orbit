// Package telegram links Telegram chats to Orbit users and runs the bot.
//
// Linking: a signed-in user creates a one-time code (10 minutes, stored as a
// SHA-256) and sends "/start CODE" or "/link CODE" to the bot from a private
// chat; attempts are rate-limited per chat. A linked chat then:
//   - receives notifications (notify.Sender) with inline buttons Done,
//     Snooze 1h and Tomorrow 9:00, and "Add to calendar" on reminders when
//     the user has an active calendar account and the item has a time;
//   - turns any other message into an Inbox item through the capture path
//     (source telegram), attaching photos, voice notes, audio and documents.
//
// Every button tap is re-authorised as the chat's linked user: an unknown chat
// only gets a short answer, and the action runs with that user's permissions
// and item visibility. Updates are handled once per update_id (webhook retries
// and polling restarts are safe). The bot token is used only in Bot API URLs
// and never logged or stored.
package telegram

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/aurimasniekis/go-orbit/internal/attachments"
	"github.com/aurimasniekis/go-orbit/internal/audit"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/changes"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/items"
	"github.com/aurimasniekis/go-orbit/internal/notify"
	"github.com/aurimasniekis/go-orbit/internal/platform/ids"
	"github.com/aurimasniekis/go-orbit/internal/platform/netpolicy"
	"github.com/aurimasniekis/go-orbit/internal/platform/ratelimit"
	"github.com/aurimasniekis/go-orbit/internal/store"
	"github.com/aurimasniekis/go-x/backoff"
)

// Modes.
const (
	ModePolling = "polling"
	ModeWebhook = "webhook"
)

// TelegramLink code settings.
const (
	CodeTTL      = 10 * time.Minute
	codeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	codeLength   = 10
)

// SecretHeader carries the webhook secret token.
const SecretHeader = "X-Telegram-Bot-Api-Secret-Token" //nolint:gosec // a header name, not a credential

// Options configure the bot.
type Options struct {
	Mode          string
	WebhookSecret string
	// PublicURL is http.public_url (webhook address, links in messages).
	PublicURL   string
	PollTimeout time.Duration
	MaxUpload   int64
	Log         *slog.Logger
	// CanAddToCalendar reports whether a reminder about itemID may offer
	// "Add to calendar": the user has an active calendar account and the item
	// has a time and is not on a calendar yet. Nil offers no button.
	CanAddToCalendar func(ctx context.Context, userID, itemID string) bool
	// LinkAttempts bounds /link CODE attempts per chat: a burst of this many,
	// then one per LinkAttemptEvery (defaults 5 and 2 minutes).
	LinkAttempts     int
	LinkAttemptEvery time.Duration
}

// Service is the bot. A nil *Service means Telegram is not configured.
type Service struct {
	domain.Deps
	o           Options
	API         *Client
	Items       *items.Service
	Attachments *attachments.Service
	Notify      *notify.Service

	// linkLimiter rate-limits link-code attempts per chat.
	linkLimiter *ratelimit.Bucket

	mu             sync.Mutex
	bot            *User
	webhookCleared bool
	failures       int
	retryAt        time.Time
}

// New creates the bot service.
func New(d domain.Deps, api *Client, it *items.Service, att *attachments.Service, n *notify.Service, o Options) *Service {
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.Mode == "" {
		o.Mode = ModePolling
	}
	if o.LinkAttempts <= 0 {
		o.LinkAttempts = 5
	}
	if o.LinkAttemptEvery <= 0 {
		o.LinkAttemptEvery = 2 * time.Minute
	}
	lim := ratelimit.NewEvery(o.LinkAttemptEvery, o.LinkAttempts, d.Clock.Now)
	return &Service{Deps: d, o: o, API: api, Items: it, Attachments: att, Notify: n, linkLimiter: lim}
}

// Mode returns polling or webhook.
func (s *Service) Mode() string { return s.o.Mode }

// BotUsername returns the bot's username once known ("" before).
func (s *Service) BotUsername() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bot == nil {
		return ""
	}
	return s.bot.Username
}

func (s *Service) ensureMe(ctx context.Context) {
	if s.BotUsername() != "" {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	u, err := s.API.GetMe(cctx)
	if err != nil {
		s.o.Log.WarnContext(ctx, "telegram.get_me_failed", "err", err)
		return
	}
	s.mu.Lock()
	s.bot = u
	s.mu.Unlock()
}

// ---------- links ----------

// TelegramLink is a linked chat.
type TelegramLink struct {
	ID        string    `json:"id"`
	ChatID    int64     `json:"chat_id"`
	Username  string    `json:"username" doc:"Telegram @username of the linked account, if any."`
	FirstName string    `json:"first_name"`
	CreatedAt time.Time `json:"created_at"`
	userID    string
	tgUserID  int64
}

const linkCols = `id, user_id, chat_id, tg_user_id, username, first_name, created_at`

func scanLink(sc store.Scanner) (TelegramLink, error) {
	var l TelegramLink
	var created int64
	err := sc.Scan(&l.ID, &l.userID, &l.ChatID, &l.tgUserID, &l.Username, &l.FirstName, &created)
	l.CreatedAt = domain.FromMS(created)
	return l, err
}

func (s *Service) linkByChat(ctx context.Context, q store.Execer, chatID int64) (*TelegramLink, error) {
	l, err := scanLink(q.QueryRowContext(ctx, `SELECT `+linkCols+` FROM telegram_links WHERE chat_id = ?`, chatID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &l, nil
}

// ListLinks returns the caller's linked chats.
func ListLinks(ctx context.Context, q store.Execer) ([]TelegramLink, error) {
	uid, _ := domain.Viewer(ctx)
	return store.Query(ctx, q, scanLink, `SELECT `+linkCols+` FROM telegram_links WHERE user_id = ? ORDER BY created_at, id`, uid)
}

// Unlink removes one of the caller's linked chats.
func Unlink(ctx context.Context, d domain.Deps, id string) error {
	uid, _ := domain.Viewer(ctx)
	return d.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM telegram_links WHERE id = ? AND user_id = ?`, id, uid)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return domain.NotFound("telegram link")
		}
		if err := changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindTelegramLink, ID: id, Action: changes.Deleted, OwnerID: uid}); err != nil {
			return err
		}
		return domain.Audit(ctx, tx, now, "telegram.unlink", "telegram_link", id, nil)
	})
}

// TelegramLinkCode is a one-time code to link a chat.
type TelegramLinkCode struct {
	Code      string    `json:"code" doc:"Send /start CODE (or /link CODE) to the bot from a private chat. Shown once."`
	Command   string    `json:"command" doc:"The message to send, e.g. /link ABCD2345EF."`
	DeepLink  string    `json:"deep_link,omitempty" doc:"https://t.me/<bot>?start=CODE, when the bot's username is known."`
	ExpiresAt time.Time `json:"expires_at"`
}

func newCode() string {
	b := make([]byte, codeLength)
	_, _ = rand.Read(b)
	out := make([]byte, codeLength)
	for i, x := range b {
		out[i] = codeAlphabet[int(x)%len(codeAlphabet)]
	}
	return string(out)
}

func codeHash(code string) string {
	h := sha256.Sum256([]byte("orbit/telegram-link/v1|" + strings.ToUpper(strings.TrimSpace(code))))
	return hex.EncodeToString(h[:])
}

// CreateLinkCode issues a code for the caller; earlier unused codes stop
// working.
func (s *Service) CreateLinkCode(ctx context.Context) (*TelegramLinkCode, error) {
	uid, _ := domain.Viewer(ctx)
	s.ensureMe(ctx)
	code := newCode()
	var exp time.Time
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		exp = now.Add(CodeTTL).UTC()
		if _, err := tx.ExecContext(ctx, `DELETE FROM telegram_link_codes WHERE user_id = ? OR expires_at < ?`, uid, domain.MS(now)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO telegram_link_codes(code_hash, user_id, expires_at, created_at) VALUES (?, ?, ?, ?)`,
			codeHash(code), uid, domain.MS(exp), domain.MS(now)); err != nil {
			if domain.IsForeignKey(err) {
				return domain.Invalid("user", "only users can link Telegram")
			}
			return err
		}
		return domain.Audit(ctx, tx, now, "telegram.link_code.create", "user", uid, nil)
	})
	if err != nil {
		return nil, err
	}
	lc := &TelegramLinkCode{Code: code, Command: "/link " + code, ExpiresAt: exp}
	if u := s.BotUsername(); u != "" {
		lc.DeepLink = "https://t.me/" + url.PathEscape(u) + "?start=" + code
	}
	return lc, nil
}

// ---------- update handling ----------

// HandleUpdate processes one update once. An error means it was not handled
// and may be retried (webhook: 500; polling: the next poll). The update is
// recorded with its body first and marked done after processing, so one a
// crash interrupts is picked up by Recover.
func (s *Service) HandleUpdate(ctx context.Context, u Update) error {
	ctx = audit.WithVia(ctx, "telegram")
	now := s.Clock.Now()
	body, err := json.Marshal(u)
	if err != nil {
		return err
	}
	res, err := s.DB.W.ExecContext(ctx, `INSERT INTO telegram_updates(update_id, received_at, payload) VALUES (?, ?, ?) ON CONFLICT(update_id) DO NOTHING`,
		u.UpdateID, domain.MS(now), string(body))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil // handled, or being handled
	}
	if err := s.process(ctx, u); err != nil {
		_, _ = s.DB.W.ExecContext(context.WithoutCancel(ctx), `DELETE FROM telegram_updates WHERE update_id = ? AND done_at IS NULL`, u.UpdateID)
		return err
	}
	s.markDone(ctx, u.UpdateID)
	return nil
}

func (s *Service) markDone(ctx context.Context, updateID int64) {
	if _, err := s.DB.W.ExecContext(context.WithoutCancel(ctx), `UPDATE telegram_updates SET done_at = ?, payload = NULL WHERE update_id = ?`,
		domain.MS(s.Clock.Now()), updateID); err != nil {
		s.o.Log.WarnContext(ctx, "telegram.update_record_failed", "update_id", updateID, "err", err)
	}
}

// Recovery tuning: an update unfinished for staleUpdate is taken to be
// interrupted; it is tried at most maxUpdateAttempts times in all.
const (
	staleUpdate       = 5 * time.Minute
	maxUpdateAttempts = 3
)

// Recover processes updates that a crash or restart left unfinished (their
// polling offset or webhook delivery has already moved on). It is a job.
func (s *Service) Recover(ctx context.Context) error {
	ctx = audit.WithVia(ctx, "telegram")
	now := s.Clock.Now()
	type pending struct {
		id       int64
		at       int64
		attempts int
		payload  sql.NullString
	}
	list, err := store.Query(ctx, s.DB.R, func(sc store.Scanner) (pending, error) {
		var p pending
		return p, sc.Scan(&p.id, &p.at, &p.attempts, &p.payload)
	}, `SELECT update_id, received_at, attempts, payload FROM telegram_updates WHERE done_at IS NULL AND received_at <= ? ORDER BY update_id LIMIT 20`,
		domain.MS(now.Add(-staleUpdate)))
	if err != nil {
		return err
	}
	for _, p := range list {
		var u Update
		if p.attempts >= maxUpdateAttempts || !p.payload.Valid || json.Unmarshal([]byte(p.payload.String), &u) != nil {
			s.o.Log.WarnContext(ctx, "telegram.update_dropped", "update_id", p.id, "attempts", p.attempts)
			s.markDone(ctx, p.id)
			continue
		}
		// Claim it: one recoverer per update.
		res, err := s.DB.W.ExecContext(ctx, `UPDATE telegram_updates SET received_at = ?, attempts = attempts + 1 WHERE update_id = ? AND done_at IS NULL AND received_at = ?`,
			domain.MS(now), p.id, p.at)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			continue
		}
		if err := s.process(ctx, u); err != nil {
			s.o.Log.WarnContext(ctx, "telegram.update_retry_failed", "update_id", p.id, "attempt", p.attempts+1, "err", err)
			continue // tried again once stale
		}
		s.o.Log.InfoContext(ctx, "telegram.update_recovered", "update_id", p.id)
		s.markDone(ctx, p.id)
	}
	return nil
}

func (s *Service) process(ctx context.Context, u Update) error {
	switch {
	case u.CallbackQuery != nil:
		return s.callback(ctx, u.CallbackQuery)
	case u.Message != nil:
		return s.message(ctx, u.Message)
	}
	return nil
}

func (s *Service) reply(ctx context.Context, chatID int64, text string) {
	if _, err := s.API.SendMessage(ctx, chatID, html.EscapeString(text), nil); err != nil {
		s.o.Log.WarnContext(ctx, "telegram.reply_failed", "err", err)
	}
}

const notLinkedHelp = "This chat is not linked to Orbit. In Orbit, open Settings > Telegram, create a link code and send it here as /link CODE."

func (s *Service) message(ctx context.Context, m *Message) error {
	if m.Chat.Type != "private" || m.From == nil || m.From.IsBot {
		return nil
	}
	text := strings.TrimSpace(m.Text)
	if strings.HasPrefix(text, "/") {
		cmd, arg, _ := strings.Cut(text, " ")
		cmd, _, _ = strings.Cut(cmd, "@")
		arg = strings.TrimSpace(arg)
		switch strings.ToLower(cmd) {
		case "/start", "/link":
			if arg != "" {
				if ok, wait := s.linkLimiter.Allow("chat:" + strconv.FormatInt(m.Chat.ID, 10)); !ok {
					mins := int(wait.Round(time.Minute) / time.Minute)
					s.reply(ctx, m.Chat.ID, fmt.Sprintf("Too many link attempts from this chat. Try again in %d minute(s).", max(1, mins)))
					return nil
				}
				return s.link(ctx, m, arg)
			}
			l, err := s.linkByChat(ctx, s.DB.R, m.Chat.ID)
			if err != nil {
				return err
			}
			if l == nil {
				s.reply(ctx, m.Chat.ID, notLinkedHelp)
			} else {
				s.reply(ctx, m.Chat.ID, "This chat is linked to Orbit. Send me anything and I will save it to your Inbox.")
			}
			return nil
		case "/unlink":
			return s.unlinkChat(ctx, m.Chat.ID)
		case "/help":
			s.reply(ctx, m.Chat.ID, "Send any text, photo, voice note or file and I will save it to your Orbit Inbox. /unlink disconnects this chat.")
			return nil
		}
	}
	l, err := s.linkByChat(ctx, s.DB.R, m.Chat.ID)
	if err != nil {
		return err
	}
	if l == nil || l.tgUserID != m.From.ID {
		s.reply(ctx, m.Chat.ID, notLinkedHelp)
		return nil
	}
	return s.capture(ctx, l, m)
}

// link redeems a code for the sending chat.
func (s *Service) link(ctx context.Context, m *Message, code string) error {
	var msg string
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		var uid string
		var exp int64
		err := tx.QueryRowContext(ctx, `SELECT user_id, expires_at FROM telegram_link_codes WHERE code_hash = ?`, codeHash(code)).Scan(&uid, &exp)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && exp < domain.MS(now)) {
			msg = "That code is not valid or has expired. Create a new one in Orbit."
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM telegram_link_codes WHERE code_hash = ?`, codeHash(code)); err != nil {
			return err
		}
		cur, err := s.linkByChat(ctx, tx, m.Chat.ID)
		if err != nil {
			return err
		}
		if cur != nil {
			msg = "This chat is already linked to another Orbit account. Send /unlink first."
			if cur.userID == uid {
				msg = "This chat is already linked to your Orbit account."
			}
			return nil
		}
		p, err := s.principal(ctx, tx, uid)
		if err != nil {
			msg = "That Orbit account cannot be linked."
			return nil //nolint:nilerr // reported to the chat
		}
		id := ids.NewAt(ids.TelegramLink, now)
		if _, err := tx.ExecContext(ctx, `INSERT INTO telegram_links(id, user_id, chat_id, tg_user_id, username, first_name, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			id, uid, m.Chat.ID, m.From.ID, m.From.Username, m.From.FirstName, domain.MS(now)); err != nil {
			return err
		}
		if err := audit.Record(auth.WithPrincipal(ctx, p), tx, now, audit.Entry{Action: "telegram.link", TargetKind: "telegram_link", TargetID: id}); err != nil {
			return err
		}
		if err := changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindTelegramLink, ID: id, Action: changes.Created, OwnerID: uid}); err != nil {
			return err
		}
		msg = "Linked to Orbit as " + p.Username + ". Send me anything and I will save it to your Inbox."
		return nil
	})
	if err != nil {
		return err
	}
	s.reply(ctx, m.Chat.ID, msg)
	return nil
}

func (s *Service) unlinkChat(ctx context.Context, chatID int64) error {
	l, err := s.linkByChat(ctx, s.DB.R, chatID)
	if err != nil {
		return err
	}
	if l == nil {
		s.reply(ctx, chatID, notLinkedHelp)
		return nil
	}
	p, err := s.principal(ctx, s.DB.R, l.userID)
	if err != nil {
		p = &auth.Principal{Kind: auth.KindUser, UserID: l.userID}
	}
	if err := Unlink(auth.WithPrincipal(ctx, p), s.Deps, l.ID); err != nil {
		return err
	}
	s.reply(ctx, chatID, "This chat is no longer linked to Orbit.")
	return nil
}

var errNoAccess = errors.New("telegram: the linked account is disabled")

// principal acts as the linked user: their role's permissions, no
// interactive steps.
func (s *Service) principal(ctx context.Context, q store.Execer, uid string) (*auth.Principal, error) {
	var username, role string
	var disabled sql.NullInt64
	if err := q.QueryRowContext(ctx, `SELECT username, role, disabled_at FROM users WHERE id = ?`, uid).Scan(&username, &role, &disabled); err != nil {
		return nil, err
	}
	if disabled.Valid {
		return nil, errNoAccess
	}
	perms := map[auth.Permission]bool{}
	for _, p := range auth.RolePermissions(auth.Role(role)) {
		perms[p] = true
	}
	return &auth.Principal{Kind: auth.KindUser, UserID: uid, Username: username, Role: auth.Role(role), Perms: perms, AuthMethod: "telegram"}, nil
}

// ---------- capture ----------

type inboundFile struct {
	id, name, mime, kind string
	size                 int64
}

func filesOf(m *Message) []inboundFile {
	var out []inboundFile
	if len(m.Photo) > 0 {
		best := m.Photo[0]
		for _, p := range m.Photo[1:] {
			if p.Width*p.Height > best.Width*best.Height {
				best = p
			}
		}
		out = append(out, inboundFile{id: best.FileID, name: "photo.jpg", mime: "image/jpeg", kind: "Photo", size: best.FileSize})
	}
	add := func(f *File, kind, def string) {
		if f == nil {
			return
		}
		name := f.FileName
		if name == "" {
			name = def
		}
		out = append(out, inboundFile{id: f.FileID, name: name, mime: f.MimeType, kind: kind, size: f.FileSize})
	}
	add(m.Voice, "Voice note", "voice.ogg")
	add(m.Audio, "Audio", "audio")
	add(m.Document, "File", "file")
	return out
}

func (s *Service) capture(ctx context.Context, l *TelegramLink, m *Message) error {
	p, err := s.principal(ctx, s.DB.R, l.userID)
	if err != nil || !p.Can(auth.PermItemsWrite) {
		s.reply(ctx, m.Chat.ID, "Your Orbit account cannot save items right now.")
		return nil //nolint:nilerr // reported to the chat
	}
	files := filesOf(m)
	text := strings.TrimSpace(m.Text)
	if text == "" {
		text = strings.TrimSpace(m.Caption)
	}
	if text == "" && len(files) > 0 {
		f := files[0]
		text = f.kind
		if f.kind == "File" || (f.kind == "Audio" && f.name != "audio") {
			text = f.name
		}
		if m.Audio != nil && m.Audio.Title != "" {
			text = m.Audio.Title
		}
	}
	if text == "" {
		s.reply(ctx, m.Chat.ID, "I can save text, photos, voice notes, audio and files.")
		return nil
	}
	// Capture as the system acting for the linked user: only the system may
	// set source=telegram; the idempotency key makes redelivery harmless,
	// and photos sent as an album join one item.
	key := fmt.Sprintf("telegram:%d:%d", m.Chat.ID, m.MessageID)
	if m.MediaGroupID != "" {
		key = fmt.Sprintf("telegram:%d:album:%s", m.Chat.ID, m.MediaGroupID)
	}
	var existed bool
	if err := s.DB.R.QueryRowContext(ctx, `SELECT count(*) > 0 FROM items WHERE source_event_id = ?`, key).Scan(&existed); err != nil {
		return err
	}
	cctx := auth.WithPrincipal(ctx, &auth.Principal{Kind: auth.KindSystem, UserID: p.UserID, Username: p.Username, Role: p.Role, Perms: p.Perms,
		AuthMethod: "telegram"})
	it, err := s.Items.Capture(cctx, items.CaptureItemInput{Text: text}, items.CreateOptions{Source: "telegram", OwnerID: p.UserID, SourceEventID: key})
	if err != nil {
		var ve domain.ValidationError
		if errors.As(err, &ve) {
			s.reply(ctx, m.Chat.ID, "Not saved: "+ve.Error())
			return nil
		}
		return err
	}
	var problems []string
	for _, f := range files {
		if err := s.attach(cctx, it.ID, f); err != nil {
			s.o.Log.WarnContext(ctx, "telegram.attach_failed", "item_id", it.ID, "err", err)
			problems = append(problems, strings.ToLower(f.kind)+": "+attachProblem(err))
		}
	}
	msg := "Saved to your Inbox: " + it.Title
	if len(problems) > 0 {
		msg += "\nNot attached: " + strings.Join(problems, "; ")
	}
	// One confirmation per item: later photos of an album only report problems.
	if !existed || len(problems) > 0 {
		s.reply(ctx, m.Chat.ID, msg)
	}
	return nil
}

func attachProblem(err error) string {
	if errors.Is(err, netpolicy.ErrTooLarge) {
		return "too large"
	}
	var ae interface{ GetStatus() int }
	if errors.As(err, &ae) && ae.GetStatus() == http.StatusRequestEntityTooLarge {
		return "too large"
	}
	return "download failed"
}

func (s *Service) attach(ctx context.Context, itemID string, f inboundFile) error {
	if f.size > s.o.MaxUpload {
		return netpolicy.ErrTooLarge
	}
	body, _, err := s.API.Download(ctx, f.id, s.o.MaxUpload)
	if err != nil {
		return err
	}
	defer body.Close()
	_, err = s.Attachments.Upload(ctx, attachments.UploadInput{ItemID: itemID, Filename: f.name, Declared: f.mime, Body: body, Limit: s.o.MaxUpload})
	return err
}

// ---------- buttons ----------

var actionCodes = map[string]string{domain.ActionDone: "d", domain.ActionSnooze1h: "s", domain.ActionTomorrow: "t", domain.ActionCalendar: "c"}

func callbackData(action, notificationID string) string {
	return "a:" + actionCodes[action] + ":" + notificationID
}

func parseCallback(data string) (action, notificationID string, ok bool) {
	parts := strings.Split(data, ":")
	if len(parts) != 3 || parts[0] != "a" || !ids.Valid(ids.Notification, parts[2]) {
		return "", "", false
	}
	for a, c := range actionCodes {
		if c == parts[1] {
			return a, parts[2], true
		}
	}
	return "", "", false
}

func (s *Service) answer(ctx context.Context, id, text string) {
	if err := s.API.AnswerCallbackQuery(ctx, id, text); err != nil {
		s.o.Log.WarnContext(ctx, "telegram.answer_failed", "err", err)
	}
}

func (s *Service) callback(ctx context.Context, q *CallbackQuery) error {
	chatID := q.From.ID
	if q.Message != nil {
		chatID = q.Message.Chat.ID
	}
	l, err := s.linkByChat(ctx, s.DB.R, chatID)
	if err != nil {
		return err
	}
	if l == nil || l.tgUserID != q.From.ID {
		s.answer(ctx, q.ID, "This chat is not linked to Orbit.")
		return nil
	}
	action, nid, ok := parseCallback(q.Data)
	if !ok {
		s.answer(ctx, q.ID, "This button is no longer valid.")
		return nil
	}
	p, err := s.principal(ctx, s.DB.R, l.userID)
	if err != nil || !p.Can(auth.PermItemsWrite) {
		s.answer(ctx, q.ID, "Your Orbit account cannot do that.")
		return nil //nolint:nilerr // reported to the chat
	}
	res, err := s.Notify.Act(auth.WithPrincipal(ctx, p), nid, action)
	if err != nil {
		s.answer(ctx, q.ID, actionProblem(err))
		var nf domain.NotFoundError
		var cf domain.ConflictError
		if !errors.As(err, &nf) && !errors.As(err, &cf) {
			s.o.Log.WarnContext(ctx, "telegram.action_failed", "notification_id", nid, "err", err)
		}
		return nil
	}
	s.answer(ctx, q.ID, res.Message)
	if q.Message != nil {
		result := res.Message
		if res.SnoozedUntil != nil {
			loc := s.Loc
			if loc == nil {
				loc = time.UTC
			}
			result = "Snoozed until " + res.SnoozedUntil.In(loc).Format("Mon 2 Jan 15:04")
		}
		text := html.EscapeString(q.Message.Text) + "\n\n<i>" + html.EscapeString(result) + "</i>"
		if err := s.API.EditMessageText(ctx, q.Message.Chat.ID, q.Message.MessageID, text); err != nil {
			s.o.Log.WarnContext(ctx, "telegram.edit_failed", "err", err)
		}
	}
	return nil
}

func actionProblem(err error) string {
	var nf domain.NotFoundError
	var cf domain.ConflictError
	switch {
	case errors.As(err, &nf) && nf.Kind == "notification":
		return "This button is no longer valid."
	case errors.As(err, &nf):
		return "That item no longer exists."
	case errors.As(err, &cf):
		return clipRunes(cf.Message, 190)
	}
	return "Something went wrong; try again."
}

func clipRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

// ---------- notification delivery ----------

// ButtonTitles label the inline buttons.
var ButtonTitles = map[string]string{domain.ActionDone: "Done", domain.ActionSnooze1h: "Snooze 1h", domain.ActionTomorrow: "Tomorrow 9:00",
	domain.ActionCalendar: "Add to calendar"}

// Render builds the message text and keyboard for a delivery.
func (s *Service) Render(d notify.Delivery) (string, *Markup) {
	var b strings.Builder
	b.WriteString("<b>" + html.EscapeString(clipRunes(d.Title, 300)) + "</b>")
	if d.Body != "" {
		b.WriteString("\n" + html.EscapeString(clipRunes(d.Body, 3000)))
	}
	if d.ItemID != "" && strings.HasPrefix(s.o.PublicURL, "https://") {
		u := strings.TrimRight(s.o.PublicURL, "/") + "/?item=" + url.QueryEscape(d.ItemID)
		b.WriteString("\n<a href=\"" + html.EscapeString(u) + "\">Open in Orbit</a>")
	}
	var row []InlineButton
	for _, a := range []string{domain.ActionDone, domain.ActionSnooze1h, domain.ActionTomorrow} {
		for _, have := range d.Actions {
			if a == have {
				row = append(row, InlineButton{Text: ButtonTitles[a], CallbackData: callbackData(a, d.ID)})
			}
		}
	}
	var rows [][]InlineButton
	if len(row) > 0 {
		rows = append(rows, row)
	}
	if slices.Contains(d.Actions, domain.ActionCalendar) {
		rows = append(rows, []InlineButton{{Text: ButtonTitles[domain.ActionCalendar], CallbackData: callbackData(domain.ActionCalendar, d.ID)}})
	}
	if len(rows) == 0 {
		return b.String(), nil
	}
	return b.String(), &Markup{InlineKeyboard: rows}
}

// Send implements notify.Sender.
func (s *Service) Send(ctx context.Context, d notify.Delivery) (string, error) {
	l, err := scanLink(s.DB.R.QueryRowContext(ctx, `SELECT `+linkCols+` FROM telegram_links WHERE id = ? AND user_id = ?`, d.TargetID, d.UserID))
	if errors.Is(err, sql.ErrNoRows) {
		return "", &notify.PermanentError{Reason: "the Telegram chat was unlinked"}
	}
	if err != nil {
		return "", err
	}
	if d.Kind == "reminder" && d.ItemID != "" && s.o.CanAddToCalendar != nil && !slices.Contains(d.Actions, domain.ActionCalendar) &&
		s.o.CanAddToCalendar(ctx, d.UserID, d.ItemID) {
		d.Actions = append(slices.Clone(d.Actions), domain.ActionCalendar)
	}
	text, markup := s.Render(d)
	msgID, err := s.API.SendMessage(ctx, l.ChatID, text, markup)
	if err != nil {
		var ae *APIError
		if errors.As(err, &ae) {
			switch {
			case ae.Code == http.StatusTooManyRequests:
				return "", &notify.RetryError{Reason: "Telegram rate limit", After: ae.RetryAfter}
			case ae.Code == http.StatusForbidden:
				return "", &notify.PermanentError{Reason: "the bot was blocked or the chat is gone"}
			case ae.Code >= 500:
				return "", &notify.RetryError{Reason: "Telegram answered " + strconv.Itoa(ae.Code)}
			}
			return "", &notify.PermanentError{Reason: "Telegram refused the message: " + ae.Description}
		}
		return "", &notify.RetryError{Reason: "Telegram is unreachable"}
	}
	return strconv.FormatInt(l.ChatID, 10) + ":" + strconv.FormatInt(msgID, 10), nil
}

// ---------- transport ----------

// Poll fetches and handles one batch of updates (long poll). It is a job;
// after failures it skips runs with exponential backoff (up to a minute) so
// an unreachable Bot API is not hammered.
func (s *Service) Poll(ctx context.Context) error {
	now := s.Clock.Now()
	s.mu.Lock()
	wait := now.Before(s.retryAt)
	s.mu.Unlock()
	if wait {
		return nil
	}
	err := s.poll(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.failures++
		s.retryAt = now.Add(backoff.Policy{Base: 2 * time.Second, Max: time.Minute}.Delay(s.failures, nil))
		return err
	}
	s.failures, s.retryAt = 0, time.Time{}
	return nil
}

func (s *Service) poll(ctx context.Context) error {
	s.mu.Lock()
	cleared := s.webhookCleared
	s.mu.Unlock()
	if !cleared {
		if err := s.API.DeleteWebhook(ctx); err != nil {
			return err
		}
		s.mu.Lock()
		s.webhookCleared = true
		s.mu.Unlock()
	}
	s.ensureMe(ctx)
	var last sql.NullInt64
	if err := s.DB.R.QueryRowContext(ctx, `SELECT max(update_id) FROM telegram_updates`).Scan(&last); err != nil {
		return err
	}
	offset := int64(0)
	if last.Valid {
		offset = last.Int64 + 1
	}
	ups, err := s.API.GetUpdates(ctx, offset, s.o.PollTimeout)
	if err != nil {
		return err
	}
	for _, u := range ups {
		if err := s.HandleUpdate(ctx, u); err != nil {
			return err
		}
	}
	return nil
}

// Prune forgets handled update ids after a week (keeping the newest, which
// sets the polling offset) and deletes expired link codes. It is a job.
func (s *Service) Prune(ctx context.Context) error {
	now := s.Clock.Now()
	if _, err := s.DB.W.ExecContext(ctx, `DELETE FROM telegram_updates WHERE received_at < ? AND update_id < (SELECT max(update_id) FROM telegram_updates)`,
		domain.MS(now.Add(-7*24*time.Hour))); err != nil {
		return err
	}
	_, err := s.DB.W.ExecContext(ctx, `DELETE FROM telegram_link_codes WHERE expires_at < ?`, domain.MS(now))
	return err
}

// WebhookPath is the webhook route relative to the API prefix.
const WebhookPath = "/telegram/webhook"

// RegisterWebhook points Telegram at this server (webhook mode). It is a job.
func (s *Service) RegisterWebhook(ctx context.Context) error {
	s.ensureMe(ctx)
	return s.API.SetWebhook(ctx, strings.TrimRight(s.o.PublicURL, "/")+"/api/v1"+WebhookPath, s.o.WebhookSecret)
}

// ServeWebhook handles POST /api/v1/telegram/webhook.
func (s *Service) ServeWebhook(w http.ResponseWriter, r *http.Request) {
	if s == nil || s.o.Mode != ModeWebhook || s.o.WebhookSecret == "" {
		http.NotFound(w, r)
		return
	}
	got := r.Header.Get(SecretHeader)
	if subtle.ConstantTimeCompare([]byte(got), []byte(s.o.WebhookSecret)) != 1 {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var u Update
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&u); err != nil || u.UpdateID == 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 55*time.Second)
	defer cancel()
	if err := s.HandleUpdate(ctx, u); err != nil {
		s.o.Log.WarnContext(ctx, "telegram.update_failed", "update_id", u.UpdateID, "err", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte("{}"))
}
