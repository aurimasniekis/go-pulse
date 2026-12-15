// Package metrics holds pulsed's Prometheus registry (PL-OBS-002). Counters live here and are incremented by the
// feature packages; gauges are read at scrape time by Collector.
package metrics

import (
	"net/http"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	dto "github.com/prometheus/client_model/go"
)

// Registry is pulsed's registry (not the global default, so tests and libraries cannot leak metrics into it).
var Registry = prometheus.NewRegistry()

var f = promauto.With(Registry)

func init() {
	Registry.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
}

var (
	HTTPRequests = f.NewCounterVec(prometheus.CounterOpts{Name: "pulse_http_requests_total",
		Help: "HTTP requests by listener, route group, method and status code."}, []string{"listener", "route", "method", "code"})
	HTTPDuration = f.NewHistogramVec(prometheus.HistogramOpts{Name: "pulse_http_request_duration_seconds",
		Help: "HTTP request duration (SSE streams count until they end).", Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10}},
		[]string{"listener", "route"})
	IngestEvents = f.NewCounterVec(prometheus.CounterOpts{Name: "pulse_ingest_events_total",
		Help: "Events published by pulsed on behalf of a caller, by path (http, hook, admin, mcp)."}, []string{"via"})
	RollupEvents = f.NewCounterVec(prometheus.CounterOpts{Name: "pulse_rollup_events_total",
		Help: "Events counted by the rollup engine, by stream (all publishers, including raw NATS)."}, []string{"stream"})
	RollupBytes = f.NewCounterVec(prometheus.CounterOpts{Name: "pulse_rollup_bytes_total",
		Help: "Payload bytes counted by the rollup engine, by stream."}, []string{"stream"})
	Logins = f.NewCounterVec(prometheus.CounterOpts{Name: "pulse_dashboard_logins_total",
		Help: "Dashboard sign-in attempts by method (password, oidc, breakglass, token) and result (ok, failed, throttled, error)."}, []string{"method", "result"})
	MCPCalls = f.NewCounterVec(prometheus.CounterOpts{Name: "pulse_mcp_tool_calls_total",
		Help: "MCP tool calls, by tool and outcome (ok, denied, error, rate_limited)."}, []string{"tool", "outcome"})
	AuthFailures = f.NewCounterVec(prometheus.CounterOpts{Name: "pulse_auth_failures_total",
		Help: "Authentication failures seen by the ban detector, by source."}, []string{"source"})
	Bans = f.NewCounterVec(prometheus.CounterOpts{Name: "pulse_bans_total",
		Help: "Bans created, by source (nats, http_token, webhook, manual)."}, []string{"source"})
	InboundHooks = f.NewCounterVec(prometheus.CounterOpts{Name: "pulse_inbound_hooks_total",
		Help: "Inbound webhook requests, by result (accepted, rejected, error)."}, []string{"result"})
	OutboundDeliveries = f.NewCounterVec(prometheus.CounterOpts{Name: "pulse_outbound_deliveries_total",
		Help: "Outbound webhook attempts, by outcome (delivered, retry, dead, manual, test)."}, []string{"outcome"})
	Notifications = f.NewCounterVec(prometheus.CounterOpts{Name: "pulse_notifications_total",
		Help: "Alert notifications, by notifier and result (sent, failed, suppressed)."}, []string{"notifier", "result"})
	AlertTransitions = f.NewCounterVec(prometheus.CounterOpts{Name: "pulse_alert_transitions_total",
		Help: "Alert state changes, by rule and state (firing, resolved)."}, []string{"rule", "state"})
	Backups = f.NewCounterVec(prometheus.CounterOpts{Name: "pulse_backups_total",
		Help: "Backup runs, by result (ok, failed)."}, []string{"result"})
	BackupUploadedBytes = f.NewCounter(prometheus.CounterOpts{Name: "pulse_backup_uploaded_bytes_total",
		Help: "Bytes uploaded by backups (encrypted, after deduplication)."})
	ACMEAttempts = f.NewCounterVec(prometheus.CounterOpts{Name: "pulse_acme_attempts_total",
		Help: "ACME issue/renew attempts, by result (ok, error)."}, []string{"result"})
	SlowConsumerDisconnects = f.NewCounterVec(prometheus.CounterOpts{Name: "pulse_slow_consumer_disconnects_total",
		Help: "Connections the NATS server closed as slow consumers, by Pulse client name (other: a connection that is not a Pulse client). Counted when the server's slow consumer total grows; closes from before pulsed started are not counted."}, []string{"client"})
	StateEvalSlow = f.NewCounter(prometheus.CounterOpts{Name: "pulse_state_eval_slow_total",
		Help: "State expression evaluations that took longer than 25 ms."})
	StateEvents = f.NewCounter(prometheus.CounterOpts{Name: "pulse_state_events_total",
		Help: "Events the States engine evaluated (events matching at least one state's filters)."})
	StateChanges = f.NewCounterVec(prometheus.CounterOpts{Name: "pulse_state_changes_total",
		Help: "Committed state changes (active or value), by cause (event, tick, ttl, reset, backfill)."}, []string{"cause"})
	StateEvalErrors = f.NewCounter(prometheus.CounterOpts{Name: "pulse_state_eval_errors_total",
		Help: "State evaluations that failed (expression errors, limits, values that are not valid); the state is left unchanged."})
	StateActions = f.NewCounterVec(prometheus.CounterOpts{Name: "pulse_state_actions_total",
		Help: "State action firings and deliveries, by outcome (queued, suppressed, skipped, error, dropped, delivered, retry, dead)."}, []string{"outcome"})
	StateChangeEvents = f.NewCounterVec(prometheus.CounterOpts{Name: "pulse_state_change_events_total",
		Help: "State change events published into EVENTS, by result (published, duplicate, error)."}, []string{"result"})
	StateChangeEventsCoalesced = f.NewCounter(prometheus.CounterOpts{Name: "pulse_state_change_events_coalesced_total",
		Help: "State changes not published as their own change event because a newer change of the same state replaced them (at most one per state per second)."})
	StateEventsUnverified = f.NewCounterVec(prometheus.CounterOpts{Name: "pulse_state_events_unverified_total",
		Help: "Messages on the state change subjects (evt.pulse.state.>, _sys.state.>) whose signature did not verify, by where pulsed saw them " +
			"(monitor: pulsed's own subscription to those subjects; hook: an outbound webhook, which drops them)."}, []string{"via"})
	StateReads = f.NewCounterVec(prometheus.CounterOpts{Name: "pulse_state_reads_total",
		Help: "State reads on the public API, by result (ok, not_modified, not_found, unauthorized, rate_limited)."}, []string{"result"})
	StateTicks = f.NewCounter(prometheus.CounterOpts{Name: "pulse_state_ticks_total",
		Help: "Window decay ticks the States engine committed (windows lost buckets or keys as time passed)."})
	StateEvalAborted = f.NewCounterVec(prometheus.CounterOpts{Name: "pulse_state_eval_aborted_total",
		Help: "State expression evaluations stopped by a limit, by reason (cost: the deterministic cost budget; deadline: the 40 ms backstop)."}, []string{"reason"})
	StateBackfillMessages = f.NewCounter(prometheus.CounterOpts{Name: "pulse_state_backfill_messages_total",
		Help: "Messages read from EVENTS by state backfills (the newest message per subject, and catch-up reads)."})
	StateBackfillSeconds = f.NewHistogram(prometheus.HistogramOpts{Name: "pulse_state_backfill_seconds",
		Help:    "Duration of a state backfill, from its start to the hand-over to the live engine.",
		Buckets: []float64{0.01, 0.05, 0.1, 0.5, 1, 5, 15, 30, 60, 120, 300}})
	StateBackfillPartial = f.NewCounter(prometheus.CounterOpts{Name: "pulse_state_backfill_partial_total",
		Help: "State backfills committed with incomplete history (subject or message cap reached, history discarded from EVENTS)."})
	StateBackfillFailures = f.NewCounter(prometheus.CounterOpts{Name: "pulse_state_backfill_failures_total",
		Help: "State catch-ups that did not reach the live engine within 60 s after three restarts with a halved span."})
)

// Value reads a counter's current value (the total since pulsed started), for status pages that report what the
// Prometheus counters already measure.
func Value(c prometheus.Metric) float64 {
	var m dto.Metric
	if c.Write(&m) != nil {
		return 0
	}
	return m.GetCounter().GetValue()
}

// Handler serves the registry.
func Handler() http.Handler {
	return promhttp.HandlerFor(Registry, promhttp.HandlerOpts{Registry: Registry, ErrorHandling: promhttp.ContinueOnError})
}

// Route maps a request path to a bounded route label (no IDs, names or free text).
func Route(path string) string {
	for _, p := range []string{"/api/admin/v1/", "/api/v1/"} {
		if rest, ok := strings.CutPrefix(path, p); ok {
			seg, _, _ := strings.Cut(rest, "/")
			if seg == "" || !routeSegment(seg) {
				return strings.TrimSuffix(p, "/") + "/other"
			}
			return p + seg
		}
	}
	switch {
	case strings.HasPrefix(path, "/hooks/"):
		return "/hooks"
	case path == "/ws":
		return "/ws"
	case strings.HasPrefix(path, "/api/"):
		return "/api/other"
	default:
		return "ui"
	}
}

// routeSegments are the API's static first path segments. Anything else is "other", which keeps the label set bounded
// even for unauthenticated requests on the public listener (ADR-0034, ADR-0038).
var routeSegments = map[string]bool{
	"system": true, "streams": true, "events": true, "tail": true, "overview": true, "throughput": true, "subjects": true, "clients": true,
	"tokens": true, "audit": true, "hooks": true, "security": true, "alerts": true, "backups": true, "kv": true, "objects": true, "auth": true,
	"account": true, "users": true, "invitations": true, "sso": true, "openapi": true, "publish": true, "request": true, "health": true,
	"states": true,
}

func routeSegment(s string) bool { return routeSegments[s] }
