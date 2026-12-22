package httpapi

import (
	"context"
	"net/http"

	"github.com/aurimasniekis/go-orbit/internal/api"
	"github.com/aurimasniekis/go-orbit/internal/auth"
	"github.com/aurimasniekis/go-orbit/internal/rules"
)

// Pulse exposes Pulse inbound rules, the event log, dry runs and the
// integration status. Fields may be nil when only the OpenAPI document is
// generated.
type Pulse struct {
	Rules  *rules.Service
	Log    *rules.Log
	Status *rules.StatusSource
}

type ruleOut struct {
	ETag string `header:"ETag"`
	Body *rules.Rule
}

func ruleResult(r *rules.Rule, err error) (*ruleOut, error) {
	if err != nil {
		return nil, err
	}
	return &ruleOut{ETag: api.ETag(r.Revision), Body: r}, nil
}

const ruleDoc = "A Pulse rule subscribes to a subject filter (e.g. evt.github.>) and, for each event whose when expression is true, " +
	"creates an item (create_item) or changes one (update_item) for you, with source pulse; new items land in the Inbox unless triaged " +
	"is set. Expressions are expr-lang over {subject, tokens, type, source, id, time, payload} with helpers default, json, parseTime, " +
	"formatTime, unix, truncate and slug (docs/contracts/pulse.md). "

// Register adds the operations.
func (h *Pulse) Register(a *api.API) {
	tags := []string{"Pulse"}
	api.Register(a, api.Op{ID: "list-pulse-rules", Method: http.MethodGet, Path: "/pulse/rules", Summary: "List Pulse rules",
		Description: ruleDoc + "Lists your rules, oldest first.",
		Tags:        tags, Permission: auth.PermAutomate, MCP: api.MCPRead},
		func(ctx context.Context, _ *struct{}) (*itemsBody[rules.Rule], error) { return wrap(h.Rules.List(ctx)) })

	type idIn struct {
		ID string `path:"id" maxLength:"64" doc:"Rule id (rul_…)."`
	}
	api.Register(a, api.Op{ID: "get-pulse-rule", Method: http.MethodGet, Path: "/pulse/rules/{id}", Summary: "Get a Pulse rule",
		Description: "Returns one of your rules with its expressions and the durable consumer name its subject uses.",
		Tags:        tags, Permission: auth.PermAutomate, MCP: api.MCPRead},
		func(ctx context.Context, in *idIn) (*ruleOut, error) { return ruleResult(h.Rules.Get(ctx, in.ID)) })

	type createIn struct{ Body rules.RuleInput }
	api.Register(a, api.Op{ID: "create-pulse-rule", Method: http.MethodPost, Path: "/pulse/rules", Summary: "Create a Pulse rule",
		Description: ruleDoc + "Every expression is compiled now: an invalid one is 422 invalid_expression with expressions " +
			"[{field, message, position}] (position in UTF-16 code units). The subject must not match evt.orbit.>. Try a rule first with " +
			"dry_run_pulse_rule.",
		Tags: tags, Permission: auth.PermAutomate, Status: http.StatusCreated, MCP: api.MCPWrite},
		func(ctx context.Context, in *createIn) (*ruleOut, error) {
			return ruleResult(h.Rules.Create(ctx, in.Body))
		})

	type putIn struct {
		ID string `path:"id" maxLength:"64" doc:"Rule id (rul_…)."`
		api.IfMatch
		Body rules.RuleInput
	}
	api.Register(a, api.Op{ID: "update-pulse-rule", Method: http.MethodPut, Path: "/pulse/rules/{id}", Summary: "Replace a Pulse rule",
		Description: "Replaces the whole rule (send every field; enabled defaults to true). Expressions are compiled as on create. " +
			"Send the revision as If-Match, quoted or not (r3 or \"r3\"), or * to overwrite. A changed subject moves the rule to another durable consumer, which starts with new events.",
		Tags: tags, Permission: auth.PermAutomate, MCP: api.MCPWrite},
		func(ctx context.Context, in *putIn) (*ruleOut, error) {
			rev, err := in.Revision(true)
			if err != nil {
				return nil, err
			}
			return ruleResult(h.Rules.Update(ctx, in.ID, rev, in.Body))
		})

	type delIn struct {
		ID string `path:"id" maxLength:"64" doc:"Rule id (rul_…)."`
		api.IfMatch
	}
	api.Register(a, api.Op{ID: "delete-pulse-rule", Method: http.MethodDelete, Path: "/pulse/rules/{id}", Summary: "Delete a Pulse rule",
		Description: "Deletes the rule. Items it created stay; its event log entries stay until pruned. If-Match optional.",
		Tags:        tags, Permission: auth.PermAutomate, Status: http.StatusNoContent, MCP: api.MCPDestructive},
		func(ctx context.Context, in *delIn) (*struct{}, error) {
			rev, err := in.Revision(false)
			if err != nil {
				return nil, err
			}
			return nil, h.Rules.Delete(ctx, in.ID, rev)
		})

	type dryIn struct{ Body rules.DryRunInput }
	type dryOut struct{ Body *rules.DryRunResult }
	api.Register(a, api.Op{ID: "dry-run-pulse-rule", Method: http.MethodPost, Path: "/pulse/rules/dry-run", Summary: "Try a Pulse rule on an event",
		Description: "Runs a saved rule (rule_id) or a draft (rule) against a pasted event ({subject, id, type, source, time, payload}) or " +
			"an event from the log (event_log_id) and returns whether the subject matches, the when result, each field's value or error " +
			"(with position), the target found, and the item that would be created or updated. Writes nothing.",
		Tags: tags, Permission: auth.PermAutomate, MCP: api.MCPRead},
		func(ctx context.Context, in *dryIn) (*dryOut, error) {
			r, err := h.Rules.DryRun(ctx, h.Log, in.Body)
			if err != nil {
				return nil, err
			}
			return &dryOut{Body: r}, nil
		})

	type logIn struct {
		api.PageParams
		RuleID  string `query:"rule_id" maxLength:"64" doc:"Only events handled by this rule."`
		Outcome string `query:"outcome" enum:"matched,skipped,error,duplicate," doc:"Only events with this outcome."`
	}
	type logOut struct{ Body api.Page[rules.LogEntry] }
	api.Register(a, api.Op{ID: "list-pulse-events", Method: http.MethodGet, Path: "/pulse/events", Summary: "List received Pulse events",
		Description: "Events your rules received, newest first, one entry per event and rule: outcome matched, skipped (when false or no " +
			"target), error (not retried) or duplicate (a redelivery), the item created or updated, and the error. Bounded to the newest " +
			"events.pulse.log_keep entries. New entries arrive on GET /watch as kind pulse_event.",
		Tags: tags, Permission: auth.PermAutomate, MCP: api.MCPRead},
		func(ctx context.Context, in *logIn) (*logOut, error) {
			list, next, err := h.Log.List(ctx, rules.LogParams{RuleID: in.RuleID, Outcome: in.Outcome, Cursor: in.Cursor, Limit: in.NormalizeLimit()})
			if err != nil {
				return nil, err
			}
			return &logOut{Body: api.Page[rules.LogEntry]{Items: list, NextCursor: next}}, nil
		})
	type evIn struct {
		ID string `path:"id" maxLength:"64" doc:"Event log id (pev_…)."`
	}
	type evOut struct{ Body *rules.LogEntryDetail }
	api.Register(a, api.Op{ID: "get-pulse-event", Method: http.MethodGet, Path: "/pulse/events/{id}", Summary: "Get a received Pulse event",
		Description: "One event log entry with the stored payload (truncated to events.pulse.log_payload_bytes).",
		Tags:        tags, Permission: auth.PermAutomate, MCP: api.MCPRead},
		func(ctx context.Context, in *evIn) (*evOut, error) {
			d, err := h.Log.Get(ctx, in.ID)
			if err != nil {
				return nil, err
			}
			return &evOut{Body: d}, nil
		})

	type statusOut struct{ Body *rules.PulseIntegration }
	api.Register(a, api.Op{ID: "get-pulse-status", Method: http.MethodGet, Path: "/pulse/status", Summary: "Pulse status",
		Description: "Whether Pulse is enabled and connected, the server host, the client name, the last error (redacted), each durable " +
			"consumer with its filter, grant name and lag, and outbox counts. Never contains credentials.",
		Tags: tags, Permission: auth.PermAutomate, MCP: api.MCPRead},
		func(ctx context.Context, _ *struct{}) (*statusOut, error) {
			st, err := h.Status.Status(ctx)
			if err != nil {
				return nil, err
			}
			return &statusOut{Body: st}, nil
		})
}
