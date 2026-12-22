package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"

	"github.com/aurimasniekis/go-orbit/internal/api"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/items"
	"github.com/aurimasniekis/go-orbit/internal/parse"
	"github.com/aurimasniekis/go-orbit/internal/views"
)

// Items exposes the item service. Fields may be nil when only the OpenAPI
// document is generated.
type Items struct {
	Svc   *items.Service
	Views *views.Service
}

type itemOut struct {
	ETag string `header:"ETag"`
	Body *items.Item
}

func itemResult(it *items.Item, err error) (*itemOut, error) {
	if err != nil {
		return nil, err
	}
	return &itemOut{ETag: api.ETag(it.Revision), Body: it}, nil
}

type itemPath struct {
	ID string `path:"id" maxLength:"64" doc:"Item id (itm_…)."`
}

type itemMatchPath struct {
	ID string `path:"id" maxLength:"64" doc:"Item id (itm_…)."`
	api.IfMatch
}

const filterDoc = `Filter expression (expr-lang syntax translated to SQL). Fields: title, body, status (open|in_progress|done|archived), ` +
	`source (user|mcp|pulse|telegram|api), visibility (private|household), owner, created_at, updated_at, due_at, start_at, end_at, ` +
	`completed_at, triaged_at, labels.<key>, tags and mentions (use "x" in tags), has_attachments, has_place, has_reminders, all_day. ` +
	`Operators: == != < <= > >= && || ! in, not in, contains, startsWith, endsWith, nil. Functions: now(), today(), me(), ` +
	`minutes(n), hours(n), days(n), weeks(n); dates compare with RFC 3339 or YYYY-MM-DD strings. ` +
	`Example: status != "done" && labels.project == "home" && due_at < today() + days(7).`

const idempotencyDoc = "Send an Idempotency-Key header (MCP: idempotency_key) to make retries safe: the same key from the same user or " +
	"token within 24 hours returns the item it created (200 with Idempotent-Replayed: true) instead of a new one (201); the same key with " +
	"a different request is 409 idempotency_key_reused."

// IdempotencyHeader is embedded in create inputs (exported so huma reads it).
type IdempotencyHeader struct {
	IdempotencyKey string `header:"Idempotency-Key" maxLength:"255" doc:"Client-chosen key (1-255 printable ASCII characters) that makes this create idempotent for 24 hours."`
}

// options returns the create options carrying the key and the request's
// fingerprint (operation and body).
func (in IdempotencyHeader) options(op string, body any) (items.CreateOptions, error) {
	k := in.IdempotencyKey
	if k == "" {
		return items.CreateOptions{}, nil
	}
	for _, r := range k {
		if r < 0x21 || r > 0x7e {
			return items.CreateOptions{}, api.Invalid("invalid Idempotency-Key header",
				api.Field("header.Idempotency-Key", "must be 1-255 printable ASCII characters without spaces"))
		}
	}
	b, err := json.Marshal(body)
	if err != nil {
		return items.CreateOptions{}, err
	}
	sum := sha256.Sum256(append([]byte(op+"\n"), b...))
	return items.CreateOptions{Idempotency: &items.Idempotency{Key: k, Hash: hex.EncodeToString(sum[:])}}, nil
}

type createOut struct {
	Status   int
	ETag     string `header:"ETag"`
	Replayed string `header:"Idempotent-Replayed" doc:"true when an Idempotency-Key was replayed and the original item is returned."`
	Body     *items.Item
}

// createResult answers 201 for a new item and 200 for a replayed key.
func createResult(it *items.Item, err error) func(o items.CreateOptions) (*createOut, error) {
	return func(o items.CreateOptions) (*createOut, error) {
		if err != nil {
			return nil, err
		}
		out := &createOut{Status: http.StatusCreated, ETag: api.ETag(it.Revision), Body: it}
		if o.Idempotency != nil && o.Idempotency.Replayed {
			out.Status, out.Replayed = http.StatusOK, "true"
		}
		return out, nil
	}
}

// Register adds the item operations.
func (h *Items) Register(a *api.API) {
	tags := []string{"Items"}
	type listIn struct {
		api.PageParams
		Filter string `query:"filter" maxLength:"2000" doc:"Filter expression; see the operation description."`
		Q      string `query:"q" maxLength:"200" doc:"Full-text search over title and notes; every word must match (prefix match)."`
		View   string `query:"view" maxLength:"64" doc:"View id or slug (inbox, today, upcoming, anytime or a custom view): applies its filter and, unless sort is given, its sort."`
		Folder string `query:"folder" maxLength:"64" doc:"View folder id (vfd_…): items matching any view in this folder or its subfolders (at most 50 views), each listed once. Each view's filter is read as yours (me() is you). Not with view; the default sort is created_at:desc."`
		Near   string `query:"near" maxLength:"100" doc:"lat,lng,radius_m: only items with a place within the radius (at most 100000 m); sorted nearest first unless sort is given."`
		Sort   string `query:"sort" maxLength:"64" doc:"field:asc|desc. Fields: created_at, updated_at, due_at, start_at, title, sort_key, labels.<key>, distance (with near), relevance (with q; best match first, title matches weigh more). Default: relevance with q, else the view's sort, else distance with near, else created_at:desc."`
	}
	type listOut struct {
		Body api.Page[items.Item]
	}
	api.Register(a, api.Op{ID: "list-items", Method: http.MethodGet, Path: "/items", Summary: "Find items",
		Description: "Searches the items you can see (yours and household items). Combine filter, q (full-text), view (or folder: every view in a view folder) and near; results are paged with " +
			"cursor/next_cursor. Use view=inbox for untriaged items, view=today for what is due or overdue. " + filterDoc,
		Tags: tags, Permission: auth.PermItemsRead, MCP: api.MCPRead, MCPName: "find_items"},
		func(ctx context.Context, in *listIn) (*listOut, error) {
			p := items.ListParams{Filter: in.Filter, Q: in.Q, Sort: in.Sort, Cursor: in.Cursor, Limit: in.NormalizeLimit()}
			if p.Sort == "" && items.FTSQuery(in.Q) != "" {
				p.Sort = "relevance:desc" // a search ranks by relevance unless a sort is given
			}
			if in.View != "" && in.Folder != "" {
				return nil, api.Invalid("view and folder cannot be combined",
					api.Field("folder", "use either view or folder"))
			}
			if in.Folder != "" {
				filters, err := h.Views.FolderFilters(ctx, in.Folder)
				if err != nil {
					return nil, err
				}
				p.AnyOf, p.UseAnyOf = filters, true
			}
			if in.View != "" {
				v, err := h.Views.Get(ctx, in.View)
				if err != nil {
					return nil, err
				}
				p.ViewFilter = v.Filter
				if p.Sort == "" {
					p.Sort = v.Sort
				}
			}
			if in.Near != "" {
				n, err := items.ParseNear(in.Near)
				if err != nil {
					return nil, err
				}
				p.Near = n
			}
			list, next, err := h.Svc.List(ctx, p)
			if err != nil {
				return nil, err
			}
			return &listOut{Body: api.Page[items.Item]{Items: list, NextCursor: next}}, nil
		})

	type createIn struct {
		IdempotencyHeader
		Body items.CreateItemInput
	}
	api.Register(a, api.Op{ID: "create-item", Method: http.MethodPost, Path: "/items", Summary: "Create an item",
		Description: "Creates a task, note, reminder, idea or link with structured fields. Prefer capture for free text. Items created through MCP or " +
			"the API land in the Inbox (untriaged); browser-created items are triaged. Labels are key=value custom fields (new keys are created " +
			"automatically; read orbit://label-keys for existing keys and values). attachment_ids links files uploaded earlier with attach. " +
			idempotencyDoc,
		Tags: tags, Permission: auth.PermItemsWrite, Status: http.StatusCreated, MCP: api.MCPWrite},
		func(ctx context.Context, in *createIn) (*createOut, error) {
			o, err := in.options("create-item", in.Body)
			if err != nil {
				return nil, err
			}
			return createResult(h.Svc.Create(ctx, in.Body, o))(o)
		})

	type captureIn struct {
		IdempotencyHeader
		Body items.CaptureItemInput
	}
	api.Register(a, api.Op{ID: "capture-item", Method: http.MethodPost, Path: "/items/capture", Summary: "Capture an item from free text",
		Description: "The quickest way to save something. The first line becomes the title and the rest Markdown notes. Inline tokens are extracted " +
			"and removed from the title: key=value (or key=\"two words\") sets a label, #tag adds a tag, @handle mentions a person; URLs are kept. " +
			"Example: \"Fix leaky faucet #plumbing urgency=high @partner\". Items captured through MCP or the API land in the Inbox (untriaged) " +
			"for the user to triage; captures from the browser are triaged. " + idempotencyDoc,
		Tags: tags, Permission: auth.PermItemsWrite, Status: http.StatusCreated, MCP: api.MCPWrite, MCPName: "capture"},
		func(ctx context.Context, in *captureIn) (*createOut, error) {
			o, err := in.options("capture-item", in.Body)
			if err != nil {
				return nil, err
			}
			return createResult(h.Svc.Capture(ctx, in.Body, o))(o)
		})

	type parseIn struct {
		Body struct {
			Text string `json:"text" maxLength:"20000" doc:"Text to tokenise."`
		}
	}
	type parseOut struct{ Body parse.ParseResult }
	api.Register(a, api.Op{ID: "parse-text", Method: http.MethodPost, Path: "/items/parse", Summary: "Preview how capture reads text",
		Description: "Tokenises text exactly as capture does and returns the title, notes, labels, tags, mentions, URLs and token offsets " +
			"(UTF-16 code units) without creating anything.",
		Tags: tags, Permission: auth.PermItemsRead, MCP: api.MCPRead},
		func(_ context.Context, in *parseIn) (*parseOut, error) {
			return &parseOut{Body: parse.Parse(in.Body.Text)}, nil
		})

	api.Register(a, api.Op{ID: "get-item", Method: http.MethodGet, Path: "/items/{id}", Summary: "Get an item",
		Description: "Returns one item with its labels, tags, dates, place and attachments. The ETag is its revision for If-Match.",
		Tags:        tags, Permission: auth.PermItemsRead, MCP: api.MCPRead},
		func(ctx context.Context, in *itemPath) (*itemOut, error) { return itemResult(h.Svc.Get(ctx, in.ID)) })

	type patchIn struct {
		ID string `path:"id" maxLength:"64" doc:"Item id (itm_…)."`
		api.IfMatch
		Body items.PatchItemInput
	}
	api.Register(a, api.Op{ID: "update-item", Method: http.MethodPatch, Path: "/items/{id}", Summary: "Change an item",
		Description: "Changes only the fields you send. labels/tags/mentions replace the whole set; set_labels/unset_labels and add_tags/remove_tags " +
			"change parts. Send null for due_at, start_at, end_at or place to clear it. status done completes the item. Send the revision as If-Match, " +
			"quoted or not (r3 or \"r3\"), or * to overwrite.",
		Tags: tags, Permission: auth.PermItemsWrite, MCP: api.MCPWrite},
		func(ctx context.Context, in *patchIn) (*itemOut, error) {
			rev, err := in.Revision(true)
			if err != nil {
				return nil, err
			}
			return itemResult(h.Svc.Update(ctx, in.ID, rev, in.Body))
		})

	api.Register(a, api.Op{ID: "complete-item", Method: http.MethodPost, Path: "/items/{id}/complete", Summary: "Mark an item done",
		Description: "Sets status to done and records completed_at. Same as update-item with status done.",
		Tags:        tags, Permission: auth.PermItemsWrite, MCP: api.MCPWrite},
		func(ctx context.Context, in *itemMatchPath) (*itemOut, error) {
			rev, err := in.Revision(false)
			if err != nil {
				return nil, err
			}
			done := "done"
			return itemResult(h.Svc.Update(ctx, in.ID, rev, items.PatchItemInput{Status: &done}))
		})

	api.Register(a, api.Op{ID: "reopen-item", Method: http.MethodPost, Path: "/items/{id}/reopen", Summary: "Reopen a done or archived item",
		Description: "Sets status back to open and clears completed_at; reminders that have not fired are re-armed (same as update-item with " +
			"status open). An open or in-progress item is returned unchanged.",
		Tags: tags, Permission: auth.PermItemsWrite, MCP: api.MCPWrite},
		func(ctx context.Context, in *itemMatchPath) (*itemOut, error) {
			rev, err := in.Revision(false)
			if err != nil {
				return nil, err
			}
			return itemResult(h.Svc.Reopen(ctx, in.ID, rev))
		})

	api.Register(a, api.Op{ID: "triage-item", Method: http.MethodPost, Path: "/items/{id}/triage", Summary: "Triage an item",
		Description: "Marks the item reviewed so it leaves the Inbox. Already triaged items are unchanged.",
		Tags:        tags, Permission: auth.PermItemsWrite, MCP: api.MCPWrite},
		func(ctx context.Context, in *itemMatchPath) (*itemOut, error) {
			rev, err := in.Revision(false)
			if err != nil {
				return nil, err
			}
			return itemResult(h.Svc.Triage(ctx, in.ID, rev))
		})

	api.Register(a, api.Op{ID: "delete-item", Method: http.MethodDelete, Path: "/items/{id}", Summary: "Delete an item (move it to the trash)",
		Description: "Moves the item to its owner's trash. It disappears from lists, search, views, counts, reminders and calendars, and people " +
			"it was shared with lose access; restore-item brings it back as it was. Items in the trash are deleted for good, with their " +
			"attachments, after trash.retention (30 days by default), or at once with delete-forever or empty-trash. An item already in the " +
			"trash is 409 item_trashed. Prefer completing (status done) or archiving (status archived).",
		Tags: tags, Permission: auth.PermItemsWrite, Status: http.StatusNoContent, MCP: api.MCPDestructive},
		func(ctx context.Context, in *itemMatchPath) (*struct{}, error) {
			rev, err := in.Revision(false)
			if err != nil {
				return nil, err
			}
			return nil, h.Svc.Delete(ctx, in.ID, rev)
		})

	h.registerTrash(a)
}

// registerTrash adds the trash operations. Only an item's owner sees it in
// the trash and can restore or delete it.
func (h *Items) registerTrash(a *api.API) {
	tags := []string{"Trash"}
	type listIn struct {
		api.PageParams
	}
	type listOut struct {
		Body struct {
			api.Page[items.Item]
			items.TrashCounts
		}
	}
	api.Register(a, api.Op{ID: "list-trash", Method: http.MethodGet, Path: "/trash", Summary: "List the items in your trash",
		Description: "The trashed items you own or deleted yourself, most recently deleted first, with trashed_at and purge_at (when the item " +
			"is deleted for good). Items in the trash appear nowhere else except get-item.",
		Tags: tags, Permission: auth.PermItemsRead, MCP: api.MCPRead},
		func(ctx context.Context, in *listIn) (*listOut, error) {
			list, next, counts, err := h.Svc.ListTrash(ctx, in.Cursor, in.NormalizeLimit())
			if err != nil {
				return nil, err
			}
			out := &listOut{}
			out.Body.Page = api.Page[items.Item]{Items: list, NextCursor: next}
			out.Body.TrashCounts = counts
			return out, nil
		})

	api.Register(a, api.Op{ID: "restore-item", Method: http.MethodPost, Path: "/items/{id}/restore", Summary: "Restore an item from the trash",
		Description: "Puts a trashed item back exactly as it was. Its owner and whoever deleted it can restore it. Reminders whose time passed " +
			"while it was in the trash are marked fired without a notification. An item that is not in the trash is 409 item_not_trashed.",
		Tags: tags, Permission: auth.PermItemsWrite, MCP: api.MCPWrite},
		func(ctx context.Context, in *itemMatchPath) (*itemOut, error) {
			rev, err := in.Revision(false)
			if err != nil {
				return nil, err
			}
			return itemResult(h.Svc.Restore(ctx, in.ID, rev))
		})

	api.Register(a, api.Op{ID: "delete-forever", Method: http.MethodDelete, Path: "/trash/{id}", Summary: "Delete a trashed item for good",
		Description: "Permanently deletes one of your own trashed items and its attachments. Only the owner can, not whoever deleted it. It cannot be undone. An item that is not in the " +
			"trash is 409 item_not_trashed: delete it (delete-item) first.",
		Tags: tags, Permission: auth.PermItemsWrite, Status: http.StatusNoContent, MCP: api.MCPDestructive},
		func(ctx context.Context, in *itemMatchPath) (*struct{}, error) {
			rev, err := in.Revision(false)
			if err != nil {
				return nil, err
			}
			return nil, h.Svc.DeleteForever(ctx, in.ID, rev)
		})

	type emptyOut struct {
		Body struct {
			Deleted int `json:"deleted" doc:"How many items were deleted for good."`
		}
	}
	api.Register(a, api.Op{ID: "empty-trash", Method: http.MethodDelete, Path: "/trash", Summary: "Empty your trash",
		Description: "Permanently deletes every item in your trash, with their attachments. It cannot be undone.",
		Tags:        tags, Permission: auth.PermItemsWrite, MCP: api.MCPDestructive},
		func(ctx context.Context, _ *struct{}) (*emptyOut, error) {
			n, err := h.Svc.EmptyTrash(ctx)
			if err != nil {
				return nil, err
			}
			out := &emptyOut{}
			out.Body.Deleted = n
			return out, nil
		})
}
