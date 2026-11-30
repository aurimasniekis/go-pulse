package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/nats-io/nats.go"

	"github.com/aurimasniekis/go-pulse/internal/query"
	"github.com/aurimasniekis/go-pulse/pkg/pulse/statesig"
)

// StateKey is a public key that verifies state change events and notifications.
type StateKey struct {
	ID        string `json:"id" doc:"Key ID, as in the kid field of the signature header"`
	Algorithm string `json:"algorithm" enum:"Ed25519"`
	PublicKey string `json:"public_key" doc:"The raw public key, base64url without padding"`
	Current   bool   `json:"current" doc:"pulsed signs new messages with this key; the others verify earlier ones"`
}

// StateKeys lists the verification keys.
type StateKeys struct {
	Header string     `json:"header" doc:"The header that carries the signature"`
	Keys   []StateKey `json:"keys"`
}

const stateKeysDescription = "The public keys that verify the signature pulsed puts on every state change event (evt.pulse.state.changed.<name>) " +
	"and notification (_sys.state.<name>). The signature header is v1;kid=<id>;sig=<base64url Ed25519 signature> over " +
	"\"pulse.state.changed.v1\\n<subject>\\n<Nats-Msg-Id>\\n<hex sha256 of the body>\". Readers should ignore messages on these " +
	"subjects that do not verify."

// stateKeysHandler serves the public verification keys (current key first, retired keys after it). A StateKey holds
// public key material only.
func stateKeysHandler(d *Deps) func(context.Context, *struct{}) (*struct{ Body StateKeys }, error) {
	return func(_ context.Context, _ *struct{}) (*struct{ Body StateKeys }, error) {
		out := StateKeys{Header: statesig.Header, Keys: make([]StateKey, 0, len(d.StateKeys))}
		for i, k := range d.StateKeys {
			out.Keys = append(out.Keys, StateKey{ID: k.ID, Algorithm: "Ed25519", PublicKey: k.String(), Current: i == 0})
		}
		return &struct{ Body StateKeys }{out}, nil
	}
}

func registerStates(api huma.API, d *Deps) {
	huma.Register(api, huma.Operation{OperationID: "list-state-keys", Method: http.MethodGet, Path: "/states/keys",
		Summary: "State change signing keys", Description: stateKeysDescription, Tags: []string{"states"}}, stateKeysHandler(d))
}

// registerPublicStates adds the keys to the public API. They are public by design: no token (ADR-0045), so a remote
// SDK client can verify state change events without any credential.
func registerPublicStates(api huma.API, d *Deps) {
	huma.Register(api, huma.Operation{OperationID: "public-list-state-keys", Method: http.MethodGet, Path: "/states/keys",
		Summary: "State change signing keys (public)", Tags: []string{"states"},
		Description: "No token is needed: these are public keys. " + stateKeysDescription}, stateKeysHandler(d))
}

// eventDTO is toDTO plus, for state change subjects, whether pulsed's signature verifies.
func (d *Deps) eventDTO(m query.Message) EventDTO {
	dto := toDTO(m)
	if statesig.Covered(m.Subject) {
		ok := statesig.Verify(m.Subject, nats.Header(m.Headers), m.Data, d.StateKeys) == nil
		dto.Verified = &ok
	}
	return dto
}
