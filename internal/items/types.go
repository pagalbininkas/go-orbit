package items

import (
	"context"
	"encoding/json"
	"reflect"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/aurimasniekis/go-orbit/internal/attachments"
	"github.com/aurimasniekis/go-orbit/internal/links"
	"github.com/aurimasniekis/go-orbit/internal/reminders"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// Place is where an item happens.
type Place struct {
	Name    string   `json:"name,omitempty" maxLength:"200"`
	Address string   `json:"address,omitempty" maxLength:"500"`
	Lat     *float64 `json:"lat,omitempty" minimum:"-90" maximum:"90"`
	Lng     *float64 `json:"lng,omitempty" minimum:"-180" maximum:"180"`
}

type placeFields Place

// Schema renders Place inline and nullable (null means "no place").
func (Place) Schema(r huma.Registry) *huma.Schema {
	s := huma.SchemaFromType(r, reflect.TypeFor[placeFields]())
	s.Nullable = true
	s.Description = "Name, address and coordinates; null when the item has no place."
	return s
}

// Nullable is a PATCH field that distinguishes "absent" (no change) from
// null (clear) and a value (set).
type Nullable[T any] struct {
	Set   bool
	Null  bool
	Value T
}

// UnmarshalJSON implements json.Unmarshaler.
func (n *Nullable[T]) UnmarshalJSON(b []byte) error {
	n.Set = true
	if string(b) == "null" {
		n.Null = true
		return nil
	}
	return json.Unmarshal(b, &n.Value)
}

// MarshalJSON implements json.Marshaler.
func (n Nullable[T]) MarshalJSON() ([]byte, error) {
	if !n.Set || n.Null {
		return []byte("null"), nil
	}
	return json.Marshal(n.Value)
}

// IsZero reports an absent field (omitzero).
func (n Nullable[T]) IsZero() bool { return !n.Set }

// Schema is T's schema made nullable.
func (Nullable[T]) Schema(r huma.Registry) *huma.Schema {
	s := *r.Schema(reflect.TypeFor[T](), true, "")
	s.Nullable = true
	return &s
}

// Item is one captured thing: a task, reminder, note, idea or link.
type Item struct {
	ID            string                   `json:"id"`
	OwnerID       string                   `json:"owner_id"`
	Title         string                   `json:"title"`
	BodyMD        string                   `json:"body_md"`
	Status        string                   `json:"status" enum:"open,in_progress,done,archived"`
	Labels        map[string]string        `json:"labels"`
	Tags          []string                 `json:"tags"`
	Mentions      []string                 `json:"mentions"`
	DueAt         *time.Time               `json:"due_at" nullable:"true"`
	StartAt       *time.Time               `json:"start_at" nullable:"true"`
	EndAt         *time.Time               `json:"end_at" nullable:"true"`
	AllDay        bool                     `json:"all_day"`
	Place         *Place                   `json:"place"`
	Source        string                   `json:"source" enum:"user,mcp,pulse,telegram,api"`
	SourceMeta    map[string]any           `json:"source_meta"`
	SourceEventID string                   `json:"source_event_id,omitempty" doc:"Event that created the item (Pulse), its idempotency key."`
	TriagedAt     *time.Time               `json:"triaged_at" nullable:"true" doc:"Null while the item waits in the Inbox."`
	CompletedAt   *time.Time               `json:"completed_at" nullable:"true"`
	Visibility    string                   `json:"visibility" enum:"private,household"`
	SortKey       string                   `json:"sort_key" doc:"Manual order key (lexicographic) for drag and drop."`
	Attachments   []attachments.Attachment `json:"attachments"`
	Reminders     []reminders.Reminder     `json:"reminders" doc:"The item's reminders, oldest first."`
	Calendar      *ItemCalendar            `json:"calendar"`
	Links         []links.ItemLink         `json:"links" doc:"URLs in the title and notes (up to 10) with their cached previews; reading an item never fetches. POST /links/preview fills the cache."`
	TrashedAt     *time.Time               `json:"trashed_at" nullable:"true" doc:"When the item was moved to the trash; null otherwise. Only its owner and whoever deleted it see a trashed item (get-item, list-trash); restore-item puts it back."`
	TrashedBy     string                   `json:"trashed_by,omitempty" doc:"User who moved the item to the trash."`
	PurgeAt       *time.Time               `json:"purge_at,omitempty" doc:"When a trashed item is deleted for good (trash.retention after trashed_at)."`
	CreatedAt     time.Time                `json:"created_at"`
	UpdatedAt     time.Time                `json:"updated_at"`
	Revision      int64                    `json:"revision"`
}

// CreateItemInput holds the writable fields of a new item.
type CreateItemInput struct {
	Title         string                    `json:"title" minLength:"1" maxLength:"500" doc:"One line."`
	BodyMD        string                    `json:"body_md,omitempty" maxLength:"100000" doc:"Markdown notes."`
	Status        string                    `json:"status,omitempty" enum:"open,in_progress,done,archived," doc:"Defaults to open."`
	Labels        map[string]string         `json:"labels,omitempty" doc:"key -> value. Keys: lowercase letters, digits and _, starting with a letter (max 32). Values up to 200 characters. New keys are created automatically."`
	Tags          []string                  `json:"tags,omitempty" maxItems:"50" doc:"Tags without #: lowercase letters, digits, _ and -."`
	Mentions      []string                  `json:"mentions,omitempty" maxItems:"50" doc:"Person handles without @."`
	DueAt         *time.Time                `json:"due_at,omitempty"`
	StartAt       *time.Time                `json:"start_at,omitempty"`
	EndAt         *time.Time                `json:"end_at,omitempty"`
	AllDay        bool                      `json:"all_day,omitempty" doc:"Dates without a time of day."`
	Place         *Place                    `json:"place,omitempty"`
	SourceMeta    map[string]any            `json:"source_meta,omitempty" doc:"Free-form provenance, e.g. {\"agent\": \"claude\"}."`
	Visibility    string                    `json:"visibility,omitempty" enum:"private,household," doc:"private (default) or household (every user sees it)."`
	SortKey       string                    `json:"sort_key,omitempty" maxLength:"64"`
	AttachmentIDs []string                  `json:"attachment_ids,omitempty" maxItems:"20" doc:"Your unlinked uploads to attach."`
	Reminders     []reminders.ReminderInput `json:"reminders,omitempty" maxItems:"20" doc:"Reminders: each an absolute at, or an offset (e.g. -15m) from due_at or start_at."`
}

// CreateOptions are set by in-process callers only (never from HTTP).
type CreateOptions struct {
	// Source overrides the derived source; honoured for the system principal.
	Source string
	// SourceEventID makes creation idempotent; honoured for the system principal.
	SourceEventID string
	// OwnerID is required for the system principal.
	OwnerID string
	// Triaged creates the item already triaged (out of the Inbox); honoured
	// for the system principal.
	Triaged bool
	// AfterWrite runs inside the creating transaction, after the item is
	// written, or with existed=true when SourceEventID was already used. An
	// error rolls the whole creation back (Pulse records its event log row
	// atomically with the item this way).
	AfterWrite func(ctx context.Context, tx *store.Tx, now time.Time, itemID string, existed bool) error
	// Idempotency makes a user's or token's create replayable (the
	// Idempotency-Key header); nil for other callers.
	Idempotency *Idempotency
}

// Idempotency is a client's Idempotency-Key with the request's fingerprint.
type Idempotency struct {
	Key string
	// Hash fingerprints the operation and body; the same key with another
	// hash is a conflict.
	Hash string
	// Replayed is set by Create when the key was used before and the original
	// item is returned instead of a new one.
	Replayed bool
}

// PatchItemInput changes only the fields present.
type PatchItemInput struct {
	Title       *string                   `json:"title,omitempty" minLength:"1" maxLength:"500"`
	BodyMD      *string                   `json:"body_md,omitempty" maxLength:"100000"`
	Status      *string                   `json:"status,omitempty" enum:"open,in_progress,done,archived" doc:"done sets completed_at; leaving done clears it."`
	Labels      map[string]string         `json:"labels,omitempty" doc:"Replaces every label ({} removes all)."`
	SetLabels   map[string]string         `json:"set_labels,omitempty" doc:"Adds or changes these labels, keeping the others."`
	UnsetLabels []string                  `json:"unset_labels,omitempty" maxItems:"50" doc:"Removes these label keys."`
	Tags        []string                  `json:"tags,omitempty" maxItems:"50" doc:"Replaces every tag ([] removes all)."`
	AddTags     []string                  `json:"add_tags,omitempty" maxItems:"50"`
	RemoveTags  []string                  `json:"remove_tags,omitempty" maxItems:"50"`
	Mentions    []string                  `json:"mentions,omitempty" maxItems:"50" doc:"Replaces every mention."`
	DueAt       Nullable[time.Time]       `json:"due_at,omitzero" doc:"null clears it."`
	StartAt     Nullable[time.Time]       `json:"start_at,omitzero" doc:"null clears it."`
	EndAt       Nullable[time.Time]       `json:"end_at,omitzero" doc:"null clears it."`
	AllDay      *bool                     `json:"all_day,omitempty"`
	Place       Nullable[Place]           `json:"place,omitzero" doc:"null removes the place."`
	SourceMeta  map[string]any            `json:"source_meta,omitempty" doc:"Replaces the provenance object."`
	Visibility  *string                   `json:"visibility,omitempty" enum:"private,household"`
	SortKey     *string                   `json:"sort_key,omitempty" maxLength:"64"`
	Triaged     *bool                     `json:"triaged,omitempty" doc:"true marks triaged (leaves the Inbox); false moves the item back to the Inbox."`
	Reminders   []reminders.ReminderInput `json:"reminders,omitempty" maxItems:"20" doc:"Replaces the reminders: entries with id keep (and change) that reminder, entries without id are added, unlisted ones are deleted ([] removes all)."`
}

// ItemEvent is the payload of item events. It carries no body text unless
// events.pulse.include_body is true.
type ItemEvent struct {
	ID     string            `json:"id"`
	Title  string            `json:"title"`
	Status string            `json:"status" enum:"open,in_progress,done,archived"`
	Labels map[string]string `json:"labels"`
	Tags   []string          `json:"tags"`
	Source string            `json:"source"`
	DueAt  *time.Time        `json:"due_at,omitempty"`
	BodyMD string            `json:"body_md,omitempty" doc:"The item's notes; only when events.pulse.include_body is true."`
}
