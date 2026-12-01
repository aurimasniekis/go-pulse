package states

import "github.com/aurimasniekis/go-pulse/internal/metrics"

// Gauges returns the engine's scrape-time gauges (pulse_states, pulse_state_lag_messages, pulse_state_memory_bytes,
// pulse_state_window_memory_bytes).
func (e *Engine) Gauges() metrics.StatesGauges {
	g := metrics.StatesGauges{ByVisibility: map[string]int{}, Lag: e.Status().Lag,
		Memory: e.memPub.Load(), WindowMemory: e.winMemPub.Load()}
	for _, en := range e.snap.Load().byID {
		g.ByVisibility[en.Visibility]++
	}
	return g
}
