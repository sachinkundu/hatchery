package compound

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

const (
	defaultHarborEvalBaseImage = "hatchery-eval-base:go1.26"
	harborEvalBaseInputsLabel  = "hatchery.eval.inputs_sha256"
	harborEvalBaseDockerfile   = "docker/Dockerfile.eval-base"
)

var harborDockerLabelFn = defaultHarborDockerLabel

func defaultHarborDockerLabel(ctx context.Context, image, label string) (string, error) {
	tmpl := fmt.Sprintf("{{index .Config.Labels %q}}", label)
	out, err := exec.CommandContext(ctx, "docker", "image", "inspect", "-f", tmpl, image).Output() //nolint:gosec // image and label are validated/constant tokens
	if err != nil {
		return "", err
	}
	val := strings.TrimSpace(string(out))
	if val == "<no value>" {
		return "", nil
	}
	return val, nil
}

func verifyEvalBaseImageFresh(ctx context.Context, evalsDir, image string) error {
	if image != defaultHarborEvalBaseImage || strings.TrimSpace(evalsDir) == "" {
		return nil
	}
	dockerfilePath := filepath.Join(evalsDir, filepath.FromSlash(harborEvalBaseDockerfile))
	if _, err := os.Stat(dockerfilePath); err != nil { //nolint:gosec // derived from operator-configured evals dir
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("eval-gate preflight: stat %s: %w", dockerfilePath, err)
	}
	wantSHA, err := computeEvalBaseInputsSHA256(evalsDir)
	if err != nil {
		return fmt.Errorf("eval-gate preflight: compute %s inputs sha256: %w", image, err)
	}
	gotSHA, err := harborDockerLabelFn(ctx, image, harborEvalBaseInputsLabel)
	if err != nil {
		return fmt.Errorf("eval-gate preflight: inspect label %s on %q: %w", harborEvalBaseInputsLabel, image, err)
	}
	if strings.TrimSpace(gotSHA) != wantSHA {
		gotShort := shortSHA(gotSHA)
		if gotShort == "" {
			gotShort = "<unlabeled>"
		}
		return fmt.Errorf(
			"eval-gate preflight: local Docker image %q is stale (inputs=%s, want=%s; rebuild via ./deploy/ensure-eval-base.sh)",
			image, gotShort, shortSHA(wantSHA),
		)
	}
	return nil
}

func shortSHA(s string) string {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) > 12 {
		return trimmed[:12]
	}
	return trimmed
}

// computeEvalBaseInputsSHA256 mirrors deploy/ensure-eval-base.sh's canonical
// SHA-256 over docker/Dockerfile.eval-base and every local COPY source path.
func computeEvalBaseInputsSHA256(evalsDir string) (string, error) {
	relPaths, err := collectEvalBaseInputRelPaths(evalsDir)
	if err != nil {
		return "", err
	}
	var manifest strings.Builder
	for _, rel := range relPaths {
		h, err := sha256FileHex(filepath.Join(evalsDir, filepath.FromSlash(rel)))
		if err != nil {
			return "", err
		}
		manifest.WriteString(h)
		manifest.WriteString("  ")
		manifest.WriteString(rel)
		manifest.WriteByte('\n')
	}
	sum := sha256.Sum256([]byte(manifest.String()))
	return hex.EncodeToString(sum[:]), nil
}

func collectEvalBaseInputRelPaths(evalsDir string) ([]string, error) {
	dockerfilePath := filepath.Join(evalsDir, filepath.FromSlash(harborEvalBaseDockerfile))
	f, err := os.Open(dockerfilePath) //nolint:gosec // fixed relative path under evalsDir
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	rawPaths := []string{harborEvalBaseDockerfile}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		rawPaths = append(rawPaths, parseDockerfileCopySources(scanner.Text())...)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}

	seen := make(map[string]bool, len(rawPaths))
	var expanded []string
	for _, rel := range rawPaths {
		if err := expandEvalBaseInputPath(evalsDir, rel, seen, &expanded); err != nil {
			return nil, err
		}
	}
	slices.Sort(expanded)
	return expanded, nil
}

func parseDockerfileCopySources(line string) []string {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return nil
	}
	fields := strings.Fields(trimmed)
	if len(fields) < 3 || !strings.EqualFold(fields[0], "COPY") {
		return nil
	}
	if strings.HasPrefix(fields[1], "[") {
		return nil
	}
	var paths []string
	for _, tok := range fields[1:] {
		if strings.HasPrefix(tok, "--from=") {
			return nil
		}
		if strings.HasPrefix(tok, "--") {
			continue
		}
		paths = append(paths, strings.TrimPrefix(tok, "./"))
	}
	if len(paths) < 2 {
		return nil
	}
	return paths[:len(paths)-1]
}

func expandEvalBaseInputPath(evalsDir, rel string, seen map[string]bool, out *[]string) error {
	cleaned := path.Clean(strings.TrimPrefix(strings.TrimSpace(rel), "./"))
	if !fs.ValidPath(cleaned) || cleaned == "." {
		return fmt.Errorf("eval-base build input path %q escapes evals context", rel)
	}
	rootFS := os.DirFS(evalsDir)
	info, err := fs.Stat(rootFS, cleaned)
	if err != nil {
		return fmt.Errorf("eval-base build input not found: %s: %w", filepath.Join(evalsDir, filepath.FromSlash(cleaned)), err)
	}
	if !info.IsDir() {
		if !seen[cleaned] {
			seen[cleaned] = true
			*out = append(*out, cleaned)
		}
		return nil
	}
	return fs.WalkDir(rootFS, cleaned, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		if !seen[p] {
			seen[p] = true
			*out = append(*out, p)
		}
		return nil
	})
}

func sha256FileHex(filePath string) (string, error) {
	f, err := os.Open(filePath) //nolint:gosec // validated local build input path
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
