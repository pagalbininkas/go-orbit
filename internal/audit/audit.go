// Package audit records security-relevant and state-changing operations.
// Entries are append-only; details are redacted and bounded. Token values and
// other secrets are never written.
package audit

import (
	"context"
	"maps"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/obs"
	"github.com/aurimasniekis/go-orbit/internal/platform/ids"
	"github.com/aurimasniekis/go-orbit/internal/platform/reqmeta"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// Outcomes.
const (
	Success = "success"
	Denied  = "denied"
	Failed  = "failure"
)

// Entry is one audit record.
type Entry struct {
	Action     string
	TargetKind string
	TargetID   string
	Outcome    string
	// Actor overrides the principal on the context (e.g. failed sign-in for a username).
	ActorID   string
	ActorKind string
	Details   map[string]any
}

const maxDetailsBytes = 8 << 10

// Actor identifies who performed an action.
type Actor struct {
	ID      string
	Kind    string // anonymous | user | token | system
	TokenID string
	// ClientID is the OAuth client of an OAuth access token; entries by such
	// an actor record it as details.client_id.
	ClientID string
}

type actorKey struct{}

// WithActor stores the acting identity (set by the auth middleware).
func WithActor(ctx context.Context, a Actor) context.Context {
	return context.WithValue(ctx, actorKey{}, a)
}

// ActorFrom returns the actor on ctx, or anonymous.
func ActorFrom(ctx context.Context) Actor {
	if a, ok := ctx.Value(actorKey{}).(Actor); ok {
		return a
	}
	return Actor{ID: "anonymous", Kind: "anonymous"}
}

type viaKey struct{}

// WithVia marks the channel a request arrived through (http, mcp, cli, system, pulse,
// telegram).
func WithVia(ctx context.Context, via string) context.Context {
	return context.WithValue(ctx, viaKey{}, via)
}

// Via returns the request channel, default http.
func Via(ctx context.Context) string {
	if v, ok := ctx.Value(viaKey{}).(string); ok && v != "" {
		return v
	}
	return "http"
}

// Record writes an entry using the principal and request metadata on ctx.
// Pass the change's transaction so the audit row commits atomically with it.
// For API-token callers it records that interactive steps (2FA,
// re-authentication) were skipped.
func Record(ctx context.Context, ex store.Execer, now time.Time, e Entry) error {
	a := ActorFrom(ctx)
	m := reqmeta.From(ctx)
	if e.Outcome == "" {
		e.Outcome = Success
	}
	actorID, actorKind := a.ID, a.Kind
	if e.ActorID != "" {
		actorID, actorKind = e.ActorID, e.ActorKind
	}
	if a.ClientID != "" && e.ActorID == "" {
		if _, ok := e.Details["client_id"]; !ok {
			d := maps.Clone(e.Details)
			if d == nil {
				d = map[string]any{}
			}
			d["client_id"] = a.ClientID
			e.Details = d
		}
	}
	details := "{}"
	if len(e.Details) > 0 {
		if b, err := obs.RedactJSON(e.Details); err == nil {
			details = string(b)
		}
		if len(details) > maxDetailsBytes {
			details = `{"truncated":true}`
		}
	}
	skipped := 0
	if a.Kind == "token" {
		skipped = 1
	}
	_, err := ex.ExecContext(ctx, `INSERT INTO audit_log(id, at, actor_id, actor_kind, token_id, via, action, target_kind, target_id,
		outcome, interactive_skipped, ip, user_agent, request_id, details) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ids.NewAt(ids.Audit, now), now.UnixMilli(), actorID, actorKind, nullable(a.TokenID), Via(ctx), e.Action,
		nullable(e.TargetKind), nullable(e.TargetID), e.Outcome, skipped, nullable(m.IP), nullable(m.UserAgent),
		nullable(obs.RequestID(ctx)), details)
	return err
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
