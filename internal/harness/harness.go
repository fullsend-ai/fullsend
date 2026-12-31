package harness

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/skill"
	"github.com/fullsend-ai/fullsend/internal/urlutil"
)

var (
	validAgentName    = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	validPluginName   = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	validProviderName = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	// validRoleName mirrors mintcore.RolePattern — duplicated to avoid coupling harness→mintcore.
	validRoleName = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)
	validSlugName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*$`)
	envVarRef     = regexp.MustCompile(`\$\{([^}]+)\}`)
)

// validEffortLevels are the reasoning effort levels accepted by the claude
// CLI's --effort flag. The canonical list lives in config.ValidEffortLevels
// so harness effort:, per-run --effort/FULLSEND_EFFORT and agents: entry
// effort all validate identically.
var validEffortLevels = config.ValidEffortLevels()

// validEffortLevel reports whether level is a recognized reasoning effort level
// for the claude CLI's --effort flag.
func validEffortLevel(level string) bool {
	return config.ValidEffort(level)
}

// ValidPluginBasename reports whether name matches the allowed plugin name pattern.
func ValidPluginBasename(name string) bool {
	return validPluginName.MatchString(name)
}

// ValidAgentBasename reports whether name is a safe agent name — the same
// check Validate applies to the agent: basename (minus .md). Exported so a
// caller that constructs a harness, rather than loading one, can reject an
// unsafe name before writing it anywhere: the name reaches shell
// interpolation, so this is a security check, not a style check.
func ValidAgentBasename(name string) bool {
	return validAgentName.MatchString(name)
}

// ValidSlug reports whether slug matches the allowed harness slug pattern.
func ValidSlug(slug string) bool {
	return validSlugName.MatchString(slug)
}

// ChmodPluginDir makes all files under dir executable (0755). It resolves
// symlinks first so it operates on the real directory tree. Plugins may
// contain scripts or MCP server binaries that need the execute bit.
func ChmodPluginDir(dir string) error {
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	return filepath.Walk(resolved, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		return os.Chmod(path, 0o755)
	})
}

// HostFile describes a file on the host that must be copied into the sandbox
// during bootstrap. Src may contain ${VAR} references that are expanded from
// the host environment at bootstrap time. Use this for any file that must
// exist inside the sandbox (e.g. GCP service account JSON, CA certificates).
//
// When Expand is true, the file content is read and ${VAR} references in the
// content are expanded from the host environment before copying to the sandbox.
// Use this for env files that contain variable references which must be resolved
// on the host (because the sandbox does not have those variables set).
//
// AllowDurable opts the entry into mounting a credential the run cannot
// revoke (a service_account key, an authorized_user file, an
// impersonated_service_account file whose source is not an
// external_account, or a PEM private key). Without it, fullsend run fails
// before the sandbox is created when Src holds one.
type HostFile struct {
	Src          string `yaml:"src"`                     // host path (may use ${VAR} expansion)
	Dest         string `yaml:"dest"`                    // destination path inside the sandbox
	Expand       bool   `yaml:"expand,omitempty"`        // expand ${VAR} in file content before copying
	Optional     bool   `yaml:"optional,omitempty"`      // skip if src path is missing or expands to empty
	AllowDurable bool   `yaml:"allow_durable,omitempty"` // allow a durable credential the run cannot revoke
}

// ProviderDef is a declarative definition of an OpenShell provider. Files in
// the experiment's providers/ directory are loaded as ProviderDefs and
// reconciled against the gateway before sandbox creation.
type ProviderDef struct {
	Name        string            `yaml:"name"`
	Type        string            `yaml:"type"`
	Credentials map[string]string `yaml:"credentials"`      // KEY: VALUE or KEY: ${HOST_VAR}
	Config      map[string]string `yaml:"config,omitempty"` // e.g. OPENAI_BASE_URL
}

// ParseProviderDef parses and validates one provider definition document.
func ParseProviderDef(data []byte) (ProviderDef, error) {
	var def ProviderDef
	if err := yaml.Unmarshal(data, &def); err != nil {
		return ProviderDef{}, fmt.Errorf("parsing provider definition: %w", err)
	}
	if def.Name == "" {
		return ProviderDef{}, fmt.Errorf("name is required")
	}
	if !validProviderName.MatchString(def.Name) {
		return ProviderDef{}, fmt.Errorf("name %q contains invalid characters (allowed: a-z, A-Z, 0-9, _, -)", def.Name)
	}
	if def.Type == "" {
		return ProviderDef{}, fmt.Errorf("type is required")
	}
	if !validProviderName.MatchString(def.Type) {
		return ProviderDef{}, fmt.Errorf("type %q contains invalid characters (allowed: a-z, A-Z, 0-9, _, -)", def.Type)
	}
	return def, nil
}

// LoadProviderDefs reads YAML files from a providers/ directory and returns
// the parsed definitions. Returns nil (no error) if the directory does not exist.
// When only is non-nil, only files whose stem (filename without extension)
// matches a key in the set are loaded.
func LoadProviderDefs(dir string, only ...map[string]struct{}) ([]ProviderDef, error) {
	var filter map[string]struct{}
	if len(only) > 0 {
		filter = only[0]
	}
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading providers dir: %w", err)
	}

	var defs []ProviderDef
	for _, e := range entries {
		if e.IsDir() || (!strings.HasSuffix(e.Name(), ".yaml") && !strings.HasSuffix(e.Name(), ".yml")) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("reading provider file %s: %w", e.Name(), err)
		}
		def, err := ParseProviderDef(data)
		if err != nil {
			return nil, fmt.Errorf("provider file %s: %w", e.Name(), err)
		}
		if filter != nil {
			if _, ok := filter[def.Name]; !ok {
				continue
			}
		}
		defs = append(defs, def)
	}
	return defs, nil
}

// SecurityConfig configures security scanning for the agent run.
// Secure by default: omitting this block enables all scanners with fail_mode: closed.
type SecurityConfig struct {
	Enabled      *bool             `yaml:"enabled,omitempty"`   // nil = true (secure by default)
	FailMode     string            `yaml:"fail_mode,omitempty"` // "closed" or "open". Default: "closed"
	HostScanners *HostScanners     `yaml:"host_scanners,omitempty"`
	SandboxHooks *SandboxHooks     `yaml:"sandbox_hooks,omitempty"`
	Escalation   *EscalationConfig `yaml:"escalation,omitempty"`
	Trace        *TraceConfig      `yaml:"trace,omitempty"`
}

// HostScanners configures which scanners run on the host before sandbox creation
// (Path A: GHA workflow pre-step) or inside the sandbox before the agent starts
// (Path B: fullsend scan context).
type HostScanners struct {
	UnicodeNormalizer *bool           `yaml:"unicode_normalizer,omitempty"` // default: true
	ContextInjection  *bool           `yaml:"context_injection,omitempty"`  // default: true
	SSRFValidator     *bool           `yaml:"ssrf_validator,omitempty"`     // default: true
	SecretRedactor    *bool           `yaml:"secret_redactor,omitempty"`    // default: true
	LLMGuard          *LLMGuardConfig `yaml:"llm_guard,omitempty"`
}

// LLMGuardConfig configures the ML-based prompt injection scanner. As of
// #6522 the scanner ships enabled only in the runner image; the release
// binaries are built CGO_ENABLED=0 with no -tags ORT, so it is compiled out
// of those. Neither Path A (scanRepoContextFiles) nor Path B (fullsend scan
// context) ever called it; the sole call site is `fullsend scan input`.
//
// These fields are validated but never read: the scanner is constructed with
// zero values and hardcodes 0.92/sentence, and the call is gated on
// MLScanAvailable() rather than on Enabled. See #6506.
type LLMGuardConfig struct {
	Enabled   *bool   `yaml:"enabled,omitempty"`    // default: true
	Threshold float64 `yaml:"threshold,omitempty"`  // default: 0.92
	MatchType string  `yaml:"match_type,omitempty"` // "sentence" or "full". Default: "sentence"
}

// SandboxHooks configures Claude Code PreToolUse/PostToolUse hooks
// that run inside the sandbox during agent execution.
type SandboxHooks struct {
	Tirith                  *TirithConfig        `yaml:"tirith,omitempty"`
	SSRFPreTool             *bool                `yaml:"ssrf_pretool,omitempty"`              // default: true
	SSRFEgressAllowlist     string               `yaml:"ssrf_egress_allowlist,omitempty"`     // comma-separated host:port entries
	SecretRedactPostTool    *bool                `yaml:"secret_redact_posttool,omitempty"`    // default: true
	UnicodePostTool         *bool                `yaml:"unicode_posttool,omitempty"`          // default: true
	ContextSuppressPostTool *bool                `yaml:"context_suppress_posttool,omitempty"` // default: true
	CanaryPreTool           *bool                `yaml:"canary_pretool,omitempty"`            // default: true
	CanaryPostTool          *bool                `yaml:"canary_posttool,omitempty"`           // default: true
	ToolAllowlistPreTool    *ToolAllowlistConfig `yaml:"tool_allowlist_pretool,omitempty"`
}

// ToolAllowlistConfig configures the tool call allowlist PreToolUse hook.
// Disabled by default — requires FULLSEND_TOOL_ALLOWLIST env var to define
// the allowed tool set per agent role.
type ToolAllowlistConfig struct {
	Enabled *bool `yaml:"enabled,omitempty"` // default: false (opt-in)
}

// TirithConfig configures the Tirith Rust CLI scanner for terminal security.
type TirithConfig struct {
	Enabled *bool  `yaml:"enabled,omitempty"` // default: true
	FailOn  string `yaml:"fail_on,omitempty"` // "critical", "high", "medium". Default: "high"
}

// EscalationConfig controls what happens when critical findings are detected.
type EscalationConfig struct {
	OnCritical  string `yaml:"on_critical,omitempty"`  // "halt" or "review". Default: "halt"
	ReviewLabel string `yaml:"review_label,omitempty"` // Default: "requires-manual-review"
}

// TraceConfig controls trace ID generation for security finding correlation.
type TraceConfig struct {
	Enabled *bool `yaml:"enabled,omitempty"` // default: true
}

// RepoReadonly reports whether the checked-out repository is made read-only
// in the sandbox (default: false).
func (h *Harness) RepoReadonly() bool {
	return BoolDefault(h.ReadonlyRepo, false)
}

// BoolDefault returns the value of a *bool, or the default if nil.
func BoolDefault(b *bool, def bool) bool {
	if b == nil {
		return def
	}
	return *b
}

// SecurityEnabled returns true if security scanning is enabled (default: true).
func (h *Harness) SecurityEnabled() bool {
	if h.Security == nil {
		return true
	}
	return BoolDefault(h.Security.Enabled, true)
}

// FailModeClosed returns true if the security fail mode is "closed" (default).
func (h *Harness) FailModeClosed() bool {
	if h.Security == nil || h.Security.FailMode == "" || h.Security.FailMode == "closed" {
		return true
	}
	return false
}

// APIServer describes a host-side REST proxy server.
type APIServer struct {
	Name   string            `yaml:"name"`
	Script string            `yaml:"script"`
	Port   int               `yaml:"port"`
	Env    map[string]string `yaml:"env,omitempty"`
}

// ValidationLoop configures a deterministic validation step after the agent exits.
type ValidationLoop struct {
	Script         string `yaml:"script"`
	Schema         string `yaml:"schema,omitempty"`
	MaxIterations  int    `yaml:"max_iterations"`
	FeedbackMode   string `yaml:"feedback_mode,omitempty"`
	PreflightCheck string `yaml:"preflight_check,omitempty"` // shell command to validate host deps before sandbox creation
}

// mergeValidationLoop merges base ValidationLoop fields into child.
// Child non-zero values win; base fills gaps. If only one is non-nil,
// returns it as-is (not a copy). If both are non-nil, returns a new
// struct so neither input is mutated.
func mergeValidationLoop(base, child *ValidationLoop) *ValidationLoop {
	if child == nil {
		return base
	}
	if base == nil {
		return child
	}
	merged := *child
	if merged.Script == "" {
		merged.Script = base.Script
	}
	if merged.Schema == "" {
		merged.Schema = base.Schema
	}
	if merged.MaxIterations == 0 {
		merged.MaxIterations = base.MaxIterations
	}
	if merged.FeedbackMode == "" {
		merged.FeedbackMode = base.FeedbackMode
	}
	if merged.PreflightCheck == "" {
		merged.PreflightCheck = base.PreflightCheck
	}
	return &merged
}

// EnvConfig holds environment variable maps for runner and sandbox targets.
// Replaces runner_env (ADR 0055). Values support ${VAR} expansion from the
// host environment.
type EnvConfig struct {
	Runner  map[string]string `yaml:"runner,omitempty"`
	Sandbox map[string]string `yaml:"sandbox,omitempty"`
}

type OpenShellConfig struct {
	Profiles []string `yaml:"profiles,omitempty"`
}

func (h *Harness) OpenShellProfiles() []string {
	if h.OpenShell == nil {
		return nil
	}
	return h.OpenShell.Profiles
}

// mergeEnvFrom merges src into dst. When srcWins is true, src keys overwrite
// dst keys on collision (used for forge resolution). When srcWins is false,
// dst keys are preserved on collision (used for base composition where child
// keys win).
func (dst *EnvConfig) mergeEnvFrom(src *EnvConfig, srcWins bool) {
	if src == nil {
		return
	}
	if src.Runner != nil {
		if dst.Runner == nil {
			dst.Runner = make(map[string]string, len(src.Runner))
		}
		for k, v := range src.Runner {
			if srcWins {
				dst.Runner[k] = v
			} else if _, exists := dst.Runner[k]; !exists {
				dst.Runner[k] = v
			}
		}
	}
	if src.Sandbox != nil {
		if dst.Sandbox == nil {
			dst.Sandbox = make(map[string]string, len(src.Sandbox))
		}
		for k, v := range src.Sandbox {
			if srcWins {
				dst.Sandbox[k] = v
			} else if _, exists := dst.Sandbox[k]; !exists {
				dst.Sandbox[k] = v
			}
		}
	}
}

// Harness is the per-agent configuration that the runner reads to provision
// a sandbox and launch one agent. It follows the ADR-0017 schema.
type Harness struct {
	Agent       string `yaml:"agent"`
	Doc         string `yaml:"doc,omitempty"`
	Description string `yaml:"description,omitempty"`
	Role        string `yaml:"role,omitempty"`
	Slug        string `yaml:"slug,omitempty"`
	// SchemaVersion is the declared harness schema_version (ADR 0127 Decision 1):
	// top-level only and forge-agnostic, absent = version 1. It is not a
	// ForgeConfig field, so it cannot be set under forge: or overlays: — a
	// schema_version key there is ignored like any unknown key. The named
	// schemaVersionValue type rejects non-integer values during parsing; read
	// the effective version through EffectiveSchemaVersion.
	SchemaVersion *schemaVersionValue `yaml:"schema_version,omitempty"`
	Base          string              `yaml:"base,omitempty"`
	Image         string              `yaml:"image,omitempty"`
	Policy        string              `yaml:"policy,omitempty"`
	Skills        []SkillEntry        `yaml:"skills,omitempty"`
	Plugins       []PluginSpec        `yaml:"plugins,omitempty"` // runtime-scoped plugin directories (ADR 0094)
	Providers     []string            `yaml:"providers,omitempty"`
	OpenShell     *OpenShellConfig    `yaml:"openshell,omitempty"`
	HostFiles     []HostFile          `yaml:"host_files,omitempty"`
	APIServers    []APIServer         `yaml:"api_servers,omitempty"`
	Model         string              `yaml:"model,omitempty"`
	Effort        string              `yaml:"effort,omitempty"`
	PreScript     string              `yaml:"pre_script,omitempty"`
	PostScript    string              `yaml:"post_script,omitempty"`
	// PreflightCheck is an optional string holding a literal host command
	// (semantic type: inline command, ADR 0127/0128). It is the single eager
	// host-dependency gate for pre_script, post_script, and validation_loop
	// (ADR 0129). Default absent: no gate, status-quo behavior. No working
	// directory is set; the value is never resource-resolved and is passed
	// verbatim to `sh -c`, unlike pre_script (which may be a fetched path).
	PreflightCheck         string                  `yaml:"preflight_check,omitempty"`
	PrivilegeLevels        map[string]string       `yaml:"privilege_levels,omitempty"` // run-stage → mint privilege level (ADR 0073)
	AgentInput             string                  `yaml:"agent_input,omitempty"`
	ValidationLoop         *ValidationLoop         `yaml:"validation_loop,omitempty"`
	RunnerEnv              map[string]string       `yaml:"runner_env,omitempty"`
	Env                    *EnvConfig              `yaml:"env,omitempty"`
	TimeoutMinutes         int                     `yaml:"timeout_minutes,omitempty"`
	ReadonlyRepo           *bool                   `yaml:"readonly_repo,omitempty"` // nil = unset: inherited from base, else false
	SandboxTimeoutSeconds  int                     `yaml:"sandbox_timeout_seconds,omitempty"`
	Security               *SecurityConfig         `yaml:"security,omitempty"`
	AllowedRemoteResources []string                `yaml:"allowed_remote_resources,omitempty"`
	AllowRuntimeFetch      bool                    `yaml:"allow_runtime_fetch,omitempty"` // opt-in to runtime skill fetching (default: false)
	MaxRuntimeFetches      *int                    `yaml:"max_runtime_fetches,omitempty"` // per-run fetch cap; nil = default (10), valid range 1-1000
	Forge                  map[string]*ForgeConfig `yaml:"forge,omitempty"`
	Overlays               []OverlayEntry          `yaml:"overlays,omitempty"` // CEL-guarded conditional config (ADR 0088)
	Trigger                string                  `yaml:"trigger,omitempty"`  // optional CEL boolean over normevent (ADR 0061)
	// EntityKinds declares the harness's entity slots and their normalized
	// kinds (entity-source configuration v1). Nil means the harness has no
	// declaration and stays event-only; an empty map is an explicit
	// declaration of the default source and target slots. It holds only the
	// declared slots, composed by slot name across layers; read the
	// effective kinds, with defaults applied, through EffectiveEntityKinds.
	// Top level only, not a ForgeConfig field.
	EntityKinds map[string]string `yaml:"entity_kinds,omitempty"`
	// EntityFilters maps entity slot names to provider kinds (github,
	// gitlab, jira) and the native query that narrows that slot's sources
	// of the provider. It composes by slot and provider; an explicit empty
	// query is kept, since it clears an inherited restriction. Filters are
	// never copied from one slot to another. Top level only, not a
	// ForgeConfig field.
	EntityFilters map[string]map[string]string `yaml:"entity_filters,omitempty"`
	// InputSource records who wrote the text the agent reads (#9509):
	// InputSourceExternal (someone outside the repository's maintainers) or
	// InputSourceMaintainer. Empty leaves the choice to fullsend run, which
	// reads FULLSEND_INPUT_SOURCE and otherwise uses maintainer. Top level
	// only; a child that does not set it inherits external from its base (a
	// base maintainer is not inherited).
	InputSource string `yaml:"input_source,omitempty"`
	// AllowForgeWrite lets a run whose input source is external attach a
	// forge provider that can write (type fullsend-github, fullsend-gitlab-rw
	// or fullsend-gitlab-forge), or a provider with no definition. Without it
	// such a run fails before the sandbox is created. Top level only, and not inherited from a base, like
	// allow_runtime_fetch.
	AllowForgeWrite bool `yaml:"allow_forge_write,omitempty"`

	// AllowCIVariableCredential downgrades the GitLab CI/CD-variable
	// provider credential warning to an info line. Top level only and not
	// inherited from a base, so a base cannot silence it for its children.
	AllowCIVariableCredential bool `yaml:"allow_ci_variable_credential,omitempty"`

	// Runtime-only fields (not serialized to YAML)
	hadForgeBeforeResolve bool `yaml:"-"` // true if Forge was non-nil before ResolveForge; used by Lint()

	// issueURLDiags holds the GITHUB_ISSUE_URL diagnostics captured from the
	// raw harness before ResolveForge/ResolveOverlays (or base flattening)
	// consumed its forge and overlay blocks, so Lint() can report every
	// section at its declared position (#8742). Only meaningful when
	// issueURLDiagsCaptured is true.
	issueURLDiags         []Diagnostic `yaml:"-"`
	issueURLDiagsCaptured bool         `yaml:"-"`

	// fieldTypeDiags holds the path-unshaped-value diagnostics (ADR 0127
	// Decision 3, #8723) captured from the raw harness before
	// ResolveForge/ResolveOverlays (or base flattening) consumed its forge
	// and overlay blocks, so Lint() can report every section at its
	// declared position. Only meaningful when fieldTypeDiagsCaptured is
	// true.
	fieldTypeDiags         []Diagnostic `yaml:"-"`
	fieldTypeDiagsCaptured bool         `yaml:"-"`

	// declaredEnv holds the env names any layer declares, checked against
	// an agents: entry's harness: block (ADR 0162).
	declaredEnv declaredEnvNames `yaml:"-"`
	// blockDroppedFetch names the runtime fetch fields a layer below the
	// last harness: block set and that block did not; Lint() warns about it.
	blockDroppedFetch []string `yaml:"-"`
	// blockDroppedCIVariableCredential is true when a layer below the last
	// harness: block set allow_ci_variable_credential and that block did
	// not; Lint() warns about it.
	blockDroppedCIVariableCredential bool `yaml:"-"`
	// blockTriggerIgnored names the built-in agent whose harness: block set
	// a trigger that composition dropped; Lint() warns about it.
	blockTriggerIgnored string `yaml:"-"`
	// unresolvedForge holds the forge: sections of the harness under a
	// harness: block while the block is composed with no forge selected;
	// restoreUnresolvedForge puts them back.
	unresolvedForge    map[string]*ForgeConfig `yaml:"-"`
	baseForgePlatforms map[string]bool         `yaml:"-"` // forge keys the base chain declared before composition consumed them; see BaseForgePlatforms
}

// Input source values for the input_source field and FULLSEND_INPUT_SOURCE
// (#9509).
const (
	// InputSourceExternal means the text the agent reads was written by
	// someone outside the repository's maintainers.
	InputSourceExternal = "external"
	// InputSourceMaintainer means a maintainer wrote it. It is the default.
	InputSourceMaintainer = "maintainer"
)

// ValidInputSource reports whether s is an accepted input_source value.
func ValidInputSource(s string) bool {
	return s == InputSourceExternal || s == InputSourceMaintainer
}

// BaseForgePlatforms returns the sorted forge platform keys declared by any
// layer of the harness's base chain. LoadWithBase consumes each base layer's
// forge block while composing, so after composition this is the only record
// of which platforms the base chain configures. The child's own forge keys
// are not included. It returns nil when no base layer declares a forge block.
func (h *Harness) BaseForgePlatforms() []string {
	if len(h.baseForgePlatforms) == 0 {
		return nil
	}
	platforms := make([]string, 0, len(h.baseForgePlatforms))
	for key := range h.baseForgePlatforms {
		platforms = append(platforms, key)
	}
	sort.Strings(platforms)
	return platforms
}

// Load reads a harness YAML file from path, unmarshals it, and validates it.
// Parsing is funneled through parseRaw so schema_version rejection applies
// here identically to every other parse-level entry point (ADR 0127
// Decision 1).
func Load(path string) (*Harness, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading harness file: %w", err)
	}

	h, err := parseRaw(data)
	if err != nil {
		return nil, err
	}

	if err := h.Validate(); err != nil {
		return nil, fmt.Errorf("invalid harness: %w", err)
	}

	return h, nil
}

// LoadOpts configures forge-aware and overlay-aware harness loading.
type LoadOpts struct {
	ForgePlatform string
	Event         map[string]any // event data for CEL overlay resolution (ADR 0088)
	Config        map[string]any // per-repo config for CEL overlay resolution (ADR 0088)
}

// LoadWithOpts reads a harness YAML file and applies forge resolution before
// validation. The pipeline is: Unmarshal → validateForge → ResolveForge →
// Validate. validateForge runs first to reject malformed forge maps before
// ResolveForge consumes (nils out) the map. When ForgePlatform is empty,
// ResolveForge is a no-op but validateForge still runs.
func LoadWithOpts(path string, opts LoadOpts) (*Harness, error) {
	h, err := LoadRaw(path)
	if err != nil {
		return nil, err
	}

	if err := h.validateForge(); err != nil {
		return nil, fmt.Errorf("invalid harness: %w", err)
	}

	if err := h.validateOverlays(); err != nil {
		return nil, fmt.Errorf("invalid harness: %w", err)
	}

	// Capture whether forge was present before ResolveForge nils it out,
	// so Lint() can emit the deprecation warning even when the forge
	// platform is set (which is always the case in CI).
	h.hadForgeBeforeResolve = h.Forge != nil

	if err := h.ResolveForge(opts.ForgePlatform); err != nil {
		return nil, fmt.Errorf("resolving forge config: %w", err)
	}

	if err := h.ResolveOverlays(opts.Event, opts.ForgePlatform, opts.Config); err != nil {
		return nil, fmt.Errorf("resolving overlays: %w", err)
	}

	if err := h.Validate(); err != nil {
		return nil, fmt.Errorf("invalid harness: %w", err)
	}

	return h, nil
}

// parseRaw unmarshals raw YAML bytes into a Harness without validation or
// forge resolution, rejecting an invalid schema_version under the standard
// parse wrap (ADR 0127 Decision 1) so every parse-level entry point shares
// one version check. Use this when you already have the bytes (e.g. from a
// forge API call); use LoadRaw for filesystem-based loading.
func parseRaw(data []byte) (*Harness, error) {
	var h Harness
	if err := yaml.Unmarshal(data, &h); err != nil {
		return nil, fmt.Errorf("parsing harness YAML: %w", err)
	}
	if err := validateSchemaVersion(h.SchemaVersion); err != nil {
		return nil, fmt.Errorf("parsing harness YAML: %w", err)
	}
	return &h, nil
}

// LoadRaw reads and unmarshals a harness YAML file without calling Validate
// or ResolveForge. Used by base composition to load base harnesses without
// consuming their forge maps before merging, and by the lock command to
// discover forge keys without resolving them.
func LoadRaw(path string) (*Harness, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading harness file: %w", err)
	}
	return parseRaw(data)
}

// Validate checks that required fields are present.
func (h *Harness) Validate() error {
	return h.validate(true)
}

// validate checks h's field values. With whole it also checks what only a
// composed harness can be held to: the required fields, consistent runtime
// fetch fields and the trigger. Without it h is one layer, such as an
// agents: entry's harness: block (ADR 0162), and only the values no
// composition can make valid fail.
func (h *Harness) validate(whole bool) error {
	// Base field must be consumed by LoadWithBase before validation.
	// If it's still set, the harness was loaded via Load/LoadWithOpts which
	// don't process base composition — a silent misconfiguration.
	if h.Base != "" {
		return fmt.Errorf("base field is set but harness was not loaded with LoadWithBase; use LoadWithBase to enable base composition")
	}
	if whole && h.Agent == "" {
		return fmt.Errorf("agent field is required")
	}
	// Agent name (filename without .md) must be safe for shell interpolation.
	// Skip name validation when agent is a URL — the resolver will replace it
	// with a local cache path before it reaches the shell.
	if h.Agent != "" && !IsURL(h.Agent) {
		agentBase := strings.TrimSuffix(filepath.Base(h.Agent), ".md")
		if !validAgentName.MatchString(agentBase) {
			return fmt.Errorf("agent name %q contains invalid characters (allowed: a-z, A-Z, 0-9, _, -)", agentBase)
		}
	}
	if h.Model != "" && !config.ValidModelRef(h.Model) {
		return fmt.Errorf("model %q contains invalid characters (allowed: segments of a-z, A-Z, 0-9, _, -, ., @ joined by /)", h.Model)
	}
	if h.InputSource != "" && !ValidInputSource(h.InputSource) {
		return fmt.Errorf("input_source %q is not valid (allowed: %s, %s)", h.InputSource, InputSourceExternal, InputSourceMaintainer)
	}
	if h.Effort != "" && !validEffortLevel(h.Effort) {
		return fmt.Errorf("effort %q is not valid (allowed: %s)", h.Effort, strings.Join(validEffortLevels, ", "))
	}
	if whole && h.Role == "" {
		return fmt.Errorf("role field is required")
	}
	if h.Role != "" && !validRoleName.MatchString(h.Role) {
		return fmt.Errorf("role %q contains invalid characters (allowed: a-z, 0-9, _, -; must start with a lowercase letter)", h.Role)
	}
	if strings.Contains(h.Role, "--") {
		return fmt.Errorf("role %q must not contain double hyphens", h.Role)
	}
	if err := h.validatePrivilegeLevels(); err != nil {
		return err
	}
	if h.Slug != "" && !validSlugName.MatchString(h.Slug) {
		return fmt.Errorf("slug %q contains invalid characters (allowed: a-z, A-Z, 0-9, _, -; must start with a letter or digit)", h.Slug)
	}
	if err := h.validatePlugins(); err != nil {
		return err
	}
	for i, p := range h.Providers {
		if IsURL(p) || filepath.IsAbs(p) || IsProviderPath(p) {
			continue // validated downstream by ResolveHarness/parseProviderDef
		}
		if !validProviderName.MatchString(p) {
			return fmt.Errorf("providers[%d] name %q contains invalid characters (allowed: a-z, A-Z, 0-9, _, -)", i, p)
		}
	}
	if h.TimeoutMinutes < 0 {
		return fmt.Errorf("timeout_minutes must be non-negative, got %d", h.TimeoutMinutes)
	}
	if h.SandboxTimeoutSeconds != 0 && (h.SandboxTimeoutSeconds < 30 || h.SandboxTimeoutSeconds > 600) {
		return fmt.Errorf("sandbox_timeout_seconds must be 0 (default) or between 30 and 600, got %d", h.SandboxTimeoutSeconds)
	}
	for i, hf := range h.HostFiles {
		if hf.Src == "" {
			return fmt.Errorf("host_files[%d]: src is required", i)
		}
		if hf.Dest == "" {
			return fmt.Errorf("host_files[%d]: dest is required", i)
		}
		if err := ValidateHostFileDest(hf.Dest); err != nil {
			return fmt.Errorf("host_files[%d]: %w", i, err)
		}
	}
	if whole && h.ValidationLoop != nil && h.ValidationLoop.Script == "" {
		return fmt.Errorf("validation_loop.script is required when validation_loop is set")
	}
	if h.ValidationLoop != nil {
		switch h.ValidationLoop.FeedbackMode {
		case "", "none", "append":
			// valid
		default:
			return fmt.Errorf("validation_loop.feedback_mode must be \"none\" or \"append\", got %q", h.ValidationLoop.FeedbackMode)
		}
	}
	if err := h.validateSecurity(); err != nil {
		return err
	}
	if err := h.validateEntityFields(whole); err != nil {
		return err
	}
	if err := h.ValidateResourceTypes(); err != nil {
		return err
	}
	if whole && h.AllowRuntimeFetch && len(h.AllowedRemoteResources) == 0 {
		return fmt.Errorf("allow_runtime_fetch requires at least one entry in allowed_remote_resources")
	}
	if h.MaxRuntimeFetches != nil {
		if whole && !h.AllowRuntimeFetch {
			return fmt.Errorf("max_runtime_fetches requires allow_runtime_fetch to be true")
		}
		if *h.MaxRuntimeFetches <= 0 || *h.MaxRuntimeFetches > 1000 {
			return fmt.Errorf("max_runtime_fetches must be between 1 and 1000, got %d", *h.MaxRuntimeFetches)
		}
	}
	if err := h.validateForge(); err != nil {
		return err
	}
	// A layer's overlay may leave its loop's script to a layer below.
	if err := h.validateOverlayEntries(!whole || (h.ValidationLoop != nil && h.ValidationLoop.Script != "")); err != nil {
		return err
	}
	if whole {
		if err := ValidateTriggerExpression(h.Trigger); err != nil {
			return fmt.Errorf("trigger: %w", err)
		}
	}
	// ValidateAllowedRemoteResources requires the org allowlist and is called
	// by the integration layer, not here.
	return nil
}

// validateSecurity checks that security config fields use valid values.
func (h *Harness) validateSecurity() error {
	if h.Security == nil {
		return nil
	}
	s := h.Security

	switch s.FailMode {
	case "", "closed", "open":
	default:
		return fmt.Errorf("security.fail_mode must be \"closed\" or \"open\", got %q", s.FailMode)
	}

	if s.HostScanners != nil && s.HostScanners.LLMGuard != nil {
		lg := s.HostScanners.LLMGuard
		if lg.Threshold != 0 && (lg.Threshold < 0 || lg.Threshold > 1) {
			return fmt.Errorf("security.host_scanners.llm_guard.threshold must be between 0 and 1, got %v", lg.Threshold)
		}
		switch lg.MatchType {
		case "", "sentence", "full":
		default:
			return fmt.Errorf("security.host_scanners.llm_guard.match_type must be \"sentence\" or \"full\", got %q", lg.MatchType)
		}
	}

	if s.SandboxHooks != nil && s.SandboxHooks.Tirith != nil {
		switch s.SandboxHooks.Tirith.FailOn {
		case "", "critical", "high", "medium":
		default:
			return fmt.Errorf("security.sandbox_hooks.tirith.fail_on must be \"critical\", \"high\", or \"medium\", got %q", s.SandboxHooks.Tirith.FailOn)
		}
	}

	if s.Escalation != nil {
		switch s.Escalation.OnCritical {
		case "", "halt", "review":
		default:
			return fmt.Errorf("security.escalation.on_critical must be \"halt\" or \"review\", got %q", s.Escalation.OnCritical)
		}
	}

	return nil
}

// resolvePathWithin joins a relative path to baseDir and rejects one that
// resolves outside it. Absolute paths, URLs and empty values pass through.
func resolvePathWithin(baseDir, field, p string) (string, error) {
	if p == "" || filepath.IsAbs(p) || IsURL(p) {
		return p, nil
	}
	resolved := filepath.Join(baseDir, p)
	cleanBase := filepath.Clean(baseDir) + string(filepath.Separator)
	if !strings.HasPrefix(filepath.Clean(resolved), cleanBase) {
		return "", fmt.Errorf("%s: path %q resolves outside fullsend directory", field, p)
	}
	return resolved, nil
}

// markersWithin reports whether the relative skill directory rel can be
// read for its declared name without leaving root. os.Root follows
// symlinks but refuses any component that resolves outside it (the skill
// directory, an ancestor or the marker file itself) and any symlink with
// an absolute target, so every spelling of the marker must be reachable or
// absent. Every spelling is checked, not just the first present one,
// because declaredName moves on to the next spelling when a present one
// cannot be read (a directory named SKILL.md). filepath.Join cleans `..`
// in rel lexically, as the path opened later is cleaned, rather than
// against a preceding link's target. A missing marker counts as within:
// there is nothing to read. A nil root is never within. The check and the
// later read are separate operations: the harness tree is taken as
// unchanged while a harness is composed.
func markersWithin(root *os.Root, rel string) bool {
	if root == nil {
		return false
	}
	for _, marker := range skill.MarkerNames {
		if _, err := root.Stat(filepath.Join(rel, marker)); err != nil && !os.IsNotExist(err) {
			return false
		}
	}
	return true
}

// resolveSkillSourcesWithin resolves the relative skill directories of the
// top-level, forge and overlay lists against baseDir, the directory
// ResolveRelativeTo resolves them against later. Skill identity is the
// declared SKILL.md name, which skill.SandboxName reads only from an
// absolute path, so this runs before any merge compares identities (#7830).
// An entry whose marker cannot be opened without a symlink leaving baseDir
// (the directory, a parent or the marker file itself) stays relative: no
// metadata is read through the link, and its identity is its basename.
// Absolute entries are allowed anyway, so this is not an error.
func (h *Harness) resolveSkillSourcesWithin(baseDir string) error {
	// dispatch passes --config-dir as given, so the root may be relative;
	// resolvePathWithin's prefix check needs it absolute.
	if abs, err := filepath.Abs(baseDir); err == nil {
		baseDir = abs
	}
	// A root that cannot be opened resolves nothing: every relative entry
	// keeps its basename identity, as before.
	root, err := os.OpenRoot(baseDir)
	if err == nil {
		defer root.Close()
	}
	resolveList := func(field string, skills []SkillEntry) error {
		for i := range skills {
			resolved, err := resolvePathWithin(baseDir, fmt.Sprintf("%s[%d]", field, i), skills[i].Source)
			if err != nil {
				return err
			}
			if resolved != skills[i].Source && !markersWithin(root, skills[i].Source) {
				continue
			}
			skills[i].Source = resolved
		}
		return nil
	}
	if err := resolveList("skills", h.Skills); err != nil {
		return err
	}
	for platform, fc := range h.Forge {
		if fc == nil {
			continue
		}
		if err := resolveList("forge."+platform+".skills", fc.Skills); err != nil {
			return err
		}
	}
	for i := range h.Overlays {
		if err := resolveList(fmt.Sprintf("overlays[%d].skills", i), h.Overlays[i].ForgeConfig.Skills); err != nil {
			return err
		}
	}
	return nil
}

// ResolveRelativeTo resolves all relative paths in the harness against baseDir.
// Relative paths that resolve outside baseDir are rejected to prevent directory
// traversal (e.g. ../../etc/shadow). Absolute paths and ${VAR} paths are allowed.
func (h *Harness) ResolveRelativeTo(baseDir string) error {
	resolve := func(field, p string) (string, error) {
		return resolvePathWithin(baseDir, field, p)
	}

	var err error
	if h.Agent, err = resolve("agent", h.Agent); err != nil {
		return err
	}
	if h.Policy, err = resolve("policy", h.Policy); err != nil {
		return err
	}
	if h.PreScript, err = resolve("pre_script", h.PreScript); err != nil {
		return err
	}
	if h.PostScript, err = resolve("post_script", h.PostScript); err != nil {
		return err
	}
	if h.AgentInput, err = resolve("agent_input", h.AgentInput); err != nil {
		return err
	}

	for i := range h.Skills {
		resolved, resolveErr := resolve(fmt.Sprintf("skills[%d]", i), h.Skills[i].Source)
		if resolveErr != nil {
			return resolveErr
		}
		h.Skills[i].Source = resolved
		for key, val := range h.Skills[i].Overrides {
			if val == nil {
				continue // null = removal, nothing to resolve
			}
			resolved, resolveErr := resolve(fmt.Sprintf("skills[%d].overrides[%s]", i, key), *val)
			if resolveErr != nil {
				return resolveErr
			}
			*h.Skills[i].Overrides[key] = resolved
		}
	}
	for i := range h.Plugins {
		if h.Plugins[i].Path, err = resolve(fmt.Sprintf("plugins[%d]", i), h.Plugins[i].Path); err != nil {
			return err
		}
	}
	for i, hf := range h.HostFiles {
		if !strings.Contains(hf.Src, "${") {
			if h.HostFiles[i].Src, err = resolve(fmt.Sprintf("host_files[%d].src", i), hf.Src); err != nil {
				return err
			}
		}
	}
	for i := range h.APIServers {
		if h.APIServers[i].Script, err = resolve(fmt.Sprintf("api_servers[%d].script", i), h.APIServers[i].Script); err != nil {
			return err
		}
	}
	if h.ValidationLoop != nil {
		if h.ValidationLoop.Script, err = resolve("validation_loop.script", h.ValidationLoop.Script); err != nil {
			return err
		}
		if h.ValidationLoop.Schema != "" && !strings.Contains(h.ValidationLoop.Schema, "${") {
			if h.ValidationLoop.Schema, err = resolve("validation_loop.schema", h.ValidationLoop.Schema); err != nil {
				return err
			}
		}
	}
	if h.OpenShell != nil {
		for i := range h.OpenShell.Profiles {
			if h.OpenShell.Profiles[i], err = resolve(fmt.Sprintf("openshell.profiles[%d]", i), h.OpenShell.Profiles[i]); err != nil {
				return err
			}
		}
	}
	for i := range h.Providers {
		p := h.Providers[i]
		if IsProviderPath(p) {
			if h.Providers[i], err = resolve(fmt.Sprintf("providers[%d]", i), p); err != nil {
				return err
			}
		}
	}
	return nil
}

// ValidateRunnerEnvWith checks that all ${VAR} references in RunnerEnv,
// Env.Runner, Env.Sandbox, and HostFiles.Src are defined in the host
// environment using the provided lookup function. Variables set to an empty
// string are allowed; only truly unset variables produce an error.
// Neither preflight field — top-level preflight_check nor nested
// validation_loop.preflight_check — is checked here: this runs before the
// ADR 0055 env.runner merge with a host-environment-only lookup, so it
// cannot see the harness-level env.runner declarations that preflight
// references must resolve against. Both are gated solely by the preflight
// allowlist scan in internal/cli (runPreflightCheck), their single
// reference gate (ADR 0128).
func (h *Harness) ValidateRunnerEnvWith(lookup func(string) (string, bool)) error {
	return h.ValidateRunnerEnvSites(lookup, lookup)
}

// outputFileEnvKey is the runner entry the runner exports verbatim into the
// sandbox, so it is validated with the sandbox-bound lookup.
const outputFileEnvKey = "FULLSEND_OUTPUT_FILE"

// ValidateRunnerEnvSites is ValidateRunnerEnvWith with a separate lookup for
// sandbox-bound sites: Env.Sandbox values, the FULLSEND_OUTPUT_FILE runner
// entry, and validation_loop.schema. A caller that expands some variables
// empty at those sites (rather than failing) passes a sandboxLookup that
// resolves them; every other site uses lookup.
func (h *Harness) ValidateRunnerEnvSites(lookup, sandboxLookup func(string) (string, bool)) error {
	references := make(map[string][]string)
	check := func(lk func(string) (string, bool), source, value string) {
		for _, match := range envVarRef.FindAllStringSubmatch(value, -1) {
			varName := match[1]
			if _, ok := lk(varName); !ok {
				references[varName] = append(references[varName], source)
			}
		}
	}
	checkVarRefs := func(source, value string) { check(lookup, source, value) }
	checkRunnerRefs := func(source, key, value string) {
		if key == outputFileEnvKey {
			check(sandboxLookup, source, value)
			return
		}
		check(lookup, source, value)
	}

	for k, v := range h.RunnerEnv {
		checkRunnerRefs(fmt.Sprintf("runner_env[%s]", k), k, v)
	}
	for i, hf := range h.HostFiles {
		if hf.Optional {
			continue
		}
		checkVarRefs(fmt.Sprintf("host_files[%d].src", i), hf.Src)
	}
	if h.ValidationLoop != nil && h.ValidationLoop.Schema != "" {
		check(sandboxLookup, "validation_loop.schema", h.ValidationLoop.Schema)
	}
	// Both preflight fields — top-level preflight_check and nested
	// validation_loop.preflight_check — are deliberately not checked here:
	// their references are validated solely by the preflight allowlist scan
	// in internal/cli (runPreflightCheck), the single reference gate for
	// both fields (ADR 0128, issue #8722).
	if h.Env != nil {
		for k, v := range h.Env.Runner {
			checkRunnerRefs(fmt.Sprintf("env.runner[%s]", k), k, v)
		}
		for k, v := range h.Env.Sandbox {
			check(sandboxLookup, fmt.Sprintf("env.sandbox[%s]", k), v)
		}
	}
	if len(references) == 0 {
		return nil
	}

	lines := make([]string, 0, len(references))
	for variable, refs := range references {
		sort.Strings(refs)
		lines = append(lines, fmt.Sprintf("%s is not set (referenced by %s)", variable, strings.Join(refs, ", ")))
	}
	sort.Strings(lines)
	return fmt.Errorf("%d unresolved host variable(s):\n    %s", len(references), strings.Join(lines, "\n    "))
}

// ValidateRunnerEnv checks that all ${VAR} references in RunnerEnv and
// HostFiles.Src are defined in the host environment.
func (h *Harness) ValidateRunnerEnv() error {
	return h.ValidateRunnerEnvWith(os.LookupEnv)
}

// ValidatePluginDirs runs the on-disk checks for every resolved plugins:
// entry — the directory exists, one runtime format claims it, the entry's
// env/pi options fit that format, and no two entries share a sandbox
// basename. ValidateFilesExist calls it; fullsend lock calls it directly
// after resolution, since Validate() is filesystem-blind and a URL entry's
// format is unknown until it has been fetched. Entries still holding a URL
// are skipped: an unresolved URL here is the caller's ordering bug.
func (h *Harness) ValidatePluginDirs() error {
	for i, e := range h.Plugins {
		if e.Path == "" || IsURL(e.Path) {
			continue
		}
		if err := h.validatePluginDir(fmt.Sprintf("plugins[%d]", i), e); err != nil {
			return err
		}
	}
	// Validate() checks basenames only for local entries (a URL's basename
	// is not known until the forge path is parsed); by now URL plugins
	// resolve to local directories, so re-check across every entry — the
	// sandbox upload replaces its destination wholesale, and two entries
	// sharing a basename would silently drop one.
	pluginNames := make(map[string]int, len(h.Plugins))
	for i, e := range h.Plugins {
		if e.Path == "" || IsURL(e.Path) {
			continue
		}
		if prev, ok := pluginNames[e.Name()]; ok && h.Plugins[prev].Path != e.Path {
			return fmt.Errorf("plugins[%d]: %q and plugins[%d] %q both load as plugin %q; the second would replace the first in the sandbox", i, e.Path, prev, h.Plugins[prev].Path, e.Name())
		}
		if _, ok := pluginNames[e.Name()]; !ok {
			pluginNames[e.Name()] = i
		}
	}
	return nil
}

// policyRequiredGuidance is the fix named when a sandbox harness has no
// policy: or names a file OpenShell 0.1 cannot activate. CI layers no
// policy (#7266); `agent new` only writes one when generating a new agent.
const policyRequiredGuidance = "commit a copy of the fleet policy from fullsend-ai/agents, or set policy: to its URL with a #sha256= hash under allowed_remote_resources; `fullsend agent new` writes one when generating a new agent"

// ValidateFilesExist checks that all file paths referenced by the harness
// exist on disk. Callers must invoke ResolveRelativeTo first (to make
// paths absolute), then resolve.ResolveHarness (to replace any URL
// references with local cache paths). The IsURL guard inside is
// defense-in-depth in case the ordering is violated.
//
// A sandbox harness must name a policy: OpenShell 0.1 will not activate an
// empty or comment-only document, and fullsend ships no default (#7266).
// This runs after base: composition, so a child that inherits its base's
// policy passes.
func (h *Harness) ValidateFilesExist() error {
	check := func(label, path string) error {
		if path == "" || IsURL(path) {
			return nil
		}
		if _, err := os.Stat(path); err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		return nil
	}

	if err := check("agent", h.Agent); err != nil {
		return err
	}
	if strings.TrimSpace(h.Policy) == "" {
		return fmt.Errorf("policy field is required (%s)", policyRequiredGuidance)
	}
	if err := check("policy", h.Policy); err != nil {
		// CI layers no policy, so a relative path resolves only if the file is
		// committed (#6834). Re-running `agent new` is no fix: it refuses on
		// the existing agent's files before writing the policy.
		return fmt.Errorf("%w (commit a copy of the fleet policy in fullsend-ai/agents at that path, or set policy: to its URL with a #sha256= hash under allowed_remote_resources; `fullsend agent new` only writes one when generating a new agent)", err)
	}
	if err := validatePolicyDeclaresFields(h.Policy); err != nil {
		return err
	}
	if err := check("pre_script", h.PreScript); err != nil {
		return err
	}
	if err := check("post_script", h.PostScript); err != nil {
		return err
	}
	if err := check("agent_input", h.AgentInput); err != nil {
		return err
	}
	for i, s := range h.Skills {
		if err := check(fmt.Sprintf("skills[%d]", i), s.Source); err != nil {
			return err
		}
		for key, val := range s.Overrides {
			if val != nil {
				if err := check(fmt.Sprintf("skills[%d].overrides[%s]", i, key), *val); err != nil {
					return err
				}
			}
		}
	}
	if err := h.ValidatePluginDirs(); err != nil {
		return err
	}
	for i, hf := range h.HostFiles {
		// Skip ${VAR} paths — they are expanded at bootstrap time.
		if strings.Contains(hf.Src, "${") {
			continue
		}
		// Skip optional host files — they may not exist until runtime
		// (e.g., files created by the pre-script).
		if hf.Optional {
			continue
		}
		if err := check(fmt.Sprintf("host_files[%d].src", i), hf.Src); err != nil {
			return err
		}
	}
	// Profile and provider paths are not checked here — ResolveHarness
	// reads them via os.ReadFile before this function runs, surfacing
	// missing-file errors at that point.
	if h.ValidationLoop != nil {
		if err := check("validation_loop.script", h.ValidationLoop.Script); err != nil {
			return err
		}
		if h.ValidationLoop.Schema != "" && !strings.Contains(h.ValidationLoop.Schema, "${") {
			if err := check("validation_loop.schema", h.ValidationLoop.Schema); err != nil {
				return err
			}
		}
	}
	return nil
}

// validatePolicyDeclaresFields rejects a local policy file that unmarshals
// to no fields. OpenShell 0.1 fails at sandbox create with "failed to
// decode sandbox policy fields" for comment-only documents; naming the
// path here avoids that retry loop. Parse errors are left to OpenShell —
// this check only catches the empty-document case. URLs are skipped;
// ResolveHarness replaces them with cache paths before this runs.
func validatePolicyDeclaresFields(path string) error {
	if path == "" || IsURL(path) {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("policy: %w", err)
	}
	var fields map[string]any
	if err := yaml.Unmarshal(data, &fields); err != nil {
		return nil
	}
	if len(fields) == 0 {
		return fmt.Errorf("policy: %s declares no fields (OpenShell 0.1 cannot activate an empty policy; %s)", path, policyRequiredGuidance)
	}
	return nil
}

// Scripts returns all script paths configured in the harness.
func (h *Harness) Scripts() []string {
	var scripts []string
	if h.PreScript != "" {
		scripts = append(scripts, h.PreScript)
	}
	if h.PostScript != "" {
		scripts = append(scripts, h.PostScript)
	}
	if h.ValidationLoop != nil && h.ValidationLoop.Script != "" {
		scripts = append(scripts, h.ValidationLoop.Script)
	}
	return scripts
}

// ValidateAllowedRemoteResources checks that each entry in AllowedRemoteResources
// is a valid HTTPS URL ending with "/" and is covered by at least one entry in the
// config-level allowlist. Allowlist entries are also validated: each must be a
// valid HTTPS URL ending with "/" and must not contain double-encoded sequences.
func (h *Harness) ValidateAllowedRemoteResources(orgAllowlist []string) error {
	for i, orgEntry := range orgAllowlist {
		if !IsURL(orgEntry) {
			return fmt.Errorf("org allowlist[%d]: %q is not a valid HTTPS URL", i, orgEntry)
		}
		if !strings.HasSuffix(orgEntry, "/") {
			return fmt.Errorf("org allowlist[%d]: %q must end with /", i, orgEntry)
		}
		if strings.Contains(strings.ToLower(orgEntry), "%25") {
			return fmt.Errorf("org allowlist[%d]: %q contains double-encoded sequence", i, orgEntry)
		}
	}
	for i, entry := range h.AllowedRemoteResources {
		if !IsURL(entry) {
			return fmt.Errorf("allowed_remote_resources[%d]: %q is not a valid HTTPS URL", i, entry)
		}
		if !strings.HasSuffix(entry, "/") {
			return fmt.Errorf("allowed_remote_resources[%d]: %q must end with /", i, entry)
		}
		if strings.Contains(strings.ToLower(entry), "%25") {
			return fmt.Errorf("allowed_remote_resources[%d]: %q contains double-encoded sequence", i, entry)
		}
		normEntry, entryOK := urlutil.NormalizeURLPath(strings.ToLower(entry))
		if !entryOK {
			return fmt.Errorf("allowed_remote_resources[%d]: %q cannot be normalized", i, entry)
		}
		covered := false
		for _, orgEntry := range orgAllowlist {
			normOrg, orgOK := urlutil.NormalizeURLPath(strings.ToLower(orgEntry))
			if !orgOK {
				continue
			}
			if strings.HasPrefix(normEntry, normOrg) {
				covered = true
				break
			}
		}
		if !covered {
			return fmt.Errorf("allowed_remote_resources[%d]: %q is not covered by the org allowlist", i, entry)
		}
	}
	return nil
}

// ValidateResourceTypes checks that executable fields (pre_script, post_script,
// validation_loop.script, host_files[].src, api_servers[].script) are local paths
// and not URLs, and that declarative fields (agent, policy, skills[], plugins[])
// that are URLs include an integrity hash (#sha256=...).
func (h *Harness) ValidateResourceTypes() error {
	// Executable fields must be local paths, not URLs.
	execFields := []struct {
		name  string
		value string
	}{
		{"pre_script", h.PreScript},
		{"post_script", h.PostScript},
		{"agent_input", h.AgentInput},
	}
	for _, f := range execFields {
		if f.value != "" && IsURL(f.value) {
			return fmt.Errorf("%s must be a local path, not a URL", f.name)
		}
	}
	if h.ValidationLoop != nil && h.ValidationLoop.Script != "" && IsURL(h.ValidationLoop.Script) {
		return fmt.Errorf("validation_loop.script must be a local path, not a URL")
	}
	if h.ValidationLoop != nil && h.ValidationLoop.Schema != "" && IsURL(h.ValidationLoop.Schema) {
		return fmt.Errorf("validation_loop.schema must be a local path, not a URL")
	}
	for i, hf := range h.HostFiles {
		if IsURL(hf.Src) {
			return fmt.Errorf("host_files[%d].src must be a local path, not a URL", i)
		}
	}
	for i, as := range h.APIServers {
		if IsURL(as.Script) {
			return fmt.Errorf("api_servers[%d].script must be a local path, not a URL", i)
		}
	}

	// Declarative fields: if a URL, must include integrity hash.
	// Check URL fields require integrity hashes.
	// Note: "base" is included as defense-in-depth. In normal flow, Validate()
	// rejects non-empty base before reaching here, and LoadWithBase clears base
	// before calling Validate. This check catches edge cases where
	// ValidateResourceTypes is called standalone.
	declFields := []struct {
		name  string
		value string
	}{
		{"agent", h.Agent},
		{"policy", h.Policy},
		{"base", h.Base},
	}
	for _, f := range declFields {
		if f.value != "" && IsURL(f.value) {
			if _, _, hasHash := ParseIntegrityHash(f.value); !hasHash {
				return fmt.Errorf("%s URL must include #sha256=... integrity hash", f.name)
			}
		}
	}
	for i, s := range h.Skills {
		if IsURL(s.Source) {
			cleanURL, _, hasHash := ParseIntegrityHash(s.Source)
			if !hasHash {
				return fmt.Errorf("skills[%d] URL must include #sha256=... integrity hash", i)
			}
			info, err := forge.ParseForgeURL(cleanURL)
			if err != nil {
				return fmt.Errorf("skills[%d] URL must be hosted on a supported forge (github.com): %w", i, err)
			}
			if info.Forge != "github" {
				return fmt.Errorf("skills[%d] forge %q is recognized but fetch support has not landed yet", i, info.Forge)
			}
			if info.PathType == "blob" {
				return fmt.Errorf("skills[%d] URL must use /tree/ (directory), not /blob/ (single file) — skills are directories", i)
			}
			if info.Path == "" {
				return fmt.Errorf("skills[%d] URL must point to a directory inside the repo, not the repo root", i)
			}
		}
	}
	for i, s := range h.Skills {
		for key, val := range s.Overrides {
			if val != nil && IsURL(*val) {
				if _, _, hasHash := ParseIntegrityHash(*val); !hasHash {
					return fmt.Errorf("skills[%d].overrides[%s] URL must include #sha256=... integrity hash", i, key)
				}
			}
		}
	}
	if err := ValidateSkillOverrides(h.Skills); err != nil {
		return err
	}
	for i, e := range h.Plugins {
		if p := e.Path; IsURL(p) {
			cleanURL, _, hasHash := ParseIntegrityHash(p)
			if !hasHash {
				return fmt.Errorf("plugins[%d] URL must include #sha256=... integrity hash", i)
			}
			info, err := forge.ParseForgeURL(cleanURL)
			if err != nil {
				return fmt.Errorf("plugins[%d] URL must be hosted on a supported forge (github.com): %w", i, err)
			}
			if info.Forge != "github" {
				return fmt.Errorf("plugins[%d] forge %q is recognized but fetch support has not landed yet", i, info.Forge)
			}
			if info.PathType == "blob" {
				return fmt.Errorf("plugins[%d] URL must use /tree/ (directory), not /blob/ (single file) — plugins are directories", i)
			}
			if info.Path == "" {
				return fmt.Errorf("plugins[%d] URL must point to a directory inside the repo, not the repo root", i)
			}
			if base := filepath.Base(info.Path); !ValidPluginBasename(base) {
				return fmt.Errorf("plugins[%d] URL path %q does not end in a valid plugin basename (allowed: a-z, A-Z, 0-9, _, -)", i, info.Path)
			}
		}
	}
	for i, p := range h.OpenShellProfiles() {
		if IsURL(p) {
			if _, _, hasHash := ParseIntegrityHash(p); !hasHash {
				return fmt.Errorf("openshell.profiles[%d] URL must include #sha256=... integrity hash", i)
			}
		} else if !filepath.IsAbs(p) {
			ext := strings.ToLower(filepath.Ext(p))
			if ext != ".yaml" && ext != ".yml" {
				return fmt.Errorf("openshell.profiles[%d] %q must have a .yaml or .yml extension", i, p)
			}
		}
	}
	for i, p := range h.Providers {
		if IsURL(p) {
			if _, _, hasHash := ParseIntegrityHash(p); !hasHash {
				return fmt.Errorf("providers[%d] URL must include #sha256=... integrity hash", i)
			}
		}
	}

	return nil
}

const defaultMaxRuntimeFetches = 10 // must match fetchsvc.DefaultMaxFetches

// EffectiveMaxRuntimeFetches returns the configured max runtime fetches,
// or defaultMaxRuntimeFetches (10) when the field is omitted.
func (h *Harness) EffectiveMaxRuntimeFetches() int {
	if h.MaxRuntimeFetches == nil {
		return defaultMaxRuntimeFetches
	}
	return *h.MaxRuntimeFetches
}

// HasURLDirResources reports whether any skill or plugin field contains a
// URL. Used to determine whether a forge client is needed for resolution.
func (h *Harness) HasURLDirResources() bool {
	for _, s := range h.Skills {
		if IsURL(s.Source) {
			return true
		}
	}
	for _, p := range h.Plugins {
		if IsURL(p.Path) {
			return true
		}
	}
	return false
}

// HasURLReferences reports whether any declarative field (agent, policy, skills,
// plugins, profiles, providers) contains a URL reference. Used to skip remote
// resource validation and resolution when the harness references only local paths.
func (h *Harness) HasURLReferences() bool {
	if IsURL(h.Agent) || IsURL(h.Policy) {
		return true
	}
	for _, s := range h.Skills {
		if IsURL(s.Source) {
			return true
		}
		for _, val := range s.Overrides {
			if val != nil && IsURL(*val) {
				return true
			}
		}
	}
	for _, p := range h.Plugins {
		if IsURL(p.Path) {
			return true
		}
	}
	for _, p := range h.OpenShellProfiles() {
		if IsURL(p) {
			return true
		}
	}
	for _, p := range h.Providers {
		if IsURL(p) {
			return true
		}
	}
	return false
}

// MatchesAllowedPrefix reports whether rawURL starts with any entry in
// AllowedRemoteResources (case-insensitive). The URL path is percent-decoded
// and normalized (resolving ".." and "." segments) before prefix matching to
// prevent path-traversal bypasses via both literal and encoded dot segments.
// Returns false if the URL contains "%25" (double-encoded percent sign) or
// cannot be parsed.
func (h *Harness) MatchesAllowedPrefix(rawURL string) bool {
	return h.MatchingAllowedPrefix(rawURL) != ""
}

// MatchingAllowedPrefix returns the first AllowedRemoteResources entry that
// matches rawURL, or "" if none match. It applies the same normalization as
// MatchesAllowedPrefix.
func (h *Harness) MatchingAllowedPrefix(rawURL string) string {
	lower := strings.ToLower(rawURL)
	if strings.Contains(lower, "%25") {
		return ""
	}
	normalized, ok := urlutil.NormalizeURLPath(lower)
	if !ok {
		return ""
	}
	for _, prefix := range h.AllowedRemoteResources {
		normPrefix, prefixOK := urlutil.NormalizeURLPath(strings.ToLower(prefix))
		if !prefixOK {
			continue
		}
		if strings.HasPrefix(normalized, normPrefix) {
			return prefix
		}
	}
	return ""
}

// MatchingAllowedPrefixInList checks if a URL matches any prefix in the given allowlist.
// Returns the matching prefix or "" if none match. Standalone version of MatchingAllowedPrefix.
func MatchingAllowedPrefixInList(rawURL string, allowlist []string) string {
	return urlutil.MatchingAllowedPrefixInList(rawURL, allowlist)
}
