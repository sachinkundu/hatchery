package packs

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"

	packsfs "hatchery/packs"
)

// EnvPacksDir is the environment variable naming an optional directory of
// platform packs on disk. When unset or blank, NewLoaderFromEnv falls back to
// the embedded built-in packs.
const EnvPacksDir = "HATCHERY_PACKS_DIR"

const (
	maxPackManifestBytes int64 = 64 << 10  // 64 KiB
	maxPackGuideBytes    int64 = 256 << 10 // 256 KiB
)

// ErrUnknownPlatform is returned by Loader.Get when a requested platform pack is not loaded.
var ErrUnknownPlatform = errors.New("packs: unknown platform")

// Loader serves validated platform packs loaded from the embedded packs FS or a directory on disk.
type Loader struct {
	packs map[string]Pack
	order []string
}

// NewEmbeddedLoader loads and validates all built-in platform packs embedded from packs/.
func NewEmbeddedLoader() (*Loader, error) {
	return newLoaderFromFS(packsfs.FS)
}

// NewLoaderFromEnv loads and validates platform packs from the directory specified by
// HATCHERY_PACKS_DIR, falling back to the embedded packs when unset or blank.
func NewLoaderFromEnv() (*Loader, error) {
	return NewLoader(os.Getenv(EnvPacksDir))
}

// NewLoader loads and validates platform packs from dir on disk, or from the built-in
// embedded packs FS when dir is empty/whitespace. Disk loading confines traversal via
// os.OpenRoot and rejects symlinks, non-regular files, and oversized files fail-closed.
func NewLoader(dir string) (*Loader, error) {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return NewEmbeddedLoader()
	}
	info, err := os.Stat(trimmed) //nolint:gosec // G703: operator-configured packs root directory (HATCHERY_PACKS_DIR)
	if err != nil {
		return nil, fmt.Errorf("packs: stat directory %q: %w", trimmed, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("packs: path %q is not a directory", trimmed)
	}
	root, err := os.OpenRoot(trimmed)
	if err != nil {
		return nil, fmt.Errorf("packs: open root %q: %w", trimmed, err)
	}
	defer func() { _ = root.Close() }()
	return newLoaderFromFS(root.FS())
}

func newLoaderFromFS(fsys fs.FS) (*Loader, error) {
	if fsys == nil {
		return nil, errors.New("packs: filesystem must not be nil")
	}
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, fmt.Errorf("packs: read root directory: %w", err)
	}

	loaded := make(map[string]Pack)
	var order []string
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			return nil, fmt.Errorf("packs: symlink %q is not allowed", name)
		}
		if !entry.IsDir() {
			if entry.Type().IsRegular() {
				continue
			}
			return nil, fmt.Errorf("packs: non-regular entry %q is not allowed", name)
		}
		pack, err := loadPackDir(fsys, name)
		if err != nil {
			return nil, err
		}
		loaded[pack.Config.Name] = pack
		order = append(order, pack.Config.Name)
	}

	if _, ok := loaded[DefaultPlatform]; !ok {
		return nil, fmt.Errorf("packs: required %q pack not found", DefaultPlatform)
	}
	slices.Sort(order)
	return &Loader{packs: loaded, order: order}, nil
}

func loadPackDir(fsys fs.FS, dirName string) (Pack, error) {
	if err := validatePackName(dirName); err != nil {
		return Pack{}, fmt.Errorf("packs: directory %q: %w", dirName, err)
	}
	if err := checkNonSymlinkDir(fsys, dirName); err != nil {
		return Pack{}, err
	}

	manifestPath := path.Join(dirName, manifestFilename)
	rawManifest, err := readRegularBounded(fsys, manifestPath, maxPackManifestBytes)
	if err != nil {
		return Pack{}, fmt.Errorf("packs: read %s: %w", manifestPath, err)
	}
	cfg, err := parsePackConfig(dirName, rawManifest)
	if err != nil {
		return Pack{}, err
	}

	guides := make(map[Hat]string, len(allHats))
	for _, hat := range allHats {
		guidePath := path.Join(dirName, hat.Filename())
		rawGuide, err := readRegularBounded(fsys, guidePath, maxPackGuideBytes)
		if err != nil {
			return Pack{}, fmt.Errorf("packs: read %s: %w", guidePath, err)
		}
		text := strings.TrimSpace(string(rawGuide))
		if text == "" {
			return Pack{}, fmt.Errorf("packs: guide %s is empty", guidePath)
		}
		guides[hat] = text
	}

	return buildPack(cfg, guides), nil
}

// Get returns the validated Pack for platform (case-insensitive).
// An empty platform resolves to the default pack; any unknown non-empty platform returns ErrUnknownPlatform.
func (l *Loader) Get(platform string) (Pack, error) {
	if l == nil {
		return Pack{}, errors.New("packs: loader is nil")
	}
	key := strings.ToLower(strings.TrimSpace(platform))
	if key == "" {
		key = DefaultPlatform
	}
	pack, ok := l.packs[key]
	if !ok {
		return Pack{}, fmt.Errorf("%w: %q (available: %s)", ErrUnknownPlatform, platform, strings.Join(l.order, ", "))
	}
	return pack.clone(), nil
}

// Default returns the built-in default platform pack.
func (l *Loader) Default() Pack {
	if l == nil {
		return Pack{}
	}
	return l.packs[DefaultPlatform].clone()
}

// Platforms returns the sorted names of all loaded platform packs.
func (l *Loader) Platforms() []string {
	if l == nil {
		return nil
	}
	return slices.Clone(l.order)
}

func lstatFS(fsys fs.FS, name string) (fs.FileInfo, error) {
	if rl, ok := fsys.(fs.ReadLinkFS); ok {
		return rl.Lstat(name)
	}
	return fs.Stat(fsys, name)
}

func checkNonSymlinkDir(fsys fs.FS, relDir string) error {
	info, err := lstatFS(fsys, relDir)
	if err != nil {
		return fmt.Errorf("packs: stat %q: %w", relDir, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("packs: symlink %q is not allowed", relDir)
	}
	if !info.IsDir() {
		return fmt.Errorf("packs: %q is not a directory", relDir)
	}
	return nil
}

func checkNoSymlinkParents(fsys fs.FS, relPath string) error {
	clean := path.Clean(relPath)
	if clean == "." || clean == "" || !fs.ValidPath(clean) {
		return fmt.Errorf("invalid relative path %q", relPath)
	}
	dir := path.Dir(clean)
	if dir == "." {
		return nil
	}
	parts := strings.Split(dir, "/")
	cur := ""
	for _, seg := range parts {
		if cur == "" {
			cur = seg
		} else {
			cur = cur + "/" + seg
		}
		if err := checkNonSymlinkDir(fsys, cur); err != nil {
			return err
		}
	}
	return nil
}

func readRegularBounded(fsys fs.FS, relPath string, maxBytes int64) ([]byte, error) {
	if err := checkNoSymlinkParents(fsys, relPath); err != nil {
		return nil, err
	}
	info, err := lstatFS(fsys, relPath)
	if err != nil {
		return nil, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return nil, fmt.Errorf("symlink %q is not allowed", relPath)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%q is not a regular file", relPath)
	}
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("%q exceeds maximum size of %d bytes", relPath, maxBytes)
	}

	f, err := fsys.Open(relPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%q is not a regular file", relPath)
	}
	if fi.Size() > maxBytes {
		return nil, fmt.Errorf("%q exceeds maximum size of %d bytes", relPath, maxBytes)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%q exceeds maximum size of %d bytes", relPath, maxBytes)
	}
	return data, nil
}

func regularFileExists(fsys fs.FS, relPath string) bool {
	if fsys == nil {
		return false
	}
	clean, err := validateSafeRelPathWithContext("path", relPath)
	if err != nil || clean == "" {
		return false
	}
	if err := checkNoSymlinkParents(fsys, clean); err != nil {
		return false
	}
	info, err := lstatFS(fsys, clean)
	if err != nil {
		return false
	}
	return info.Mode()&fs.ModeSymlink == 0 && info.Mode().IsRegular()
}
