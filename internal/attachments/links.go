package attachments

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/api"
	"github.com/aurimasniekis/go-orbit/internal/audit"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/platform/ids"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// UploadLinkTTL is how long an upload link accepts its one request.
const UploadLinkTTL = 15 * time.Minute

// uploadLinkRetention is how long used and expired links are kept (for the
// "already used" and "expired" answers) before the purge job removes them.
const uploadLinkRetention = 24 * time.Hour

// UploadTokenPrefix starts every upload link token (the log redaction
// pattern matches it).
const UploadTokenPrefix = "orb_up_"

// UploadPath is the path of upload links under the API prefix; the token
// follows it, optionally followed by /<file name>.
const UploadPath = "/uploads/"

// CreateUploadLink is the body of create-upload-link.
type CreateUploadLink struct {
	ItemID      string `json:"item_id" minLength:"1" maxLength:"64" doc:"The item to attach the file to."`
	Filename    string `json:"filename,omitempty" maxLength:"255" doc:"File name to show. When omitted, the name comes from the upload URL (curl --upload-file appends the local file name to a URL that ends in /), else attachment."`
	ContentType string `json:"content_type,omitempty" maxLength:"127" doc:"Declared type. The server sniffs the content; this only distinguishes audio from video in shared containers."`
	Size        int64  `json:"size,omitempty" minimum:"0" doc:"Exact size of the file in bytes. When given, an upload of any other size is refused and nothing is stored."`
}

// UploadLink is a created upload link. Its URL is the only credential the
// upload needs, so it is shown once and never stored (only its hash is).
type UploadLink struct {
	ID        string    `json:"upload_id" doc:"Upload link id (upl_…); not a credential."`
	ItemID    string    `json:"item_id"`
	URL       string    `json:"url" doc:"Send the file's raw bytes here with PUT (or POST), with no other credentials. Append /<file name> to name the file. Works for one request, until expires_at."`
	Method    string    `json:"method" enum:"PUT"`
	ExpiresAt time.Time `json:"expires_at"`
	MaxBytes  int64     `json:"max_bytes" doc:"Largest file the link accepts (the declared size when one was given)."`
	Curl      string    `json:"curl" doc:"Ready command; replace the file path when the local file is elsewhere. It prints the attachment as JSON."`
}

// uploadLinkRow is a stored link.
type uploadLinkRow struct {
	id, itemID, filename, contentType, via string
	cred                                   auth.Credential
	size                                   sql.NullInt64
	maxBytes                               int64
	expiresAt                              time.Time
	used                                   bool
}

func linkError(status int, code, msg string) error { return api.Errorf(status, code, msg) }

// hashUploadToken is the stored form of a token.
func hashUploadToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

// CreateUploadLink creates a single-use link that stores one file on a
// visible item, acting as the caller's credential when it is used.
func (s *Service) CreateUploadLink(ctx context.Context, in CreateUploadLink) (*UploadLink, error) {
	p := auth.FromContext(ctx)
	if !p.Authenticated() {
		return nil, api.Unauthorized()
	}
	var v domain.Validator
	if strings.TrimSpace(in.ItemID) == "" {
		v.Add("item_id", "is required")
	}
	if in.Size < 0 {
		v.Add("size", "must not be negative")
	}
	if err := v.Err(); err != nil {
		return nil, err
	}
	if in.Size > s.MaxUpload {
		return nil, api.Errorf(http.StatusRequestEntityTooLarge, "too_large",
			fmt.Sprintf("the file is larger than the upload limit of %d bytes", s.MaxUpload))
	}
	if err := s.itemVisible(ctx, s.DB.R, in.ItemID); err != nil {
		return nil, err
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, err
	}
	tok := UploadTokenPrefix + base64.RawURLEncoding.EncodeToString(raw[:])
	maxBytes := s.MaxUpload
	var size any
	if in.Size > 0 {
		maxBytes, size = in.Size, in.Size
	}
	c := p.Credential()
	now := s.Clock.Now()
	id := ids.NewAt(ids.UploadLink, now)
	expires := now.Add(UploadLinkTTL)
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		if err := s.itemVisible(ctx, tx, in.ItemID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO upload_links(id, token_hash, user_id, auth_method, token_id, session_id, via, item_id,
			filename, content_type, size_bytes, max_bytes, expires_at, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, hashUploadToken(tok), c.UserID, c.AuthMethod, domain.NullString(c.TokenID), domain.NullString(c.SessionID), audit.Via(ctx),
			in.ItemID, in.Filename, in.ContentType, size, maxBytes, domain.MS(expires), domain.MS(now)); err != nil {
			return err
		}
		return domain.Audit(ctx, tx, now, "upload_link.create", "upload_link", id, map[string]any{"item_id": in.ItemID, "size_bytes": in.Size,
			"expires_at": expires.UTC().Format(time.RFC3339)})
	})
	if err != nil {
		return nil, err
	}
	u := strings.TrimRight(s.PublicURL, "/") + api.Prefix + UploadPath + tok
	file, target := "./FILE", u+"/"
	if in.Filename != "" {
		file, target = in.Filename, u
	}
	return &UploadLink{ID: id, ItemID: in.ItemID, URL: u, Method: http.MethodPut, ExpiresAt: expires, MaxBytes: maxBytes,
		Curl: "curl --fail-with-body --upload-file " + shellQuote(file) + " " + shellQuote(target)}, nil
}

// shellQuote quotes s for a POSIX shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// LinkUpload is a request to an upload link.
type LinkUpload struct {
	Token string
	// Filename is the name in the URL (/uploads/<token>/<name>); the link's
	// declared name wins.
	Filename string
	// ItemID is an item_id query parameter; when given it must be the link's.
	ItemID string
	// Declared is the request's Content-Type; the link's declared type wins.
	Declared      string
	ContentLength int64 // -1 when unknown
	Body          io.Reader
	// OnClaimed, when set, runs once the link is accepted and before the
	// body is read, so the caller can allow a long read only to a valid link.
	OnClaimed func()
}

// UploadWithLink stores the body of a request to an upload link. The link is
// used up by the first request that presents it, whatever the outcome, so a
// link never stores more than one file. The upload acts as the link's
// credential with its current permissions, which must still include
// items.write and see the item. On any refusal nothing is stored.
func (s *Service) UploadWithLink(ctx context.Context, in LinkUpload) (*Attachment, error) {
	l, err := s.claimLink(ctx, in.Token)
	if err != nil {
		return nil, err
	}
	if in.OnClaimed != nil {
		in.OnClaimed()
	}
	s.Log.InfoContext(ctx, "attachments.upload_link_used", "upload_id", l.id, "item_id", l.itemID)
	switch {
	case in.ItemID != "" && in.ItemID != l.itemID:
		return nil, linkError(http.StatusUnprocessableEntity, "wrong_item", "this upload link is for item "+l.itemID+", not "+in.ItemID+
			"; nothing was stored. Create a link for the item you mean")
	case in.ContentLength > l.maxBytes && l.size.Valid:
		return nil, sizeMismatch(l.size.Int64)
	case in.ContentLength > l.maxBytes:
		return nil, api.Errorf(http.StatusRequestEntityTooLarge, "too_large", fmt.Sprintf("the file is larger than the upload limit of %d bytes; nothing was stored", l.maxBytes))
	case in.ContentLength >= 0 && l.size.Valid && in.ContentLength != l.size.Int64:
		return nil, sizeMismatch(l.size.Int64)
	}
	p, err := s.Principals(ctx, l.cred)
	if err != nil {
		return nil, linkError(http.StatusForbidden, "upload_link_revoked",
			"the token, app connection or session that created this upload link is no longer valid; nothing was stored")
	}
	if p.Limit != auth.LimitNone || !p.Can(auth.PermItemsWrite) {
		return nil, api.Forbidden("the token, app connection or session that created this upload link no longer has the items.write permission; nothing was stored")
	}
	actx := audit.WithVia(auth.WithPrincipal(ctx, p), l.via)
	name, declared := l.filename, l.contentType
	if name == "" {
		name = in.Filename
	}
	if declared == "" {
		declared = in.Declared
	}
	var exact int64
	if l.size.Valid {
		exact = l.size.Int64
	}
	a, err := s.Upload(actx, UploadInput{ItemID: l.itemID, Filename: name, Declared: declared, Body: in.Body, Limit: l.maxBytes,
		ExactSize: exact, UploadLinkID: l.id})
	if err != nil {
		if exact > 0 && isTooLarge(err) {
			return nil, sizeMismatch(exact)
		}
		return nil, err
	}
	if _, err := s.DB.W.ExecContext(ctx, `UPDATE upload_links SET attachment_id = ? WHERE id = ?`, a.ID, l.id); err != nil {
		s.Log.WarnContext(ctx, "attachments.upload_link_update_failed", "upload_id", l.id, "err", err)
	}
	return a, nil
}

func sizeMismatch(want int64) error {
	return api.Errorf(http.StatusUnprocessableEntity, "size_mismatch",
		fmt.Sprintf("the upload is not the declared size of %d bytes; nothing was stored. Create a new link with the right size", want))
}

func isTooLarge(err error) bool {
	var ae *api.Error
	return errors.As(err, &ae) && ae.Status() == http.StatusRequestEntityTooLarge
}

// claimLink finds the link of a token and marks it used in one conditional
// update, so two requests with the same token never both get it.
func (s *Service) claimLink(ctx context.Context, tok string) (*uploadLinkRow, error) {
	notFound := linkError(http.StatusNotFound, "upload_link_not_found", "there is no upload link at this address; create one with create_upload")
	if !strings.HasPrefix(tok, UploadTokenPrefix) || len(tok) > 128 {
		return nil, notFound
	}
	hash := hashUploadToken(tok)
	var l uploadLinkRow
	var tokenID, sessionID sql.NullString
	var expires int64
	var used sql.NullInt64
	err := s.DB.R.QueryRowContext(ctx, `SELECT id, item_id, filename, content_type, via, user_id, auth_method, token_id, session_id, size_bytes,
		max_bytes, expires_at, used_at FROM upload_links WHERE token_hash = ?`, hash).Scan(&l.id, &l.itemID, &l.filename, &l.contentType, &l.via,
		&l.cred.UserID, &l.cred.AuthMethod, &tokenID, &sessionID, &l.size, &l.maxBytes, &expires, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound
	}
	if err != nil {
		return nil, err
	}
	l.cred.TokenID, l.cred.SessionID = tokenID.String, sessionID.String
	l.expiresAt, l.used = domain.FromMS(expires), used.Valid
	now := s.Clock.Now()
	usedErr := linkError(http.StatusGone, "upload_link_used", "this upload link was already used; each link accepts one upload. Create a new one with create_upload")
	if l.used {
		return nil, usedErr
	}
	if !now.Before(l.expiresAt) {
		return nil, linkError(http.StatusGone, "upload_link_expired", "this upload link has expired; create a new one with create_upload")
	}
	res, err := s.DB.W.ExecContext(ctx, `UPDATE upload_links SET used_at = ? WHERE id = ? AND used_at IS NULL AND expires_at > ?`,
		domain.MS(now), l.id, domain.MS(now))
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, usedErr
	}
	return &l, nil
}

// purgeUploadLinks removes links that expired more than a day ago.
func (s *Service) purgeUploadLinks(ctx context.Context, now time.Time) error {
	_, err := s.DB.W.ExecContext(ctx, `DELETE FROM upload_links WHERE expires_at < ?`, domain.MS(now.Add(-uploadLinkRetention)))
	return err
}
