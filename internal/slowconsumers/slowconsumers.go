// Package slowconsumers finds out who the NATS server disconnected as a slow consumer. The server only counts them in
// VARZ (slow_consumers); the identity survives in the closed connection list (CONNZ state=closed), whose entries keep
// the close reason, the connection name, the authenticated user, the pending bytes at the time and the subscriptions.
// The list is a ring of max_closed_clients entries (10000 by default), so an old event can age out: callers treat a
// count without a matching event as "not attributed".
package slowconsumers

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aurimasniekis/go-pulse/internal/metrics"
	"github.com/aurimasniekis/go-pulse/internal/sysapi"
)

// Scan bounds: at most maxPages requests of pageSize closed connections (newest first) per refresh, so one refresh
// costs a few small system requests and looks back over the most recent pageSize*maxPages closes.
const (
	pageSize = 512
	maxPages = 4
	// maxSubjects is how many subscription subjects an event carries.
	maxSubjects = 8
	// seenCap bounds the de-duplication set that keeps the Prometheus counter exact.
	seenCap = 4096
	// maxEvents is how many events are kept (the newest).
	maxEvents = 200
)

// reasonPrefix starts the close reason of a slow consumer: "Slow Consumer (Pending Bytes)" or "(Write Deadline)".
const reasonPrefix = "Slow Consumer"

// Event is one connection the server closed as a slow consumer.
type Event struct {
	Time     time.Time `json:"time"`
	CID      uint64    `json:"cid"`
	Kind     string    `json:"kind"`
	Reason   string    `json:"reason"`
	Pending  int       `json:"pending_bytes"`
	ConnName string    `json:"connection_name,omitempty"`
	IP       string    `json:"ip,omitempty"`
	// ClientID and ClientName are the Pulse client the connection authenticated as; empty when it is not one
	// (for example pulsed's own connections) or the client has been deleted.
	ClientID   string   `json:"client_id,omitempty"`
	ClientName string   `json:"client_name,omitempty"`
	Subs       uint32   `json:"subscription_count"`
	Subjects   []string `json:"subjects,omitempty"`
	start      time.Time
}

// Label names the consumer for humans: the Pulse client, else the connection name, else the address.
func (e Event) Label() string {
	switch {
	case e.ClientName != "":
		return e.ClientName
	case e.ConnName != "":
		return e.ConnName
	case e.IP != "":
		return "connection from " + e.IP
	}
	return fmt.Sprintf("connection %d", e.CID)
}

// ClientRef is a Pulse client.
type ClientRef struct {
	ID   string
	Name string
}

// Resolver maps NATS user keys to Pulse clients.
type Resolver func(ctx context.Context) (map[string]ClientRef, error)

// Tracker reads slow-consumer events from the server. It is safe for concurrent use.
type Tracker struct {
	sys     *sysapi.Client
	resolve Resolver
	now     func() time.Time

	mu          sync.Mutex
	events      []Event // newest first
	at          time.Time
	seen        map[string]struct{}
	seenList    []string
	started     time.Time // closes before this happened before pulsed started and are not counted
	hasSubjects bool
	checked     int64 // the VARZ slow_consumers total at the last Check
	retries     int   // scans in a row that found nothing new although the total grew
}

// New returns a tracker. resolve may be nil (events are then not attributed to Pulse clients).
func New(sys *sysapi.Client, resolve Resolver) *Tracker {
	return &Tracker{sys: sys, resolve: resolve, now: time.Now, seen: map[string]struct{}{}, started: time.Now()}
}

// Recent returns the slow-consumer events at or after since, newest first, at most limit (0: all kept). A refresh
// reads the closed connection list unless the last one is newer than maxAge; subjects asks for the subscription
// subjects too (a request each for the newest events), which only the System page needs.
func (t *Tracker) Recent(ctx context.Context, since time.Time, limit int, maxAge time.Duration, subjects bool) ([]Event, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.at.IsZero() || t.now().Sub(t.at) > maxAge || (subjects && !t.hasSubjects) {
		if _, err := t.refresh(ctx, subjects); err != nil {
			return nil, err
		}
	}
	var out []Event
	for _, e := range t.events {
		if e.Time.Before(since) {
			break
		}
		out = append(out, e)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

// Check reads the closed connection list when the server's slow consumer total grew since the last check (or
// since pulsed started), so the Prometheus counter and the kept events follow the server whether or not anyone is
// watching. When the total did not grow it costs nothing. A total that went down means the server restarted: the
// list is read again (it may already hold new closes), then the total is taken as the new baseline. The total is
// not taken as checked while a scan finds no new event (the server counts a slow consumer before it saves the
// closed entry), up to maxRetries scans: a route or gateway slow consumer never shows up in the list.
func (t *Tracker) Check(ctx context.Context, total int64) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if total == t.checked {
		return nil
	}
	if total <= 0 {
		t.checked, t.retries = total, 0
		return nil
	}
	n, err := t.refresh(ctx, false)
	if err != nil {
		return err
	}
	if n == 0 && total > t.checked && t.retries < maxRetries {
		t.retries++
		return nil
	}
	t.checked, t.retries = total, 0
	return nil
}

const maxRetries = 3

// refresh reads the closed list and returns how many events were new to the counter.
func (t *Tracker) refresh(ctx context.Context, subjects bool) (int, error) {
	evs, err := t.scan(ctx, subjects)
	if err != nil {
		return 0, err
	}
	t.events, t.at, t.hasSubjects = evs, t.now(), subjects
	return t.count(evs), nil
}

// count feeds the per-client Prometheus counter once per event. Closes from before pulsed started are skipped:
// they were not seen as they happened, and the counter starts at zero with the process.
func (t *Tracker) count(evs []Event) int {
	n := 0
	for i := len(evs) - 1; i >= 0; i-- {
		e := evs[i]
		if e.Time.Before(t.started) {
			continue
		}
		if t.remember(e) {
			metrics.SlowConsumerDisconnects.WithLabelValues(counterLabel(e)).Inc()
			n++
		}
	}
	return n
}

// remember reports whether e is new.
func (t *Tracker) remember(e Event) bool {
	k := fmt.Sprintf("%d/%d", e.CID, e.start.UnixNano())
	if _, ok := t.seen[k]; ok {
		return false
	}
	t.seen[k] = struct{}{}
	t.seenList = append(t.seenList, k)
	if len(t.seenList) > seenCap {
		delete(t.seen, t.seenList[0])
		t.seenList = t.seenList[1:]
	}
	return true
}

// counterLabel keeps the counter's cardinality bounded by the number of Pulse clients.
func counterLabel(e Event) string {
	if e.ClientName != "" {
		return e.ClientName
	}
	return "other"
}

func (t *Tracker) scan(ctx context.Context, subjects bool) ([]Event, error) {
	var refs map[string]ClientRef
	if t.resolve != nil {
		if m, err := t.resolve(ctx); err == nil {
			refs = m
		}
	}
	var out []Event
	// Paging by offset is not a snapshot: a close between two pages shifts the entries, so one may show up twice.
	dup := map[string]struct{}{}
	for page := range maxPages {
		cz, err := t.sys.Connz(ctx, sysapi.ConnzOptions{State: sysapi.ConnClosed, Sort: "stop", Auth: true, Limit: pageSize, Offset: page * pageSize})
		if err != nil {
			return nil, err
		}
		for _, c := range cz.Conns {
			if !strings.HasPrefix(c.Reason, reasonPrefix) {
				continue
			}
			e := event(c, refs)
			k := fmt.Sprintf("%d/%d", e.CID, e.start.UnixNano())
			if _, ok := dup[k]; ok {
				continue
			}
			dup[k] = struct{}{}
			out = append(out, e)
		}
		if len(cz.Conns) < pageSize {
			break
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	if len(out) > maxEvents {
		out = out[:maxEvents]
	}
	if subjects {
		t.fillSubjects(ctx, out)
	}
	return out, nil
}

// fillSubjects adds the subscription subjects to the newest events, best effort (a request each, so only a few).
func (t *Tracker) fillSubjects(ctx context.Context, evs []Event) {
	for i := range evs {
		if i >= 10 {
			return
		}
		cz, err := t.sys.Connz(ctx, sysapi.ConnzOptions{State: sysapi.ConnClosed, CID: evs[i].CID, Subs: true, Limit: 1})
		if err != nil {
			return
		}
		for _, c := range cz.Conns {
			if c.Cid == evs[i].CID && c.Start.Equal(evs[i].start) {
				evs[i].Subjects = subjects(c.Subs)
			}
		}
	}
}

func event(c sysapi.ConnInfo, refs map[string]ClientRef) Event {
	e := Event{CID: c.Cid, Kind: strings.ToLower(c.Kind), Reason: c.Reason, Pending: c.Pending, ConnName: c.Name,
		IP: c.IP, Subs: c.NumSubs, start: c.Start}
	if e.Kind == "" {
		e.Kind = "client"
	}
	if c.Stop != nil {
		e.Time = *c.Stop
	} else {
		e.Time = c.LastActivity
	}
	if r, ok := refs[c.AuthorizedUser]; ok && c.AuthorizedUser != "" {
		e.ClientID, e.ClientName = r.ID, r.Name
	}
	return e
}

// subjects returns the distinct subscription subjects, capped, without the per-connection inbox subjects.
func subjects(subs []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range subs {
		if strings.HasPrefix(s, "_INBOX.") || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
		if len(out) == maxSubjects {
			break
		}
	}
	return out
}

// Summarize groups events by consumer for an alert summary, e.g.
// "media-indexer (client): 1 slow-consumer disconnect, pending 3.2 MiB". At most max groups are named.
func Summarize(evs []Event, max int) string {
	type group struct {
		label   string
		kind    string
		n       int
		pending int
	}
	var groups []*group
	idx := map[string]*group{}
	for _, e := range evs {
		k := e.Kind + "/" + e.Label()
		g := idx[k]
		if g == nil {
			g = &group{label: e.Label(), kind: e.Kind}
			idx[k] = g
			groups = append(groups, g)
		}
		g.n++
		g.pending = max2(g.pending, e.Pending)
	}
	parts := make([]string, 0, len(groups))
	for i, g := range groups {
		if i == max {
			parts = append(parts, fmt.Sprintf("%d more", len(groups)-max))
			break
		}
		s := fmt.Sprintf("%s (%s), %d slow-consumer disconnect", g.label, g.kind, g.n)
		if g.n != 1 {
			s += "s"
		}
		if g.pending > 0 {
			s += ", pending " + FormatBytes(int64(g.pending))
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "; ")
}

func max2(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// FormatBytes renders a byte count with a binary unit, e.g. "3.2 MiB".
func FormatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 4; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTP"[exp])
}
