package states

import (
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// busyWindows defines 256 states with four 1-minute windows each: 1 024 windows, PULSE_STATES_MAX_WINDOWS's default.
func busyWindows() []Input {
	defs := make([]Input, 256)
	for i := range defs {
		defs[i] = Input{Name: fmt.Sprintf("busy.s%03d", i), Filters: []string{fmt.Sprintf("evt.busy.s%03d", i)},
			Windows: []Window{{Name: "a", DurationSeconds: 60}, {Name: "b", DurationSeconds: 60, Value: "payload.n"},
				{Name: "c", DurationSeconds: 60, Where: "payload.n > 0", Value: "payload.n"}, {Name: "d", DurationSeconds: 60, Key: "payload.k"}},
			Value: "{'count': window.a.count, 'sum': window.b.sum, 'max': window.c.max, 'distinct': window.d.distinct}"}
	}
	return defs
}

// tickLatencies fills 1 024 busy 1-minute windows (an event in every 1-second bucket of every window) and then, each
// second, runs the tick at the boundary (every window loses its oldest bucket, 256 values are re-evaluated, all of it
// commits) before that second's events arrive: the worst case of §5.7.5, every window ticking every second. It
// returns the latency of each tick, from the start of the tick to the end of its commit, the part of it before the
// commit (pruning and evaluation, in memory) and, with a ref, the reference operation run just before each tick.
func tickLatencies(tb testing.TB, f *wfx, n int, ref *tickRef) (total, work, refs []time.Duration) {
	tb.Helper()
	var commitAt time.Time
	commits := 0
	f.e.o.crash = func(point string) bool { // a timestamp and a count, never a crash
		if point == "commit:tick" {
			commitAt = time.Now()
		}
		if strings.HasPrefix(point, "commit:") {
			commits++
		}
		return false
	}
	defer func() { f.e.o.crash = nil }()
	second := func(s int64) {
		for i := range 256 {
			f.process(base+s*1000+500, fmt.Sprintf("evt.busy.s%03d", i), fmt.Sprintf(`{"n":%d,"k":"k%d"}`, s%7, s%3))
		}
		f.commit()
	}
	for s := range int64(60) {
		second(s)
	}
	total, work = make([]time.Duration, 0, n), make([]time.Duration, 0, n)
	for s := int64(60); s < int64(60+n); s++ {
		if ref != nil {
			refs = append(refs, ref.run(tb))
		}
		before := f.e.tickCount.Load()
		commits = 0
		start := time.Now()
		f.tickAt(base + s*1000)
		total = append(total, time.Since(start))
		work = append(work, commitAt.Sub(start))
		if f.e.tickCount.Load() != before+1 {
			tb.Fatalf("second %d: no tick", s)
		}
		if commits != 1 { // one transaction, so one durable sync, per tick whatever the disk
			tb.Fatalf("second %d: the tick committed %d times, want once", s, commits)
		}
		second(s)
	}
	return total, work, refs
}

func p99(ds []time.Duration) time.Duration {
	s := slices.Clone(ds)
	slices.Sort(s)
	return s[(len(s)*99+99)/100-1]
}

func median(ds []time.Duration) time.Duration {
	s := slices.Clone(ds)
	slices.Sort(s)
	return s[len(s)/2]
}

// BenchmarkTickLatency: 1 024 busy 1-minute windows keep the tick latency p99 under 100 ms (§5.7.5).
//
//	go test ./internal/states -run '^$' -bench TickLatency
func BenchmarkTickLatency(b *testing.B) {
	f := newWfx(b, busyWindows()...)
	b.ResetTimer()
	lat, _, _ := tickLatencies(b, f, max(b.N, 100), nil)
	b.StopTimer()
	q := p99(lat)
	b.ReportMetric(float64(q.Microseconds())/1000, "p99-ms")
	if q >= 100*time.Millisecond && !raceEnabled {
		b.Fatalf("tick latency p99 %s, want < 100 ms", q)
	}
}

// The same check as BenchmarkTickLatency, short enough for CI's timing gate (make test-cost). The race detector
// slows SQLite and evaluation many times over, so the bound means nothing there and the test is skipped.
func TestTickLatency(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("timing gate: run without -race and -short (make test-cost)")
	}
	// A shared CI runner can be slow for tens of seconds at a time (a neighbour's I/O or CPU, a stalled fsync): a
	// failing run showed p99 186-218 ms with the test taking 2.5x its usual time. A real slowdown of the tick is
	// there in every run; contention is not. So the gate measures up to attempts times, each on a fresh engine, and
	// fails only when every attempt breaks a bound (ADR-0046).
	//
	// The database is on a memory filesystem (ADR-0048). On disk, the tick's commit (synchronous=FULL) waits for the
	// device to flush: about 90% of the tick here, and all of the tail on CI runners, whose disks stall for 100-300 ms
	// at a time. That is the runner's disk, not the engine. On tmpfs every SQLite statement, page write and fsync call
	// still runs; only the device's flush latency is left out, and tickLatencies checks that a tick is still one
	// commit.
	//
	// The p99 bound is §5.7.5's 100 ms. A slowdown of the engine is caught relative to the machine: CI runners differ
	// by 1.7x in speed (tick medians 15-26 ms, each with a tight tail), so no absolute median bound can tell a slow
	// runner from a regression. Before each tick the gate runs a reference operation (tickRef: the same SQL shape and
	// JSON encoding, no engine code); the median tick is 2.3-2.8x the median reference here, idle or with the CPU
	// shared 2x or 3x, while the medians themselves vary 2.7x. With a bound of 4, an injected 2x slowdown of the tick
	// fails idle and with the CPU shared 2x; 1.7x fails idle.
	const p99Bound, ratioBound = 100 * time.Millisecond, 4.0
	dir, onMem := memDir(t)
	where := "a memory filesystem"
	if !onMem {
		where = "disk (no memory filesystem: the device's flush latency is included)"
	}
	const attempts = 2
	// The first ticks are warm-up (page cache, allocator, SQLite statements) and are not measured. 300 samples make
	// the p99 the fourth-largest (index 296 of the sorted samples), which still moves with any real slowdown.
	const warmup, samples = 10, 300
	var f *wfx
	var failure string
	for attempt := 1; attempt <= attempts; attempt++ {
		adir := t.TempDir()
		if onMem {
			adir = filepath.Join(dir, fmt.Sprintf("attempt%d", attempt))
		}
		f = newWfxAt(t, filepath.Join(adir, "engine"), busyWindows()...)
		lat, work, refs := tickLatencies(t, f, warmup+samples, newTickRef(t, filepath.Join(adir, "ref")))
		lat, work, refs = lat[warmup:], work[warmup:], refs[warmup:]
		med, q := median(lat), p99(lat)
		ratio := float64(med) / float64(median(refs))
		t.Logf("attempt %d: database on %s: tick latency over %d ticks: median %s, p99 %s, max %s (before the commit: median %s, p99 %s); reference median %s, ratio %.2f",
			attempt, where, len(lat), med, q, slices.Max(lat), median(work), p99(work), median(refs), ratio)
		failure = ""
		switch {
		case q >= p99Bound:
			failure = fmt.Sprintf("tick latency p99 %s over %d ticks, want < %s", q, len(lat), p99Bound)
		case ratio >= ratioBound:
			failure = fmt.Sprintf("tick latency median %s is %.2fx the reference's %s over %d ticks, want < %.1fx", med, ratio, median(refs), len(lat), ratioBound)
		}
		if failure == "" {
			break
		}
		t.Logf("attempt %d: %s", attempt, failure)
	}
	if failure != "" {
		t.Fatalf("%s (in all %d attempts)", failure, attempts)
	}
	if v := f.value("busy.s000"); !strings.Contains(v, `"count":60`) || !strings.Contains(v, `"distinct":3`) {
		t.Fatalf("value %s", v)
	}
}

// Memory at the default window limit stays within the documented worst case (§5.5: ≈ 28 MiB at 1 024 windows):
// 1 024 windows, each with 60 full buckets and 256 distinct keys of 64 bytes. The estimate the engine reports
// (pulse_state_window_memory_bytes) must not be below what the heap holds.
func TestWindowMemoryAtDefaultLimits(t *testing.T) {
	if testing.Short() {
		t.Skip("short")
	}
	const windows = 1024
	d := &winDef{name: "w", durMs: 60_000, widthMs: 1_000, value: nil, key: nil}
	runtime.GC()
	var a, b runtime.MemStats
	runtime.ReadMemStats(&a)
	ws := make([]*window, windows)
	var estimate int64
	for i := range ws {
		w := newWindow(d, "h", CompleteFromPending)
		w.prune(base)
		for j := range int64(WindowBuckets) {
			if _, err := w.add(sample{idx: base/1000 - 59 + j, value: 1}, base); err != nil {
				t.Fatal(err)
			}
		}
		for k := range MaxWindowKeys {
			w.touch(fmt.Sprintf("%064d", k), base)
		}
		w.clean()
		ws[i] = w
		estimate += w.memBytes()
	}
	runtime.GC()
	runtime.ReadMemStats(&b)
	held := int64(b.HeapAlloc) - int64(a.HeapAlloc) //nolint:gosec // heap sizes fit int64
	const documented = 28 << 20
	t.Logf("%d windows at the caps: heap %.1f MiB, estimate %.1f MiB", windows, float64(held)/(1<<20), float64(estimate)/(1<<20))
	if held > documented {
		t.Errorf("windows hold %d bytes, over the documented %d", held, documented)
	}
	if estimate < held*9/10 {
		t.Errorf("the estimate %d is below what the heap holds (%d)", estimate, held)
	}
	runtime.KeepAlive(ws)
}
