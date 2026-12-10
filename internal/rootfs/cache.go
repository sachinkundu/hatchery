package rootfs

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// DefaultTargetFreeBytes reserves 12 GiB minimum VM space plus 4 GiB build headroom.
const DefaultTargetFreeBytes uint64 = 16 << 30

// ErrInsufficientSpace indicates that even after LRU pruning, available disk
// space remains below the configured build target.
var ErrInsufficientSpace = errors.New("insufficient disk space for rootfs build")

// SweepStaleTempEntries removes leftover hidden build scratch directories and
// partial images (.stage-*, .ctx-*, .*.next) from imagesDir older than maxAge
// (or all non-skipped entries when maxAge <= 0). Any entry basename listed in
// skip is preserved so in-flight builds are never deleted.
func SweepStaleTempEntries(imagesDir string, maxAge time.Duration, skip map[string]struct{}) error {
	entries, err := os.ReadDir(imagesDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read images dir for temp sweep: %w", err)
	}
	cutoff := time.Now().Add(-maxAge)
	for _, entry := range entries {
		name := entry.Name()
		if !isTempBuildArtifact(name) {
			continue
		}
		if _, protected := skip[name]; protected {
			continue
		}
		if maxAge > 0 {
			info, err := entry.Info()
			if err != nil || info.ModTime().After(cutoff) {
				continue
			}
		}
		removeTree(filepath.Join(imagesDir, name))
	}
	return nil
}

func isTempBuildArtifact(name string) bool {
	if !strings.HasPrefix(name, ".") {
		return false
	}
	return strings.HasPrefix(name, ".stage-") ||
		strings.HasPrefix(name, ".ctx-") ||
		strings.HasSuffix(name, ".next")
}

// FreeSpace returns available unprivileged bytes on the filesystem containing dir.
func FreeSpace(dir string) (uint64, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(dir, &stat); err != nil {
		return 0, fmt.Errorf("statfs %s: %w", dir, err)
	}
	if stat.Bsize <= 0 {
		return 0, fmt.Errorf("statfs %s: invalid block size %d", dir, stat.Bsize)
	}
	return stat.Bavail * uint64(stat.Bsize), nil
}

type lruCandidate struct {
	name    string
	modTime time.Time
}

// PruneLRU removes the oldest unused *.ext4 images from imagesDir until
// freeSpaceFn(imagesDir) >= minFreeBytes or no eligible images remain.
// Any filename present in activeImages and any hidden/non-ext4 entry is skipped.
func PruneLRU(
	imagesDir string,
	minFreeBytes uint64,
	freeSpaceFn func(string) (uint64, error),
	activeImages map[string]struct{},
) ([]string, error) {
	if freeSpaceFn == nil {
		return nil, errors.New("free space function is required")
	}
	free, err := freeSpaceFn(imagesDir)
	if err != nil {
		return nil, err
	}
	if free >= minFreeBytes {
		return nil, nil
	}

	candidates, err := collectLRUCandidates(imagesDir, activeImages)
	if err != nil {
		return nil, err
	}

	var evicted []string
	for _, cand := range candidates {
		free, err = freeSpaceFn(imagesDir)
		if err != nil {
			return evicted, err
		}
		if free >= minFreeBytes {
			break
		}
		target := filepath.Join(imagesDir, cand.name)
		if err := os.Remove(target); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return evicted, fmt.Errorf("evict cached image %s: %w", cand.name, err)
		}
		evicted = append(evicted, cand.name)
	}
	return evicted, nil
}

func collectLRUCandidates(imagesDir string, activeImages map[string]struct{}) ([]lruCandidate, error) {
	entries, err := os.ReadDir(imagesDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read images dir %s: %w", imagesDir, err)
	}

	candidates := make([]lruCandidate, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".ext4") {
			continue
		}
		if _, active := activeImages[name]; active {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("stat cached image %s: %w", name, err)
		}
		if !info.Mode().IsRegular() {
			continue
		}
		candidates = append(candidates, lruCandidate{name: name, modTime: info.ModTime()})
	}

	slices.SortFunc(candidates, func(a, b lruCandidate) int {
		if a.modTime.Before(b.modTime) {
			return -1
		}
		if a.modTime.After(b.modTime) {
			return 1
		}
		return cmp.Compare(a.name, b.name)
	})
	return candidates, nil
}
