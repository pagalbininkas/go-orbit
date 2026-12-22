package rules

import (
	"context"
	"database/sql"
	"net/url"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/events"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// Status states.
const (
	StateConnected    = "connected"
	StateNotConnected = "not_connected"
)

// OutboxCounts summarises the event outbox.
type OutboxCounts struct {
	Pending   int `json:"pending" doc:"Events waiting to be published."`
	Published int `json:"published" doc:"Published events still kept (events.pulse.retention)."`
	Failed    int `json:"failed" doc:"Events that gave up after events.pulse.max_attempts."`
}

// RuleCounts summarises the rules on this server.
type RuleCounts struct {
	Total   int `json:"total"`
	Enabled int `json:"enabled"`
	// Broken are enabled rules that no longer compile and never run.
	Broken map[string]string `json:"broken,omitempty" doc:"Enabled rules (id -> problem) whose expressions no longer compile; they do not run."`
}

// PulseIntegration is the Pulse integration status. It never contains secrets: the
// server is reported by host only and errors are redacted.
type PulseIntegration struct {
	Enabled     bool             `json:"enabled" doc:"events.pulse.enabled."`
	State       string           `json:"state" enum:"connected,not_connected"`
	Connected   bool             `json:"connected"`
	Server      string           `json:"server,omitempty" doc:"Host of events.pulse.url."`
	ClientName  string           `json:"client_name,omitempty" doc:"Connection name and event source (events.pulse.source)."`
	IncludeBody bool             `json:"include_body" doc:"Item events carry body_md (events.pulse.include_body)."`
	LastError   string           `json:"last_error,omitempty" doc:"Most recent connection, publish or subscribe problem (redacted)."`
	LastErrorAt *time.Time       `json:"last_error_at,omitempty"`
	Consumers   []ConsumerStatus `json:"consumers" doc:"One durable consumer per distinct subject of the enabled rules."`
	Outbox      OutboxCounts     `json:"outbox"`
	Rules       RuleCounts       `json:"rules"`
}

// StatusSource assembles the status.
type StatusSource struct {
	Enabled     bool
	URL         string
	Source      string
	IncludeBody bool
	DB          *store.DB
	Conn        *events.Conn // nil when Pulse is disabled
	Manager     *Manager
}

// Host returns the host of a server URL, without scheme, credentials or port.
func Host(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// Connected reports whether Pulse is enabled and connected.
func (s *StatusSource) Connected() bool {
	return s.Enabled && s.Conn != nil && s.Conn.Connected()
}

// Status reports the integration state.
func (s *StatusSource) Status(ctx context.Context) (*PulseIntegration, error) {
	st := &PulseIntegration{Enabled: s.Enabled, State: StateNotConnected, IncludeBody: s.IncludeBody, Consumers: []ConsumerStatus{}}
	if s.Enabled {
		st.Server, st.ClientName = Host(s.URL), s.Source
		if s.Connected() {
			st.Connected, st.State = true, StateConnected
		}
		if s.Conn != nil {
			if at, err := s.Conn.LastError(); err != nil {
				st.LastError = Redact(err)
				t := at.UTC()
				st.LastErrorAt = &t
			}
		}
		if s.Manager != nil {
			st.Consumers = s.Manager.Consumers(ctx)
		}
	}
	var pending, published, failed sql.NullInt64
	if err := s.DB.R.QueryRowContext(ctx, `SELECT sum(published_at IS NULL AND dead_at IS NULL), sum(published_at IS NOT NULL),
		sum(dead_at IS NOT NULL) FROM event_outbox`).Scan(&pending, &published, &failed); err != nil {
		return nil, err
	}
	st.Outbox = OutboxCounts{Pending: int(pending.Int64), Published: int(published.Int64), Failed: int(failed.Int64)}
	var enabled sql.NullInt64
	if err := s.DB.R.QueryRowContext(ctx, `SELECT count(*), sum(enabled) FROM pulse_rules`).Scan(&st.Rules.Total, &enabled); err != nil {
		return nil, err
	}
	st.Rules.Enabled = int(enabled.Int64)
	if s.Manager != nil {
		if b := s.Manager.Broken(); len(b) > 0 {
			st.Rules.Broken = b
		}
	}
	return st, nil
}
