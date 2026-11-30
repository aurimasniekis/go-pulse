package pulse

import (
	"github.com/nats-io/nats.go"

	"github.com/aurimasniekis/go-pulse/pkg/pulse/statesig"
)

// StateKey is a public key that verifies state change events (see package statesig); pulsed lists its keys at
// GET /api/admin/v1/states/keys.
type StateKey = statesig.Key

// ParseStateKey decodes a public key as the keys endpoint lists it (public_key).
func ParseStateKey(s string) (StateKey, error) { return statesig.ParseKey(s) }

// VerifyStateChange checks pulsed's signature on a state change event (evt.pulse.state.changed.<name>) or notification
// (_sys.state.<name>). Ignore messages on those subjects that do not verify.
func VerifyStateChange(m *nats.Msg, keys []StateKey) error { return statesig.VerifyMsg(m, keys) }

// VerifyStateChangeEvent is VerifyStateChange for a decoded Event.
func VerifyStateChangeEvent(e Event, keys []StateKey) error {
	h := nats.Header{}
	for k, vs := range e.Extra {
		h[k] = vs
	}
	h.Set("Nats-Msg-Id", e.ID)
	return statesig.Verify(e.Subject, h, e.Data, keys)
}
