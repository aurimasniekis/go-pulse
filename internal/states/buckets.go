package states

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
)

// CompleteFromPending is the complete_from of a new or rebuilt window whose backfill has not run: readers treat the
// window as incomplete (partial), never as complete since the epoch. The catch-up (S5) replaces it (design §5.7.4).
const CompleteFromPending int64 = -1

// ErrNonFinite is returned by AddToBucket when an input or the merged result is NaN or ±Inf. The transaction is not
// touched, so the caller's commit is not poisoned (design §5.7).
var ErrNonFinite = errors.New("states: non-finite number in window bucket")

func finite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

// The helpers below are what the engine (S4) uses inside its commit transaction (docs/design/states.md §5.7); they
// own the SQL, so the bucket layout (bucket = floor(stream_ms / width_ms), 60 buckets per window) stays in one place.

// WindowStatus is the status row of one window.
type WindowStatus struct {
	Name         string
	DefHash      string
	WidthMS      int64
	CompleteFrom int64 // stream ms from which the buckets are complete; earlier history is partial
	Overflow     int64 // distinct keys evicted at the cap
}

// Pending reports that the window's backfill has not run, so its history is incomplete.
func (w WindowStatus) Pending() bool { return w.CompleteFrom < 0 }

// Bucket is the aggregate of one window bucket. Min and Max are nil while no event carried a number.
type Bucket struct {
	Bucket int64
	Count  int64
	Sum    float64
	Min    *float64
	Max    *float64
}

// Windows returns the window status rows of a state, by name.
func (s *Service) Windows(ctx context.Context, stateID string) ([]WindowStatus, error) {
	rows, err := s.db.R().QueryContext(ctx, "SELECT window, def_hash, width_ms, complete_from, overflow FROM state_windows WHERE state_id = ? ORDER BY window", stateID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WindowStatus
	for rows.Next() {
		var w WindowStatus
		if err := rows.Scan(&w.Name, &w.DefHash, &w.WidthMS, &w.CompleteFrom, &w.Overflow); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// Buckets returns a window's buckets, oldest first.
func (s *Service) Buckets(ctx context.Context, stateID, window string) ([]Bucket, error) {
	rows, err := s.db.R().QueryContext(ctx, "SELECT bucket, count, sum, min, max FROM state_window_buckets WHERE state_id = ? AND window = ? ORDER BY bucket", stateID, window)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Bucket
	for rows.Next() {
		var b Bucket
		var mn, mx sql.NullFloat64
		if err := rows.Scan(&b.Bucket, &b.Count, &b.Sum, &mn, &mx); err != nil {
			return nil, err
		}
		if mn.Valid {
			b.Min = &mn.Float64
		}
		if mx.Valid {
			b.Max = &mx.Float64
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// AddToBucket merges b into the window's bucket (count and sum add, min and max combine; nil leaves them alone).
// It returns ErrNonFinite, before any write, when b or the merged sum is not finite.
func AddToBucket(ctx context.Context, tx *sql.Tx, stateID, window string, b Bucket) error {
	if !finite(b.Sum) || (b.Min != nil && !finite(*b.Min)) || (b.Max != nil && !finite(*b.Max)) {
		return ErrNonFinite
	}
	var old float64
	switch err := tx.QueryRowContext(ctx, "SELECT sum FROM state_window_buckets WHERE state_id = ? AND window = ? AND bucket = ?", stateID, window, b.Bucket).Scan(&old); {
	case err == nil:
		if !finite(old + b.Sum) {
			return ErrNonFinite
		}
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO state_window_buckets(state_id, window, bucket, count, sum, min, max) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(state_id, window, bucket) DO UPDATE SET count = count + excluded.count, sum = sum + excluded.sum,
		min = CASE WHEN excluded.min IS NULL THEN min WHEN min IS NULL THEN excluded.min ELSE MIN(min, excluded.min) END,
		max = CASE WHEN excluded.max IS NULL THEN max WHEN max IS NULL THEN excluded.max ELSE MAX(max, excluded.max) END`,
		stateID, window, b.Bucket, b.Count, b.Sum, b.Min, b.Max)
	return err
}

// PruneBuckets deletes the buckets older than the given bucket index, which left the window.
func PruneBuckets(ctx context.Context, tx *sql.Tx, stateID, window string, below int64) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM state_window_buckets WHERE state_id = ? AND window = ? AND bucket < ?", stateID, window, below)
	return err
}

// TouchKey records a distinct key's last-seen stream time (the later of the old and new). A new key beyond maxKeys
// evicts the key with the oldest last-seen time and counts it in the window's overflow; evicted reports that.
func TouchKey(ctx context.Context, tx *sql.Tx, stateID, window, key string, lastSeen int64, maxKeys int) (evicted bool, err error) {
	if len(key) > MaxKeyBytes {
		return false, fmt.Errorf("states: window key is %d bytes, at most %d are allowed", len(key), MaxKeyBytes)
	}
	var one int
	switch err := tx.QueryRowContext(ctx, "SELECT 1 FROM state_window_keys WHERE state_id = ? AND window = ? AND key = ?", stateID, window, key).Scan(&one); {
	case err == nil:
		_, err = tx.ExecContext(ctx, "UPDATE state_window_keys SET last_seen = MAX(last_seen, ?) WHERE state_id = ? AND window = ? AND key = ?", lastSeen, stateID, window, key)
		return false, err
	case !errors.Is(err, sql.ErrNoRows):
		return false, err
	}
	var n int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM state_window_keys WHERE state_id = ? AND window = ?", stateID, window).Scan(&n); err != nil {
		return false, err
	}
	if n >= maxKeys {
		res, err := tx.ExecContext(ctx, `DELETE FROM state_window_keys WHERE state_id = ? AND window = ? AND key =
			(SELECT key FROM state_window_keys WHERE state_id = ? AND window = ? ORDER BY last_seen, key LIMIT 1)`, stateID, window, stateID, window)
		if err != nil {
			return false, err
		}
		if k, _ := res.RowsAffected(); k > 0 {
			evicted = true
			if _, err := tx.ExecContext(ctx, "UPDATE state_windows SET overflow = overflow + 1 WHERE state_id = ? AND window = ?", stateID, window); err != nil {
				return false, err
			}
		}
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO state_window_keys(state_id, window, key, last_seen) VALUES (?, ?, ?, ?)", stateID, window, key, lastSeen)
	return evicted, err
}

// PruneKeys deletes the keys last seen before the given stream time, which left the window.
func PruneKeys(ctx context.Context, tx *sql.Tx, stateID, window string, before int64) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM state_window_keys WHERE state_id = ? AND window = ? AND last_seen < ?", stateID, window, before)
	return err
}

// CountKeys returns the number of distinct keys kept for a window.
func (s *Service) CountKeys(ctx context.Context, stateID, window string) (int, error) {
	var n int
	err := s.db.R().QueryRowContext(ctx, "SELECT COUNT(*) FROM state_window_keys WHERE state_id = ? AND window = ?", stateID, window).Scan(&n)
	return n, err
}
