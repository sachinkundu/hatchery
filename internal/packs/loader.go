package packs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"

	packsfs "hatchery/packs"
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

// NewLoader loads and validates platform packs from dir on disk, or from the built-in
// embedded packs FS when dir is empty/whitespace.
func NewLoader(dir string) (*Loader, error) {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return NewEmbeddedLoader()
	}
	info, err := os.Stat(trimmed)
	if err != nil {
		return nil, fmt.Errorf("packs: stat directory %q: %w", trimmed, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("packs: path %q is not a directory", trimmed)
	}
	return newLoaderFromFS(os.DirFS(trimmed))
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
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		pack, err := loadPackDir(fsys, entry.Name())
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

	manifestPath := path.Join(dirName, manifestFilename)
	rawManifest, err := fs.ReadFile(fsys, manifestPath)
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
		rawGuide, err := fs.ReadFile(fsys, guidePath)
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
