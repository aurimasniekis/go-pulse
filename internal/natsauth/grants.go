// Package natsauth mints NATS operator, account and user JWTs and turns client grants into NATS permissions
// (ADR-0006, ADR-0007, ADR-0025).
package natsauth

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/nats-io/jwt/v2"
)

// Action is what a grant allows on its subject.
type Action string

const (
	// ActPublish allows publishing to Subject (JetStream acks come back on the client's inbox).
	ActPublish Action = "publish"
	// ActSubscribe allows core subscriptions on Subject and replay through filtered consumers on Stream.
	ActSubscribe Action = "subscribe"
	// ActRequest allows sending requests to Subject.
	ActRequest Action = "request"
	// ActReply allows serving requests on Subject: subscribe, and answer the inboxes of clients allowed to request it
	// and of the request bridge (ADR-0044).
	ActReply Action = "reply"
	// ActDurable allows a named durable consumer "<client-id>_<Name>" on Stream filtered to Subject.
	ActDurable Action = "durable"
	// ActBlobs allows reading and writing the blobs Object Store.
	ActBlobs Action = "blobs"
	// ActState allows reading the states whose names match Subject (a state name or a pattern with * and >) over
	// HTTP (docs/design/states.md §6.2). HTTP tokens only: client grants refuse it and Permissions ignores it.
	ActState Action = "state"
)

// DenyAllSentinel is published as the only allow entry when a client has no publish grants. NATS treats an empty
// allow list as "allow everything not denied", so least privilege (PL-AUTH-003) needs an allow entry that matches
// nothing a client could use. No pulse component ever subscribes to it.
const DenyAllSentinel = "_pulse.no_publish_grants"

// DefaultStream is the stream subscribe and durable grants replay from unless Stream is set.
const DefaultStream = "EVENTS"

// BlobsBucket is the Object Store bucket for large payloads (PL-BUS-004).
const BlobsBucket = "blobs"

// Grant is one permission statement on a client or HTTP token.
type Grant struct {
	Action  Action `json:"action" enum:"publish,subscribe,request,reply,durable,blobs,state"`
	Subject string `json:"subject,omitempty"`
	Stream  string `json:"stream,omitempty"`
	Name    string `json:"name,omitempty"`
}

var (
	tokenRe   = regexp.MustCompile(`^[A-Za-z0-9_\-]+$`)
	nameRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,47}$`)
	streamRe  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	clientIDs = regexp.MustCompile(`^[a-z0-9]{6,32}$`)
)

// ValidateSubjectPattern checks a grant subject: valid NATS tokens with wildcards, no system or inbox prefixes,
// and not a bare wildcard.
func ValidateSubjectPattern(s string) error {
	if s == "" {
		return errors.New("subject is required")
	}
	if len(s) > 256 {
		return errors.New("subject is too long")
	}
	toks := strings.Split(s, ".")
	if toks[0] == ">" || toks[0] == "*" {
		return errors.New("subject must start with a literal token")
	}
	if strings.HasPrefix(s, "$") || strings.HasPrefix(s, "_INBOX") {
		return errors.New("system and inbox subjects cannot be granted")
	}
	if strings.HasPrefix(s, "_sys.") && !grantableSys(s) {
		return errors.New("only _sys.alert.> and _sys.state.> can be granted under _sys")
	}
	for i, t := range toks {
		switch {
		case t == ">":
			if i != len(toks)-1 {
				return errors.New("'>' must be the last token")
			}
		case t == "*":
		case !tokenRe.MatchString(t):
			return fmt.Errorf("invalid token %q", t)
		}
	}
	return nil
}

// grantableSys reports whether a _sys subject lies in a grantable namespace: alert and state change notifications.
func grantableSys(s string) bool {
	for _, p := range []string{"_sys.alert", "_sys.state"} {
		if s == p || strings.HasPrefix(s, p+".") {
			return true
		}
	}
	return false
}

// MaxStateNameBytes and MaxStateNameTokens bound a state name (docs/design/states.md §2); a state grant pattern
// longer than that could match no state.
const (
	MaxStateNameBytes  = 128
	MaxStateNameTokens = 4
)

var stateTokenRe = regexp.MustCompile(`^[a-z0-9_-]+$`)

// ValidateStatePattern checks a state grant's subject: a state name (1–4 dot-separated tokens of [a-z0-9_-]) in which
// any token may be '*' and the last may be '>'. A bare '>' or '*' is valid (every state, every one-token state).
func ValidateStatePattern(s string) error {
	if s == "" {
		return errors.New("state name or pattern is required")
	}
	if len(s) > MaxStateNameBytes {
		return fmt.Errorf("state name or pattern is longer than %d bytes", MaxStateNameBytes)
	}
	toks := strings.Split(s, ".")
	if len(toks) > MaxStateNameTokens {
		return fmt.Errorf("state name or pattern has more than %d tokens", MaxStateNameTokens)
	}
	for i, t := range toks {
		switch {
		case t == ">":
			if i != len(toks)-1 {
				return errors.New("'>' must be the last token")
			}
		case t == "*":
		case !stateTokenRe.MatchString(t):
			return fmt.Errorf("invalid state name token %q: use [a-z0-9_-], '*' or a final '>'", t)
		}
	}
	return nil
}

// Validate checks a grant's fields for its action.
func (g Grant) Validate() error {
	switch g.Action {
	case ActState:
		if g.Stream != "" || g.Name != "" {
			return errors.New("state grants take no stream or name")
		}
		return ValidateStatePattern(g.Subject)
	case ActBlobs:
		if g.Subject != "" || g.Stream != "" || g.Name != "" {
			return errors.New("blobs grant takes no subject, stream or name")
		}
		return nil
	case ActPublish, ActSubscribe, ActRequest, ActReply, ActDurable:
	default:
		return fmt.Errorf("unknown action %q", g.Action)
	}
	if err := ValidateSubjectPattern(g.Subject); err != nil {
		return err
	}
	if g.Stream != "" && !streamRe.MatchString(g.Stream) {
		return fmt.Errorf("invalid stream name %q", g.Stream)
	}
	if g.Action == ActDurable {
		if !nameRe.MatchString(g.Name) {
			return fmt.Errorf("durable name %q must match %s", g.Name, nameRe)
		}
	} else if g.Name != "" {
		return errors.New("only durable grants take a name")
	}
	if (g.Action == ActPublish || g.Action == ActRequest || g.Action == ActReply) && g.Stream != "" {
		return fmt.Errorf("%s grants take no stream", g.Action)
	}
	return nil
}

func (g Grant) stream() string {
	if g.Stream != "" {
		return g.Stream
	}
	return DefaultStream
}

// ValidateClientID checks a client ID usable in inbox and consumer names.
func ValidateClientID(id string) error {
	if !clientIDs.MatchString(id) {
		return fmt.Errorf("invalid client id %q", id)
	}
	return nil
}

// InboxPrefix is the per-client inbox prefix (PL-SDK-007).
func InboxPrefix(clientID string) string { return "_INBOX_" + clientID }

// BridgeInboxPrefix is the inbox prefix of pulsed's HTTP request bridge connection (ADR-0044). Client IDs match
// ^[a-z0-9]{6,32}$, so no client inbox can equal it.
const BridgeInboxPrefix = "_INBOX__bridge"

// ReplyTargets returns the inbox prefixes a client may answer (ADR-0044), sorted and de-duplicated: the inbox of every
// client in clients (the client itself included) holding a publish or request grant that overlaps one of r's reply
// grants, plus the request bridge's inbox. It returns nil when r has no reply grant. clients must hold only active,
// unexpired clients.
func ReplyTargets(r ClientScope, clients []ClientScope) []string {
	var served []string
	for _, g := range r.Grants {
		if g.Action == ActReply {
			served = append(served, g.Subject)
		}
	}
	if len(served) == 0 {
		return nil
	}
	out := []string{BridgeInboxPrefix}
	for _, q := range clients {
		if requestsAny(q.Grants, served) {
			out = append(out, InboxPrefix(q.ClientID))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// requestsAny reports whether grants hold a publish or request grant overlapping one of subjects. Publish grants count
// because NATS does not tell a request from a publish with a reply subject.
func requestsAny(grants []Grant, subjects []string) bool {
	for _, g := range grants {
		if g.Action != ActPublish && g.Action != ActRequest {
			continue
		}
		for _, s := range subjects {
			if Overlaps(g.Subject, s) {
				return true
			}
		}
	}
	return false
}

func validReplyTarget(t string) bool {
	if t == BridgeInboxPrefix {
		return true
	}
	id, ok := strings.CutPrefix(t, "_INBOX_")
	return ok && ValidateClientID(id) == nil
}

// DurableName is the consumer name a durable grant allows.
func DurableName(clientID, name string) string { return clientID + "_" + name }

// ReservedStateEvents is the subject space of the States engine's change events (docs/design/states.md §5.6).
// pulsed's internal APP user is its only publisher, so readers can trust that such an event came from the engine.
const ReservedStateEvents = "evt.pulse.state.>"

// InsideReserved reports whether every subject matched by subject (a literal subject or a pattern) lies under
// ReservedStateEvents. Patterns that only overlap it (evt.>, evt.*.state.x) are not inside: the fixed publish deny and
// the HTTP checks cover those.
func InsideReserved(subject string) bool { return Subset(subject, ReservedStateEvents) }

// ReservedAlertEvents is the subject space of alert notifications. pulsed's internal APP user is its only publisher;
// clients and tokens may only subscribe to it (the permission generator denies publishing there).
const ReservedAlertEvents = "_sys.alert.>"

// InsideReservedAlerts reports whether every subject matched by subject lies under ReservedAlertEvents (the bare
// "_sys.alert" counts too, so it cannot be granted for a publish either).
func InsideReservedAlerts(subject string) bool {
	return subject == "_sys.alert" || Subset(subject, ReservedAlertEvents)
}

// ReservedStateNotify is the subject space of the States engine's core change notifications (_sys.state.<name>,
// docs/design/states.md §5.6). Like alerts, it is subscribe-only for clients and tokens.
const ReservedStateNotify = "_sys.state.>"

// InsideReservedStateNotify reports whether every subject matched by subject lies under ReservedStateNotify (the bare
// "_sys.state" counts too).
func InsideReservedStateNotify(subject string) bool {
	return subject == "_sys.state" || Subset(subject, ReservedStateNotify)
}

// CheckReserved refuses publish, request and reply grants inside ReservedStateEvents, ReservedAlertEvents or
// ReservedStateNotify. It is
// checked when grants are created or changed, not in Permissions, so a stored grant from before the reservation
// cannot break the account push (the fixed publish deny makes such a grant inert).
func (g Grant) CheckReserved() error {
	switch g.Action {
	case ActPublish, ActRequest, ActReply:
		if InsideReserved(g.Subject) {
			return fmt.Errorf("%s grants under %s are not allowed: the subjects are reserved for pulsed's state change events", g.Action, ReservedStateEvents)
		}
		if InsideReservedAlerts(g.Subject) {
			return fmt.Errorf("%s grants under %s are not allowed: alert subjects are subscribe-only", g.Action, ReservedAlertEvents)
		}
		if InsideReservedStateNotify(g.Subject) {
			return fmt.Errorf("%s grants under %s are not allowed: state change notifications are subscribe-only", g.Action, ReservedStateNotify)
		}
	}
	return nil
}

// FixedDenies are denied for every client regardless of grants (PL-AUTH-006). ReservedStateEvents is denied too, so
// a client with an evt.&gt; publish grant cannot forge state change events (deny wins over allow).
func fixedPubDenies(streams []string, blobs bool) []string {
	d := []string{
		ReservedStateEvents,
		ReservedAlertEvents,
		ReservedStateNotify,
		"$SYS.>",
		"$KV.>",
		"$JS.API.STREAM.CREATE.>",
		"$JS.API.STREAM.UPDATE.>",
		"$JS.API.STREAM.DELETE.>",
		"$JS.API.STREAM.PURGE.>",
		"$JS.API.STREAM.MSG.DELETE.>",
		"$JS.API.STREAM.MSG.GET.>",
		"$JS.API.STREAM.SNAPSHOT.>",
		"$JS.API.STREAM.RESTORE.>",
		"$JS.API.STREAM.PEER.>",
		"$JS.API.STREAM.LEADER.>",
		"$JS.API.ACCOUNT.>",
		"$JS.API.SERVER.>",
		"$JS.API.META.>",
		"$JS.API.CONSUMER.DURABLE.CREATE.>",
	}
	for _, s := range streams {
		d = append(d, "$JS.API.DIRECT.GET."+s) // unfiltered direct get (by sequence)
	}
	if !blobs {
		d = append(d, "$O.>")
	}
	return d
}

// Permissions generates the NATS permissions for a client's grants. replyTargets are the inbox prefixes the client may
// answer (see ReplyTargets); each one becomes a publish allow for its subtree. Response permissions (allow_responses)
// are never set, so the publish allow and deny lists govern every publish, responses included (ADR-0044). The output
// is deterministic (sorted, de-duplicated).
func Permissions(clientID string, grants []Grant, replyTargets []string) (jwt.Permissions, error) {
	if err := ValidateClientID(clientID); err != nil {
		return jwt.Permissions{}, err
	}
	var pub, sub []string
	streams := map[string]bool{DefaultStream: true}
	blobs := false
	sub = append(sub, InboxPrefix(clientID)+".>")
	for _, t := range replyTargets {
		if !validReplyTarget(t) {
			return jwt.Permissions{}, fmt.Errorf("invalid reply target %q", t)
		}
		pub = append(pub, t+".>")
	}
	for _, g := range grants {
		if err := g.Validate(); err != nil {
			return jwt.Permissions{}, fmt.Errorf("grant %+v: %w", g, err)
		}
		switch g.Action {
		case ActPublish, ActRequest:
			pub = append(pub, g.Subject)
		case ActReply:
			sub = append(sub, g.Subject)
		case ActSubscribe:
			s := g.stream()
			streams[s] = true
			sub = append(sub, g.Subject)
			pub = append(pub,
				"$JS.API.INFO",
				"$JS.API.STREAM.INFO."+s,
				"$JS.API.CONSUMER.CREATE."+s+".*."+g.Subject,
				"$JS.API.CONSUMER.INFO."+s+".*",
				"$JS.API.CONSUMER.MSG.NEXT."+s+".*",
				"$JS.API.DIRECT.GET."+s+"."+g.Subject,
				"$JS.ACK."+s+".>",
				"$JS.FC."+s+".>",
			)
		case ActDurable:
			s := g.stream()
			streams[s] = true
			n := DurableName(clientID, g.Name)
			pub = append(pub,
				"$JS.API.INFO",
				"$JS.API.STREAM.INFO."+s,
				"$JS.API.CONSUMER.CREATE."+s+"."+n+"."+g.Subject,
				"$JS.API.CONSUMER.INFO."+s+"."+n,
				"$JS.API.CONSUMER.MSG.NEXT."+s+"."+n,
				"$JS.API.CONSUMER.DELETE."+s+"."+n,
				"$JS.ACK."+s+"."+n+".>",
				"$JS.FC."+s+"."+n+".>",
			)
		case ActState:
			// HTTP-only: states have no NATS read path, so a state grant adds no NATS permission.
		case ActBlobs:
			blobs = true
			obj := "OBJ_" + BlobsBucket
			pub = append(pub,
				"$JS.API.INFO",
				"$JS.API.STREAM.INFO."+obj,
				"$O."+BlobsBucket+".>",
				"$JS.API.CONSUMER.CREATE."+obj+".*.$O."+BlobsBucket+".>",
				"$JS.API.CONSUMER.INFO."+obj+".*",
				"$JS.API.CONSUMER.MSG.NEXT."+obj+".*",
				// An object-store read removes the ephemeral consumer it created (the TypeScript client does it
				// when a get finishes). Scoped to the blobs stream: no other stream's consumers are reachable.
				"$JS.API.CONSUMER.DELETE."+obj+".*",
				"$JS.API.DIRECT.GET."+obj+".$O."+BlobsBucket+".>",
				"$JS.ACK."+obj+".>",
				"$JS.FC."+obj+".>",
			)
		}
	}
	streamList := make([]string, 0, len(streams))
	for s := range streams {
		streamList = append(streamList, s)
	}
	slices.Sort(streamList)
	if len(pub) == 0 {
		pub = []string{DenyAllSentinel}
	}
	perms := jwt.Permissions{
		Pub: jwt.Permission{Allow: uniq(pub), Deny: uniq(fixedPubDenies(streamList, blobs))},
		Sub: jwt.Permission{Allow: uniq(sub), Deny: []string{"$SYS.>", "$KV.>"}},
	}
	return perms, nil
}

func uniq(in []string) jwt.StringList {
	out := slices.Clone(in)
	slices.Sort(out)
	return jwt.StringList(slices.Compact(out))
}
