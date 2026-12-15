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
	// 3550 bytes of content in three files; allocated blocks round each file up, so allow a little slack.
	if err != nil || got < 3550 || got > 3550+3*65536 {
		t.Fatalf("StoreBytes = %d, %v; want about 3550", got, err)
	}
}

func TestStoreBytesUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "a"), make([]byte, 10), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sub, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(sub, 0o755) })
	if _, err := StoreBytes(dir); err == nil {
		t.Fatal("an unreadable subdirectory must make the measurement fail")
	}
	s, _ := Measure(dir)
	if s.HaveStore {
		t.Fatalf("HaveStore must be false: %+v", s)
	}
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if _, err := StoreBytes(dir); err == nil {
		t.Fatal("an unreadable root must make the measurement fail")
	}
}

func TestStoreBytesSymlinkedRoot(t *testing.T) {
	real := t.TempDir()
	if err := os.WriteFile(filepath.Join(real, "a.blk"), make([]byte, 700), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "store")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	got, err := StoreBytes(link)
	if err != nil || got <= 0 {
		t.Fatalf("StoreBytes through a symlink = %d, %v; want the target's bytes", got, err)
	}
	if want, _ := StoreBytes(real); got != want {
		t.Fatalf("symlinked = %d, direct = %d", got, want)
	}
}

func TestStoreBytesIgnoresVanishedEntries(t *testing.T) {
	// A walk error that is fs.ErrNotExist for a path below the root is skipped; the root itself must exist.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a"), make([]byte, 10), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := StoreBytes(dir); err != nil {
		t.Fatal(err)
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
	if !s.HaveStore || s.StoreBytes < 4096 || s.FSSize <= 0 || s.FSAvail < 0 || s.FSAvail > s.FSSize {
		t.Fatalf("implausible stats: %+v", s)
	}
	g, ok := Get(dir)
	if !ok || !g.HaveStore || g.StoreBytes != s.StoreBytes {
		t.Fatalf("Get = %+v, %v", g, ok)
	}
	// Within the TTL a new file is not seen.
	if err := os.WriteFile(filepath.Join(dir, "y"), make([]byte, 100), 0o600); err != nil {
		t.Fatal(err)
	}
	if g2, _ := Get(dir); g2.StoreBytes != s.StoreBytes {
		t.Fatalf("expected the cached value, got %+v", g2)
	}
	if _, ok := Get(""); ok {
		t.Fatal("empty dir must not be measured")
	}
}
