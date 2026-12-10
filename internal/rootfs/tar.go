package rootfs

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

const (
	maxSymlinkHops       = 40
	maxExtractFileBytes  = 4 << 30
	maxExtractTotalBytes = 12 << 30
)

type deferredDirMode struct {
	path string
	mode fs.FileMode
}

type extractOptions struct {
	maxTotal            int64
	preserveOwnership   bool
	allowAbsSymlinkDest bool
	allowPOSIXBackslash bool
}

// ExtractTarStream unpacks a container rootfs tar archive stream into dstRoot
// while preserving permissions and ownership (when running as root) and
// preventing tar-slip path traversal, symlink escapes, and decompression bombs.
func ExtractTarStream(r io.Reader, dstRoot string) error {
	return extractTarStreamWithOpts(r, dstRoot, extractOptions{
		maxTotal:            maxExtractTotalBytes,
		preserveOwnership:   true,
		allowAbsSymlinkDest: true,
		allowPOSIXBackslash: os.PathSeparator == '/',
	})
}

// ExtractTarGzFile unpacks a gzip-compressed workspace archive file into dstRoot
// with a total extracted byte cap. Unlike container rootfs exports, workspace
// archives do not restore host ownership, setuid/setgid bits, or absolute symlinks.
func ExtractTarGzFile(archivePath, dstRoot string, maxBytes int64) error {
	f, err := os.Open(archivePath) //nolint:gosec // archivePath is validated by caller
	if err != nil {
		return fmt.Errorf("open archive: %w", err)
	}
	defer func() { _ = f.Close() }()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("open gzip stream: %w", err)
	}
	defer func() { _ = gz.Close() }()

	if maxBytes <= 0 {
		maxBytes = maxExtractTotalBytes
	}
	return extractTarStreamWithOpts(gz, dstRoot, extractOptions{
		maxTotal:            maxBytes,
		preserveOwnership:   false,
		allowAbsSymlinkDest: false,
		allowPOSIXBackslash: false,
	})
}

func extractTarStreamWithOpts(r io.Reader, dstRoot string, opts extractOptions) error {
	cleanRoot := filepath.Clean(dstRoot)
	if err := os.MkdirAll(cleanRoot, 0755); err != nil { //nolint:gosec // rootfs staging root must be readable by guest UID 1000
		return fmt.Errorf("create extract root: %w", err)
	}

	tr := tar.NewReader(r)
	var totalWritten int64
	var deferred []deferredDirMode

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar header: %w", err)
		}
		written, dm, hasDeferred, err := extractTarEntry(tr, cleanRoot, hdr, opts.maxTotal-totalWritten, opts)
		if err != nil {
			return err
		}
		totalWritten += written
		if hasDeferred {
			deferred = append(deferred, dm)
		}
	}

	for _, dm := range slices.Backward(deferred) {
		if err := os.Chmod(dm.path, dm.mode); err != nil {
			return fmt.Errorf("apply directory mode %s: %w", dm.path, err)
		}
	}
	return nil
}

func extractTarEntry(
	tr *tar.Reader,
	cleanRoot string,
	hdr *tar.Header,
	remaining int64,
	opts extractOptions,
) (int64, deferredDirMode, bool, error) {
	rel, err := cleanTarRelPath(hdr.Name, opts.allowPOSIXBackslash)
	if err != nil {
		return 0, deferredDirMode{}, false, err
	}
	if rel == "." {
		return 0, deferredDirMode{}, false, nil
	}

	switch hdr.Typeflag {
	case tar.TypeDir:
		dm, hasDeferred, err := extractTarDir(cleanRoot, rel, hdr, opts)
		return 0, dm, hasDeferred, err
	case tar.TypeReg:
		n, err := extractTarReg(tr, cleanRoot, rel, hdr, remaining, opts)
		return n, deferredDirMode{}, false, err
	case tar.TypeSymlink:
		return 0, deferredDirMode{}, false, extractTarSymlink(cleanRoot, rel, hdr, opts)
	case tar.TypeLink:
		return 0, deferredDirMode{}, false, extractTarHardlink(cleanRoot, rel, hdr.Linkname, opts)
	case tar.TypeChar, tar.TypeBlock, tar.TypeFifo,
		tar.TypeXHeader, tar.TypeXGlobalHeader, tar.TypeGNULongName, tar.TypeGNULongLink:
		return 0, deferredDirMode{}, false, nil
	default:
		return 0, deferredDirMode{}, false, nil
	}
}

func extractTarDir(cleanRoot, rel string, hdr *tar.Header, opts extractOptions) (deferredDirMode, bool, error) {
	target, err := resolveSafePath(cleanRoot, rel)
	if err != nil {
		return deferredDirMode{}, false, fmt.Errorf("dir %q: %w", rel, err)
	}
	if err := os.MkdirAll(target, 0755); err != nil { //nolint:gosec // guest rootfs directories preserve container permissions
		return deferredDirMode{}, false, fmt.Errorf("mkdir %q: %w", rel, err)
	}
	if err := applyTarOwnership(target, hdr.Uid, hdr.Gid, opts.preserveOwnership); err != nil {
		return deferredDirMode{}, false, fmt.Errorf("chown dir %q: %w", rel, err)
	}
	mode := tarFileMode(hdr.Mode, 0755, opts.preserveOwnership)
	// Keep owner rwx during extraction so child entries can be created inside read-only dirs.
	if mode&0700 != 0700 || mode&(os.ModeSticky|os.ModeSetuid|os.ModeSetgid) != 0 {
		return deferredDirMode{path: target, mode: mode}, true, nil
	}
	if err := os.Chmod(target, mode); err != nil {
		return deferredDirMode{}, false, fmt.Errorf("chmod dir %q: %w", rel, err)
	}
	return deferredDirMode{}, false, nil
}

func extractTarReg(
	tr *tar.Reader,
	cleanRoot, rel string,
	hdr *tar.Header,
	remaining int64,
	opts extractOptions,
) (int64, error) {
	if hdr.Size < 0 || hdr.Size > maxExtractFileBytes || hdr.Size > remaining {
		return 0, fmt.Errorf("file %q exceeds extraction size limit (%d bytes)", rel, hdr.Size)
	}
	target, err := resolveSafeParent(cleanRoot, rel)
	if err != nil {
		return 0, fmt.Errorf("file %q: %w", rel, err)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil { //nolint:gosec // parent path verified inside cleanRoot
		return 0, fmt.Errorf("create parent for %q: %w", rel, err)
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, fmt.Errorf("replace existing %q: %w", rel, err)
	}

	f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600) //nolint:gosec // target verified inside cleanRoot
	if err != nil {
		return 0, fmt.Errorf("create %q: %w", rel, err)
	}
	limit := min(remaining, maxExtractFileBytes)
	n, copyErr := io.Copy(f, io.LimitReader(tr, limit+1))
	closeErr := f.Close()
	if copyErr != nil {
		return n, fmt.Errorf("write %q: %w", rel, copyErr)
	}
	if n > limit {
		return n, fmt.Errorf("file %q exceeded extraction byte limit", rel)
	}
	if closeErr != nil {
		return n, fmt.Errorf("close %q: %w", rel, closeErr)
	}

	// Restore ownership BEFORE chmod because chown clears setuid/setgid bits on Linux.
	if err := applyTarOwnership(target, hdr.Uid, hdr.Gid, opts.preserveOwnership); err != nil {
		return n, fmt.Errorf("chown %q: %w", rel, err)
	}
	mode := tarFileMode(hdr.Mode, 0644, opts.preserveOwnership)
	if err := os.Chmod(target, mode); err != nil {
		return n, fmt.Errorf("chmod %q: %w", rel, err)
	}
	return n, nil
}

func extractTarSymlink(cleanRoot, rel string, hdr *tar.Header, opts extractOptions) error {
	if !opts.allowAbsSymlinkDest && strings.HasPrefix(hdr.Linkname, "/") {
		// Skip absolute symlinks in workspace archives so an unrelated repo symlink
		// cannot block image builds or point at host paths.
		return nil
	}
	if err := validateSymlinkTarget(rel, hdr.Linkname, opts.allowAbsSymlinkDest); err != nil {
		return fmt.Errorf("symlink %q -> %q: %w", rel, hdr.Linkname, err)
	}
	target, err := resolveSafeParent(cleanRoot, rel)
	if err != nil {
		return fmt.Errorf("symlink %q: %w", rel, err)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil { //nolint:gosec // parent path verified inside cleanRoot
		return fmt.Errorf("create parent for symlink %q: %w", rel, err)
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("replace existing symlink %q: %w", rel, err)
	}
	if err := os.Symlink(hdr.Linkname, target); err != nil {
		return fmt.Errorf("create symlink %q: %w", rel, err)
	}
	if err := applyTarOwnership(target, hdr.Uid, hdr.Gid, opts.preserveOwnership); err != nil {
		return fmt.Errorf("chown symlink %q: %w", rel, err)
	}
	return nil
}

func applyTarOwnership(target string, uid, gid int, preserve bool) error {
	if !preserve || os.Geteuid() != 0 {
		return nil
	}
	return os.Lchown(target, uid, gid)
}

func extractTarHardlink(cleanRoot, rel, linkname string, opts extractOptions) error {
	linkRel, err := cleanTarRelPath(linkname, opts.allowPOSIXBackslash)
	if err != nil || linkRel == "." {
		return fmt.Errorf("invalid hardlink target %q for %q", linkname, rel)
	}
	src, err := resolveSafeParent(cleanRoot, linkRel)
	if err != nil {
		return fmt.Errorf("hardlink source %q: %w", linkname, err)
	}
	dst, err := resolveSafeParent(cleanRoot, rel)
	if err != nil {
		return fmt.Errorf("hardlink dest %q: %w", rel, err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil { //nolint:gosec // parent path verified inside cleanRoot
		return fmt.Errorf("create parent for hardlink %q: %w", rel, err)
	}
	if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("replace existing hardlink %q: %w", rel, err)
	}
	if err := os.Link(src, dst); err != nil {
		return fmt.Errorf("create hardlink %q -> %q: %w", rel, linkRel, err)
	}
	return nil
}

func cleanTarRelPath(raw string, allowPOSIXBackslash bool) (string, error) {
	if raw == "" {
		return ".", nil
	}
	if strings.ContainsRune(raw, '\x00') {
		return "", fmt.Errorf("unsafe tar path %q", raw)
	}
	if (!allowPOSIXBackslash || os.PathSeparator != '/') && strings.ContainsRune(raw, '\\') {
		return "", fmt.Errorf("unsafe tar path %q", raw)
	}
	trimmed := strings.TrimLeft(raw, "/")
	for seg := range strings.SplitSeq(strings.ReplaceAll(trimmed, "\\", "/"), "/") {
		if seg == ".." {
			return "", fmt.Errorf("tar path traversal %q", raw)
		}
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." || cleaned == "" {
		return ".", nil
	}
	if !fs.ValidPath(cleaned) {
		return "", fmt.Errorf("invalid tar path %q", raw)
	}
	return cleaned, nil
}

func validateSymlinkTarget(rel, linkname string, allowAbs bool) error {
	if linkname == "" || strings.ContainsRune(linkname, '\x00') {
		return errors.New("empty or NUL symlink target")
	}
	depth := 0
	target := linkname
	if strings.HasPrefix(target, "/") {
		if !allowAbs {
			return errors.New("absolute symlink not allowed in workspace archive")
		}
		target = strings.TrimLeft(target, "/")
	} else {
		parent := path.Dir(rel)
		if parent != "." && parent != "" {
			depth = strings.Count(parent, "/") + 1
		}
	}
	for seg := range strings.SplitSeq(target, "/") {
		switch seg {
		case "", ".":
		case "..":
			depth--
			if depth < 0 {
				return errors.New("symlink escapes root directory")
			}
		default:
			depth++
		}
	}
	return nil
}

func resolveSafePath(root, rel string) (string, error) {
	cleanRoot := filepath.Clean(root)
	if rel == "" || rel == "." {
		return cleanRoot, nil
	}
	return walkSafePath(cleanRoot, rel, true)
}

func resolveSafeParent(root, rel string) (string, error) {
	cleanRoot := filepath.Clean(root)
	if rel == "" || rel == "." {
		return "", errors.New("empty relative path")
	}
	base := path.Base(rel)
	if base == "" || base == "." || base == ".." || base == "/" {
		return "", fmt.Errorf("invalid leaf segment %q", base)
	}
	parentRel := path.Dir(rel)
	parentAbs, err := resolveSafePath(cleanRoot, parentRel)
	if err != nil {
		return "", err
	}
	return filepath.Join(parentAbs, base), nil
}

func walkSafePath(cleanRoot, rel string, followLast bool) (string, error) {
	parts := strings.Split(rel, "/")
	var cur []string
	hops := 0

	for len(parts) > 0 {
		seg := parts[0]
		parts = parts[1:]
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			if len(cur) == 0 {
				return "", errors.New("path escapes root directory")
			}
			cur = cur[:len(cur)-1]
			continue
		}

		next := append(slices.Clone(cur), seg)
		isLink, err := isExistingSymlink(joinRootParts(cleanRoot, next))
		if err != nil {
			return "", err
		}
		if isLink && (len(parts) > 0 || followLast) {
			hops++
			cur, parts, err = expandSafeSymlink(joinRootParts(cleanRoot, next), cur, parts, hops)
			if err != nil {
				return "", err
			}
			continue
		}
		cur = next
	}

	resolved := joinRootParts(cleanRoot, cur)
	if resolved != cleanRoot && !strings.HasPrefix(resolved, cleanRoot+string(filepath.Separator)) {
		return "", errors.New("resolved path escapes root directory")
	}
	return resolved, nil
}

func isExistingSymlink(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.Mode()&os.ModeSymlink != 0, nil
}

func expandSafeSymlink(candidate string, cur, remaining []string, hops int) ([]string, []string, error) {
	if hops > maxSymlinkHops {
		return nil, nil, errors.New("too many symlink levels")
	}
	target, err := os.Readlink(candidate)
	if err != nil {
		return nil, nil, err
	}
	if strings.HasPrefix(target, "/") {
		cur = nil
		target = strings.TrimLeft(target, "/")
	}
	return cur, append(strings.Split(target, "/"), remaining...), nil
}

func joinRootParts(cleanRoot string, parts []string) string {
	if len(parts) == 0 {
		return cleanRoot
	}
	elems := make([]string, 0, len(parts)+1)
	elems = append(elems, cleanRoot)
	elems = append(elems, parts...)
	return filepath.Join(elems...)
}

func tarFileMode(rawMode int64, fallback fs.FileMode, preserveSpecial bool) fs.FileMode {
	if rawMode == 0 {
		return fallback
	}
	perm := fs.FileMode(rawMode & 0777)
	if preserveSpecial {
		if rawMode&04000 != 0 {
			perm |= os.ModeSetuid
		}
		if rawMode&02000 != 0 {
			perm |= os.ModeSetgid
		}
		if rawMode&01000 != 0 {
			perm |= os.ModeSticky
		}
	}
	return perm
}

// removeTree deletes root even when extracted subdirectories have read-only modes.
func removeTree(root string) {
	if err := os.RemoveAll(root); err == nil {
		return
	}
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0700) //nolint:gosec // owner-only 0700 needed to delete extracted read-only directories
		}
		return nil
	})
	_ = os.RemoveAll(root)
}
