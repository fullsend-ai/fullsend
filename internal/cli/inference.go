package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/fullsend-ai/fullsend/internal/dispatch/gcf"
	"github.com/fullsend-ai/fullsend/internal/mintcore"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

var gcpProjectPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)

func newInferenceCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "inference",
		Short: "Manage inference credentials (GCP Vertex, OpenAI)",
		Long: `Commands for provisioning and inspecting inference credentials.

'provision', 'deprovision' and 'status' set up Workload Identity
Federation for Agent Platform (Vertex) inference and only require GCP
project access — no GitHub token or mint project is needed. Hand the WIF
provider resource name to the GitHub admin who runs 'fullsend github setup'.

'openai' enrols repositories with OpenAI Workload Identity Federation for
GPT models on the pi runtime; it needs neither GCP nor an OpenAI key.

'gateway status' checks the self-hosted inference gateway block
(inference.gateway) and, inside a GitHub Actions job, authenticates to it.`,
	}
	cmd.AddCommand(newInferenceProvisionCmd())
	cmd.AddCommand(newInferenceStatusCmd())
	cmd.AddCommand(newInferenceDeprovisionCmd())
	cmd.AddCommand(newInferenceOpenAICmd())
	cmd.AddCommand(newInferenceGatewayCmd())
	return cmd
}

// parseOrgOrRepo determines whether the argument is an org name or owner/repo.
// Returns (org, "", nil) for org-scoped or (owner, "owner/repo", nil) for repo-scoped.
func parseOrgOrRepo(arg string) (org string, repo string, err error) {
	if strings.Contains(arg, "/") {
		parts := strings.SplitN(arg, "/", 2)
		owner, repoName := parts[0], parts[1]
		if owner == "" || repoName == "" {
			return "", "", fmt.Errorf("invalid repo format: expected owner/repo, got %q", arg)
		}
		if !githubOwnerPattern.MatchString(owner) {
			return "", "", fmt.Errorf("invalid owner name %q: must contain only alphanumeric characters and hyphens", owner)
		}
		if !githubRepoPattern.MatchString(repoName) {
			return "", "", fmt.Errorf("invalid repo name %q: must contain only alphanumeric characters, hyphens, dots, or underscores", repoName)
		}
		return owner, arg, nil
	}

	if err := validateOrgName(arg); err != nil {
		return "", "", err
	}
	return arg, "", nil
}

func newInferenceProvisionCmd() *cobra.Command {
	var project string
	var pool string
	var provider string
	var dryRun bool
	var forgeName string
	var gitlabProjectID string
	var gitlabURL string
	var qualifiedIdentity qualifiedIdentityFlag

	cmd := &cobra.Command{
		Use:   "provision <org|owner/repo|group/project>",
		Short: "Create WIF infrastructure for inference",
		Long: `Provisions Workload Identity Federation infrastructure in a GCP project
for GitHub Actions or GitLab CI to authenticate and access Agent Platform.

Org-scoped mode (e.g. 'fullsend inference provision acme'):
  Creates a WIF pool and provider scoped to all repos in the org.

Repo-scoped mode (e.g. 'fullsend inference provision acme/widget'):
  Creates a WIF pool and a dedicated provider scoped to a single repo.

  With --forge-qualified-identity (opt-in), the provider's condition checks
  both the GitHub OIDC issuer and the exact repository, attribute.repository
  maps to the forge-qualified identity github.com/<owner>/<repo>, and
  roles/aiplatform.user is granted on that same identity. Existing
  configuration is never modified: if the provider or the IAM policy cannot
  be read, or an existing provider or binding for the repo differs, the
  command reports it and makes no changes.

  An optional expected IAM policy etag makes the command a guarded create:
  --forge-qualified-identity=<etag>. It then requires a new provider and
  grants access only on the project IAM policy revision with that etag.
  A provider that already exists, or a different or changed policy revision,
  stops the command before it grants access, without retrying.

GitLab mode (e.g. 'fullsend inference provision acme/team/app --forge gitlab
--gitlab-project-id 12345'):
  Creates a WIF pool and a dedicated provider (gl-<project-path>) trusting
  the GitLab instance at --gitlab-url, with google.subject mapped to the
  numeric project_id, allowed audience "fullsend", and a condition binding
  both the project ID and the project path. Grants roles/aiplatform.user
  on attribute.project_path/<project-path>. --gitlab-project-id is
  required (Settings → General → Project ID); no GitLab token is needed.

After provisioning, prints the WIF provider resource name for handoff
to the admin who runs 'fullsend github setup' or 'fullsend repos install'.

WIF pools are always created at locations/global.

Required GCP APIs (enabled automatically if missing):
  - iam.googleapis.com
  - cloudresourcemanager.googleapis.com
  - aiplatform.googleapis.com

Before provisioning, the command checks these APIs and enables any that
are disabled, then retries provisioning with backoff while the newly
enabled APIs propagate. If the APIs cannot be checked or enabled (for
example, the caller lacks Service Usage permissions), it prints the
'gcloud services enable' command to run manually and continues.

Required IAM roles on the target project:
  - roles/iam.workloadIdentityPoolAdmin        (create WIF pools and providers)
  - roles/resourcemanager.projectIamAdmin      (grant roles/aiplatform.user to WIF principals)
  - roles/serviceusage.serviceUsageAdmin       (optional: enable missing APIs automatically)`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if project == "" {
				return fmt.Errorf("--project is required")
			}
			if !gcpProjectPattern.MatchString(project) {
				return fmt.Errorf("invalid GCP project ID %q: must be 6-30 lowercase letters, digits, and hyphens", project)
			}

			switch forgeName {
			case "github":
				if cmd.Flags().Changed("gitlab-project-id") || cmd.Flags().Changed("gitlab-url") {
					return fmt.Errorf("--gitlab-project-id and --gitlab-url require --forge gitlab")
				}
			case "gitlab":
				if cmd.Flags().Changed("provider") {
					return fmt.Errorf("--provider is not supported with --forge gitlab (provider ID is auto-generated from the project path)")
				}
				if qualifiedIdentity.enabled {
					return fmt.Errorf("--forge-qualified-identity is only supported with --forge github")
				}
				if gitlabProjectID == "" {
					return fmt.Errorf("--gitlab-project-id is required with --forge gitlab (Settings → General → Project ID)")
				}
				gl := gcf.GitLabProject{Path: args[0], ID: gitlabProjectID, IssuerURL: gitlabURL}
				plan, err := gcf.PlanGitLabWIF(gl)
				if err != nil {
					return err
				}
				printer := ui.New(cmd.OutOrStdout())
				if dryRun {
					return runInferenceProvisionGitLabDryRun(printer, gl, plan, project, pool)
				}
				return runInferenceProvisionGitLab(cmd, printer, gl, project, pool, nil, nil)
			default:
				return fmt.Errorf("--forge must be one of: github, gitlab (got %q)", forgeName)
			}

			org, repo, err := parseOrgOrRepo(args[0])
			if err != nil {
				return err
			}

			if repo != "" && cmd.Flags().Changed("provider") {
				return fmt.Errorf("--provider is not supported in repo-scoped mode (provider ID is auto-generated from owner/repo)")
			}

			if org == gcf.PlaceholderOrg {
				return fmt.Errorf("cannot provision reserved placeholder org %q", org)
			}

			printer := ui.New(cmd.OutOrStdout())

			if qualifiedIdentity.enabled {
				if repo == "" {
					return fmt.Errorf("--forge-qualified-identity requires a repo-scoped target (owner/repo)")
				}
				plan, err := gcf.PlanQualifiedGitHubRepoWIF(repo)
				if err != nil {
					return err
				}
				if dryRun {
					return runInferenceProvisionQualifiedDryRun(printer, plan, project, pool)
				}
				return runInferenceProvisionQualified(cmd, printer, repo, project, pool, qualifiedIdentity.etag, nil, nil)
			}

			if dryRun {
				return runInferenceProvisionDryRun(cmd, printer, org, repo, project, pool, provider)
			}

			return runInferenceProvision(cmd, printer, org, repo, project, pool, provider, nil, nil)
		},
	}

	cmd.Flags().StringVar(&project, "project", "", "GCP project ID for Agent Platform (required)")
	cmd.Flags().StringVar(&pool, "pool", gcf.DefaultInferencePool, "WIF pool name")
	cmd.Flags().StringVar(&provider, "provider", "github-oidc", "WIF provider name (GitHub org-scoped only)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "preview changes without making them")
	cmd.Flags().StringVar(&forgeName, "forge", "github", "forge whose CI identities the provider trusts: github or gitlab")
	cmd.Flags().StringVar(&gitlabProjectID, "gitlab-project-id", "", "numeric GitLab project ID (required with --forge gitlab)")
	cmd.Flags().StringVar(&gitlabURL, "gitlab-url", gcf.DefaultGitLabURL, "GitLab instance URL used as the OIDC issuer (--forge gitlab only)")
	qualifiedFlag := cmd.Flags().VarPF(&qualifiedIdentity, "forge-qualified-identity", "", "opt in to a github.com/<owner>/<repo> identity with an issuer-checking condition; never modifies existing configuration (GitHub repo-scoped only). Optionally =<etag> of the expected project IAM policy to require a new provider and bind the grant to that policy revision")
	qualifiedFlag.NoOptDefVal = "true"

	return cmd
}

func runInferenceProvisionGitLabDryRun(printer *ui.Printer, gl gcf.GitLabProject, plan *gcf.GitLabProviderPlan, project, pool string) error {
	printer.Banner(Version())
	printer.Blank()
	printer.Header("Dry run: provision WIF for GitLab project inference")
	printer.Blank()
	printer.StepInfo(fmt.Sprintf("GitLab project: %s (ID %s)", gl.Path, gl.ID))
	printer.StepInfo(fmt.Sprintf("WIF provider:   %s", plan.ProviderID))
	printer.StepInfo(fmt.Sprintf("Issuer:         %s", plan.Config.IssuerURI))
	printer.StepInfo(fmt.Sprintf("Audience:       %s", strings.Join(plan.Config.AllowedAudiences, ",")))
	printer.StepInfo("Subject:        google.subject=assertion.project_id")
	printer.StepInfo(fmt.Sprintf("Condition:      %s", plan.Config.AttributeCondition))
	printer.Blank()
	printer.StepInfo(fmt.Sprintf("GCP project:    %s", project))
	printer.StepInfo(fmt.Sprintf("WIF pool:       %s", pool))
	printer.Blank()
	printer.StepInfo("Would create/update:")
	printer.StepInfo("  - GCP APIs (enabled if missing): " + strings.Join(gcf.RequiredInferenceAPIs, ", "))
	printer.StepInfo(fmt.Sprintf("  - WIF pool: %s", pool))
	printer.StepInfo(fmt.Sprintf("  - WIF OIDC provider: %s", plan.ProviderID))
	printer.StepInfo(fmt.Sprintf("  - IAM binding: roles/aiplatform.user on %s", plan.PrincipalSetSuffix))
	printer.Blank()
	return nil
}

func runInferenceProvisionGitLab(cmd *cobra.Command, printer *ui.Printer, gl gcf.GitLabProject, project, pool string, client gcf.GCFClient, serviceUsage gcf.ServiceUsageClient) error {
	printer.Banner(Version())
	printer.Blank()
	printer.Header("Provisioning WIF for GitLab project inference: " + gl.Path)
	printer.Blank()

	ctx := cmd.Context()
	gcpClient, serviceUsage := inferenceClients(project, client, serviceUsage)
	provisioner := gcf.NewProvisioner(gcf.Config{
		ProjectID:   project,
		WIFPoolName: pool,
	}, gcpClient)

	apisEnabled := ensureInferenceAPIs(ctx, printer, serviceUsage, project)

	printer.StepStart("Provisioning WIF infrastructure")
	wifProvider, err := provisionWithAPIRetry(ctx, printer, project, apisEnabled, func() (string, error) {
		return provisioner.ProvisionGitLabWIF(ctx, gl)
	})
	if err != nil {
		printer.StepFail("WIF provisioning failed")
		return fmt.Errorf("provisioning WIF for inference: %w", err)
	}
	printer.StepDone("WIF infrastructure ready")
	printer.Blank()

	printer.KeyValue("WIF Provider", wifProvider)
	printer.Blank()
	printer.StepInfo("Pass this value to the GitLab install command:")
	printer.StepInfo(fmt.Sprintf("  fullsend repos install %s \\", gl.Path))
	printer.StepInfo(fmt.Sprintf("    --vertex-project=%s \\", project))
	printer.StepInfo(fmt.Sprintf("    --vertex-wif-provider=%s", wifProvider))
	printer.Blank()
	printer.StepWarn("IAM policy changes may take up to 7 minutes to propagate")
	printer.Blank()
	return nil
}

func runInferenceProvisionQualifiedDryRun(printer *ui.Printer, plan *gcf.GitHubQualifiedRepoPlan, project, pool string) error {
	printer.Banner(Version())
	printer.Blank()
	printer.Header("Dry run: provision WIF for repo-scoped inference (forge-qualified identity)")
	printer.Blank()
	printer.StepInfo(fmt.Sprintf("Repository:   %s", plan.Repo))
	printer.StepInfo(fmt.Sprintf("Identity:     %s", plan.Identity))
	printer.StepInfo(fmt.Sprintf("WIF provider: %s (repo-scoped)", plan.ProviderID))
	printer.StepInfo(fmt.Sprintf("Issuer:       %s", plan.IssuerURI))
	printer.StepInfo(fmt.Sprintf("Condition:    %s", plan.AttributeCondition))
	printer.StepInfo(fmt.Sprintf("Mapping:      %s", gcf.FormatAttributeMapping(plan.AttributeMapping)))
	printer.StepInfo(fmt.Sprintf("Principal:    %s", plan.Principal("<project-number>", pool)))
	printer.Blank()
	printer.StepInfo(fmt.Sprintf("GCP project:  %s", project))
	printer.StepInfo(fmt.Sprintf("WIF pool:     %s", pool))
	printer.Blank()
	printer.StepInfo("Requires (not enabled by this mode; the command fails if they are disabled):")
	printer.StepInfo("  - GCP APIs already enabled: " + strings.Join(gcf.RequiredInferenceAPIs, ", "))
	printer.StepInfo("Would create if missing (existing configuration is never modified):")
	printer.StepInfo(fmt.Sprintf("  - WIF pool: %s", pool))
	printer.StepInfo(fmt.Sprintf("  - WIF OIDC provider: %s", plan.ProviderID))
	printer.StepInfo(fmt.Sprintf("  - IAM binding: roles/aiplatform.user on %s", plan.PrincipalSetSuffix))
	printer.Blank()
	return nil
}

// qualifiedIdentityFlag is the value of --forge-qualified-identity: a boolean
// opt-in that may carry the expected project IAM policy etag
// (--forge-qualified-identity=<etag>). Boolean spellings keep their meaning;
// any other non-empty value is the etag.
type qualifiedIdentityFlag struct {
	enabled bool
	etag    string
}

func (f *qualifiedIdentityFlag) Set(v string) error {
	if b, err := strconv.ParseBool(v); err == nil {
		f.enabled, f.etag = b, ""
		return nil
	}
	if strings.TrimSpace(v) == "" {
		return fmt.Errorf("expected IAM policy etag must not be empty")
	}
	f.enabled, f.etag = true, v
	return nil
}

func (f *qualifiedIdentityFlag) String() string {
	if f.etag != "" {
		return f.etag
	}
	return strconv.FormatBool(f.enabled)
}

func (f *qualifiedIdentityFlag) Type() string { return "etag" }

func runInferenceProvisionQualified(cmd *cobra.Command, printer *ui.Printer, repo, project, pool, expectedEtag string, client gcf.GCFClient, serviceUsage gcf.ServiceUsageClient) error {
	printer.Banner(Version())
	printer.Blank()
	printer.Header("Provisioning WIF for repo-scoped inference (forge-qualified identity): " + repo)
	printer.Blank()

	ctx := cmd.Context()
	gcpClient, serviceUsage := inferenceClients(project, client, serviceUsage)
	provisioner := gcf.NewProvisioner(gcf.Config{
		ProjectID:   project,
		Repo:        repo,
		WIFPoolName: pool,

		ExpectedIAMPolicyEtag: expectedEtag,
	}, gcpClient)

	if err := requireInferenceAPIsEnabled(ctx, printer, serviceUsage, project); err != nil {
		return err
	}

	printer.StepStart("Provisioning WIF infrastructure")
	var result *gcf.QualifiedRepoWIFResult
	wifProvider, err := provisionWithAPIRetry(ctx, printer, project, false, func() (string, error) {
		r, err := provisioner.ProvisionQualifiedGitHubRepoWIF(ctx)
		if err != nil {
			return "", err
		}
		result = r
		return r.WIFProvider, nil
	})
	if err != nil {
		printer.StepFail("WIF provisioning failed")
		return fmt.Errorf("provisioning WIF for inference: %w", err)
	}
	if result.ProviderCreated || result.BindingGranted {
		printer.StepDone("WIF infrastructure ready")
	} else {
		printer.StepDone("WIF provider and IAM binding already match; no changes made")
	}
	printer.Blank()

	printer.KeyValue("WIF Provider", wifProvider)
	printer.KeyValue("IAM Principal", result.Principal)
	printer.Blank()
	printer.StepInfo("Pass this value to the GitHub setup command:")
	printer.StepInfo(fmt.Sprintf("  fullsend github setup %s \\", repo))
	printer.StepInfo(fmt.Sprintf("    --inference-project=%s \\", project))
	printer.StepInfo(fmt.Sprintf("    --inference-wif-provider=%s", wifProvider))
	printer.Blank()
	if result.BindingGranted {
		printer.StepWarn("IAM policy changes may take up to 7 minutes to propagate")
		printer.Blank()
	}
	return nil
}

func runInferenceProvisionDryRun(cmd *cobra.Command, printer *ui.Printer, org, repo, project, pool, provider string) error {
	printer.Banner(Version())
	printer.Blank()

	if repo != "" {
		printer.Header("Dry run: provision WIF for repo-scoped inference")
		printer.Blank()
		printer.StepInfo(fmt.Sprintf("Repository:   %s", repo))
		parts := strings.SplitN(repo, "/", 2)
		providerID := mintcore.BuildRepoProviderID(parts[0], parts[1])
		printer.StepInfo(fmt.Sprintf("WIF provider: %s (repo-scoped)", providerID))
		printer.StepInfo(fmt.Sprintf("Condition:    assertion.repository == '%s'", repo))
	} else {
		printer.Header("Dry run: provision WIF for org-scoped inference")
		printer.Blank()
		printer.StepInfo(fmt.Sprintf("Organization: %s", org))
		printer.StepInfo(fmt.Sprintf("WIF provider: %s (org-scoped)", provider))
		printer.StepInfo(fmt.Sprintf("Condition:    assertion.repository_owner == '%s'", org))
	}

	printer.Blank()
	printer.StepInfo(fmt.Sprintf("GCP project:  %s", project))
	printer.StepInfo(fmt.Sprintf("WIF pool:     %s", pool))
	printer.Blank()
	printer.StepInfo("Would create/update:")
	printer.StepInfo("  - GCP APIs (enabled if missing): " + strings.Join(gcf.RequiredInferenceAPIs, ", "))
	printer.StepInfo(fmt.Sprintf("  - WIF pool: %s", pool))
	printer.StepInfo("  - WIF OIDC provider")
	printer.StepInfo("  - IAM binding: roles/aiplatform.user")
	printer.Blank()

	return nil
}

func runInferenceProvision(cmd *cobra.Command, printer *ui.Printer, org, repo, project, pool, provider string, client gcf.GCFClient, serviceUsage gcf.ServiceUsageClient) error {
	printer.Banner(Version())
	printer.Blank()

	if repo != "" {
		printer.Header("Provisioning WIF for repo-scoped inference: " + repo)
	} else {
		printer.Header("Provisioning WIF for org-scoped inference: " + org)
	}
	printer.Blank()

	ctx := cmd.Context()

	gcpClient, serviceUsage := inferenceClients(project, client, serviceUsage)
	provisioner := gcf.NewProvisioner(gcf.Config{
		ProjectID:   project,
		GitHubOrgs:  []string{org},
		Repo:        repo,
		WIFPoolName: pool,
		WIFProvider: provider,
	}, gcpClient)

	apisEnabled := ensureInferenceAPIs(ctx, printer, serviceUsage, project)

	printer.StepStart("Provisioning WIF infrastructure")
	wifProvider, err := provisionWithAPIRetry(ctx, printer, project, apisEnabled, func() (string, error) {
		return provisioner.ProvisionWIF(ctx)
	})
	if err != nil {
		printer.StepFail("WIF provisioning failed")
		return fmt.Errorf("provisioning WIF for inference: %w", err)
	}
	printer.StepDone("WIF infrastructure ready")
	printer.Blank()

	printer.KeyValue("WIF Provider", wifProvider)
	printer.Blank()

	targetArg := org
	if repo != "" {
		targetArg = repo
	}
	printer.StepInfo("Pass this value to the GitHub setup command:")
	printer.StepInfo(fmt.Sprintf("  fullsend github setup %s \\", targetArg))
	printer.StepInfo(fmt.Sprintf("    --inference-project=%s \\", project))
	printer.StepInfo(fmt.Sprintf("    --inference-wif-provider=%s", wifProvider))
	printer.Blank()
	printer.StepWarn("IAM policy changes may take up to 7 minutes to propagate")
	printer.Blank()

	return nil
}

// inferenceAPIRetryDelays bounds how long provisioning is retried after
// enabling GCP APIs: newly enabled APIs can take a few minutes to become
// usable, during which calls fail with SERVICE_DISABLED.
var inferenceAPIRetryDelays = []time.Duration{
	15 * time.Second,
	30 * time.Second,
	60 * time.Second,
	90 * time.Second,
}

// inferenceSleepFn waits for d or until ctx is done. Override in tests to
// record delays and return immediately instead of sleeping.
var inferenceSleepFn = func(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// inferenceClients fills in live GCP clients for any nil argument. Tests
// pass fakes for both.
func inferenceClients(project string, client gcf.GCFClient, serviceUsage gcf.ServiceUsageClient) (gcf.GCFClient, gcf.ServiceUsageClient) {
	if client != nil && serviceUsage != nil {
		return client, serviceUsage
	}
	live := gcf.NewLiveGCFClient(project)
	if client == nil {
		client = live
	}
	if serviceUsage == nil {
		serviceUsage = live
	}
	return client, serviceUsage
}

// manualEnableAPIsCommand returns the gcloud command that enables apis on
// project.
func manualEnableAPIsCommand(project string, apis []string) string {
	return fmt.Sprintf("gcloud services enable %s --project=%s", strings.Join(apis, " "), project)
}

func printManualEnableAPIs(printer *ui.Printer, project string, apis []string) {
	printer.StepInfo("Enable the required APIs manually (needs roles/serviceusage.serviceUsageAdmin):")
	printer.StepInfo("  " + manualEnableAPIsCommand(project, apis))
}

// ensureInferenceAPIs checks the GCP APIs inference provisioning needs and
// enables any that are disabled. If the APIs cannot be checked or enabled,
// it prints the manual gcloud command and lets provisioning proceed: the
// APIs may already be enabled even when the caller cannot read their
// state. Returns true when it enabled at least one API in this run.
func ensureInferenceAPIs(ctx context.Context, printer *ui.Printer, client gcf.ServiceUsageClient, project string) bool {
	printer.StepStart("Checking required GCP APIs")
	var missing []string
	for _, api := range gcf.RequiredInferenceAPIs {
		enabled, err := client.ServiceEnabled(ctx, project, api)
		if err != nil {
			printer.StepWarn(fmt.Sprintf("Could not check GCP API status: %v", err))
			printManualEnableAPIs(printer, project, gcf.RequiredInferenceAPIs)
			return false
		}
		if !enabled {
			missing = append(missing, api)
		}
	}
	if len(missing) == 0 {
		printer.StepDone("Required GCP APIs already enabled")
		return false
	}

	printer.StepStart("Enabling GCP APIs: " + strings.Join(missing, ", "))
	if err := client.EnableServices(ctx, project, missing); err != nil {
		printer.StepWarn(fmt.Sprintf("Could not enable GCP APIs: %v", err))
		printManualEnableAPIs(printer, project, missing)
		return false
	}
	printer.StepDone("Enabled GCP APIs: " + strings.Join(missing, ", "))
	return true
}

// requireInferenceAPIsEnabled verifies, without changing anything, that the
// GCP APIs inference provisioning needs are already enabled. Unlike
// ensureInferenceAPIs it fails when an API is disabled or its state cannot
// be read, so the opt-in forge-qualified mode makes no GCP write before the
// project is verified.
func requireInferenceAPIsEnabled(ctx context.Context, printer *ui.Printer, client gcf.ServiceUsageClient, project string) error {
	printer.StepStart("Verifying required GCP APIs are enabled")
	var missing []string
	for _, api := range gcf.RequiredInferenceAPIs {
		enabled, err := client.ServiceEnabled(ctx, project, api)
		if err != nil {
			printer.StepFail("Could not verify GCP API status")
			printManualEnableAPIs(printer, project, gcf.RequiredInferenceAPIs)
			return fmt.Errorf("verifying GCP APIs (no changes were made): %w", err)
		}
		if !enabled {
			missing = append(missing, api)
		}
	}
	if len(missing) > 0 {
		printer.StepFail("Required GCP APIs are not enabled: " + strings.Join(missing, ", "))
		printManualEnableAPIs(printer, project, missing)
		return fmt.Errorf("required GCP APIs are not enabled (no changes were made): %s; enable them, then re-run", strings.Join(missing, ", "))
	}
	printer.StepDone("Required GCP APIs already enabled")
	return nil
}

// provisionWithAPIRetry runs provision. When this run enabled APIs
// (apisEnabled) and provision fails because an API is not active yet, it
// retries with bounded backoff. An API-not-enabled failure that is not
// retried (or exhausts its retries) is annotated with the manual gcloud
// command.
func provisionWithAPIRetry(ctx context.Context, printer *ui.Printer, project string, apisEnabled bool, provision func() (string, error)) (string, error) {
	for attempt := 0; ; attempt++ {
		result, err := provision()
		if err == nil || !gcf.IsAPINotEnabledError(err) {
			return result, err
		}
		if !apisEnabled || attempt >= len(inferenceAPIRetryDelays) {
			return "", fmt.Errorf("%w (required GCP APIs are not enabled; run: %s)",
				err, manualEnableAPIsCommand(project, gcf.RequiredInferenceAPIs))
		}
		delay := inferenceAPIRetryDelays[attempt]
		printer.StepWarn(fmt.Sprintf("GCP APIs not active yet, retrying in %s (attempt %d of %d)",
			delay, attempt+2, len(inferenceAPIRetryDelays)+1))
		if sleepErr := inferenceSleepFn(ctx, delay); sleepErr != nil {
			return "", errors.Join(sleepErr, err)
		}
	}
}

// inferenceStatusResult holds the data returned by the status command.
type inferenceStatusResult struct {
	Status      string
	ProjectID   string
	WIFProvider string
	Details     []string // human-readable status lines
}

func newInferenceStatusCmd() *cobra.Command {
	var project string
	var pool string
	var provider string
	var format string

	cmd := &cobra.Command{
		Use:   "status <org|owner/repo>",
		Short: "Check inference WIF health and print config",
		Long: `Checks the health of inference WIF infrastructure and displays
configuration values for handoff to the GitHub admin.

Use --format=env to print KEY=value pairs suitable for copying.
Use --format=json to get a machine-readable status + config output.

Requires the same GCP APIs as 'inference provision' (see 'fullsend inference provision --help').

Required IAM roles on the target project:
  - roles/iam.workloadIdentityPoolViewer          (read WIF pools and providers)
  - roles/browser                                  (resourcemanager.projects.get)`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if project == "" {
				return fmt.Errorf("--project is required")
			}
			if !gcpProjectPattern.MatchString(project) {
				return fmt.Errorf("invalid GCP project ID %q: must be 6-30 lowercase letters, digits, and hyphens", project)
			}

			switch format {
			case "text", "json", "env":
				// valid
			default:
				return fmt.Errorf("--format must be one of: text, json, env (got %q)", format)
			}

			org, repo, err := parseOrgOrRepo(args[0])
			if err != nil {
				return err
			}

			if repo != "" && cmd.Flags().Changed("provider") {
				return fmt.Errorf("--provider is not supported in repo-scoped mode (provider ID is auto-generated from owner/repo)")
			}

			if org == gcf.PlaceholderOrg {
				return fmt.Errorf("cannot check status of reserved placeholder org %q", org)
			}

			return runInferenceStatus(cmd, org, repo, project, pool, provider, format, nil)
		},
	}

	cmd.Flags().StringVar(&project, "project", "", "GCP project ID for Agent Platform (required)")
	cmd.Flags().StringVar(&pool, "pool", gcf.DefaultInferencePool, "WIF pool name")
	cmd.Flags().StringVar(&provider, "provider", "github-oidc", "WIF provider name")
	cmd.Flags().StringVar(&format, "format", "text", "output format: text, json, env")

	return cmd
}

func runInferenceStatus(cmd *cobra.Command, org, repo, project, pool, provider, format string, client gcf.GCFClient) error {
	ctx := cmd.Context()
	gcpClient := client
	if gcpClient == nil {
		gcpClient = gcf.NewLiveGCFClient(project)
	}

	poolName := pool
	providerName := provider
	if repo != "" {
		parts := strings.SplitN(repo, "/", 2)
		providerName = mintcore.BuildRepoProviderID(parts[0], parts[1])
	}

	result := &inferenceStatusResult{
		ProjectID: project,
	}

	// Step 1: Look up project number.
	projectNumber, err := gcpClient.GetProjectNumber(ctx, project)
	if err != nil {
		result.Status = "error"
		result.Details = append(result.Details, fmt.Sprintf("Failed to get project number: %v", err))
		return outputStatus(cmd, result, format)
	}
	result.Details = append(result.Details, "Project number: "+projectNumber)

	// Step 2: Check WIF provider exists.
	providerInfo, err := gcpClient.GetWIFProvider(ctx, projectNumber, poolName, providerName)
	if err != nil {
		result.Status = "error"
		result.Details = append(result.Details, fmt.Sprintf("Failed to check WIF provider: %v", err))
		return outputStatus(cmd, result, format)
	}

	if providerInfo == nil {
		result.Status = "not_provisioned"
		result.Details = append(result.Details, fmt.Sprintf("WIF pool %q or provider %q not found", poolName, providerName))
		result.Details = append(result.Details, "Run 'fullsend inference provision' to create the infrastructure")
		return outputStatus(cmd, result, format)
	}

	// Step 3: Build WIF provider resource name.
	wifProvider := fmt.Sprintf("projects/%s/locations/global/workloadIdentityPools/%s/providers/%s",
		projectNumber, poolName, providerName)
	result.WIFProvider = wifProvider

	// Step 4: Parse attribute condition for validation.
	condition := providerInfo.AttributeCondition
	result.Details = append(result.Details, "WIF provider: "+wifProvider)
	result.Details = append(result.Details, "Attribute condition: "+condition)

	// A soft-deleted provider is still returned by providers.get (state
	// DELETED, not 404) with its condition intact, and a disabled one keeps
	// its config too; neither can exchange tokens.
	healthy := true
	if providerInfo.Disabled {
		result.Details = append(result.Details, "WIF provider is disabled and cannot exchange tokens")
		healthy = false
	}
	if providerInfo.State != "" && providerInfo.State != gcf.WIFProviderStateActive {
		result.Details = append(result.Details, fmt.Sprintf("WIF provider state is %s and cannot exchange tokens", providerInfo.State))
		healthy = false
	}
	if repo != "" {
		if conditionMatchesRepo(condition, repo) {
			result.Details = append(result.Details, "Condition matches repo: OK")
		} else {
			expected := fmt.Sprintf("assertion.repository == '%s'", repo)
			result.Details = append(result.Details, fmt.Sprintf("Condition mismatch: expected %q", expected))
			healthy = false
		}
	} else {
		if conditionMatchesOrg(condition, org) {
			if strings.EqualFold(
				condition,
				fmt.Sprintf("assertion.repository_owner == '%s'", org),
			) {
				result.Details = append(result.Details, "Condition matches org: OK")
			} else {
				result.Details = append(result.Details, "Condition includes org (multi-org pool): OK")
			}
		} else {
			result.Details = append(result.Details, fmt.Sprintf("Condition does not include org %q", org))
			healthy = false
		}
	}

	if healthy {
		result.Status = "healthy"
	} else {
		result.Status = "unhealthy"
	}
	return outputStatus(cmd, result, format)
}

func outputStatus(cmd *cobra.Command, result *inferenceStatusResult, format string) error {
	switch format {
	case "json":
		output, err := formatStatusJSON(result)
		if err != nil {
			return err
		}
		fmt.Fprintln(cmd.OutOrStdout(), output)
	case "env":
		fmt.Fprint(cmd.OutOrStdout(), formatStatusEnv(result))
	default:
		printer := ui.New(cmd.OutOrStdout())
		printer.Banner(Version())
		printer.Blank()
		printer.Header("Inference Status")
		printer.Blank()

		switch result.Status {
		case "healthy":
			printer.StepDone("Status: healthy")
		case "unhealthy":
			printer.StepWarn("Status: unhealthy")
		case "not_provisioned":
			printer.StepFail("Status: not provisioned")
		default:
			printer.StepFail("Status: " + result.Status)
		}

		for _, detail := range result.Details {
			printer.StepInfo(detail)
		}

		printer.Blank()
		if result.WIFProvider != "" {
			printer.Header("Config values for handoff")
			printer.Blank()
			printer.KeyValue("FULLSEND_GCP_PROJECT_ID", result.ProjectID)
			printer.KeyValue("FULLSEND_GCP_WIF_PROVIDER", result.WIFProvider)
			printer.Blank()
		}
	}

	switch result.Status {
	case "healthy", "not_provisioned":
		return nil
	default:
		return fmt.Errorf("inference status: %s", result.Status)
	}
}

func formatStatusJSON(result *inferenceStatusResult) (string, error) {
	data := map[string]interface{}{
		"status":  result.Status,
		"details": result.Details,
	}
	if result.WIFProvider != "" {
		data["FULLSEND_GCP_PROJECT_ID"] = result.ProjectID
		data["FULLSEND_GCP_WIF_PROVIDER"] = result.WIFProvider
	}
	b, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshaling status JSON: %w", err)
	}
	return string(b), nil
}

func formatStatusEnv(result *inferenceStatusResult) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("FULLSEND_INFERENCE_STATUS=%s\n", result.Status))
	if result.WIFProvider != "" {
		sb.WriteString(fmt.Sprintf("FULLSEND_GCP_PROJECT_ID=%s\n", result.ProjectID))
		sb.WriteString(fmt.Sprintf("FULLSEND_GCP_WIF_PROVIDER=%s\n", result.WIFProvider))
	}
	return sb.String()
}

// conditionMatchesRepo reports whether the WIF attribute condition matches a
// repo-scoped assertion. Comparison is case-insensitive because GitHub OIDC
// tokens preserve the canonical display case of org/repo names (e.g.
// "RedHatProductSecurity/osidb-bindings"), so conditions written with any
// case variant should be accepted.
func conditionMatchesRepo(condition, repo string) bool {
	expected := fmt.Sprintf("assertion.repository == '%s'", repo)
	return strings.EqualFold(condition, expected)
}

// conditionMatchesOrg reports whether the WIF attribute condition matches an
// org-scoped assertion, either as a single-org condition or as a member of a
// multi-org pool. Comparison is case-insensitive for the same reason as
// conditionMatchesRepo.
func conditionMatchesOrg(condition, org string) bool {
	expected := fmt.Sprintf("assertion.repository_owner == '%s'", org)
	if strings.EqualFold(condition, expected) {
		return true
	}
	// Multi-org pool: condition may contain the org in an "in [...]" list.
	return strings.Contains(condition, "repository_owner") &&
		strings.Contains(strings.ToLower(condition), strings.ToLower(fmt.Sprintf("'%s'", org)))
}

func newInferenceDeprovisionCmd() *cobra.Command {
	var project string
	var pool string
	var provider string
	var dryRun bool

	cmd := &cobra.Command{
		Use:   "deprovision <org|owner/repo>",
		Short: "Remove inference WIF access for an org or repo",
		Long: `Removes inference WIF access for a GitHub organization or repository.

Org-scoped mode (e.g. 'fullsend inference deprovision acme'):
  Removes the org from the shared WIF provider's attribute condition.
  The WIF pool and provider are left in place for other orgs.

Repo-scoped mode (e.g. 'fullsend inference deprovision acme/widget'):
  Deletes the repo's dedicated WIF provider entirely.

Note: the IAM binding (roles/aiplatform.user) is NOT automatically
revoked. To fully revoke access, remove the IAM binding manually in
the GCP console or via gcloud.

Requires the same GCP APIs as 'inference provision' (see 'fullsend inference provision --help').

Required IAM roles on the target project:
  - roles/iam.workloadIdentityPoolAdmin        (update or delete WIF providers)`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if project == "" {
				return fmt.Errorf("--project is required")
			}
			if !gcpProjectPattern.MatchString(project) {
				return fmt.Errorf("invalid GCP project ID %q: must be 6-30 lowercase letters, digits, and hyphens", project)
			}

			org, repo, err := parseOrgOrRepo(args[0])
			if err != nil {
				return err
			}

			if repo != "" && cmd.Flags().Changed("provider") {
				return fmt.Errorf("--provider is not supported in repo-scoped mode (provider ID is auto-generated from owner/repo)")
			}

			if org == gcf.PlaceholderOrg {
				return fmt.Errorf("cannot deprovision reserved placeholder org %q", org)
			}

			printer := ui.New(cmd.OutOrStdout())

			if dryRun {
				return runInferenceDeprovisionDryRun(printer, org, repo, project, pool, provider)
			}

			return runInferenceDeprovision(cmd, printer, org, repo, project, pool, provider)
		},
	}

	cmd.Flags().StringVar(&project, "project", "", "GCP project ID for Agent Platform (required)")
	cmd.Flags().StringVar(&pool, "pool", gcf.DefaultInferencePool, "WIF pool name")
	cmd.Flags().StringVar(&provider, "provider", "github-oidc", "WIF provider name (org-scoped only)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "preview changes without making them")

	return cmd
}

func runInferenceDeprovisionDryRun(printer *ui.Printer, org, repo, project, pool, provider string) error {
	printer.Banner(Version())
	printer.Blank()

	if repo != "" {
		printer.Header("Dry run: deprovision repo " + repo + " from inference")
		printer.Blank()
		parts := strings.SplitN(repo, "/", 2)
		providerID := mintcore.BuildRepoProviderID(parts[0], parts[1])
		printer.StepInfo(fmt.Sprintf("Repository:   %s", repo))
		printer.StepInfo(fmt.Sprintf("GCP project:  %s", project))
		printer.StepInfo(fmt.Sprintf("WIF pool:     %s", pool))
		printer.StepInfo(fmt.Sprintf("WIF provider: %s (repo-scoped)", providerID))
		printer.Blank()
		printer.StepInfo("Would perform:")
		printer.StepInfo(fmt.Sprintf("  1. Delete WIF provider %s", providerID))
	} else {
		printer.Header("Dry run: deprovision org " + org + " from inference")
		printer.Blank()
		printer.StepInfo(fmt.Sprintf("Organization: %s", org))
		printer.StepInfo(fmt.Sprintf("GCP project:  %s", project))
		printer.StepInfo(fmt.Sprintf("WIF pool:     %s", pool))
		printer.StepInfo(fmt.Sprintf("WIF provider: %s", provider))
		printer.Blank()
		printer.StepInfo("Would perform:")
		printer.StepInfo(fmt.Sprintf("  1. Remove %s from WIF provider %s attribute condition", org, provider))
	}

	printer.Blank()
	printer.StepWarn("IAM binding (roles/aiplatform.user) is NOT revoked automatically")
	printer.Blank()
	return nil
}

func runInferenceDeprovision(cmd *cobra.Command, printer *ui.Printer, org, repo, project, pool, provider string) error {
	printer.Banner(Version())
	printer.Blank()

	ctx := cmd.Context()
	gcpClient := gcf.NewLiveGCFClient(project)

	if repo != "" {
		printer.Header("Deprovisioning inference for repo: " + repo)
		printer.Blank()

		parts := strings.SplitN(repo, "/", 2)
		providerID := mintcore.BuildRepoProviderID(parts[0], parts[1])

		provisioner := gcf.NewProvisioner(gcf.Config{
			ProjectID:   project,
			WIFPoolName: pool,
		}, gcpClient)

		printer.StepStart("Deleting WIF provider " + providerID)
		if err := provisioner.DeleteWIFProvider(ctx, providerID); err != nil {
			printer.StepFail("Failed to delete WIF provider")
			return fmt.Errorf("deleting WIF provider: %w", err)
		}
		printer.StepDone("WIF provider deleted")

		printer.Blank()
		printer.Summary("Inference deprovisioning complete", []string{
			fmt.Sprintf("Repository: %s", repo),
			fmt.Sprintf("GCP project: %s", project),
			fmt.Sprintf("Deleted WIF provider: %s", providerID),
			"Note: IAM binding (roles/aiplatform.user) was NOT revoked — remove manually if needed",
		})
	} else {
		printer.Header("Deprovisioning inference for org: " + org)
		printer.Blank()

		provisioner := gcf.NewProvisioner(gcf.Config{
			ProjectID:   project,
			GitHubOrgs:  []string{org},
			WIFPoolName: pool,
			WIFProvider: provider,
		}, gcpClient)

		printer.StepStart("Removing org from WIF provider condition")
		if err := provisioner.RemoveOrgFromWIFCondition(ctx, org); err != nil {
			printer.StepFail("Failed to update WIF condition")
			return fmt.Errorf("updating WIF condition: %w", err)
		}
		printer.StepDone("WIF condition updated")

		printer.Blank()
		printer.Summary("Inference deprovisioning complete", []string{
			fmt.Sprintf("Organization: %s", org),
			fmt.Sprintf("GCP project: %s", project),
			"Note: IAM binding (roles/aiplatform.user) was NOT revoked — remove manually if needed",
		})
	}

	return nil
}
