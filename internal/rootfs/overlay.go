package rootfs

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	// DefaultCABundlePath is the host CA bundle installed into guest rootfs images.
	DefaultCABundlePath = "/etc/ssl/certs/ca-certificates.crt"
	// DefaultDNSServer is the Hatchery TAP gateway DNS resolver inside Firecracker microVMs.
	DefaultDNSServer = "10.200.0.1"
	// ImageEnvRelPath is the container-relative path where OCI ENV variables are persisted.
	ImageEnvRelPath = "etc/hatchery/image.env"

	hatcheryAccountLine = "hatchery:x:1000:1000:hatchery:/work/.hatchery:/bin/sh"
	hatcheryGroupLine   = "hatchery:x:1000:"
	rootAccountLine     = "root:x:0:0:root:/root:/bin/sh"
	rootGroupLine       = "root:x:0:"
)

type harnessBinarySpec struct {
	srcName string
	dstRel  string
}

var requiredHarnessSpecs = []harnessBinarySpec{
	{srcName: "init", dstRel: "init"},
	{srcName: "agy", dstRel: "usr/bin/agy"},
	{srcName: "opencode", dstRel: "usr/bin/opencode"},
	{srcName: "openspec", dstRel: "usr/bin/openspec"},
	{srcName: "termshot", dstRel: "usr/bin/termshot"},
}

// OverlayConfig configures the Hatchery guest harness overlay applied to an
// unpacked OCI rootfs tree before ext4 packing.
type OverlayConfig struct {
	HarnessDir   string
	ImageEnv     []string
	CABundlePath string
	DNSServer    string
}

// ApplyOverlay installs the 5 Hatchery guest harness binaries, optional
// openspec-skills, mobbin-plugin, hatchery-mockup + mockup-kit, shellcheck,
// rg, jq, and busybox, runtime mountpoint directories, OCI image.env, UID/GID
// 1000 hatchery account entries, CA bundle, resolv.conf, and hosts.
func ApplyOverlay(stageRoot string, cfg OverlayConfig) error {
	if strings.TrimSpace(cfg.HarnessDir) == "" {
		return errors.New("harness directory is required")
	}
	cleanRoot := filepath.Clean(stageRoot)
	if err := ensureRuntimeDirs(cleanRoot); err != nil {
		return err
	}
	if err := installHarnessBinaries(cleanRoot, cfg.HarnessDir); err != nil {
		return err
	}
	if err := installOptionalSkills(cleanRoot, cfg.HarnessDir); err != nil {
		return err
	}
	if err := installOptionalMockupHarness(cleanRoot, cfg.HarnessDir); err != nil {
		return err
	}
	if err := installOptionalCLITools(cleanRoot, cfg.HarnessDir); err != nil {
		return err
	}
	if err := installOptionalCodeGraph(cleanRoot, cfg.HarnessDir); err != nil {
		return err
	}
	if err := installOptionalBusybox(cleanRoot, cfg.HarnessDir); err != nil {
		return err
	}
	if err := writeStageFile(cleanRoot, ImageEnvRelPath, []byte(FormatImageEnv(cfg.ImageEnv))); err != nil {
		return fmt.Errorf("write image.env: %w", err)
	}
	if err := ensureHatcheryIdentity(cleanRoot); err != nil {
		return err
	}
	if err := installCABundle(cleanRoot, cfg.CABundlePath); err != nil {
		return err
	}
	return writeNetworkConfig(cleanRoot, cfg.DNSServer)
}

func ensureRuntimeDirs(stageRoot string) error {
	dirs := []struct {
		rel  string
		mode fs.FileMode
	}{
		{rel: "proc", mode: 0755},
		{rel: "dev", mode: 0755},
		{rel: "run", mode: 0755},
		{rel: "tmp", mode: os.ModeSticky | 0777},
		{rel: "work", mode: 0755},
		{rel: "etc", mode: 0755},
		{rel: "etc/hatchery", mode: 0755},
		{rel: "etc/ssl/certs", mode: 0755},
		{rel: "usr/bin", mode: 0755},
		{rel: "bin", mode: 0755},
	}
	for _, d := range dirs {
		target, err := resolveSafePath(stageRoot, d.rel)
		if err != nil {
			return fmt.Errorf("resolve runtime dir %q: %w", d.rel, err)
		}
		if err := os.MkdirAll(target, 0755); err != nil { //nolint:gosec // guest mountpoints require world traversal/sticky tmp
			return fmt.Errorf("create runtime dir %q: %w", d.rel, err)
		}
		if err := os.Chmod(target, d.mode); err != nil {
			return fmt.Errorf("chmod runtime dir %q: %w", d.rel, err)
		}
	}
	return nil
}

func installHarnessBinaries(stageRoot, harnessDir string) error {
	for _, spec := range requiredHarnessSpecs {
		src := filepath.Join(harnessDir, spec.srcName)
		dst, err := resolveSafeParent(stageRoot, spec.dstRel)
		if err != nil {
			return fmt.Errorf("resolve harness target %q: %w", spec.dstRel, err)
		}
		if err := copyRegularFile(src, dst, 0755); err != nil {
			return fmt.Errorf("install harness binary %q: %w", spec.srcName, err)
		}
	}
	return nil
}

func installOptionalSkills(stageRoot, harnessDir string) error {
	if err := installOptionalHarnessTree(stageRoot, harnessDir, "openspec-skills", "usr/share/hatchery/openspec-skills"); err != nil {
		return err
	}
	return installOptionalHarnessTree(stageRoot, harnessDir, "mobbin-plugin", "usr/share/hatchery/mobbin-plugin")
}

func installOptionalMockupHarness(stageRoot, harnessDir string) error {
	binSrc := filepath.Join(harnessDir, "hatchery-mockup")
	if info, err := os.Stat(binSrc); err == nil {
		if !info.Mode().IsRegular() {
			return errors.New("hatchery-mockup in harness directory must be a regular file")
		}
		dst, resolveErr := resolveSafeParent(stageRoot, "usr/bin/hatchery-mockup")
		if resolveErr != nil {
			return fmt.Errorf("resolve hatchery-mockup target: %w", resolveErr)
		}
		if copyErr := copyRegularFile(binSrc, dst, 0755); copyErr != nil {
			return fmt.Errorf("install optional hatchery-mockup: %w", copyErr)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat hatchery-mockup: %w", err)
	}
	return installOptionalHarnessTree(stageRoot, harnessDir, "mockup-kit", "usr/share/hatchery/mockup-kit")
}

func installOptionalHarnessTree(stageRoot, harnessDir, srcSubdir, dstRel string) error {
	srcDir := filepath.Join(harnessDir, srcSubdir)
	info, err := os.Stat(srcDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat %s: %w", srcSubdir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s in harness directory must be a directory", srcSubdir)
	}
	dstRoot, err := resolveSafePath(stageRoot, dstRel)
	if err != nil {
		return fmt.Errorf("resolve %s target: %w", srcSubdir, err)
	}
	if err := os.MkdirAll(dstRoot, 0755); err != nil { //nolint:gosec // guest harness tree must be readable by UID 1000
		return fmt.Errorf("create %s dir: %w", srcSubdir, err)
	}
	if err := os.Chmod(dstRoot, 0755); err != nil { //nolint:gosec // guest harness tree must be traversable by UID 1000
		return fmt.Errorf("chmod %s dir: %w", srcSubdir, err)
	}
	return filepath.WalkDir(srcDir, func(srcPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcDir, srcPath)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		dstPath := filepath.Join(dstRoot, rel)
		if d.IsDir() {
			if err := os.MkdirAll(dstPath, 0755); err != nil { //nolint:gosec // guest harness subdir must be readable by UID 1000
				return err
			}
			return os.Chmod(dstPath, 0755) //nolint:gosec // guest harness directories must be traversable by UID 1000
		}
		if !d.Type().IsRegular() {
			return nil
		}
		return copyRegularFile(srcPath, dstPath, 0644)
	})
}

type optionalCLIToolSpec struct {
	srcName          string
	dstRel           string
	preserveExisting bool
}

var optionalCLIToolSpecs = []optionalCLIToolSpec{
	{srcName: "shellcheck", dstRel: "usr/bin/shellcheck", preserveExisting: false},
	{srcName: "rg", dstRel: "usr/bin/rg", preserveExisting: true},
	{srcName: "jq", dstRel: "usr/bin/jq", preserveExisting: true},
}

func installOptionalCLITools(stageRoot, harnessDir string) error {
	for _, spec := range optionalCLIToolSpecs {
		if err := installOptionalCLITool(stageRoot, harnessDir, spec); err != nil {
			return err
		}
	}
	return nil
}

func installOptionalCLITool(stageRoot, harnessDir string, spec optionalCLIToolSpec) error {
	src := filepath.Join(harnessDir, spec.srcName)
	info, err := os.Stat(src)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat %s: %w", spec.srcName, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s in harness directory must be a regular file", spec.srcName)
	}
	dst, err := resolveSafeParent(stageRoot, spec.dstRel)
	if err != nil {
		return fmt.Errorf("resolve %s target: %w", spec.srcName, err)
	}
	if spec.preserveExisting {
		if _, err := os.Lstat(dst); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("stat stage %s: %w", spec.srcName, err)
		}
	}
	if err := copyRegularFile(src, dst, 0755); err != nil {
		return fmt.Errorf("install optional %s: %w", spec.srcName, err)
	}
	return nil
}

func installOptionalCodeGraph(stageRoot, harnessDir string) error {
	srcDir := filepath.Join(harnessDir, "codegraph")
	info, err := os.Stat(srcDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat codegraph: %w", err)
	}
	if !info.IsDir() {
		return errors.New("codegraph in harness directory must be a directory")
	}
	launcherSrc := filepath.Join(srcDir, "bin", "codegraph")
	launcherInfo, err := os.Stat(launcherSrc)
	if err != nil {
		return fmt.Errorf("stat codegraph launcher: %w", err)
	}
	if !launcherInfo.Mode().IsRegular() {
		return errors.New("codegraph/bin/codegraph in harness directory must be a regular file")
	}

	dstRoot, err := resolveSafePath(stageRoot, "usr/share/hatchery/codegraph")
	if err != nil {
		return fmt.Errorf("resolve codegraph target: %w", err)
	}
	if err := copyExecutableHarnessTree(srcDir, dstRoot); err != nil {
		return fmt.Errorf("install optional codegraph: %w", err)
	}
	linkPath, err := resolveSafeParent(stageRoot, "usr/bin/codegraph")
	if err != nil {
		return fmt.Errorf("resolve codegraph symlink target: %w", err)
	}
	if err := os.Remove(linkPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("replace codegraph symlink: %w", err)
	}
	if err := os.Symlink("../share/hatchery/codegraph/bin/codegraph", linkPath); err != nil {
		return fmt.Errorf("create codegraph symlink: %w", err)
	}
	return nil
}

func copyExecutableHarnessTree(srcDir, dstRoot string) error {
	if err := os.MkdirAll(dstRoot, 0755); err != nil { //nolint:gosec // guest harness tree must be readable by UID 1000
		return err
	}
	if err := os.Chmod(dstRoot, 0755); err != nil { //nolint:gosec // guest harness tree must be traversable by UID 1000
		return err
	}
	return filepath.WalkDir(srcDir, func(srcPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcDir, srcPath)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		dstPath := filepath.Join(dstRoot, rel)
		if d.IsDir() {
			if err := os.MkdirAll(dstPath, 0755); err != nil { //nolint:gosec // guest harness subdir must be readable by UID 1000
				return err
			}
			return os.Chmod(dstPath, 0755) //nolint:gosec // guest harness directories must be traversable by UID 1000
		}
		if !d.Type().IsRegular() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		perm := fs.FileMode(0644)
		if fi.Mode().Perm()&0111 != 0 {
			perm = 0755
		}
		return copyRegularFile(srcPath, dstPath, perm)
	})
}

func installOptionalBusybox(stageRoot, harnessDir string) error {
	src := filepath.Join(harnessDir, "busybox")
	info, err := os.Stat(src)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat busybox: %w", err)
	}
	if !info.Mode().IsRegular() {
		return errors.New("busybox in harness directory must be a regular file")
	}

	dst, err := resolveSafePath(stageRoot, "bin/busybox")
	if err != nil {
		return fmt.Errorf("resolve busybox target: %w", err)
	}
	if _, err := os.Lstat(dst); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat stage busybox: %w", err)
	}
	return copyRegularFile(src, dst, 0755)
}

func ensureHatcheryIdentity(stageRoot string) error {
	if err := ensureAccountEntry(stageRoot, "etc/passwd", "1000", rootAccountLine, hatcheryAccountLine); err != nil {
		return fmt.Errorf("ensure /etc/passwd: %w", err)
	}
	if err := ensureAccountEntry(stageRoot, "etc/group", "1000", rootGroupLine, hatcheryGroupLine); err != nil {
		return fmt.Errorf("ensure /etc/group: %w", err)
	}
	return nil
}

func ensureAccountEntry(stageRoot, rel, wantID, seedEntry, appendEntry string) error {
	existing, existed, err := readStageRegularFile(stageRoot, rel)
	if err != nil {
		return err
	}
	if !existed {
		content := seedEntry + "\n" + appendEntry + "\n"
		return writeStageFile(stageRoot, rel, []byte(content))
	}
	if hasPasswdOrGroupID(existing, wantID) {
		return nil
	}
	var b strings.Builder
	b.WriteString(existing)
	if len(existing) > 0 && !strings.HasSuffix(existing, "\n") {
		b.WriteByte('\n')
	}
	b.WriteString(appendEntry)
	b.WriteByte('\n')
	return writeStageFile(stageRoot, rel, []byte(b.String()))
}

func hasPasswdOrGroupID(content, wantID string) bool {
	for line := range strings.SplitSeq(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		fields := strings.Split(trimmed, ":")
		if len(fields) >= 3 && fields[2] == wantID {
			return true
		}
	}
	return false
}

func installCABundle(stageRoot, caPath string) error {
	if strings.TrimSpace(caPath) == "" {
		caPath = DefaultCABundlePath
	}
	dst, err := resolveSafeParent(stageRoot, "etc/ssl/certs/ca-certificates.crt")
	if err != nil {
		return fmt.Errorf("resolve ca-certificates target: %w", err)
	}
	if err := copyRegularFile(caPath, dst, 0644); err != nil {
		return fmt.Errorf("install CA bundle %s: %w", caPath, err)
	}
	return nil
}

func writeNetworkConfig(stageRoot, dnsServer string) error {
	if strings.TrimSpace(dnsServer) == "" {
		dnsServer = DefaultDNSServer
	}
	resolv := fmt.Sprintf("nameserver %s\n", strings.TrimSpace(dnsServer))
	if err := writeStageFile(stageRoot, "etc/resolv.conf", []byte(resolv)); err != nil {
		return fmt.Errorf("write /etc/resolv.conf: %w", err)
	}
	return ensureLocalhostHosts(stageRoot)
}

func ensureLocalhostHosts(stageRoot string) error {
	existing, existed, err := readStageRegularFile(stageRoot, "etc/hosts")
	if err != nil {
		return fmt.Errorf("read /etc/hosts: %w", err)
	}
	if existed && hasLocalhostEntry(existing) {
		return nil
	}
	var b strings.Builder
	b.WriteString(existing)
	if len(existing) > 0 && !strings.HasSuffix(existing, "\n") {
		b.WriteByte('\n')
	}
	b.WriteString("127.0.0.1 localhost\n")
	if err := writeStageFile(stageRoot, "etc/hosts", []byte(b.String())); err != nil {
		return fmt.Errorf("write /etc/hosts: %w", err)
	}
	return nil
}

func hasLocalhostEntry(content string) bool {
	for line := range strings.SplitSeq(content, "\n") {
		if idx := strings.IndexByte(line, '#'); idx >= 0 {
			line = line[:idx]
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "127.0.0.1" && slices.Contains(fields[1:], "localhost") {
			return true
		}
	}
	return false
}

// FormatImageEnv formats OCI Config.Env entries ("KEY=VALUE") into
// /etc/hatchery/image.env lines compatible with cmd/hatchery-guest/env.go.
func FormatImageEnv(entries []string) string {
	var b strings.Builder
	for _, entry := range entries {
		key, val, ok := strings.Cut(entry, "=")
		if !ok || !isValidEnvKey(key) {
			continue
		}
		if strings.ContainsAny(val, "\r\n\x00") {
			continue
		}
		b.WriteString(key)
		b.WriteByte('=')
		b.WriteString(quoteImageEnvValue(val))
		b.WriteByte('\n')
	}
	return b.String()
}

func quoteImageEnvValue(val string) string {
	needsQuote := strings.TrimSpace(val) != val ||
		(len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')))
	if !needsQuote {
		return val
	}
	if !strings.ContainsRune(val, '"') {
		return `"` + val + `"`
	}
	if !strings.ContainsRune(val, '\'') {
		return `'` + val + `'`
	}
	return val
}

func isValidEnvKey(key string) bool {
	if key == "" {
		return false
	}
	for i := range len(key) {
		c := key[i]
		isAlpha := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit {
			return false
		}
	}
	return true
}

func readStageRegularFile(stageRoot, rel string) (string, bool, error) {
	target, err := resolveSafeParent(stageRoot, rel)
	if err != nil {
		return "", false, err
	}
	info, err := os.Lstat(target)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		// Treat symlinks as absent so writeStageFile replaces them cleanly.
		return "", false, nil
	}
	data, err := os.ReadFile(target) //nolint:gosec // target verified inside stageRoot
	if err != nil {
		return "", false, err
	}
	return string(data), true, nil
}

func writeStageFile(stageRoot, rel string, data []byte) error {
	target, err := resolveSafeParent(stageRoot, rel)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil { //nolint:gosec // parent verified inside stageRoot
		return err
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.WriteFile(target, data, 0644); err != nil { //nolint:gosec // guest /etc files must be readable by UID 1000
		return err
	}
	return os.Chmod(target, 0644) //nolint:gosec // guest /etc files must be readable by UID 1000
}

func copyRegularFile(src, dst string, perm fs.FileMode) error {
	in, err := os.Open(src) //nolint:gosec // caller supplies validated host harness or CA path
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", src)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil { //nolint:gosec // dst verified inside stageRoot
		return err
	}
	if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600) //nolint:gosec // dst verified inside stageRoot
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return err
	}
	return os.Chmod(dst, perm)
}
