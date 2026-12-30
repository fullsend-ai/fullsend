// Package gcf implements the dispatch.Dispatcher interface using a GCP
// Cloud Function as the token mint. The mint validates GitHub OIDC tokens
// via Workload Identity Federation and issues scoped installation tokens
// for each agent role.
package gcf

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/dispatch"
	"github.com/fullsend-ai/fullsend/internal/maputil"
	"github.com/fullsend-ai/fullsend/internal/mintcore"
	"github.com/fullsend-ai/fullsend/internal/mintcore/mintconsts"
)

// DeployMode controls Cloud Function deployment behavior.
type DeployMode int

const (
	// DeployAuto compares source hash; skips deploy if unchanged.
	DeployAuto DeployMode = iota
	// DeploySkip never redeploys; reuses the existing function URL.
	DeploySkip
)

// ErrFunctionNotFound is returned when the mint function does not exist.
var ErrFunctionNotFound = errors.New("mint function not found")

//go:embed mintsrc/go.mod.embed mintsrc/go.sum.embed mintsrc/main.go.embed mintsrc/trace_consts.go.embed mintsrc/mintcore/go.mod.embed mintsrc/mintcore/go.sum.embed mintsrc/mintcore/auth_failure.go.embed mintsrc/mintcore/bot_role.go.embed mintsrc/mintcore/bot_role_trace.go.embed mintsrc/mintcore/claims.go.embed mintsrc/mintcore/config.go.embed mintsrc/mintcore/env.go.embed mintsrc/mintcore/foreign.go.embed mintsrc/mintcore/gcp_pem.go.embed mintsrc/mintcore/github.go.embed mintsrc/mintcore/handler.go.embed mintsrc/mintcore/http_client.go.embed mintsrc/mintcore/installer.go.embed mintsrc/mintcore/interfaces.go.embed mintsrc/mintcore/jwks_verifier.go.embed mintsrc/mintcore/mintconsts/mintconsts.go.embed mintsrc/mintcore/oidc_verify.go.embed mintsrc/mintcore/patterns.go.embed mintsrc/mintcore/repos_scope.go.embed mintsrc/mintcore/status_auth.go.embed mintsrc/mintcore/status_consts.go.embed mintsrc/mintcore/status_github.go.embed mintsrc/mintcore/status_github_stub.go.embed mintsrc/mintcore/sts_verifier.go.embed mintsrc/mintcore/tracing.go.embed mintsrc/mintcore/version.go.embed mintsrc/mintcore/wif.go.embed
var embeddedMintSource embed.FS

// embeddedMintFiles maps embedded filenames (.embed suffix avoids
// triggering Go's module boundary detection) to their real names for the
// Cloud Function deployment zip.
var embeddedMintFiles = map[string]string{
	"go.mod.embed":                            "go.mod",
	"go.sum.embed":                            "go.sum",
	"main.go.embed":                           "main.go",
	"trace_consts.go.embed":                   "trace_consts.go",
	"mintcore/go.mod.embed":                   "mintcore/go.mod",
	"mintcore/go.sum.embed":                   "mintcore/go.sum",
	"mintcore/auth_failure.go.embed":          "mintcore/auth_failure.go",
	"mintcore/bot_role.go.embed":              "mintcore/bot_role.go",
	"mintcore/bot_role_trace.go.embed":        "mintcore/bot_role_trace.go",
	"mintcore/claims.go.embed":                "mintcore/claims.go",
	"mintcore/config.go.embed":                "mintcore/config.go",
	"mintcore/env.go.embed":                   "mintcore/env.go",
	"mintcore/foreign.go.embed":               "mintcore/foreign.go",
	"mintcore/gcp_pem.go.embed":               "mintcore/gcp_pem.go",
	"mintcore/github.go.embed":                "mintcore/github.go",
	"mintcore/handler.go.embed":               "mintcore/handler.go",
	"mintcore/http_client.go.embed":           "mintcore/http_client.go",
	"mintcore/installer.go.embed":             "mintcore/installer.go",
	"mintcore/interfaces.go.embed":            "mintcore/interfaces.go",
	"mintcore/jwks_verifier.go.embed":         "mintcore/jwks_verifier.go",
	"mintcore/mintconsts/mintconsts.go.embed": "mintcore/mintconsts/mintconsts.go",
	"mintcore/oidc_verify.go.embed":           "mintcore/oidc_verify.go",
	"mintcore/patterns.go.embed":              "mintcore/patterns.go",
	"mintcore/repos_scope.go.embed":           "mintcore/repos_scope.go",
	"mintcore/status_auth.go.embed":           "mintcore/status_auth.go",
	"mintcore/status_consts.go.embed":         "mintcore/status_consts.go",
	"mintcore/status_github.go.embed":         "mintcore/status_github.go",
	"mintcore/status_github_stub.go.embed":    "mintcore/status_github_stub.go",
	"mintcore/sts_verifier.go.embed":          "mintcore/sts_verifier.go",
	"mintcore/tracing.go.embed":               "mintcore/tracing.go",
	"mintcore/version.go.embed":               "mintcore/version.go",
	"mintcore/wif.go.embed":                   "mintcore/wif.go",
}

// Compile-time check that Provisioner implements dispatch.Dispatcher.
var _ dispatch.Dispatcher = (*Provisioner)(nil)

// DefaultFunctionSourceDir returns the default path to the Cloud Function
// source directory. This assumes the CLI is run from the repository root.
func DefaultFunctionSourceDir() string {
	return filepath.Join("internal", "mint")
}

// githubRepoSlugPattern validates a single GitHub repository name component.
var githubRepoSlugPattern = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,100}$`)

// gcpProjectIDPattern validates GCP project IDs (6-30 chars).
var gcpProjectIDPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)

// gcpRegionPattern validates GCP region names (e.g. us-central1, europe-west4).
var gcpRegionPattern = regexp.MustCompile(`^[a-z]+-[a-z]+[0-9]+$`)

const (
	saName          = "fullsend-mint"
	defaultPool     = "fullsend-pool"
	defaultProvider = "github-oidc"
	defaultRegion   = "us-central1"
	oidcIssuer      = "https://token.actions.githubusercontent.com"
	functionName    = "fullsend-mint"

	// DefaultInferencePool is the WIF pool used by inference commands.
	// Separate from the mint pool (defaultPool) so that mint and inference
	// lifecycle operations don't interfere with each other.
	DefaultInferencePool = mintcore.DefaultInferencePool
)

// Config holds the inputs for GCF mint provisioning.
type Config struct {
	ProjectID         string
	Region            string // default: "us-central1"
	WIFPoolName       string // default: "fullsend-pool"
	WIFProvider       string // default: "github-oidc"
	GitHubOrgs        []string
	Repo              string // "owner/repo" to register/scope WIF for one repo; empty = no repo registration (Provision) or org-scoped WIF (inference ProvisionWIF)
	FunctionSourceDir string // path to Cloud Function source directory

	// AgentPEMs maps role → PEM private key data for all agent Apps.
	AgentPEMs map[string][]byte

	// AgentAppIDs maps role → GitHub App ID for all agent Apps.
	AgentAppIDs map[string]string

	// MintURL, if set, skips infrastructure deployment and uses the
	// existing mint at this URL for PEM storage, per-repo WIF, and PEM
	// auto-copy.
	MintURL string

	// DeployMode controls function deployment: auto (default) or skip.
	DeployMode DeployMode

	// Version is the fullsend semver (e.g. "0.27.0") to stamp on the
	// deployed mint. Embedded directly into the source code at bundle time.
	Version string
	// Commit is the git commit SHA to stamp on the deployed mint.
	// Embedded directly into the source code at bundle time.
	Commit string
	// PublicMint bootstraps PER_REPO_WIF_REPOS=* and a permissive WIF provider CEL.
	PublicMint bool

	// StatusGitHub holds the GitHub status auth config stamped into
	// the source at bundle time alongside Version and Commit.
	StatusGitHub StatusGitHubAuth

	// Tracing configures OTLP trace export from the deployed function.
	// The endpoint is stamped into the source at bundle time; header
	// values are stored in Secret Manager, never in the source.
	Tracing TracingConfig
}

// TracingConfig is the tracing input for a mint deploy.
type TracingConfig struct {
	// Endpoint is the full OTLP/HTTP traces URL. Empty disables tracing.
	Endpoint string
	// Headers is the collector authentication header content
	// (OTEL_EXPORTER_OTLP_HEADERS syntax), stored in a new per-deploy
	// secret (see NewTraceHeadersSecretID). Nil deploys without collector
	// headers. Zeroed after Provision.
	Headers []byte
}

// TraceHeadersSecretPrefix is the prefix of the per-deploy Secret Manager
// secrets holding OTLP collector authentication headers for the mint
// function.
const TraceHeadersSecretPrefix = "fullsend-mint-otlp-headers-"

// NewTraceHeadersSecretID returns a unique Secret Manager secret ID for the
// collector headers of one deploy. Each deploy stamps its own ID into the
// function source, so a deployed revision always reads the headers that
// were stored for its endpoint: a later deploy for another collector, or
// for another region, cannot change what an earlier revision reads at
// cold start, and a retry after a partial failure stamps a new ID and so
// always redeploys.
func NewTraceHeadersSecretID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generating collector headers secret ID: %w", err)
	}
	return TraceHeadersSecretPrefix + hex.EncodeToString(b[:]), nil
}

// TracingStamp is the nonsecret tracing configuration generated into the
// function source (trace_consts.go). An empty Endpoint disables tracing.
type TracingStamp struct {
	// Endpoint is the full OTLP/HTTP traces URL.
	Endpoint string
	// Deployment identifies the deployment on exported spans
	// (fullsend.mint.deployment).
	Deployment string
	// HeadersSecret is the Secret Manager secret ID the function reads
	// its collector headers from. Empty means no headers.
	HeadersSecret string
}

// TraceDeploymentName returns the deployment identity recorded on spans
// for the mint function in region.
func TraceDeploymentName(region string) string {
	if region == "" {
		region = defaultRegion
	}
	return functionName + "/" + region
}

// tracingStamp derives the stamp for this deploy from the config.
// headersSecret is the per-deploy secret ID for the collector headers, or
// empty when the deploy has none.
func (p *Provisioner) tracingStamp(headersSecret string) TracingStamp {
	if p.cfg.Tracing.Endpoint == "" {
		return TracingStamp{}
	}
	return TracingStamp{
		Endpoint:      p.cfg.Tracing.Endpoint,
		Deployment:    TraceDeploymentName(p.cfg.Region),
		HeadersSecret: headersSecret,
	}
}

// validateTracing checks the tracing config before anything is deployed.
// The endpoint must be an absolute https URL without credentials, because
// collector headers and trace payloads are sent to it.
func (p *Provisioner) validateTracing() error {
	endpoint := p.cfg.Tracing.Endpoint
	if endpoint == "" {
		if p.cfg.Tracing.Headers != nil {
			return fmt.Errorf("collector headers require an OTLP traces endpoint")
		}
		return nil
	}
	if _, err := mintcore.NewTracer(mintcore.TracingConfig{Endpoint: endpoint}); err != nil {
		return err
	}
	if u, err := url.Parse(endpoint); err != nil || u.Scheme != "https" {
		return fmt.Errorf("invalid OTLP traces endpoint: must use https")
	}
	if p.cfg.Tracing.Headers != nil {
		if _, err := mintcore.ParseOTLPHeaders(string(p.cfg.Tracing.Headers)); err != nil {
			return fmt.Errorf("invalid collector headers: %w", err)
		}
	}
	return nil
}

// storeTraceHeaders stores the collector headers in the new per-deploy
// secret sid and grants the mint service account access, following the
// agent PEM precedent. The secret is created for this deploy only and is
// never updated afterwards, so the stamped ID binds the deployed endpoint
// to these exact headers.
func (p *Provisioner) storeTraceHeaders(ctx context.Context, sid string) error {
	if err := p.gcpAPI.CreateSecret(ctx, p.cfg.ProjectID, sid); err != nil {
		return fmt.Errorf("creating secret %s: %w", sid, err)
	}
	if err := p.gcpAPI.AddSecretVersion(ctx, p.cfg.ProjectID, sid, p.cfg.Tracing.Headers); err != nil {
		return fmt.Errorf("adding secret version for %s: %w", sid, err)
	}
	saEmail := MintServiceAccountEmail(p.cfg.ProjectID)
	secretResource := fmt.Sprintf("projects/%s/secrets/%s", p.cfg.ProjectID, sid)
	if err := p.gcpAPI.SetSecretIAMBinding(ctx, secretResource,
		"serviceAccount:"+saEmail, "roles/secretmanager.secretAccessor"); err != nil {
		return fmt.Errorf("granting secret access for %s: %w", sid, err)
	}
	return nil
}

// StatusGitHubAuth bundles the GitHub status auth configuration
// passed through provisioner and bundle functions.
type StatusGitHubAuth struct {
	// Group is the ORG/TEAM slug for the GitHub status validator.
	Group string
}

// Provisioner creates GCP infrastructure for OIDC-based token minting.
type Provisioner struct {
	cfg        Config
	gcpAPI     GCFClient
	httpClient *http.Client // for health checks; nil uses http.DefaultClient
}

// NewProvisioner creates a new Provisioner with defaults applied.
func NewProvisioner(cfg Config, gcpAPI GCFClient) *Provisioner {
	if cfg.Region == "" {
		cfg.Region = defaultRegion
	}
	if cfg.WIFPoolName == "" {
		cfg.WIFPoolName = defaultPool
	}
	if cfg.WIFProvider == "" {
		cfg.WIFProvider = defaultProvider
	}
	return &Provisioner{cfg: cfg, gcpAPI: gcpAPI, httpClient: http.DefaultClient}
}

// Name returns the dispatcher identifier.
func (p *Provisioner) Name() string {
	return "gcf"
}

// OrgSecretNames returns nil — the mint uses Secret Manager, not org secrets.
func (p *Provisioner) OrgSecretNames() []string {
	return nil
}

// OrgVariableNames returns the org variables this dispatcher manages.
func (p *Provisioner) OrgVariableNames() []string {
	return []string{"FULLSEND_MINT_URL"}
}

// secretID returns the Secret Manager secret ID for the given role.
func secretID(role string) string {
	return fmt.Sprintf("fullsend-%s-app-pem", mintcore.PemSecretRole(role))
}

// SecretExists checks whether the Secret Manager secret for the given role exists.
func (p *Provisioner) SecretExists(ctx context.Context, role string) (bool, error) {
	sid := secretID(role)
	err := p.gcpAPI.GetSecret(ctx, p.cfg.ProjectID, sid)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, ErrSecretNotFound) {
		return false, nil
	}
	return false, fmt.Errorf("checking secret %s: %w", sid, err)
}

// MintServiceAccountEmail returns the email address of the fullsend-mint
// service account for the given GCP project.
func MintServiceAccountEmail(projectID string) string {
	return saName + "@" + projectID + ".iam.gserviceaccount.com"
}

// EnsureMintServiceAccount creates the mint service account if it does not
// already exist. Call this before StoreAgentPEM so the IAM binding on
// secrets can reference the service account.
func (p *Provisioner) EnsureMintServiceAccount(ctx context.Context) error {
	if p.cfg.ProjectID == "" {
		return fmt.Errorf("GCP project ID is required")
	}
	if !gcpProjectIDPattern.MatchString(p.cfg.ProjectID) {
		return fmt.Errorf("invalid GCP project ID: %q", p.cfg.ProjectID)
	}
	return p.gcpAPI.CreateServiceAccount(ctx, p.cfg.ProjectID, saName, "Fullsend token mint Cloud Function")
}

// StoreAgentPEM persists a role's PEM in Secret Manager.
// Called during App setup so each PEM is stored immediately after creation.
func (p *Provisioner) StoreAgentPEM(ctx context.Context, role string, pemData []byte) error {
	if p.cfg.ProjectID == "" {
		return fmt.Errorf("GCP project ID is required")
	}
	if !gcpProjectIDPattern.MatchString(p.cfg.ProjectID) {
		return fmt.Errorf("invalid GCP project ID: %q", p.cfg.ProjectID)
	}
	if err := mintcore.ValidateRoleName(role); err != nil {
		return fmt.Errorf("invalid role name %q: %w", role, err)
	}

	sid := secretID(role)

	secretErr := p.gcpAPI.GetSecret(ctx, p.cfg.ProjectID, sid)
	if secretErr != nil {
		if !errors.Is(secretErr, ErrSecretNotFound) {
			return fmt.Errorf("checking secret %s: %w", sid, secretErr)
		}
		if err := p.gcpAPI.CreateSecret(ctx, p.cfg.ProjectID, sid); err != nil {
			return fmt.Errorf("creating secret %s: %w", sid, err)
		}
	}

	if err := p.gcpAPI.AddSecretVersion(ctx, p.cfg.ProjectID, sid, pemData); err != nil {
		return fmt.Errorf("adding secret version for %s: %w", sid, err)
	}

	saEmail := MintServiceAccountEmail(p.cfg.ProjectID)
	secretResource := fmt.Sprintf("projects/%s/secrets/%s", p.cfg.ProjectID, sid)
	if err := p.gcpAPI.SetSecretIAMBinding(ctx, secretResource,
		"serviceAccount:"+saEmail, "roles/secretmanager.secretAccessor"); err != nil {
		return fmt.Errorf("granting secret access for %s: %w", sid, err)
	}

	return nil
}

// DeleteAgentPEM permanently deletes the Secret Manager secret for the given role.
func (p *Provisioner) DeleteAgentPEM(ctx context.Context, role string) error {
	if p.cfg.ProjectID == "" {
		return fmt.Errorf("GCP project ID is required")
	}
	if !gcpProjectIDPattern.MatchString(p.cfg.ProjectID) {
		return fmt.Errorf("invalid GCP project ID: %q", p.cfg.ProjectID)
	}
	if err := mintcore.ValidateRoleName(role); err != nil {
		return fmt.Errorf("invalid role name %q: %w", role, err)
	}
	sid := secretID(role)
	if err := p.gcpAPI.DeleteSecret(ctx, p.cfg.ProjectID, sid); err != nil {
		return fmt.Errorf("deleting secret %s: %w", sid, err)
	}
	return nil
}

// AddRoleToMint registers a role's app ID in ROLE_APP_IDS and updates ALLOWED_ROLES
// on the traffic-serving Cloud Run revision.
func (p *Provisioner) AddRoleToMint(ctx context.Context, role, appID string) error {
	if p.cfg.ProjectID == "" {
		return fmt.Errorf("GCP project ID is required")
	}
	if !gcpProjectIDPattern.MatchString(p.cfg.ProjectID) {
		return fmt.Errorf("invalid GCP project ID: %q", p.cfg.ProjectID)
	}
	if err := mintcore.ValidateRoleName(role); err != nil {
		return fmt.Errorf("invalid role name %q: %w", role, err)
	}
	if appID == "" {
		return fmt.Errorf("app ID is required for role %q", role)
	}

	trafficEnvVars, err := p.gcpAPI.GetServiceTrafficEnvVars(ctx, p.cfg.ProjectID, p.cfg.Region, functionName)
	if err != nil {
		return fmt.Errorf("reading traffic-serving env vars: %w", err)
	}

	updated := make(map[string]string, len(trafficEnvVars))
	for k, v := range trafficEnvVars {
		updated[k] = v
	}

	merged, err := mergeRoleAppIDsJSON(updated["ROLE_APP_IDS"], map[string]string{role: appID})
	if err != nil {
		return fmt.Errorf("merging ROLE_APP_IDS: %w", err)
	}
	updated["ROLE_APP_IDS"] = merged
	updated["ALLOWED_ROLES"] = deriveAllowedRoles(updated["ROLE_APP_IDS"])

	rev, err := p.gcpAPI.UpdateServiceEnvVars(ctx, p.cfg.ProjectID, p.cfg.Region, functionName, updated)
	if err != nil {
		if rev != "" {
			return fmt.Errorf("updating mint env vars (revision %s created but traffic routing may have failed): %w", rev, err)
		}
		return fmt.Errorf("updating mint env vars: %w", err)
	}
	return nil
}

// RemoveRoleFromMint removes a role-only entry from ROLE_APP_IDS and updates
// ALLOWED_ROLES on the traffic-serving Cloud Run revision.
func (p *Provisioner) RemoveRoleFromMint(ctx context.Context, role string) error {
	if p.cfg.ProjectID == "" {
		return fmt.Errorf("GCP project ID is required")
	}
	if !gcpProjectIDPattern.MatchString(p.cfg.ProjectID) {
		return fmt.Errorf("invalid GCP project ID: %q", p.cfg.ProjectID)
	}
	if err := mintcore.ValidateRoleName(role); err != nil {
		return fmt.Errorf("invalid role name %q: %w", role, err)
	}

	trafficEnvVars, err := p.gcpAPI.GetServiceTrafficEnvVars(ctx, p.cfg.ProjectID, p.cfg.Region, functionName)
	if err != nil {
		return fmt.Errorf("reading traffic-serving env vars: %w", err)
	}

	updated := make(map[string]string, len(trafficEnvVars))
	for k, v := range trafficEnvVars {
		updated[k] = v
	}

	pruned, err := removeRoleFromAppIDsJSON(updated["ROLE_APP_IDS"], role)
	if err != nil {
		return fmt.Errorf("pruning ROLE_APP_IDS: %w", err)
	}
	updated["ROLE_APP_IDS"] = pruned
	updated["ALLOWED_ROLES"] = deriveAllowedRoles(updated["ROLE_APP_IDS"])

	rev, err := p.gcpAPI.UpdateServiceEnvVars(ctx, p.cfg.ProjectID, p.cfg.Region, functionName, updated)
	if err != nil {
		if rev != "" {
			return fmt.Errorf("updating mint env vars (revision %s created but traffic routing may have failed): %w", rev, err)
		}
		return fmt.Errorf("updating mint env vars: %w", err)
	}
	return nil
}

// MintDiscovery holds the results of a single GetFunction call, providing
// the URL, existing role-to-app-ID mappings, and per-repo WIF repos.
type MintDiscovery struct {
	URL             string
	RoleAppIDs      map[string]string
	PerRepoWIFRepos []string
}

// DiscoverMint fetches the mint service once and returns its URL and
// ROLE_APP_IDS. Gen2 mint is backed by Cloud Run; when the Cloud Functions
// API is unavailable (common for WIF principals with run.admin only), discovery
// falls back to the Cloud Run API.
func (p *Provisioner) DiscoverMint(ctx context.Context) (*MintDiscovery, error) {
	fn, cfErr := p.gcpAPI.GetFunction(ctx, p.cfg.ProjectID, p.cfg.Region, functionName)
	if cfErr == nil && fn != nil && fn.URI != "" {
		// Cloud Run serves the function and may have env vars updated directly
		// without updating Cloud Functions metadata. Treat the traffic-serving
		// revision as authoritative; stale metadata is unsafe for discovery.
		envVars, err := p.readTrafficServingEnvVars(ctx, nil)
		if err != nil {
			return nil, err
		}
		return mintDiscoveryFromEnvVars(fn.URI, envVars), nil
	}
	if cfErr != nil && !isCloudFunctionsPermissionDenied(cfErr) {
		return nil, fmt.Errorf("checking mint function: %w", cfErr)
	}

	d, runErr := p.discoverMintFromCloudRun(ctx)
	if runErr != nil {
		return nil, runErr
	}
	return d, nil
}

func isCloudFunctionsPermissionDenied(err error) bool {
	return err != nil && strings.Contains(err.Error(), "cloudfunctions.functions.get")
}

func (p *Provisioner) discoverMintFromCloudRun(ctx context.Context) (*MintDiscovery, error) {
	uri, err := p.gcpAPI.GetCloudRunServiceURI(ctx, p.cfg.ProjectID, p.cfg.Region, functionName)
	if err != nil {
		return nil, fmt.Errorf("checking mint Cloud Run service: %w", err)
	}
	if uri == "" {
		return nil, fmt.Errorf("%w: %s in project %s region %s",
			ErrFunctionNotFound, functionName, p.cfg.ProjectID, p.cfg.Region)
	}

	envVars, err := p.readTrafficServingEnvVars(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("reading mint Cloud Run env vars: %w", err)
	}
	return mintDiscoveryFromEnvVars(uri, envVars), nil
}

// readTrafficServingEnvVars centralizes the authority and recovery rules for
// existing mint configuration. Cloud Functions metadata is only a recovery
// source when the function is non-ACTIVE and Cloud Run confirms the service is
// absent; all other read failures and empty results fail closed.
func (p *Provisioner) readTrafficServingEnvVars(ctx context.Context, fallback map[string]string) (map[string]string, error) {
	envVars, err := p.gcpAPI.GetServiceTrafficEnvVars(ctx, p.cfg.ProjectID, p.cfg.Region, functionName)
	if err != nil {
		if !errors.Is(err, ErrCloudRunServiceNotFound) {
			return nil, fmt.Errorf("reading traffic-serving env vars: %w", err)
		}
		if len(fallback) == 0 {
			return nil, fmt.Errorf("reading traffic-serving env vars: Cloud Run service is absent and no last-known environment is available: %w", err)
		}
		envVars = fallback
	}
	if len(envVars) == 0 {
		return nil, fmt.Errorf("reading traffic-serving env vars: empty environment")
	}
	return envVars, nil
}

func mintDiscoveryFromEnvVars(uri string, envVars map[string]string) *MintDiscovery {
	result := &MintDiscovery{URL: uri}
	if envVars == nil {
		return result
	}
	if raw := envVars["ROLE_APP_IDS"]; raw != "" {
		var m map[string]string
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			log.Printf("warning: malformed ROLE_APP_IDS in mint function: %v", err)
		} else {
			result.RoleAppIDs = m
		}
	}
	if raw := envVars["PER_REPO_WIF_REPOS"]; raw != "" {
		for _, entry := range strings.Split(raw, ",") {
			entry = strings.TrimSpace(entry)
			if entry != "" {
				result.PerRepoWIFRepos = append(result.PerRepoWIFRepos, entry)
			}
		}
		sort.Strings(result.PerRepoWIFRepos)
	}
	return result
}

// GetFunctionURL returns the URL of the deployed mint function.
func (p *Provisioner) GetFunctionURL(ctx context.Context) (string, error) {
	d, err := p.DiscoverMint(ctx)
	if err != nil {
		return "", err
	}
	return d.URL, nil
}

// GetExistingRoleAppIDs reads ROLE_APP_IDS from the deployed mint function.
// Returns (nil, nil) if the function doesn't exist or has no ROLE_APP_IDS.
func (p *Provisioner) GetExistingRoleAppIDs(ctx context.Context) (map[string]string, error) {
	d, err := p.DiscoverMint(ctx)
	if err != nil {
		if errors.Is(err, ErrFunctionNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return d.RoleAppIDs, nil
}

// validateMintDeployMode rejects deploy runs that would convert a mint between
// public and tight mode. Same-mode redeploys are allowed.
func (p *Provisioner) validateMintDeployMode(envVars map[string]string) error {
	existingPublic := isPublicMintEnv(envVars)
	switch {
	case p.cfg.PublicMint && !existingPublic:
		return fmt.Errorf("cannot deploy public mint: existing mint is in tight mode (PER_REPO_WIF_REPOS does not contain *)")
	case !p.cfg.PublicMint && existingPublic:
		return fmt.Errorf("existing mint is in public mode (PER_REPO_WIF_REPOS=*); redeploy with --public")
	}
	return nil
}

// isTrafficMintPublic reports whether the traffic-serving revision has public
// mint mode. Per ADR-0078, public mode is expressed as PER_REPO_WIF_REPOS=*.
func (p *Provisioner) isTrafficMintPublic(ctx context.Context) (bool, error) {
	trafficEnvVars, err := p.gcpAPI.GetServiceTrafficEnvVars(ctx, p.cfg.ProjectID, p.cfg.Region, functionName)
	if err != nil {
		return false, fmt.Errorf("reading traffic-serving env vars: %w", err)
	}
	return isPublicMintEnv(trafficEnvVars), nil
}

// isPublicMintEnv reports whether the given env vars indicate public mint mode
// by checking PER_REPO_WIF_REPOS for the wildcard "*" entry (ADR-0078).
func isPublicMintEnv(envVars map[string]string) bool {
	for _, entry := range mintcore.SplitCSV(envVars["PER_REPO_WIF_REPOS"]) {
		if entry == "*" {
			return true
		}
	}
	return false
}

// verifyMintURL checks that the mint function in the configured project and
// region exists and is served at expectedURL, so per-repo registration never
// updates a different mint than the one the repo is configured to call.
func (p *Provisioner) verifyMintURL(ctx context.Context, expectedURL string) error {
	d, err := p.DiscoverMint(ctx)
	if err != nil {
		return fmt.Errorf("getting mint function: %w", err)
	}
	if d == nil || d.URL == "" {
		return fmt.Errorf("mint function %q not found in project %s region %s", functionName, p.cfg.ProjectID, p.cfg.Region)
	}
	if d.URL != expectedURL {
		return fmt.Errorf("mint URL mismatch: expected %q but function has %q", expectedURL, d.URL)
	}
	return nil
}

// RegisterPerRepoWIF adds a repo to the mint's PER_REPO_WIF_REPOS env var
// so the mint routes OIDC tokens from that repo to a dedicated WIF provider.
// Idempotent — skips repos already listed.
// Not safe for concurrent calls — run per-repo installs sequentially when
// sharing a mint.
func (p *Provisioner) RegisterPerRepoWIF(ctx context.Context, repo string) error {
	parts := strings.SplitN(repo, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return fmt.Errorf("repo must be in owner/repo format, got %q", repo)
	}
	if strings.Contains(repo, ",") {
		return fmt.Errorf("repo name cannot contain commas, got %q", repo)
	}

	trafficEnvVars, err := p.gcpAPI.GetServiceTrafficEnvVars(ctx, p.cfg.ProjectID, p.cfg.Region, functionName)
	if err != nil {
		return fmt.Errorf("reading traffic-serving env vars: %w", err)
	}

	if isPublicMintEnv(trafficEnvVars) {
		return fmt.Errorf("per-repo WIF registration is not supported when mint is in public mode (PER_REPO_WIF_REPOS=*)")
	}

	repo = strings.ToLower(repo)
	existing := trafficEnvVars["PER_REPO_WIF_REPOS"]
	for _, entry := range strings.Split(existing, ",") {
		if strings.ToLower(strings.TrimSpace(entry)) == repo {
			return nil
		}
	}

	updated := make(map[string]string, len(trafficEnvVars))
	for k, v := range trafficEnvVars {
		updated[k] = v
	}
	if existing == "" {
		updated["PER_REPO_WIF_REPOS"] = repo
	} else {
		updated["PER_REPO_WIF_REPOS"] = existing + "," + repo
	}

	rev, err := p.gcpAPI.UpdateServiceEnvVars(ctx, p.cfg.ProjectID, p.cfg.Region, functionName, updated)
	if err != nil {
		if rev != "" {
			return fmt.Errorf("updating PER_REPO_WIF_REPOS (revision %s created but traffic routing may have failed): %w", rev, err)
		}
		return fmt.Errorf("updating PER_REPO_WIF_REPOS: %w", err)
	}
	return nil
}

// Provision creates the GCP infrastructure for the token mint.
//
// When MintURL is empty, deploys the full mint infrastructure:
//  1. Look up project number
//  2. Create/verify service account
//  3. Create/verify WIF pool + provider (no org entry is added to a new
//     provider's condition, and an existing provider's condition is preserved)
//  4. Store all agent PEMs in Secret Manager
//  5. Grant SA access to all role secrets
//  6. Deploy Cloud Function
//  7. Register the repo for per-repo WIF when Repo is set
//  8. Return FULLSEND_MINT_URL
//
// No org-level Agent Platform grants are created or modified.
//
// When MintURL is set, reuses an existing mint:
//  1. Store all agent PEMs in Secret Manager
//  2. Return the provided MintURL
func (p *Provisioner) Provision(ctx context.Context) (map[string]string, error) {
	defer p.zeroPEMs()
	defer clear(p.cfg.Tracing.Headers)
	if p.cfg.MintURL != "" && p.cfg.Tracing.Endpoint != "" {
		return nil, fmt.Errorf("tracing requires deploying the mint function; it cannot be configured with an existing MintURL")
	}

	if len(p.cfg.GitHubOrgs) == 0 && !p.cfg.PublicMint {
		return nil, fmt.Errorf("at least one GitHub org is required")
	}
	seen := make(map[string]bool)
	for _, org := range p.cfg.GitHubOrgs {
		if !mintcore.GitHubOrgPattern.MatchString(org) || strings.Contains(org, "--") {
			return nil, fmt.Errorf("invalid GitHub org name: %q", org)
		}
		lower := strings.ToLower(org)
		if seen[lower] {
			return nil, fmt.Errorf("duplicate GitHub org after normalization: %q", org)
		}
		seen[lower] = true
	}
	for role := range p.cfg.AgentPEMs {
		if !mintcore.RolePattern.MatchString(role) {
			return nil, fmt.Errorf("invalid role name %q: must match %s", role, mintcore.RolePattern.String())
		}
	}
	for role := range p.cfg.AgentAppIDs {
		if !mintcore.RolePattern.MatchString(role) {
			return nil, fmt.Errorf("invalid role name %q: must match %s", role, mintcore.RolePattern.String())
		}
	}

	if p.cfg.MintURL != "" {
		return p.provisionWithExistingMint(ctx)
	}
	return p.provisionSelfManaged(ctx)
}

// provisionWithExistingMint handles PEM storage and per-repo WIF
// registration for an existing mint. Used directly when MintURL is set and
// when auto-routed from provisionSelfManaged.
func (p *Provisioner) provisionWithExistingMint(ctx context.Context) (map[string]string, error) {
	if p.cfg.ProjectID == "" {
		return nil, fmt.Errorf("GCP project ID is required for PEM storage")
	}
	if !gcpProjectIDPattern.MatchString(p.cfg.ProjectID) {
		return nil, fmt.Errorf("invalid GCP project ID: %q", p.cfg.ProjectID)
	}

	parsedURL, err := url.Parse(p.cfg.MintURL)
	if err != nil {
		return nil, fmt.Errorf("MintURL %q must be mint.fullsend.sh or a Cloud Run URL (.run.app or .cloudfunctions.net)", p.cfg.MintURL)
	}
	host := parsedURL.Hostname()
	if parsedURL.Scheme != "https" ||
		(!strings.EqualFold(host, "mint.fullsend.sh") &&
			!strings.HasSuffix(host, ".run.app") &&
			!strings.HasSuffix(host, ".cloudfunctions.net")) {
		return nil, fmt.Errorf("MintURL %q must be mint.fullsend.sh or a Cloud Run URL (.run.app or .cloudfunctions.net)", p.cfg.MintURL)
	}

	// Store new PEMs once per role (shared across orgs on the mint).
	for _, role := range sortedByteMapKeys(p.cfg.AgentPEMs) {
		if err := p.StoreAgentPEM(ctx, role, p.cfg.AgentPEMs[role]); err != nil {
			return nil, fmt.Errorf("storing PEM for role %s: %w", role, err)
		}
	}

	// Verify secrets exist for roles without fresh PEMs (re-install).
	for _, role := range maputil.SortedKeys(p.cfg.AgentAppIDs) {
		if _, hasPEM := p.cfg.AgentPEMs[role]; hasPEM {
			continue
		}
		sid := secretID(role)
		if err := p.gcpAPI.GetSecret(ctx, p.cfg.ProjectID, sid); err != nil {
			if errors.Is(err, ErrSecretNotFound) {
				return nil, fmt.Errorf("role %q has no PEM and secret %s not found in project %s",
					role, sid, p.cfg.ProjectID)
			}
			return nil, fmt.Errorf("checking secret %s for role %q: %w", sid, role, err)
		}
	}

	// Confirm the mint in this project serves MintURL before registering
	// the repo, so PER_REPO_WIF_REPOS is never updated on a different mint
	// than the one the repo is configured to call.
	if err := p.verifyMintURL(ctx, p.cfg.MintURL); err != nil {
		return nil, err
	}

	// Per-repo WIF registration — when cfg.Repo is set (not used in public mint mode).
	if p.cfg.Repo != "" {
		publicMint, err := p.isTrafficMintPublic(ctx)
		if err != nil {
			return nil, err
		}
		if !publicMint {
			if err := p.RegisterPerRepoWIF(ctx, p.cfg.Repo); err != nil {
				return nil, fmt.Errorf("registering per-repo WIF: %w", err)
			}
		}
	}

	return map[string]string{
		"FULLSEND_MINT_URL": p.cfg.MintURL,
	}, nil
}

// reconcileExistingMintRoleAppIDs applies requested App ID changes to the
// traffic-serving revision without uploading or rebuilding function source.
// This keeps no-code-deploy and skip-deploy runs consistent with fresh deploys.
func (p *Provisioner) reconcileExistingMintRoleAppIDs(ctx context.Context) error {
	if len(p.cfg.AgentAppIDs) == 0 {
		return nil
	}

	envVars, err := p.gcpAPI.GetServiceTrafficEnvVars(ctx, p.cfg.ProjectID, p.cfg.Region, functionName)
	if err != nil {
		return fmt.Errorf("reading traffic-serving env vars for App ID reconciliation: %w", err)
	}
	updated := make(map[string]string, len(envVars)+2)
	for key, value := range envVars {
		updated[key] = value
	}

	merged, err := mergeRoleAppIDsJSON(updated["ROLE_APP_IDS"], p.cfg.AgentAppIDs)
	if err != nil {
		return fmt.Errorf("merging ROLE_APP_IDS: %w", err)
	}
	updated["ROLE_APP_IDS"] = merged
	updated["ALLOWED_ROLES"] = deriveAllowedRoles(merged)
	if updated["ROLE_APP_IDS"] == envVars["ROLE_APP_IDS"] && updated["ALLOWED_ROLES"] == envVars["ALLOWED_ROLES"] {
		return nil
	}

	revisionInfo, err := p.gcpAPI.GetServiceRevisionInfo(ctx, p.cfg.ProjectID, p.cfg.Region, functionName)
	if err != nil {
		return fmt.Errorf("reading service revisions for App ID reconciliation: %w", err)
	}
	if revisionInfo == nil || revisionInfo.TemplateImage == "" || revisionInfo.TrafficImage == "" {
		return fmt.Errorf("refusing App ID reconciliation: could not confirm template and traffic-serving images")
	}
	if revisionInfo.TemplateImage != revisionInfo.TrafficImage {
		return fmt.Errorf("refusing App ID reconciliation: template image differs from traffic-serving image")
	}

	revision, err := p.gcpAPI.UpdateServiceEnvVars(ctx, p.cfg.ProjectID, p.cfg.Region, functionName, updated)
	if err != nil {
		if revision != "" {
			return fmt.Errorf("updating mint App IDs (revision %s created but traffic routing may have failed): %w", revision, err)
		}
		return fmt.Errorf("updating mint App IDs: %w", err)
	}
	return nil
}

// provisionSelfManaged deploys the full mint infrastructure.
func (p *Provisioner) provisionSelfManaged(ctx context.Context) (map[string]string, error) {
	if p.cfg.ProjectID == "" {
		return nil, fmt.Errorf("GCP project ID is required")
	}
	if !gcpProjectIDPattern.MatchString(p.cfg.ProjectID) {
		return nil, fmt.Errorf("invalid GCP project ID: %q", p.cfg.ProjectID)
	}
	if !gcpRegionPattern.MatchString(p.cfg.Region) {
		return nil, fmt.Errorf("invalid GCP region: %q", p.cfg.Region)
	}
	if len(p.cfg.AgentAppIDs) == 0 && !onlyPlaceholderOrgs(p.cfg.GitHubOrgs) && !p.cfg.PublicMint {
		return nil, fmt.Errorf("at least one agent App ID is required")
	}
	for role := range p.cfg.AgentPEMs {
		if _, ok := p.cfg.AgentAppIDs[role]; !ok {
			return nil, fmt.Errorf("role %q has a PEM but no corresponding App ID", role)
		}
	}
	if err := p.validateTracing(); err != nil {
		return nil, err
	}
	if p.cfg.Tracing.Endpoint != "" && p.cfg.DeployMode == DeploySkip {
		return nil, fmt.Errorf("tracing cannot be configured with --skip-mint-deploy: the endpoint is stamped into the function source")
	}
	// Each deploy with collector headers gets its own secret ID, stamped
	// into the source. The ID changes the source hash, so a retry after a
	// partial failure always redeploys.
	headersSecret := ""
	if p.cfg.Tracing.Headers != nil {
		id, idErr := NewTraceHeadersSecretID()
		if idErr != nil {
			return nil, idErr
		}
		headersSecret = id
	}
	stamp := p.tracingStamp(headersSecret)

	// Check existing function state before infrastructure setup.
	existing, err := p.gcpAPI.GetFunction(ctx, p.cfg.ProjectID, p.cfg.Region, functionName)
	if err != nil {
		return nil, fmt.Errorf("checking existing function: %w", err)
	}

	// --skip-mint-deploy requires an existing active function with a usable
	// URL. Check this before infrastructure changes or source preparation.
	if existing == nil && p.cfg.DeployMode == DeploySkip {
		return nil, fmt.Errorf("function %s not found — cannot use --skip-mint-deploy without an existing deployment", functionName)
	}
	if existing != nil && p.cfg.DeployMode == DeploySkip {
		if existing.State != "ACTIVE" {
			return nil, fmt.Errorf("mint function exists but is in %s state; cannot proceed with --skip-mint-deploy", existing.State)
		}
		if existing.URI == "" {
			return nil, fmt.Errorf("mint function exists but has no URI; cannot proceed with --skip-mint-deploy")
		}
	}

	var existingTrafficEnvVars map[string]string
	if existing != nil {
		var fallbackEnvVars map[string]string
		if existing.State != "ACTIVE" {
			fallbackEnvVars = existing.EnvVars
		}
		existingTrafficEnvVars, err = p.readTrafficServingEnvVars(ctx, fallbackEnvVars)
		if err != nil {
			return nil, err
		}
		if err := p.validateMintDeployMode(existingTrafficEnvVars); err != nil {
			return nil, err
		}
	}

	// Step 1: Create/verify service account.
	if err := p.gcpAPI.CreateServiceAccount(ctx, p.cfg.ProjectID, saName, "Fullsend token mint Cloud Function"); err != nil {
		return nil, fmt.Errorf("creating service account: %w", err)
	}

	// Step 2: Create/verify the WIF pool + shared provider. Mint deployment
	// never adds the installing owner to the provider condition and never
	// grants org-level Agent Platform access; existing provider state is
	// preserved as-is. Per-repo callers authenticate through per-repo
	// providers registered via PER_REPO_WIF_REPOS.
	wifResult, err := p.ensureMintWIFPoolAndProvider(ctx)
	if err != nil {
		return nil, err
	}
	projectNumber := wifResult.projectNumber

	// Store collector headers in this deploy's own secret before any code
	// deploy so new instances find them at cold start. The stamped secret
	// ID is part of the source hash, so the function is always redeployed
	// to pick them up.
	if headersSecret != "" {
		if err := p.storeTraceHeaders(ctx, headersSecret); err != nil {
			return nil, err
		}
	}

	// Determine if code deployment is needed. When the function already
	// exists and is active with the same source hash, skip the code deploy
	// path and use the lightweight provisionWithExistingMint for PEM storage
	// and per-repo WIF registration. WIF infrastructure above always runs
	// regardless.
	needsDeploy := true
	var earlySourceZip []byte

	if existing != nil && existing.URI != "" {

		if existing.State == "ACTIVE" {
			// Cloud Run is the serving source of truth. Cloud Functions metadata
			// can lag behind direct env-var updates, so use serving env vars for
			// both source-hash comparison and preserving configuration on redeploy.
			switch {
			case p.cfg.DeployMode == DeploySkip:
				needsDeploy = false
			case p.cfg.FunctionSourceDir == "" && p.cfg.Tracing.Endpoint == "":
				// No source to compare. A tracing deploy must still
				// compare the stamped source, so it falls through to
				// the default case (embedded source).
				needsDeploy = false
			default: // DeployAuto
				earlySourceZip, err = bundleFunctionSource(p.cfg.FunctionSourceDir, p.cfg.Version, p.cfg.Commit, p.cfg.StatusGitHub, stamp)
				if err != nil {
					return nil, fmt.Errorf("validating function source: %w", err)
				}
				needsDeploy = existingTrafficEnvVars["FULLSEND_SOURCE_HASH"] != sha256Hex(earlySourceZip)
			}

			if !needsDeploy {
				if err := p.gcpAPI.SetCloudRunInvoker(ctx, p.cfg.ProjectID, p.cfg.Region, functionName); err != nil {
					return nil, fmt.Errorf("setting function invoker policy: %w", err)
				}
				p.cfg.MintURL = existing.URI
				vars, err := p.provisionWithExistingMint(ctx)
				if err != nil {
					return nil, err
				}
				if err := p.reconcileExistingMintRoleAppIDs(ctx); err != nil {
					return nil, err
				}
				return vars, nil
			}
		}
	}

	// Code deployment path — bundle source.
	if earlySourceZip == nil {
		earlySourceZip, err = bundleFunctionSource(p.cfg.FunctionSourceDir, p.cfg.Version, p.cfg.Commit, p.cfg.StatusGitHub, stamp)
		if err != nil {
			return nil, fmt.Errorf("validating function source: %w", err)
		}
	}

	// Step 5a: Store new agent PEMs once per role.
	for _, role := range sortedByteMapKeys(p.cfg.AgentPEMs) {
		if err := p.StoreAgentPEM(ctx, role, p.cfg.AgentPEMs[role]); err != nil {
			return nil, fmt.Errorf("storing PEM for role %s: %w", role, err)
		}
	}

	// Step 5b: Verify secrets exist for roles without PEMs (re-install).
	for _, role := range maputil.SortedKeys(p.cfg.AgentAppIDs) {
		if _, hasPEM := p.cfg.AgentPEMs[role]; hasPEM {
			continue
		}
		sid := secretID(role)
		if err := p.gcpAPI.GetSecret(ctx, p.cfg.ProjectID, sid); err != nil {
			if errors.Is(err, ErrSecretNotFound) {
				return nil, fmt.Errorf("role %q has no PEM and secret %s not found in project %s",
					role, sid, p.cfg.ProjectID)
			}
			return nil, fmt.Errorf("checking secret %s for role %q: %w", sid, role, err)
		}
	}

	// Step 6: Build env vars and deploy Cloud Function.
	roleAppIDsJSON, err := marshalRoleAppIDs(p.cfg.AgentAppIDs)
	if err != nil {
		return nil, fmt.Errorf("marshaling role app IDs: %w", err)
	}

	envVars := map[string]string{
		"GCP_PROJECT_NUMBER": projectNumber,
		"WIF_POOL_NAME":      p.cfg.WIFPoolName,
		"WIF_PROVIDER_NAME":  p.cfg.WIFProvider,
		"ROLE_APP_IDS":       roleAppIDsJSON,
	}
	if p.cfg.PublicMint {
		envVars["PER_REPO_WIF_REPOS"] = "*"
	}

	// Step 6b: Code deployment — only when source hash changes.
	sourceZip := earlySourceZip
	sourceHash := sha256Hex(sourceZip)

	if existing == nil && p.cfg.DeployMode != DeploySkip {
		// First deploy: CreateFunction with the full set of env vars.
		// Mint's init() fatals on missing env vars, so we must set them all at once.
		envVars["ALLOWED_ROLES"] = deriveAllowedRoles(envVars["ROLE_APP_IDS"])
		if envVars["ALLOWED_WORKFLOW_FILES"] == "" {
			envVars["ALLOWED_WORKFLOW_FILES"] = "*"
		}
		envVars["FULLSEND_SOURCE_HASH"] = sourceHash

		storageSource, err := p.gcpAPI.UploadFunctionSource(ctx, p.cfg.ProjectID, p.cfg.Region, sourceZip)
		if err != nil {
			return nil, fmt.Errorf("uploading function source: %w", err)
		}

		saEmail := MintServiceAccountEmail(p.cfg.ProjectID)
		fnCfg := FunctionConfig{
			ServiceAccount: saEmail,
			EnvVars:        envVars,
			StorageSource:  storageSource,
			EntryPoint:     "ServeHTTP",
			Runtime:        "go126",
		}

		opName, err := p.gcpAPI.CreateFunction(ctx, p.cfg.ProjectID, p.cfg.Region, functionName, fnCfg)
		if err != nil {
			return nil, fmt.Errorf("deploying function: %w", err)
		}
		if err := p.gcpAPI.WaitForOperation(ctx, opName); err != nil {
			return nil, fmt.Errorf("waiting for function deployment: %w", err)
		}

		existing, err = p.gcpAPI.GetFunction(ctx, p.cfg.ProjectID, p.cfg.Region, functionName)
		if err != nil {
			return nil, fmt.Errorf("querying function URL: %w", err)
		}
		if existing == nil || existing.URI == "" {
			return nil, fmt.Errorf("function %s deployed but not found or has no URI", functionName)
		}
	} else if needsDeploy {
		// Code changed: start from existing env vars (preserves
		// PER_REPO_WIF_REPOS, ROLE_APP_IDS, etc.), then override
		// infrastructure keys with current config values.
		deployEnvVars := make(map[string]string, len(existingTrafficEnvVars)+6)
		for k, v := range existingTrafficEnvVars {
			deployEnvVars[k] = v
		}
		for _, k := range []string{"GCP_PROJECT_NUMBER", "WIF_POOL_NAME", "WIF_PROVIDER_NAME"} {
			if v, ok := envVars[k]; ok {
				deployEnvVars[k] = v
			}
		}
		if len(p.cfg.AgentAppIDs) > 0 {
			merged, mergeErr := mergeRoleAppIDsJSON(deployEnvVars["ROLE_APP_IDS"], p.cfg.AgentAppIDs)
			if mergeErr != nil {
				return nil, fmt.Errorf("merging role app IDs: %w", mergeErr)
			}
			deployEnvVars["ROLE_APP_IDS"] = merged
		}
		deployEnvVars["ALLOWED_ROLES"] = deriveAllowedRoles(deployEnvVars["ROLE_APP_IDS"])
		if deployEnvVars["ALLOWED_WORKFLOW_FILES"] == "" {
			deployEnvVars["ALLOWED_WORKFLOW_FILES"] = "*"
		}
		deployEnvVars["FULLSEND_SOURCE_HASH"] = sourceHash

		storageSource, err := p.gcpAPI.UploadFunctionSource(ctx, p.cfg.ProjectID, p.cfg.Region, sourceZip)
		if err != nil {
			return nil, fmt.Errorf("uploading function source: %w", err)
		}

		saEmail := MintServiceAccountEmail(p.cfg.ProjectID)
		fnCfg := FunctionConfig{
			ServiceAccount: saEmail,
			EnvVars:        deployEnvVars,
			StorageSource:  storageSource,
			EntryPoint:     "ServeHTTP",
			Runtime:        "go126",
		}

		opName, err := p.gcpAPI.UpdateFunction(ctx, p.cfg.ProjectID, p.cfg.Region, functionName, fnCfg)
		if err != nil {
			return nil, fmt.Errorf("updating function: %w", err)
		}
		if err := p.gcpAPI.WaitForOperation(ctx, opName); err != nil {
			return nil, fmt.Errorf("waiting for function deployment: %w", err)
		}

		existing, err = p.gcpAPI.GetFunction(ctx, p.cfg.ProjectID, p.cfg.Region, functionName)
		if err != nil {
			return nil, fmt.Errorf("querying function URL: %w", err)
		}
		if existing == nil || existing.URI == "" {
			return nil, fmt.Errorf("function %s deployed but not found or has no URI", functionName)
		}
	}

	if existing == nil || existing.URI == "" {
		return nil, fmt.Errorf("function %s not found or has no URI", functionName)
	}
	mintURL := existing.URI

	if p.cfg.Repo != "" {
		publicMint, err := p.isTrafficMintPublic(ctx)
		if err != nil {
			return nil, err
		}
		if !publicMint {
			if err := p.RegisterPerRepoWIF(ctx, p.cfg.Repo); err != nil {
				return nil, fmt.Errorf("registering per-repo WIF: %w", err)
			}
		}
	}

	parsedURL, err := url.Parse(mintURL)
	if err != nil {
		return nil, fmt.Errorf("function URL %q is not a valid Cloud Run URL", mintURL)
	}
	host := parsedURL.Hostname()
	if parsedURL.Scheme != "https" ||
		(!strings.EqualFold(host, "mint.fullsend.sh") &&
			!strings.HasSuffix(host, ".run.app") &&
			!strings.HasSuffix(host, ".cloudfunctions.net")) {
		return nil, fmt.Errorf("function URL %q is not a valid Cloud Run URL", mintURL)
	}

	if err := p.gcpAPI.SetCloudRunInvoker(ctx, p.cfg.ProjectID, p.cfg.Region, functionName); err != nil {
		return nil, fmt.Errorf("setting function invoker policy: %w", err)
	}

	if err := p.waitForReady(ctx, mintURL); err != nil {
		return nil, fmt.Errorf("waiting for function readiness: %w", err)
	}

	return map[string]string{
		"FULLSEND_MINT_URL": mintURL,
	}, nil
}

// removeRoleFromAppIDsJSON removes a role-only key from ROLE_APP_IDS JSON.
// Legacy org/role keys are preserved.
func removeRoleFromAppIDsJSON(existingJSON, role string) (string, error) {
	prevMap := make(map[string]string)
	if existingJSON != "" {
		if err := json.Unmarshal([]byte(existingJSON), &prevMap); err != nil {
			return "", err
		}
	}
	delete(prevMap, role)
	merged, err := json.Marshal(prevMap)
	if err != nil {
		return "", err
	}
	return string(merged), nil
}

// mergeRoleAppIDsJSON merges role-only app IDs into existing ROLE_APP_IDS JSON.
// Legacy org/role keys in the existing map are preserved for migration windows.
func mergeRoleAppIDsJSON(existingJSON string, newIDs map[string]string) (string, error) {
	prevMap := make(map[string]string)
	if existingJSON != "" {
		if err := json.Unmarshal([]byte(existingJSON), &prevMap); err != nil {
			return "", err
		}
	}
	for role, appID := range newIDs {
		prevMap[role] = appID
	}
	merged, err := json.Marshal(prevMap)
	if err != nil {
		return "", err
	}
	return string(merged), nil
}

func marshalRoleAppIDs(ids map[string]string) (string, error) {
	if len(ids) == 0 {
		return "{}", nil
	}
	b, err := json.Marshal(ids)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func onlyPlaceholderOrgs(orgs []string) bool {
	if len(orgs) == 0 {
		return false
	}
	for _, org := range orgs {
		if org != PlaceholderOrg {
			return false
		}
	}
	return true
}

// deriveAllowedRoles extracts unique role names from role-only ROLE_APP_IDS
// keys. Legacy org/role keys are ignored.
func deriveAllowedRoles(roleAppIDsJSON string) string {
	var m map[string]string
	if err := json.Unmarshal([]byte(roleAppIDsJSON), &m); err != nil {
		return ""
	}
	roleSet := make(map[string]bool)
	for key := range mintcore.RoleOnlyAppIDs(m) {
		roleSet[key] = true
	}
	roles := make([]string, 0, len(roleSet))
	for role := range roleSet {
		roles = append(roles, role)
	}
	sort.Strings(roles)
	return strings.Join(roles, ",")
}

// PlaceholderOrg is the deploy-time placeholder used in the WIF condition
// before any real orgs are added. Must pass mintcore.GitHubOrgPattern
// validation (used by Provision), but should not collide with any real
// GitHub org. The CLI rejects this value at enrollment time.
const PlaceholderOrg = "x0fullsend0placeholder"

// buildAttributeCondition constructs a WIF CEL condition scoped to the
// organization level via repository_owner. This allows any repo in the
// org to authenticate — the mint's prevalidateOIDCToken already validates
// org membership, allowed workflow files, and workflow ref prefixes.
func buildAttributeCondition(orgs []string) string {
	if len(orgs) == 1 {
		return fmt.Sprintf("assertion.repository_owner == '%s'", orgs[0])
	}
	quoted := make([]string, len(orgs))
	for i, org := range orgs {
		quoted[i] = fmt.Sprintf("'%s'", org)
	}
	return fmt.Sprintf("assertion.repository_owner in [%s]", strings.Join(quoted, ", "))
}

// publicAttributeCondition is the permissive WIF CEL for public mint mode.
const publicAttributeCondition = "assertion.repository_owner != ''"

func buildPublicAttributeCondition() string {
	return publicAttributeCondition
}

func isPublicAttributeCondition(condition string) bool {
	return strings.TrimSpace(condition) == publicAttributeCondition
}

const fullsendRepoSuffix = "/.fullsend"

// parseConditionOrgs extracts GitHub org names from a WIF attribute condition.
// Supports both the current org-scoped ("assertion.repository_owner == 'org'")
// and legacy repo-scoped ("assertion.repository == 'org/.fullsend'") formats.
//
// The parser splits on single quotes and filters with mintcore.GitHubOrgPattern, so it
// assumes conditions contain only org names as quoted values. If conditions are
// ever extended with additional CEL clauses containing non-org quoted values,
// this parser must be updated to avoid false-positive extraction.
func parseConditionOrgs(condition string) []string {
	var orgs []string
	for _, part := range strings.Split(condition, "'") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if strings.HasSuffix(part, fullsendRepoSuffix) {
			org := strings.TrimSuffix(part, fullsendRepoSuffix)
			if mintcore.GitHubOrgPattern.MatchString(org) {
				orgs = append(orgs, org)
			}
		} else if mintcore.GitHubOrgPattern.MatchString(part) {
			orgs = append(orgs, part)
		}
	}
	return orgs
}

type wifMergeResult struct {
	projectNumber string
}

// ensureWIFPoolAndProvider creates or updates the WIF pool and provider,
// merging the installing orgs with any existing orgs in the provider's
// attribute condition.
//
// WARNING: read-modify-write without locking — concurrent installs
// targeting the same WIF provider can race, causing one update to
// overwrite the other. Run installs sequentially when sharing a WIF
// provider, or accept that a lost update will be corrected on the next run.
func (p *Provisioner) ensureWIFPoolAndProvider(ctx context.Context, installingOrgs []string) (*wifMergeResult, error) {
	projectNumber, err := p.gcpAPI.GetProjectNumber(ctx, p.cfg.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("getting project number: %w", err)
	}

	if err := p.gcpAPI.CreateWIFPool(ctx, projectNumber, p.cfg.WIFPoolName, "Fullsend GitHub OIDC Pool"); err != nil {
		return nil, fmt.Errorf("creating WIF pool: %w", err)
	}

	var allOrgs []string
	var attrCondition string
	if p.cfg.PublicMint {
		allOrgs = []string{PlaceholderOrg}
		attrCondition = buildPublicAttributeCondition()
	} else {
		allOrgs = make([]string, len(installingOrgs))
		copy(allOrgs, installingOrgs)
	}
	existingProvider, getErr := p.gcpAPI.GetWIFProvider(ctx, projectNumber, p.cfg.WIFPoolName, p.cfg.WIFProvider)
	if getErr != nil {
		// A non-nil error means "unknown state" — proceeding would risk
		// overwriting existing orgs (the exact clobber this helper prevents).
		// Note: GetWIFProvider returns (nil, nil) for 404 (provider does not
		// exist yet), so a non-nil error is always a real failure.
		return nil, fmt.Errorf("reading existing WIF provider for merge: %w", getErr)
	}
	if !p.cfg.PublicMint {
		if existingProvider != nil {
			existingOrgs := parseConditionOrgs(existingProvider.AttributeCondition)
			// Case-insensitive dedup: use lowered key, preserve canonical case.
			// Installing orgs take precedence over existing ones when casing differs.
			merged := make(map[string]string)
			for _, org := range existingOrgs {
				if org != PlaceholderOrg {
					merged[strings.ToLower(org)] = org
				}
			}
			for _, org := range allOrgs {
				if org != PlaceholderOrg {
					merged[strings.ToLower(org)] = org
				}
			}
			allOrgs = make([]string, 0, len(merged))
			for _, org := range merged {
				allOrgs = append(allOrgs, org)
			}
			if len(allOrgs) == 0 {
				allOrgs = []string{PlaceholderOrg}
			}
		}
		sort.Strings(allOrgs)
		attrCondition = buildAttributeCondition(allOrgs)
	}
	audiences := []string{mintconsts.OIDCAudience, iamAudience(projectNumber, p.cfg.WIFPoolName, p.cfg.WIFProvider)}
	if err := p.gcpAPI.CreateWIFProvider(ctx, projectNumber, p.cfg.WIFPoolName, p.cfg.WIFProvider, OIDCProviderConfig{
		IssuerURI:          oidcIssuer,
		AttributeCondition: attrCondition,
		AllowedAudiences:   audiences,
	}); err != nil {
		return nil, fmt.Errorf("creating WIF provider: %w", err)
	}

	return &wifMergeResult{projectNumber: projectNumber}, nil
}

// ensureMintWIFPoolAndProvider creates or verifies the WIF pool and the shared
// provider for mint deployment without writing org-scoped state:
//   - A newly created provider gets the placeholder-only condition; the
//     installing owner is not added.
//   - An existing provider keeps its attribute condition exactly as-is
//     (including any legacy org entries). It is still re-applied so audiences
//     and enabled state converge. An empty or whitespace-only existing
//     condition is replaced with the placeholder-only condition.
//   - Public mint mode keeps its permissive condition.
//
// Org-scoped inference WIF goes through ensureWIFPoolAndProvider instead.
func (p *Provisioner) ensureMintWIFPoolAndProvider(ctx context.Context) (*wifMergeResult, error) {
	projectNumber, err := p.gcpAPI.GetProjectNumber(ctx, p.cfg.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("getting project number: %w", err)
	}

	if err := p.gcpAPI.CreateWIFPool(ctx, projectNumber, p.cfg.WIFPoolName, "Fullsend GitHub OIDC Pool"); err != nil {
		return nil, fmt.Errorf("creating WIF pool: %w", err)
	}

	existingProvider, getErr := p.gcpAPI.GetWIFProvider(ctx, projectNumber, p.cfg.WIFPoolName, p.cfg.WIFProvider)
	if getErr != nil {
		// A non-nil error means "unknown state" — proceeding could overwrite
		// existing provider state. GetWIFProvider returns (nil, nil) for 404.
		return nil, fmt.Errorf("reading existing WIF provider: %w", getErr)
	}

	var attrCondition string
	switch {
	case p.cfg.PublicMint:
		attrCondition = buildPublicAttributeCondition()
	case existingProvider != nil && strings.TrimSpace(existingProvider.AttributeCondition) != "":
		attrCondition = existingProvider.AttributeCondition
	default:
		// New provider, or an existing one whose condition was emptied out of
		// band: fall back to the placeholder-only condition rather than
		// re-applying an empty (permissive) condition.
		attrCondition = buildAttributeCondition([]string{PlaceholderOrg})
	}

	audiences := []string{mintconsts.OIDCAudience, iamAudience(projectNumber, p.cfg.WIFPoolName, p.cfg.WIFProvider)}
	if err := p.gcpAPI.CreateWIFProvider(ctx, projectNumber, p.cfg.WIFPoolName, p.cfg.WIFProvider, OIDCProviderConfig{
		IssuerURI:          oidcIssuer,
		AttributeCondition: attrCondition,
		AllowedAudiences:   audiences,
	}); err != nil {
		return nil, fmt.Errorf("creating WIF provider: %w", err)
	}

	return &wifMergeResult{projectNumber: projectNumber}, nil
}

func (p *Provisioner) grantOrgVertexAIAccessWithNumber(ctx context.Context, projectNumber, org string) error {
	principal := fmt.Sprintf("principalSet://iam.googleapis.com/projects/%s/locations/global/workloadIdentityPools/%s/attribute.repository/%s/.fullsend",
		projectNumber, p.cfg.WIFPoolName, org)
	if err := p.gcpAPI.SetProjectIAMBinding(ctx, p.cfg.ProjectID, principal, "roles/aiplatform.user"); err != nil {
		return fmt.Errorf("granting Agent Platform access for org %s: %w", org, err)
	}
	return nil
}

// RepoVertexAIPrincipal returns the principalSet that repo-scoped inference
// provisioning grants roles/aiplatform.user to.
func RepoVertexAIPrincipal(projectNumber, pool, repo string) string {
	return fmt.Sprintf("principalSet://iam.googleapis.com/projects/%s/locations/global/workloadIdentityPools/%s/attribute.repository/%s",
		projectNumber, pool, repo)
}

func (p *Provisioner) grantRepoVertexAIAccessWithNumber(ctx context.Context, projectNumber, repo string) error {
	principal := RepoVertexAIPrincipal(projectNumber, p.cfg.WIFPoolName, repo)
	if err := p.gcpAPI.SetProjectIAMBinding(ctx, p.cfg.ProjectID, principal, "roles/aiplatform.user"); err != nil {
		return fmt.Errorf("granting Agent Platform access for repo %s: %w", repo, err)
	}
	return nil
}

// RepoDeprovisionResult reports what DeprovisionRepoWIF did.
type RepoDeprovisionResult struct {
	// ProviderID is the repo's dedicated WIF provider that was deleted.
	ProviderID string
	// Principal is the repo's roles/aiplatform.user principalSet.
	Principal string
	// RetainedBy lists remaining providers in the pool whose attribute
	// condition may still need the repo's binding (see conditionCoversRepo).
	// When non-empty the IAM binding was left in place.
	RetainedBy []string
	// BindingRemoved reports whether the IAM binding was found and removed.
	// It is false when the binding was retained or was already absent.
	BindingRemoved bool
}

// DeprovisionRepoWIF tears down repo-scoped inference WIF access: it deletes
// the repo's dedicated provider, then revokes roles/aiplatform.user from the
// repo's principalSet unless another provider in the pool may still need it
// (see conditionCoversRepo).
//
// WARNING: the coverage check and the IAM update are not atomic; a provider
// created concurrently for the same repo may lose its binding.
func (p *Provisioner) DeprovisionRepoWIF(ctx context.Context, repo string) (*RepoDeprovisionResult, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" {
		return nil, fmt.Errorf("invalid repo %q: expected owner/repo", repo)
	}

	projectNumber, err := p.gcpAPI.GetProjectNumber(ctx, p.cfg.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("getting project number: %w", err)
	}

	result := &RepoDeprovisionResult{
		ProviderID: mintcore.BuildRepoProviderID(owner, name),
		Principal:  RepoVertexAIPrincipal(projectNumber, p.cfg.WIFPoolName, repo),
	}

	if err := p.gcpAPI.DeleteWIFProvider(ctx, projectNumber, p.cfg.WIFPoolName, result.ProviderID); err != nil {
		return nil, fmt.Errorf("deleting WIF provider: %w", err)
	}

	providers, err := p.gcpAPI.ListWIFProviders(ctx, projectNumber, p.cfg.WIFPoolName)
	if err != nil {
		return result, fmt.Errorf("listing remaining WIF providers (IAM binding not revoked): %w", err)
	}
	for _, prov := range providers {
		if prov.ProviderID == result.ProviderID || prov.State == "DELETED" {
			continue
		}
		if conditionCoversRepo(prov.AttributeCondition, owner, repo) {
			result.RetainedBy = append(result.RetainedBy, prov.ProviderID)
		}
	}
	if len(result.RetainedBy) > 0 {
		return result, nil
	}

	removed, err := p.gcpAPI.RemoveProjectIAMBinding(ctx, p.cfg.ProjectID, result.Principal, "roles/aiplatform.user")
	if err != nil {
		return result, fmt.Errorf("revoking Agent Platform access for repo %s: %w", repo, err)
	}
	result.BindingRemoved = removed
	return result, nil
}

// Condition shapes whose exclusion of a repo can be proven. Each is matched
// against the whole condition; anything else is treated as possibly covering.
var (
	// assertion.repository == 'owner/repo'
	repoEqualsCondition = regexp.MustCompile(`^assertion\.repository\s*==\s*(?:'([^']*)'|"([^"]*)")$`)
	// assertion.repository_owner == 'owner'
	ownerEqualsCondition = regexp.MustCompile(`^assertion\.repository_owner\s*==\s*(?:'([^']*)'|"([^"]*)")$`)
	// assertion.repository_owner in ['a', "b"]
	ownerInCondition = regexp.MustCompile(`^assertion\.repository_owner\s+in\s*\[(.*)\]$`)
	// one quoted string literal inside a list
	quotedLiteral = regexp.MustCompile(`'([^']*)'|"([^"]*)"`)
	// a list body consisting only of comma-separated quoted literals
	quotedListBody = regexp.MustCompile(`^\s*(?:(?:'[^']*'|"[^"]*")\s*(?:,\s*(?:'[^']*'|"[^"]*")\s*)*)?$`)
)

// conditionCoversRepo reports whether a remaining WIF provider may still need
// the repo's roles/aiplatform.user binding (the principalSet
// attribute.repository/<owner/repo>). It returns false only when the
// condition is one of a small set of recognized forms that provably does not:
//
//   - An exact repository equality or repository_owner equality/list that
//     does not name the repo or its owner.
//   - An org-level condition (repository_owner equality or list naming the
//     owner, or the public-mint not-equal-empty form) when the repo
//     is not <owner>/.fullsend. Org and public-mint provisioning grant
//     Vertex access to attribute.repository/<org>/.fullsend only, so those
//     providers do not rely on another repo's own binding. Retaining it
//     would leave the deprovisioned repo with Vertex access. For the
//     <owner>/.fullsend repo the principal is the org grant itself, so it is
//     kept while an org-level provider still covers the owner.
//
// A repository equality naming the repo always retains the binding (another
// provider for the same repo). Every other condition — empty, constant true,
// prefix or numeric-owner matches, or any unrecognized CEL — is treated as
// covering the repo, which keeps the IAM binding. A condition containing a
// backslash may use CEL escape sequences that make a literal differ from its
// raw text, so it is also treated as covering. Matching is case-insensitive.
func conditionCoversRepo(condition, owner, repo string) bool {
	c := strings.TrimSpace(condition)
	if strings.Contains(c, `\`) {
		return true
	}
	// Org-level grants target <org>/.fullsend, which is the only repo whose
	// principal an org or public-mint provider depends on.
	orgBindingRepo := strings.EqualFold(repo, owner+fullsendRepoSuffix)
	first := func(m []string) string {
		if m[1] != "" {
			return m[1]
		}
		return m[2]
	}
	if isPublicAttributeCondition(c) {
		return orgBindingRepo
	}
	if m := repoEqualsCondition.FindStringSubmatch(c); m != nil {
		return strings.EqualFold(first(m), repo)
	}
	if m := ownerEqualsCondition.FindStringSubmatch(c); m != nil {
		return orgBindingRepo && strings.EqualFold(first(m), owner)
	}
	if m := ownerInCondition.FindStringSubmatch(c); m != nil && quotedListBody.MatchString(m[1]) {
		for _, lit := range quotedLiteral.FindAllStringSubmatch(m[1], -1) {
			if orgBindingRepo && strings.EqualFold(first(lit), owner) {
				return true
			}
		}
		return false
	}
	return true
}

// RemoveOrgFromWIFCondition removes an org from the org-level WIF provider's
// attribute condition.
// WARNING: read-modify-write without locking — concurrent calls may race.
func (p *Provisioner) RemoveOrgFromWIFCondition(ctx context.Context, org string) error {
	projectNumber, err := p.gcpAPI.GetProjectNumber(ctx, p.cfg.ProjectID)
	if err != nil {
		return fmt.Errorf("getting project number: %w", err)
	}

	existing, err := p.gcpAPI.GetWIFProvider(ctx, projectNumber, p.cfg.WIFPoolName, p.cfg.WIFProvider)
	if err != nil {
		return fmt.Errorf("reading WIF provider: %w", err)
	}
	if existing == nil {
		return nil
	}

	existingOrgs := parseConditionOrgs(existing.AttributeCondition)
	var filtered []string
	for _, o := range existingOrgs {
		if !strings.EqualFold(o, org) {
			filtered = append(filtered, o)
		}
	}

	if len(filtered) == len(existingOrgs) {
		return nil
	}

	if len(filtered) == 0 {
		filtered = []string{PlaceholderOrg}
	}
	sort.Strings(filtered)

	newCondition := buildAttributeCondition(filtered)
	audiences := []string{mintconsts.OIDCAudience, iamAudience(projectNumber, p.cfg.WIFPoolName, p.cfg.WIFProvider)}
	return p.gcpAPI.UpdateWIFProvider(ctx, projectNumber, p.cfg.WIFPoolName, p.cfg.WIFProvider, OIDCProviderConfig{
		AttributeCondition: newCondition,
		AllowedAudiences:   audiences,
	})
}

// waitForReady polls the function until it responds with 200 OK, ensuring
// the Cloud Run backing service is warm and the function code is healthy.
// Uses exponential backoff starting at 2s, doubling each attempt up to 30s.
func (p *Provisioner) waitForReady(ctx context.Context, mintURL string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	const (
		initialBackoff = 2 * time.Second
		maxBackoff     = 30 * time.Second
	)
	backoff := initialBackoff
	var lastStatus int

	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, mintURL+"/health", nil)
		if err != nil {
			return fmt.Errorf("creating health check request: %w", err)
		}
		resp, err := p.httpClient.Do(req)
		if err == nil {
			resp.Body.Close()
			lastStatus = resp.StatusCode
			if resp.StatusCode == http.StatusOK {
				log.Printf("function ready after %d health check(s)", attempt+1)
				return nil
			}
			log.Printf("health check attempt %d: status %d (retry in %s)", attempt+1, resp.StatusCode, backoff)
		} else {
			log.Printf("health check attempt %d: %v (retry in %s)", attempt+1, err, backoff)
		}

		select {
		case <-ctx.Done():
			if err != nil {
				return fmt.Errorf("function not ready after 2m: %w", err)
			}
			return fmt.Errorf("function not ready after 2m (last status: %d)", lastStatus)
		case <-time.After(backoff):
		}

		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

// ProvisionRepoWIFProvider creates a dedicated per-repo WIF provider without
// granting any IAM roles. This is used by mint enrollment, which only needs
// the WIF provider for OIDC verification — Vertex AI access is granted
// separately by the inference provision code path.
//
// Returns the full WIF provider resource path. All operations are idempotent.
func (p *Provisioner) ProvisionRepoWIFProvider(ctx context.Context) (string, error) {
	wifProvider, _, err := p.provisionRepoWIFProvider(ctx)
	return wifProvider, err
}

// provisionRepoWIFProvider validates the repo-scoped config and creates the
// WIF pool plus the dedicated per-repo provider. Shared by
// ProvisionRepoWIFProvider (mint enrollment, no IAM grant) and ProvisionWIF's
// repo-scoped branch (which additionally grants roles/aiplatform.user), so the
// provider config (attribute condition, audiences, issuer) cannot drift
// between the two paths. Returns the provider resource path and the project
// number.
func (p *Provisioner) provisionRepoWIFProvider(ctx context.Context) (wifProvider, projectNumber string, err error) {
	if p.cfg.ProjectID == "" {
		return "", "", fmt.Errorf("GCP project ID is required")
	}
	if !gcpProjectIDPattern.MatchString(p.cfg.ProjectID) {
		return "", "", fmt.Errorf("invalid GCP project ID: %q", p.cfg.ProjectID)
	}
	if p.cfg.Repo == "" {
		return "", "", fmt.Errorf("repo is required for per-repo WIF provisioning")
	}

	parts := strings.SplitN(p.cfg.Repo, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("repo must be in owner/repo format, got %q", p.cfg.Repo)
	}
	partsLower := [2]string{strings.ToLower(parts[0]), strings.ToLower(parts[1])}
	if !mintcore.GitHubOrgPattern.MatchString(partsLower[0]) || strings.Contains(partsLower[0], "--") {
		return "", "", fmt.Errorf("invalid repo owner %q: must be a valid GitHub org/user name", parts[0])
	}
	if !githubRepoSlugPattern.MatchString(partsLower[1]) {
		return "", "", fmt.Errorf("invalid repo name %q: must contain only alphanumeric, hyphens, dots, or underscores", parts[1])
	}
	if partsLower[1] == "." || partsLower[1] == ".." {
		return "", "", fmt.Errorf("invalid repo name %q: cannot be \".\" or \"..\"", parts[1])
	}
	if strings.HasSuffix(partsLower[1], ".git") {
		return "", "", fmt.Errorf("invalid repo name %q: cannot end with \".git\"", parts[1])
	}

	projectNumber, err = p.gcpAPI.GetProjectNumber(ctx, p.cfg.ProjectID)
	if err != nil {
		return "", "", fmt.Errorf("getting project number: %w", err)
	}
	providerID := mintcore.BuildRepoProviderID(partsLower[0], partsLower[1])
	desired := OIDCProviderConfig{
		IssuerURI:          oidcIssuer,
		AttributeCondition: fmt.Sprintf("assertion.repository == '%s'", p.cfg.Repo),
		AllowedAudiences:   []string{mintconsts.OIDCAudience, iamAudience(projectNumber, p.cfg.WIFPoolName, providerID)},
	}
	wifProvider = fmt.Sprintf("projects/%s/locations/global/workloadIdentityPools/%s/providers/%s",
		projectNumber, p.cfg.WIFPoolName, providerID)

	// Read before write: an enrolled repo's provider already matches, and
	// the create path below would otherwise issue four no-op IAM writes
	// (pool create, provider create → conflict → undelete → update →
	// enable) on every re-run, which exhausts the IAM write quota when
	// many repos re-provision at once (#6179). The provider existing
	// implies the pool exists. A read error falls through to the write
	// path, which is idempotent.
	existing, err := p.gcpAPI.GetWIFProvider(ctx, projectNumber, p.cfg.WIFPoolName, providerID)
	if err != nil {
		log.Printf("reading WIF provider %s before provisioning (continuing with create): %v", providerID, err)
	} else if repoProviderMatches(existing, desired) {
		return wifProvider, projectNumber, nil
	}

	if err := p.gcpAPI.CreateWIFPool(ctx, projectNumber, p.cfg.WIFPoolName, "Fullsend GitHub OIDC Pool"); err != nil {
		return "", "", fmt.Errorf("creating WIF pool: %w", err)
	}
	if err := p.gcpAPI.CreateWIFProvider(ctx, projectNumber, p.cfg.WIFPoolName, providerID, desired); err != nil {
		return "", "", fmt.Errorf("creating WIF provider: %w", err)
	}

	return wifProvider, projectNumber, nil
}

// repoProviderMatches reports whether an existing per-repo provider already
// has the desired configuration and can exchange tokens, so provisioning
// can skip every write. State must be exactly ACTIVE (an absent state falls
// through to the idempotent write path). The condition is compared exactly, not
// case-insensitively: the CEL == in the condition is case-sensitive, so a
// re-run with a corrected repo case must still rewrite it. Audiences are
// compared as a set.
func repoProviderMatches(existing *WIFProviderInfo, desired OIDCProviderConfig) bool {
	if existing == nil || existing.Disabled || existing.State != WIFProviderStateActive {
		return false
	}
	if existing.IssuerURI != desired.IssuerURI || existing.AttributeCondition != desired.AttributeCondition {
		return false
	}
	have := slices.Clone(existing.AllowedAudiences)
	want := slices.Clone(desired.AllowedAudiences)
	slices.Sort(have)
	slices.Sort(want)
	return slices.Equal(have, want)
}

// ProvisionWIF creates the WIF infrastructure (service account, pool, provider,
// principal binding) needed for GitHub Actions to authenticate via OIDC.
// All operations are idempotent. Returns the full WIF provider resource path
// and service account email.
func (p *Provisioner) ProvisionWIF(ctx context.Context) (wifProvider string, err error) {
	if p.cfg.ProjectID == "" {
		return "", fmt.Errorf("GCP project ID is required")
	}
	if !gcpProjectIDPattern.MatchString(p.cfg.ProjectID) {
		return "", fmt.Errorf("invalid GCP project ID: %q", p.cfg.ProjectID)
	}
	if len(p.cfg.GitHubOrgs) == 0 {
		return "", fmt.Errorf("at least one GitHub org is required")
	}

	orgs := make([]string, len(p.cfg.GitHubOrgs))
	seen := make(map[string]bool)
	for i, org := range p.cfg.GitHubOrgs {
		if !mintcore.GitHubOrgPattern.MatchString(org) || strings.Contains(org, "--") {
			return "", fmt.Errorf("invalid GitHub org name: %q", org)
		}
		lower := strings.ToLower(org)
		if seen[lower] {
			return "", fmt.Errorf("duplicate GitHub org after normalization: %q", org)
		}
		seen[lower] = true
		orgs[i] = org
	}

	if p.cfg.Repo != "" {
		// Repo-scoped: dedicated provider per repo, no org merge.
		// Each repo gets a unique provider ID (via BuildRepoProviderID),
		// so no risk of clobbering another repo's WIF condition.
		// Provider creation is shared with ProvisionRepoWIFProvider; only
		// this path additionally grants Vertex AI access.
		repoProvider, projectNumber, err := p.provisionRepoWIFProvider(ctx)
		if err != nil {
			return "", err
		}
		if err := p.grantRepoVertexAIAccessWithNumber(ctx, projectNumber, p.cfg.Repo); err != nil {
			return "", err
		}
		log.Printf("granted roles/aiplatform.user to %s (propagation may take several minutes)", p.cfg.Repo)
		return repoProvider, nil
	}

	// Org-scoped: shared helper merges with existing orgs.
	wifResult, err := p.ensureWIFPoolAndProvider(ctx, orgs)
	if err != nil {
		return "", err
	}
	projectNumber := wifResult.projectNumber

	for _, org := range orgs {
		if err := p.grantOrgVertexAIAccessWithNumber(ctx, projectNumber, org); err != nil {
			return "", err
		}
	}
	log.Printf("granted roles/aiplatform.user to %d org(s) (propagation may take several minutes)", len(orgs))

	wifProvider = fmt.Sprintf("projects/%s/locations/global/workloadIdentityPools/%s/providers/%s",
		projectNumber, p.cfg.WIFPoolName, p.cfg.WIFProvider)

	return wifProvider, nil
}

// ValidateProjectID checks if a string is a valid GCP project ID.
func ValidateProjectID(id string) bool {
	return gcpProjectIDPattern.MatchString(id)
}

// ValidateRegion checks if a string is a valid GCP region.
func ValidateRegion(region string) bool {
	return gcpRegionPattern.MatchString(region)
}

// ValidateRepoSlug checks if a string is a valid GitHub repository name.
func ValidateRepoSlug(slug string) bool {
	if !githubRepoSlugPattern.MatchString(slug) {
		return false
	}
	if strings.HasPrefix(slug, ".") {
		return false
	}
	if strings.HasSuffix(slug, ".git") {
		return false
	}
	return true
}

// RemoveRepoFromMint removes a repo from PER_REPO_WIF_REPOS.
// Uses read-modify-write via UpdateServiceEnvVars.
func (p *Provisioner) RemoveRepoFromMint(ctx context.Context, repo string) error {
	repo = strings.ToLower(repo)

	fn, err := p.gcpAPI.GetFunction(ctx, p.cfg.ProjectID, p.cfg.Region, functionName)
	if err != nil {
		return fmt.Errorf("getting mint function: %w", err)
	}
	if fn == nil {
		return fmt.Errorf("mint function not found")
	}

	// Read env vars from the traffic-serving revision to avoid stale data
	// on partial failure or historical divergence.
	trafficEnvVars, err := p.gcpAPI.GetServiceTrafficEnvVars(ctx, p.cfg.ProjectID, p.cfg.Region, functionName)
	if err != nil {
		return fmt.Errorf("reading traffic-serving env vars: %w", err)
	}

	existing := trafficEnvVars["PER_REPO_WIF_REPOS"]
	var filtered []string
	for _, entry := range strings.Split(existing, ",") {
		entry = strings.TrimSpace(entry)
		if entry != "" && strings.ToLower(entry) != repo {
			filtered = append(filtered, entry)
		}
	}

	updated := make(map[string]string, len(trafficEnvVars))
	for k, v := range trafficEnvVars {
		updated[k] = v
	}
	updated["PER_REPO_WIF_REPOS"] = strings.Join(filtered, ",")

	rev, err := p.gcpAPI.UpdateServiceEnvVars(ctx, p.cfg.ProjectID, p.cfg.Region, functionName, updated)
	if err != nil {
		if rev != "" {
			return fmt.Errorf("removing repo from mint env vars (revision %s created but traffic routing may have failed): %w", rev, err)
		}
		return fmt.Errorf("removing repo from mint env vars: %w", err)
	}
	return nil
}

// AddWorkflowHostRepo adds a repo to the mint's WORKFLOW_HOST_REPOS env var
// so the mint accepts workflows hosted in that repo for per-repo callers.
// Idempotent — skips repos already listed.
func (p *Provisioner) AddWorkflowHostRepo(ctx context.Context, repo string) error {
	parts := strings.SplitN(repo, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return fmt.Errorf("repo must be in owner/repo format, got %q", repo)
	}
	if strings.Contains(repo, ",") {
		return fmt.Errorf("repo name cannot contain commas, got %q", repo)
	}

	trafficEnvVars, err := p.gcpAPI.GetServiceTrafficEnvVars(ctx, p.cfg.ProjectID, p.cfg.Region, functionName)
	if err != nil {
		return fmt.Errorf("reading traffic-serving env vars: %w", err)
	}

	repo = strings.ToLower(repo)
	entries := mintcore.SplitCSV(trafficEnvVars["WORKFLOW_HOST_REPOS"])
	for _, entry := range entries {
		if strings.ToLower(entry) == repo {
			return nil
		}
	}

	updated := make(map[string]string, len(trafficEnvVars))
	for k, v := range trafficEnvVars {
		updated[k] = v
	}
	entries = append(entries, repo)
	updated["WORKFLOW_HOST_REPOS"] = strings.Join(entries, ",")

	rev, err := p.gcpAPI.UpdateServiceEnvVars(ctx, p.cfg.ProjectID, p.cfg.Region, functionName, updated)
	if err != nil {
		if rev != "" {
			return fmt.Errorf("updating WORKFLOW_HOST_REPOS (revision %s created but traffic routing may have failed): %w", rev, err)
		}
		return fmt.Errorf("updating WORKFLOW_HOST_REPOS: %w", err)
	}
	return nil
}

// RemoveWorkflowHostRepo removes a repo from WORKFLOW_HOST_REPOS.
func (p *Provisioner) RemoveWorkflowHostRepo(ctx context.Context, repo string) error {
	repo = strings.ToLower(repo)

	trafficEnvVars, err := p.gcpAPI.GetServiceTrafficEnvVars(ctx, p.cfg.ProjectID, p.cfg.Region, functionName)
	if err != nil {
		return fmt.Errorf("reading traffic-serving env vars: %w", err)
	}

	existing := trafficEnvVars["WORKFLOW_HOST_REPOS"]
	var filtered []string
	found := false
	for _, entry := range strings.Split(existing, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if strings.ToLower(entry) == repo {
			found = true
		} else {
			filtered = append(filtered, entry)
		}
	}

	if !found {
		return nil
	}

	updated := make(map[string]string, len(trafficEnvVars))
	for k, v := range trafficEnvVars {
		updated[k] = v
	}
	updated["WORKFLOW_HOST_REPOS"] = strings.Join(filtered, ",")

	rev, err := p.gcpAPI.UpdateServiceEnvVars(ctx, p.cfg.ProjectID, p.cfg.Region, functionName, updated)
	if err != nil {
		if rev != "" {
			return fmt.Errorf("removing repo from WORKFLOW_HOST_REPOS (revision %s created but traffic routing may have failed): %w", rev, err)
		}
		return fmt.Errorf("removing repo from WORKFLOW_HOST_REPOS: %w", err)
	}
	return nil
}

// DisableWIFProvider sets a WIF provider's disabled field to true.
func (p *Provisioner) DisableWIFProvider(ctx context.Context, providerID string) error {
	projectNumber, err := p.gcpAPI.GetProjectNumber(ctx, p.cfg.ProjectID)
	if err != nil {
		return fmt.Errorf("getting project number: %w", err)
	}
	return p.gcpAPI.DisableWIFProvider(ctx, projectNumber, p.cfg.WIFPoolName, providerID)
}

// DeleteMintFunction permanently deletes the mint Cloud Function.
func (p *Provisioner) DeleteMintFunction(ctx context.Context) error {
	return p.gcpAPI.DeleteFunction(ctx, p.cfg.ProjectID, p.cfg.Region, functionName)
}

// DeleteMintServiceAccount permanently deletes the mint service account.
func (p *Provisioner) DeleteMintServiceAccount(ctx context.Context) error {
	saEmail := MintServiceAccountEmail(p.cfg.ProjectID)
	return p.gcpAPI.DeleteServiceAccount(ctx, p.cfg.ProjectID, saEmail)
}

// DeleteMintWIFPool permanently deletes the WIF pool and all its providers.
func (p *Provisioner) DeleteMintWIFPool(ctx context.Context) error {
	projectNumber, err := p.gcpAPI.GetProjectNumber(ctx, p.cfg.ProjectID)
	if err != nil {
		return fmt.Errorf("getting project number: %w", err)
	}
	return p.gcpAPI.DeleteWIFPool(ctx, projectNumber, p.cfg.WIFPoolName)
}

// DeleteWIFProvider permanently deletes a WIF provider.
func (p *Provisioner) DeleteWIFProvider(ctx context.Context, providerID string) error {
	projectNumber, err := p.gcpAPI.GetProjectNumber(ctx, p.cfg.ProjectID)
	if err != nil {
		return fmt.Errorf("getting project number: %w", err)
	}
	return p.gcpAPI.DeleteWIFProvider(ctx, projectNumber, p.cfg.WIFPoolName, providerID)
}

// GetServiceRevisionInfo queries the Cloud Run service for revision details
// including traffic routing, template divergence, and recent revision history.
func (p *Provisioner) GetServiceRevisionInfo(ctx context.Context) (*ServiceRevisionInfo, error) {
	return p.gcpAPI.GetServiceRevisionInfo(ctx, p.cfg.ProjectID, p.cfg.Region, functionName)
}

// GetServiceTrafficEnvVars reads env vars from the traffic-serving Cloud Run
// revision. This is a convenience wrapper around the GCFClient method.
func (p *Provisioner) GetServiceTrafficEnvVars(ctx context.Context) (map[string]string, error) {
	return p.gcpAPI.GetServiceTrafficEnvVars(ctx, p.cfg.ProjectID, p.cfg.Region, functionName)
}

func (p *Provisioner) zeroPEMs() {
	for role, pem := range p.cfg.AgentPEMs {
		for i := range pem {
			pem[i] = 0
		}
		p.cfg.AgentPEMs[role] = pem
	}
}

func sortedByteMapKeys(m map[string][]byte) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// bundleFunctionSource creates a zip archive from the function source directory.
// When the directory is empty or does not exist on disk, it falls back to the
// source embedded in the binary at build time.
// Version and commit are stamped directly into the source by generating a
// mintcore/version.go file in the zip, so the deployed code carries its own
// version identity without relying on environment variables.
// The tracing stamp is generated into trace_consts.go the same way.
func bundleFunctionSource(dir, version, commit string, statusGitHub StatusGitHubAuth, tracing TracingStamp) ([]byte, error) {
	if dir == "" {
		return bundleEmbeddedMintSource(version, commit, statusGitHub, tracing)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return bundleEmbeddedMintSource(version, commit, statusGitHub, tracing)
		}
		return nil, fmt.Errorf("reading function source dir: %w", err)
	}

	log.Printf("Using local mint source from %s (not the embedded version)", dir)

	var buf bytes.Buffer
	w := zip.NewWriter(&buf)

	var fileCount int
	var hasGoMod bool
	for _, entry := range entries {
		if entry.IsDir() || strings.HasPrefix(entry.Name(), ".") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		if entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		// Generated below with the stamped tracing settings.
		if entry.Name() == traceConstsFile {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("reading file %s: %w", entry.Name(), err)
		}

		// Rewrite replace directive for deployment: the local source uses
		// ../mintcore (sibling dir) but the zip layout nests mintcore inside.
		// Regex handles variable whitespace from `go mod tidy` reformatting.
		if entry.Name() == "go.mod" {
			original := string(data)
			rewritten := mintcoreReplaceRe.ReplaceAllString(original, "=> ./mintcore")
			if rewritten == original {
				return nil, fmt.Errorf("go.mod missing expected replace directive '=> ../mintcore'")
			}
			data = []byte(rewritten)
		}

		f, err := w.Create(entry.Name())
		if err != nil {
			return nil, fmt.Errorf("creating zip entry %s: %w", entry.Name(), err)
		}
		if _, err := f.Write(data); err != nil {
			return nil, fmt.Errorf("writing zip entry %s: %w", entry.Name(), err)
		}
		fileCount++
		if entry.Name() == "go.mod" {
			hasGoMod = true
		}
	}

	// Include the mintcore module as a subdirectory (sibling on disk,
	// nested in the zip so the replace ./mintcore directive resolves).
	// Skip version.go and status_consts.go — generated below with stamped values.
	// Skip status_github.go and status_github_stub.go — selected below
	// based on whether GitHub status auth is enabled (GCF doesn't
	// support custom build tags, so selection happens at bundle time).
	mintcoreDir := filepath.Join(dir, "..", "mintcore")
	skip := map[string]bool{"version.go": true, "status_consts.go": true, "status_github.go": true, "status_github_stub.go": true}
	if err := addDirToZip(w, mintcoreDir, "mintcore", skip); err != nil {
		return nil, fmt.Errorf("bundling mintcore: %w", err)
	}

	// Stamp version info directly into the source.
	if err := writeVersionGoToZip(w, "mintcore/version.go", version, commit); err != nil {
		return nil, fmt.Errorf("writing version.go: %w", err)
	}

	// Stamp status auth consts into the source.
	if err := writeStatusConstsGoToZip(w, "mintcore/status_consts.go", statusGitHub.Group); err != nil {
		return nil, fmt.Errorf("writing status_consts.go: %w", err)
	}

	// Stamp tracing settings into the source.
	if err := writeTraceConstsGoToZip(w, traceConstsFile, tracing); err != nil {
		return nil, fmt.Errorf("writing %s: %w", traceConstsFile, err)
	}

	// Select the correct status GitHub file based on config. Build
	// constraints are stripped since GCF compiles without custom tags.
	// When the file doesn't exist on disk (older checkout or minimal
	// test directory), skip — addDirToZip may have already copied it
	// with its build constraint intact, which is fine for the default
	// (non-github) case.
	statusGitHubFile := "status_github_stub.go"
	if statusGitHub.Group != "" {
		statusGitHubFile = "status_github.go"
	}
	statusGitHubData, err := os.ReadFile(filepath.Join(mintcoreDir, statusGitHubFile))
	if err == nil {
		if err := writeStatusGitHubFileToZip(w, statusGitHubData, "mintcore/"+statusGitHubFile); err != nil {
			return nil, fmt.Errorf("writing %s: %w", statusGitHubFile, err)
		}
	} else if statusGitHub.Group != "" {
		// Only fail for missing github file when github mode is active —
		// the stub file is optional (harmless if absent).
		return nil, fmt.Errorf("reading %s: %w", statusGitHubFile, err)
	}

	if fileCount == 0 {
		return nil, fmt.Errorf("no deployable source files found in %s", dir)
	}
	if !hasGoMod {
		return nil, fmt.Errorf("function source directory %s is missing go.mod", dir)
	}

	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("closing zip: %w", err)
	}
	return buf.Bytes(), nil
}

var mintcoreReplaceRe = regexp.MustCompile(`=>\s+\.\./mintcore\b`)

var mintcoreAllowedExts = map[string]bool{
	".go": true, ".mod": true, ".sum": true,
}

func addDirToZip(w *zip.Writer, srcDir, zipPrefix string, skip map[string]bool) error {
	absRoot, err := filepath.Abs(srcDir)
	if err != nil {
		return fmt.Errorf("resolving source directory: %w", err)
	}
	return addDirToZipRooted(w, absRoot, srcDir, zipPrefix, skip)
}

func addDirToZipRooted(w *zip.Writer, absRoot, srcDir, zipPrefix string, skip map[string]bool) error {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return fmt.Errorf("reading directory %s: %w", srcDir, err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		if entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		if skip[entry.Name()] {
			continue
		}
		fullPath := filepath.Join(srcDir, entry.Name())
		absPath, err := filepath.Abs(fullPath)
		if err != nil || !strings.HasPrefix(absPath, absRoot+string(filepath.Separator)) {
			continue
		}
		if entry.IsDir() {
			if err := addDirToZipRooted(w, absRoot, fullPath, zipPrefix+"/"+entry.Name(), skip); err != nil {
				return err
			}
			continue
		}
		if !mintcoreAllowedExts[filepath.Ext(entry.Name())] {
			continue
		}
		data, err := os.ReadFile(fullPath)
		if err != nil {
			return fmt.Errorf("reading %s: %w", entry.Name(), err)
		}
		f, err := w.Create(zipPrefix + "/" + entry.Name())
		if err != nil {
			return fmt.Errorf("creating zip entry %s/%s: %w", zipPrefix, entry.Name(), err)
		}
		if _, err := f.Write(data); err != nil {
			return fmt.Errorf("writing zip entry %s/%s: %w", zipPrefix, entry.Name(), err)
		}
	}
	return nil
}

// bundleEmbeddedMintSource creates a zip archive from the mint source files
// embedded in the binary. Files use a .embed suffix to prevent the Go
// toolchain from treating the directory as a module root, and are renamed
// to their real names in the zip. The version.go entry is replaced with
// generated content that stamps the provided version and commit.
func bundleEmbeddedMintSource(version, commit string, statusGitHub StatusGitHubAuth, tracing TracingStamp) ([]byte, error) {
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)

	keys := make([]string, 0, len(embeddedMintFiles))
	for k := range embeddedMintFiles {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	// Determine which status GitHub file to include. GCF compiles
	// without custom build tags, so the bundler selects at bundle time.
	wantGitHubFile := "mintcore/status_github_stub.go"
	skipGitHubFile := "mintcore/status_github.go"
	if statusGitHub.Group != "" {
		wantGitHubFile = "mintcore/status_github.go"
		skipGitHubFile = "mintcore/status_github_stub.go"
	}

	for _, embeddedName := range keys {
		realName := embeddedMintFiles[embeddedName]
		// Skip generated files — version.go, status_consts.go and
		// trace_consts.go are generated below with stamped values.
		if realName == "mintcore/version.go" || realName == "mintcore/status_consts.go" || realName == traceConstsFile {
			continue
		}
		// Skip the unwanted GitHub file; the wanted one is written
		// below with its build constraint stripped.
		if realName == skipGitHubFile || realName == wantGitHubFile {
			continue
		}
		data, err := embeddedMintSource.ReadFile("mintsrc/" + embeddedName)
		if err != nil {
			return nil, fmt.Errorf("reading embedded file %s: %w", embeddedName, err)
		}
		f, err := w.Create(realName)
		if err != nil {
			return nil, fmt.Errorf("creating zip entry %s: %w", realName, err)
		}
		if _, err := f.Write(data); err != nil {
			return nil, fmt.Errorf("writing zip entry %s: %w", realName, err)
		}
	}

	// Stamp version info directly into the source.
	if err := writeVersionGoToZip(w, "mintcore/version.go", version, commit); err != nil {
		return nil, fmt.Errorf("writing version.go: %w", err)
	}

	// Stamp status auth consts into the source.
	if err := writeStatusConstsGoToZip(w, "mintcore/status_consts.go", statusGitHub.Group); err != nil {
		return nil, fmt.Errorf("writing status_consts.go: %w", err)
	}

	// Stamp tracing settings into the source.
	if err := writeTraceConstsGoToZip(w, traceConstsFile, tracing); err != nil {
		return nil, fmt.Errorf("writing %s: %w", traceConstsFile, err)
	}

	// Write the selected status GitHub file with build constraint stripped.
	ghEmbedName := ""
	for k, v := range embeddedMintFiles {
		if v == wantGitHubFile {
			ghEmbedName = k
			break
		}
	}
	ghData, err := embeddedMintSource.ReadFile("mintsrc/" + ghEmbedName)
	if err != nil {
		return nil, fmt.Errorf("reading embedded file %s: %w", ghEmbedName, err)
	}
	if err := writeStatusGitHubFileToZip(w, ghData, wantGitHubFile); err != nil {
		return nil, fmt.Errorf("writing %s: %w", wantGitHubFile, err)
	}

	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("closing zip: %w", err)
	}
	return buf.Bytes(), nil
}

// writeVersionGoToZip writes a generated version.go into the zip archive
// with the provided version and commit values. This stamps the version
// identity directly into the deployed source code so it cannot drift from
// the running binary.
func writeVersionGoToZip(w *zip.Writer, path, version, commit string) error {
	src := fmt.Sprintf("package mintcore\n\nvar (\n\tVersion = %q\n\tCommit  = %q\n)\n", version, commit)
	f, err := w.Create(path)
	if err != nil {
		return err
	}
	_, err = f.Write([]byte(src))
	return err
}

// writeStatusConstsGoToZip writes a generated status_consts.go into the
// zip archive with the provided status auth configuration values.
func writeStatusConstsGoToZip(w *zip.Writer, path, githubGroup string) error {
	src := fmt.Sprintf("package mintcore\n\nvar StatusGitHubGroup = %q\n", githubGroup)
	f, err := w.Create(path)
	if err != nil {
		return err
	}
	_, err = f.Write([]byte(src))
	return err
}

// traceConstsFile is the function-package file holding the stamped
// tracing settings (internal/mint/trace_consts.go on disk).
const traceConstsFile = "trace_consts.go"

// writeTraceConstsGoToZip writes a generated trace_consts.go into the zip
// archive with the nonsecret tracing settings. Collector header values
// are deliberately not a parameter: they must never be written into the
// function source.
func writeTraceConstsGoToZip(w *zip.Writer, path string, tracing TracingStamp) error {
	src := fmt.Sprintf("package function\n\nvar (\n\totlpTracesEndpoint = %q\n\ttraceDeployment    = %q\n\totlpHeadersSecret  = %q\n)\n",
		tracing.Endpoint, tracing.Deployment, tracing.HeadersSecret)
	f, err := w.Create(path)
	if err != nil {
		return err
	}
	_, err = f.Write([]byte(src))
	return err
}

// writeStatusGitHubFileToZip writes either status_github.go or
// status_github_stub.go into the zip, with build constraints stripped.
// GCF compiles source server-side without custom build tags, so the
// bundler selects the correct file at bundle time instead of relying
// on build tags at compile time.
func writeStatusGitHubFileToZip(w *zip.Writer, data []byte, zipPath string) error {
	// Strip //go:build lines so the file compiles unconditionally.
	var cleaned []string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "//go:build ") {
			continue
		}
		cleaned = append(cleaned, line)
	}
	f, err := w.Create(zipPath)
	if err != nil {
		return err
	}
	_, err = f.Write([]byte(strings.Join(cleaned, "\n")))
	return err
}

func sha256Hex(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}
