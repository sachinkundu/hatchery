package prompts

import (
	"bytes"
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
	Planner      Name = "planner"
	PlanReviewer Name = "plan_reviewer"
	Implementer  Name = "implementer"
	CodeReviewer Name = "code_reviewer"
	CIFixer      Name = "ci_fixer"
	PRFeedback   Name = "pr_feedback"
	Concluder    Name = "concluder"
)

// AllNames returns all required agent prompt template names in canonical order.
func AllNames() []Name {
	return []Name{
		Planner,
		PlanReviewer,
		Implementer,
		CodeReviewer,
		CIFixer,
		PRFeedback,
		Concluder,
	}
}

var knownNames = map[Name]any{
	Planner:      PlannerData{},
	PlanReviewer: PlanReviewerData{},
	Implementer:  ImplementerData{},
	CodeReviewer: CodeReviewerData{},
	CIFixer:      CIFixerData{},
	PRFeedback:   PRFeedbackData{},
	Concluder:    ConcluderData{},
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

// PlannerData holds the template variables for the planner prompt.
type PlannerData struct {
	IssueID          string
	Title            string
	IssueDescription string
	Repo             string
	Branch           string
	BaseBranch       string
	Plan             string
	Feedback         string
}

// PlanReviewerData holds the template variables for the plan_reviewer prompt.
type PlanReviewerData struct {
	IssueID          string
	Title            string
	IssueDescription string
	Plan             string
}

// ImplementerData holds the template variables for the implementer prompt.
type ImplementerData struct {
	IssueID          string
	Title            string
	IssueDescription string
	Plan             string
	Feedback         string
	VerifyCommand    string
	Branch           string
	BaseBranch       string
}

// CodeReviewerData holds the template variables for the code_reviewer prompt.
type CodeReviewerData struct {
	IssueID          string
	Title            string
	IssueDescription string
	Plan             string
	Branch           string
	BaseBranch       string
}

// CIFixerData holds the template variables for the ci_fixer prompt.
type CIFixerData struct {
	IssueID       string
	Title         string
	Branch        string
	BaseBranch    string
	HeadSHA       string
	Summary       string
	FailingLogs   string
	HumanGuidance string
	VerifyCommand string
}

// PRFeedbackData holds the template variables for the pr_feedback prompt.
type PRFeedbackData struct {
	IssueID          string
	Title            string
	IssueDescription string
	Plan             string
	PRURL            string
	Branch           string
	PRFeedback       string
	ReviewFeedback   string
	VerifyCommand    string
}

// ConcluderData holds the template variables for the concluder prompt.
type ConcluderData struct {
	IssueID          string
	Title            string
	IssueDescription string
	Repo             string
	BaseBranch       string
	PRURL            string
	PlanCycles       int
	ImplCycles       int
	CICycles         int
	PRFeedbackCycles int
	Plan             string
	Diff             string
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
			"truncate": truncateText,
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
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("render prompt template %q: %w", name, err)
	}
	return strings.TrimSpace(buf.String()), nil
}

func truncateText(s string, maxLen int) string {
	if maxLen <= 0 || len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}
