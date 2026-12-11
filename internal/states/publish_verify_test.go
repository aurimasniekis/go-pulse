package states

import (
	"testing"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/aurimasniekis/go-pulse/pkg/pulse/envelope"
	"github.com/aurimasniekis/go-pulse/pkg/pulse/statesig"
)

// The crash-recovery check judges a stored change event by the subject the server stored it under; a Nats-Subject
// header a publisher added does not change the outcome, and the read headers do not break a valid signature.
func TestVerifyStoredUsesStoredSubject(t *testing.T) {
	sg, err := statesig.GenerateSigner()
	if err != nil {
		t.Fatal(err)
	}
	keys := []statesig.Key{sg.Key()}
	subject := ChangeSubjectPrefix + "car"
	signed := func() *nats.Msg {
		m := nats.NewMsg(subject)
		m.Data = []byte("{}")
		m.Header.Set(envelope.HeaderID, "id-1")
		sg.SignMsg(m)
		return m
	}

	// A valid message as direct get returns it: the server's Nats-Subject header and friends.
	m := signed()
	m.Header.Set("Nats-Subject", subject)
	m.Header.Set("Nats-Sequence", "7")
	if !verifyStored(&jetstream.RawStreamMsg{Subject: subject, Header: m.Header, Data: m.Data}, keys) {
		t.Fatal("valid stored event not accepted")
	}

	// A forged Nats-Subject ahead of the stored one does not matter.
	m = signed()
	m.Header.Add("Nats-Subject", ChangeSubjectPrefix+"other")
	m.Header.Add("Nats-Subject", subject)
	if !verifyStored(&jetstream.RawStreamMsg{Subject: subject, Header: m.Header, Data: m.Data}, keys) {
		t.Fatal("forged header ahead of the stored subject broke a valid event")
	}

	// An event signed for one subject but stored under another is not accepted, whatever its headers claim.
	m = signed()
	m.Header.Add("Nats-Subject", subject) // forged: claims the signed subject
	m.Header.Add("Nats-Subject", ChangeSubjectPrefix+"other")
	if verifyStored(&jetstream.RawStreamMsg{Subject: ChangeSubjectPrefix + "other", Header: m.Header, Data: m.Data}, keys) {
		t.Fatal("event stored under a different subject accepted")
	}
}
