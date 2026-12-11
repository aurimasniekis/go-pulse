// Package states stores States definitions, current values, window status and window buckets in SQLite
// (docs/design/states.md §3, ADR-0024). The evaluation engine (S4) and the APIs build on it.
package states

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/aurimasniekis/go-pulse/internal/audit"
	"github.com/aurimasniekis/go-pulse/internal/config"
	"github.com/aurimasniekis/go-pulse/internal/states/expr"
	"github.com/aurimasniekis/go-pulse/internal/store"
	"github.com/aurimasniekis/go-pulse/pkg/pulse/envelope"
)

// Errors. ErrInvalid covers every refused definition, including limits (ErrLimit): the API answers 422.
var (
	ErrNotFound = errors.New("state not found")
	ErrInvalid  = errors.New("invalid state")
	ErrLimit    = errors.New("limit reached")
	ErrConflict = errors.New("state name already in use")
	ErrVersion  = errors.New("state was changed by someone else")
	// ErrBackfilling is returned by a reset while the state's backfill runs: the backfill would replace the reset.
	ErrBackfilling = errors.New("the state is being backfilled; try again when the backfill has finished")
)

// Visibility values.
const (
	Protected = "protected"
	Public    = "public"
)

// Backfill modes.
const (
	BackfillLast   = "last"
	BackfillReplay = "replay"
	BackfillNone   = "none"
)

// Bounds of a definition (design §2, §4, §5.7).
const (
	MaxNameBytes        = 128
	MaxDescriptionBytes = 512
	MaxFilters          = 8
	MaxInitialBytes     = expr.MaxValueBytes
	MaxWindowsPerState  = 4
	MinTTL              = 10
	MaxTTL              = 30 * 24 * 3600
	MinWindowSeconds    = 60
	MaxWindowSeconds    = 7 * 24 * 3600
	MinBackfillSeconds  = 60
	MaxBackfillSeconds  = 7 * 24 * 3600
	WindowBuckets       = 60
	MaxWindowKeys       = 256
	MaxKeyBytes         = 64
)

var (
	nameRe       = regexp.MustCompile(`^[a-z0-9_-]+(\.[a-z0-9_-]+){0,3}$`)
	windowNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
)

// Window is a sliding aggregate over a state's matching events (§5.7).
type Window struct {
	Name            string `json:"name"`
	DurationSeconds int    `json:"duration_seconds"`
	Where           string `json:"where,omitempty"`
	Value           string `json:"value,omitempty"`
	Key             string `json:"key,omitempty"`
}

// Hash identifies the window's definition: a change makes the engine rebuild its buckets (§5.7.4).
func (w Window) Hash() string {
	b, _ := json.Marshal(w)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// WidthMS is the bucket width: duration / 60.
func (w Window) WidthMS() int64 { return int64(w.DurationSeconds) * 1000 / WindowBuckets }

// Input is a state definition to create or replace.
type Input struct {
	Name            string
	Description     string
	Filters         []string
	Set             string // empty: "true"
	Clear           string
	Value           string
	Initial         json.RawMessage // empty: null
	TTLSeconds      int
	Visibility      string // empty: protected
	PublicTimes     bool
	Windows         []Window
	Backfill        string // empty: last
	BackfillSeconds int
	ChangeEvents    bool
	Enabled         bool
	Version         int // updates only: the version the caller read
}

// State is a stored definition.
type State struct {
	ID              string          `json:"id"`
	Name            string          `json:"name"`
	Description     string          `json:"description"`
	Filters         []string        `json:"filters"`
	Set             string          `json:"set"`
	Clear           string          `json:"clear"`
	Value           string          `json:"value"`
	Initial         json.RawMessage `json:"initial"`
	TTLSeconds      int             `json:"ttl_seconds"`
	Visibility      string          `json:"visibility"`
	PublicTimes     bool            `json:"public_times"`
	Windows         []Window        `json:"windows"`
	Backfill        string          `json:"backfill"`
	BackfillSeconds int             `json:"backfill_seconds"`
	ChangeEvents    bool            `json:"change_events"`
	Enabled         bool            `json:"enabled"`
	Version         int             `json:"version"`
	CreatedAt       time.Time       `json:"created_at"`
	UpdatedAt       time.Time       `json:"updated_at"`
	// Backfilling is true while a backfill of the state is pending or running (§5.4, §5.7.4): the live engine skips
	// the state, and reads serve the value it had before.
	Backfilling bool         `json:"backfilling"`
	Current     CurrentValue `json:"current"`
}

// CurrentValue is a state's committed value and counters (state_values).
type CurrentValue struct {
	Active        bool            `json:"active"`
	Value         json.RawMessage `json:"value"`
	Since         time.Time       `json:"since,omitzero"`
	ChangedAt     time.Time       `json:"changed_at,omitzero"`
	ExpiresAt     time.Time       `json:"expires_at,omitzero"`
	SourceSeq     int64           `json:"source_seq,omitempty"`
	SourceSubject string          `json:"source_subject,omitempty"`
	SourceEventID string          `json:"source_event_id,omitempty"`
	Matched       int64           `json:"matched"`
	Errors        int64           `json:"errors"`
	LastError     string          `json:"last_error,omitempty"`
	LastErrorAt   time.Time       `json:"last_error_at,omitzero"`
	Revision      int64           `json:"revision"`
	PublishedRev  int64           `json:"published_rev"`
	// BackfillNote says why the last backfill was partial or failed ('' when it was complete); BackfillAt is when it
	// was committed.
	BackfillNote string    `json:"backfill_note,omitempty"`
	BackfillAt   time.Time `json:"backfill_at,omitzero"`
	cause        string    // the cause of the last change (event, ttl, reset, …), for a republished change event
}

// Limits are the operator's caps (PULSE_STATES_MAX, PULSE_STATES_MAX_WINDOWS, PULSE_STATES_MAX_PROGRAM_BYTES,
// PULSE_STATES_PUBLIC).
type Limits struct {
	MaxStates  int
	MaxWindows int
	// MaxProgramBytes is the budget for the estimated size of all compiled expressions (programBytes); 0 means the
	// default, config.StatesMaxProgramBytesDefault.
	MaxProgramBytes int64
	Public          bool // PULSE_STATES_PUBLIC: public states may be created
}

// Validate checks the ranges of design §5.5.
func (l Limits) Validate() error {
	if l.MaxStates < 1 || l.MaxStates > config.StatesMaxCeiling {
		return fmt.Errorf("states: max states must be between 1 and %d", config.StatesMaxCeiling)
	}
	if l.MaxWindows < 0 || l.MaxWindows > min(MaxWindowsPerState*l.MaxStates, config.StatesMaxCeiling) {
		return fmt.Errorf("states: max windows must be between 0 and 4 × max states (at most %d)", config.StatesMaxCeiling)
	}
	if l.MaxProgramBytes < 0 {
		return errors.New("states: max program bytes must not be negative")
	}
	return nil
}

// Service stores state definitions. Values are written only by the engine (design §5.2): resets go through it, and
// definition changes make it reload.
type Service struct {
	db     *store.DB
	limits Limits
	now    func() time.Time
	engine *Engine // set by NewEngine
	// actWake wakes the action dispatcher (RunActions) after a commit queued deliveries.
	actWake chan struct{}
}

// wakeActions wakes the action dispatcher. It does not block.
func (s *Service) wakeActions() {
	select {
	case s.actWake <- struct{}{}:
	default:
	}
}

// ErrNoEngine is returned by operations that need the engine (Reset) when none runs.
var ErrNoEngine = errors.New("the states engine is not running")

// definitionsChanged tells the engine to reread the definitions.
func (s *Service) definitionsChanged() {
	if s.engine != nil {
		s.engine.Reload()
	}
}

// all returns every state with its committed value (the engine's load).
func (s *Service) all(ctx context.Context) ([]*State, error) {
	rows, err := s.db.R().QueryContext(ctx, "SELECT "+stateCols+stateFrom+" ORDER BY s.name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*State
	for rows.Next() {
		st, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// New returns a service. Limits are checked on creation only: lowering them never deletes anything.
func New(db *store.DB, l Limits) (*Service, error) {
	if err := l.Validate(); err != nil {
		return nil, err
	}
	if l.MaxProgramBytes == 0 {
		l.MaxProgramBytes = config.StatesMaxProgramBytesDefault
	}
	return &Service{db: db, limits: l, now: store.Now, actWake: make(chan struct{}, 1)}, nil
}

// programTotal returns the estimated size of the compiled expressions of every state, leaving out the state skip
// (empty for none). It sums the figure kept with each state (states.program_bytes), so it parses nothing.
func programTotal(ctx context.Context, tx queryer, skip string) (int64, error) {
	var total int64
	err := tx.QueryRowContext(ctx, "SELECT COALESCE(SUM(program_bytes), 0) FROM states WHERE id != ?", skip).Scan(&total)
	return total, err
}

// refreshProgramBytes recomputes states.program_bytes of every state: the estimate may change between versions and
// states written before the column existed have 0.
func refreshProgramBytes(ctx context.Context, db *store.DB) error {
	return db.Write(ctx, func(tx *sql.Tx) error {
		fixes, err := staleProgramBytes(ctx, tx)
		if err != nil {
			return err
		}
		for id, n := range fixes {
			if _, err := tx.ExecContext(ctx, "UPDATE states SET program_bytes = ? WHERE id = ?", n, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// staleProgramBytes returns the current estimate of each state whose stored figure differs.
func staleProgramBytes(ctx context.Context, tx *sql.Tx) (map[string]int64, error) {
	rows, err := tx.QueryContext(ctx, "SELECT id, set_expr, clear_expr, value_expr, windows, program_bytes FROM states")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	fixes := map[string]int64{}
	for rows.Next() {
		var id, set, clear, value, windows string
		var have int64
		if err := rows.Scan(&id, &set, &clear, &value, &windows, &have); err != nil {
			return nil, err
		}
		var ws []Window
		_ = json.Unmarshal([]byte(windows), &ws) // a row this package wrote
		if n := programsBytes(set, clear, value, ws); n != have {
			fixes[id] = n
		}
	}
	return fixes, rows.Err()
}

// programsBytes is the estimated size of the compiled expressions of one state definition.
func programsBytes(set, clear, value string, ws []Window) int64 {
	n := programBytes(set) + programBytes(clear) + programBytes(value)
	for _, w := range ws {
		n += programBytes(w.Where) + programBytes(w.Value) + programBytes(w.Key)
	}
	return n
}

func programLimitErr(total, limit int64) error {
	return limitErr("the compiled expressions of all states would take about %s, over the budget of %s (PULSE_STATES_MAX_PROGRAM_BYTES); "+
		"shorten the expressions, delete states or ask the operator to raise the budget", byteSize(total), byteSize(limit))
}

func byteSize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d bytes", n)
}

// CheckLimits first refills the stored program estimates (they may differ after an upgrade), then logs a warning for each limit the stored definitions exceed (a limit lowered below the current use).
// Nothing is deleted or disabled: the limits only block creating and growing states.
func (s *Service) CheckLimits(ctx context.Context, log *slog.Logger) error {
	if err := refreshProgramBytes(ctx, s.db); err != nil {
		return fmt.Errorf("states: refresh program sizes: %w", err)
	}
	ns, nw, err := usage(ctx, s.db.R())
	if err != nil {
		return err
	}
	if ns > s.limits.MaxStates {
		log.Warn("states: more states than PULSE_STATES_MAX; none are deleted, no state can be created", "states", ns, "limit", s.limits.MaxStates)
	}
	if nw > s.limits.MaxWindows {
		log.Warn("states: more windows than PULSE_STATES_MAX_WINDOWS; none are deleted, no window can be added", "windows", nw, "limit", s.limits.MaxWindows)
	}
	total, err := programTotal(ctx, s.db.R(), "")
	if err != nil {
		return err
	}
	if total > s.limits.MaxProgramBytes {
		log.Warn("states: the compiled expressions exceed PULSE_STATES_MAX_PROGRAM_BYTES; none are deleted, no state can grow",
			"estimated_bytes", total, "limit", s.limits.MaxProgramBytes)
	}
	return nil
}

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

// ValidateName checks the name grammar (§2) and the reserved pulse name and pulse. prefix.
func ValidateName(n string) error {
	if len(n) > MaxNameBytes || !nameRe.MatchString(n) {
		return invalid("name must be 1–4 dot-separated tokens of [a-z0-9_-], at most %d bytes", MaxNameBytes)
	}
	if n == "pulse" || strings.HasPrefix(n, "pulse.") {
		return invalid("the name pulse and names starting with pulse. are reserved")
	}
	return nil
}

// insideChangeEvents reports whether a filter only matches (or starts inside) evt.pulse.state.
func insideChangeEvents(f string) bool {
	return f == "evt.pulse.state" || strings.HasPrefix(f, "evt.pulse.state.")
}

func checkExpr(kind, src string) error {
	if len(src) > expr.MaxSourceBytes {
		return invalid("%s: expression is %d bytes, at most %d are allowed", kind, len(src), expr.MaxSourceBytes)
	}
	return nil
}

// normalize validates in and fills defaults. Expression syntax is not compiled here: the engine's compile step owns it.
func (in *Input) normalize() error {
	if err := ValidateName(in.Name); err != nil {
		return err
	}
	if len(in.Description) > MaxDescriptionBytes {
		return invalid("description is longer than %d bytes", MaxDescriptionBytes)
	}
	if n := len(in.Filters); n < 1 || n > MaxFilters {
		return invalid("filters: need 1 to %d subject filters", MaxFilters)
	}
	seen := map[string]bool{}
	for _, f := range in.Filters {
		if err := envelope.ValidateFilter(f); err != nil {
			return invalid("filters: %v", err)
		}
		if insideChangeEvents(f) {
			return invalid("filter %q is inside evt.pulse.state.>, which carries state change events", f)
		}
		if seen[f] {
			return invalid("filter %q is listed twice", f)
		}
		seen[f] = true
	}
	if in.Set == "" {
		in.Set = "true"
	}
	for k, v := range map[string]string{"set": in.Set, "clear": in.Clear, "value": in.Value} {
		if err := checkExpr(k, v); err != nil {
			return err
		}
	}
	if len(bytes.TrimSpace(in.Initial)) == 0 {
		in.Initial = json.RawMessage("null")
	}
	var c bytes.Buffer
	if err := json.Compact(&c, in.Initial); err != nil {
		return invalid("initial is not valid JSON")
	}
	if c.Len() > MaxInitialBytes {
		return invalid("initial is %d bytes as JSON, at most %d are allowed", c.Len(), MaxInitialBytes)
	}
	in.Initial = json.RawMessage(c.Bytes())
	if in.TTLSeconds != 0 && (in.TTLSeconds < MinTTL || in.TTLSeconds > MaxTTL) {
		return invalid("ttl_seconds must be 0 or between %d and %d", MinTTL, MaxTTL)
	}
	switch in.Visibility {
	case "":
		in.Visibility = Protected
	case Protected, Public:
	default:
		return invalid("visibility must be protected or public")
	}
	switch in.Backfill {
	case "":
		in.Backfill = BackfillLast
	case BackfillLast, BackfillReplay, BackfillNone:
	default:
		return invalid("backfill must be last, replay or none")
	}
	if in.BackfillSeconds != 0 && (in.BackfillSeconds < MinBackfillSeconds || in.BackfillSeconds > MaxBackfillSeconds) {
		return invalid("backfill_seconds must be 0 or between %d and %d", MinBackfillSeconds, MaxBackfillSeconds)
	}
	if in.BackfillSeconds != 0 && in.Backfill != BackfillReplay {
		return invalid("backfill_seconds applies only with backfill replay")
	}
	if in.Windows == nil {
		in.Windows = []Window{}
	}
	return ValidateWindows(in.Windows)
}

// ValidateWindows checks a state's windows (§5.7): at most 4, unique names, 60 s … 7 d in whole minutes.
func ValidateWindows(ws []Window) error {
	if len(ws) > MaxWindowsPerState {
		return invalid("windows: at most %d per state", MaxWindowsPerState)
	}
	names := map[string]bool{}
	for _, w := range ws {
		if !windowNameRe.MatchString(w.Name) {
			return invalid("window name %q must match %s", w.Name, windowNameRe)
		}
		if names[w.Name] {
			return invalid("window %q is defined twice", w.Name)
		}
		names[w.Name] = true
		if w.DurationSeconds < MinWindowSeconds || w.DurationSeconds > MaxWindowSeconds || w.DurationSeconds%60 != 0 {
			return invalid("window %q: duration_seconds must be a multiple of 60 between %d and %d", w.Name, MinWindowSeconds, MaxWindowSeconds)
		}
		for k, v := range map[string]string{"where": w.Where, "value": w.Value, "key": w.Key} {
			if err := checkExpr("window "+w.Name+" "+k, v); err != nil {
				return err
			}
		}
	}
	return nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

const stateCols = "s.id, s.name, s.description, s.filters, s.set_expr, s.clear_expr, s.value_expr, s.initial, s.ttl_seconds, s.visibility, " +
	"s.public_times, s.windows, s.backfill, s.backfill_seconds, s.change_events, s.enabled, s.version, s.created_at, s.updated_at, " +
	"v.active, v.value, v.since, v.changed_at, v.expires_at, v.source_seq, v.source_subject, v.source_event_id, v.matched, v.errors, " +
	"v.last_error, v.last_error_at, v.revision, v.published_rev, v.cause, v.backfill_note, v.backfill_at, " +
	"EXISTS(SELECT 1 FROM state_backfills b WHERE b.state_id = s.id)"

const stateFrom = " FROM states s JOIN state_values v ON v.state_id = s.id"

func scan(row interface{ Scan(...any) error }) (*State, error) {
	var (
		s                                   State
		filters, windows, initial, curValue string
		pt, ce, en, active                  int
		created, updated                    int64
		since, changed, expires, seq, errAt sql.NullInt64
		backfillAt                          sql.NullInt64
		backfilling                         int
		srcSubject, srcID, lastErr          sql.NullString
	)
	if err := row.Scan(&s.ID, &s.Name, &s.Description, &filters, &s.Set, &s.Clear, &s.Value, &initial, &s.TTLSeconds, &s.Visibility, &pt,
		&windows, &s.Backfill, &s.BackfillSeconds, &ce, &en, &s.Version, &created, &updated, &active, &curValue, &since, &changed,
		&expires, &seq, &srcSubject, &srcID, &s.Current.Matched, &s.Current.Errors, &lastErr, &errAt, &s.Current.Revision,
		&s.Current.PublishedRev, &s.Current.cause, &s.Current.BackfillNote, &backfillAt, &backfilling); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(filters), &s.Filters); err != nil {
		return nil, fmt.Errorf("states: stored filters of %s: %w", s.ID, err)
	}
	if err := json.Unmarshal([]byte(windows), &s.Windows); err != nil {
		return nil, fmt.Errorf("states: stored windows of %s: %w", s.ID, err)
	}
	if s.Windows == nil {
		s.Windows = []Window{}
	}
	s.Initial = json.RawMessage(initial)
	s.PublicTimes, s.ChangeEvents, s.Enabled = pt == 1, ce == 1, en == 1
	s.CreatedAt, s.UpdatedAt = store.FromMs(created), store.FromMs(updated)
	c := &s.Current
	c.Active, c.Value = active == 1, json.RawMessage(curValue)
	ts := func(n sql.NullInt64) time.Time {
		if !n.Valid {
			return time.Time{}
		}
		return store.FromMs(n.Int64)
	}
	c.Since, c.ChangedAt, c.ExpiresAt, c.LastErrorAt = ts(since), ts(changed), ts(expires), ts(errAt)
	c.SourceSeq, c.SourceSubject, c.SourceEventID, c.LastError = seq.Int64, srcSubject.String, srcID.String, lastErr.String
	c.BackfillAt = ts(backfillAt)
	s.Backfilling = backfilling == 1
	return &s, nil
}

// Get returns one state with its committed value.
func (s *Service) Get(ctx context.Context, id string) (*State, error) {
	return getFrom(s.db.R().QueryRowContext(ctx, "SELECT "+stateCols+stateFrom+" WHERE s.id = ?", id))
}

// GetByName returns the state with that name.
func (s *Service) GetByName(ctx context.Context, name string) (*State, error) {
	return getFrom(s.db.R().QueryRowContext(ctx, "SELECT "+stateCols+stateFrom+" WHERE s.name = ?", name))
}

func getFrom(row *sql.Row) (*State, error) {
	st, err := scan(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return st, err
}

// ListOptions pages through states by name.
type ListOptions struct {
	After string // the last name of the previous page
	Limit int    // default 100, at most 500
}

// List returns states ordered by name, one page at a time.
func (s *Service) List(ctx context.Context, o ListOptions) ([]*State, error) {
	if o.Limit <= 0 {
		o.Limit = 100
	}
	o.Limit = min(o.Limit, 501) // a page is at most 500; the API asks for one more to see whether another page follows
	rows, err := s.db.R().QueryContext(ctx, "SELECT "+stateCols+stateFrom+" WHERE s.name > ? ORDER BY s.name LIMIT ?", o.After, o.Limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*State{}
	for rows.Next() {
		st, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// Usage returns the number of states and windows in use, and the limits, for the dashboard and the limit checks.
func (s *Service) Usage(ctx context.Context) (states, windows int, l Limits, err error) {
	states, windows, err = usage(ctx, s.db.R())
	return states, windows, s.limits, err
}

type queryer interface {
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
}

func usage(ctx context.Context, q queryer) (states, windows int, err error) {
	err = q.QueryRowContext(ctx, "SELECT (SELECT COUNT(*) FROM states), (SELECT COUNT(*) FROM state_windows)").Scan(&states, &windows)
	return
}

func uniqueViolation(err error) bool { return err != nil && strings.Contains(err.Error(), "UNIQUE") }

// auditDetails are the audited fields: the full expressions are not secrets, and an auditor needs to see them.
func (in *Input) auditDetails() map[string]any {
	return map[string]any{"name": in.Name, "visibility": in.Visibility, "public_times": in.PublicTimes, "change_events": in.ChangeEvents,
		"filters": in.Filters, "enabled": in.Enabled, "ttl_seconds": in.TTLSeconds, "set": in.Set, "clear": in.Clear, "value": in.Value,
		"windows": in.Windows, "backfill": in.Backfill}
}

func windowRow(ctx context.Context, tx *sql.Tx, id string, w Window) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO state_windows(state_id, window, def_hash, width_ms, complete_from) VALUES (?, ?, ?, ?, ?)",
		id, w.Name, w.Hash(), w.WidthMS(), CompleteFromPending)
	return err
}

func limitErr(format string, a ...any) error {
	return fmt.Errorf("%w: %w: %s", ErrInvalid, ErrLimit, fmt.Sprintf(format, a...))
}

// Create stores a new state, cleared at its initial value. It refuses names in use, a public state while the server
// switch is off, and anything beyond the state and window limits.
func (s *Service) Create(ctx context.Context, in Input, actor audit.Actor) (*State, error) {
	c, err := in.Compile(ctx)
	if err != nil {
		return nil, err
	}
	return s.CreateCompiled(ctx, c, actor)
}

// CreateCompiled is Create for a definition the caller has compiled (Input.Compile), so a request compiles once.
func (s *Service) CreateCompiled(ctx context.Context, c *Compiled, actor audit.Actor) (*State, error) {
	in := c.in
	if in.Visibility == Public && !s.limits.Public {
		return nil, invalid("public states are disabled on this server (PULSE_STATES_PUBLIC is off)")
	}
	filters, _ := json.Marshal(in.Filters)
	windows, _ := json.Marshal(in.Windows)
	id := strings.ToLower(ulid.MustNew(ulid.Now(), rand.Reader).String())
	now := store.Ms(s.now())
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		ns, nw, err := usage(ctx, tx)
		if err != nil {
			return err
		}
		if ns >= s.limits.MaxStates {
			return limitErr("at most %d states (PULSE_STATES_MAX)", s.limits.MaxStates)
		}
		if nw+len(in.Windows) > s.limits.MaxWindows {
			return limitErr("at most %d windows in total (PULSE_STATES_MAX_WINDOWS)", s.limits.MaxWindows)
		}
		own := programsBytes(in.Set, in.Clear, in.Value, in.Windows)
		if total, err := programTotal(ctx, tx, ""); err != nil {
			return err
		} else if total+own > s.limits.MaxProgramBytes {
			return programLimitErr(total+own, s.limits.MaxProgramBytes)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO states(id, name, description, filters, set_expr, clear_expr, value_expr, initial, ttl_seconds, visibility,
			public_times, windows, backfill, backfill_seconds, change_events, enabled, version, created_at, updated_at, program_bytes)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?)`,
			id, in.Name, in.Description, string(filters), in.Set, in.Clear, in.Value, string(in.Initial), in.TTLSeconds, in.Visibility,
			boolInt(in.PublicTimes), string(windows), in.Backfill, in.BackfillSeconds, boolInt(in.ChangeEvents), boolInt(in.Enabled), now, now, own); err != nil {
			if uniqueViolation(err) {
				return fmt.Errorf("%w: %q", ErrConflict, in.Name)
			}
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO state_values(state_id, active, value) VALUES (?, 0, ?)", id, string(in.Initial)); err != nil {
			return err
		}
		for _, w := range in.Windows {
			if err := windowRow(ctx, tx, id, w); err != nil {
				return err
			}
		}
		// The backfill request commits with the state, so a crash before the engine ran it cannot leave the state
		// silently at its initial value: the engine finds the request at its next start (§5.4).
		if in.Enabled && (in.Backfill != BackfillNone || len(in.Windows) > 0) {
			if err := requestBackfill(ctx, tx, id, true, "create", now); err != nil {
				return err
			}
		}
		return audit.Insert(ctx, tx, actor, "state.create", id, audit.OK, in.auditDetails())
	})
	if err != nil {
		return nil, err
	}
	s.definitionsChanged()
	return s.Get(ctx, id)
}

// Update replaces a state's definition if in.Version is the stored version. Windows whose definition (or whose state's
// filters) changed get fresh status rows, which drops their buckets and keys so the engine rebuilds them (§5.7.4);
// unchanged windows keep theirs. Making a state public is refused while the server switch is off; a state that is
// already public may still be edited then. Lowered limits never block an update that adds no window.
func (s *Service) Update(ctx context.Context, id string, in Input, actor audit.Actor) (*State, error) {
	c, err := in.Compile(ctx)
	if err != nil {
		return nil, err
	}
	return s.UpdateCompiled(ctx, id, c, actor)
}

// UpdateCompiled is Update for a definition the caller has compiled (Input.Compile), so a request compiles once.
func (s *Service) UpdateCompiled(ctx context.Context, id string, c *Compiled, actor audit.Actor) (*State, error) {
	in := c.in
	filters, _ := json.Marshal(in.Filters)
	windows, _ := json.Marshal(in.Windows)
	now := store.Ms(s.now())
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		cur, err := scan(tx.QueryRowContext(ctx, "SELECT "+stateCols+stateFrom+" WHERE s.id = ?", id))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if cur.Version != in.Version {
			return fmt.Errorf("%w: have version %d, got %d", ErrVersion, cur.Version, in.Version)
		}
		if in.Visibility == Public && cur.Visibility != Public && !s.limits.Public {
			return invalid("public states are disabled on this server (PULSE_STATES_PUBLIC is off)")
		}
		if grow := len(in.Windows) - len(cur.Windows); grow > 0 {
			if _, nw, err := usage(ctx, tx); err != nil {
				return err
			} else if nw+grow > s.limits.MaxWindows {
				return limitErr("at most %d windows in total (PULSE_STATES_MAX_WINDOWS)", s.limits.MaxWindows)
			}
		}
		// The program budget: only an update that grows the state's expressions can be refused by it.
		own := programsBytes(in.Set, in.Clear, in.Value, in.Windows)
		if grow := own - programsBytes(cur.Set, cur.Clear, cur.Value, cur.Windows); grow > 0 {
			if total, err := programTotal(ctx, tx, id); err != nil {
				return err
			} else if now := total + own; now > s.limits.MaxProgramBytes {
				return programLimitErr(now, s.limits.MaxProgramBytes)
			}
		}
		// Windows: keep the rows of unchanged ones, replace the rest.
		filtersChanged := !slices.Equal(cur.Filters, in.Filters)
		old := map[string]Window{}
		for _, w := range cur.Windows {
			old[w.Name] = w
		}
		keep := map[string]bool{}
		var add []Window
		for _, w := range in.Windows {
			if o, ok := old[w.Name]; ok && o == w && !filtersChanged && cur.Enabled {
				keep[w.Name] = true
			} else {
				add = append(add, w)
			}
		}
		for _, w := range cur.Windows {
			if !keep[w.Name] {
				if _, err := tx.ExecContext(ctx, "DELETE FROM state_windows WHERE state_id = ? AND window = ?", id, w.Name); err != nil {
					return err
				}
			}
		}
		for _, w := range add {
			if err := windowRow(ctx, tx, id, w); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE states SET name = ?, description = ?, filters = ?, set_expr = ?, clear_expr = ?, value_expr = ?, initial = ?,
			ttl_seconds = ?, visibility = ?, public_times = ?, windows = ?, backfill = ?, backfill_seconds = ?, change_events = ?, enabled = ?,
			version = version + 1, updated_at = ?, program_bytes = ? WHERE id = ?`,
			in.Name, in.Description, string(filters), in.Set, in.Clear, in.Value, string(in.Initial), in.TTLSeconds, in.Visibility,
			boolInt(in.PublicTimes), string(windows), in.Backfill, in.BackfillSeconds, boolInt(in.ChangeEvents), boolInt(in.Enabled), now, own, id); err != nil {
			if uniqueViolation(err) {
				return fmt.Errorf("%w: %q", ErrConflict, in.Name)
			}
			return err
		}
		// The value is the engine's. Enabling the state or changing what its value derives from re-derives it per its
		// backfill mode; replaced windows are rebuilt (§5.4, §5.7.4). The request commits with the definition.
		if in.Enabled {
			rederive := !cur.Enabled || rulesChanged(cur, &in)
			if rederive || len(add) > 0 {
				reason := "update"
				if !cur.Enabled {
					reason = "enable"
				}
				if err := requestBackfill(ctx, tx, id, rederive, reason, now); err != nil {
					return err
				}
			}
		}
		d := in.auditDetails()
		d["changed"] = changedFields(cur, &in)
		return audit.Insert(ctx, tx, actor, "state.update", id, audit.OK, d)
	})
	if err != nil {
		return nil, err
	}
	s.definitionsChanged()
	return s.Get(ctx, id)
}

// Delete removes a state with its value, windows, buckets and keys.
func (s *Service) Delete(ctx context.Context, id string, actor audit.Actor) error {
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		var name, vis string
		if err := tx.QueryRowContext(ctx, "SELECT name, visibility FROM states WHERE id = ?", id).Scan(&name, &vis); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM states WHERE id = ?", id); err != nil {
			return err
		}
		return audit.Insert(ctx, tx, actor, "state.delete", id, audit.OK, map[string]any{"name": name, "visibility": vis})
	})
	if err == nil {
		s.definitionsChanged()
	}
	return err
}

// Reset clears a state to its initial value (an admin action, audited). The engine applies it through its commit
// path (design §5.2): after it has caught up, at engine time, in one transaction with the pending event window and
// the audit entry. A state that is already cleared at its initial value is left alone besides the audit entry.
func (s *Service) Reset(ctx context.Context, id string, actor audit.Actor) (*State, error) {
	var name string
	if err := s.db.R().QueryRowContext(ctx, "SELECT name FROM states WHERE id = ?", id).Scan(&name); errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	if s.engine == nil {
		return nil, ErrNoEngine
	}
	err := s.engine.reset(ctx, id, func(tx *sql.Tx, wasActive bool) error {
		return audit.Insert(ctx, tx, actor, "state.reset", id, audit.OK, map[string]any{"name": name, "was_active": wasActive})
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// requestBackfill records a pending backfill of a state (state_backfills) inside the caller's transaction. A request
// that is already pending is renewed: its generation increases (a running catch-up for the older one is cancelled and
// started again), it re-derives the value if either request does, and it keeps skip_from, the point after which the
// live engine stopped applying events to the state.
func requestBackfill(ctx context.Context, tx *sql.Tx, id string, rederive bool, reason string, now int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO state_backfills(state_id, gen, rederive, reason, requested_at) VALUES (?, 1, ?, ?, ?)
		ON CONFLICT(state_id) DO UPDATE SET gen = gen + 1, rederive = MAX(rederive, excluded.rederive), reason = excluded.reason,
		requested_at = excluded.requested_at`, id, boolInt(rederive), reason, now)
	return err
}

// rulesChanged reports whether an update changes what the state's value derives from: its filters, rules, initial
// value, TTL or backfill settings (a description, name or visibility change does not).
func rulesChanged(cur *State, in *Input) bool {
	return !slices.Equal(cur.Filters, in.Filters) || cur.Set != in.Set || cur.Clear != in.Clear || cur.Value != in.Value ||
		string(cur.Initial) != string(in.Initial) || cur.TTLSeconds != in.TTLSeconds || cur.Backfill != in.Backfill ||
		cur.BackfillSeconds != in.BackfillSeconds
}

// Backfill re-derives a state's value from history on demand (an admin action, audited; §5.4, §7). It only records
// the request: the engine runs it like a backfill after a definition change. A disabled state is refused (it is
// frozen; enabling it backfills it anyway).
func (s *Service) Backfill(ctx context.Context, id string, actor audit.Actor) (*State, error) {
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		var name string
		var enabled int
		if err := tx.QueryRowContext(ctx, "SELECT name, enabled FROM states WHERE id = ?", id).Scan(&name, &enabled); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if enabled != 1 {
			return invalid("the state is disabled; enable it to backfill it")
		}
		if err := requestBackfill(ctx, tx, id, true, "admin", store.Ms(s.now())); err != nil {
			return err
		}
		return audit.Insert(ctx, tx, actor, "state.backfill", id, audit.OK, map[string]any{"name": name})
	})
	if err != nil {
		return nil, err
	}
	s.definitionsChanged()
	return s.Get(ctx, id)
}

// changedFields names the definition fields an update changes, for the audit entry.
func changedFields(cur *State, in *Input) []string {
	out := []string{}
	add := func(changed bool, name string) {
		if changed {
			out = append(out, name)
		}
	}
	add(cur.Name != in.Name, "name")
	add(cur.Description != in.Description, "description")
	add(!slices.Equal(cur.Filters, in.Filters), "filters")
	add(cur.Set != in.Set, "set")
	add(cur.Clear != in.Clear, "clear")
	add(cur.Value != in.Value, "value")
	add(string(cur.Initial) != string(in.Initial), "initial")
	add(cur.TTLSeconds != in.TTLSeconds, "ttl_seconds")
	add(cur.Visibility != in.Visibility, "visibility")
	add(cur.PublicTimes != in.PublicTimes, "public_times")
	add(!slices.Equal(cur.Windows, in.Windows), "windows")
	add(cur.Backfill != in.Backfill, "backfill")
	add(cur.BackfillSeconds != in.BackfillSeconds, "backfill_seconds")
	add(cur.ChangeEvents != in.ChangeEvents, "change_events")
	add(cur.Enabled != in.Enabled, "enabled")
	return out
}
