package diskusage

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStoreBytesSumsNestedFiles(t *testing.T) {
	dir := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(dir, "jetstream", "EVENTS", "msgs"), 0o755))
	must(os.WriteFile(filepath.Join(dir, "a.blk"), make([]byte, 1000), 0o600))
	must(os.WriteFile(filepath.Join(dir, "jetstream", "EVENTS", "msgs", "1.blk"), make([]byte, 2500), 0o600))
	must(os.WriteFile(filepath.Join(dir, "jetstream", "meta.inf"), make([]byte, 50), 0o600))
	got, err := StoreBytes(dir)
	if err != nil || got != 3550 {
		t.Fatalf("StoreBytes = %d, %v; want 3550", got, err)
	}
}

func TestStoreBytesMissingDir(t *testing.T) {
	if _, err := StoreBytes(filepath.Join(t.TempDir(), "nope")); err == nil {
		t.Fatal("want an error for a missing directory")
	}
}

func TestMeasureAndGet(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x"), make([]byte, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Measure(dir)
	if err != nil {
		t.Skipf("filesystem statistics unavailable: %v", err)
	}
	if s.StoreBytes != 4096 || s.FSSize <= 0 || s.FSAvail < 0 || s.FSAvail > s.FSSize {
		t.Fatalf("implausible stats: %+v", s)
	}
	g, ok := Get(dir)
	if !ok || g.StoreBytes != 4096 {
		t.Fatalf("Get = %+v, %v", g, ok)
	}
	// Within the TTL a new file is not seen.
	if err := os.WriteFile(filepath.Join(dir, "y"), make([]byte, 100), 0o600); err != nil {
		t.Fatal(err)
	}
	if g2, _ := Get(dir); g2.StoreBytes != 4096 {
		t.Fatalf("expected the cached value, got %+v", g2)
	}
	if _, ok := Get(""); ok {
		t.Fatal("empty dir must not be measured")
	}
}
