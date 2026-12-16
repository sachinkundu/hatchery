package doctor

import (
	"context"
	"runtime"
	"strings"

	"hatchery/internal/linear"
	"hatchery/internal/packs"
)

// Seam identifies which onboarding boundary a preflight check validates.
type Seam string

const (
	SeamControlPlane Seam = "control_plane"
	SeamRepo         Seam = "repo"
	SeamWorker       Seam = "worker"
)

// Status represents the outcome of an individual preflight check.
type Status string

const (
	StatusPass Status = "pass"
	StatusWarn Status = "warn"
	StatusFail Status = "fail"
)

// CheckResult is a single structured onboarding preflight check outcome.
type CheckResult struct {
	Seam        Seam   `json:"seam"`
	Name        string `json:"name"`
	Status      Status `json:"status"`
	Detail      string `json:"detail"`
	Remediation string `json:"remediation,omitempty"`
}

// Report is the aggregate onboarding preflight result for a target project.
type Report struct {
	Project  string        `json:"project"`
	Platform string        `json:"platform"`
	Passed   bool          `json:"passed"`
	Checks   []CheckResult `json:"checks"`
}

// Add appends a check result and updates Report.Passed.
func (r *Report) Add(c CheckResult) {
	r.Checks = append(r.Checks, c)
	if c.Status == StatusFail {
		r.Passed = false
	}
}

// Options configures a `hatchery doctor <project>` preflight run.
type Options struct {
	Project          string
	ProjectsFile     string
	PacksDir         string
	RepoDir          string
	RunSetup         bool
	SkipControlPlane bool
	SkipWorker       bool
	LocalTools       bool
	WorkerSSH        string
}

// Deps supplies injectable adapters so every doctor seam can be unit-tested
// without live network calls, real git clones, or host shell commands.
type Deps struct {
	LoadProjects func(path string) (map[string]linear.ProjectConfig, error)
	LoadPacks    func(dir string) (*packs.Loader, error)
	ForgeProber  ForgeProber
	LinearProber LinearProber
	RepoCloner   RepoCloner
	SetupRunner  SetupRunner
	ToolProber   ToolProber
	HostOS       string
}

// Run executes the onboarding preflight checks across control-plane, repo, and
// worker seams for opts.Project.
func Run(ctx context.Context, opts Options, deps Deps) Report {
	projectName := strings.TrimSpace(opts.Project)
	report := Report{
		Project: projectName,
		Passed:  true,
	}

	if projectName == "" {
		report.Add(CheckResult{
			Seam:        SeamControlPlane,
			Name:        "registry_project",
			Status:      StatusFail,
			Detail:      "project name is required",
			Remediation: "Run `hatchery doctor <project>` with a project name registered in projects.json.",
		})
		return report
	}

	resolvedName, projCfg, ok := checkRegistryProject(&report, projectName, opts.ProjectsFile, deps)
	if !ok {
		return report
	}
	report.Project = resolvedName

	pack, ok := checkPlatformPack(&report, projCfg, opts.PacksDir, deps)
	if !ok {
		return report
	}
	report.Platform = pack.Config.Name

	if !opts.SkipControlPlane {
		runControlPlaneProbes(ctx, &report, resolvedName, projCfg, deps)
	}

	eff := runRepoChecks(ctx, &report, projCfg, pack, opts, deps)

	if !opts.SkipWorker {
		runWorkerChecks(ctx, &report, eff, opts, deps)
	}

	return report
}

func hostOS(deps Deps) string {
	if osName := strings.ToLower(strings.TrimSpace(deps.HostOS)); osName != "" {
		return osName
	}
	return runtime.GOOS
}
