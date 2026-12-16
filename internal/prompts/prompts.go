package prompts

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"text/template"
)

// Name identifies an agent prompt template.
type Name string

const (
	Proposer          Name = "proposer"
	ProposalReviewer  Name = "proposal_reviewer"
	Designer          Name = "designer"
	DesignReviewer    Name = "design_reviewer"
	SpecTasks         Name = "spec_tasks"
	SpecTasksReviewer Name = "spec_tasks_reviewer"
	DemoPlanner       Name = "demo_planner"
	Implementer       Name = "implementer"
	CodeReviewer      Name = "code_reviewer"
	DemoVerifier      Name = "demo_verifier"
	Archiver          Name = "archiver"
	CIFixer           Name = "ci_fixer"
	PRFeedback        Name = "pr_feedback"
	BugReproducer     Name = "bug_reproducer"
	BugFixer          Name = "bug_fixer"
	BugReviewer       Name = "bug_reviewer"
	BugVerifier       Name = "bug_verifier"
	ExploratoryTester Name = "exploratory_tester"
	Compounder        Name = "compounder"
	FeedbackTriager   Name = "feedback_triager"
	EpicPlanner       Name = "epic_planner"
)

// AllNames returns all required agent prompt template names in canonical order.
func AllNames() []Name {
	return []Name{
		Proposer,
		ProposalReviewer,
		Designer,
		DesignReviewer,
		SpecTasks,
		SpecTasksReviewer,
		DemoPlanner,
		Implementer,
		CodeReviewer,
		DemoVerifier,
		Archiver,
		CIFixer,
		PRFeedback,
		BugReproducer,
		BugFixer,
		BugReviewer,
		BugVerifier,
		ExploratoryTester,
		Compounder,
		FeedbackTriager,
		EpicPlanner,
	}
}

var knownNames = map[Name]any{
	Proposer:          ProposerData{},
	ProposalReviewer:  ProposalReviewerData{},
	Designer:          DesignerData{},
	DesignReviewer:    DesignReviewerData{},
	SpecTasks:         SpecTasksData{},
	SpecTasksReviewer: SpecTasksReviewerData{},
	DemoPlanner:       DemoPlannerData{},
	Implementer:       ImplementerData{},
	CodeReviewer:      CodeReviewerData{},
	DemoVerifier:      DemoVerifierData{},
	Archiver:          ArchiverData{},
	CIFixer:           CIFixerData{},
	PRFeedback:        PRFeedbackData{},
	BugReproducer:     BugReproducerData{},
	BugFixer:          BugFixerData{},
	BugReviewer:       BugReviewerData{},
	BugVerifier:       BugVerifierData{},
	ExploratoryTester: ExploratoryTesterData{},
	Compounder:        CompounderData{},
	FeedbackTriager:   FeedbackTriagerData{},
	EpicPlanner:       EpicPlannerData{},
}

// IsKnown reports whether name is a recognized prompt identifier.
func (n Name) IsKnown() bool {
	_, ok := knownNames[n]
	return ok
}

// Filename returns the template filename for a known prompt name.
func (n Name) Filename() string {
	return string(n) + ".tmpl"
}

// ProposerData holds variables for proposer.tmpl (explore & write proposal.md).
type ProposerData struct {
	PackContext
	IssueID            string
	Title              string
	IssueDescription   string
	IssueComments      string
	IssueLinks         string
	Repo               string
	BaseBranch         string
	ProposalBranch     string
	ChangeID           string
	ChangeDir          string
	CodeRunner         string
	VerifyCommand      string
	Feedback           string
	UIDesignEnabled    bool
	IOSUIDesignEnabled bool // Deprecated: transitional shim removed in SAC-554.
	DesignSystemPath   string
	ScreensPath        string
	MobbinCollections  []string
	MockupViewport     string
}

// HasUIDesign reports whether UI design artifacts are enabled.
func (d ProposerData) HasUIDesign() bool {
	return d.UIDesignEnabled || d.IOSUIDesignEnabled
}

func (d ProposerData) withNormalizedUIDesign() any {
	d.UIDesignEnabled = d.HasUIDesign()
	return d
}

// ProposalReviewerData holds variables for proposal_reviewer.tmpl.
type ProposalReviewerData struct {
	PackContext
	IssueID            string
	Title              string
	IssueDescription   string
	IssueComments      string
	IssueLinks         string
	BaseBranch         string
	ChangeID           string
	ChangeDir          string
	UIDesignEnabled    bool
	IOSUIDesignEnabled bool // Deprecated: transitional shim removed in SAC-554.
	DesignSystemPath   string
	ScreensPath        string
	MobbinCollections  []string
	MockupViewport     string
}

// HasUIDesign reports whether UI design artifacts are enabled.
func (d ProposalReviewerData) HasUIDesign() bool {
	return d.UIDesignEnabled || d.IOSUIDesignEnabled
}

func (d ProposalReviewerData) withNormalizedUIDesign() any {
	d.UIDesignEnabled = d.HasUIDesign()
	return d
}

// DesignerData holds variables for designer.tmpl (write design.md from repo architecture).
type DesignerData struct {
	PackContext
	IssueID            string
	Title              string
	IssueDescription   string
	IssueComments      string
	IssueLinks         string
	Repo               string
	BaseBranch         string
	DesignBranch       string
	ChangeID           string
	ChangeDir          string
	CodeRunner         string
	VerifyCommand      string
	Feedback           string
	UIDesignEnabled    bool
	IOSUIDesignEnabled bool // Deprecated: transitional shim removed in SAC-554.
	DesignSystemPath   string
	ScreensPath        string
	MobbinCollections  []string
	MockupViewport     string
	ProposalHumanNotes string
}

// HasUIDesign reports whether UI design artifacts are enabled.
func (d DesignerData) HasUIDesign() bool {
	return d.UIDesignEnabled || d.IOSUIDesignEnabled
}

func (d DesignerData) withNormalizedUIDesign() any {
	d.UIDesignEnabled = d.HasUIDesign()
	return d
}

// DesignReviewerData holds variables for design_reviewer.tmpl.
type DesignReviewerData struct {
	PackContext
	IssueID            string
	Title              string
	IssueDescription   string
	IssueComments      string
	IssueLinks         string
	BaseBranch         string
	ChangeID           string
	ChangeDir          string
	UIDesignEnabled    bool
	IOSUIDesignEnabled bool // Deprecated: transitional shim removed in SAC-554.
	DesignSystemPath   string
	ScreensPath        string
	MobbinCollections  []string
	MockupViewport     string
	ProposalHumanNotes string
}

// HasUIDesign reports whether UI design artifacts are enabled.
func (d DesignReviewerData) HasUIDesign() bool {
	return d.UIDesignEnabled || d.IOSUIDesignEnabled
}

func (d DesignReviewerData) withNormalizedUIDesign() any {
	d.UIDesignEnabled = d.HasUIDesign()
	return d
}

// SpecTasksData holds variables for spec_tasks.tmpl (write specs/** and tasks.md).
type SpecTasksData struct {
	PackContext
	IssueID            string
	Title              string
	IssueDescription   string
	IssueComments      string
	IssueLinks         string
	Repo               string
	BaseBranch         string
	ChangeID           string
	ChangeDir          string
	CodeRunner         string
	CIMode             string
	VerifyCommand      string
	FastVerifyCommand  string
	Feedback           string
	UIDesignEnabled    bool
	IOSUIDesignEnabled bool // Deprecated: transitional shim removed in SAC-554.
	DesignSystemPath   string
	ScreensPath        string
	MobbinCollections  []string
	MockupViewport     string
	ProposalHumanNotes string
}

// HasUIDesign reports whether UI design artifacts are enabled.
func (d SpecTasksData) HasUIDesign() bool {
	return d.UIDesignEnabled || d.IOSUIDesignEnabled
}

func (d SpecTasksData) withNormalizedUIDesign() any {
	d.UIDesignEnabled = d.HasUIDesign()
	return d
}

// SpecTasksReviewerData holds variables for spec_tasks_reviewer.tmpl.
type SpecTasksReviewerData struct {
	PackContext
	IssueID            string
	Title              string
	IssueDescription   string
	IssueComments      string
	IssueLinks         string
	BaseBranch         string
	ChangeID           string
	ChangeDir          string
	UIDesignEnabled    bool
	IOSUIDesignEnabled bool // Deprecated: transitional shim removed in SAC-554.
	DesignSystemPath   string
	ScreensPath        string
	MobbinCollections  []string
	MockupViewport     string
	ProposalHumanNotes string
}

// HasUIDesign reports whether UI design artifacts are enabled.
func (d SpecTasksReviewerData) HasUIDesign() bool {
	return d.UIDesignEnabled || d.IOSUIDesignEnabled
}

func (d SpecTasksReviewerData) withNormalizedUIDesign() any {
	d.UIDesignEnabled = d.HasUIDesign()
	return d
}

// DemoPlannerData holds variables for demo_planner.tmpl (independent end-user demo plan).
type DemoPlannerData struct {
	PackContext
	IssueID                  string
	Title                    string
	IssueDescription         string
	IssueComments            string
	IssueLinks               string
	Repo                     string
	BaseBranch               string
	ChangeID                 string
	ChangeDir                string
	CodeRunner               string
	Feedback                 string
	UIDesignEnabled          bool
	IOSUIDesignEnabled       bool // Deprecated: transitional shim removed in SAC-554.
	DesignSystemPath         string
	MobbinCollections        []string
	HasApprovedDesignMockups bool
	FastTrack                bool
	DemoMode                 string
	DemoModeReason           string
}

// HasUIDesign reports whether UI design artifacts are enabled.
func (d DemoPlannerData) HasUIDesign() bool {
	return d.UIDesignEnabled || d.IOSUIDesignEnabled
}

func (d DemoPlannerData) withNormalizedUIDesign() any {
	d.UIDesignEnabled = d.HasUIDesign()
	return d
}

// ImplementerData holds variables for implementer.tmpl (apply-change over tasks.md + demo-plan.md).
type ImplementerData struct {
	PackContext
	IssueID                  string
	Title                    string
	IssueDescription         string
	IssueComments            string
	IssueLinks               string
	ChangeID                 string
	ChangeDir                string
	DemoPlanFile             string
	CodeRunner               string
	CIMode                   string
	Feedback                 string
	VerifyCommand            string
	FastVerifyCommand        string
	Branch                   string
	BaseBranch               string
	UIDesignEnabled          bool
	IOSUIDesignEnabled       bool // Deprecated: transitional shim removed in SAC-554.
	DesignSystemPath         string
	MobbinCollections        []string
	HasApprovedDesignMockups bool
	FastTrack                bool
	DemoMode                 string
	DemoModeReason           string
	FastTrackDemoPlan        string
}

// HasUIDesign reports whether UI design artifacts are enabled.
func (d ImplementerData) HasUIDesign() bool {
	return d.UIDesignEnabled || d.IOSUIDesignEnabled
}

func (d ImplementerData) withNormalizedUIDesign() any {
	d.UIDesignEnabled = d.HasUIDesign()
	return d
}

// CodeReviewerData holds variables for code_reviewer.tmpl (multi-agent review subsystem over PR patch).
type CodeReviewerData struct {
	PackContext
	IssueID           string
	Title             string
	IssueDescription  string
	IssueComments     string
	IssueLinks        string
	Repo              string
	PRNumber          int
	PRURL             string
	HeadSHA           string
	ChangeID          string
	ChangeDir         string
	Branch            string
	BaseBranch        string
	CIMode            string
	FastVerifyCommand string
	Cycle             int
	FastTrack         bool
}

// DemoVerifierData holds variables for demo_verifier.tmpl (multimodal clean-slate demo verifier).
type DemoVerifierData struct {
	PackContext
	IssueID                  string
	Title                    string
	IssueDescription         string
	IssueComments            string
	IssueLinks               string
	Repo                     string
	Branch                   string
	BaseBranch               string
	ChangeID                 string
	ChangeDir                string
	CodeRunner               string
	Cycle                    int
	UIDesignEnabled          bool
	IOSUIDesignEnabled       bool // Deprecated: transitional shim removed in SAC-554.
	DesignSystemPath         string
	MobbinCollections        []string
	HasApprovedDesignMockups bool
	FastTrack                bool
	DemoMode                 string
	FastTrackDemoPlan        string
}

// HasUIDesign reports whether UI design artifacts are enabled.
func (d DemoVerifierData) HasUIDesign() bool {
	return d.UIDesignEnabled || d.IOSUIDesignEnabled
}

func (d DemoVerifierData) withNormalizedUIDesign() any {
	d.UIDesignEnabled = d.HasUIDesign()
	return d
}

// ArchiverData holds variables for archiver.tmpl (post-PR-approval openspec archive-change on BaseBranch).
type ArchiverData struct {
	PackContext
	IssueID    string
	Title      string
	Repo       string
	PRURL      string
	ChangeID   string
	ChangeDir  string
	BaseBranch string
}

// CIFixerData holds variables for ci_fixer.tmpl.
type CIFixerData struct {
	PackContext
	IssueID           string
	Title             string
	ChangeID          string
	ChangeDir         string
	Branch            string
	BaseBranch        string
	HeadSHA           string
	Summary           string
	FailingLogs       string
	HumanGuidance     string
	CIMode            string
	VerifyCommand     string
	FastVerifyCommand string
}

// PRFeedbackData holds variables for pr_feedback.tmpl.
type PRFeedbackData struct {
	PackContext
	IssueID                  string
	Title                    string
	IssueDescription         string
	IssueComments            string
	IssueLinks               string
	ChangeID                 string
	ChangeDir                string
	DemoPlanFile             string
	CodeRunner               string
	PRURL                    string
	Branch                   string
	BaseBranch               string
	PRFeedback               string
	ReviewFeedback           string
	DemoFeedback             string
	CIMode                   string
	VerifyCommand            string
	FastVerifyCommand        string
	UIDesignEnabled          bool
	IOSUIDesignEnabled       bool // Deprecated: transitional shim removed in SAC-554.
	DesignSystemPath         string
	MobbinCollections        []string
	HasApprovedDesignMockups bool
	FastTrack                bool
	DemoMode                 string
	FastTrackDemoPlan        string
}

// HasUIDesign reports whether UI design artifacts are enabled.
func (d PRFeedbackData) HasUIDesign() bool {
	return d.UIDesignEnabled || d.IOSUIDesignEnabled
}

func (d PRFeedbackData) withNormalizedUIDesign() any {
	d.UIDesignEnabled = d.HasUIDesign()
	return d
}

// BugReproducerData holds variables for bug_reproducer.tmpl (OpenSpec-aware TDD red phase).
type BugReproducerData struct {
	PackContext
	IssueID          string
	Title            string
	IssueDescription string
	IssueComments    string
	IssueLinks       string
	Repo             string
	Branch           string
	BaseBranch       string
	VerifyCommand    string
	HumanGuidance    string
}

// BugFixerData holds variables for bug_fixer.tmpl (minimal root-cause green phase).
type BugFixerData struct {
	PackContext
	IssueID           string
	Title             string
	IssueDescription  string
	IssueComments     string
	IssueLinks        string
	Repo              string
	Branch            string
	BaseBranch        string
	RootCause         string
	ReproTestPath     string
	ReproCommand      string
	FailureExcerpt    string
	Feedback          string
	CIMode            string
	VerifyCommand     string
	FastVerifyCommand string
}

// BugReviewerData holds variables for bug_reviewer.tmpl (multi-agent bug PR review orchestrator).
type BugReviewerData struct {
	PackContext
	IssueID          string
	Title            string
	IssueDescription string
	IssueComments    string
	IssueLinks       string
	Repo             string
	PRNumber         int
	PRURL            string
	HeadSHA          string
	Branch           string
	BaseBranch       string
	RootCause        string
	ReproTestPath    string
	ReproCommand     string
	Cycle            int
}

// BugVerifierData holds variables for bug_verifier.tmpl (exploratory-flow Phase 1 Testing verification).
type BugVerifierData struct {
	PackContext
	Repo              string
	BaseBranch        string
	HeadSHA           string
	SetupCommand      string
	CIMode            string
	VerifyCommand     string
	FastVerifyCommand string
	ExploreCommand    string
	IssuesJSON        string
}

// ExploratoryTesterData holds variables for exploratory_tester.tmpl (exploratory-flow Phase 2 adversarial QA).
type ExploratoryTesterData struct {
	PackContext
	Repo                 string
	BaseBranch           string
	HeadSHA              string
	SinceSHA             string
	RecentChangesSummary string
	CapabilitiesPath     string
	CodeRunner           string
	IOSAppExploration    bool // Deprecated: transitional shim removed in SAC-554.
	ScreensPath          string
	DesignSystemPath     string
	SetupCommand         string
	VerifyCommand        string
	ExploreCommand       string
	FocusHints           string
	MaxBugs              int
	ExistingIssuesJSON   string
}

// CompounderData holds variables for compounder.tmpl (compound-flow trace-driven repository compounding
// and compound-revise human PR review iterations).
type CompounderData struct {
	PackContext
	Repo                string
	BaseBranch          string
	CompoundBranch      string
	RunDate             string
	MaxNetAgentsMDLines int
	HasEvalsDir         bool
	IsHatcheryRepo      bool
	DigestPath          string
	DigestJSON          string
	EvalFeedback        string
	UIDesignEnabled     bool
	IOSUIDesignEnabled  bool // Deprecated: transitional shim removed in SAC-554.
	DesignSystemPath    string
	PRNumber            int
	PRFeedback          string
	CurrentDiff         string
	CIFeedback          string
}

// HasUIDesign reports whether UI design artifacts are enabled.
func (d CompounderData) HasUIDesign() bool {
	return d.UIDesignEnabled || d.IOSUIDesignEnabled
}

func (d CompounderData) withNormalizedUIDesign() any {
	enabled := d.HasUIDesign()
	d.UIDesignEnabled = enabled
	d.IOSUIDesignEnabled = enabled
	return d
}

// FeedbackTriagerData holds variables for feedback_triager.tmpl (feedback-flow multimodal user feedback triage).
type FeedbackTriagerData struct {
	PackContext
	Project            string
	Repo               string
	BaseBranch         string
	HeadSHA            string
	HeadCommitCount    int
	Source             string
	SubmissionID       string
	Kind               string
	SubmittedAt        string
	AppVersion         string
	BuildNumber        string
	DeviceModel        string
	OSVersion          string
	Locale             string
	TesterComment      string
	HasCrashLog        bool
	CrashLogPath       string
	ScreenshotPaths    []string
	DesignSystemPath   string
	ScreensPath        string
	ExistingIssuesJSON string
}

// EpicPlannerData holds variables for epic_planner.tmpl (epic-launch read-only DAG & cross-slice scope planner).
type EpicPlannerData struct {
	PackContext
	EpicID          string
	EpicTitle       string
	EpicDescription string
	Repo            string
	BaseBranch      string
	SubtreeSummary  string
	ContextDir      string
}

// Loader fetches raw prompt template text by name.
// Control-plane implementations can implement this interface to serve prompts
// from an API, database, or workflow input without changing rendering logic.
type Loader interface {
	Load(name Name) (string, error)
}

// Store renders named prompt templates with structured data.
type Store interface {
	Render(name Name, data any) (string, error)
}

// FSLoader loads prompt templates (<name>.tmpl) from an fs.FS.
type FSLoader struct {
	fsys fs.FS
}

// NewFSLoader creates a Loader backed by an fs.FS.
func NewFSLoader(fsys fs.FS) *FSLoader {
	return &FSLoader{fsys: fsys}
}

// NewDirLoader creates a Loader that reads <name>.tmpl files from dir.
func NewDirLoader(dir string) (*FSLoader, error) {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return nil, errors.New("prompts directory must not be empty")
	}
	info, err := os.Stat(trimmed)
	if err != nil {
		return nil, fmt.Errorf("stat prompts directory %q: %w", trimmed, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("prompts path %q is not a directory", trimmed)
	}
	return NewFSLoader(os.DirFS(trimmed)), nil
}

// Load reads the raw template text for name from the underlying filesystem.
func (l *FSLoader) Load(name Name) (string, error) {
	if !name.IsKnown() {
		return "", fmt.Errorf("unknown prompt %q", name)
	}
	if l == nil || l.fsys == nil {
		return "", errors.New("prompt filesystem loader is not configured")
	}
	data, err := fs.ReadFile(l.fsys, name.Filename())
	if err != nil {
		return "", fmt.Errorf("read prompt template %s: %w", name.Filename(), err)
	}
	if strings.TrimSpace(string(data)) == "" {
		return "", fmt.Errorf("prompt template %s is empty", name.Filename())
	}
	return string(data), nil
}

// Renderer parses and executes Go text/template prompts obtained from a Loader.
type Renderer struct {
	loader Loader
	funcs  template.FuncMap
}

// NewRenderer creates a Renderer backed by loader.
func NewRenderer(loader Loader) (*Renderer, error) {
	if loader == nil {
		return nil, errors.New("prompt loader must not be nil")
	}
	return &Renderer{
		loader: loader,
		funcs: template.FuncMap{
			"truncate":            truncateText,
			"humanWritingStyle":   humanWritingStyle,
			"reviewSummaryStyle":  reviewSummaryStyle,
			"testingPolicy":       testingPolicy,
			"verifyCommandsBlock": verifyCommandsBlock,
			"localVerifyPolicy":   localVerifyPolicy,
		},
	}, nil
}

// NewDirRenderer creates a Renderer backed by dir and validates all required templates.
func NewDirRenderer(dir string) (*Renderer, error) {
	loader, err := NewDirLoader(dir)
	if err != nil {
		return nil, err
	}
	r, err := NewRenderer(loader)
	if err != nil {
		return nil, err
	}
	if err := r.Validate(); err != nil {
		return nil, err
	}
	return r, nil
}

// Validate loads, parses, and dry-renders every required prompt template
// against its typed zero-value data struct to catch missing files, syntax
// errors, and invalid field references at startup.
func (r *Renderer) Validate() error {
	for _, name := range AllNames() {
		if _, err := r.Render(name, knownNames[name]); err != nil {
			return fmt.Errorf("validate prompt %q: %w", name, err)
		}
	}
	return nil
}

// Render loads and renders the named prompt template with data.
func (r *Renderer) Render(name Name, data any) (string, error) {
	if r == nil || r.loader == nil {
		return "", errors.New("prompt renderer is not configured")
	}
	if !name.IsKnown() {
		return "", fmt.Errorf("unknown prompt %q", name)
	}
	raw, err := r.loader.Load(name)
	if err != nil {
		return "", err
	}
	tmpl, err := template.New(string(name)).
		Option("missingkey=error").
		Funcs(r.funcs).
		Parse(raw)
	if err != nil {
		return "", fmt.Errorf("parse prompt template %q: %w", name, err)
	}
	renderData := normalizePromptData(data)
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, renderData); err != nil {
		return "", fmt.Errorf("render prompt template %q: %w", name, err)
	}
	rendered := strings.TrimSpace(buf.String())
	if provider, ok := renderData.(packContextProvider); ok {
		return composePrompt(rendered, provider.packContext()), nil
	}
	return rendered, nil
}

// TemplateSHA256 returns the lowercase hex SHA-256 digest of the raw named prompt template.
func (r *Renderer) TemplateSHA256(name Name) (string, error) {
	if r == nil || r.loader == nil {
		return "", errors.New("prompt renderer is not configured")
	}
	if !name.IsKnown() {
		return "", fmt.Errorf("unknown prompt %q", name)
	}
	raw, err := r.loader.Load(name)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:]), nil
}

func truncateText(s string, maxLen int) string {
	if maxLen <= 0 || len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}
