package obs

import (
	"github.com/aurimasniekis/go-x/metrics"
	"github.com/prometheus/client_golang/prometheus"
)

// routeLimit is above the number of route patterns Orbit registers; routes
// past it would be exported as "other".
const routeLimit = 1024

// Metrics holds Prometheus collectors. Label values are bounded enumerations
// (route patterns, status classes, job names, provider kinds, outcomes). User
// ids, raw paths and free text are never labels.
//
// The embedded go-x set provides the HTTP, job, build and runtime families;
// the fields are Orbit's own.
type Metrics struct {
	*metrics.Metrics

	Errors        *prometheus.CounterVec
	MCPCalls      *prometheus.CounterVec
	EventsPublish *prometheus.CounterVec
	EventsPending prometheus.Gauge
	EventsFailed  prometheus.Gauge
	AuthEvents    *prometheus.CounterVec
}

// NewMetrics registers collectors on a fresh registry.
func NewMetrics(version string) *Metrics {
	base, err := metrics.New("orbit",
		metrics.WithBuildInfo(metrics.BuildInfo{Version: version}),
		metrics.WithMetricName("http_requests_in_flight", "http_inflight_requests"),
		metrics.WithMetricName("job_runs_total", "jobs_total"),
		metrics.WithBuckets(metrics.Buckets{
			HTTP: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
			Job:  []float64{0.01, 0.1, 0.5, 1, 5, 15, 60, 300},
		}),
		metrics.WithRouteLimit(routeLimit),
	)
	if err != nil {
		panic(err) // the options are constants
	}
	m := &Metrics{
		Metrics: base,
		Errors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "orbit_errors_total", Help: "Errors returned to clients by stable error kind.",
		}, []string{"kind"}),
		MCPCalls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "orbit_mcp_tool_calls_total", Help: "MCP tool calls by tool and outcome.",
		}, []string{"tool", "outcome"}),
		EventsPublish: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "orbit_events_published_total", Help: "Event publish attempts by outcome (published, failed, retry).",
		}, []string{"outcome"}),
		EventsPending: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "orbit_events_pending", Help: "Outbox events waiting to be published.",
		}),
		EventsFailed: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "orbit_events_failed", Help: "Outbox events that exhausted their publish attempts.",
		}),
		AuthEvents: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "orbit_auth_events_total", Help: "Authentication events by kind and outcome.",
		}, []string{"kind", "outcome"}),
	}
	if err := m.Register(m.Errors, m.MCPCalls, m.EventsPublish, m.EventsPending, m.EventsFailed, m.AuthEvents); err != nil {
		panic(err) // the names are constants
	}
	return m
}
