package states

import "github.com/aurimasniekis/go-pulse/internal/metrics"

// Gauges returns the engine's scrape-time gauges (pulse_states, pulse_state_lag_messages).
func (e *Engine) Gauges() metrics.StatesGauges {
	g := metrics.StatesGauges{ByVisibility: map[string]int{}, Lag: e.Status().Lag}
	for _, en := range e.snap.Load().byID {
		g.ByVisibility[en.Visibility]++
	}
	return g
}
