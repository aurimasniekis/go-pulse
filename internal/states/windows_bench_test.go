package states

import (
	"fmt"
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
// returns the latency of each tick, from the start of the tick to the end of its commit.
func tickLatencies(tb testing.TB, f *wfx, n int) []time.Duration {
	tb.Helper()
	second := func(s int64) {
		for i := range 256 {
			f.process(base+s*1000+500, fmt.Sprintf("evt.busy.s%03d", i), fmt.Sprintf(`{"n":%d,"k":"k%d"}`, s%7, s%3))
		}
		f.commit()
	}
	for s := range int64(60) {
		second(s)
	}
	out := make([]time.Duration, 0, n)
	for s := int64(60); s < int64(60+n); s++ {
		before := f.e.tickCount.Load()
		start := time.Now()
		f.tickAt(base + s*1000)
		out = append(out, time.Since(start))
		if f.e.tickCount.Load() != before+1 {
			tb.Fatalf("second %d: no tick", s)
		}
		second(s)
	}
	return out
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
	lat := tickLatencies(b, f, max(b.N, 100))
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
	// fails only when every attempt breaks a bound. The bounds themselves (p99 < 100 ms, median < 50 ms) are unchanged
	// (ADR-0046); the median bound is what catches a 2x slowdown, since the median here is about 28 ms.
	const attempts = 2
	// The first ticks are warm-up (page cache, allocator, SQLite statements) and are not measured. 300 samples make
	// the p99 the third-largest, which still moves with any real slowdown.
	const warmup, samples = 10, 300
	var f *wfx
	var failure string
	for attempt := 1; attempt <= attempts; attempt++ {
		f = newWfx(t, busyWindows()...)
		lat := tickLatencies(t, f, warmup+samples)[warmup:]
		med, q := median(lat), p99(lat)
		t.Logf("attempt %d: tick latency over %d ticks: median %s, p99 %s, max %s", attempt, len(lat), med, q, slices.Max(lat))
		failure = ""
		switch {
		case q >= 100*time.Millisecond:
			failure = fmt.Sprintf("tick latency p99 %s over %d ticks, want < 100 ms", q, len(lat))
		case med >= 50*time.Millisecond:
			failure = fmt.Sprintf("tick latency median %s over %d ticks, want < 50 ms", med, len(lat))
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
