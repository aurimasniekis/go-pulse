package states

import (
	"encoding/json"
	"maps"
	"time"

	"github.com/aurimasniekis/go-pulse/internal/store"
)

// Entry is a state's committed value as readers see it (design §6). Reads never touch SQLite or NATS: they are
// answered from the engine's in-memory snapshot, swapped after each commit.
type Entry struct {
	ID          string
	Name        string
	Active      bool
	Value       json.RawMessage
	Since       time.Time
	ChangedAt   time.Time
	ExpiresAt   time.Time
	Enabled     bool
	Visibility  string
	PublicTimes bool
	Initial     json.RawMessage
	Revision    int64
}

// At returns the entry as of now, applying an expiry the sweeper has not committed yet (§5.5: reads apply expiry on
// the fly, so a late sweep is never visible). The result matches what the sweep will commit. A disabled state keeps
// its value (§4), so neither applies to it.
func (en Entry) At(now time.Time) Entry {
	if en.Enabled && en.Active && !en.ExpiresAt.IsZero() && !now.Before(en.ExpiresAt) {
		if string(en.Value) != string(en.Initial) {
			en.ChangedAt = en.ExpiresAt
		}
		en.Active, en.Value, en.Since, en.ExpiresAt = false, en.Initial, en.ExpiresAt, time.Time{}
	}
	return en
}

type snapshot struct {
	byName map[string]*Entry
	byID   map[string]*Entry
}

// readNow is the clock of reads (§5.2): the wall clock while the engine is caught up; while it lags, engine time (the
// newest processed stream time), because a backlog event can still renew a TTL the wall clock has passed. Before the
// engine has processed any event of the backlog, nothing expires on read.
func (e *Engine) readNow() time.Time {
	if st := e.status.Load(); st.CaughtUp {
		return e.o.Now()
	}
	if ms := e.newestPub.Load(); ms > 0 {
		return store.FromMs(ms)
	}
	return time.Time{}
}

// Lookup returns the committed state with that name, with expiry applied at the read clock.
func (e *Engine) Lookup(name string) (Entry, bool) {
	en, ok := e.snap.Load().byName[name]
	if !ok {
		return Entry{}, false
	}
	return en.At(e.readNow()), true
}

// Entries returns every committed state (unordered), with expiry applied.
func (e *Engine) Entries() []Entry {
	s := e.snap.Load()
	now := e.readNow()
	out := make([]Entry, 0, len(s.byID))
	for _, en := range s.byID {
		out = append(out, en.At(now))
	}
	return out
}

func (e *Engine) entry(d *stateDef, v *val) *Entry {
	return &Entry{ID: d.st.ID, Name: d.st.Name, Active: v.active, Value: json.RawMessage(v.value), Since: store.FromMs(v.since),
		ChangedAt: store.FromMs(v.changedAt), ExpiresAt: store.FromMs(v.expiresAt), Enabled: d.st.Enabled,
		Visibility: d.st.Visibility, PublicTimes: d.st.PublicTimes, Initial: json.RawMessage(d.initial), Revision: v.revision}
}

// Memory estimate of a state (§5.5, pulse_state_memory_bytes): its definition and compiled programs, its value (held
// once: the snapshot entry shares it) and the fixed parts of the value, the entry and the definition.
//
// A compiled program keeps its AST, the cost-budget patches and the bytecode. Measured with expr-lang v1.18.1: about
// 1.6 KiB for "window.opens.count", 8.7 KiB for the 62-byte reducer of §4.3 (b) and 97 KiB for a 621-byte expression
// at the 256-node cap, so the estimate grows with the source length.
const (
	programBase    = 256
	programPerByte = 160
	stateOverhead  = 2 << 10
)

func programBytes(src string) int64 {
	if src == "" {
		return 0
	}
	return programBase + programPerByte*int64(len(src))
}

func definitionBytes(st *State) int64 {
	n := int64(len(st.ID) + len(st.Name) + len(st.Description) + 2*len(st.Initial))
	for _, f := range st.Filters {
		n += int64(len(f))
	}
	for _, s := range []string{st.Set, st.Clear, st.Value} {
		n += int64(len(s)) + programBytes(s)
	}
	for _, w := range st.Windows {
		n += int64(len(w.Name))
		for _, s := range []string{w.Where, w.Value, w.Key} {
			n += int64(len(s)) + programBytes(s)
		}
	}
	return n + stateOverhead
}

// rebuildSnapshot builds the snapshot from every committed value (start, definition changes).
func (e *Engine) rebuildSnapshot() {
	s := &snapshot{byName: make(map[string]*Entry, len(e.defs)), byID: make(map[string]*Entry, len(e.defs))}
	var mem int64
	for id, d := range e.defs {
		if v := e.vals[id]; v != nil {
			en := e.entry(d, v)
			s.byName[en.Name], s.byID[id] = en, en
			mem += d.size + int64(len(v.value))
		}
	}
	e.stateMem = mem
	e.snap.Store(s)
}

// updateSnapshot replaces the entries of the committed states ids.
func (e *Engine) updateSnapshot(ids []string) {
	old := e.snap.Load()
	s := &snapshot{byName: maps.Clone(old.byName), byID: maps.Clone(old.byID)}
	if s.byName == nil {
		s.byName = map[string]*Entry{}
	}
	if s.byID == nil {
		s.byID = map[string]*Entry{}
	}
	for _, id := range ids {
		d, v := e.defs[id], e.vals[id]
		if d == nil || v == nil {
			continue
		}
		if prev := s.byID[id]; prev != nil {
			if prev.Name != d.st.Name {
				delete(s.byName, prev.Name)
			}
			e.stateMem -= int64(len(prev.Value))
		} else {
			e.stateMem += d.size
		}
		e.stateMem += int64(len(v.value))
		en := e.entry(d, v)
		s.byName[en.Name], s.byID[id] = en, en
	}
	e.snap.Store(s)
}
