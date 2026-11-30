package states

import (
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/aurimasniekis/go-pulse/internal/metrics"
	"github.com/aurimasniekis/go-pulse/pkg/pulse/statesig"
)

// MonitorSubjects are the subjects the Monitor watches: the change notifications and every subject reserved for
// change events.
var MonitorSubjects = []string{NotifyPrefix + ">", statesig.ReservedPrefix + ">"}

const monitorLogEvery = time.Minute

// Monitor authenticates every message on the state change subjects as it is published (core NATS, so it also sees
// notifications, which are not stored) and counts those whose signature does not verify
// (pulse_state_events_unverified_total{via="monitor"}, the state_unverified alert). Readers must not act on them.
type Monitor struct {
	keys    []statesig.Key
	log     *slog.Logger
	subs    []*nats.Subscription
	count   atomic.Int64
	lastLog atomic.Int64
}

// StartMonitor subscribes on nc (pulsed's APP connection).
func StartMonitor(nc *nats.Conn, keys []statesig.Key, log *slog.Logger) (*Monitor, error) {
	if log == nil {
		log = slog.Default()
	}
	m := &Monitor{keys: keys, log: log.With("component", "states")}
	for _, s := range MonitorSubjects {
		sub, err := nc.Subscribe(s, m.check)
		if err != nil {
			m.Stop()
			return nil, err
		}
		_ = sub.SetPendingLimits(-1, 64<<20)
		m.subs = append(m.subs, sub)
	}
	return m, nc.Flush()
}

func (m *Monitor) check(msg *nats.Msg) {
	err := statesig.VerifyMsg(msg, m.keys)
	if err == nil {
		return
	}
	m.count.Add(1)
	metrics.StateEventsUnverified.WithLabelValues("monitor").Inc()
	now := time.Now().UnixNano()
	if last := m.lastLog.Load(); now-last >= int64(monitorLogEvery) && m.lastLog.CompareAndSwap(last, now) {
		m.log.Warn("states: message on a state change subject failed verification and is ignored", "subject", msg.Subject, "err", err)
	}
}

// Unverified is the number of messages that failed verification since the start.
func (m *Monitor) Unverified() int64 { return m.count.Load() }

// Stop unsubscribes.
func (m *Monitor) Stop() {
	for _, s := range m.subs {
		_ = s.Unsubscribe()
	}
}
