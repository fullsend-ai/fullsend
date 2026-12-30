// openbao.go runs a feature-scoped OpenBao dev-mode server for the
// behaviour suite's Vault-backed runner secret scenarios (ADR 0155).
// Like the trace collector, the tested Fullsend workflows run on
// separate GitHub-hosted runners, so the server's API is published on
// the CI worker's loopback and exposed to them through a Cloudflare
// tunnel (TLS, which Vault connections require): a per-run named tunnel
// when one is configured (openbao_named_tunnel.go), otherwise a quick
// tunnel. The server
// authenticates the tested workflows with their job OIDC token through
// a JWT auth mount bound to the GitHub Actions issuer, the default
// Fullsend Vault audience and the leased repositories, and serves
// synthetic per-scenario KV v2 secrets under a dedicated prefix through
// a read-only policy. The random root token never leaves the CI worker:
// it reaches the container through podman's environment (never a
// command line) and is registered with the process redactor.
//
// A feature that exercises Vault starts one server, reuses it across
// its scenarios and stops it at feature or job cleanup; features that
// do not exercise Vault never start it.
//
// OpenBao has no OpenTelemetry support, so the server is configured
// with a stdout audit device that records the W3C traceparent and
// tracestate request headers unhashed. The Fullsend Vault client sends
// the run's trace context on every request, so each audit entry can be
// correlated with the run's trace. At Stop the server log (audit
// entries included) and the startup and memory measurements are saved
// under BEHAVIOUR_ARTIFACT_DIR/openbao/<container>/, with the root
// token masked, like the trace collector's log.
package install

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fullsend-ai/fullsend/internal/behaviourfail"
	"github.com/fullsend-ai/fullsend/internal/security"
	"github.com/fullsend-ai/fullsend/internal/vaultsecrets"
	"github.com/fullsend-ai/fullsend/internal/workflowcmd"
)

const (
	// envOpenBao controls the Vault behaviour scenarios: unset (auto)
	// enables them in GitHub Actions when podman is available;
	// false/0/off disables them; true/1/on requires them, so a missing
	// prerequisite fails instead of skipping.
	envOpenBao = "BEHAVIOUR_OPENBAO"

	// openBaoImage is the OpenBao server run under Podman in dev mode
	// (in-memory storage, unsealed, KV v2 mounted at secret/).
	openBaoImage = "quay.io/openbao/openbao:2.1.0"

	// openBaoRootTokenEnv carries the dev-mode root token into the
	// container. podman reads its value from its own environment
	// (-e NAME), so the token is never on a command line.
	openBaoRootTokenEnv = "BAO_DEV_ROOT_TOKEN_ID"

	// githubActionsOIDCIssuer is the issuer of the tested workflows' job
	// OIDC tokens. OpenBao fetches its signing keys through discovery.
	githubActionsOIDCIssuer = "https://token.actions.githubusercontent.com"

	// openBaoKVMount is the dev-mode KV v2 mount, and openBaoSecretPrefix
	// the prefix under it that holds the synthetic scenario secrets. The
	// runner policy grants read on that prefix only.
	openBaoKVMount      = "secret"
	openBaoSecretPrefix = "fullsend-bt"
	openBaoPolicy       = "fullsend-bt-runner"

	// openBaoTokenTTL bounds the tokens the runner obtains at login.
	openBaoTokenTTL = "10m"

	// openBaoAuditDevice is the path of the stdout file audit device, and
	// openBaoAuditedHeaders the request headers it records unhashed so
	// audit entries correlate with the caller's trace.
	openBaoAuditDevice = "stdout"

	// openBaoArtifactSubdir is the directory under BEHAVIOUR_ARTIFACT_DIR
	// that holds one subdirectory of artifacts per server.
	openBaoArtifactSubdir = "openbao"

	openBaoContainerPort = 8200
	openBaoStartTimeout  = 10 * time.Minute
	openBaoStopSeconds   = "10"
	openBaoStopTimeout   = 3 * time.Minute

	// openBaoTunnelAttempts and openBaoTunnelTimeout bound the quick
	// tunnel startup: a Cloudflare quick tunnel is a best-effort service
	// whose registration occasionally stalls, so an attempt that is not
	// ready in time is replaced by a new tunnel. Together they stay
	// within openBaoStartTimeout. openBaoTunnelLogLines is how much of a
	// failed tunnel's output is logged.
	openBaoTunnelAttempts = 3
	openBaoTunnelTimeout  = 2 * time.Minute
	openBaoTunnelLogLines = "50"
	openBaoTunnelLogWait  = 30 * time.Second

	// openBaoTunnelServiceRetryDelay is how long Start waits, after the
	// quick-tunnel service failed (a rate limit or no tunnel ID), before
	// it starts its one replacement tunnel. A second service failure
	// ends the start.
	openBaoTunnelServiceRetryDelay = 15 * time.Second

	// openBaoSkipAnnotationTitle is the title of the GitHub Actions
	// warning annotation printed when the Vault scenarios are skipped
	// because the quick-tunnel service is unavailable.
	openBaoSkipAnnotationTitle = "Vault scenarios skipped"
)

// errOpenBaoPollTimeout marks a poll that ran out of time, as opposed to
// one whose check failed.
var errOpenBaoPollTimeout = errors.New("timed out")

// getenvFunc is os.Getenv, replaceable in tests.
var getenvFunc = os.Getenv

// lookPathFunc is exec.LookPath and newOpenBaoFunc is newOpenBao,
// replaceable in tests.
var (
	lookPathFunc   = exec.LookPath
	newOpenBaoFunc = newOpenBao
)

// annotationOut is where StartVaultServer prints its GitHub Actions
// annotation: the process's stdout, replaceable in tests. The runner
// reads a line as a workflow command only when it starts with "::"
// after any leading whitespace, so the annotation is never printed
// through t.Logf or a scenario logger, which prefix their output.
var annotationOut io.Writer = os.Stdout

// openBaoAuditedHeaders are the W3C trace context headers the audit
// device records in clear text. They carry trace and span IDs only.
var openBaoAuditedHeaders = []string{"traceparent", "tracestate"}

// openBaoRunnerPolicy is the least-privilege ACL policy the JWT role
// attaches: read on the scenario secret prefix and nothing else.
const openBaoRunnerPolicy = `path "` + openBaoKVMount + `/data/` + openBaoSecretPrefix + `/*" {
  capabilities = ["read"]
}
`

// openBaoEnabled decides from the environment whether the Vault
// behaviour scenarios run. skip is a human-readable reason when they do
// not; a non-nil error means the configuration requires them but a
// prerequisite is missing, or the value is unsupported.
func openBaoEnabled(getenv func(string) string, lookPath func(string) (string, error)) (enabled bool, skip string, err error) {
	required := false
	switch v := strings.ToLower(strings.TrimSpace(getenv(envOpenBao))); v {
	case "":
	case "1", "true", "on":
		required = true
	case "0", "false", "off":
		return false, envOpenBao + " disables the Vault scenarios", nil
	default:
		return false, "", fmt.Errorf("%s: unsupported value %q (use true or false)", envOpenBao, v)
	}
	missing := ""
	if getenv("GITHUB_ACTIONS") != "true" {
		missing = "the tested workflows need a job-issued OIDC token, which only GitHub Actions provides"
	} else if _, lerr := lookPath("podman"); lerr != nil {
		missing = "podman not found"
	}
	if missing == "" {
		return true, "", nil
	}
	if required {
		return false, "", fmt.Errorf("%s requires the Vault scenarios, but %s", envOpenBao, missing)
	}
	return false, missing, nil
}

// openBaoRequired reports whether BEHAVIOUR_OPENBAO requires the Vault
// scenarios (true/1/on), so a start failure fails instead of skipping.
func openBaoRequired(getenv func(string) string) bool {
	switch strings.ToLower(strings.TrimSpace(getenv(envOpenBao))) {
	case "1", "true", "on":
		return true
	}
	return false
}

// quickTunnelServiceUnavailable reports whether err is, or wraps, a
// quick-tunnel service failure that quickTunnelServiceFailed marked,
// and names the failure in a few words for a skip reason.
func quickTunnelServiceUnavailable(err error) (string, bool) {
	var infra *behaviourfail.InfraError
	if !errors.As(err, &infra) {
		return "", false
	}
	switch infra.Reason {
	case quickTunnelRateLimitReason:
		return "rate limited", true
	case quickTunnelNoIDReason:
		return "no tunnel ID", true
	}
	return "", false
}

// openBao owns the OpenBao and tunnel containers and the server's
// configuration.
type openBao struct {
	logf         func(string, ...any)
	run          commandRunner
	httpClient   *http.Client
	freePort     func() (int, error)
	readyTimeout time.Duration
	pollInterval time.Duration
	now          func() time.Time
	artifactDir  string

	// tunnelAttempts is how many quick tunnels Start tries, each given
	// tunnelTimeout to report its hostname and become ready.
	tunnelAttempts int
	tunnelTimeout  time.Duration

	// lookupHost checks that a quick-tunnel hostname resolves;
	// systemLookupHost is its fallback when the quick-tunnel
	// nameservers cannot be reached (nil: no fallback).
	lookupHost       hostResolver
	systemLookupHost hostResolver

	// sleep waits before the replacement tunnel after a quick-tunnel
	// service failure; sleepContext in production, replaceable in tests.
	sleep func(ctx context.Context, d time.Duration) error

	// startup and startMemory are the measurements taken when Start
	// finished; they are saved with the server log at Stop.
	startup     time.Duration
	startMemory string

	rootToken     string
	localURL      string
	address       string
	containerName string
	tunnelName    string
	containerUp   bool
	tunnelUp      bool

	// cloudflare selects the per-run named tunnel (nil: quick tunnel).
	// namedTunnelID and dnsRecordID are the entries it created that
	// Stop has not deleted yet.
	cloudflare    *cloudflareTunnelAPI
	namedTunnelID string
	dnsRecordID   string

	// reposMu guards repos, the owner/name values the JWT role binds to
	// the repository claim.
	reposMu sync.Mutex
	repos   []string

	// stopMu serializes Stop; stopped is set only once every cleanup
	// step succeeded, so a failed cleanup can be retried.
	stopMu  sync.Mutex
	stopped bool
}

// newOpenBao returns a server with production dependencies.
func newOpenBao(logf func(string, ...any)) *openBao {
	httpClient := &http.Client{Timeout: 10 * time.Second}
	if missing := cloudflareTunnelHalfConfigured(getenvFunc); missing != "" {
		logf("[openbao] %s is unset, so the named tunnel is off and the quick tunnel is used", missing)
	}
	return &openBao{
		logf:           logf,
		artifactDir:    strings.TrimSpace(getenvFunc("BEHAVIOUR_ARTIFACT_DIR")),
		run:            execCommandRunner,
		httpClient:     httpClient,
		cloudflare:     newCloudflareTunnelAPI(getenvFunc, httpClient),
		freePort:       freeLocalPort,
		readyTimeout:   3 * time.Minute,
		pollInterval:   time.Second,
		now:            time.Now,
		tunnelAttempts: openBaoTunnelAttempts,
		tunnelTimeout:  openBaoTunnelTimeout,
		sleep:          sleepContext,

		lookupHost:       lookupQuickTunnelHost,
		systemLookupHost: lookupSystemHost,
	}
}

// sleepContext waits for d, or until ctx is done.
func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// VaultServer is a running feature-scoped OpenBao server, as the Vault
// feature steps see it.
type VaultServer interface {
	// Address is the HTTPS URL the tested workflows reach the server at;
	// it belongs in trusted base configuration as vault_address.
	Address() string
	// AllowRepo lets org/repo's workflows log in with the default
	// Fullsend Vault role and audience.
	AllowRepo(ctx context.Context, org, repo string) error
	// PutSecret writes a synthetic secret and returns its KV v2 read
	// path for vault_secrets.
	PutSecret(ctx context.Context, name string, data map[string]string) (string, error)
	// Stop stops and removes the server. Safe to call more than once.
	Stop(ctx context.Context) error
}

var _ VaultServer = (*openBao)(nil)

// StartVaultServer starts the OpenBao server for a Vault feature when
// the environment enables the Vault scenarios. It returns a nil server
// and a non-empty skip reason when they are disabled or a prerequisite
// is missing (outside GitHub Actions, or without podman), so local runs
// can skip them.
//
// In auto mode (BEHAVIOUR_OPENBAO unset), a Cloudflare quick-tunnel
// service failure that outlasted Start's one delayed retry is a skip
// too: the server and its containers are stopped, a GitHub Actions
// warning annotation is printed, and the skip reason is returned. This
// is a stopgap for the quick tunnel only: with a named tunnel configured
// (#10376), no start failure is a skip. With BEHAVIOUR_OPENBAO=true the
// failure is returned, marked as infrastructure.
//
// Unlike the trace collector, any other start failure is returned: the
// feature's scenarios cannot run without the server. When the failed
// start's own cleanup also failed, the partially started server is
// returned with the error, so the caller can retry Stop at feature or
// job cleanup; otherwise the server is nil.
func StartVaultServer(logf func(string, ...any)) (server VaultServer, skip string, err error) {
	enabled, skip, err := openBaoEnabled(getenvFunc, lookPathFunc)
	if err != nil || !enabled {
		return nil, skip, err
	}
	b := newOpenBaoFunc(logf)
	ctx, cancel := context.WithTimeout(context.Background(), openBaoStartTimeout)
	defer cancel()
	if err := b.Start(ctx); err != nil {
		err = fmt.Errorf("starting OpenBao: %w", err)
		if failure, ok := quickTunnelServiceUnavailable(err); ok && !openBaoRequired(getenvFunc) {
			if skip, ok := b.skipUnavailableTunnel(failure); ok {
				return nil, skip, nil
			}
		}
		if b.cleanupPending() {
			return b, "", err
		}
		return nil, "", err
	}
	return b, "", nil
}

// skipUnavailableTunnel turns a quick-tunnel service failure into a
// skip of the feature's Vault scenarios. Start's own cleanup has
// already run; a Stop it left unfinished is retried once here, and the
// skip is refused (ok false) while containers remain, so the caller
// returns the error with the handle for a later Stop. On a skip the
// reason is logged and printed as a GitHub Actions warning annotation
// on stdout. The feature registry starts the server once per feature,
// so the annotation is printed once per feature.
func (b *openBao) skipUnavailableTunnel(failure string) (skip string, ok bool) {
	if b.cleanupPending() {
		if err := b.Stop(context.Background()); err != nil {
			b.logf("[openbao] cleanup after the quick-tunnel service failure: %v", err)
			return "", false
		}
	}
	skip = fmt.Sprintf("the Cloudflare quick-tunnel service is unavailable from this runner (%s); Vault scenarios skipped", failure)
	b.logf("[openbao] %s", skip)
	// The leading newline puts the annotation on a line of its own even
	// when other output left the current line unfinished. A failed
	// write only loses the annotation; the skip reason is logged above.
	_, _ = fmt.Fprintf(annotationOut, "\n::warning title=%s::%s\n", openBaoSkipAnnotationTitle, workflowcmd.SanitizeAnnotation(skip))
	return skip, true
}

// cleanupPending reports whether Stop still has containers or named
// tunnel entries to remove, as after a failed start whose cleanup also
// failed.
func (b *openBao) cleanupPending() bool {
	b.stopMu.Lock()
	defer b.stopMu.Unlock()
	return !b.stopped && (b.containerUp || b.tunnelUp || b.namedTunnelID != "" || b.dnsRecordID != "")
}

// Address is the HTTPS tunnel URL the tested workflows reach the server
// at. It belongs in trusted base configuration as the connection's
// vault_address.
func (b *openBao) Address() string { return b.address }

// Start generates the root token, starts the server and the tunnel, and
// configures JWT auth, the runner policy and the role. On failure
// everything started so far is stopped.
func (b *openBao) Start(ctx context.Context) (err error) {
	defer func() {
		if err != nil {
			if stopErr := b.Stop(context.Background()); stopErr != nil {
				b.logf("[openbao] cleanup after failed start: %v", stopErr)
			}
		}
	}()
	started := b.now()

	if b.rootToken, err = randomHex(32); err != nil {
		return fmt.Errorf("generating root token: %w", err)
	}
	// Not announced with an add-mask command, for the reason given in
	// traceCollector.Start; the process redactor covers this process.
	security.RegisterRuntimeSecret(b.rootToken)

	suffix, err := randomHex(4)
	if err != nil {
		return fmt.Errorf("generating container suffix: %w", err)
	}
	b.containerName = "bt-openbao-" + suffix
	b.tunnelName = "bt-openbao-tunnel-" + suffix

	apiPort, err := b.freePort()
	if err != nil {
		return fmt.Errorf("choosing API port: %w", err)
	}
	metricsPort, err := b.freePort()
	if err == nil && metricsPort == apiPort {
		// The API port is not bound yet, so it can be handed out again.
		metricsPort, err = b.freePort()
	}
	if err != nil {
		return fmt.Errorf("choosing tunnel metrics port: %w", err)
	}
	if metricsPort == apiPort {
		return fmt.Errorf("choosing tunnel metrics port: got the API port %d twice", apiPort)
	}

	b.containerUp = true
	if out, err := b.run(ctx, []string{openBaoRootTokenEnv + "=" + b.rootToken}, "podman", "run", "-d",
		"--name", b.containerName,
		"-e", openBaoRootTokenEnv,
		"-p", fmt.Sprintf("127.0.0.1:%d:%d", apiPort, openBaoContainerPort),
		openBaoImage,
		"server", "-dev", fmt.Sprintf("-dev-listen-address=0.0.0.0:%d", openBaoContainerPort),
	); err != nil {
		return fmt.Errorf("starting OpenBao container: %w: %s", err, strings.TrimSpace(string(out)))
	}
	b.localURL = fmt.Sprintf("http://127.0.0.1:%d", apiPort)

	if err := b.poll(ctx, "OpenBao API", b.readyTimeout, func() (bool, error) {
		_, status, err := b.request(ctx, http.MethodGet, "/v1/sys/health", "", nil)
		return err == nil && status == http.StatusOK, nil
	}); err != nil {
		return err
	}
	if err := b.configure(ctx); err != nil {
		return err
	}

	var host string
	if b.cloudflare != nil {
		host, err = b.startNamedTunnel(ctx, metricsPort, suffix)
	} else {
		host, err = b.startTunnel(ctx, metricsPort)
	}
	if err != nil {
		return err
	}
	b.address = "https://" + host
	b.startup = b.now().Sub(started).Round(time.Millisecond)
	b.startMemory = b.memoryUsage(ctx)
	b.logf("[openbao] serving Vault scenarios at %s (container %s, startup %s, memory %s); audit log records traceparent and tracestate",
		b.address, b.containerName, b.startup, b.startMemory)
	return nil
}

// configure enables JWT auth for the GitHub Actions issuer and writes
// the runner policy. The role is written by AllowRepo, because a role
// must bind the repositories whose workflows may log in.
func (b *openBao) configure(ctx context.Context) error {
	steps := []struct {
		what   string
		method string
		path   string
		body   any
	}{
		{"enabling JWT auth", http.MethodPost, "/v1/sys/auth/" + vaultsecrets.DefaultAuthPath, map[string]any{"type": "jwt"}},
		{"configuring JWT auth", http.MethodPost, "/v1/auth/" + vaultsecrets.DefaultAuthPath + "/config", map[string]any{
			"oidc_discovery_url": githubActionsOIDCIssuer,
			"bound_issuer":       githubActionsOIDCIssuer,
		}},
		{"writing runner policy", http.MethodPut, "/v1/sys/policies/acl/" + openBaoPolicy, map[string]any{"policy": openBaoRunnerPolicy}},
	}
	for _, s := range steps {
		if err := b.admin(ctx, s.method, s.path, s.body); err != nil {
			return fmt.Errorf("%s: %w", s.what, err)
		}
	}
	b.configureAudit(ctx)
	return nil
}

// configureAudit enables the stdout audit device and records the W3C
// trace context headers unhashed, so each audit entry in the server log
// names the trace of the run that made the request. The audit log is
// diagnostic: a failure (a server that refuses API-created audit
// devices, for example) is logged and the server runs without it.
func (b *openBao) configureAudit(ctx context.Context) {
	if err := b.admin(ctx, http.MethodPut, "/v1/sys/audit/"+openBaoAuditDevice, map[string]any{
		"type":    "file",
		"options": map[string]string{"file_path": "stdout"},
	}); err != nil {
		b.logf("[openbao] WARNING: no audit log (requests cannot be correlated with traces): enabling stdout audit device: %v", err)
		return
	}
	for _, h := range openBaoAuditedHeaders {
		if err := b.admin(ctx, http.MethodPut, "/v1/sys/config/auditing/request-headers/"+h, map[string]any{"hmac": false}); err != nil {
			b.logf("[openbao] WARNING: audit log will not record the %s header: %v", h, err)
		}
	}
}

// AllowRepo lets the workflows of org/repo log in with the default
// Fullsend role and audience. The role binds the job token's repository
// claim to every allowed repository and attaches only the runner policy.
func (b *openBao) AllowRepo(ctx context.Context, org, repo string) error {
	if org == "" || repo == "" || strings.ContainsAny(org+repo, "/*") {
		return fmt.Errorf("allowing repository: invalid name %q/%q", org, repo)
	}
	b.reposMu.Lock()
	defer b.reposMu.Unlock()
	full := org + "/" + repo
	repos := b.repos
	if !slices.Contains(repos, full) {
		repos = append(slices.Clone(repos), full)
		slices.Sort(repos)
	}
	if err := b.admin(ctx, http.MethodPost, "/v1/auth/"+vaultsecrets.DefaultAuthPath+"/role/"+vaultsecrets.DefaultRole, map[string]any{
		"role_type":       "jwt",
		"user_claim":      "repository",
		"bound_audiences": []string{vaultsecrets.DefaultAudience},
		"bound_claims":    map[string]any{"repository": repos},
		"token_policies":  []string{openBaoPolicy},
		"token_ttl":       openBaoTokenTTL,
		"token_max_ttl":   openBaoTokenTTL,
	}); err != nil {
		return fmt.Errorf("writing role %s: %w", vaultsecrets.DefaultRole, err)
	}
	b.repos = repos
	return nil
}

// PutSecret writes a synthetic scenario secret at name under the
// scenario prefix and returns its KV v2 read path, as a vault_secrets
// entry expects it. Values are registered with the process redactor.
func (b *openBao) PutSecret(ctx context.Context, name string, data map[string]string) (string, error) {
	if err := validateOpenBaoSecretName(name); err != nil {
		return "", err
	}
	if len(data) == 0 {
		return "", fmt.Errorf("writing secret %s: no fields", name)
	}
	for _, v := range data {
		security.RegisterRuntimeSecret(v)
	}
	path := openBaoKVMount + "/data/" + openBaoSecretPrefix + "/" + name
	if err := b.admin(ctx, http.MethodPost, "/v1/"+path, map[string]any{"data": data}); err != nil {
		return "", fmt.Errorf("writing secret %s: %w", name, err)
	}
	return path, nil
}

// openBaoMeasurements is the measurements artifact of one server.
type openBaoMeasurements struct {
	Container      string  `json:"container"`
	Image          string  `json:"image"`
	StartupSeconds float64 `json:"startup_seconds"`
	MemoryAtStart  string  `json:"memory_at_start"`
	MemoryAtStop   string  `json:"memory_at_stop,omitempty"`
}

// saveArtifacts writes the server log (audit entries included) and the
// measurements under artifactDir/openbao/<container>/. It does nothing
// without an artifact dir. The root token is masked in every file.
func (b *openBao) saveArtifacts(ctx context.Context, stopMemory string) error {
	if b.artifactDir == "" {
		if b.logf != nil {
			b.logf("[openbao] BEHAVIOUR_ARTIFACT_DIR is not set; not saving the %s log", b.containerName)
		}
		return nil
	}
	destDir := filepath.Join(b.artifactDir, openBaoArtifactSubdir, b.containerName)
	logs, err := b.run(ctx, nil, "podman", "logs", b.containerName)
	if err != nil {
		if strings.Contains(strings.ToLower(string(logs)), "no such container") {
			return nil
		}
		// The output is left out: it can hold the root token, and the
		// caller logs this error without the redactor.
		return fmt.Errorf("reading %s log: %w", b.containerName, err)
	}
	if err := writeMaskedArtifact(destDir, "openbao.log", logs, b.rootToken); err != nil {
		return err
	}
	m, err := json.MarshalIndent(openBaoMeasurements{
		Container:      b.containerName,
		Image:          openBaoImage,
		StartupSeconds: b.startup.Seconds(),
		MemoryAtStart:  b.startMemory,
		MemoryAtStop:   stopMemory,
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding measurements: %w", err)
	}
	if err := writeMaskedArtifact(destDir, "measurements.json", append(m, '\n'), b.rootToken); err != nil {
		return err
	}
	b.logf("[openbao] saved the %s log and measurements under %s (startup %s, memory at start %s, at stop %s)",
		b.containerName, destDir, b.startup, b.startMemory, stopMemory)
	return nil
}

// writeMaskedArtifact writes data, with token masked, as destDir/name
// (0600). Like traceCollector.writeArtifact it never writes through a
// symlink: destDir must be a real directory, and an existing file is
// removed and re-created exclusively.
func writeMaskedArtifact(destDir, name string, data []byte, token string) error {
	return (&traceCollector{token: token}).writeArtifact(destDir, name, data)
}

// validateOpenBaoSecretName accepts slash-separated components of
// letters, digits, '-', '_' and '.', excluding "." and "..".
func validateOpenBaoSecretName(name string) error {
	if name == "" {
		return errors.New("secret name is empty")
	}
	for c := range strings.SplitSeq(name, "/") {
		if c == "" || c == "." || c == ".." {
			return fmt.Errorf("secret name %q has an empty, \".\" or \"..\" component", name)
		}
		for _, r := range c {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
				return fmt.Errorf("secret name %q contains %q", name, r)
			}
		}
	}
	return nil
}

// admin sends a root-token request and fails on any non-2xx status.
// Response bodies are not included in errors: they can echo secrets.
func (b *openBao) admin(ctx context.Context, method, path string, body any) error {
	_, status, err := b.request(ctx, method, path, b.rootToken, body)
	if err != nil {
		return err
	}
	if status < 200 || status > 299 {
		return fmt.Errorf("%s %s: HTTP %d", method, path, status)
	}
	return nil
}

func (b *openBao) request(ctx context.Context, method, path, token string, body any) ([]byte, int, error) {
	var reader io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		reader = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, method, b.localURL+path, reader)
	if err != nil {
		return nil, 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("X-Vault-Token", token)
	}
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return out, resp.StatusCode, err
}

// startTunnel starts the cloudflared quick-tunnel container and returns
// its hostname once it is ready. Quick-tunnel registration is
// best-effort and occasionally stalls, so an attempt that times out is
// logged with the container's output, removed, and replaced by a new
// tunnel, up to tunnelAttempts times. A quick-tunnel service failure (a
// Cloudflare rate limit or no tunnel ID, an infrastructure error) is
// logged with the container's output, and the tunnel is removed and,
// after openBaoTunnelServiceRetryDelay, replaced once; the replacement
// is one of the tunnelAttempts. A second service failure, one on the
// last attempt, or any other failure, such as an unexpected hostname,
// is logged with the container's output and returned at once. Once a
// service failure was retried, every later failure is returned joined
// with it, so a start that began with a service failure stays a
// service failure (infrastructure, and a skip in auto mode) even when
// the replacement tunnel stalls or fails in another way.
func (b *openBao) startTunnel(ctx context.Context, metricsPort int) (string, error) {
	metricsURL := fmt.Sprintf("http://127.0.0.1:%d", metricsPort)
	attempts := max(b.tunnelAttempts, 1)
	var serviceErr error
	fail := func(err error) (string, error) {
		if serviceErr == nil {
			return "", err
		}
		// The joined error carries two branches, and failclass counts a
		// join as infrastructure only when every branch is marked, so
		// the outer error is marked with the service failure's reason.
		var infra *behaviourfail.InfraError
		reason := "setup: cloudflare quick-tunnel service failure"
		if errors.As(serviceErr, &infra) {
			reason = infra.Reason
		}
		return "", behaviourfail.Mark(fmt.Errorf("%w (after an earlier quick-tunnel service failure: %w)", err, serviceErr), reason)
	}
	for attempt := 1; ; attempt++ {
		b.tunnelUp = true
		if out, err := b.run(ctx, nil, "podman", "run", "-d",
			"--name", b.tunnelName,
			"--network", "host",
			cloudflaredImage,
			"tunnel",
			"--metrics", fmt.Sprintf("127.0.0.1:%d", metricsPort),
			"--url", b.localURL,
		); err != nil {
			return fail(markCloudflaredPullFailure(fmt.Errorf("starting tunnel container: %w: %s", err, strings.TrimSpace(string(out))), out))
		}
		host, err := b.awaitTunnel(ctx, metricsURL)
		if err == nil {
			return host, nil
		}
		b.logTunnelOutput(attempt, attempts)
		_, serviceFailed := quickTunnelServiceUnavailable(err)
		switch {
		case serviceFailed && serviceErr == nil && attempt < attempts:
			serviceErr = err
			b.logf("[openbao] cloudflared quick tunnel attempt %d of %d hit a quick-tunnel service failure; replacing the tunnel once after %s: %v", attempt, attempts, openBaoTunnelServiceRetryDelay, err)
		case !errors.Is(err, errOpenBaoPollTimeout):
			return fail(err)
		case attempt >= attempts:
			return fail(fmt.Errorf("%w (%d attempts)", err, attempts))
		default:
			b.logf("[openbao] cloudflared quick tunnel attempt %d of %d failed: %v; retrying with a new tunnel", attempt, attempts, err)
		}
		if out, err := b.run(ctx, nil, "podman", "rm", "-f", b.tunnelName); err != nil &&
			!strings.Contains(strings.ToLower(string(out)), "no such container") {
			return fail(fmt.Errorf("removing stalled tunnel container %s: %w: %s", b.tunnelName, err, strings.TrimSpace(string(out))))
		}
		b.tunnelUp = false
		if serviceFailed {
			if err := b.sleep(ctx, openBaoTunnelServiceRetryDelay); err != nil {
				return fail(fmt.Errorf("waiting to retry the quick tunnel: %w", err))
			}
		}
	}
}

// logTunnelOutput logs the tail of the tunnel container's output after a
// failed attempt, so a stalled registration can be diagnosed. The tunnel
// never sees the root token. It runs under its own short context, since
// the start context may already be done.
func (b *openBao) logTunnelOutput(attempt, attempts int) {
	ctx, cancel := context.WithTimeout(context.Background(), openBaoTunnelLogWait)
	defer cancel()
	out, err := b.run(ctx, nil, "podman", "logs", "--tail", openBaoTunnelLogLines, b.tunnelName)
	if err != nil {
		b.logf("[openbao] reading %s output after attempt %d of %d: %v", b.tunnelName, attempt, attempts, err)
		return
	}
	text := strings.TrimSpace(string(out))
	if r := security.NewSecretRedactor().Scan(text); r.Sanitized != "" {
		text = r.Sanitized
	}
	b.logf("[openbao] %s output after attempt %d of %d:\n%s", b.tunnelName, attempt, attempts, text)
}

// awaitTunnel waits until cloudflared has registered a connection and
// reports its quick-tunnel hostname, then until that hostname resolves
// (awaitQuickTunnelHost), each within tunnelTimeout. Until a hostname
// is reported, it also checks the tunnel output and fails at once with
// an infrastructure error when the quick-tunnel service failed;
// startTunnel logs the output. A hostname that does not resolve in time
// is a poll timeout, so startTunnel replaces the tunnel.
func (b *openBao) awaitTunnel(ctx context.Context, metricsURL string) (string, error) {
	host, err := b.awaitTunnelReady(ctx, metricsURL)
	if err != nil {
		return host, err
	}
	logf := func(format string, args ...any) {
		b.logf("[openbao] "+format, args...)
	}
	err = awaitQuickTunnelHost(ctx, host, b.lookupHost, b.systemLookupHost, quickTunnelLookupTimeout, logf,
		func(what string, check func() (bool, error)) error {
			return b.poll(ctx, what, b.tunnelTimeout, check)
		})
	if err != nil {
		return "", err
	}
	return host, nil
}

// awaitTunnelReady waits until cloudflared has registered a connection
// and reports its quick-tunnel hostname.
func (b *openBao) awaitTunnelReady(ctx context.Context, metricsURL string) (string, error) {
	var host string
	err := b.poll(ctx, "cloudflared quick tunnel", b.tunnelTimeout, func() (bool, error) {
		if host == "" {
			body, status, err := b.get(ctx, metricsURL+"/quicktunnel")
			var qt struct {
				Hostname string `json:"hostname"`
			}
			if err != nil || status != http.StatusOK || json.Unmarshal(body, &qt) != nil || qt.Hostname == "" {
				_, rlErr := quickTunnelServiceFailed(ctx, b.run, b.tunnelName)
				return false, rlErr
			}
			if !quickTunnelHostRe.MatchString(qt.Hostname) {
				return false, fmt.Errorf("cloudflared reported an unexpected tunnel hostname")
			}
			host = qt.Hostname
		}
		_, status, err := b.get(ctx, metricsURL+"/ready")
		return err == nil && status == http.StatusOK, nil
	})
	return host, err
}

func (b *openBao) get(ctx context.Context, url string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return body, resp.StatusCode, err
}

// memoryUsage reports the server container's memory use for the
// startup log line, or "unknown" when podman cannot tell.
func (b *openBao) memoryUsage(ctx context.Context) string {
	out, err := b.run(ctx, nil, "podman", "stats", "--no-stream", "--format", "{{.MemUsage}}", b.containerName)
	if v := strings.TrimSpace(string(out)); err == nil && v != "" {
		return v
	}
	return "unknown"
}

// poll calls check every pollInterval until it reports done, returns an
// error, or timeout elapses. A timeout error wraps
// errOpenBaoPollTimeout.
func (b *openBao) poll(ctx context.Context, what string, timeout time.Duration, check func() (bool, error)) error {
	deadline := time.Now().Add(timeout)
	for {
		done, err := check()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w after %s waiting for %s", errOpenBaoPollTimeout, timeout, what)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for %s: %w", what, ctx.Err())
		case <-time.After(b.pollInterval):
		}
	}
}

// Stop stops the tunnel first (no new logins), then the server, and
// removes both containers. With a named tunnel, its DNS record and then
// the tunnel itself are deleted after the tunnel container is removed
// and before the server is stopped. The server keeps everything in
// memory, so removing it discards the root token and the synthetic
// secrets. Cleanup runs under its own bounded context, and a failed
// step is retried by a later call. Safe to call more than once.
func (b *openBao) Stop(_ context.Context) error {
	b.stopMu.Lock()
	defer b.stopMu.Unlock()
	if b.stopped {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), openBaoStopTimeout)
	defer cancel()
	var errs []error
	stopMemory := ""
	if b.containerUp && b.artifactDir != "" {
		stopMemory = b.memoryUsage(ctx)
	}
	stopContainer := func(name string, up *bool, server bool) {
		if !*up {
			return
		}
		if out, err := b.run(ctx, nil, "podman", "stop", "--time", openBaoStopSeconds, name); err != nil &&
			!strings.Contains(strings.ToLower(string(out)), "no such container") {
			errs = append(errs, fmt.Errorf("stopping container %s: %w: %s", name, err, strings.TrimSpace(string(out))))
		}
		if server {
			// The log is saved before the container is removed: removal
			// discards it. A failed save keeps the container so a later
			// Stop can retry.
			if err := b.saveArtifacts(ctx, stopMemory); err != nil {
				errs = append(errs, err)
				return
			}
		}
		out, err := b.run(ctx, nil, "podman", "rm", "-f", name)
		if err != nil && !strings.Contains(strings.ToLower(string(out)), "no such container") {
			errs = append(errs, fmt.Errorf("removing container %s: %w: %s", name, err, strings.TrimSpace(string(out))))
			return
		}
		*up = false
	}
	stopContainer(b.tunnelName, &b.tunnelUp, false)
	if err := b.deleteNamedTunnel(ctx); err != nil {
		errs = append(errs, err)
	}
	stopContainer(b.containerName, &b.containerUp, true)
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	b.rootToken = ""
	b.stopped = true
	return nil
}
