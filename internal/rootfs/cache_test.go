package rootfs

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestFreeSpace(t *testing.T) {
	free, err := FreeSpace(t.TempDir())
	if err != nil {
		t.Fatalf("FreeSpace: %v", err)
	}
	if free == 0 {
		t.Fatal("expected non-zero free space")
	}
}

func TestPruneLRU_EvictionOrderAndActiveProtection(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)

	createImage := func(name string, age time.Duration) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("ext4-bytes"), 0444); err != nil {
			t.Fatal(err)
		}
		ts := now.Add(-age)
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatal(err)
		}
	}

	// Oldest is active (must NOT be evicted).
	createImage("active-oldest.ext4", 5*time.Hour)
	createImage("unused-oldest.ext4", 4*time.Hour)
	// Same mtime tie-break by name ascending: "tie-a.ext4" before "tie-b.ext4".
	createImage("tie-b.ext4", 3*time.Hour)
	createImage("tie-a.ext4", 3*time.Hour)
	createImage("newest.ext4", 1*time.Hour)

	// Non-eligible entries that must never be touched.
	if err := os.WriteFile(filepath.Join(dir, ".inprogress.ext4.next"), []byte("tmp"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("keep"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "subdir.ext4"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("newest.ext4", filepath.Join(dir, "link.ext4")); err != nil {
		t.Fatal(err)
	}

	// Simulate free space increasing by 2 GiB per evicted image: start at 10 GiB, need 14 GiB -> evict 2 images.
	freeBytes := uint64(10 << 30)
	const minFree = uint64(14 << 30)
	freeFn := func(string) (uint64, error) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return 0, err
		}
		remaining := 0
		for _, e := range entries {
			if e.Name() == "unused-oldest.ext4" || e.Name() == "tie-a.ext4" || e.Name() == "tie-b.ext4" || e.Name() == "newest.ext4" {
				remaining++
			}
		}
		evictedCount := uint64(4 - remaining)
		return freeBytes + evictedCount*(2<<30), nil
	}

	active := map[string]struct{}{"active-oldest.ext4": {}}
	evicted, err := PruneLRU(dir, minFree, freeFn, active)
	if err != nil {
		t.Fatalf("PruneLRU: %v", err)
	}
	want := []string{"unused-oldest.ext4", "tie-a.ext4"}
	if !slices.Equal(evicted, want) {
		t.Fatalf("evicted = %v, want %v", evicted, want)
	}

	// Verify active, remaining unused, hidden, non-ext4, dir, and symlink still exist.
	for _, kept := range []string{
		"active-oldest.ext4",
		"tie-b.ext4",
		"newest.ext4",
		".inprogress.ext4.next",
		"notes.txt",
		"subdir.ext4",
		"link.ext4",
	} {
		if _, err := os.Lstat(filepath.Join(dir, kept)); err != nil {
			t.Errorf("expected %s to remain, got err: %v", kept, err)
		}
	}
	for _, gone := range want {
		if _, err := os.Lstat(filepath.Join(dir, gone)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected %s to be evicted, got err: %v", gone, err)
		}
	}
}

func TestPruneLRU_NoOpAndErrors(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "keep.ext4"), []byte("x"), 0444); err != nil {
		t.Fatal(err)
	}

	evicted, err := PruneLRU(dir, 10<<30, func(string) (uint64, error) { return 20 << 30, nil }, nil)
	if err != nil || len(evicted) != 0 {
		t.Fatalf("sufficient space: evicted=%v err=%v", evicted, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "keep.ext4")); err != nil {
		t.Fatalf("keep.ext4 unexpectedly removed: %v", err)
	}

	if _, err := PruneLRU(dir, 10<<30, nil, nil); err == nil {
		t.Fatal("expected error for nil freeSpaceFn")
	}

	boom := errors.New("statfs failed")
	if _, err := PruneLRU(dir, 10<<30, func(string) (uint64, error) { return 0, boom }, nil); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}

	// Missing directory returns cleanly with no evictions.
	missingDir := filepath.Join(dir, "does-not-exist")
	evicted, err = PruneLRU(missingDir, 10<<30, func(string) (uint64, error) { return 0, nil }, nil)
	if err != nil || len(evicted) != 0 {
		t.Fatalf("missing dir: evicted=%v err=%v", evicted, err)
	}
}

func TestSweepStaleTempEntries(t *testing.T) {
	dir := t.TempDir()
	oldTime := time.Now().Add(-4 * time.Hour)

	staleStage := filepath.Join(dir, ".stage-old")
	freshStage := filepath.Join(dir, ".stage-fresh")
	staleCtx := filepath.Join(dir, ".ctx-old")
	staleNext := filepath.Join(dir, ".repo-0123456789abcdef.ext4.999.next")
	cachedImg := filepath.Join(dir, "repo-0123456789abcdef.ext4")

	for _, d := range []string{staleStage, freshStage, staleCtx} {
		if err := os.MkdirAll(filepath.Join(d, "sub"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "sub", "f"), []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(staleNext, []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachedImg, []byte("valid"), 0444); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{staleStage, staleCtx, staleNext, cachedImg} {
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}

	// Protected in-flight temp entry is skipped even when older than maxAge.
	skip := map[string]struct{}{".ctx-old": {}}
	if err := SweepStaleTempEntries(dir, time.Hour, skip); err != nil {
		t.Fatalf("SweepStaleTempEntries(1h): %v", err)
	}
	for _, gone := range []string{staleStage, staleNext} {
		if _, err := os.Lstat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected stale temp %s to be removed, err=%v", gone, err)
		}
	}
	for _, kept := range []string{freshStage, staleCtx, cachedImg} {
		if _, err := os.Lstat(kept); err != nil {
			t.Errorf("expected %s to remain, err=%v", kept, err)
		}
	}

	// Sweep with maxAge == 0 and nil skip removes remaining temp entries, keeping cached images.
	if err := SweepStaleTempEntries(dir, 0, nil); err != nil {
		t.Fatalf("SweepStaleTempEntries(0): %v", err)
	}
	for _, gone := range []string{freshStage, staleCtx} {
		if _, err := os.Lstat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected %s removed on zero-age sweep, err=%v", gone, err)
		}
	}
	if _, err := os.Lstat(cachedImg); err != nil {
		t.Errorf("expected cachedImg preserved on zero-age sweep, err=%v", err)
	}
}
