package rootfs

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func extractLocalCopySources(dockerfileBytes []byte, buildArgs map[string]string) []string {
	lines := parseDockerfileLogicalLines(string(dockerfileBytes))
	effectiveArgs := make(map[string]string, len(buildArgs))
	maps.Copy(effectiveArgs, buildArgs)

	var sources []string
	for _, line := range lines {
		instr, rest := splitInstruction(line)
		switch instr {
		case "ARG":
			applyDockerfileArg(rest, effectiveArgs, buildArgs)
		case "ENV":
			applyDockerfileEnv(rest, effectiveArgs)
		case "COPY", "ADD":
			sources = append(sources, parseCopyAddSources(instr, rest, effectiveArgs)...)
		case "RUN":
			sources = append(sources, parseRunBindMountSources(rest, effectiveArgs)...)
		}
	}
	return sources
}

func parseDockerfileLogicalLines(content string) []string {
	esc := detectEscapeChar(content)
	rawLines := strings.Split(content, "\n")
	var result []string
	var buf strings.Builder
	inContinuation := false
	heredocDelim := ""

	for _, raw := range rawLines {
		line := strings.TrimRight(raw, "\r")
		if heredocDelim != "" {
			if strings.TrimSpace(line) == heredocDelim {
				heredocDelim = ""
			}
			continue
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			if !inContinuation {
				continue
			}
			continue
		}
		if hasTrailingEscape(line, esc) {
			part := stripTrailingEscape(line, esc)
			buf.WriteString(part)
			inContinuation = true
			continue
		}
		buf.WriteString(line)
		logical := strings.TrimSpace(buf.String())
		buf.Reset()
		inContinuation = false
		if logical != "" {
			result = append(result, logical)
			if delim := detectHeredocDelimiter(logical); delim != "" {
				heredocDelim = delim
			}
		}
	}
	if trailing := strings.TrimSpace(buf.String()); trailing != "" {
		result = append(result, trailing)
	}
	return result
}

func detectEscapeChar(content string) byte {
	for raw := range strings.SplitSeq(content, "\n") {
		line := strings.TrimSpace(strings.TrimRight(raw, "\r"))
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "#") {
			return '\\'
		}
		directive := strings.TrimSpace(strings.TrimPrefix(line, "#"))
		key, val, ok := strings.Cut(directive, "=")
		if ok && strings.EqualFold(strings.TrimSpace(key), "escape") {
			val = strings.TrimSpace(val)
			if val == "`" {
				return '`'
			}
			return '\\'
		}
		return '\\'
	}
	return '\\'
}

func hasTrailingEscape(line string, esc byte) bool {
	trimmed := strings.TrimRight(line, " \t")
	return len(trimmed) > 0 && trimmed[len(trimmed)-1] == esc
}

func stripTrailingEscape(line string, esc byte) string {
	trimmed := strings.TrimRight(line, " \t")
	if len(trimmed) > 0 && trimmed[len(trimmed)-1] == esc {
		return trimmed[:len(trimmed)-1]
	}
	return line
}

func detectHeredocDelimiter(logical string) string {
	instr, rest := splitInstruction(logical)
	if instr != "RUN" && instr != "COPY" && instr != "ADD" {
		return ""
	}
	for tok := range strings.FieldsSeq(rest) {
		raw, ok := strings.CutPrefix(tok, "<<")
		if !ok || strings.HasPrefix(raw, "<") {
			// Ignore bash here-strings ("<<<") and non-heredoc tokens.
			continue
		}
		raw = strings.TrimPrefix(raw, "-")
		raw = strings.Trim(raw, `"'`)
		if isValidHeredocWord(raw) {
			return raw
		}
	}
	return ""
}

func isValidHeredocWord(word string) bool {
	if word == "" {
		return false
	}
	for i := range len(word) {
		c := word[i]
		ok := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.'
		if !ok {
			return false
		}
	}
	return true
}

func splitInstruction(line string) (string, string) {
	idx := strings.IndexAny(line, " \t")
	if idx < 0 {
		return strings.ToUpper(line), ""
	}
	return strings.ToUpper(line[:idx]), strings.TrimSpace(line[idx+1:])
}

func applyDockerfileArg(rest string, effective, overrides map[string]string) {
	for tok := range strings.FieldsSeq(rest) {
		key, defVal, hasDefault := strings.Cut(tok, "=")
		if key == "" {
			continue
		}
		if _, overridden := overrides[key]; overridden {
			continue
		}
		if hasDefault {
			effective[key] = strings.Trim(defVal, `"'`)
		}
	}
}

func applyDockerfileEnv(rest string, effective map[string]string) {
	tokens := splitShellTokens(rest)
	if len(tokens) == 0 {
		return
	}
	if !strings.Contains(tokens[0], "=") {
		if len(tokens) >= 2 && isValidEnvKey(tokens[0]) {
			effective[tokens[0]] = expandSimpleArgs(strings.Join(tokens[1:], " "), effective)
		}
		return
	}
	for _, tok := range tokens {
		key, val, ok := strings.Cut(tok, "=")
		if ok && isValidEnvKey(key) {
			effective[key] = expandSimpleArgs(val, effective)
		}
	}
}

func parseRunBindMountSources(rest string, env map[string]string) []string {
	var sources []string
	s := strings.TrimSpace(rest)
	for strings.HasPrefix(s, "--") {
		idx := strings.IndexAny(s, " \t")
		var flag string
		if idx < 0 {
			flag = s
			s = ""
		} else {
			flag = s[:idx]
			s = strings.TrimSpace(s[idx+1:])
		}
		spec, ok := strings.CutPrefix(flag, "--mount=")
		if !ok {
			continue
		}
		if src, ok := extractBindMountSource(spec, env); ok {
			sources = append(sources, src)
		}
	}
	return sources
}

func extractBindMountSource(spec string, env map[string]string) (string, bool) {
	mountType := "bind"
	source := "."
	hasFrom := false
	for part := range strings.SplitSeq(spec, ",") {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		switch k {
		case "type":
			mountType = v
		case "from":
			hasFrom = true
		case "source", "src":
			source = v
		}
	}
	if mountType != "bind" || hasFrom {
		return "", false
	}
	expanded := expandSimpleArgs(source, env)
	if strings.ContainsRune(expanded, '$') {
		return ".", true
	}
	return expanded, true
}

func parseCopyAddSources(instr, rest string, env map[string]string) []string {
	remaining, fromStage := stripCopyAddFlags(rest)
	if instr == "COPY" && fromStage {
		return nil
	}
	args := parseCopyAddArgs(remaining)
	if len(args) < 2 {
		return nil
	}
	var out []string
	for _, rawSrc := range args[:len(args)-1] {
		if strings.HasPrefix(rawSrc, "<<") {
			continue
		}
		src := expandSimpleArgs(rawSrc, env)
		if src == "" {
			continue
		}
		if instr == "ADD" && isRemoteURL(src) {
			continue
		}
		// If a variable could not be statically resolved, conservatively hash the whole context.
		if strings.ContainsRune(src, '$') {
			out = append(out, ".")
			continue
		}
		out = append(out, src)
	}
	return out
}

func stripCopyAddFlags(rest string) (string, bool) {
	fromStage := false
	s := strings.TrimSpace(rest)
	for strings.HasPrefix(s, "--") {
		idx := strings.IndexAny(s, " \t")
		var flag string
		if idx < 0 {
			flag = s
			s = ""
		} else {
			flag = s[:idx]
			s = strings.TrimSpace(s[idx+1:])
		}
		if strings.HasPrefix(flag, "--from=") || flag == "--from" {
			fromStage = true
		}
	}
	return s, fromStage
}

func parseCopyAddArgs(s string) []string {
	trimmed := strings.TrimSpace(s)
	if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
		var arr []string
		if err := json.Unmarshal([]byte(trimmed), &arr); err == nil {
			return arr
		}
	}
	return splitShellTokens(trimmed)
}

func splitShellTokens(s string) []string {
	var tokens []string
	var cur strings.Builder
	var quote byte
	inTok := false

	for i := range len(s) {
		ch := s[i]
		if quote != 0 {
			if ch == quote {
				quote = 0
			} else {
				cur.WriteByte(ch)
			}
			continue
		}
		switch ch {
		case '"', '\'':
			quote = ch
			inTok = true
		case ' ', '\t':
			if inTok {
				tokens = append(tokens, cur.String())
				cur.Reset()
				inTok = false
			}
		default:
			cur.WriteByte(ch)
			inTok = true
		}
	}
	if inTok {
		tokens = append(tokens, cur.String())
	}
	return tokens
}

func expandSimpleArgs(s string, env map[string]string) string {
	if !strings.ContainsRune(s, '$') {
		return s
	}
	return os.Expand(s, func(expr string) string {
		if name, defVal, ok := strings.Cut(expr, ":-"); ok {
			if v := env[name]; v != "" {
				return v
			}
			return defVal
		}
		if name, defVal, ok := strings.Cut(expr, "-"); ok {
			if v, exists := env[name]; exists {
				return v
			}
			return defVal
		}
		if v, ok := env[expr]; ok {
			return v
		}
		return "$" + expr
	})
}

func isRemoteURL(src string) bool {
	lower := strings.ToLower(src)
	return strings.HasPrefix(lower, "http://") ||
		strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "git://") ||
		strings.HasPrefix(lower, "git@")
}

func hashLocalCopyRefs(h hash.Hash, contextDir string, sources []string) error {
	evalCtx, err := filepath.EvalSymlinks(filepath.Clean(contextDir))
	if err != nil {
		return fmt.Errorf("resolve build context: %w", err)
	}
	files, missing, err := collectLocalCopyFiles(evalCtx, sources)
	if err != nil {
		return err
	}
	writeHashField(h, "copy-missing-count", fmt.Sprintf("%d", len(missing)))
	for _, m := range missing {
		writeHashField(h, "copy-missing", m)
	}
	writeHashField(h, "copy-file-count", fmt.Sprintf("%d", len(files)))
	for _, rel := range files {
		if err := hashContextFile(h, evalCtx, rel); err != nil {
			return err
		}
	}
	return nil
}

func collectLocalCopyFiles(evalCtx string, sources []string) ([]string, []string, error) {
	seenFiles := make(map[string]struct{})
	seenMissing := make(map[string]struct{})

	for _, rawSrc := range sources {
		if err := expandCopySource(evalCtx, rawSrc, seenFiles, seenMissing); err != nil {
			return nil, nil, err
		}
	}

	files := make([]string, 0, len(seenFiles))
	for f := range seenFiles {
		files = append(files, f)
	}
	slices.Sort(files)

	missing := make([]string, 0, len(seenMissing))
	for m := range seenMissing {
		missing = append(missing, m)
	}
	slices.Sort(missing)
	return files, missing, nil
}

func expandCopySource(evalCtx, rawSrc string, seenFiles, seenMissing map[string]struct{}) error {
	norm, err := normalizeCopySource(rawSrc)
	if err != nil {
		return err
	}
	if norm == "" || norm == "." {
		return walkContextDir(evalCtx, evalCtx, false, seenFiles)
	}
	if base, _, hasDoubleStar := strings.Cut(norm, "**"); hasDoubleStar {
		return expandDoubleStarSource(evalCtx, rawSrc, base, seenFiles, seenMissing)
	}
	return expandGlobSource(evalCtx, rawSrc, norm, seenFiles, seenMissing)
}

func normalizeCopySource(rawSrc string) (string, error) {
	if strings.ContainsAny(rawSrc, "\\\x00") {
		return "", fmt.Errorf("unsafe COPY/ADD source %q", rawSrc)
	}
	norm := strings.TrimPrefix(strings.TrimLeft(rawSrc, "/"), "./")
	for seg := range strings.SplitSeq(norm, "/") {
		if seg == ".." {
			return "", fmt.Errorf("COPY/ADD source escapes context: %q", rawSrc)
		}
	}
	return norm, nil
}

func expandDoubleStarSource(evalCtx, rawSrc, base string, seenFiles, seenMissing map[string]struct{}) error {
	base = strings.TrimRight(base, "/")
	walkRoot := evalCtx
	if base != "" {
		walkRoot = filepath.Join(evalCtx, filepath.FromSlash(base))
	}
	if _, err := os.Lstat(walkRoot); errors.Is(err, os.ErrNotExist) {
		seenMissing[rawSrc] = struct{}{}
		return nil
	}
	if err := ensurePathWithinContext(evalCtx, walkRoot, true); err != nil {
		return fmt.Errorf("COPY/ADD source %q: %w", rawSrc, err)
	}
	return walkContextDir(evalCtx, walkRoot, base == ".git", seenFiles)
}

func expandGlobSource(evalCtx, rawSrc, norm string, seenFiles, seenMissing map[string]struct{}) error {
	if err := checkSourceIntermediateDirs(evalCtx, norm); err != nil {
		return fmt.Errorf("COPY/ADD source %q: %w", rawSrc, err)
	}
	pattern := filepath.Join(evalCtx, filepath.FromSlash(norm))
	matches, err := filepath.Glob(pattern)
	if err != nil {
		if _, statErr := os.Lstat(pattern); statErr == nil {
			matches = []string{pattern}
		} else {
			seenMissing[rawSrc] = struct{}{}
			return nil
		}
	}
	if len(matches) == 0 {
		seenMissing[rawSrc] = struct{}{}
		return nil
	}
	includeGit := norm == ".git" || strings.HasPrefix(norm, ".git/")
	for _, match := range matches {
		if err := addMatchedContextPath(evalCtx, match, includeGit, seenFiles); err != nil {
			return err
		}
	}
	return nil
}

func checkSourceIntermediateDirs(evalCtx, norm string) error {
	cur := evalCtx
	parts := strings.Split(norm, "/")
	for _, seg := range parts[:len(parts)-1] {
		if seg == "" || seg == "." || strings.ContainsAny(seg, "*?[") {
			break
		}
		cur = filepath.Join(cur, seg)
		if _, err := os.Lstat(cur); errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err := ensurePathWithinContext(evalCtx, cur, true); err != nil {
			return err
		}
	}
	return nil
}

func ensurePathWithinContext(evalCtx, candidate string, followLeaf bool) error {
	checkPath := candidate
	if !followLeaf {
		checkPath = filepath.Dir(candidate)
	}
	resolved, err := filepath.EvalSymlinks(checkPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if resolved != evalCtx && !strings.HasPrefix(resolved, evalCtx+string(filepath.Separator)) {
		return errors.New("path escapes build context via symlink")
	}
	return nil
}

func addMatchedContextPath(evalCtx, match string, includeGit bool, seenFiles map[string]struct{}) error {
	if err := ensurePathWithinContext(evalCtx, match, false); err != nil {
		return err
	}
	info, err := os.Lstat(match)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		if err := ensurePathWithinContext(evalCtx, match, true); err != nil {
			return err
		}
		return walkContextDir(evalCtx, match, includeGit, seenFiles)
	}
	rel, err := filepath.Rel(evalCtx, match)
	if err != nil {
		return err
	}
	seenFiles[filepath.ToSlash(rel)] = struct{}{}
	return nil
}

func walkContextDir(evalCtx, dir string, includeGit bool, seenFiles map[string]struct{}) error {
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if !includeGit && d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(evalCtx, p)
		if err != nil {
			return err
		}
		seenFiles[filepath.ToSlash(rel)] = struct{}{}
		return nil
	})
}

func hashContextFile(h hash.Hash, evalCtx, rel string) error {
	full := filepath.Join(evalCtx, filepath.FromSlash(rel))
	if err := ensurePathWithinContext(evalCtx, full, false); err != nil {
		return fmt.Errorf("context file %q: %w", rel, err)
	}
	info, err := os.Lstat(full)
	if err != nil {
		return fmt.Errorf("stat context file %q: %w", rel, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(full)
		if err != nil {
			return fmt.Errorf("readlink context file %q: %w", rel, err)
		}
		writeHashField(h, "copy-symlink", rel+"->"+target)
		return nil
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	if err := ensurePathWithinContext(evalCtx, full, true); err != nil {
		return fmt.Errorf("context file %q: %w", rel, err)
	}
	digest, err := sha256FileHex(full)
	if err != nil {
		return fmt.Errorf("hash context file %q: %w", rel, err)
	}
	writeHashField(h, "copy-file", fmt.Sprintf("%s:%04o:%s", rel, info.Mode().Perm(), digest))
	return nil
}

func sha256FileHex(path string) (string, error) {
	f, err := os.Open(path) //nolint:gosec // path is validated inside contextDir or harnessDir
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

func writeHashField(h hash.Hash, tag, value string) {
	_, _ = fmt.Fprintf(h, "%s:%d:%s\x00", tag, len(value), value)
}
