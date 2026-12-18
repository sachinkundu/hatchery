package microvm

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
)

const (
	RunLimit                 = 24 * time.Hour
	TimeoutFixture           = 30 * time.Second
	HeartbeatInterval        = 2 * time.Second
	HeartbeatGrace           = time.Minute
	MaxBundleBytes           = 256 << 20
	MaxLogBytes              = 8 << 20
	MacMaxLogBytes           = 32 << 20
	DefaultLogReadChunkBytes = 2 << 20
	MaxArchiveBytes          = 128 << 20
	LegacyWorkspaceBytes     = 2 << 30
	WorkspaceBytes           = 8 << 30
	PreviewBytes             = 4096
	MaxRequestBytes          = 2 << 20
	InputOffset              = MaxRequestBytes + 512

	MaxResultBytes = 4092
	ProgressOffset = 4096
	StdoutOffset   = 8192
	StderrOffset   = StdoutOffset + MaxLogBytes
	ArchiveOffset  = StderrOffset + MaxLogBytes
	ResultDiskSize = ArchiveOffset + MaxArchiveBytes
)

var (
	uuidPattern   = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)
	stagePattern  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	jobIDPattern  = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}(?:-[a-z][a-z0-9-]{0,31}-[0-9]{1,4})?$`)
	bundlePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,119}\.tar(\.gz)?$`)
	imagePattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}\.ext4$`)
	modelPattern  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/-]{0,127}$`)
)

const (
	CredentialAgy     = "agy"
	CredentialForgejo = "forgejo"
	CredentialGitHub  = "github"
	CredentialMelious = "melious"
	CredentialMobbin  = "mobbin"

	TenantEnvProd    = "prod"
	TenantEnvStaging = "staging"
)

// ValidTenantEnv reports whether env is an accepted tenant environment value
// ("" defaults to prod; otherwise only "prod" and "staging" are valid).
func ValidTenantEnv(env string) bool {
	return env == "" || env == TenantEnvProd || env == TenantEnvStaging
}

// EffectiveTenantEnv normalizes an optional tenant environment to "staging" or "prod".
func EffectiveTenantEnv(env string) string {
	if env == TenantEnvStaging {
		return TenantEnvStaging
	}
	return TenantEnvProd
}

func ValidJobID(id string) bool { return jobIDPattern.MatchString(id) }

// ValidWorkspaceSize reports whether size matches the current 8 GiB or legacy
// 2 GiB workspace.ext4 disk size.
func ValidWorkspaceSize(size int64) bool {
	return size == WorkspaceBytes || size == LegacyWorkspaceBytes
}

// ValidImageName reports whether name is a safe custom rootfs image filename.
func ValidImageName(name string) bool {
	return imagePattern.MatchString(name) && !strings.Contains(name, "..") && !strings.Contains(name, "/")
}

// ValidCredential reports whether name is a supported runtime credential profile.
func ValidCredential(name string) bool {
	return name == CredentialAgy ||
		name == CredentialForgejo ||
		name == CredentialGitHub ||
		name == CredentialMelious ||
		name == CredentialMobbin
}

// ValidGitFallbackRef reports whether ref is a safe Git branch/ref name for
// cross-worker resume fallback clones without option injection or traversal.
func ValidGitFallbackRef(ref string) bool {
	if ref == "" || ref == "." {
		return false
	}
	if strings.HasPrefix(ref, "-") || strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") || strings.HasSuffix(ref, ".lock") {
		return false
	}
	if strings.Contains(ref, "..") || strings.Contains(ref, "@{") || strings.Contains(ref, "//") {
		return false
	}
	if strings.ContainsAny(ref, `~^:?*[\`) {
		return false
	}
	return !hasSpaceOrControlRune(ref)
}

func hasSpaceOrControlRune(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return true
		}
	}
	return false
}

// ValidGitRemoteURL reports whether raw is an HTTP(S) Git remote URL with a
// non-empty host and no whitespace, control characters, or embedded userinfo.
func ValidGitRemoteURL(raw string) bool {
	if raw == "" {
		return false
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return false
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	if u.User != nil || u.Hostname() == "" {
		return false
	}
	return true
}

// StepJobID constructs a per-step sandbox job ID of the form
// "<workflow-run-id>-<stage>-<cycle>" for multi-step workflows.
func StepJobID(workflowRunID, stage string, cycle int) (string, error) {
	if !uuidPattern.MatchString(workflowRunID) {
		return "", errors.New("workflow run ID must be a lowercase UUID")
	}
	if !stagePattern.MatchString(stage) {
		return "", errors.New("stage must be a lowercase slug")
	}
	if cycle < 1 || cycle > 9999 {
		return "", errors.New("cycle must be between 1 and 9999")
	}
	id := fmt.Sprintf("%s-%s-%d", workflowRunID, stage, cycle)
	if !ValidJobID(id) {
		return "", errors.New("invalid step job ID")
	}
	return id, nil
}

type Request struct {
	Source          string         `json:"source,omitempty"`
	Command         string         `json:"command,omitempty"`
	Bundle          string         `json:"bundle,omitempty"`
	ResumeFrom      string         `json:"resume_from,omitempty"`
	Image           string         `json:"image,omitempty"`
	Model           string         `json:"model,omitempty"`
	Credentials     []string       `json:"credentials,omitempty"`
	TenantEnv       string         `json:"tenant_env,omitempty"`
	StreamBundles   []StreamBundle `json:"stream_bundles,omitempty"`
	EnableCodeGraph bool           `json:"enable_codegraph,omitempty"`
	Fixture         bool           `json:"timeout_fixture,omitempty"`
}

// StepInput is the Hatchet task input schema shared by sandbox-job (Firecracker)
// and ios-sandbox-job (macOS).
type StepInput struct {
	Command    string `json:"command"`
	Bundle     string `json:"bundle,omitempty"`
	ResumeFrom string `json:"resume_from,omitempty"`
	// Image selects an optional custom Firecracker rootfs image (.ext4); ignored by macOS runners.
	Image           string         `json:"image,omitempty"`
	Stage           string         `json:"stage,omitempty"`
	Cycle           int            `json:"cycle,omitempty"`
	Model           string         `json:"model,omitempty"`
	Credentials     []string       `json:"credentials,omitempty"`
	WorkingDir      string         `json:"working_dir,omitempty"`
	CacheKey        string         `json:"cache_key,omitempty"`
	DeveloperDir    string         `json:"developer_dir,omitempty"`
	ParentRunID     string         `json:"parent_run_id,omitempty"`
	IssueID         string         `json:"issue_id,omitempty"`
	Repo            string         `json:"repo,omitempty"`
	Phase           string         `json:"phase,omitempty"`
	GitRemote       string         `json:"git_remote,omitempty"`
	GitBranch       string         `json:"git_branch,omitempty"`
	GitBaseBranch   string         `json:"git_base_branch,omitempty"`
	GitCredential   string         `json:"git_credential,omitempty"`
	StreamBundles   []StreamBundle `json:"stream_bundles,omitempty"`
	EnableCodeGraph bool           `json:"enable_codegraph,omitempty"`
}

// LogReadInput identifies a saved log stream for a completed or running job.
type LogReadInput struct {
	JobID  string `json:"job_id"`
	Name   string `json:"name"`
	Offset int64  `json:"offset,omitempty"`
	Limit  int64  `json:"limit,omitempty"`
}

// LogReadResult returns the captured log content for a job stream.
type LogReadResult struct {
	Content    string `json:"content"`
	NextOffset int64  `json:"next_offset,omitempty"`
	EOF        bool   `json:"eof,omitempty"`
}

func (r Request) Validate() error {
	if !ValidTenantEnv(r.TenantEnv) {
		return fmt.Errorf("tenant_env must be %q or %q", TenantEnvProd, TenantEnvStaging)
	}
	if (r.Source == "") == (r.Command == "") {
		return errors.New("provide exactly one of source or command")
	}
	if r.Source != "" {
		return r.validateSource()
	}
	return r.validateCommand()
}

func (r Request) validateSource() error {
	if r.Bundle != "" || r.ResumeFrom != "" {
		return errors.New("workspace inputs require a command")
	}
	if r.Image != "" {
		return errors.New("image requires a command")
	}
	if r.Model != "" || len(r.Credentials) > 0 {
		return errors.New("model and credentials require a command")
	}
	if r.Fixture && r.Source != FixtureSource {
		return errors.New("timeout fixture requires the built-in source")
	}
	return nil
}

func (r Request) validateCommand() error {
	if r.Fixture {
		return errors.New("timeout fixture requires the built-in source")
	}
	if r.Bundle != "" && !bundlePattern.MatchString(r.Bundle) {
		return errors.New("bundle must be the name of a staged .tar or .tar.gz file")
	}
	if r.ResumeFrom != "" && (r.Bundle != "" || !ValidJobID(r.ResumeFrom)) {
		return errors.New("resume_from must be a job ID and is exclusive with bundle")
	}
	if r.Image != "" && !ValidImageName(r.Image) {
		return errors.New("image must be a valid lowercase .ext4 filename without path traversal")
	}
	if r.Model != "" && !modelPattern.MatchString(r.Model) {
		return errors.New("model must be a valid model identifier")
	}
	if err := ValidateStreamBundles(r.StreamBundles); err != nil {
		return err
	}
	return validateCredentials(r.Credentials)
}

func validateCredentials(creds []string) error {
	seen := make(map[string]struct{}, len(creds))
	for _, cred := range creds {
		if !ValidCredential(cred) {
			return fmt.Errorf("unknown credential %q", cred)
		}
		if _, dup := seen[cred]; dup {
			return fmt.Errorf("duplicate credential %q", cred)
		}
		seen[cred] = struct{}{}
	}
	return nil
}

const FixtureSource = `package main

import (
	"fmt"
	"time"
)

func main() {
	fmt.Println("timeout fixture started")
	time.Sleep(2 * time.Minute)
}
`

// GuestNetConfig overrides default guest eth0 addressing when leasing TAP slot 0..N.
type GuestNetConfig struct {
	CIDR    string `json:"cidr"`    // e.g. "10.200.0.6/30"
	Gateway string `json:"gateway"` // e.g. "10.200.0.5"
}

// Validate checks that CIDR is a usable IPv4 host CIDR (/8 to /30) and Gateway
// is a distinct usable IPv4 address within the same subnet.
func (c GuestNetConfig) Validate() error {
	prefix, err := netip.ParsePrefix(c.CIDR)
	if err != nil || !prefix.Addr().Is4() || prefix.Bits() < 8 || prefix.Bits() > 30 {
		return errors.New("guest_net.cidr must be a valid IPv4 CIDR (/8 to /30)")
	}
	gw, err := netip.ParseAddr(c.Gateway)
	if err != nil || !gw.Is4() {
		return errors.New("guest_net.gateway must be a valid IPv4 address")
	}
	if !prefix.Contains(gw) {
		return errors.New("guest_net.gateway must belong to guest_net.cidr subnet")
	}
	guestIP := prefix.Addr()
	if guestIP == gw {
		return errors.New("guest_net.gateway must differ from guest IP address")
	}
	netAddr := prefix.Masked().Addr()
	bcastAddr := ipv4Broadcast(netAddr, prefix.Bits())
	if guestIP == netAddr || guestIP == bcastAddr {
		return errors.New("guest_net.cidr host IP must not be network or broadcast address")
	}
	if gw == netAddr || gw == bcastAddr {
		return errors.New("guest_net.gateway must not be network or broadcast address")
	}
	return nil
}

func ipv4Broadcast(networkAddr netip.Addr, bits int) netip.Addr {
	raw := networkAddr.As4()
	hostMask := uint32(1)<<uint(32-bits) - 1
	val := binary.BigEndian.Uint32(raw[:]) | hostMask
	var out [4]byte
	binary.BigEndian.PutUint32(out[:], val)
	return netip.AddrFrom4(out)
}

type GuestInput struct {
	Request
	BundleBytes int64             `json:"bundle_bytes,omitempty"`
	Secrets     map[string]string `json:"secrets,omitempty"`
	GuestNet    *GuestNetConfig   `json:"guest_net,omitempty"`
}

// Validate checks both the embedded Request and optional GuestNet override.
func (g GuestInput) Validate() error {
	if err := g.Request.Validate(); err != nil {
		return err
	}
	if g.GuestNet != nil {
		return g.GuestNet.Validate()
	}
	return nil
}

type GuestResult struct {
	Stage        string `json:"stage"`
	ExitStatus   *int   `json:"exit_status"`
	Error        string `json:"error,omitempty"`
	ArchiveBytes int64  `json:"archive_bytes,omitempty"`
	ArchiveError string `json:"archive_error,omitempty"`
}

type Result struct {
	ID                      string     `json:"job_id"`
	State                   string     `json:"state"`
	Stage                   string     `json:"stage"`
	Stdout                  string     `json:"stdout"`
	Stderr                  string     `json:"stderr"`
	StdoutBytes             int64      `json:"stdout_bytes"`
	StderrBytes             int64      `json:"stderr_bytes"`
	ExitStatus              *int       `json:"exit_status"`
	OutputTruncated         bool       `json:"output_truncated"`
	TimedOut                bool       `json:"timed_out"`
	Error                   string     `json:"error,omitempty"`
	ArtifactDir             string     `json:"artifact_dir"`
	Workspace               string     `json:"workspace,omitempty"`
	Archive                 string     `json:"archive,omitempty"`
	ArchiveError            string     `json:"archive_error,omitempty"`
	XcodeVersion            string     `json:"xcode_version,omitempty"`
	WorkerID                string     `json:"worker_id,omitempty"`
	WorkerTier              string     `json:"worker_tier,omitempty"`
	StdoutStreamTopic       string     `json:"stdout_stream_topic,omitempty"`
	StderrStreamTopic       string     `json:"stderr_stream_topic,omitempty"`
	StreamTransferSupported bool       `json:"stream_transfer_supported,omitempty"`
	StreamBundlesApplied    bool       `json:"stream_bundles_applied,omitempty"`
	CreatedAt               time.Time  `json:"created_at"`
	FinishedAt              *time.Time `json:"finished_at,omitempty"`
}

type Progress struct {
	Sequence  uint64
	Stdout    uint64
	Stderr    uint64
	Truncated bool
}

func ReadProgress(r io.ReaderAt) (Progress, error) {
	var sector [512]byte
	if _, err := r.ReadAt(sector[:], ProgressOffset); err != nil {
		return Progress{}, err
	}
	p := Progress{
		Sequence:  binary.LittleEndian.Uint64(sector[0:8]),
		Stdout:    binary.LittleEndian.Uint64(sector[8:16]),
		Stderr:    binary.LittleEndian.Uint64(sector[16:24]),
		Truncated: sector[24] == 1,
	}
	if p.Stdout > MaxLogBytes || p.Stderr > MaxLogBytes {
		return Progress{}, errors.New("guest log counters exceed capacity")
	}
	return p, nil
}

func WriteProgress(w io.WriterAt, p Progress) error {
	var sector [512]byte
	binary.LittleEndian.PutUint64(sector[0:8], p.Sequence)
	binary.LittleEndian.PutUint64(sector[8:16], p.Stdout)
	binary.LittleEndian.PutUint64(sector[16:24], p.Stderr)
	if p.Truncated {
		sector[24] = 1
	}
	_, err := w.WriteAt(sector[:], ProgressOffset)
	return err
}

var ErrNoFrame = errors.New("block device has no committed frame")

// ReadFrame reads a length-prefixed payload from a raw block device or its backing file.
func ReadFrame(r io.ReaderAt, limit int) ([]byte, error) {
	var header [4]byte
	if _, err := r.ReadAt(header[:], 0); err != nil {
		return nil, err
	}
	size := binary.LittleEndian.Uint32(header[:])
	if size == 0 {
		return nil, ErrNoFrame
	}
	if limit < 0 || int64(size) > int64(limit) {
		return nil, fmt.Errorf("frame too large: %d bytes", size)
	}
	payload := make([]byte, size)
	_, err := r.ReadAt(payload, int64(len(header)))
	return payload, err
}

// WriteFrame publishes the header only after the payload has been flushed.
func WriteFrame(w interface {
	io.WriterAt
	Sync() error
}, payload []byte) error {
	if len(payload) > math.MaxUint32 {
		return fmt.Errorf("frame too large: %d bytes", len(payload))
	}
	var header [4]byte
	if _, err := w.WriteAt(payload, int64(len(header))); err != nil {
		return err
	}
	if err := w.Sync(); err != nil {
		return err
	}
	binary.LittleEndian.PutUint32(header[:], uint32(len(payload))) //nolint:gosec // length verified <= math.MaxUint32 above
	if _, err := w.WriteAt(header[:], 0); err != nil {
		return err
	}
	return w.Sync()
}

type openCodeConfig struct {
	Update      bool                        `json:"update"`
	Share       string                      `json:"share"`
	Automations bool                        `json:"automations"`
	WebSearch   openCodeWebSearch           `json:"websearch"`
	MCP         *openCodeMCPConfig          `json:"mcp,omitempty"`
	Providers   map[string]openCodeProvider `json:"providers"`
	Agents      map[string]openCodeAgent    `json:"agents"`
}

type openCodeMCPConfig struct {
	Servers map[string]openCodeMCPServer `json:"servers"`
}

type openCodeMCPServer struct {
	Type     string   `json:"type"`
	Command  []string `json:"command"`
	Disabled bool     `json:"disabled"`
	CodeMode bool     `json:"codemode"`
}

// OpenCodeConfigOptions controls optional MCP integrations in generated OpenCode configs.
type OpenCodeConfigOptions struct {
	EnableCodeGraph  bool
	CodeGraphCommand string
}

type openCodeWebSearch struct {
	Provider string `json:"provider"`
}

type openCodeProvider struct {
	Package  string                   `json:"package"`
	Name     string                   `json:"name"`
	Env      []string                 `json:"env"`
	Settings openCodeProviderSettings `json:"settings"`
	Models   map[string]openCodeModel `json:"models"`
}

type openCodeProviderSettings struct {
	BaseURL string `json:"baseURL"`
	APIKey  string `json:"apiKey"`
}

type openCodeModel struct {
	Name         string               `json:"name"`
	Capabilities openCodeCapabilities `json:"capabilities"`
}

type openCodeCapabilities struct {
	Tools  bool     `json:"tools"`
	Input  []string `json:"input"`
	Output []string `json:"output"`
}

type openCodeAgent struct {
	Mode        string               `json:"mode"`
	Description string               `json:"description"`
	Permissions []openCodePermission `json:"permissions"`
}

type openCodePermission struct {
	Action   string `json:"action"`
	Resource string `json:"resource"`
	Effect   string `json:"effect"`
}

// OpenCodeMeliousConfigJSON returns the ephemeral OpenCode v2.4.2 JSON
// configuration for the Melious provider and read-only reviewer agent.
// API keys are referenced via {env:MELIOUS_API_KEY} so raw secrets never touch disk.
func OpenCodeMeliousConfigJSON() ([]byte, error) {
	return OpenCodeMeliousConfigJSONWithOptions(OpenCodeConfigOptions{})
}

// OpenCodeMeliousConfigJSONWithOptions returns the ephemeral OpenCode v2 JSON
// configuration with optional MCP servers such as CodeGraph enabled.
func OpenCodeMeliousConfigJSONWithOptions(opts OpenCodeConfigOptions) ([]byte, error) {
	var mcpCfg *openCodeMCPConfig
	if opts.EnableCodeGraph {
		cgBin := strings.TrimSpace(opts.CodeGraphCommand)
		if cgBin == "" {
			cgBin = "codegraph"
		}
		mcpCfg = &openCodeMCPConfig{
			Servers: map[string]openCodeMCPServer{
				"codegraph": {
					Type:     "local",
					Command:  []string{cgBin, "serve", "--mcp", "--no-telemetry"},
					Disabled: false,
					CodeMode: false,
				},
			},
		}
	}
	cfg := openCodeConfig{
		Update:      false,
		Share:       "disabled",
		Automations: false,
		WebSearch: openCodeWebSearch{
			Provider: "exa",
		},
		MCP: mcpCfg,
		Providers: map[string]openCodeProvider{
			"melious": {
				Package: "@ai-sdk/openai-compatible",
				Name:    "Melious",
				Env:     []string{"MELIOUS_API_KEY"},
				Settings: openCodeProviderSettings{ //nolint:gosec // OpenCode runtime env-var placeholder, not a hardcoded secret
					BaseURL: "https://api.melious.ai/v1",
					APIKey:  "{env:MELIOUS_API_KEY}",
				},
				Models: map[string]openCodeModel{
					"glm-5.3": {
						Name:         "GLM 5.3",
						Capabilities: openCodeCapabilities{Tools: true, Input: []string{"text"}, Output: []string{"text"}},
					},
					"glm-5.3-flash": {
						Name:         "GLM 5.3 Flash",
						Capabilities: openCodeCapabilities{Tools: true, Input: []string{"text", "image"}, Output: []string{"text"}},
					},
					"kimi-k2.7-code": {
						Name:         "Kimi K2.7 Code",
						Capabilities: openCodeCapabilities{Tools: true, Input: []string{"text", "image"}, Output: []string{"text"}},
					},
					"kimi-k2.6": {
						Name:         "Kimi K2.6",
						Capabilities: openCodeCapabilities{Tools: true, Input: []string{"text", "image"}, Output: []string{"text"}},
					},
				},
			},
		},
		Agents: map[string]openCodeAgent{
			"reviewer": {
				Mode:        "primary",
				Description: "Read-only Hatchery reviewer",
				Permissions: reviewerPermissions(),
			},
		},
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

func reviewerPermissions() []openCodePermission {
	return []openCodePermission{
		{Action: "*", Resource: "*", Effect: "allow"},
		{Action: "edit", Resource: "*", Effect: "deny"},
		{Action: "write", Resource: "*", Effect: "deny"},
		{Action: "patch", Resource: "*", Effect: "deny"},
		{Action: "multiedit", Resource: "*", Effect: "deny"},
		{Action: "todowrite", Resource: "*", Effect: "deny"},
		{Action: "question", Resource: "*", Effect: "deny"},
		{Action: "browser", Resource: "*", Effect: "deny"},
		{Action: "shell", Resource: "git commit*", Effect: "deny"},
		{Action: "shell", Resource: "git push*", Effect: "deny"},
		{Action: "shell", Resource: "git reset*", Effect: "deny"},
		{Action: "shell", Resource: "git checkout*", Effect: "deny"},
		{Action: "shell", Resource: "git clean*", Effect: "deny"},
		{Action: "shell", Resource: "git apply*", Effect: "deny"},
		{Action: "shell", Resource: "git am*", Effect: "deny"},
		{Action: "shell", Resource: "rm *", Effect: "deny"},
		{Action: "shell", Resource: "mv *", Effect: "deny"},
		{Action: "shell", Resource: "cp *", Effect: "deny"},
		{Action: "shell", Resource: "sed -i*", Effect: "deny"},
		{Action: "shell", Resource: "tee *", Effect: "deny"},
	}
}
