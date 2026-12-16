package workflowrt

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"testing/fstest"
	"time"

	"hatchery/internal/forge"
	"hatchery/internal/linear"
	"hatchery/internal/packs"
	"hatchery/internal/prompts"
)

const (
	hatcheryDirName             = ".hatchery"
	hatcheryConfigRelPath       = ".hatchery/config.yaml"
	hatcheryAgentsRelDir        = ".hatchery/agents"
	maxRepoDeltaFileBytes int64 = 64 << 10
	// Accommodates JSON + base64 expansion of files slightly above the 64 KiB cap so
	// packs.LoadProjectDeltaFromFS / size checks report exact errors without risking OOM.
	maxRepoContentResponseBytes int64 = 512 << 10
	defaultGitHubContentsURL          = "https://api.github.com"
	githubContentsAPIVersion          = "2022-11-28"
)

var (
	embeddedPackLoaderOnce sync.Once
	embeddedPackLoader     *packs.Loader
	embeddedPackLoaderErr  error
)

func defaultEmbeddedPackLoader() (*packs.Loader, error) {
	embeddedPackLoaderOnce.Do(func() {
		embeddedPackLoader, embeddedPackLoaderErr = packs.NewEmbeddedLoader()
	})
	return embeddedPackLoader, embeddedPackLoaderErr
}

// EffectivePackLoader returns rt.Packs when configured, otherwise falling back to
// a cached embedded packs.Loader so zero-value Runtime{} instances remain safe.
func (rt Runtime) EffectivePackLoader() (*packs.Loader, error) {
	if rt.Packs != nil {
		return rt.Packs, nil
	}
	return defaultEmbeddedPackLoader()
}

// LoadPack returns the validated platform pack for platform using rt's effective pack loader.
func (rt Runtime) LoadPack(platform string) (packs.Pack, error) {
	loader, err := rt.EffectivePackLoader()
	if err != nil {
		return packs.Pack{}, err
	}
	return loader.Get(platform)
}

// RepoDirEntry describes a single entry inside a remote repository directory.
type RepoDirEntry struct {
	Name string
	Type string // "file", "dir", or "symlink"
}

// RepoFileReader reads a raw repository file at ref (branch, tag, or commit SHA).
// Missing files MUST return (nil, false, nil).
type RepoFileReader interface {
	ReadRepoFile(ctx context.Context, repo, ref, filePath string) ([]byte, bool, error)
}

// RepoDirLister is an optional extension to RepoFileReader that lists immediate entries
// inside a repository directory at ref. Missing directories MUST return (nil, false, nil).
type RepoDirLister interface {
	ListRepoDir(ctx context.Context, repo, ref, dirPath string) ([]RepoDirEntry, bool, error)
}

// RepoFileReaderFactory constructs a RepoFileReader for a Git provider and remote URL.
type RepoFileReaderFactory func(gitProvider, gitRemote string) (RepoFileReader, error)

// ProjectContext bundles the resolved platform pack, optional target-repository
// .hatchery/ delta, and merged EffectiveProjectConfig for a project.
type ProjectContext struct {
	Pack      packs.Pack
	Delta     packs.ProjectDelta
	Effective packs.EffectiveProjectConfig
}

// BuildStagePackContext resolves the 3-part prompt PackContext for (platform, delta, stage)
// using rt's effective pack loader. Unknown platforms fall back safely to the default pack.
func (rt Runtime) BuildStagePackContext(platform string, delta packs.ProjectDelta, stage prompts.Name) prompts.PackContext {
	loader, err := rt.EffectivePackLoader()
	if err != nil || loader == nil {
		return prompts.PackContext{
			Platform:     normalizePlatformName(platform),
			ProjectDelta: delta.StageDelta(stage),
		}
	}
	pack, err := loader.Get(platform)
	if err != nil {
		pack = loader.Default()
	}
	guide, projDelta := packs.ResolveStageGuidance(pack, delta, stage)
	return prompts.PackContext{
		Platform:     pack.Config.Name,
		PackGuidance: guide,
		ProjectDelta: projDelta,
	}
}

// MergeEffectiveProjectConfig resolves the platform pack for platform (falling back to
// reg.EffectivePlatform()) and merges pack defaults, optional repo delta, and registry
// overrides into an EffectiveProjectConfig.
func (rt Runtime) MergeEffectiveProjectConfig(
	platform string,
	reg linear.ProjectConfig,
	delta packs.ProjectDelta,
	repoRoot string,
) (packs.EffectiveProjectConfig, error) {
	effPlatform := cmp.Or(strings.ToLower(strings.TrimSpace(platform)), reg.EffectivePlatform())
	pack, err := rt.LoadPack(effPlatform)
	if err != nil {
		return packs.EffectiveProjectConfig{}, err
	}
	return packs.MergeProjectConfig(pack, reg, delta, repoRoot), nil
}

// LoadLocalProjectDelta loads optional .hatchery/config.yaml and .hatchery/agents/*.md
// deltas from a local checkout directory. Missing .hatchery/ returns an empty delta and nil error.
func LoadLocalProjectDelta(repoRoot string) (packs.ProjectDelta, error) {
	if strings.TrimSpace(repoRoot) == "" {
		return packs.ProjectDelta{}, nil
	}
	return packs.LoadProjectDelta(repoRoot)
}

// LoadRepoProjectDelta loads optional .hatchery/config.yaml and .hatchery/agents/*.md
// deltas from repo at ref via the configured forge content reader (without booting a VM).
// Missing .hatchery/ files return an empty ProjectDelta and nil error; malformed config or
// invalid agent deltas return a descriptive error.
func (rt Runtime) LoadRepoProjectDelta(ctx context.Context, repo, ref string) (packs.ProjectDelta, error) {
	var gitProvider, gitRemote, baseBranch string
	if _, projCfg, found := rt.LookupProjectForRepo(repo); found {
		gitProvider = projCfg.GitProvider
		gitRemote = projCfg.GitRemote
		baseBranch = projCfg.BaseBranch
	}
	effectiveRef := cmp.Or(strings.TrimSpace(ref), strings.TrimSpace(baseBranch))
	return rt.LoadRepoProjectDeltaForRemote(ctx, gitProvider, gitRemote, repo, effectiveRef)
}

// LoadRepoProjectDeltaForRemote loads optional .hatchery/ deltas from repo at ref using
// explicit Git provider and remote metadata.
func (rt Runtime) LoadRepoProjectDeltaForRemote(
	ctx context.Context,
	gitProvider, gitRemote, repo, ref string,
) (packs.ProjectDelta, error) {
	targetRepo := strings.Trim(strings.TrimSpace(repo), "/")
	if targetRepo == "" {
		return packs.ProjectDelta{}, nil
	}
	reader, err := rt.resolveRepoFileReader(gitProvider, gitRemote)
	if err != nil {
		return packs.ProjectDelta{}, err
	}
	if reader == nil {
		return packs.ProjectDelta{}, nil
	}
	return LoadRepoProjectDeltaWithReader(ctx, reader, targetRepo, strings.TrimSpace(ref))
}

func (rt Runtime) resolveRepoFileReader(gitProvider, gitRemote string) (RepoFileReader, error) {
	if rt.RepoFiles != nil {
		return rt.RepoFiles(gitProvider, gitRemote)
	}
	if rt.Forge != nil {
		provider, err := rt.Forge(gitProvider, gitRemote)
		if err != nil {
			return nil, err
		}
		if reader, ok := provider.(RepoFileReader); ok {
			return reader, nil
		}
	}
	return nil, nil //nolint:nilnil // nil reader signals zero-config no-op when no repo file reader is configured
}

// ResolveProjectContext loads the platform pack and remote .hatchery/ delta for reg at ref,
// then merges pack defaults, repo delta, and registry overrides into a ProjectContext.
func (rt Runtime) ResolveProjectContext(
	ctx context.Context,
	reg linear.ProjectConfig,
	ref string,
) (ProjectContext, error) {
	pack, err := rt.LoadPack(reg.EffectivePlatform())
	if err != nil {
		return ProjectContext{}, err
	}
	effectiveRef := cmp.Or(strings.TrimSpace(ref), strings.TrimSpace(reg.BaseBranch), "main")
	delta, err := rt.LoadRepoProjectDeltaForRemote(ctx, reg.GitProvider, reg.GitRemote, reg.Repo, effectiveRef)
	if err != nil {
		return ProjectContext{}, err
	}
	eff := packs.MergeProjectConfig(pack, reg, delta, "")
	return ProjectContext{
		Pack:      pack,
		Delta:     delta,
		Effective: eff,
	}, nil
}

// ResolveProjectContextFromDir loads the platform pack and local .hatchery/ delta from
// repoRoot, then merges pack defaults (with repoRoot convention checks), repo delta, and
// registry overrides into a ProjectContext.
func (rt Runtime) ResolveProjectContextFromDir(
	reg linear.ProjectConfig,
	repoRoot string,
) (ProjectContext, error) {
	pack, err := rt.LoadPack(reg.EffectivePlatform())
	if err != nil {
		return ProjectContext{}, err
	}
	delta, err := LoadLocalProjectDelta(repoRoot)
	if err != nil {
		return ProjectContext{}, err
	}
	eff := packs.MergeProjectConfig(pack, reg, delta, repoRoot)
	return ProjectContext{
		Pack:      pack,
		Delta:     delta,
		Effective: eff,
	}, nil
}

// LoadRepoProjectDeltaWithReader reads .hatchery/config.yaml and .hatchery/agents/*.md
// from reader into an in-memory fs.FS and validates them via packs.LoadProjectDeltaFromFS.
func LoadRepoProjectDeltaWithReader(
	ctx context.Context,
	reader RepoFileReader,
	repo, ref string,
) (packs.ProjectDelta, error) {
	if reader == nil || strings.TrimSpace(repo) == "" {
		return packs.ProjectDelta{}, nil
	}
	if lister, ok := reader.(RepoDirLister); ok {
		return loadRepoDeltaViaLister(ctx, reader, lister, repo, ref)
	}
	return loadRepoDeltaDirect(ctx, reader, repo, ref)
}

func loadRepoDeltaViaLister(
	ctx context.Context,
	reader RepoFileReader,
	lister RepoDirLister,
	repo, ref string,
) (packs.ProjectDelta, error) {
	entries, found, err := lister.ListRepoDir(ctx, repo, ref, hatcheryDirName)
	if err != nil {
		return packs.ProjectDelta{}, err
	}
	if !found {
		return packs.ProjectDelta{}, nil
	}

	mapFS := fstest.MapFS{
		hatcheryDirName: &fstest.MapFile{Mode: fs.ModeDir | 0o755},
	}
	for _, entry := range entries {
		switch entry.Name {
		case "config.yaml":
			if err := stageRemoteConfigEntry(ctx, reader, repo, ref, entry, mapFS); err != nil {
				return packs.ProjectDelta{}, err
			}
		case "agents":
			if err := stageRemoteAgentsEntry(ctx, reader, lister, repo, ref, entry, mapFS); err != nil {
				return packs.ProjectDelta{}, err
			}
		}
	}
	return packs.LoadProjectDeltaFromFS(mapFS)
}

func stageRemoteConfigEntry(
	ctx context.Context,
	reader RepoFileReader,
	repo, ref string,
	entry RepoDirEntry,
	mapFS fstest.MapFS,
) error {
	switch entry.Type {
	case "symlink":
		mapFS[hatcheryConfigRelPath] = &fstest.MapFile{Mode: fs.ModeSymlink}
		return nil
	case "dir":
		mapFS[hatcheryConfigRelPath] = &fstest.MapFile{Mode: fs.ModeDir | 0o755}
		return nil
	default:
		data, found, err := reader.ReadRepoFile(ctx, repo, ref, hatcheryConfigRelPath)
		if err != nil {
			return err
		}
		if found {
			mapFS[hatcheryConfigRelPath] = &fstest.MapFile{Data: data, Mode: 0o644}
		}
		return nil
	}
}

func stageRemoteAgentsEntry(
	ctx context.Context,
	reader RepoFileReader,
	lister RepoDirLister,
	repo, ref string,
	entry RepoDirEntry,
	mapFS fstest.MapFS,
) error {
	switch entry.Type {
	case "symlink":
		mapFS[hatcheryAgentsRelDir] = &fstest.MapFile{Mode: fs.ModeSymlink}
		return nil
	case "dir":
		agentEntries, found, err := lister.ListRepoDir(ctx, repo, ref, hatcheryAgentsRelDir)
		if err != nil {
			return err
		}
		if !found {
			return nil
		}
		mapFS[hatcheryAgentsRelDir] = &fstest.MapFile{Mode: fs.ModeDir | 0o755}
		for _, ae := range agentEntries {
			if err := stageRemoteAgentFile(ctx, reader, repo, ref, ae, mapFS); err != nil {
				return err
			}
		}
		return nil
	default:
		mapFS[hatcheryAgentsRelDir] = &fstest.MapFile{Data: []byte("not-a-directory"), Mode: 0o644}
		return nil
	}
}

func stageRemoteAgentFile(
	ctx context.Context,
	reader RepoFileReader,
	repo, ref string,
	entry RepoDirEntry,
	mapFS fstest.MapFS,
) error {
	relPath := path.Join(hatcheryAgentsRelDir, entry.Name)
	switch entry.Type {
	case "symlink":
		mapFS[relPath] = &fstest.MapFile{Mode: fs.ModeSymlink}
		return nil
	case "dir":
		mapFS[relPath] = &fstest.MapFile{Mode: fs.ModeDir | 0o755}
		return nil
	default:
		if !isCanonicalAgentFilename(entry.Name) {
			// Stage a placeholder so packs.LoadProjectDeltaFromFS emits the canonical error.
			mapFS[relPath] = &fstest.MapFile{Data: []byte("unsupported"), Mode: 0o644}
			return nil
		}
		data, found, err := reader.ReadRepoFile(ctx, repo, ref, relPath)
		if err != nil {
			return err
		}
		if found {
			mapFS[relPath] = &fstest.MapFile{Data: data, Mode: 0o644}
		}
		return nil
	}
}

func loadRepoDeltaDirect(
	ctx context.Context,
	reader RepoFileReader,
	repo, ref string,
) (packs.ProjectDelta, error) {
	candidates := make([]string, 0, 1+len(packs.AllHats()))
	candidates = append(candidates, hatcheryConfigRelPath)
	for _, hat := range packs.AllHats() {
		candidates = append(candidates, path.Join(hatcheryAgentsRelDir, hat.Filename()))
	}

	mapFS := make(fstest.MapFS)
	for _, relPath := range candidates {
		data, found, err := reader.ReadRepoFile(ctx, repo, ref, relPath)
		if err != nil {
			return packs.ProjectDelta{}, err
		}
		if found {
			mapFS[relPath] = &fstest.MapFile{Data: data, Mode: 0o644}
		}
	}
	if len(mapFS) == 0 {
		return packs.ProjectDelta{}, nil
	}
	return packs.LoadProjectDeltaFromFS(mapFS)
}

func isCanonicalAgentFilename(name string) bool {
	for _, hat := range packs.AllHats() {
		if hat.Filename() == name {
			return true
		}
	}
	return false
}

// LoadAndApplyProjectDelta fetches optional .hatchery/ deltas for state's repo/base_branch
// via rt's configured repo file reader (returning cleanly when no reader or .hatchery/ dir
// exists) and applies merged config + agent deltas onto state while keeping operator/input
// overrides authoritative.
func (rt Runtime) LoadAndApplyProjectDelta(ctx context.Context, state *DevFlowState) error {
	if state == nil {
		return nil
	}
	ref := cmp.Or(strings.TrimSpace(state.BaseBranch), "main")
	delta, err := rt.LoadRepoProjectDeltaForRemote(ctx, state.GitProvider, state.GitRemote, state.Repo, ref)
	if err != nil {
		return fmt.Errorf("load repo .hatchery/ delta for %s: %w", state.Repo, err)
	}
	return rt.ApplyProjectDeltaToState(state, delta)
}

// ApplyProjectDeltaToState attaches delta to state and merges any repo-declared
// .hatchery/config.yaml settings beneath state's explicit operator/input overrides via
// packs.MergeProjectConfig.
func (rt Runtime) ApplyProjectDeltaToState(state *DevFlowState, delta packs.ProjectDelta) error {
	if state == nil {
		return nil
	}
	state.ProjectDelta = delta
	if strings.TrimSpace(state.Platform) == "" {
		state.Platform = state.EffectivePlatform()
	}
	if !delta.HasConfig {
		return nil
	}
	reg := linear.ProjectConfig{
		Platform:          state.EffectivePlatform(),
		CodeRunner:        state.CodeRunner,
		CIMode:            state.CIMode,
		SetupCommand:      state.SetupCommand,
		VerifyCommand:     state.VerifyCommand,
		FastVerifyCommand: state.FastVerifyCommand,
		UIDesign:          state.UIDesign,
	}
	eff, err := rt.MergeEffectiveProjectConfig(state.EffectivePlatform(), reg, delta, "")
	if err != nil {
		return err
	}
	if strings.TrimSpace(state.SetupCommand) == "" && strings.TrimSpace(delta.Config.SetupCommand) != "" {
		state.SetupCommand = eff.SetupCommand
	}
	if strings.TrimSpace(state.VerifyCommand) == "" && strings.TrimSpace(delta.Config.VerifyCommand) != "" {
		state.VerifyCommand = eff.VerifyCommand
	}
	if strings.TrimSpace(state.FastVerifyCommand) == "" && strings.TrimSpace(delta.Config.FastVerifyCommand) != "" {
		state.FastVerifyCommand = eff.FastVerifyCommand
	}
	if state.UIDesign.Enabled || HasExplicitUIDesign(state.UIDesign) {
		state.UIDesign = eff.UIDesign
	}
	return nil
}

// RenderStagePrompt renders stage using data enriched with the 3-part PackContext
// resolved from rt's effective pack loader for platform and delta.
func (rt Runtime) RenderStagePrompt(
	stage prompts.Name,
	data any,
	platform string,
	delta packs.ProjectDelta,
) (string, error) {
	pc := rt.BuildStagePackContext(platform, delta, stage)
	return rt.RenderPrompt(stage, withPackContext(data, pc))
}

// StagePackContext returns the 3-part PackContext for stage using the embedded pack
// loader, s.EffectivePlatform(), and s.ProjectDelta.
func (s DevFlowState) StagePackContext(stage prompts.Name) prompts.PackContext {
	return (Runtime{}).BuildStagePackContext(s.EffectivePlatform(), s.ProjectDelta, stage)
}

// StagePackContextWithRuntime returns the 3-part PackContext for stage using rt's
// effective pack loader (honoring custom rt.Packs / HATCHERY_PACKS_DIR),
// s.EffectivePlatform(), and s.ProjectDelta.
func (s DevFlowState) StagePackContextWithRuntime(rt Runtime, stage prompts.Name) prompts.PackContext {
	return rt.BuildStagePackContext(s.EffectivePlatform(), s.ProjectDelta, stage)
}

func (s DevFlowState) promptPackContext(stage prompts.Name) prompts.PackContext {
	return s.StagePackContext(stage)
}

func normalizePlatformName(platform string) string {
	if norm := strings.ToLower(strings.TrimSpace(platform)); norm != "" {
		return norm
	}
	return packs.DefaultPlatform
}

func refreshPackContextFromRuntime(rt Runtime, stage prompts.Name, data any) any {
	if rt.Packs == nil {
		return data
	}
	pc, ok := extractPackContext(data)
	if !ok || strings.TrimSpace(pc.Platform) == "" {
		return data
	}
	pack, err := rt.Packs.Get(pc.Platform)
	if err != nil {
		return data
	}
	pc.Platform = pack.Config.Name
	pc.PackGuidance = pack.StageGuide(stage)
	return withPackContext(data, pc)
}

func withPackContext(data any, pc prompts.PackContext) any {
	if updated, ok := withPlanPackContext(data, pc); ok {
		return updated
	}
	if updated, ok := withExecPackContext(data, pc); ok {
		return updated
	}
	if updated, ok := withAuxPackContext(data, pc); ok {
		return updated
	}
	return data
}

func withPlanPackContext(data any, pc prompts.PackContext) (any, bool) {
	switch d := data.(type) {
	case prompts.ProposerData:
		d.PackContext = pc
		return d, true
	case prompts.ProposalReviewerData:
		d.PackContext = pc
		return d, true
	case prompts.DesignerData:
		d.PackContext = pc
		return d, true
	case prompts.DesignReviewerData:
		d.PackContext = pc
		return d, true
	case prompts.SpecTasksData:
		d.PackContext = pc
		return d, true
	case prompts.SpecTasksReviewerData:
		d.PackContext = pc
		return d, true
	case prompts.DemoPlannerData:
		d.PackContext = pc
		return d, true
	default:
		return nil, false
	}
}

func withExecPackContext(data any, pc prompts.PackContext) (any, bool) {
	switch d := data.(type) {
	case prompts.ImplementerData:
		d.PackContext = pc
		return d, true
	case prompts.CodeReviewerData:
		d.PackContext = pc
		return d, true
	case prompts.DemoVerifierData:
		d.PackContext = pc
		return d, true
	case prompts.ArchiverData:
		d.PackContext = pc
		return d, true
	case prompts.CIFixerData:
		d.PackContext = pc
		return d, true
	case prompts.PRFeedbackData:
		d.PackContext = pc
		return d, true
	default:
		return nil, false
	}
}

func withAuxPackContext(data any, pc prompts.PackContext) (any, bool) {
	switch d := data.(type) {
	case prompts.BugReproducerData:
		d.PackContext = pc
		return d, true
	case prompts.BugFixerData:
		d.PackContext = pc
		return d, true
	case prompts.BugReviewerData:
		d.PackContext = pc
		return d, true
	case prompts.BugVerifierData:
		d.PackContext = pc
		return d, true
	case prompts.ExploratoryTesterData:
		d.PackContext = pc
		return d, true
	case prompts.CompounderData:
		d.PackContext = pc
		return d, true
	case prompts.FeedbackTriagerData:
		d.PackContext = pc
		return d, true
	case prompts.EpicPlannerData:
		d.PackContext = pc
		return d, true
	default:
		return nil, false
	}
}

func extractPackContext(data any) (prompts.PackContext, bool) {
	if pc, ok := extractPlanPackContext(data); ok {
		return pc, true
	}
	if pc, ok := extractExecPackContext(data); ok {
		return pc, true
	}
	return extractAuxPackContext(data)
}

func extractPlanPackContext(data any) (prompts.PackContext, bool) {
	switch d := data.(type) {
	case prompts.ProposerData:
		return d.PackContext, true
	case prompts.ProposalReviewerData:
		return d.PackContext, true
	case prompts.DesignerData:
		return d.PackContext, true
	case prompts.DesignReviewerData:
		return d.PackContext, true
	case prompts.SpecTasksData:
		return d.PackContext, true
	case prompts.SpecTasksReviewerData:
		return d.PackContext, true
	case prompts.DemoPlannerData:
		return d.PackContext, true
	default:
		return prompts.PackContext{}, false
	}
}

func extractExecPackContext(data any) (prompts.PackContext, bool) {
	switch d := data.(type) {
	case prompts.ImplementerData:
		return d.PackContext, true
	case prompts.CodeReviewerData:
		return d.PackContext, true
	case prompts.DemoVerifierData:
		return d.PackContext, true
	case prompts.ArchiverData:
		return d.PackContext, true
	case prompts.CIFixerData:
		return d.PackContext, true
	case prompts.PRFeedbackData:
		return d.PackContext, true
	default:
		return prompts.PackContext{}, false
	}
}

func extractAuxPackContext(data any) (prompts.PackContext, bool) {
	switch d := data.(type) {
	case prompts.BugReproducerData:
		return d.PackContext, true
	case prompts.BugFixerData:
		return d.PackContext, true
	case prompts.BugReviewerData:
		return d.PackContext, true
	case prompts.BugVerifierData:
		return d.PackContext, true
	case prompts.ExploratoryTesterData:
		return d.PackContext, true
	case prompts.CompounderData:
		return d.PackContext, true
	case prompts.FeedbackTriagerData:
		return d.PackContext, true
	case prompts.EpicPlannerData:
		return d.PackContext, true
	default:
		return prompts.PackContext{}, false
	}
}

type forgeHTTPContentReader struct {
	provider    string // "forgejo" or "github"
	baseURL     string
	tokenSource forge.TokenSource
	httpClient  *http.Client
}

type forgeContentObject struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Encoding string `json:"encoding"`
	Content  string `json:"content"`
	Size     int64  `json:"size"`
}

// NewForgejoRepoFileReader creates a RepoFileReader (+ RepoDirLister) backed by the Forgejo
// REST contents API (/api/v1/repos/{owner}/{repo}/contents/{path}?ref={ref}).
func NewForgejoRepoFileReader(baseURL, token string, httpClient *http.Client) (RepoFileReader, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return nil, errors.New("forge contents: base_url is required")
	}
	if _, err := url.ParseRequestURI(base); err != nil {
		return nil, fmt.Errorf("forge contents: invalid base_url %q: %w", base, err)
	}
	tok := strings.TrimSpace(token)
	if tok == "" {
		return nil, errors.New("forge contents: forgejo token is required")
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &forgeHTTPContentReader{
		provider:    "forgejo",
		baseURL:     base,
		tokenSource: forge.StaticTokenSource(tok),
		httpClient:  httpClient,
	}, nil
}

// NewGitHubRepoFileReader creates a RepoFileReader (+ RepoDirLister) backed by the GitHub
// REST contents API (/repos/{owner}/{repo}/contents/{path}?ref={ref}).
func NewGitHubRepoFileReader(baseURL string, tokenSource forge.TokenSource, httpClient *http.Client) (RepoFileReader, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = defaultGitHubContentsURL
	}
	if _, err := url.ParseRequestURI(base); err != nil {
		return nil, fmt.Errorf("forge contents: invalid base_url %q: %w", base, err)
	}
	if tokenSource == nil {
		return nil, errors.New("forge contents: github token source is required")
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &forgeHTTPContentReader{
		provider:    "github",
		baseURL:     base,
		tokenSource: tokenSource,
		httpClient:  httpClient,
	}, nil
}

func (r *forgeHTTPContentReader) ListRepoDir(
	ctx context.Context,
	repo, ref, dirPath string,
) ([]RepoDirEntry, bool, error) {
	raw, found, err := r.fetchContentsRaw(ctx, repo, ref, dirPath)
	if err != nil || !found {
		return nil, found, err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, true, nil
	}
	if trimmed[0] == '[' {
		var items []forgeContentObject
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, false, fmt.Errorf("packs: decode %s directory listing: %w", dirPath, err)
		}
		entries := make([]RepoDirEntry, 0, len(items))
		for _, item := range items {
			entries = append(entries, RepoDirEntry{
				Name: item.Name,
				Type: strings.ToLower(strings.TrimSpace(item.Type)),
			})
		}
		return entries, true, nil
	}
	var single forgeContentObject
	if err := json.Unmarshal(trimmed, &single); err != nil {
		return nil, false, fmt.Errorf("packs: decode %s metadata: %w", dirPath, err)
	}
	if strings.EqualFold(strings.TrimSpace(single.Type), "symlink") {
		return nil, false, fmt.Errorf("packs: symlink %q is not allowed", dirPath)
	}
	return nil, false, fmt.Errorf("packs: %q must be a directory", dirPath)
}

func (r *forgeHTTPContentReader) ReadRepoFile(
	ctx context.Context,
	repo, ref, filePath string,
) ([]byte, bool, error) {
	raw, found, err := r.fetchContentsRaw(ctx, repo, ref, filePath)
	if err != nil || !found {
		return nil, found, err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		return nil, false, fmt.Errorf("packs: %q is not a regular file", filePath)
	}
	var obj forgeContentObject
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, false, fmt.Errorf("packs: decode %s: %w", filePath, err)
	}
	objType := strings.ToLower(strings.TrimSpace(obj.Type))
	if objType == "symlink" {
		return nil, false, fmt.Errorf("packs: symlink %q is not allowed", filePath)
	}
	if objType != "" && objType != "file" {
		return nil, false, fmt.Errorf("packs: %q is not a regular file", filePath)
	}
	if obj.Size > maxRepoDeltaFileBytes {
		return nil, false, fmt.Errorf("packs: read %s: %q exceeds maximum size of %d bytes", filePath, filePath, maxRepoDeltaFileBytes)
	}
	return decodeForgeContentObject(filePath, obj)
}

func decodeForgeContentObject(filePath string, obj forgeContentObject) ([]byte, bool, error) {
	enc := strings.ToLower(strings.TrimSpace(obj.Encoding))
	switch enc {
	case "base64":
		cleaned := strings.NewReplacer("\r", "", "\n", "", " ", "", "\t", "").Replace(obj.Content)
		decoded, err := base64.StdEncoding.DecodeString(cleaned)
		if err != nil {
			return nil, false, fmt.Errorf("packs: decode base64 %s: %w", filePath, err)
		}
		return decoded, true, nil
	case "":
		if obj.Content == "" {
			return []byte{}, true, nil
		}
		return []byte(obj.Content), true, nil
	default:
		return nil, false, fmt.Errorf("packs: read %s: unsupported content encoding %q", filePath, obj.Encoding)
	}
}

func (r *forgeHTTPContentReader) fetchContentsRaw(
	ctx context.Context,
	repo, ref, relPath string,
) ([]byte, bool, error) {
	endpoint, err := r.buildContentsURL(repo, ref, relPath)
	if err != nil {
		return nil, false, err
	}
	token, err := r.tokenSource.Token(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("forge contents: resolve auth token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return nil, false, fmt.Errorf("forge contents: build request: %w", err)
	}
	if r.provider == "github" {
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", githubContentsAPIVersion)
	} else {
		req.Header.Set("Authorization", "token "+token)
		req.Header.Set("Accept", "application/json")
	}

	resp, err := r.httpClient.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("forge contents %s: %w", relPath, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, false, nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxRepoContentResponseBytes+1))
	if err != nil {
		return nil, false, fmt.Errorf("forge contents %s: read response: %w", relPath, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, false, fmt.Errorf("forge contents %s: HTTP %d: %s", relPath, resp.StatusCode, TruncateText(strings.TrimSpace(string(raw)), 200))
	}
	if int64(len(raw)) > maxRepoContentResponseBytes {
		return nil, false, fmt.Errorf("packs: %q exceeds maximum response size of %d bytes", relPath, maxRepoContentResponseBytes)
	}
	return raw, true, nil
}

func (r *forgeHTTPContentReader) buildContentsURL(repo, ref, relPath string) (string, error) {
	owner, name, err := splitRepoSlug(repo)
	if err != nil {
		return "", err
	}
	escapedPath, err := escapeRepoRelPath(relPath)
	if err != nil {
		return "", err
	}
	prefix := "/api/v1/repos"
	if r.provider == "github" {
		prefix = "/repos"
	}
	endpoint := fmt.Sprintf("%s%s/%s/%s/contents/%s",
		r.baseURL,
		prefix,
		url.PathEscape(owner),
		url.PathEscape(name),
		escapedPath,
	)
	if trimmedRef := strings.TrimSpace(ref); trimmedRef != "" {
		endpoint += "?ref=" + url.QueryEscape(trimmedRef)
	}
	return endpoint, nil
}

func splitRepoSlug(repo string) (string, string, error) {
	trimmed := strings.Trim(strings.TrimSpace(repo), "/")
	parts := strings.Split(trimmed, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" || parts[0] == "." || parts[0] == ".." || parts[1] == "." || parts[1] == ".." {
		return "", "", fmt.Errorf("forge contents: invalid repo %q (expected owner/name)", repo)
	}
	return parts[0], parts[1], nil
}

func escapeRepoRelPath(relPath string) (string, error) {
	trimmed := strings.TrimSpace(relPath)
	if trimmed == "" || strings.HasPrefix(trimmed, "/") || strings.ContainsAny(trimmed, "\\\x00") {
		return "", fmt.Errorf("forge contents: invalid relative path %q", relPath)
	}
	for seg := range strings.SplitSeq(trimmed, "/") {
		if seg == ".." {
			return "", fmt.Errorf("forge contents: path traversal not allowed in %q", relPath)
		}
	}
	clean := path.Clean(trimmed)
	if clean == "." || !fs.ValidPath(clean) {
		return "", fmt.Errorf("forge contents: invalid relative path %q", relPath)
	}
	segs := strings.Split(clean, "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	return strings.Join(segs, "/"), nil
}
