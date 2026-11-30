// Package statesig authenticates the state change messages pulsed publishes: the stored change events
// (evt.pulse.state.changed.<name>) and the core notifications (_sys.state.<name>). pulsed signs each one with an
// Ed25519 key from its key set; any reader can verify it offline with pulsed's public keys, including in replays and
// restored backups.
//
// The signature travels in the Pulse-State-Signature header as "v1;kid=<key id>;sig=<base64url>". It covers
//
//	pulse.state.changed.v1 LF <subject> LF <Nats-Msg-Id> LF hex(sha256(<body>))
//
// so a copy under another subject or state, or with another body or message ID, does not verify. The document carries
// the state's name and revision: keep the highest revision per name to recognise a stale copy of a genuine message.
package statesig

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/nats-io/nats.go"

	"github.com/aurimasniekis/go-pulse/pkg/pulse/envelope"
)

// Header is the header that carries the signature. It differs from the outbound webhooks' Pulse-Signature, which
// signs the HTTP delivery.
const Header = "Pulse-State-Signature"

// Subject prefixes of the signed messages.
const (
	EventPrefix  = "evt.pulse.state.changed."
	NotifyPrefix = "_sys.state."
	// ReservedPrefix is the subject space pulsed reserves for state change events.
	ReservedPrefix = "evt.pulse.state."
)

const (
	version = "v1"
	domain  = "pulse.state.changed.v1"
)

// Errors returned by Verify.
var (
	ErrUnsigned     = errors.New("statesig: message is not signed")
	ErrMalformed    = errors.New("statesig: malformed signature header")
	ErrUnknownKey   = errors.New("statesig: signed with an unknown key")
	ErrBadSignature = errors.New("statesig: signature does not verify")
)

// Key is a public verification key and its ID.
type Key struct {
	ID     string
	Public ed25519.PublicKey
}

// KeyID is the ID of a public key: base32 (no padding) of the first 10 bytes of its SHA-256.
func KeyID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:10])
}

// NewKey returns the Key of a public key.
func NewKey(pub ed25519.PublicKey) Key { return Key{ID: KeyID(pub), Public: pub} }

// ParseKey decodes a public key in its published encoding (base64url without padding, as Key.String returns).
func ParseKey(s string) (Key, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return Key{}, fmt.Errorf("statesig: invalid public key %q", s)
	}
	return NewKey(ed25519.PublicKey(b)), nil
}

// String is the public key in its published encoding (base64url without padding).
func (k Key) String() string { return base64.RawURLEncoding.EncodeToString(k.Public) }

// Signer signs state change messages.
type Signer struct {
	priv ed25519.PrivateKey
	key  Key
}

// NewSigner returns a signer for a private key.
func NewSigner(priv ed25519.PrivateKey) *Signer {
	pub, _ := priv.Public().(ed25519.PublicKey)
	return &Signer{priv: priv, key: NewKey(pub)}
}

// GenerateSigner returns a signer with a new random key.
func GenerateSigner() (*Signer, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return NewSigner(priv), nil
}

// Key is the signer's public key.
func (s *Signer) Key() Key { return s.key }

// Sign returns the header value for a message.
func (s *Signer) Sign(subject, msgID string, body []byte) string {
	sig := ed25519.Sign(s.priv, signedBytes(subject, msgID, body))
	return version + ";kid=" + s.key.ID + ";sig=" + base64.RawURLEncoding.EncodeToString(sig)
}

// SignMsg sets the signature header of m from its subject, Nats-Msg-Id header and data.
func (s *Signer) SignMsg(m *nats.Msg) {
	if m.Header == nil {
		m.Header = nats.Header{}
	}
	m.Header.Set(Header, s.Sign(m.Subject, m.Header.Get(envelope.HeaderID), m.Data))
}

func signedBytes(subject, msgID string, body []byte) []byte {
	sum := sha256.Sum256(body)
	return []byte(domain + "\n" + subject + "\n" + msgID + "\n" + hex.EncodeToString(sum[:]))
}

// Covered reports whether subject is one pulsed signs or reserves for its state change messages.
func Covered(subject string) bool {
	return strings.HasPrefix(subject, ReservedPrefix) || strings.HasPrefix(subject, NotifyPrefix)
}

// Verify checks the signature of a state change message against keys. h must hold the Nats-Msg-Id and exactly one
// signature header; a Nats-Subject header, when present, must be a single value equal to subject.
func Verify(subject string, h nats.Header, body []byte, keys []Key) error {
	vals := h.Values(Header)
	switch {
	case len(vals) == 0:
		return ErrUnsigned
	case len(vals) > 1:
		return ErrMalformed
	}
	// A Nats-Subject header on the message must be the one the server adds: exactly one value, equal to the subject.
	if sv := h.Values("Nats-Subject"); len(sv) > 0 && (len(sv) != 1 || sv[0] != subject) {
		return ErrMalformed
	}
	msgID := h.Get(envelope.HeaderID)
	if msgID == "" || len(h.Values(envelope.HeaderID)) != 1 {
		return ErrMalformed
	}
	kid, sig, err := parse(vals[0])
	if err != nil {
		return err
	}
	for _, k := range keys {
		if k.ID != kid {
			continue
		}
		if len(k.Public) != ed25519.PublicKeySize || !ed25519.Verify(k.Public, signedBytes(subject, msgID, body), sig) {
			return ErrBadSignature
		}
		return nil
	}
	return ErrUnknownKey
}

// VerifyMsg is Verify for a NATS message.
func VerifyMsg(m *nats.Msg, keys []Key) error { return Verify(m.Subject, m.Header, m.Data, keys) }

func parse(v string) (kid string, sig []byte, err error) {
	parts := strings.Split(v, ";")
	if len(parts) != 3 || parts[0] != version {
		return "", nil, ErrMalformed
	}
	kid, ok1 := strings.CutPrefix(parts[1], "kid=")
	s, ok2 := strings.CutPrefix(parts[2], "sig=")
	if !ok1 || !ok2 || kid == "" {
		return "", nil, ErrMalformed
	}
	sig, err = base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return "", nil, ErrMalformed
	}
	return kid, sig, nil
}
