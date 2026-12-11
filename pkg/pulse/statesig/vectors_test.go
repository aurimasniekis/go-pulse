package statesig

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/nats-io/nats.go"
)

// vectorsPath is the conformance file the Go, Python and TypeScript SDKs all verify against.
const vectorsPath = "../../../sdk/conformance/statesig.json"

type vecKey struct {
	KeyID     string `json:"key_id"`
	PublicKey string `json:"public_key"`
}

type vecCase struct {
	Name    string              `json:"name"`
	Subject string              `json:"subject"`
	Headers map[string][]string `json:"headers"`
	Body    string              `json:"body"`
	Keys    *[]string           `json:"keys,omitempty"` // public keys to verify with; the file's keys when empty
	Error   string              `json:"error,omitempty"`
}

type vecFile struct {
	Version     int       `json:"version"`
	Description string    `json:"description"`
	Keys        []vecKey  `json:"keys"`
	BadKeys     []string  `json:"invalid_public_keys"`
	Valid       []vecCase `json:"valid"`
	Invalid     []vecCase `json:"invalid"`
}

var vecErrors = map[string]error{
	"unsigned": ErrUnsigned, "malformed": ErrMalformed, "unknown_key": ErrUnknownKey, "bad_signature": ErrBadSignature,
}

func vecSigner(label string) *Signer {
	seed := make([]byte, ed25519.SeedSize)
	copy(seed, "pulse statesig conformance "+label) // test-only seeds, public by design
	return NewSigner(ed25519.NewKeyFromSeed(seed))
}

func TestConformanceVectors(t *testing.T) {
	raw, err := os.ReadFile(vectorsPath)
	if err != nil {
		t.Fatal(err)
	}
	var f vecFile
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if f.Version != 1 || len(f.Valid) == 0 || len(f.Invalid) == 0 {
		t.Fatalf("vector file incomplete: %+v", f.Version)
	}
	parse := func(pubs []string) []Key {
		var keys []Key
		for _, p := range pubs {
			k, err := ParseKey(p)
			if err != nil {
				t.Fatal(err)
			}
			keys = append(keys, k)
		}
		return keys
	}
	var fileKeys []Key
	for _, k := range f.Keys {
		pk, err := ParseKey(k.PublicKey)
		if err != nil || pk.ID != k.KeyID {
			t.Fatalf("key %+v: id %q, %v", k, pk.ID, err)
		}
		fileKeys = append(fileKeys, pk)
	}
	run := func(c vecCase) error {
		h := nats.Header{}
		for k, vs := range c.Headers {
			for _, v := range vs {
				h.Add(k, v)
			}
		}
		keys := fileKeys
		if c.Keys != nil {
			keys = parse(*c.Keys)
		}
		return Verify(c.Subject, h, []byte(c.Body), keys)
	}
	for _, c := range f.Valid {
		if err := run(c); err != nil {
			t.Errorf("valid %q: %v", c.Name, err)
		}
	}
	for _, c := range f.Invalid {
		want, ok := vecErrors[c.Error]
		if !ok {
			t.Fatalf("invalid %q: unknown error %q", c.Name, c.Error)
		}
		if err := run(c); !errors.Is(err, want) {
			t.Errorf("invalid %q: got %v, want %v", c.Name, err, want)
		}
	}
	for _, bad := range f.BadKeys {
		if _, err := ParseKey(bad); err == nil {
			t.Errorf("public key %q parsed", bad)
		}
	}
}

// TestGenerateVectors rewrites the vector file: STATESIG_VECTORS_UPDATE=1 go test -run TestGenerateVectors ./pkg/pulse/statesig.
// Ed25519 is deterministic, so the output is stable.
func TestGenerateVectors(t *testing.T) {
	if os.Getenv("STATESIG_VECTORS_UPDATE") != "1" {
		t.Skip("set STATESIG_VECTORS_UPDATE=1 to rewrite " + vectorsPath)
	}
	cur, old := vecSigner("current"), vecSigner("retired")
	other := vecSigner("other")
	const (
		event  = "evt.pulse.state.changed.car.driving"
		notify = "_sys.state.car.driving"
		id     = "state-01example-3"
		body   = `{"name":"car.driving","revision":3,"value":true}`
	)
	hdr := func(s *Signer, subject, id, body string) map[string][]string {
		return map[string][]string{"Nats-Msg-Id": {id}, Header: {s.Sign(subject, id, []byte(body))}}
	}
	clone := func(h map[string][]string, mod func(map[string][]string)) map[string][]string {
		c := map[string][]string{}
		for k, v := range h {
			c[k] = append([]string(nil), v...)
		}
		mod(c)
		return c
	}
	good := hdr(cur, event, id, body)
	sigOf := func(h map[string][]string) string { return h[Header][0] }
	f := vecFile{
		Version: 1,
		Description: "Pulse-State-Signature conformance vectors shared by the Go, Python and TypeScript SDKs. The signature covers " +
			"'pulse.state.changed.v1' LF subject LF Nats-Msg-Id LF hex(sha256(body)). " +
			"'keys' are the public keys a verifier trusts (public_key is base64url without padding, key_id is base32 of the first 10 bytes of its SHA-256). " +
			"headers hold every value of each header, in order. A case lists 'keys' (public keys) to override the trusted set. " +
			"Errors: unsigned (no signature header), malformed (header or message ID shape), unknown_key (kid not trusted), bad_signature.",
		Keys:    []vecKey{{cur.Key().ID, cur.Key().String()}, {old.Key().ID, old.Key().String()}},
		BadKeys: []string{"", "AAAA", "!!", cur.Key().String() + "AA", cur.Key().String()[:40]},
	}
	f.Valid = []vecCase{
		{Name: "change event", Subject: event, Headers: good, Body: body},
		{Name: "core notification", Subject: notify, Headers: hdr(cur, notify, id, body), Body: body},
		{Name: "retired key still listed", Subject: event, Headers: hdr(old, event, "state-01example-2", body), Body: body},
		{Name: "empty body", Subject: event, Headers: hdr(cur, event, "state-01example-4", ""), Body: ""},
		{Name: "non-ASCII body", Subject: event, Headers: hdr(cur, event, "state-01example-5", `{"value":"é✓"}`), Body: `{"value":"é✓"}`},
		{Name: "matching Nats-Subject header", Subject: event, Body: body,
			Headers: clone(good, func(h map[string][]string) { h["Nats-Subject"] = []string{event} })},
	}
	other2 := other.Sign(event, id, []byte(body))
	f.Invalid = []vecCase{
		{Name: "wrong subject kind", Subject: notify, Headers: good, Body: body, Error: "bad_signature"},
		{Name: "wrong state", Subject: "evt.pulse.state.changed.car.parked", Headers: good, Body: body, Error: "bad_signature"},
		{Name: "wrong message id", Subject: event, Body: body, Error: "bad_signature",
			Headers: clone(good, func(h map[string][]string) { h["Nats-Msg-Id"] = []string{"state-01example-4"} })},
		{Name: "wrong body", Subject: event, Headers: good, Body: `{"name":"car.driving","revision":4,"value":true}`, Error: "bad_signature"},
		{Name: "no message id", Subject: event, Body: body, Error: "malformed",
			Headers: clone(good, func(h map[string][]string) { delete(h, "Nats-Msg-Id") })},
		{Name: "two message ids", Subject: event, Body: body, Error: "malformed",
			Headers: clone(good, func(h map[string][]string) { h["Nats-Msg-Id"] = []string{id, id} })},
		{Name: "unsigned", Subject: event, Body: body, Error: "unsigned",
			Headers: clone(good, func(h map[string][]string) { delete(h, Header) })},
		{Name: "duplicate signature headers", Subject: event, Body: body, Error: "malformed",
			Headers: clone(good, func(h map[string][]string) { h[Header] = []string{sigOf(good), sigOf(good)} })},
		{Name: "mismatched Nats-Subject", Subject: event, Body: body, Error: "malformed",
			Headers: clone(good, func(h map[string][]string) { h["Nats-Subject"] = []string{"evt.other.state.x"} })},
		{Name: "duplicate Nats-Subject", Subject: event, Body: body, Error: "malformed",
			Headers: clone(good, func(h map[string][]string) { h["Nats-Subject"] = []string{event, event} })},
		{Name: "unknown key id", Subject: event, Body: body, Error: "unknown_key",
			Headers: clone(good, func(h map[string][]string) { h[Header] = []string{other2} })},
		{Name: "no trusted keys", Subject: event, Headers: good, Body: body, Keys: &[]string{}, Error: "unknown_key"},
		{Name: "forged key id", Subject: event, Body: body, Error: "bad_signature",
			Headers: clone(good, func(h map[string][]string) {
				h[Header] = []string{strings.Replace(other2, other.Key().ID, cur.Key().ID, 1)}
			})},
		{Name: "unknown version", Subject: event, Body: body, Error: "malformed",
			Headers: clone(good, func(h map[string][]string) { h[Header] = []string{"v2" + strings.TrimPrefix(sigOf(good), "v1")} })},
		{Name: "garbage signature", Subject: event, Body: body, Error: "malformed",
			Headers: clone(good, func(h map[string][]string) { h[Header] = []string{"v1;kid=x;sig=!!"} })},
		{Name: "short signature", Subject: event, Body: body, Error: "malformed",
			Headers: clone(good, func(h map[string][]string) { h[Header] = []string{"v1;kid=" + cur.Key().ID + ";sig=AAAA"} })},
		{Name: "standard base64 alphabet signature", Subject: event, Body: body, Error: "malformed",
			Headers: clone(good, func(h map[string][]string) {
				s := strings.NewReplacer("-", "+", "_", "/").Replace(sigOf(good))
				if s == sigOf(good) {
					t.Fatal("vector signature has no URL-safe characters to swap")
				}
				h[Header] = []string{s}
			})},
		{Name: "empty header", Subject: event, Body: body, Error: "malformed",
			Headers: clone(good, func(h map[string][]string) { h[Header] = []string{""} })},
		{Name: "extra field", Subject: event, Body: body, Error: "malformed",
			Headers: clone(good, func(h map[string][]string) { h[Header] = []string{sigOf(good) + ";x=1"} })},
	}
	out, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(vectorsPath, append(out, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}
