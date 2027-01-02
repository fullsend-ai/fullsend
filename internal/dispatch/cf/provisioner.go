// Package cf implements the dispatch.Dispatcher interface using a
// Cloudflare Worker as the token mint. The Worker runs the mintcore
// WASM module compiled from cmd/mint-wasm, with a thin TypeScript
// adapter (workersrc/) handling I/O. Credentials are read from env
// vars (CLOUDFLARE_ACCOUNT_ID, CLOUDFLARE_API_TOKEN) — no secrets
// are passed as CLI flags.
package cf

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/dispatch"
	"github.com/fullsend-ai/fullsend/internal/mintcore"
)

// DeployMode controls Worker deployment behavior.
type DeployMode int

const (
	// DeployDurable deploys a persistent, production Worker.
	DeployDurable DeployMode = iota
	// DeployPreview deploys an ephemeral preview Worker for testing.
	DeployPreview
)

const (
	defaultWorkerName = "fullsend-mint"
)

// workerNamePattern validates Cloudflare Worker names.
// Worker names must be lowercase alphanumeric with hyphens, 2-63 chars.
var workerNamePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,61}[a-z0-9]$`)

// Compile-time check that Provisioner implements dispatch.Dispatcher.
var _ dispatch.Dispatcher = (*Provisioner)(nil)

// embeddedWorkerSource contains the TypeScript Worker adapter source
// files. These are extracted to a temp directory at deploy time so
// wrangler can build and deploy the Worker.
//
// The WASM binary (mintcore.wasm) and Go WASM support (wasm_exec.js)
// are NOT embedded here — they are build artifacts that the provisioner
// auto-builds at deploy time when missing. For local development,
// `make wasm-stage` can pre-stage them into workersrc/.
//
//go:embed workersrc/src/index.ts workersrc/wrangler.toml workersrc/package.json workersrc/tsconfig.json workersrc/wasm.d.ts workersrc/wasm_exec.d.ts
var embeddedWorkerSource embed.FS

// embeddedWorkerFiles lists the embedded files for extraction.
// Maps embedded path (under workersrc/) to extraction path.
var embeddedWorkerFiles = []string{
	"workersrc/src/index.ts",
	"workersrc/wrangler.toml",
	"workersrc/package.json",
	"workersrc/tsconfig.json",
	"workersrc/wasm.d.ts",
	"workersrc/wasm_exec.d.ts",
}

// Config holds the inputs for CF Worker mint provisioning.
type Config struct {
	// AccountID is the Cloudflare account ID. Read from
	// CLOUDFLARE_ACCOUNT_ID env var.
	AccountID string

	// WorkerName is the Worker script name (e.g. "fullsend-mint",
	// "fullsend-mint-test"). Defaults to "fullsend-mint".
	WorkerName string

	// DeployMode controls whether the Worker is deployed as a durable
	// production Worker or an ephemeral preview.
	DeployMode DeployMode

	// SourceDir overrides the embedded Worker source with a local
	// directory. When set, the provisioner uses this path directly
	// instead of extracting embedded files. If mintcore.wasm and
	// wasm_exec.js are not present, the provisioner copies the
	// source to a temp directory and auto-builds them.
	SourceDir string

	// PreviewAlias is the Wrangler preview alias for preview deploys.
	// When set (and DeployMode is DeployPreview), the provisioner uses
	// `wrangler versions upload --preview-alias=<alias>` instead of
	// `wrangler deploy`. The preview mint URL includes the account's
	// workers.dev subdomain:
	// https://<alias>-<worker-name>.<subdomain>.workers.dev
	PreviewAlias string

	// EnvVars are non-secret environment variables to set on the Worker
	// (e.g. ROLE_APP_IDS, PER_REPO_WIF_REPOS).
	EnvVars map[string]string

	// Secrets are secret values to bind to the Worker during deploy.
	// When non-empty, Deploy writes them to a temporary JSON file and
	// passes --secrets-file to wrangler versions upload. Use this for
	// preview deploys where wrangler secret put cannot scope secrets
	// to a preview version.
	Secrets map[string][]byte

	// Version is the fullsend semver stamped on the deployed Worker.
	Version string

	// Commit is the git SHA stamped on the deployed Worker.
	Commit string

	// ZoneID is the Cloudflare zone ID for the custom domain.
	// Required when CustomDomain is set. The zone must already exist
	// in the Cloudflare account.
	ZoneID string

	// CustomDomain is the hostname to attach to the Worker as a
	// Cloudflare Workers Custom Domain (e.g. "mint.fullsend.sh").
	// When set for a durable deploy, the provisioner attaches the
	// domain via the Cloudflare API. Ignored for preview deploys
	// (which use bare workers.dev hostnames).
	CustomDomain string

	// ReplaceConflictingDNS opts in to deleting the DNS records that
	// block CustomDomain attachment. When false (the default), the
	// provisioner never deletes DNS records. When true and Cloudflare
	// rejects the attachment with its DNS-conflict response (HTTP 409,
	// code 100117), the provisioner deletes the A, AAAA and CNAME
	// records named exactly CustomDomain and retries the attachment
	// once. Requires CustomDomain.
	ReplaceConflictingDNS bool

	// WAF selects what the deploy does with the mint-owned zone WAF
	// custom rules for CustomDomain (see MintWAFRules). WAFUnchanged
	// (the default) makes no Rulesets API call. WAFEnable and
	// WAFDisable require CustomDomain and a durable deploy.
	WAF WAFMode

	// StatusGitHub holds the GitHub status auth config stamped into
	// the WASM binary via ldflags (same mechanism as Version/Commit).
	StatusGitHub StatusGitHubAuth

	// Tracing holds the nonsecret tracing settings stamped into the
	// WASM binary via ldflags. Collector header values are never
	// stamped: they are stored in a Worker secret (Secrets for previews,
	// StoreTraceHeaders for durable).
	Tracing TracingStamp
}

// TraceHeadersSecretName is the default Worker secret holding OTLP
// collector authentication headers. cmd/mint-wasm reads it through the
// getEnv callback when a traces endpoint is stamped. Previews use this
// name; durable deploys stamp a unique per-build name instead (see
// TracingStamp.HeadersSecret).
const TraceHeadersSecretName = "MINT_OTLP_HEADERS"

// TracingStamp is the nonsecret tracing configuration compiled into the
// mint WASM binary. An empty Endpoint disables tracing.
type TracingStamp struct {
	// Endpoint is the full OTLP/HTTP traces URL.
	Endpoint string
	// Deployment identifies the deployment on exported spans
	// (fullsend.mint.deployment).
	Deployment string
	// HeadersSecret is the name of the Worker secret this build reads
	// its collector headers from. Empty keeps the default
	// (TraceHeadersSecretName). Durable deploys set a unique name per
	// build so that two overlapping deploys can never bind one
	// collector's credentials to the other's endpoint.
	HeadersSecret string
}

// traceHeadersSecretPrefix is the prefix of the per-build secret names
// generated by NewTraceHeadersSecretName.
const traceHeadersSecretPrefix = TraceHeadersSecretName + "_"

// NewTraceHeadersSecretName returns a unique Worker secret name for the
// collector headers of one durable deploy.
func NewTraceHeadersSecretName() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generating collector headers secret name: %w", err)
	}
	return traceHeadersSecretPrefix + strings.ToUpper(hex.EncodeToString(b[:])), nil
}

var traceHeadersSecretNamePattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

// ValidateTraceEndpoint checks that endpoint is an absolute https URL
// without embedded credentials, and that it contains no whitespace,
// quotes or backslashes, so it can be stamped safely through -ldflags.
// Plain http is rejected: the Worker sends collector headers and trace
// payloads to this URL, and a Cloudflare Worker cannot reach a
// local-development collector anyway.
func ValidateTraceEndpoint(endpoint string) error {
	if strings.ContainsAny(endpoint, " \t\r\n\"'`\\") {
		return fmt.Errorf("invalid OTLP traces endpoint: must not contain whitespace, quotes or backslashes")
	}
	if _, err := mintcore.NewTracer(mintcore.TracingConfig{Endpoint: endpoint}); err != nil {
		return err
	}
	if u, err := url.Parse(endpoint); err != nil || u.Scheme != "https" {
		return fmt.Errorf("invalid OTLP traces endpoint: must use https")
	}
	return nil
}

// TraceDeploymentName returns the deployment identity recorded on spans:
// the Worker name, with "@<alias>" appended for preview versions.
func TraceDeploymentName(workerName, previewAlias string) string {
	if workerName == "" {
		workerName = defaultWorkerName
	}
	if previewAlias != "" {
		return workerName + "@" + previewAlias
	}
	return workerName
}

// StatusGitHubAuth bundles the GitHub status auth configuration
// passed through provisioner and build functions.
type StatusGitHubAuth struct {
	// Group is the ORG/TEAM slug for the GitHub status validator.
	Group string
}

// WranglerRunner abstracts wrangler CLI operations for testing.
type WranglerRunner interface {
	// Deploy deploys a Worker from sourceDir. Returns the Worker URL.
	// When previewAlias is non-empty, the runner uses
	// `wrangler versions upload --preview-alias=<alias>` instead of
	// the production `wrangler deploy`. An empty previewAlias triggers
	// a durable production deploy.
	//
	// When secrets is non-empty, the runner writes them to a temporary
	// JSON file and passes --secrets-file to wrangler. This is required
	// for preview deploys because wrangler secret put does not support
	// --preview-alias.
	Deploy(ctx context.Context, sourceDir, workerName string, previewAlias string, envVars map[string]string, secrets map[string][]byte) (url string, err error)

	// PutSecret stores a secret value on the durable Worker via
	// wrangler secret put. This command does not support --preview-alias;
	// for preview deploys, pass secrets through Deploy instead.
	PutSecret(ctx context.Context, workerName, secretName string, value []byte) error

	// Delete removes a Worker deployment.
	Delete(ctx context.Context, workerName string) error

	// WorkerExists checks whether a Worker script with the given name
	// already exists. Used to determine whether a bootstrap durable
	// deploy is needed before a preview deploy.
	WorkerExists(ctx context.Context, workerName string) (bool, error)
}

// Provisioner creates Cloudflare Worker infrastructure for token minting.
type Provisioner struct {
	cfg      Config
	wrangler WranglerRunner
	cfAPI    CloudflareAPIClient

	// replacedDNSRecords holds the DNS records deleted to resolve a
	// custom-domain DNS conflict during Provision.
	replacedDNSRecords []DNSRecord

	// wafAPI is the Rulesets client for WAF operations (see SetWAFAPI).
	wafAPI WAFRulesetsAPI

	// wafResult counts the WAF custom rule changes made during
	// Provision.
	wafResult WAFResult
}

// NewProvisioner creates a new CF Provisioner with defaults applied.
func NewProvisioner(cfg Config, wrangler WranglerRunner) *Provisioner {
	if cfg.WorkerName == "" {
		cfg.WorkerName = defaultWorkerName
	}
	if cfg.EnvVars == nil {
		cfg.EnvVars = make(map[string]string)
	}
	return &Provisioner{cfg: cfg, wrangler: wrangler}
}

// SetCloudflareAPI sets the Cloudflare API client used for custom
// domain attachment. When nil (the default), a LiveCloudflareAPIClient
// is created lazily if CustomDomain is configured.
func (p *Provisioner) SetCloudflareAPI(client CloudflareAPIClient) {
	p.cfAPI = client
}

// ensureCFAPI returns the Cloudflare API client, creating a live
// client if none was set.
func (p *Provisioner) ensureCFAPI() CloudflareAPIClient {
	if p.cfAPI != nil {
		return p.cfAPI
	}
	p.cfAPI = NewLiveCloudflareAPIClient()
	return p.cfAPI
}

// SetWAFAPI sets the client used for zone WAF custom rule calls. When
// nil (the default), NewWAFClient creates the cf CLI client, which uses
// CLOUDFLARE_API_TOKEN when set and its own profile otherwise. WAF calls
// never use the wrangler token.
func (p *Provisioner) SetWAFAPI(client WAFRulesetsAPI) {
	p.wafAPI = client
}

// ensureWAFAPI returns the WAF Rulesets client, creating one if none
// was set.
func (p *Provisioner) ensureWAFAPI() WAFRulesetsAPI {
	if p.wafAPI == nil {
		p.wafAPI = NewWAFClient()
	}
	return p.wafAPI
}

// resolveZoneID returns the zone ID for the custom domain, looking it
// up when Config.ZoneID is not set.
func (p *Provisioner) resolveZoneID(ctx context.Context, cfAPI CloudflareAPIClient) (string, error) {
	if p.cfg.ZoneID != "" {
		return p.cfg.ZoneID, nil
	}
	zoneID, err := cfAPI.LookupZoneID(ctx, p.cfg.CustomDomain)
	if err != nil {
		return "", fmt.Errorf("looking up zone ID for custom domain %s: %w", p.cfg.CustomDomain, err)
	}
	p.cfg.ZoneID = zoneID
	return zoneID, nil
}

// Name returns the dispatcher identifier.
func (p *Provisioner) Name() string {
	return "cf"
}

// OrgSecretNames returns nil — PEM secrets are stored as Worker secrets.
func (p *Provisioner) OrgSecretNames() []string {
	return nil
}

// OrgVariableNames returns the org variables this dispatcher manages.
func (p *Provisioner) OrgVariableNames() []string {
	return []string{"FULLSEND_MINT_URL"}
}

// Provision deploys the Cloudflare Worker mint and returns the Worker
// URL as FULLSEND_MINT_URL.
func (p *Provisioner) Provision(ctx context.Context) (map[string]string, error) {
	if err := p.validate(); err != nil {
		return nil, err
	}

	sourceDir, cleanup, err := p.resolveSourceDir()
	if err != nil {
		return nil, fmt.Errorf("resolving worker source: %w", err)
	}
	if cleanup != nil {
		defer cleanup()
	}

	// Ensure WASM artifacts are present. If mintcore.wasm or
	// wasm_exec.js are missing, the provisioner auto-builds them
	// so that `mint deploy --platform=cloudflare` is self-contained
	// (no manual `make wasm-stage` required). When both files are
	// already present (e.g. from a prior `make wasm-stage`), this
	// is a no-op.
	if err := ensureWASMArtifacts(sourceDir, p.cfg.Version, p.cfg.Commit, p.cfg.StatusGitHub, p.cfg.Tracing); err != nil {
		return nil, fmt.Errorf("staging WASM artifacts: %w", err)
	}

	// Version metadata is stamped into the WASM binary via -ldflags
	// during go build (see buildWASM). No runtime injection needed —
	// the version is compiled into mintcore.Version / mintcore.Commit,
	// matching how writeVersionGoToZip works for GCF deploys.

	// Reconcile the WAF rules before anything else changes in
	// Cloudflare (Worker deploy, secret upload, custom domain). The WAF
	// credential (CLOUDFLARE_API_TOKEN or the cf CLI profile) can lack
	// the Zone WAF Edit permission, which only a write reveals; running
	// the reconcile first means that failure cannot leave a partial
	// deployment. The rules only match the custom domain hostname, so
	// they are harmless before the hostname is attached.
	if p.cfg.WAF != WAFUnchanged {
		zoneID, err := p.resolveZoneID(ctx, p.ensureCFAPI())
		if err != nil {
			return nil, err
		}
		res, err := reconcileMintWAF(ctx, p.ensureWAFAPI(), zoneID, p.cfg.CustomDomain, p.cfg.WAF)
		p.wafResult = res
		if err != nil {
			return nil, fmt.Errorf("reconciling WAF custom rules for %s: %w", p.cfg.CustomDomain, err)
		}
	}

	// For preview deploys, check whether the Worker script exists. If it
	// does not, perform a one-time minimal durable deploy so that the
	// subsequent preview `wrangler versions upload` can succeed.
	// Without this bootstrap step, wrangler rejects the preview upload
	// with: "You cannot upload a new version of a Worker that does not
	// yet exist. Please run the `deploy` command first."
	if p.cfg.PreviewAlias != "" {
		exists, existsErr := p.wrangler.WorkerExists(ctx, p.cfg.WorkerName)
		if existsErr != nil {
			return nil, fmt.Errorf("checking worker existence: %w", existsErr)
		}
		if !exists {
			// Bootstrap: create an empty durable Worker script shell
			// so wrangler versions upload can target it. The bootstrap
			// deploy intentionally sets NO env vars — mint configuration
			// (PER_REPO_WIF_REPOS, ROLE_APP_IDS, etc.) applies only to
			// the preview version deployed immediately after. This
			// prevents dual-enrollment when a later per-repo preview
			// inherits env vars from the durable script via --keep-vars.
			if _, err := p.wrangler.Deploy(ctx, sourceDir, p.cfg.WorkerName, "", nil, nil); err != nil {
				return nil, fmt.Errorf("bootstrap durable deploy for new worker: %w", err)
			}
		}
	}

	url, err := p.wrangler.Deploy(ctx, sourceDir, p.cfg.WorkerName, p.cfg.PreviewAlias, p.cfg.EnvVars, p.cfg.Secrets)
	if err != nil {
		return nil, fmt.Errorf("deploying worker: %w", err)
	}

	// Attach custom domain for durable deploys. Preview deploys use
	// bare workers.dev hostnames where custom domains do not apply.
	if p.cfg.CustomDomain != "" && p.cfg.DeployMode == DeployDurable {
		cfAPI := p.ensureCFAPI()

		zoneID, err := p.resolveZoneID(ctx, cfAPI)
		if err != nil {
			return nil, err
		}

		if err := p.attachCustomDomain(ctx, cfAPI, zoneID); err != nil {
			return nil, err
		}

		// When a custom domain is configured, use it as the mint URL
		// instead of the workers.dev URL.
		url = "https://" + p.cfg.CustomDomain
	}

	return map[string]string{
		"FULLSEND_MINT_URL": url,
	}, nil
}

// ReplacedDNSRecords returns the DNS records Provision deleted to
// resolve a custom-domain DNS conflict. It is empty unless
// Config.ReplaceConflictingDNS was set and a conflict was resolved.
func (p *Provisioner) ReplacedDNSRecords() []DNSRecord {
	return p.replacedDNSRecords
}

// WAFResult returns the WAF custom rule changes Provision made. It is
// zero unless Config.WAF was WAFEnable or WAFDisable; on a failed
// reconcile it counts the changes made before the failure.
func (p *Provisioner) WAFResult() WAFResult {
	return p.wafResult
}

// customDomainBlockingRecordTypes are the DNS record types that occupy
// a hostname's address and so block a Workers Custom Domain, which
// creates its own proxied record for the hostname. Other types (TXT,
// MX, CAA, ...) are never deleted.
var customDomainBlockingRecordTypes = map[string]bool{
	"A":     true,
	"AAAA":  true,
	"CNAME": true,
}

// attachCustomDomain attaches CustomDomain to the Worker. When
// ReplaceConflictingDNS is set and Cloudflare reports a DNS conflict,
// it deletes the conflicting records and retries the attachment once.
func (p *Provisioner) attachCustomDomain(ctx context.Context, cfAPI CloudflareAPIClient, zoneID string) error {
	err := cfAPI.AttachCustomDomain(ctx, p.cfg.AccountID, p.cfg.WorkerName, zoneID, p.cfg.CustomDomain)
	if err == nil {
		return nil
	}
	if !p.cfg.ReplaceConflictingDNS || !IsCustomDomainDNSConflict(err) {
		return fmt.Errorf("attaching custom domain: %w", err)
	}

	if replaceErr := p.replaceConflictingDNSRecords(ctx, cfAPI, zoneID); replaceErr != nil {
		return fmt.Errorf("attaching custom domain: %w; replacing conflicting DNS records failed: %w", err, replaceErr)
	}

	if err := cfAPI.AttachCustomDomain(ctx, p.cfg.AccountID, p.cfg.WorkerName, zoneID, p.cfg.CustomDomain); err != nil {
		return fmt.Errorf("attaching custom domain after replacing conflicting DNS records: %w", err)
	}
	return nil
}

// replaceConflictingDNSRecords deletes the A, AAAA and CNAME records
// named exactly CustomDomain. It deletes nothing and returns an error
// when the state is not the expected one: the lookup fails, a
// candidate record has no ID, or no blocking record exists (so the
// reported conflict has a cause this code does not handle).
func (p *Provisioner) replaceConflictingDNSRecords(ctx context.Context, cfAPI CloudflareAPIClient, zoneID string) error {
	hostname := p.cfg.CustomDomain
	p.replacedDNSRecords = nil
	records, err := cfAPI.ListDNSRecords(ctx, zoneID, hostname)
	if err != nil {
		return err
	}

	var conflicting []DNSRecord
	for _, r := range records {
		if !sameHostname(r.Name, hostname) || !customDomainBlockingRecordTypes[strings.ToUpper(r.Type)] {
			continue
		}
		if r.ID == "" {
			return fmt.Errorf("%s record for %s has no ID; refusing to delete DNS records", r.Type, hostname)
		}
		conflicting = append(conflicting, r)
	}
	if len(conflicting) == 0 {
		return fmt.Errorf("no A, AAAA or CNAME record named %s found; refusing to delete DNS records for an unrecognized conflict", hostname)
	}

	for _, r := range conflicting {
		if err := cfAPI.DeleteDNSRecord(ctx, zoneID, r.ID); err != nil {
			return fmt.Errorf("deleting %s record for %s (%d of %d records deleted): %w", r.Type, hostname, len(p.replacedDNSRecords), len(conflicting), err)
		}
		p.replacedDNSRecords = append(p.replacedDNSRecords, r)
	}
	return nil
}

// StoreAgentPEM stores a role's PEM key as a Cloudflare Worker secret
// via wrangler secret put. Secret names follow the convention
// <ROLE>_APP_PEM (e.g. CODER_APP_PEM).
//
// This method is intended for durable (non-preview) deploys. For preview
// deploys, pass secrets via Config.Secrets so they are included in the
// wrangler versions upload --secrets-file call, because wrangler secret
// put does not support --preview-alias.
func (p *Provisioner) StoreAgentPEM(ctx context.Context, role string, pemData []byte) error {
	if err := mintcore.ValidateRoleName(role); err != nil {
		return fmt.Errorf("invalid role name %q: %w", role, err)
	}
	secretName := pemSecretName(role)
	if err := p.wrangler.PutSecret(ctx, p.cfg.WorkerName, secretName, pemData); err != nil {
		return fmt.Errorf("storing PEM secret %s: %w", secretName, err)
	}
	return nil
}

// StoreTraceHeaders stores OTLP collector authentication headers via
// wrangler secret put, under the secret name stamped into this build
// (Config.Tracing.HeadersSecret, default TraceHeadersSecretName). Only
// the build stamped with that name reads the secret, so the headers are
// bound to this deploy's endpoint even if another deploy replaces the
// Worker concurrently. Like StoreAgentPEM it is for durable deploys
// only; preview deploys pass the secret via Config.Secrets so it is
// scoped to the preview version.
func (p *Provisioner) StoreTraceHeaders(ctx context.Context, headers []byte) error {
	name := p.cfg.Tracing.HeadersSecret
	if name == "" {
		name = TraceHeadersSecretName
	}
	if err := p.wrangler.PutSecret(ctx, p.cfg.WorkerName, name, headers); err != nil {
		return fmt.Errorf("storing secret %s: %w", name, err)
	}
	return nil
}

// Teardown cleans up a Worker deployment.
//
// For preview deploys (DeployPreview): abandons the preview alias
// without deleting the durable Worker script, which is shared with
// production. The alias is simply left unrouted.
//
// For durable deploys (DeployDurable): deletes the Worker script and
// all associated bindings/secrets via `wrangler delete`.
func (p *Provisioner) Teardown(ctx context.Context) error {
	if err := p.validate(); err != nil {
		return err
	}

	switch p.cfg.DeployMode {
	case DeployPreview:
		// Preview-alias teardown: abandon the alias without deleting the
		// durable Worker script, which is shared with production.
		return nil
	case DeployDurable:
		// Remove custom domain before deleting the Worker.
		if p.cfg.CustomDomain != "" {
			cfAPI := p.ensureCFAPI()

			if err := cfAPI.RemoveCustomDomain(ctx, p.cfg.AccountID, p.cfg.CustomDomain); err != nil {
				return fmt.Errorf("removing custom domain: %w", err)
			}
		}
		return p.wrangler.Delete(ctx, p.cfg.WorkerName)
	default:
		return fmt.Errorf("unknown deploy mode for teardown")
	}
}

// validate checks that the Config has all required fields.
func (p *Provisioner) validate() error {
	if p.cfg.AccountID == "" {
		return fmt.Errorf("CLOUDFLARE_ACCOUNT_ID is required (set via environment variable)")
	}
	if !ValidateWorkerName(p.cfg.WorkerName) {
		return fmt.Errorf("invalid Worker name %q: must be 2-63 lowercase alphanumeric characters or hyphens", p.cfg.WorkerName)
	}
	// Guard against DeployPreview with an empty alias: Provision routes
	// on PreviewAlias (empty → durable deploy) while Teardown routes on
	// DeployMode (DeployPreview → delete). This mismatch would cause a
	// durable deploy followed by a destructive teardown.
	if p.cfg.DeployMode == DeployPreview && p.cfg.PreviewAlias == "" {
		return fmt.Errorf("DeployPreview requires a non-empty PreviewAlias")
	}
	// Guard against the inverse: DeployDurable with a non-empty alias.
	// Provision routes on PreviewAlias (non-empty → preview deploy) while
	// Teardown routes on DeployMode (DeployDurable → full Worker deletion).
	// This mismatch would cause a preview deploy followed by a destructive
	// full-Worker deletion.
	if p.cfg.DeployMode != DeployPreview && p.cfg.PreviewAlias != "" {
		return fmt.Errorf("PreviewAlias %q requires DeployMode=DeployPreview", p.cfg.PreviewAlias)
	}
	// Guard against durable deploy with inline secrets. Durable deploys
	// store secrets via StoreAgentPEM after deploy completes — the
	// deployDurable path does not pass secrets to wrangler. Non-nil
	// Secrets here would be silently dropped.
	if p.cfg.DeployMode == DeployDurable && len(p.cfg.Secrets) > 0 {
		return fmt.Errorf("Config.Secrets must be empty for durable deploys; use StoreAgentPEM after deploy instead")
	}
	// Guard against preview deploy with custom domain. Custom domains
	// are zone-scoped and apply only to durable Workers — preview
	// deploys use bare workers.dev hostnames.
	if p.cfg.CustomDomain != "" && p.cfg.DeployMode == DeployPreview {
		return fmt.Errorf("CustomDomain is not supported for preview deploys (use durable deploy mode)")
	}
	// Guard against ZoneID without CustomDomain. ZoneID is only
	// meaningful when a CustomDomain is configured — setting it
	// alone has no effect and likely indicates a config error.
	if p.cfg.ZoneID != "" && p.cfg.CustomDomain == "" {
		return fmt.Errorf("CustomDomain is required when ZoneID is set")
	}
	// ReplaceConflictingDNS only acts on a custom-domain attachment.
	if p.cfg.ReplaceConflictingDNS && p.cfg.CustomDomain == "" {
		return fmt.Errorf("CustomDomain is required when ReplaceConflictingDNS is set")
	}
	// WAF rules are zone-scoped and keyed to the custom domain.
	if p.cfg.WAF != WAFUnchanged {
		if p.cfg.DeployMode != DeployDurable {
			return fmt.Errorf("WAF changes are not supported for preview deploys (use durable deploy mode)")
		}
		if p.cfg.CustomDomain == "" {
			return fmt.Errorf("CustomDomain is required when WAF is set")
		}
		if IsWorkersDevHostname(p.cfg.CustomDomain) {
			return fmt.Errorf("WAF changes are not supported for workers.dev hostnames (%s)", p.cfg.CustomDomain)
		}
	}
	// Validate custom domain hostname syntax when provided.
	if p.cfg.CustomDomain != "" && !ValidateHostname(p.cfg.CustomDomain) {
		return fmt.Errorf("invalid CustomDomain %q: must be a valid DNS hostname (e.g. mint.fullsend.sh)", p.cfg.CustomDomain)
	}
	if p.cfg.Tracing.Endpoint != "" {
		if err := ValidateTraceEndpoint(p.cfg.Tracing.Endpoint); err != nil {
			return err
		}
		if strings.ContainsAny(p.cfg.Tracing.Deployment, " \t\r\n\"'`\\") {
			return fmt.Errorf("invalid trace deployment name %q", p.cfg.Tracing.Deployment)
		}
		if s := p.cfg.Tracing.HeadersSecret; s != "" && !traceHeadersSecretNamePattern.MatchString(s) {
			return fmt.Errorf("invalid trace headers secret name %q", s)
		}
	}
	return nil
}

// resolveSourceDir returns the path to the Worker source directory,
// either from Config.SourceDir or by extracting embedded files to
// a temp directory. Returns a cleanup function for temp dirs.
//
// When SourceDir points to a checkout directory, the source is copied
// to a temp directory so that auto-staged WASM artifacts and generated
// WASM artifacts do not pollute the checkout.
func (p *Provisioner) resolveSourceDir() (string, func(), error) {
	if p.cfg.SourceDir != "" {
		if err := validateSourceDir(p.cfg.SourceDir); err != nil {
			return "", nil, err
		}
		// Copy to temp dir so WASM staging
		// do not modify the original source directory.
		tmpDir, err := os.MkdirTemp("", "fullsend-cf-worker-*")
		if err != nil {
			return "", nil, fmt.Errorf("creating temp dir: %w", err)
		}
		cleanup := func() { os.RemoveAll(tmpDir) }
		if err := copyDir(p.cfg.SourceDir, tmpDir); err != nil {
			cleanup()
			return "", nil, fmt.Errorf("copying source dir: %w", err)
		}
		return tmpDir, cleanup, nil
	}

	// Extract embedded source to temp directory.
	tmpDir, err := os.MkdirTemp("", "fullsend-cf-worker-*")
	if err != nil {
		return "", nil, fmt.Errorf("creating temp dir: %w", err)
	}
	cleanup := func() { os.RemoveAll(tmpDir) }

	if err := extractEmbeddedSource(tmpDir); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("extracting embedded source: %w", err)
	}

	return tmpDir, cleanup, nil
}

// extractEmbeddedSource writes the embedded Worker source files to dir.
func extractEmbeddedSource(dir string) error {
	for _, path := range embeddedWorkerFiles {
		data, err := embeddedWorkerSource.ReadFile(path)
		if err != nil {
			return fmt.Errorf("reading embedded %s: %w", path, err)
		}

		// Strip the "workersrc/" prefix for the extraction path.
		relPath := strings.TrimPrefix(path, "workersrc/")
		destPath := filepath.Join(dir, relPath)

		if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
			return fmt.Errorf("creating directory for %s: %w", relPath, err)
		}
		if err := os.WriteFile(destPath, data, 0o644); err != nil {
			return fmt.Errorf("writing %s: %w", relPath, err)
		}
	}
	return nil
}

// wasmArtifacts lists the WASM files required in the Worker source
// directory at deploy time.
var wasmArtifacts = []string{"mintcore.wasm", "wasm_exec.js"}

// BuildWASMFn is the function used to compile mintcore.wasm from
// cmd/mint-wasm. Override in tests to avoid requiring a full Go
// toolchain and the mint-wasm source tree. Version, commit, and
// status auth config are stamped into the binary via -ldflags,
// mirroring how writeVersionGoToZip works for GCF deploys.
var BuildWASMFn = buildWASM

// CopyWASMExecFn is the function used to copy wasm_exec.js from the
// Go toolchain into the Worker source directory. Override in tests.
var CopyWASMExecFn = copyWASMExec

// execCombinedOutputFn runs a prepared *exec.Cmd and returns its
// combined stdout+stderr. Override in tests to avoid requiring a
// real cross-compile toolchain.
var execCombinedOutputFn = func(cmd *exec.Cmd) ([]byte, error) {
	return cmd.CombinedOutput()
}

// ensureWASMArtifacts checks whether mintcore.wasm and wasm_exec.js
// are present in dir. If either is missing, it auto-builds/copies
// them so that `mint deploy --platform=cloudflare` is self-contained.
// When both are already present (e.g. from `make wasm-stage`), this
// is a no-op — except that a traces endpoint always forces a rebuild of
// mintcore.wasm, because a pre-staged binary does not carry the stamped
// tracing settings.
func ensureWASMArtifacts(dir, version, commit string, statusGitHub StatusGitHubAuth, tracing TracingStamp) error {
	wasmPath := filepath.Join(dir, "mintcore.wasm")
	execPath := filepath.Join(dir, "wasm_exec.js")

	wasmOK := fileExistsAndNonEmpty(wasmPath) && tracing.Endpoint == ""
	execOK := fileExistsAndNonEmpty(execPath)
	if wasmOK && execOK {
		return nil // already staged
	}

	if !wasmOK {
		if err := BuildWASMFn(wasmPath, version, commit, statusGitHub, tracing); err != nil {
			return fmt.Errorf("auto-building mintcore.wasm: %w", err)
		}
	}
	if !execOK {
		if err := CopyWASMExecFn(execPath); err != nil {
			return fmt.Errorf("copying wasm_exec.js: %w", err)
		}
	}
	return nil
}

// wasmLDFlags returns the -ldflags value for compiling the mintcore WASM
// binary. Includes -s -w to strip debug info (reduces gzip size by ~30%)
// and -X flags to stamp version metadata into the binary.
func wasmLDFlags(version, commit string, statusGitHub StatusGitHubAuth) string {
	flags := fmt.Sprintf(
		"-s -w "+
			"-X github.com/fullsend-ai/fullsend/internal/mintcore.Version=%s "+
			"-X github.com/fullsend-ai/fullsend/internal/mintcore.Commit=%s",
		version, commit)
	if statusGitHub.Group != "" {
		flags += fmt.Sprintf(" -X github.com/fullsend-ai/fullsend/internal/mintcore.StatusGitHubGroup=%s", statusGitHub.Group)
	}
	return flags
}

// traceLDFlags returns the -X flags that stamp the nonsecret tracing
// settings into cmd/mint-wasm. It returns "" when tracing is disabled.
// Collector header values are deliberately not a parameter: they must
// never be compiled into the binary.
func traceLDFlags(tracing TracingStamp) string {
	if tracing.Endpoint == "" {
		return ""
	}
	flags := fmt.Sprintf(" -X main.otlpTracesEndpoint=%s -X main.traceDeployment=%s", tracing.Endpoint, tracing.Deployment)
	if tracing.HeadersSecret != "" {
		flags += fmt.Sprintf(" -X main.otlpHeadersSecret=%s", tracing.HeadersSecret)
	}
	return flags
}

// buildWASM compiles the mintcore WASM binary from cmd/mint-wasm.
// The binary is written to outPath. Version and commit are stamped
// into the binary via -ldflags (mintcore.Version and mintcore.Commit),
// matching the GCF approach of compiling version data into the source.
// Debug info is stripped (-s -w) to reduce the gzip size.
func buildWASM(outPath, version, commit string, statusGitHub StatusGitHubAuth, tracing TracingStamp) error {
	args := []string{"build"}
	if statusGitHub.Group != "" {
		args = append(args, "-tags", "github")
	}
	args = append(args, "-ldflags", wasmLDFlags(version, commit, statusGitHub)+traceLDFlags(tracing), "-o", outPath, ".")
	cmd := exec.Command("go", args...)
	cmd.Dir = filepath.Join(findRepoRoot(), "cmd", "mint-wasm")
	cmd.Env = append(os.Environ(), "GOOS=js", "GOARCH=wasm")
	output, err := execCombinedOutputFn(cmd)
	if err != nil {
		return fmt.Errorf("go build cmd/mint-wasm: %s\n%s", err, string(output))
	}
	return nil
}

// copyWASMExec copies wasm_exec.js from the Go toolchain (GOROOT) to
// destPath. This file bootstraps the Go WASM runtime in the Worker.
func copyWASMExec(destPath string) error {
	goRoot := os.Getenv("GOROOT")
	if goRoot == "" {
		// Discover GOROOT from the go binary.
		out, err := exec.Command("go", "env", "GOROOT").Output()
		if err != nil {
			return fmt.Errorf("determining GOROOT: %w", err)
		}
		goRoot = strings.TrimSpace(string(out))
	}
	srcPath := filepath.Join(goRoot, "lib", "wasm", "wasm_exec.js")
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return fmt.Errorf("reading %s: %w", srcPath, err)
	}
	return os.WriteFile(destPath, data, 0o644)
}

// findRepoRoot walks up from the current working directory looking for
// the repository root (identified by go.mod containing the fullsend
// module). Falls back to cwd if not found.
func findRepoRoot() string {
	dir, err := os.Getwd()
	if err != nil {
		return "."
	}
	for {
		goMod := filepath.Join(dir, "go.mod")
		if data, err := os.ReadFile(goMod); err == nil {
			if strings.Contains(string(data), "github.com/fullsend-ai/fullsend") {
				return dir
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "."
}

// fileExistsAndNonEmpty returns true if path exists and has size > 0.
func fileExistsAndNonEmpty(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Size() > 0
}

// copyDir recursively copies src directory contents into dst.
// dst must already exist. Files are copied; symlinks are skipped.
func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relPath, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		destPath := filepath.Join(dst, relPath)

		if d.IsDir() {
			return os.MkdirAll(destPath, 0o755)
		}
		// Skip symlinks and non-regular files.
		if !d.Type().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("reading %s: %w", relPath, err)
		}
		return os.WriteFile(destPath, data, 0o644)
	})
}

// validateSourceDir checks that a source directory contains the
// required Worker files.
func validateSourceDir(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("source-dir %q: %w", dir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("source-dir %q is not a directory", dir)
	}

	required := []string{
		"src/index.ts",
		"wrangler.toml",
		"package.json",
	}
	for _, name := range required {
		path := filepath.Join(dir, name)
		if _, err := os.Stat(path); err != nil {
			return fmt.Errorf("source-dir missing required file %s: %w", name, err)
		}
	}
	return nil
}

// pemSecretName returns the Cloudflare Worker secret name for a role's
// PEM key. Follows the convention <ROLE>_APP_PEM with hyphens mapped
// to underscores (CF secret names must be valid JS identifiers).
func pemSecretName(role string) string {
	return mintcore.RoleIdentifier(mintcore.PemSecretRole(role)) + "_APP_PEM"
}

// ValidateWorkerName checks if a string is a valid CF Worker name.
func ValidateWorkerName(name string) bool {
	return workerNamePattern.MatchString(name)
}

// previewAliasPattern validates Cloudflare preview alias names.
// Aliases must be lowercase alphanumeric with hyphens, 2-63 chars —
// same constraints as Worker names since the alias appears in the URL.
var previewAliasPattern = workerNamePattern

// ValidatePreviewAlias checks if a string is a valid CF preview alias.
func ValidatePreviewAlias(alias string) bool {
	return previewAliasPattern.MatchString(alias)
}

// DefaultWorkerSourceDir returns the default path to the Worker source
// directory. This assumes the CLI is run from the repository root.
func DefaultWorkerSourceDir() string {
	return filepath.Join("internal", "dispatch", "cf", "workersrc")
}

// ValidateCloudflareEnv checks that required Cloudflare environment
// variables are set. Returns an error listing all missing variables.
//
// Deprecated: Use ResolveCloudflareAuth which also accepts Wrangler OAuth
// sessions as an alternative to CLOUDFLARE_API_TOKEN.
func ValidateCloudflareEnv() error {
	var missing []string
	if os.Getenv("CLOUDFLARE_ACCOUNT_ID") == "" {
		missing = append(missing, "CLOUDFLARE_ACCOUNT_ID")
	}
	if os.Getenv("CLOUDFLARE_API_TOKEN") == "" {
		missing = append(missing, "CLOUDFLARE_API_TOKEN")
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required Cloudflare environment variables: %s", strings.Join(missing, ", "))
	}
	return nil
}

// WranglerWhoamiFn is the function used to run `wrangler whoami`.
// Override in tests to avoid needing a real wrangler installation.
var WranglerWhoamiFn = runWranglerWhoami

// runWranglerWhoami executes `npx wrangler whoami` and returns the
// combined stdout+stderr output.
func runWranglerWhoami(ctx context.Context) (string, error) {
	cmd := wranglerCommand(ctx, "whoami")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// ResolveCloudflareAuth resolves Cloudflare authentication and returns
// the account ID. It prefers explicit environment variables when set, but
// falls back to a Wrangler OAuth session (from 'wrangler login') when
// CLOUDFLARE_API_TOKEN is absent.
//
// Resolution order:
//  1. CLOUDFLARE_API_TOKEN + CLOUDFLARE_ACCOUNT_ID env vars → use both
//  2. CLOUDFLARE_API_TOKEN set, CLOUDFLARE_ACCOUNT_ID unset → error
//  3. CLOUDFLARE_API_TOKEN unset → check for Wrangler session via whoami
//     a. If CLOUDFLARE_ACCOUNT_ID is set → use it
//     b. If whoami output contains exactly one account → use its ID
//     c. Otherwise → error with guidance
func ResolveCloudflareAuth(ctx context.Context) (accountID string, err error) {
	token := os.Getenv("CLOUDFLARE_API_TOKEN")
	envAccountID := os.Getenv("CLOUDFLARE_ACCOUNT_ID")

	if token != "" {
		// Explicit API token — require account ID too.
		if envAccountID == "" {
			return "", fmt.Errorf("CLOUDFLARE_API_TOKEN is set but CLOUDFLARE_ACCOUNT_ID is missing; set both for API-token auth")
		}
		return envAccountID, nil
	}

	// No API token — check for Wrangler OAuth session.
	whoamiOut, whoamiErr := WranglerWhoamiFn(ctx)
	if whoamiErr != nil {
		if envAccountID != "" {
			return "", fmt.Errorf("CLOUDFLARE_API_TOKEN is not set and 'wrangler whoami' failed: %w\nSet CLOUDFLARE_API_TOKEN or run 'wrangler login' first", whoamiErr)
		}
		return "", fmt.Errorf("no Cloudflare credentials: CLOUDFLARE_API_TOKEN is not set and 'wrangler whoami' failed: %w\nEither set CLOUDFLARE_API_TOKEN + CLOUDFLARE_ACCOUNT_ID, or run 'wrangler login'", whoamiErr)
	}

	// Wrangler session is valid. Resolve account ID.
	if envAccountID != "" {
		return envAccountID, nil
	}

	// Try to parse account ID from whoami output.
	// `wrangler whoami` typically prints lines like:
	//   │ Account Name    │ Account ID                       │
	//   │ My Account      │ abc123def456                     │
	parsed := parseWranglerWhoamiAccountID(whoamiOut)
	if parsed == "" {
		return "", fmt.Errorf("wrangler login session is active but CLOUDFLARE_ACCOUNT_ID is not set and could not be auto-detected from 'wrangler whoami' output; set CLOUDFLARE_ACCOUNT_ID explicitly")
	}
	return parsed, nil
}

// parseWranglerWhoamiAccountID extracts the account ID from wrangler
// whoami output. Returns the account ID if exactly one is found, or
// empty string if zero or multiple accounts are present (the user must
// set CLOUDFLARE_ACCOUNT_ID explicitly in that case).
func parseWranglerWhoamiAccountID(output string) string {
	// wrangler whoami prints a table like:
	//   ┌──────────────────┬──────────────────────────────────┐
	//   │ Account Name     │ Account ID                       │
	//   ├──────────────────┼──────────────────────────────────┤
	//   │ My Account       │ abc123def456789...               │
	//   └──────────────────┴──────────────────────────────────┘
	//
	// We look for lines with exactly two pipe-delimited cells where
	// the second cell looks like a 32-char hex account ID.
	var accountIDs []string
	for line := range strings.SplitSeq(output, "\n") {
		parts := strings.Split(line, "│")
		if len(parts) < 3 {
			continue
		}
		// The second column (parts[2]) is the Account ID.
		candidate := strings.TrimSpace(parts[2])
		if len(candidate) == 32 && isHex(candidate) {
			accountIDs = append(accountIDs, candidate)
		}
	}
	if len(accountIDs) == 1 {
		return accountIDs[0]
	}
	return ""
}

// isHex returns true if s consists entirely of hexadecimal characters.
func isHex(s string) bool {
	for _, c := range s {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return len(s) > 0
}

// --- LiveWranglerRunner ---

// LiveWranglerRunner executes wrangler commands via the CLI.
type LiveWranglerRunner struct {
	// AccountID is passed to wrangler via CLOUDFLARE_ACCOUNT_ID.
	AccountID string
}

// NewLiveWranglerRunner creates a runner that uses the real wrangler CLI.
func NewLiveWranglerRunner(accountID string) *LiveWranglerRunner {
	return &LiveWranglerRunner{AccountID: accountID}
}

// Deploy deploys a Worker from sourceDir using wrangler.
//
// When previewAlias is non-empty, uses `wrangler versions upload` with
// `--preview-alias=<alias>` for a preview deploy. The preview URL
// includes the account's workers.dev subdomain:
// https://<alias>-<workerName>.<subdomain>.workers.dev
//
// When previewAlias is empty, uses `wrangler deploy` for a durable
// production deploy.
//
// When secrets is non-empty, writes them to a temporary JSON file and
// passes --secrets-file. This is the only way to attach secrets to a
// preview version, since wrangler secret put does not support
// --preview-alias.
func (r *LiveWranglerRunner) Deploy(ctx context.Context, sourceDir, workerName string, previewAlias string, envVars map[string]string, secrets map[string][]byte) (string, error) {
	if previewAlias != "" {
		return r.deployPreview(ctx, sourceDir, workerName, previewAlias, envVars, secrets)
	}
	return r.deployDurable(ctx, sourceDir, workerName, envVars, secrets)
}

// deployDurable performs a production deploy via `wrangler deploy`.
// Secrets passed here are stored via separate PutSecret calls by the
// caller (Provisioner or CLI) after deploy completes — wrangler deploy
// does not support --secrets-file. The secrets parameter is accepted
// for interface consistency but not used in the deploy command.
func (r *LiveWranglerRunner) deployDurable(ctx context.Context, sourceDir, workerName string, envVars map[string]string, _ map[string][]byte) (string, error) {
	args := []string{"deploy", "--name", workerName}
	// Always pass --keep-vars to preserve existing Worker secrets
	// (e.g. PEM keys stored via StoreAgentPEM). Without this flag,
	// wrangler overwrites all bindings on each deploy, wiping secrets.
	args = append(args, "--keep-vars")

	// Pass env vars to wrangler via --var flags.
	for k, v := range envVars {
		args = append(args, "--var", fmt.Sprintf("%s:%s", k, v))
	}

	cmd := wranglerCommand(ctx, args...)
	cmd.Dir = sourceDir
	cmd.Env = append(os.Environ(),
		"CLOUDFLARE_ACCOUNT_ID="+r.AccountID,
	)

	output, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("wrangler deploy failed: %s\n%s", err, string(output))
	}

	// Parse the Worker URL from wrangler output. Wrangler prints the
	// full URL including the account's workers.dev subdomain (e.g.
	// https://<worker>.<subdomain>.workers.dev).
	url := parseWorkerURL(string(output), workerName)
	if url != "" {
		return url, nil
	}

	// Fallback: resolve the account's workers.dev subdomain via the
	// Cloudflare API and construct the URL.
	subdomain, subErr := ResolveWorkersSubdomainFn(ctx, r.AccountID)
	if subErr != nil {
		return "", fmt.Errorf("wrangler output did not contain Worker URL and subdomain lookup failed: %w", subErr)
	}
	return fmt.Sprintf("https://%s.%s.workers.dev", workerName, subdomain), nil
}

// deployPreview performs a preview deploy via `wrangler versions upload`.
// When secrets are provided, they are written to a temporary JSON file
// and passed via --secrets-file. This is the only way to attach secrets
// to a preview version because wrangler secret put does not support
// --preview-alias.
//
// Preview deploys do NOT use --keep-vars. Each preview version must be
// self-contained: only the --var env vars and --secrets-file PEMs passed
// in this deploy are applied. Without this isolation, sequential preview
// uploads to different aliases would inherit env vars from the prior
// preview via --keep-vars, causing cross-preview contamination (one
// preview ends up with another's PER_REPO_WIF_REPOS, etc.).
//
// Durable deploys DO use --keep-vars (see deployDurable) so that secrets
// stored via StoreAgentPEM are not wiped on redeploy.
func (r *LiveWranglerRunner) deployPreview(ctx context.Context, sourceDir, workerName, previewAlias string, envVars map[string]string, secrets map[string][]byte) (string, error) {
	args := []string{"versions", "upload", "--name", workerName}
	args = append(args, fmt.Sprintf("--preview-alias=%s", previewAlias))

	// Pass env vars to wrangler via --var flags.
	for k, v := range envVars {
		args = append(args, "--var", fmt.Sprintf("%s:%s", k, v))
	}

	// Pass secrets via --secrets-file when present.
	if len(secrets) > 0 {
		secretsPath, cleanup, err := writeSecretsFile(secrets)
		if err != nil {
			return "", fmt.Errorf("preparing secrets file: %w", err)
		}
		defer cleanup()
		args = append(args, fmt.Sprintf("--secrets-file=%s", secretsPath))
	}

	cmd := wranglerCommand(ctx, args...)
	cmd.Dir = sourceDir
	cmd.Env = append(os.Environ(),
		"CLOUDFLARE_ACCOUNT_ID="+r.AccountID,
	)

	output, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("wrangler versions upload failed: %s\n%s", err, string(output))
	}

	// Parse the preview URL from wrangler output. The preview URL
	// includes the account's workers.dev subdomain (e.g.
	// https://<alias>-<worker>.<subdomain>.workers.dev), which we
	// cannot construct without knowing the subdomain. Parsing from
	// wrangler output is auth-transparent: it works for both API-token
	// and Wrangler-login auth modes.
	if url := parsePreviewURL(string(output), previewAlias); url != "" {
		return url, nil
	}

	// Wrangler output didn't contain a parseable preview URL. Fall
	// back to resolving the account's workers.dev subdomain via the
	// Cloudflare API and constructing the URL.
	subdomain, subErr := ResolveWorkersSubdomainFn(ctx, r.AccountID)
	if subErr != nil {
		return "", fmt.Errorf("wrangler output did not contain preview URL and subdomain lookup failed: %w", subErr)
	}
	return fmt.Sprintf("https://%s-%s.%s.workers.dev", previewAlias, workerName, subdomain), nil
}

// PutSecret stores a secret value on the durable Worker via wrangler
// secret put. This command does not support --preview-alias; for preview
// deploys, pass secrets through Deploy's secrets parameter instead.
func (r *LiveWranglerRunner) PutSecret(ctx context.Context, workerName, secretName string, value []byte) error {
	cmd := wranglerCommand(ctx, "secret", "put", secretName, "--name", workerName)
	cmd.Stdin = strings.NewReader(string(value))
	cmd.Env = append(os.Environ(),
		"CLOUDFLARE_ACCOUNT_ID="+r.AccountID,
	)

	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("wrangler secret put failed: %s\n%s", err, string(output))
	}
	return nil
}

// Delete removes a Worker deployment via wrangler delete.
func (r *LiveWranglerRunner) Delete(ctx context.Context, workerName string) error {
	cmd := wranglerCommand(ctx, "delete", "--name", workerName, "--force")
	cmd.Env = append(os.Environ(),
		"CLOUDFLARE_ACCOUNT_ID="+r.AccountID,
	)

	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("wrangler delete failed: %s\n%s", err, string(output))
	}
	return nil
}

// WorkerExists checks whether a Worker script with the given name exists
// by running `npx wrangler versions list --name <workerName>`. If the
// command succeeds, the Worker exists. If it fails with a "not found"
// error, the Worker does not exist.
func (r *LiveWranglerRunner) WorkerExists(ctx context.Context, workerName string) (bool, error) {
	cmd := wranglerCommand(ctx, "versions", "list", "--name", workerName)
	cmd.Env = append(os.Environ(),
		"CLOUDFLARE_ACCOUNT_ID="+r.AccountID,
	)

	output, err := cmd.CombinedOutput()
	if err != nil {
		outStr := string(output)
		// wrangler returns a non-zero exit code with "not found" or
		// "does not exist" when the Worker script doesn't exist.
		lower := strings.ToLower(outStr)
		if strings.Contains(lower, "not found") ||
			strings.Contains(lower, "does not exist") ||
			strings.Contains(lower, "could not find") {
			return false, nil
		}
		return false, fmt.Errorf("checking worker existence: %s\n%s", err, outStr)
	}
	return true, nil
}

// PEMSecretsFromRoles converts a role-keyed PEM map (e.g. "coder" → PEM data)
// into a Cloudflare secret-name-keyed map (e.g. "CODER_APP_PEM" → PEM data)
// suitable for passing as Config.Secrets during deploy.
func PEMSecretsFromRoles(agentPEMs map[string][]byte) map[string][]byte {
	secrets := make(map[string][]byte, len(agentPEMs))
	for role, pem := range agentPEMs {
		secrets[pemSecretName(role)] = pem
	}
	return secrets
}

// writeSecretsFile writes secrets to a temporary JSON file suitable for
// wrangler's --secrets-file parameter. Returns the file path and a cleanup
// function that removes the file. The file is created with restrictive
// permissions (0600) since it may contain sensitive values like PEM keys.
func writeSecretsFile(secrets map[string][]byte) (string, func(), error) {
	// Convert []byte values to strings for JSON encoding.
	jsonMap := make(map[string]string, len(secrets))
	for k, v := range secrets {
		jsonMap[k] = string(v)
	}
	data, err := json.Marshal(jsonMap)
	if err != nil {
		return "", nil, fmt.Errorf("marshaling secrets: %w", err)
	}
	f, err := os.CreateTemp("", "wrangler-secrets-*.json")
	if err != nil {
		return "", nil, fmt.Errorf("creating temp file: %w", err)
	}
	path := f.Name()
	// Explicitly set restrictive permissions. os.CreateTemp uses 0600
	// by default on most platforms, but an explicit Chmod ensures this
	// holds regardless of umask or platform-specific behavior.
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		os.Remove(path)
		return "", nil, fmt.Errorf("setting permissions on secrets file: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(path)
		return "", nil, fmt.Errorf("writing secrets: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return "", nil, fmt.Errorf("closing secrets file: %w", err)
	}
	cleanup := func() { os.Remove(path) }
	return path, cleanup, nil
}

// parseWorkerURL extracts the deployed Worker URL from wrangler output.
func parseWorkerURL(output, _ string) string {
	// Wrangler prints the URL in various formats. Look for common patterns.
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimSpace(line)
		if strings.Contains(line, "workers.dev") && strings.Contains(line, "https://") {
			// Extract URL from the line.
			start := strings.Index(line, "https://")
			if start >= 0 {
				url := line[start:]
				// Trim trailing whitespace and punctuation.
				url = strings.TrimRight(url, " \t\n\r.,;")
				return url
			}
		}
	}
	return ""
}

// parsePreviewURL extracts a preview Worker URL from wrangler output by
// looking for a URL that contains the preview alias. This avoids false
// positives from the production Worker URL that wrangler may also print.
func parsePreviewURL(output, previewAlias string) string {
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimSpace(line)
		if !strings.Contains(line, "https://") || !strings.Contains(line, "workers.dev") {
			continue
		}
		start := strings.Index(line, "https://")
		if start < 0 {
			continue
		}
		url := strings.TrimRight(line[start:], " \t\n\r.,;")
		// Match only URLs that start with the preview alias to
		// distinguish from the production Worker URL.
		host := strings.TrimPrefix(url, "https://")
		if strings.HasPrefix(host, previewAlias+"-") {
			return url
		}
	}
	return ""
}

// ResolveWorkersSubdomainFn is the function used to resolve the workers.dev
// subdomain for a Cloudflare account. Override in tests to avoid real API
// calls.
var ResolveWorkersSubdomainFn = resolveWorkersSubdomain

// resolveWorkersSubdomain calls the Cloudflare API to get the account's
// workers.dev subdomain. Supports API-token auth via CLOUDFLARE_API_TOKEN
// env var; when absent, attempts to use Wrangler's authenticated path
// by running `npx wrangler subdomain` (which reads the Wrangler OAuth
// session).
func resolveWorkersSubdomain(ctx context.Context, accountID string) (string, error) {
	token := os.Getenv("CLOUDFLARE_API_TOKEN")
	if token != "" {
		return resolveSubdomainViaAPI(ctx, accountID, token)
	}

	// No API token — try wrangler's authenticated path.
	return resolveSubdomainViaWrangler(ctx)
}

// resolveSubdomainViaAPI calls GET /accounts/{account_id}/workers/subdomain
// using the Cloudflare API token.
func resolveSubdomainViaAPI(ctx context.Context, accountID, token string) (string, error) {
	url := fmt.Sprintf("https://api.cloudflare.com/client/v4/accounts/%s/workers/subdomain", accountID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("calling Cloudflare subdomain API: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("reading response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("Cloudflare subdomain API returned %d: %s", resp.StatusCode, string(body))
	}

	var result struct {
		Result struct {
			Subdomain string `json:"subdomain"`
		} `json:"result"`
		Success bool `json:"success"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return "", fmt.Errorf("parsing subdomain response: %w", err)
	}
	if !result.Success || result.Result.Subdomain == "" {
		return "", fmt.Errorf("Cloudflare subdomain API returned empty subdomain: %s", string(body))
	}
	return result.Result.Subdomain, nil
}

// resolveSubdomainViaWrangler runs `npx wrangler subdomain` and parses
// the subdomain from its output. This works when Wrangler is
// authenticated via `wrangler login` (OAuth session) without requiring
// CLOUDFLARE_API_TOKEN.
func resolveSubdomainViaWrangler(ctx context.Context) (string, error) {
	cmd := wranglerCommand(ctx, "subdomain")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("wrangler subdomain failed: %w\n%s", err, string(out))
	}
	subdomain := parseWranglerSubdomainOutput(string(out))
	if subdomain == "" {
		return "", fmt.Errorf("could not parse subdomain from wrangler output: %s", string(out))
	}
	return subdomain, nil
}

// parseWranglerSubdomainOutput extracts the subdomain from `wrangler
// subdomain` output. The command typically prints a line like:
//
//	<subdomain>.workers.dev
func parseWranglerSubdomainOutput(output string) string {
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasSuffix(line, ".workers.dev") {
			return strings.TrimSuffix(line, ".workers.dev")
		}
	}
	return ""
}

// --- Test support ---

// EmbeddedWorkerSource returns the embedded Worker source filesystem
// for testing embed integrity.
func EmbeddedWorkerSource() fs.FS {
	return embeddedWorkerSource
}
