// Package attachments stores files attached to items: uploads (raw browser
// bodies, base64 or URL fetches through the SSRF guard), MIME sniffing,
// thumbnails, metadata and serving rules.
//
// Authorisation: an attachment is readable (and changeable, with
// items.write) when its item is visible to the caller, or when the caller
// uploaded it and it is not yet linked to an item. Unlinked uploads are purged
// after UnattachedTTL.
package attachments

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/api"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/blob"
	"github.com/aurimasniekis/go-orbit/internal/changes"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/events"
	"github.com/aurimasniekis/go-orbit/internal/platform/ids"
	"github.com/aurimasniekis/go-orbit/internal/platform/netpolicy"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// UnattachedTTL is how long an upload may stay unlinked before it is purged.
const UnattachedTTL = 24 * time.Hour

// MaxInlineBytes bounds uploads sent as base64 JSON or fetched from a URL.
const MaxInlineBytes = 25 << 20

// Events.
var (
	EvCreated = events.Register(events.Kind{Entity: "attachment", Action: "created", Version: 1,
		Trigger: "A file is uploaded (attached to an item or not yet linked).", Example: AttachmentEvent{}})
	EvDeleted = events.Register(events.Kind{Entity: "attachment", Action: "deleted", Version: 1,
		Trigger: "An attachment is deleted, directly or with its item.", Example: AttachmentEvent{}})
)

// AttachmentEvent is the payload of attachment events (no file name or content).
type AttachmentEvent struct {
	ID        string `json:"id"`
	ItemID    string `json:"item_id,omitempty"`
	Kind      string `json:"kind" enum:"image,audio,video,pdf,file"`
	MimeType  string `json:"mime_type"`
	SizeBytes int64  `json:"size_bytes"`
}

// Attachment is a stored file.
type Attachment struct {
	ID        string         `json:"id"`
	ItemID    *string        `json:"item_id" doc:"The item it belongs to; null until linked."`
	Kind      string         `json:"kind" enum:"image,audio,video,pdf,file"`
	Filename  string         `json:"filename"`
	MimeType  string         `json:"mime_type" doc:"Sniffed from the content, not taken from the client."`
	SizeBytes int64          `json:"size_bytes"`
	SHA256    string         `json:"sha256"`
	Meta      map[string]any `json:"meta" doc:"width and height for images; duration_sec and waveform for audio (backfilled by the browser)."`
	URL       string         `json:"url"`
	ThumbURL  *string        `json:"thumb_url" doc:"Thumbnail URL, or null when there is none."`
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`
	Revision  int64          `json:"revision"`

	uploaderID string
	storageKey string
	thumbKey   string
}

// Service manages attachments.
type Service struct {
	domain.Deps
	Blobs     blob.Store
	MaxUpload int64
	Policy    netpolicy.Policy
	Client    *http.Client
	Log       *slog.Logger
	// PublicURL is http.public_url, the base of upload link URLs.
	PublicURL string
	// Principals rebuilds the principal of an upload link's credential
	// (auth.Service.PrincipalFor).
	Principals func(context.Context, auth.Credential) (*auth.Principal, error)
}

// New creates the service.
func New(d domain.Deps, blobs blob.Store, maxUpload int64, policy netpolicy.Policy, log *slog.Logger) *Service {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{Deps: d, Blobs: blobs, MaxUpload: maxUpload, Policy: policy, Client: policy.Client(60 * time.Second), Log: log}
}

// InlineLimit is the maximum decoded size of base64 and URL uploads.
func (s *Service) InlineLimit() int64 { return min(s.MaxUpload, MaxInlineBytes) }

const cols = `a.id, a.item_id, a.uploader_id, a.kind, a.filename, a.mime_type, a.size_bytes, a.sha256, a.storage_key, a.thumb_key, a.meta,
	a.created_at, a.updated_at, a.revision`

func scan(sc store.Scanner) (Attachment, error) {
	var a Attachment
	var item, thumb sql.NullString
	var meta string
	var created, updated int64
	err := sc.Scan(&a.ID, &item, &a.uploaderID, &a.Kind, &a.Filename, &a.MimeType, &a.SizeBytes, &a.SHA256, &a.storageKey, &thumb, &meta,
		&created, &updated, &a.Revision)
	if err != nil {
		return a, err
	}
	if item.Valid {
		a.ItemID = &item.String
	}
	a.thumbKey = thumb.String
	a.Meta = map[string]any{}
	_ = json.Unmarshal([]byte(meta), &a.Meta)
	a.CreatedAt, a.UpdatedAt = domain.FromMS(created), domain.FromMS(updated)
	a.URL = api.Prefix + "/attachments/" + a.ID + "/content"
	if a.thumbKey != "" {
		u := api.Prefix + "/attachments/" + a.ID + "/thumb"
		a.ThumbURL = &u
	}
	return a, nil
}

// visible returns the readability predicate for attachments aliased a with
// items left-joined as i. Attachments of trashed items are hidden, except
// that with trashed the owner of a trashed item may still read them
// (get-item shows a trashed item to its owner).
func visible(ctx context.Context, trashed bool) (string, []any) {
	uid, all := domain.Viewer(ctx)
	item, args := domain.VisibleItems(ctx, "i")
	if trashed {
		item, args = domain.ReadableItems(ctx, "i")
	}
	if all {
		return "(a.item_id IS NULL OR " + item + ")", args
	}
	return "((a.item_id IS NULL AND a.uploader_id = ?) OR (a.item_id IS NOT NULL AND " + item + "))", append([]any{uid}, args...)
}

// get returns an attachment the caller may change (read, with readTrashed:
// also one of their own trashed items).
func (s *Service) get(ctx context.Context, q store.Execer, id string, readTrashed bool) (*Attachment, error) {
	vis, args := visible(ctx, readTrashed)
	a, err := scan(q.QueryRowContext(ctx, `SELECT `+cols+` FROM attachments a LEFT JOIN items i ON i.id = a.item_id
		WHERE a.id = ? AND a.deleted_at IS NULL AND `+vis, append([]any{id}, args...)...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFound("attachment")
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// Get returns one attachment the caller may read.
func (s *Service) Get(ctx context.Context, id string) (*Attachment, error) {
	return s.get(ctx, s.DB.R, id, true)
}

// List returns the attachments of a visible item, or the caller's unlinked
// uploads when itemID is empty.
func (s *Service) List(ctx context.Context, itemID string) ([]Attachment, error) {
	vis, args := visible(ctx, false)
	if itemID == "" {
		uid, _ := domain.Viewer(ctx)
		return store.Query(ctx, s.DB.R, scan, `SELECT `+cols+` FROM attachments a LEFT JOIN items i ON i.id = a.item_id
			WHERE a.item_id IS NULL AND a.uploader_id = ? AND a.deleted_at IS NULL ORDER BY a.created_at, a.id`, uid)
	}
	if err := s.itemVisible(ctx, s.DB.R, itemID); err != nil {
		return nil, err
	}
	return store.Query(ctx, s.DB.R, scan, `SELECT `+cols+` FROM attachments a LEFT JOIN items i ON i.id = a.item_id
		WHERE a.item_id = ? AND a.deleted_at IS NULL AND `+vis+` ORDER BY a.created_at, a.id`, append([]any{itemID}, args...)...)
}

// ForItems loads the attachments of many items (the caller already checked
// that the items are visible).
func ForItems(ctx context.Context, q store.Execer, itemIDs []string) (map[string][]Attachment, error) {
	out := map[string][]Attachment{}
	if len(itemIDs) == 0 {
		return out, nil
	}
	args := make([]any, len(itemIDs))
	for i, id := range itemIDs {
		args[i] = id
	}
	list, err := store.Query(ctx, q, scan, `SELECT `+cols+` FROM attachments a WHERE a.deleted_at IS NULL AND a.item_id IN (`+
		store.Placeholders(len(args))+`) ORDER BY a.created_at, a.id`, args...)
	if err != nil {
		return nil, err
	}
	for _, a := range list {
		out[*a.ItemID] = append(out[*a.ItemID], a)
	}
	return out, nil
}

// itemVisible checks an item exists and the caller may see it.
func (s *Service) itemVisible(ctx context.Context, q store.Execer, itemID string) error {
	vis, args := domain.VisibleItems(ctx, "i")
	var n int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM items i WHERE i.id = ? AND `+vis, append([]any{itemID}, args...)...).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return domain.NotFound("item")
	}
	return nil
}

// itemOwner returns the owner and household flag of an item for the change feed.
func itemOwner(ctx context.Context, q store.Execer, itemID string) (string, bool, error) {
	var owner, vis string
	err := q.QueryRowContext(ctx, `SELECT owner_id, visibility FROM items WHERE id = ?`, itemID).Scan(&owner, &vis)
	return owner, vis == "household", err
}

// UploadInput is a file to store.
type UploadInput struct {
	ItemID   string
	Filename string
	// Declared is the client's Content-Type (only used for audio vs video).
	Declared string
	Body     io.Reader
	// Limit overrides MaxUpload (smaller limits for inline uploads).
	Limit int64
	// ExactSize, when positive, refuses a file of any other size.
	ExactSize int64
	// UploadLinkID names the upload link the file came through (audit only).
	UploadLinkID string
}

// ErrTooLarge returns a fresh HTTP 413 error (API errors are annotated per
// request, so they are never shared).
func ErrTooLarge() error {
	return api.Errorf(http.StatusRequestEntityTooLarge, "too_large", "the file is larger than the upload limit")
}

// Upload stores a file: the bytes go to the blob store first, then the row
// is written in one transaction with the audit entry, change and event. If
// the transaction fails the blobs are removed again.
func (s *Service) Upload(ctx context.Context, in UploadInput) (*Attachment, error) {
	limit := in.Limit
	if limit <= 0 {
		limit = s.MaxUpload
	}
	if in.ItemID != "" {
		if err := s.itemVisible(ctx, s.DB.R, in.ItemID); err != nil {
			return nil, err
		}
	}
	now := s.Clock.Now()
	id := ids.NewAt(ids.Attachment, now)
	br := bufio.NewReaderSize(netpolicy.LimitReader(in.Body, limit), 4096)
	head, _ := br.Peek(512)
	mimeType := Sniff(head, in.Declared)
	size, sum, err := s.Blobs.Put(ctx, id, br)
	if err != nil {
		_ = s.Blobs.Delete(context.WithoutCancel(ctx), id)
		if errors.Is(err, netpolicy.ErrTooLarge) {
			return nil, ErrTooLarge()
		}
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return nil, ErrTooLarge()
		}
		return nil, err
	}
	if size == 0 {
		_ = s.Blobs.Delete(ctx, id)
		return nil, domain.Invalid("body", "the file is empty")
	}
	if in.ExactSize > 0 && size != in.ExactSize {
		_ = s.Blobs.Delete(ctx, id)
		return nil, sizeMismatch(in.ExactSize)
	}
	kind := KindOf(mimeType)
	meta := map[string]any{}
	thumbKey := ""
	if kind == KindImage && thumbnailable(mimeType) {
		if info, err := s.thumbnail(ctx, id); err != nil {
			s.Log.InfoContext(ctx, "attachments.thumbnail_skipped", "attachment_id", id, "err", err)
		} else {
			meta["width"], meta["height"] = info.Width, info.Height
			thumbKey = id + ".thumb." + info.ThumbExt
			if _, _, err := s.Blobs.Put(ctx, thumbKey, bytes.NewReader(info.Thumb)); err != nil {
				s.Log.WarnContext(ctx, "attachments.thumbnail_write_failed", "attachment_id", id, "err", err)
				thumbKey = ""
			}
		}
	}
	filename := SanitizeFilename(in.Filename)
	uid, _ := domain.Viewer(ctx)
	metaJSON, _ := json.Marshal(meta)
	err = s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		var item any
		owner, household := uid, false
		if in.ItemID != "" {
			// Re-check inside the transaction: the item may have gone.
			if err := s.itemVisible(ctx, tx, in.ItemID); err != nil {
				return err
			}
			item = in.ItemID
			var err error
			if owner, household, err = itemOwner(ctx, tx, in.ItemID); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO attachments(id, item_id, uploader_id, kind, filename, mime_type, size_bytes, sha256, storage_key,
			thumb_key, meta, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, item, uid, kind, filename, mimeType, size, sum, id, domain.NullString(thumbKey), string(metaJSON), domain.MS(now), domain.MS(now)); err != nil {
			return err
		}
		details := map[string]any{"item_id": in.ItemID, "kind": kind, "size_bytes": size}
		if in.UploadLinkID != "" {
			details["upload_id"] = in.UploadLinkID
		}
		if err := domain.Audit(ctx, tx, now, "attachment.upload", "attachment", id, details); err != nil {
			return err
		}
		if err := changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindAttachment, ID: id, Action: changes.Created, OwnerID: owner, Household: household}); err != nil {
			return err
		}
		if in.ItemID != "" {
			if err := changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindItem, ID: in.ItemID, Action: changes.Updated, OwnerID: owner, Household: household}); err != nil {
				return err
			}
		}
		return s.Events.Append(ctx, tx, now, EvCreated, id, AttachmentEvent{ID: id, ItemID: in.ItemID, Kind: kind, MimeType: mimeType, SizeBytes: size})
	})
	if err != nil {
		bg := context.WithoutCancel(ctx)
		_ = s.Blobs.Delete(bg, id)
		if thumbKey != "" {
			_ = s.Blobs.Delete(bg, thumbKey)
		}
		return nil, err
	}
	return s.Get(ctx, id)
}

func (s *Service) thumbnail(ctx context.Context, id string) (*imageInfo, error) {
	release, err := acquireThumb(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	f, err := s.Blobs.Open(ctx, id)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return makeThumb(f)
}

// AttachmentUpload is the body of upload-attachment.
type AttachmentUpload struct {
	ItemID        string `json:"item_id,omitempty" maxLength:"64" doc:"Attach to this item. Omit to upload first and link later with attachment_ids when creating an item."`
	Filename      string `json:"filename,omitempty" maxLength:"255" doc:"File name to show; defaults to the URL's file name."`
	MimeType      string `json:"mime_type,omitempty" maxLength:"127" doc:"Declared type. The server sniffs the content; this only distinguishes audio from video in shared containers."`
	ContentBase64 string `json:"content_base64,omitempty" doc:"File content, base64 (standard or URL alphabet; a data: URL prefix is accepted). Up to 25 MiB decoded."`
	URL           string `json:"url,omitempty" maxLength:"2048" doc:"Fetch the file from this public http(s) URL instead. Private, loopback and cloud metadata addresses are refused."`
}

// UploadJSON stores a base64 or URL upload.
func (s *Service) UploadJSON(ctx context.Context, in AttachmentUpload) (*Attachment, error) {
	limit := s.InlineLimit()
	switch {
	case in.ContentBase64 != "" && in.URL != "":
		return nil, domain.Invalid("content_base64", "send either content_base64 or url, not both")
	case in.ContentBase64 != "":
		data, err := decodeBase64(in.ContentBase64)
		if err != nil {
			return nil, domain.Invalid("content_base64", "is not valid base64")
		}
		if int64(len(data)) > limit {
			return nil, ErrTooLarge()
		}
		return s.Upload(ctx, UploadInput{ItemID: in.ItemID, Filename: in.Filename, Declared: in.MimeType, Body: bytes.NewReader(data), Limit: limit})
	case in.URL != "":
		if in.ItemID != "" {
			if err := s.itemVisible(ctx, s.DB.R, in.ItemID); err != nil {
				return nil, err
			}
		}
		f, err := s.Policy.Fetch(ctx, s.Client, in.URL, limit)
		if err != nil {
			return nil, fetchError(err)
		}
		defer f.Body.Close()
		name := in.Filename
		if name == "" {
			name = f.Filename
		}
		declared := in.MimeType
		if declared == "" {
			declared = f.ContentType
		}
		a, err := s.Upload(ctx, UploadInput{ItemID: in.ItemID, Filename: name, Declared: declared, Body: f.Body, Limit: limit})
		if err != nil && !isAPIError(err) && !errors.As(err, new(domain.ValidationError)) && !errors.As(err, new(domain.NotFoundError)) {
			return nil, fetchError(err)
		}
		return a, err
	}
	return nil, domain.Invalid("content_base64", "send content_base64 or url")
}

func isAPIError(err error) bool {
	var ae *api.Error
	return errors.As(err, &ae)
}

func fetchError(err error) error {
	switch {
	case netpolicy.Refused(err):
		return domain.Invalid("url", "the URL points to a private, local or otherwise forbidden address, so it was not fetched")
	case errors.Is(err, netpolicy.ErrTooLarge):
		return ErrTooLarge()
	case errors.Is(err, context.Canceled):
		return err
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, "the server answered") {
		msg = "the URL could not be fetched"
	}
	return domain.Invalid("url", "%s", msg)
}

func decodeBase64(s string) ([]byte, error) {
	if strings.HasPrefix(s, "data:") {
		if _, rest, ok := strings.Cut(s, ";base64,"); ok {
			s = rest
		}
	}
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, s)
	s = strings.TrimRight(s, "=")
	if strings.ContainsAny(s, "-_") {
		return base64.RawURLEncoding.DecodeString(s)
	}
	return base64.RawStdEncoding.DecodeString(s)
}

// UpdateMeta merges meta into an attachment's metadata (JSON merge: a null
// value removes the key).
func (s *Service) UpdateMeta(ctx context.Context, id string, rev int64, meta map[string]any) (*Attachment, error) {
	if err := validateMeta(meta); err != nil {
		return nil, err
	}
	err := s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		cur, err := s.get(ctx, tx, id, false)
		if err != nil {
			return err
		}
		if err := domain.CheckRevision(rev, cur.Revision); err != nil {
			return err
		}
		for k, v := range meta {
			if v == nil {
				delete(cur.Meta, k)
			} else {
				cur.Meta[k] = v
			}
		}
		b, _ := json.Marshal(cur.Meta)
		if len(b) > 32<<10 {
			return domain.Invalid("meta", "is too large (32 KiB at most)")
		}
		if _, err := tx.ExecContext(ctx, `UPDATE attachments SET meta = ?, updated_at = ?, revision = revision + 1 WHERE id = ?`, string(b), domain.MS(now), id); err != nil {
			return err
		}
		if err := domain.Audit(ctx, tx, now, "attachment.update", "attachment", id, nil); err != nil {
			return err
		}
		return s.recordChange(ctx, tx, now, cur, changes.Updated)
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

func validateMeta(meta map[string]any) error {
	var v domain.Validator
	for k, val := range meta {
		if val == nil {
			continue
		}
		switch k {
		case "width", "height", "duration_sec":
			f, ok := val.(float64)
			if !ok || f < 0 {
				v.Add("meta."+k, "must be a non-negative number")
			}
		case "waveform":
			arr, ok := val.([]any)
			if !ok || len(arr) > 1024 {
				v.Add("meta.waveform", "must be an array of at most 1024 numbers between 0 and 1")
				continue
			}
			for _, x := range arr {
				if f, ok := x.(float64); !ok || f < 0 || f > 1 {
					v.Add("meta.waveform", "must be an array of at most 1024 numbers between 0 and 1")
					break
				}
			}
		}
	}
	return v.Err()
}

func (s *Service) recordChange(ctx context.Context, tx *store.Tx, now time.Time, a *Attachment, action string) error {
	owner, household := a.uploaderID, false
	if a.ItemID != nil {
		var err error
		if owner, household, err = itemOwner(ctx, tx, *a.ItemID); err != nil {
			return err
		}
	}
	if err := changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindAttachment, ID: a.ID, Action: action, OwnerID: owner, Household: household}); err != nil {
		return err
	}
	if a.ItemID != nil {
		return changes.Record(ctx, tx, now, changes.Change{Kind: changes.KindItem, ID: *a.ItemID, Action: changes.Updated, OwnerID: owner, Household: household})
	}
	return nil
}

// Delete marks an attachment deleted; the purge job removes its bytes.
func (s *Service) Delete(ctx context.Context, id string, rev int64) error {
	return s.Tx(ctx, func(tx *store.Tx, now time.Time) error {
		cur, err := s.get(ctx, tx, id, false)
		if err != nil {
			return err
		}
		if err := domain.CheckRevision(rev, cur.Revision); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE attachments SET deleted_at = ?, updated_at = ? WHERE id = ?`, domain.MS(now), domain.MS(now), id); err != nil {
			return err
		}
		if err := domain.Audit(ctx, tx, now, "attachment.delete", "attachment", id, nil); err != nil {
			return err
		}
		if err := s.recordChange(ctx, tx, now, cur, changes.Deleted); err != nil {
			return err
		}
		item := ""
		if cur.ItemID != nil {
			item = *cur.ItemID
		}
		return s.Events.Append(ctx, tx, now, EvDeleted, id, AttachmentEvent{ID: id, ItemID: item, Kind: cur.Kind, MimeType: cur.MimeType, SizeBytes: cur.SizeBytes})
	})
}

// LinkTx links the caller's unlinked uploads to an item inside the item's
// transaction. Every id must be an unlinked upload by the same user.
func LinkTx(ctx context.Context, tx *store.Tx, now time.Time, itemID, uploaderID string, attachmentIDs []string) error {
	for _, id := range attachmentIDs {
		res, err := tx.ExecContext(ctx, `UPDATE attachments SET item_id = ?, updated_at = ?, revision = revision + 1
			WHERE id = ? AND item_id IS NULL AND deleted_at IS NULL AND uploader_id = ?`, itemID, domain.MS(now), id, uploaderID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return domain.Invalid("attachment_ids", "%s is not one of your unlinked uploads", id)
		}
	}
	return nil
}

// DeleteForItemTx marks an item's attachments deleted (the item is being
// deleted); the purge job removes their bytes.
func DeleteForItemTx(ctx context.Context, tx *store.Tx, ev *events.Recorder, now time.Time, itemID string) error {
	list, err := store.Query(ctx, tx, scan, `SELECT `+cols+` FROM attachments a WHERE a.item_id = ? AND a.deleted_at IS NULL`, itemID)
	if err != nil {
		return err
	}
	for _, a := range list {
		if _, err := tx.ExecContext(ctx, `UPDATE attachments SET deleted_at = ?, updated_at = ? WHERE id = ?`, domain.MS(now), domain.MS(now), a.ID); err != nil {
			return err
		}
		if err := ev.Append(ctx, tx, now, EvDeleted, a.ID, AttachmentEvent{ID: a.ID, ItemID: itemID, Kind: a.Kind, MimeType: a.MimeType, SizeBytes: a.SizeBytes}); err != nil {
			return err
		}
	}
	return nil
}

// Content is an open attachment body.
type Content struct {
	Body       io.ReadSeekCloser
	MimeType   string
	Filename   string
	ETag       string
	ModTime    time.Time
	InlineSafe bool
}

// Open returns the content (or thumbnail) of a readable attachment.
func (s *Service) Open(ctx context.Context, id string, thumb bool) (*Content, error) {
	a, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	key, typ, etag := a.storageKey, a.MimeType, `"`+a.SHA256+`"`
	if thumb {
		if a.thumbKey == "" {
			return nil, domain.NotFound("thumbnail")
		}
		key, typ, etag = a.thumbKey, "image/jpeg", `"t-`+a.SHA256+`"`
		if strings.HasSuffix(a.thumbKey, ".png") {
			typ = "image/png"
		}
	}
	f, err := s.Blobs.Open(ctx, key)
	if errors.Is(err, blob.ErrNotFound) {
		return nil, domain.NotFound("attachment content")
	}
	if err != nil {
		return nil, err
	}
	return &Content{Body: f, MimeType: typ, Filename: a.Filename, ETag: etag, ModTime: a.CreatedAt, InlineSafe: thumb || inlineSafe(a.MimeType)}, nil
}

// OrphanAge is how old a blob file without an attachment row must be before
// the sweep removes it (an upload writes the file before its row).
const OrphanAge = 24 * time.Hour

// SweepResult reports an orphan sweep.
type SweepResult struct {
	Scanned int
	// Orphans are the files (blob keys, or .tmp-… leftovers) older than
	// OrphanAge that no attachment row references.
	Orphans []string
	Removed int
}

// SweepOrphans removes blob files that no attachment row references and
// that are older than OrphanAge: bytes left behind when the process stopped
// between writing a file and committing its row, and temporary files of
// interrupted writes. With dryRun it only reports them. Stores that cannot
// list their files are skipped.
func (s *Service) SweepOrphans(ctx context.Context, dryRun bool) (*SweepResult, error) {
	l, ok := s.Blobs.(blob.Lister)
	if !ok {
		return &SweepResult{}, nil
	}
	cutoff := s.Clock.Now().Add(-OrphanAge)
	var old []blob.Entry
	res := &SweepResult{}
	if err := l.List(ctx, func(e blob.Entry) error {
		res.Scanned++
		if e.ModTime.Before(cutoff) {
			old = append(old, e)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if len(old) == 0 {
		return res, nil
	}
	// Read the referenced keys after listing, so a row committed meanwhile
	// protects its file.
	known := map[string]bool{}
	rows, err := s.DB.R.QueryContext(ctx, `SELECT storage_key, coalesce(thumb_key, '') FROM attachments`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k, tk string
		if err := rows.Scan(&k, &tk); err != nil {
			return nil, err
		}
		known[k], known[tk] = true, true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var errs []error
	for _, e := range old {
		if e.Key != "" && known[e.Key] {
			continue
		}
		res.Orphans = append(res.Orphans, e.Name)
		if dryRun {
			continue
		}
		if err := l.Remove(ctx, e); err != nil {
			errs = append(errs, err)
			continue
		}
		res.Removed++
	}
	if len(res.Orphans) > 0 {
		s.Log.InfoContext(ctx, "attachments.orphans", "found", len(res.Orphans), "removed", res.Removed, "dry_run", dryRun)
	}
	if len(errs) > 0 {
		return res, fmt.Errorf("sweep blobs: %w", errors.Join(errs...))
	}
	return res, nil
}

// Purge removes deleted attachments and uploads left unlinked for longer than
// UnattachedTTL. Expired uploads are first marked deleted in one conditional
// statement, so an upload being linked at the same moment is never purged
// (linking requires deleted_at IS NULL). Then blobs are removed before rows,
// so a failure is retried on the next run and never leaves a row without
// bytes.
func (s *Service) Purge(ctx context.Context) error {
	now := s.Clock.Now()
	if err := s.purgeUploadLinks(ctx, now); err != nil {
		return err
	}
	if _, err := s.DB.W.ExecContext(ctx, `UPDATE attachments SET deleted_at = ? WHERE item_id IS NULL AND deleted_at IS NULL AND created_at < ?`,
		domain.MS(now), domain.MS(now.Add(-UnattachedTTL))); err != nil {
		return err
	}
	list, err := store.Query(ctx, s.DB.R, scan, `SELECT `+cols+` FROM attachments a WHERE a.deleted_at IS NOT NULL LIMIT 500`)
	if err != nil {
		return err
	}
	var errs []error
	for _, a := range list {
		if err := s.Blobs.Delete(ctx, a.storageKey); err != nil {
			errs = append(errs, err)
			continue
		}
		if a.thumbKey != "" {
			if err := s.Blobs.Delete(ctx, a.thumbKey); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		if _, err := s.DB.W.ExecContext(ctx, `DELETE FROM attachments WHERE id = ? AND deleted_at IS NOT NULL`, a.ID); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("purge attachments: %w", errors.Join(errs...))
	}
	return nil
}
