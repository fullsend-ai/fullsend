package repos

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/scaffold"
)

// ContentDriftFile describes a scaffold file whose installed content
// differs from the expected template output after ref normalization.
type ContentDriftFile struct {
	// Path is the expected path from the template. Use InstalledPath
	// when reporting drift to show the actual location on the forge.
	Path string

	// InstalledPath is the actual path of the file on the forge. For
	// workflow files this may differ from Path due to extension
	// differences (.yml vs .yaml).
	InstalledPath string

	// Expected is the rendered template content for this file.
	Expected []byte
}

// CheckFileContentDrift compares expected scaffold files against
// installed files on the forge, returning files whose content has
// drifted. Refs are normalized with replaceShimRef before comparison
// so that ref-format differences (tag vs SHA, annotation presence) do
// not produce false positives — ref drift is detected separately.
//
// Both the status and converge paths use this function so they share
// the same comparison logic and cannot diverge.
//
// Missing workflow and thin-caller files are handled by ProbeComponents;
// auxiliary scaffold files with forge-specific health semantics are also
// checked there.
func CheckFileContentDrift(ctx context.Context, client forge.Client,
	owner, repo string, fc ForgeConfig, forgeName string,
	expectedFiles []forge.TreeFile) ([]ContentDriftFile, error) {

	var drifted []ContentDriftFile

	for _, ef := range expectedFiles {
		// Skip config.yaml and base config files. An unmanaged
		// config.yaml is owned by the repository; managed-configuration
		// drift is compared against the canonical rendered configuration,
		// and base-file drift against the declared preset — not against
		// BuildScaffoldFiles.
		if ef.Path == ".fullsend/config.yaml" || ef.Path == ".fullsend/config.base.yaml" {
			continue
		}

		// For workflow files the installed copy may use a different
		// extension (.yml vs .yaml), so try all known workflow paths.
		var installed []byte
		installedPath := ef.Path
		if slices.Contains(fc.WorkflowPaths, ef.Path) {
			for _, path := range fc.WorkflowPaths {
				content, readErr := client.GetFileContent(ctx, owner, repo, path)
				if readErr == nil {
					installed = content
					installedPath = path
					break
				}
				if !forge.IsNotFound(readErr) {
					return nil, fmt.Errorf("reading file %s: %w", path, readErr)
				}
			}
		} else {
			content, readErr := client.GetFileContent(ctx, owner, repo, ef.Path)
			if readErr == nil {
				installed = content
			} else if !forge.IsNotFound(readErr) {
				return nil, fmt.Errorf("reading file %s: %w", ef.Path, readErr)
			}
		}

		if installed == nil {
			// File not found — presence drift is handled by
			// ProbeComponents; content comparison not applicable.
			// Exception: the GitLab webhook dispatcher files are probed
			// only when the installed wrapper already references them, so
			// a rollout that is about to rewrite the wrapper must deliver
			// them here when the selected version's scaffold includes them.
			// The same holds for the GitHub fork pull request stub: the
			// probe expects it only once the installed shim triggers on it.
			if (forgeName == ForgeGitLab && slices.Contains(gitlabDispatcherPaths(), ef.Path)) ||
				(forgeName != ForgeGitLab && ef.Path == scaffold.ForkPRStubPath) {
				drifted = append(drifted, ContentDriftFile{
					Path:          ef.Path,
					InstalledPath: ef.Path,
					Expected:      ef.Content,
				})
			}
			continue
		}

		// Normalize refs to a placeholder so that ref-string
		// differences do not cause false content drift.
		installedNorm, _ := replaceShimRef(installed, "NORMALIZED_REF", "", fc, forgeName)
		expectedNorm, _ := replaceShimRef(ef.Content, "NORMALIZED_REF", "", fc, forgeName)

		if !bytes.Equal(installedNorm, expectedNorm) {
			drifted = append(drifted, ContentDriftFile{
				Path:          ef.Path,
				InstalledPath: installedPath,
				Expected:      ef.Content,
			})
		}
	}

	return drifted, nil
}

// OrphanFile describes a file that exists on the forge at a managed
// scaffold path but is no longer produced by the current template.
type OrphanFile struct {
	Path string
}

// CheckOrphanFiles compares the set of managed scaffold paths against
// the expected template output, checking which managed paths exist on
// the forge but are absent from the expected files. These are orphan
// files — leftover from a previous template version.
func CheckOrphanFiles(ctx context.Context, client forge.Client,
	owner, repo string, fc ForgeConfig, forgeName string,
	expectedFiles []forge.TreeFile) ([]OrphanFile, error) {

	expectedPaths := make(map[string]bool, len(expectedFiles))
	for _, f := range expectedFiles {
		expectedPaths[f.Path] = true
	}

	// Enumerate all managed scaffold paths for this forge.
	seen := make(map[string]bool)
	var managedPaths []string
	addUnique := func(paths ...string) {
		for _, p := range paths {
			if !seen[p] {
				seen[p] = true
				managedPaths = append(managedPaths, p)
			}
		}
	}
	addUnique(fc.WorkflowPaths...)
	switch forgeName {
	case ForgeGitHub, "":
		addUnique(scaffold.PerRepoThinCallerPaths()...)
		addUnique(scaffold.ForkPRStubPath)
	case ForgeGitLab:
		addUnique(ScaffoldPathsForForge(ForgeGitLab)...)
	}
	addUnique(".fullsend/config.yaml")

	var orphans []OrphanFile
	for _, p := range managedPaths {
		if expectedPaths[p] {
			continue
		}
		_, err := client.GetFileContent(ctx, owner, repo, p)
		if err != nil {
			if forge.IsNotFound(err) {
				continue
			}
			return nil, fmt.Errorf("checking file %s: %w", p, err)
		}
		orphans = append(orphans, OrphanFile{Path: p})
	}

	return orphans, nil
}

// OrphanVar describes a repository variable with the FULLSEND_ prefix
// that exists on the forge but is not in the current managed variable set.
type OrphanVar struct {
	Name string
}

// CheckOrphanVars lists all repository variables on the forge and returns
// those with the FULLSEND_ prefix that are not in the managed variable set
// for the given forge. These are orphan variables — leftover from a
// previous installation or a removed feature. GitLab retired poll-state
// variables (gitlabRetiredLegacyVars) are known-retired: they are not
// reported as orphans, so leftovers on older installations do not warn.
//
// The managed set is computed using the FULL superset of possible
// managed variables — conditional fields (InferenceRegion,
// ReviewAppClientID, InferenceServiceAccount) are populated with
// placeholders so that variables like FULLSEND_GCP_REGION are never flagged
// as orphans just because the caller doesn't know their expected value. A
// leftover FULLSEND_GCP_SERVICE_ACCOUNT is reported as obsolete drift
// instead (see obsoleteInferenceVariables).
func CheckOrphanVars(ctx context.Context, client forge.Client,
	owner, repo string, cfg InstallConfig, mintURL string) ([]OrphanVar, error) {

	// Build the superset: populate optional fields with placeholders
	// so all conditionally-managed variables are included.
	maxCfg := cfg
	if maxCfg.InferenceRegion == "" {
		maxCfg.InferenceRegion = "placeholder"
	}
	if maxCfg.ReviewAppClientID == "" {
		maxCfg.ReviewAppClientID = "placeholder"
	}
	if maxCfg.AppSet == "" {
		maxCfg.AppSet = "placeholder"
	}
	if maxCfg.InferenceServiceAccount == "" {
		maxCfg.InferenceServiceAccount = "placeholder"
	}
	managed, err := managedVarsForForge(maxCfg, mintURL)
	if err != nil {
		return nil, err
	}

	managedNames := make(map[string]bool, len(managed))
	for _, v := range managed {
		managedNames[v.Name] = true
	}

	// On GitLab, secrets are stored as masked CI/CD variables, so
	// ListRepoVariables returns them. Exclude required secrets from
	// orphan detection — they are not orphans.
	// Inference secrets of every auth method are managed.
	for _, s := range managedInferenceSecrets() {
		managedNames[s] = true
	}
	// Install records the trace signing key's key ID in this variable on
	// GitHub (ADR 0154). It is managed but, like FULLSEND_DISPATCH_SECRET,
	// not required.
	if cfg.Forge != ForgeGitLab {
		managedNames[forge.VarTraceSigningKeyID] = true
		managedNames[forge.VarDispatchSecretCreatedAt] = true
	}
	// FULLSEND_DISPATCH_SECRET is auto-provisioned by install/converge
	// to sign poll state. It is managed, not an orphan, but is
	// intentionally not in requiredSecretsForForge — that would mark
	// existing installs incomplete solely because the secret is new.
	if cfg.Forge == ForgeGitLab {
		managedNames[forge.SecretDispatch] = true
		// The webhook fast path owns its pipeline trigger token and webhook
		// secret. They are stored as masked CI/CD variables, so the variable
		// listing returns them, but they are managed, not orphans.
		managedNames[forge.SecretTriggerToken] = true
		managedNames[forge.SecretWebhookSecret] = true
		// Fullsend reserves the trace signing key's name (ADR 0154). The
		// variable listing returns it, but it is managed, not an orphan.
		managedNames[forge.SecretTraceSigningKey] = true
		// Install writes the Jira polling credentials (convergeJiraPoll)
		// outside installSecretsForForge and keeps them while polling is
		// disabled, so they are managed, not orphans, regardless of the
		// current Jira discovery setting. They stay out of
		// requiredSecretsForForge, which would mark installs without Jira
		// incomplete.
		for _, name := range jiraManagedSecrets {
			managedNames[name] = true
		}
		for _, name := range gitlabRetiredLegacyVars {
			managedNames[name] = true
		}
		for _, name := range gitLabRoleUninstallVars {
			managedNames[name] = true
		}
	}

	forgeVars, err := client.ListRepoVariables(ctx, owner, repo)
	if err != nil {
		return nil, fmt.Errorf("listing repo variables: %w", err)
	}

	var orphans []OrphanVar
	for name := range forgeVars {
		if !strings.HasPrefix(name, "FULLSEND_") {
			continue
		}
		if managedNames[name] {
			continue
		}
		// OpenAI WIF identifiers are a user-provided identifier source:
		// supported, but not installer-owned. They configure the OpenAI
		// provider for openai-wif repositories and for OpenAI WIF
		// sub-agents of a vertex-wif parent, where they do not override
		// the Vertex authentication. On an openai-api-key route (without
		// openai-wif also selected) they are retained drift: the runtime
		// would still prefer them over the key.
		if usesVertexCredentials(cfg.InferenceAuth) && !usesOpenAIKeyRoute(cfg.InferenceAuth) &&
			slices.Contains(openAIWIFVariables, name) {
			continue
		}
		if cfg.Forge == ForgeGitLab && IsGitLabRoleManagedVar(name) {
			continue
		}
		// The transient installer lease is not an orphan while a concurrent
		// install holds it.
		if cfg.Forge == ForgeGitLab && name == GitLabProjectLeaseVar {
			continue
		}
		orphans = append(orphans, OrphanVar{Name: name})
	}
	sort.Slice(orphans, func(i, j int) bool { return orphans[i].Name < orphans[j].Name })

	return orphans, nil
}
