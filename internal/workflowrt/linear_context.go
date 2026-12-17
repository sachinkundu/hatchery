package workflowrt

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/linear"
	"hatchery/internal/microvm"
)

const (
	LinearContextDirPath                   = "$" + EnvScratchDir + "/" + ScratchSubpathLinear
	linearContextBundlesSubdir             = "linear-context"
	LinearContextMaterializedTrace         = "linear:context-materialized"
	LinearContextMacOSMaterialized         = "linear:context-materialized-macos"
	MaxLinearContextBundleBytes            = 25 << 20
	MaxFirecrackerLinearContextBundleBytes = 3 << 20
	MaxInlineLinearContextBundleBytes      = 1 << 20
	maxLinearContextUncompressedSize       = 40 << 20
	MaxLinearContextFiles                  = 100
	MaxIssueCommentsBytes                  = 24000
	MaxRelatedIssueFileBytes               = 64000
)

var (
	linearContextDirShellExpr  = ScratchShellPath(ScratchSubpathLinear)
	linearContextPartShellExpr = ScratchShellPath(ScratchSubpathLinear, ".bundle.b64.part")
)

type issueContextFetcher interface {
	GetIssueContext(ctx context.Context, idOrIdentifier string) (linear.IssueContext, error)
}

func FetchLinearIssueContext(ctx context.Context, lin LinearClient, issueID string) (linear.IssueContext, error) {
	if fetcher, ok := lin.(issueContextFetcher); ok {
		return fetcher.GetIssueContext(ctx, issueID)
	}
	issue, err := lin.GetIssue(ctx, issueID)
	if err != nil {
		return linear.IssueContext{}, err
	}
	return linear.IssueContext{Issue: issue}, nil
}

type linearContextTransferLimits struct {
	MaxBundleBytes      int64
	MaxAttachTotalBytes int64
	MaxAttachFileBytes  int64
	Label               string
}

func resolveLinearContextTransferLimits(rt Runtime) linearContextTransferLimits {
	if strings.TrimSpace(rt.TrajectoryDir) == "" {
		return linearContextTransferLimits{
			MaxBundleBytes:      MaxInlineLinearContextBundleBytes,
			MaxAttachTotalBytes: MaxInlineLinearContextBundleBytes,
			MaxAttachFileBytes:  MaxInlineLinearContextBundleBytes,
			Label:               fmt.Sprintf("inline Hatchet state budget (%s)", formatHumanByteSize(MaxInlineLinearContextBundleBytes)),
		}
	}
	return linearContextTransferLimits{
		MaxBundleBytes:      MaxFirecrackerLinearContextBundleBytes,
		MaxAttachTotalBytes: MaxFirecrackerLinearContextBundleBytes,
		MaxAttachFileBytes:  MaxFirecrackerLinearContextBundleBytes,
		Label:               fmt.Sprintf("Firecracker transfer budget (%s)", formatHumanByteSize(MaxFirecrackerLinearContextBundleBytes)),
	}
}

func ApplyLinearIssueContext(ctx context.Context, rt Runtime, state *DevFlowState, ic linear.IssueContext) error {
	_, err := ApplyLinearIssueContextWithIncluded(ctx, rt, state, ic)
	return err
}

func ApplyLinearIssueContextWithIncluded(
	ctx context.Context,
	rt Runtime,
	state *DevFlowState,
	ic linear.IssueContext,
) ([]linear.IssueContext, error) {
	if strings.TrimSpace(ic.Issue.Title) != "" {
		state.Title = ic.Issue.Title
	}
	state.IssueDescription = ic.Issue.Description
	state.IssueURL = ic.Issue.URL
	state.IssueComments = FormatLinearComments(ic.Comments, MaxIssueCommentsBytes)

	var logFn func(string)
	if logger, ok := ctx.(contextLogger); ok {
		logFn = logger.Log
	}

	lin := rt.LinearFor(state.SkipLinear)
	admitted, skippedIncluded := resolveIncludedIssues(ctx, lin, ic.Issue, state.IssueID, logFn)
	applyIncludedIssuesState(state, ic.Issue, admitted, skippedIncluded)

	base := collectLinearContextBase(ic, admitted...)
	files := base.files
	limits := resolveLinearContextTransferLimits(rt)

	var (
		downloaded []MaterializedLinearAttachment
		skipped    []SkippedLinearAttachment
	)
	if lin != nil {
		if dl, ok := lin.(linearUploadDownloader); ok {
			candidates := collectLinearUploadCandidates(ic, base.docs, admitted...)
			var attFiles map[string][]byte
			downloaded, skipped, attFiles = downloadLinearAttachments(ctx, dl, candidates, linearAttachmentDownloadBudget{
				MaxCount:      MaxLinearContextFiles - len(files),
				MaxFileBytes:  limits.MaxAttachFileBytes,
				MaxTotalBytes: limits.MaxAttachTotalBytes,
				BudgetLabel:   limits.Label,
			}, logFn)
			maps.Copy(files, attFiles)
		}
	}

	rawTarGz, downloaded, skipped, err := packLinearContextWithAttachmentTrim(files, downloaded, skipped, limits.MaxBundleBytes, limits.Label, logFn)
	if err != nil {
		return nil, err
	}

	var skippedOnly []SkippedIncludedIssue
	if len(admitted) == 0 && len(skippedIncluded) > 0 {
		skippedOnly = skippedIncluded
	}
	state.IssueLinks = formatLinearContextIndexWithIncluded(ic, admitted, skippedOnly, base.metas, downloaded, skipped)

	if len(files) == 0 {
		state.HasLinearContextFiles = false
		state.LinearContextBundleKey = ""
		state.LinearContextBundleB64 = ""
		return admitted, nil
	}

	if dir := strings.TrimSpace(rt.TrajectoryDir); dir != "" {
		key, saveErr := SaveLinearContextBundleFile(dir, rawTarGz)
		if saveErr != nil {
			return nil, fmt.Errorf("save linear context bundle: %w", saveErr)
		}
		state.LinearContextBundleKey = key
		state.LinearContextBundleB64 = ""
	} else {
		if int64(len(rawTarGz)) > MaxInlineLinearContextBundleBytes {
			return nil, fmt.Errorf("inline linear context bundle exceeds %d byte limit (%d bytes)", MaxInlineLinearContextBundleBytes, len(rawTarGz))
		}
		state.LinearContextBundleKey = ""
		state.LinearContextBundleB64 = base64.StdEncoding.EncodeToString(rawTarGz)
	}
	state.HasLinearContextFiles = true
	return admitted, nil
}

func applyIncludedIssuesState(
	state *DevFlowState,
	primary linear.Issue,
	admitted []linear.IssueContext,
	skipped []SkippedIncludedIssue,
) {
	if len(admitted) == 0 {
		state.IncludedIssueIDs = nil
		state.IncludedIssuesSummary = ""
		state.IncludedIssueProject = ""
		state.IncludedIssueTeam = ""
		return
	}
	ids := make([]string, 0, len(admitted))
	for _, item := range admitted {
		if id := strings.ToUpper(cmp.Or(strings.TrimSpace(item.Issue.Identifier), strings.TrimSpace(item.Issue.ID))); id != "" {
			ids = append(ids, id)
		}
	}
	state.IncludedIssueIDs = ids
	state.IncludedIssuesSummary = FormatIncludedIssuesSummary(admitted, skipped)
	state.IncludedIssueProject, state.IncludedIssueTeam = extractPrimaryScope(primary)
}

func packLinearContextWithAttachmentTrim(
	files map[string][]byte,
	downloaded []MaterializedLinearAttachment,
	skipped []SkippedLinearAttachment,
	maxBundleBytes int64,
	budgetLabel string,
	logFn func(string),
) ([]byte, []MaterializedLinearAttachment, []SkippedLinearAttachment, error) {
	if len(files) == 0 {
		return nil, downloaded, skipped, nil
	}
	if maxBundleBytes <= 0 || maxBundleBytes > MaxLinearContextBundleBytes {
		maxBundleBytes = MaxLinearContextBundleBytes
	}
	for {
		rawTarGz, err := packLinearContextBundleWithLimit(files, maxBundleBytes)
		if err == nil {
			return rawTarGz, downloaded, skipped, nil
		}
		if !errors.Is(err, errLinearBundleTooLarge) || len(downloaded) == 0 {
			return nil, downloaded, skipped, fmt.Errorf("pack linear context bundle: %w", err)
		}
		last := downloaded[len(downloaded)-1]
		downloaded = downloaded[:len(downloaded)-1]
		delete(files, linearContextAttachmentsSubdir+"/"+last.Filename)
		reason := fmt.Sprintf("exceeded %s", cmp.Or(budgetLabel, formatHumanByteSize(maxBundleBytes)+" compressed limit"))
		skipped = append(skipped, SkippedLinearAttachment{
			Label:       last.Filename,
			SourceIssue: last.SourceIssue,
			URL:         last.URL,
			Reason:      reason,
		})
		if logFn != nil {
			logFn(fmt.Sprintf("[linear] dropped attachment %q (%s): %s", last.Filename, last.SourceIssue, reason))
		}
		if len(files) == 0 {
			return nil, downloaded, skipped, nil
		}
	}
}

func FormatLinearComments(comments []linear.Comment, maxBytes int) string {
	var formatted []string
	for _, c := range comments {
		body := strings.TrimSpace(c.Body)
		if body == "" {
			continue
		}
		formatted = append(formatted, formatSingleLinearComment(c, body))
	}
	if len(formatted) == 0 {
		return ""
	}
	joined := strings.Join(formatted, "\n\n")
	if maxBytes <= 0 || len(joined) <= maxBytes {
		return joined
	}
	return keepMostRecentComments(formatted, maxBytes)
}

func formatSingleLinearComment(c linear.Comment, body string) string {
	author := linearCommentAuthor(c)
	ts := formatLinearTimestamp(c.CreatedAt)
	var header string
	if ts != "" {
		header = fmt.Sprintf("- **%s** (%s):", author, ts)
	} else {
		header = fmt.Sprintf("- **%s**:", author)
	}
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	var b strings.Builder
	b.WriteString(header)
	for _, line := range lines {
		b.WriteByte('\n')
		if strings.TrimSpace(line) != "" {
			b.WriteString("  ")
			b.WriteString(line)
		}
	}
	return b.String()
}

func linearCommentAuthor(c linear.Comment) string {
	if c.BotActor != nil && strings.TrimSpace(c.BotActor.Name) != "" {
		return strings.TrimSpace(c.BotActor.Name) + " (bot)"
	}
	if c.User != nil && strings.TrimSpace(c.User.Name) != "" {
		return strings.TrimSpace(c.User.Name)
	}
	return "Unknown"
}

func formatLinearTimestamp(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if parsed, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		return parsed.UTC().Format("2006-01-02 15:04 UTC")
	}
	if parsed, err := time.Parse(time.RFC3339, trimmed); err == nil {
		return parsed.UTC().Format("2006-01-02 15:04 UTC")
	}
	return trimmed
}

func keepMostRecentComments(formatted []string, maxBytes int) string {
	const notice = "_(earlier comments omitted to fit context budget)_\n\n"
	budget := maxBytes - len(notice)
	if budget <= 0 {
		return TruncateText(formatted[len(formatted)-1], maxBytes)
	}
	var kept []string
	used := 0
	for _, entry := range slices.Backward(formatted) {
		extra := len(entry)
		if len(kept) > 0 {
			extra += 2
		}
		if used+extra > budget {
			break
		}
		kept = append(kept, entry)
		used += extra
	}
	if len(kept) == 0 {
		return notice + TruncateText(formatted[len(formatted)-1], budget)
	}
	slices.Reverse(kept)
	return notice + strings.Join(kept, "\n\n")
}

type linkedIssueEntry struct {
	label string
	issue linear.RelatedIssue
}

func collectLinkedIssueEntries(ic linear.IssueContext) []linkedIssueEntry {
	var entries []linkedIssueEntry
	if ic.Epic != nil {
		entries = append(entries, linkedIssueEntry{
			label: "Epic",
			issue: *ic.Epic,
		})
	}
	if ic.Parent != nil {
		label := "Parent"
		if ic.Epic == nil {
			label = "Parent / Epic"
		}
		entries = append(entries, linkedIssueEntry{
			label: label,
			issue: *ic.Parent,
		})
	}
	for _, rel := range ic.Related {
		entries = append(entries, linkedIssueEntry{
			label: relationDisplayLabel(rel.RelationKind),
			issue: rel,
		})
	}
	return entries
}

func relationDisplayLabel(kind string) string {
	switch kind {
	case linear.RelationEpic:
		return "Epic"
	case linear.RelationParent:
		return "Parent"
	case linear.RelationBlockedBy:
		return "Blocked by (prerequisite)"
	case linear.RelationBlocks:
		return "Blocks (unblocked when this issue is done)"
	case linear.RelationRelated:
		return "Related"
	case linear.RelationDuplicates:
		return "Duplicates"
	case linear.RelationDuplicatedBy:
		return "Duplicated by"
	default:
		trimmed := strings.TrimSpace(kind)
		if trimmed == "" {
			return "Related"
		}
		return trimmed
	}
}

type linearContextBase struct {
	files map[string][]byte
	docs  []collectedLinearDoc
	metas []MaterializedLinearDoc
}

func collectLinearContextBase(ic linear.IssueContext, included ...linear.IssueContext) linearContextBase {
	files := buildRelatedIssueContextFiles(ic, included...)
	docs, docFiles := collectLinearDocuments(ic, MaxLinearContextFiles-len(files), included...)
	maps.Copy(files, docFiles)
	metas := make([]MaterializedLinearDoc, 0, len(docs))
	for _, d := range docs {
		metas = append(metas, d.meta)
	}
	return linearContextBase{
		files: files,
		docs:  docs,
		metas: metas,
	}
}

func FormatLinearRelatedLinks(ic linear.IssueContext) string {
	base := collectLinearContextBase(ic)
	return FormatLinearContextIndex(ic, base.metas, nil, nil)
}

func formatRelatedIssuesSection(ic linear.IssueContext) string {
	entries := collectLinkedIssueEntries(ic)
	if len(entries) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Full details for each linked issue are saved locally under `" + LinearContextDirPath + "/<ID>.md` — read those files if you need their full description, acceptance criteria, or comments.\n")
	for _, entry := range entries {
		filename := LinearIssueContextFilename(entry.issue)
		if filename == "" {
			continue
		}
		id := cmp.Or(strings.TrimSpace(entry.issue.Identifier), strings.TrimSpace(entry.issue.ID))
		title := strings.TrimSpace(entry.issue.Title)
		stateName := strings.TrimSpace(entry.issue.State.Name)
		fmt.Fprintf(&b, "\n- **%s:** `%s`", entry.label, id)
		if title != "" {
			fmt.Fprintf(&b, " — %s", title)
		}
		if stateName != "" {
			fmt.Fprintf(&b, " (`%s`)", stateName)
		}
		fmt.Fprintf(&b, " — `%s/%s`", LinearContextDirPath, filename)
		if url := strings.TrimSpace(entry.issue.URL); url != "" {
			fmt.Fprintf(&b, " ([Linear](%s))", url)
		}
	}
	return b.String()
}

func LinearIssueContextFilename(rel linear.RelatedIssue) string {
	raw := cmp.Or(strings.TrimSpace(rel.Identifier), strings.TrimSpace(rel.ID))
	if raw == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range raw {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	base := strings.Trim(b.String(), "._")
	if base == "" {
		return ""
	}
	return base + ".md"
}

type mergedRelatedIssue struct {
	labels []string
	issue  linear.RelatedIssue
}

func BuildLinearContextFiles(ic linear.IssueContext) map[string][]byte {
	base := collectLinearContextBase(ic)
	if len(base.files) == 0 {
		return nil
	}
	return base.files
}

func buildRelatedIssueContextFiles(ic linear.IssueContext, included ...linear.IssueContext) map[string][]byte {
	entries := make([]linkedIssueEntry, 0, len(included)+len(ic.Related)+2)
	for _, inc := range included {
		entries = append(entries, linkedIssueEntry{
			label: includedIssueRelationLabel,
			issue: includedIssueToRelated(inc),
		})
	}
	entries = append(entries, collectLinkedIssueEntries(ic)...)
	if len(entries) == 0 {
		return make(map[string][]byte)
	}
	byFile := make(map[string]*mergedRelatedIssue, len(entries))
	for _, entry := range entries {
		mergeLinearContextEntry(byFile, entry)
	}

	files := make(map[string][]byte, len(byFile))
	for _, filename := range slices.Sorted(maps.Keys(byFile)) {
		item := byFile[filename]
		files[filename] = []byte(renderRelatedIssueMarkdown(item.issue, item.labels))
	}
	return files
}

func mergeLinearContextEntry(byFile map[string]*mergedRelatedIssue, entry linkedIssueEntry) {
	filename := LinearIssueContextFilename(entry.issue)
	if filename == "" {
		return
	}
	existing, ok := byFile[filename]
	if !ok {
		if len(byFile) < MaxLinearContextFiles {
			byFile[filename] = &mergedRelatedIssue{
				labels: []string{entry.label},
				issue:  entry.issue,
			}
		}
		return
	}
	if !slices.Contains(existing.labels, entry.label) {
		existing.labels = append(existing.labels, entry.label)
	}
	if strings.TrimSpace(existing.issue.Description) == "" && strings.TrimSpace(entry.issue.Description) != "" {
		existing.issue.Description = entry.issue.Description
	}
	if len(entry.issue.Comments) > len(existing.issue.Comments) {
		existing.issue.Comments = entry.issue.Comments
	}
	if len(existing.issue.Labels) == 0 && len(entry.issue.Labels) > 0 {
		existing.issue.Labels = entry.issue.Labels
	}
}

func renderRelatedIssueMarkdown(rel linear.RelatedIssue, relationships []string) string {
	id := cmp.Or(strings.TrimSpace(rel.Identifier), strings.TrimSpace(rel.ID))
	title := strings.TrimSpace(rel.Title)

	var b strings.Builder
	if title != "" {
		fmt.Fprintf(&b, "# %s: %s\n\n", id, title)
	} else {
		fmt.Fprintf(&b, "# %s\n\n", id)
	}
	if len(relationships) > 0 {
		fmt.Fprintf(&b, "- **Relationship:** %s\n", strings.Join(relationships, ", "))
	}
	if state := strings.TrimSpace(rel.State.Name); state != "" {
		fmt.Fprintf(&b, "- **State:** %s\n", state)
	}
	if len(rel.Labels) > 0 {
		labelNames := make([]string, 0, len(rel.Labels))
		for _, l := range rel.Labels {
			if name := strings.TrimSpace(l.Name); name != "" {
				labelNames = append(labelNames, name)
			}
		}
		if len(labelNames) > 0 {
			fmt.Fprintf(&b, "- **Labels:** %s\n", strings.Join(labelNames, ", "))
		}
	}
	if u := strings.TrimSpace(rel.URL); u != "" {
		fmt.Fprintf(&b, "- **URL:** %s\n", u)
	}

	b.WriteString("\n## Description\n\n")
	if desc := strings.TrimSpace(rel.Description); desc != "" {
		b.WriteString(desc)
		b.WriteByte('\n')
	} else {
		b.WriteString("_No description provided._\n")
	}

	if comments := FormatLinearComments(rel.Comments, MaxIssueCommentsBytes); comments != "" {
		b.WriteString("\n## Comments\n\n")
		b.WriteString(comments)
		b.WriteByte('\n')
	}

	return TruncateText(b.String(), MaxRelatedIssueFileBytes)
}

func PackLinearContextBundleBytes(files map[string][]byte) ([]byte, error) {
	return packLinearContextBundleWithLimit(files, MaxLinearContextBundleBytes)
}

func packLinearContextBundleWithLimit(files map[string][]byte, maxBundleBytes int64) ([]byte, error) {
	if len(files) == 0 {
		return nil, errors.New("linear context bundle has no files")
	}
	if len(files) > MaxLinearContextFiles {
		return nil, fmt.Errorf("linear context bundle exceeds %d file limit (%d files)", MaxLinearContextFiles, len(files))
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if !IsSafeLinearContextFilename(name) {
			_ = tw.Close()
			_ = gz.Close()
			return nil, fmt.Errorf("unsafe linear context filename %q", name)
		}
		content := files[name]
		hdr := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     name,
			Mode:     0o644,
			Size:     int64(len(content)),
			ModTime:  time.Unix(0, 0).UTC(),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return nil, fmt.Errorf("write tar header %s: %w", name, err)
		}
		if _, err := tw.Write(content); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return nil, fmt.Errorf("write tar entry %s: %w", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		_ = gz.Close()
		return nil, fmt.Errorf("close tar writer: %w", err)
	}
	if err := gz.Close(); err != nil {
		return nil, fmt.Errorf("close gzip writer: %w", err)
	}
	if int64(buf.Len()) > maxBundleBytes {
		return nil, fmt.Errorf("%w: %d bytes > %d", errLinearBundleTooLarge, buf.Len(), maxBundleBytes)
	}
	return buf.Bytes(), nil
}

func IsSafeLinearContextFilename(name string) bool {
	return microvm.IsSafeLinearContextFilename(name)
}

func SaveLinearContextBundleFile(trajectoryDir string, rawTarGz []byte) (string, error) {
	cleanDir := strings.TrimSpace(trajectoryDir)
	if cleanDir == "" {
		return "", errors.New("trajectory directory is empty")
	}
	if len(rawTarGz) == 0 {
		return "", errors.New("linear context bundle is empty")
	}
	if int64(len(rawTarGz)) > MaxLinearContextBundleBytes {
		return "", fmt.Errorf("linear context bundle exceeds %d byte limit (%d bytes)", MaxLinearContextBundleBytes, len(rawTarGz))
	}

	sum := sha256.Sum256(rawTarGz)
	key := hex.EncodeToString(sum[:])

	bundleDir := filepath.Join(cleanDir, linearContextBundlesSubdir)
	if err := os.MkdirAll(bundleDir, 0o700); err != nil {
		return "", fmt.Errorf("create linear context bundle directory %q: %w", bundleDir, err)
	}
	tmp, err := os.CreateTemp(bundleDir, ".linear-context-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create temp linear context bundle file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("chmod temp linear context bundle file: %w", err)
	}
	if _, err := tmp.Write(rawTarGz); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("write temp linear context bundle file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close temp linear context bundle file: %w", err)
	}

	target := filepath.Join(bundleDir, key+".tar.gz")
	if err := os.Rename(tmpPath, target); err != nil {
		return "", fmt.Errorf("commit linear context bundle %q: %w", target, err)
	}
	cleanup = false
	return key, nil
}

func LoadLinearContextBundleB64(trajectoryDir string, state DevFlowState) (string, error) {
	key := strings.TrimSpace(state.LinearContextBundleKey)
	if key == "" {
		return strings.TrimSpace(state.LinearContextBundleB64), nil
	}
	if !IsValidApprovedDesignBundleKey(key) {
		return "", fmt.Errorf("invalid linear context bundle key %q", key)
	}
	cleanDir := strings.TrimSpace(trajectoryDir)
	if cleanDir == "" {
		return "", errors.New("trajectory directory is not configured for linear context bundle")
	}

	bundleDir := filepath.Join(cleanDir, linearContextBundlesSubdir)
	f, err := os.OpenInRoot(bundleDir, key+".tar.gz")
	if err != nil {
		return "", fmt.Errorf("open linear context bundle %s: %w", key, err)
	}
	defer func() { _ = f.Close() }()

	rawBytes, err := io.ReadAll(io.LimitReader(f, MaxLinearContextBundleBytes+1))
	if err != nil {
		return "", fmt.Errorf("read linear context bundle %s: %w", key, err)
	}
	if int64(len(rawBytes)) > MaxLinearContextBundleBytes {
		return "", fmt.Errorf("linear context bundle %s exceeds %d byte limit", key, MaxLinearContextBundleBytes)
	}
	sum := sha256.Sum256(rawBytes)
	if gotKey := hex.EncodeToString(sum[:]); gotKey != key {
		return "", fmt.Errorf("linear context bundle %s SHA-256 mismatch (got %s)", key, gotKey)
	}
	return base64.StdEncoding.EncodeToString(rawBytes), nil
}

func ValidateLinearContextArchive(rawB64 string) error {
	rawBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(rawB64))
	if err != nil {
		return fmt.Errorf("decode linear context bundle base64: %w", err)
	}
	if len(rawBytes) == 0 {
		return errors.New("linear context bundle is empty")
	}
	if int64(len(rawBytes)) > MaxLinearContextBundleBytes {
		return fmt.Errorf("linear context bundle exceeds %d byte limit", MaxLinearContextBundleBytes)
	}
	gz, err := gzip.NewReader(bytes.NewReader(rawBytes))
	if err != nil {
		return fmt.Errorf("open linear context gzip: %w", err)
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(gz)
	var (
		fileCount  int
		totalBytes int64
	)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read linear context tar: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			return fmt.Errorf("linear context archive contains non-regular entry %q", hdr.Name)
		}
		if !IsSafeLinearContextFilename(hdr.Name) {
			return fmt.Errorf("linear context archive contains unsafe entry %q", hdr.Name)
		}
		fileCount++
		if fileCount > MaxLinearContextFiles {
			return fmt.Errorf("linear context archive exceeds %d file limit", MaxLinearContextFiles)
		}
		n, copyErr := io.Copy(io.Discard, io.LimitReader(tr, maxLinearContextUncompressedSize-totalBytes+1))
		if copyErr != nil {
			return fmt.Errorf("read linear context entry %q: %w", hdr.Name, copyErr)
		}
		totalBytes += n
		if totalBytes > maxLinearContextUncompressedSize {
			return fmt.Errorf("linear context archive exceeds %d uncompressed byte limit", maxLinearContextUncompressedSize)
		}
	}
	if fileCount == 0 {
		return errors.New("linear context archive contains no files")
	}
	return nil
}

func MaterializeLinearContextBundle(
	ctx hatchet.Context,
	rt Runtime,
	state *DevFlowState,
	useCodeWorkspace bool,
	traceMarker string,
	image string,
) error {
	_, _, err := MaterializeOrStageLinearContextBundle(ctx, rt, state, useCodeWorkspace, traceMarker, image, false)
	return err
}

func MaterializeOrStageLinearContextBundle(
	ctx hatchet.Context,
	rt Runtime,
	state *DevFlowState,
	useCodeWorkspace bool,
	traceMarker string,
	image string,
	deferToNextStep bool,
) (microvm.StreamBundle, bool, error) {
	if !state.HasLinearContextFiles ||
		slices.Contains(state.Trace, traceMarker) ||
		(strings.TrimSpace(state.LinearContextBundleKey) == "" && strings.TrimSpace(state.LinearContextBundleB64) == "") {
		return microvm.StreamBundle{}, false, nil
	}
	if rt.Sandbox == nil {
		return microvm.StreamBundle{}, false, errors.New("materialize-linear-context: sandbox runner is not configured")
	}
	rawB64, err := LoadLinearContextBundleB64(rt.TrajectoryDir, *state)
	if err != nil {
		return microvm.StreamBundle{}, false, fmt.Errorf("materialize-linear-context: %w", err)
	}
	if err := ValidateLinearContextArchive(rawB64); err != nil {
		return microvm.StreamBundle{}, false, fmt.Errorf("materialize-linear-context: %w", err)
	}

	resumeWorkspaceID := state.WorkspaceJobID
	if useCodeWorkspace {
		resumeWorkspaceID = state.CodeWorkspaceID()
	}
	if useCodeWorkspace {
		if pub, ok := rt.Sandbox.(MacStreamBundlePublisher); ok && pub.SupportsStreamBundles(resumeWorkspaceID) {
			return MaterializeLinearContextViaStream(ctx, rt, pub, state, rawB64, traceMarker, image, deferToNextStep)
		}
	}

	if err := runMaterializeLinearContextSteps(ctx, rt, state, rawB64, useCodeWorkspace, image); err != nil {
		return microvm.StreamBundle{}, false, err
	}
	state.Trace = append(state.Trace, traceMarker)
	if useCodeWorkspace || !state.UsesMacOSCodeRunner() {
		state.LinearContextBundleB64 = ""
	}
	return microvm.StreamBundle{}, false, nil
}

func MaterializeLinearContextViaStream(
	ctx hatchet.Context,
	rt Runtime,
	pub MacStreamBundlePublisher,
	state *DevFlowState,
	rawB64 string,
	traceMarker string,
	image string,
	deferToNextStep bool,
) (microvm.StreamBundle, bool, error) {
	tarGzBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(rawB64))
	if err != nil {
		return microvm.StreamBundle{}, false, fmt.Errorf("materialize-linear-context: decode bundle: %w", err)
	}
	streamBundle, err := pub.PublishStreamBundle(
		ctx,
		microvm.StreamBundleKindLinear,
		microvm.StreamBundleTargetLinear,
		tarGzBytes,
		MaxLinearContextBundleBytes,
	)
	if err != nil {
		return microvm.StreamBundle{}, false, fmt.Errorf("materialize-linear-context: %w", err)
	}
	if deferToNextStep {
		state.Trace = append(state.Trace, traceMarker)
		state.LinearContextBundleB64 = ""
		return streamBundle, true, nil
	}
	res, err := rt.Sandbox.RunStep(ctx, "materialize-linear-context", 1, microvm.Request{
		Command:       ":",
		ResumeFrom:    state.CodeWorkspaceID(),
		Image:         image,
		StreamBundles: []microvm.StreamBundle{streamBundle},
	})
	if err != nil {
		return microvm.StreamBundle{}, false, fmt.Errorf("materialize-linear-context: %w", err)
	}
	state.RecordCodeWorkspaceResult(res)
	state.Trace = append(state.Trace, traceMarker)
	state.LinearContextBundleB64 = ""
	return microvm.StreamBundle{}, false, nil
}

func runMaterializeLinearContextSteps(
	ctx hatchet.Context,
	rt Runtime,
	state *DevFlowState,
	rawB64 string,
	useCodeWorkspace bool,
	image string,
) error {
	trimmedB64 := strings.TrimSpace(rawB64)
	if decodedLen := exactBase64DecodedLen(trimmedB64); decodedLen > MaxFirecrackerLinearContextBundleBytes {
		return fmt.Errorf("materialize-linear-context: chunked bundle (%d bytes) exceeds Firecracker transfer budget (%d bytes)", decodedLen, MaxFirecrackerLinearContextBundleBytes)
	}
	resumeID := func() string {
		if useCodeWorkspace {
			return state.CodeWorkspaceID()
		}
		return state.WorkspaceJobID
	}
	setWorkspaceID := func(id string) {
		if useCodeWorkspace {
			state.SetCodeWorkspaceID(id)
			return
		}
		state.WorkspaceJobID = id
	}

	if len(rawB64) <= MaxMaterializeDesignChunkB64Bytes {
		res, err := rt.Sandbox.RunStep(ctx, "materialize-linear-context", 1, microvm.Request{
			Command:    BuildMaterializeLinearContextCommand(rawB64),
			ResumeFrom: resumeID(),
			Image:      image,
		})
		if err != nil {
			return fmt.Errorf("materialize-linear-context: %w", err)
		}
		setWorkspaceID(res.ID)
		return nil
	}

	chunks := SplitMaterializeDesignChunks(rawB64, MaxMaterializeDesignChunkB64Bytes)
	for i := range chunks {
		res, err := rt.Sandbox.RunStep(ctx, "materialize-linear-context", i+1, microvm.Request{
			Command:    MaterializeLinearContextChunkCommand(chunks, i),
			ResumeFrom: resumeID(),
			Image:      image,
		})
		if err != nil {
			return fmt.Errorf("materialize-linear-context chunk %d/%d: %w", i+1, len(chunks), err)
		}
		setWorkspaceID(res.ID)
	}
	return nil
}

func exactBase64DecodedLen(b64 string) int64 {
	n := len(b64)
	if n == 0 {
		return 0
	}
	pad := 0
	if b64[n-1] == '=' {
		pad++
		if n >= 2 && b64[n-2] == '=' {
			pad++
		}
	}
	return int64(base64.StdEncoding.DecodedLen(n) - pad)
}

func BuildMaterializeLinearContextCommand(rawB64 string) string {
	trimmedB64 := strings.TrimSpace(rawB64)
	lines := []string{
		"set -eu",
		`: ` + ScratchShellPath(),
		`pre_status=$(git status --porcelain)`,
		`tmp_tar="${TMPDIR:-/tmp}/hatchery-linear-context-$$.tar.gz"`,
		`trap 'rm -f "$tmp_tar"' EXIT`,
		fmt.Sprintf(`rm -rf %s && mkdir -p %s`, linearContextDirShellExpr, linearContextDirShellExpr),
		`base64 -d <<'HATCHERY_LINEAR_CONTEXT_EOF' > "$tmp_tar"`,
		trimmedB64,
		`HATCHERY_LINEAR_CONTEXT_EOF`,
		fmt.Sprintf(`tar -xzf "$tmp_tar" -C %s`, linearContextDirShellExpr),
		`post_status=$(git status --porcelain)`,
		`if [ "$pre_status" != "$post_status" ]; then echo "linear context materialization modified tracked git status:" >&2; printf '%s\n' "$post_status" >&2; exit 1; fi`,
	}
	return strings.Join(lines, "\n")
}

func MaterializeLinearContextChunkCommand(chunks []string, idx int) string {
	switch idx {
	case 0:
		return buildMaterializeLinearContextChunkStartCommand(chunks[idx])
	case len(chunks) - 1:
		return buildMaterializeLinearContextChunkFinishCommand(chunks[idx])
	default:
		return buildMaterializeLinearContextChunkAppendCommand(chunks[idx])
	}
}

func buildMaterializeLinearContextChunkStartCommand(chunk string) string {
	lines := []string{
		"set -eu",
		`pre_status=$(git status --porcelain)`,
		fmt.Sprintf(`rm -rf %s && mkdir -p %s`, linearContextDirShellExpr, linearContextDirShellExpr),
		fmt.Sprintf(`cat <<'HATCHERY_LINEAR_CONTEXT_EOF' > %s`, linearContextPartShellExpr),
		chunk,
		`HATCHERY_LINEAR_CONTEXT_EOF`,
		`post_status=$(git status --porcelain)`,
		`if [ "$pre_status" != "$post_status" ]; then echo "linear context materialization modified tracked git status:" >&2; printf '%s\n' "$post_status" >&2; exit 1; fi`,
	}
	return strings.Join(lines, "\n")
}

func buildMaterializeLinearContextChunkAppendCommand(chunk string) string {
	lines := []string{
		"set -eu",
		fmt.Sprintf(`cat <<'HATCHERY_LINEAR_CONTEXT_EOF' >> %s`, linearContextPartShellExpr),
		chunk,
		`HATCHERY_LINEAR_CONTEXT_EOF`,
	}
	return strings.Join(lines, "\n")
}

func buildMaterializeLinearContextChunkFinishCommand(chunk string) string {
	lines := []string{
		"set -eu",
		`: ` + ScratchShellPath(),
		`pre_status=$(git status --porcelain)`,
		`tmp_tar="${TMPDIR:-/tmp}/hatchery-linear-context-$$.tar.gz"`,
		fmt.Sprintf(`part_file=%s`, linearContextPartShellExpr),
		`trap 'rm -f "$tmp_tar" "$part_file"' EXIT`,
		fmt.Sprintf(`cat <<'HATCHERY_LINEAR_CONTEXT_EOF' >> %s`, linearContextPartShellExpr),
		chunk,
		`HATCHERY_LINEAR_CONTEXT_EOF`,
		fmt.Sprintf(`tr -d '\r\n' < %s | base64 -d > "$tmp_tar"`, linearContextPartShellExpr),
		fmt.Sprintf(`rm -f %s`, linearContextPartShellExpr),
		fmt.Sprintf(`tar -xzf "$tmp_tar" -C %s`, linearContextDirShellExpr),
		`post_status=$(git status --porcelain)`,
		`if [ "$pre_status" != "$post_status" ]; then echo "linear context materialization modified tracked git status:" >&2; printf '%s\n' "$post_status" >&2; exit 1; fi`,
	}
	return strings.Join(lines, "\n")
}
