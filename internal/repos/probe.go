package repos

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/scaffold"
)

// ComponentStatus describes the state of a single installation component
// as probed from the forge. Both install and status use this to answer
// "what's wrong with this repo?" — install acts on the answer, status
// reports it.
type ComponentStatus struct {
	// Name identifies the component, prefixed by category:
	//   "workflow", "thin-caller:<path>", "scaffold:<path>", "var:<name>",
	//   "secret:<name>", "schedule:<name>", "openai-wif:<name>"
	Name string

	// Present is true when the component exists on the forge.
	Present bool

	// Inherited is true when an organization secret shared with the
	// repository satisfies the requirement without a repository secret.
	Inherited bool

	// Expected is the manifest's desired value. Empty when value
	// checking does not apply (e.g., secrets whose values cannot be
	// read back, or when no expected value was provided).
	Expected string

	// Actual is the component's current value on the forge. Empty
	// when the component is not present or its value is opaque.
	Actual string

	// ActualSensitive is true when the stored value must not be echoed
	// in human-visible output: the forge marks it masked or delivers it
	// as a file (GitLab CI/CD masked flag, variable_type "file"). GitHub
	// managed variables are never masked. The raw value still drives
	// drift comparison.
	ActualSensitive bool

	// Match is true when the component meets its requirement. When no
	// inference.auth is selected, both GCP secrets absent is also a match
	// because Vertex is optional (see ProbeComponentsForAuth).
	Match bool
}

// AllMatch returns true when every ComponentStatus has Match == true.
func AllMatch(components []ComponentStatus) bool {
	for _, c := range components {
		if !c.Match {
			return false
		}
	}
	return true
}

// DriftFieldName returns the component name without its category prefix,
// suitable for use as a Drift.Field value. "var:FULLSEND_MINT_URL"
// becomes "FULLSEND_MINT_URL"; "workflow" stays "workflow".
func DriftFieldName(componentName string) string {
	if _, after, ok := strings.Cut(componentName, ":"); ok {
		return after
	}
	return componentName
}

// ProbeComponents checks all per-repo installation components and
// returns their status.
//
// Components checked:
//   - Shim workflow file (presence)
//   - GitLab trust script (presence)
//   - Per-repo thin callers (presence, GitHub only)
//   - Required variables (presence; values compared when expectedVarValues
//     contains a non-empty entry for the variable name)
//   - Required secrets (presence only — values cannot be read back)
//
// expectedVarValues maps variable names to their expected values for
// value-level drift detection. Pass nil for presence-only checking.
func ProbeComponents(ctx context.Context, client forge.Client, owner, repo, forgeName string, fc ForgeConfig, expectedVarValues map[string]string) ([]ComponentStatus, error) {
	return probeComponents(ctx, client, owner, repo, forgeName, "", credentialProbe{}, fc, expectedVarValues)
}

// ProbeComponentsForAuth is ProbeComponents for a repository whose
// effective inference.auth is known. The secrets probed are the ones
// that carry the selected method's credentials (inferenceSecretsForAuth),
// and each must be present to match. An empty auth is a gateway-only
// repository (past RequireInferenceAuth, its inference.gateway route
// authenticates on its own): it probes no provider secrets, so a leftover
// GCP secret never reports drift that convergence cannot clear. Use
// ProbeComponents for the legacy optional-Vertex probe.
// openai-wif probes the GCP pair the same optional way and adds an
// openai-wif:identifiers component that matches only when a complete set
// of OpenAI WIF identifiers is live on the default branch. Installed repos
// also report openai-wif:workflows for their live workflow contract. A
// mix probes the secrets of every selected method; the GCP pair is
// required only when vertex-wif is among them.
func ProbeComponentsForAuth(ctx context.Context, client forge.Client, owner, repo, forgeName, auth string, fc ForgeConfig, expectedVarValues map[string]string) ([]ComponentStatus, error) {
	return probeComponents(ctx, client, owner, repo, forgeName, auth, credentialProbe{gatewayOnly: auth == ""}, fc, expectedVarValues)
}

// ProbeComponentsForConfig is ProbeComponentsForAuth for a resolved
// repository configuration. It differs only for a gateway-only repository
// whose inference.gateway block uses the api-key mode: the gateway API key
// secret (FULLSEND_INFERENCE_GATEWAY_API_KEY, which setup never writes) is
// then probed and must be present to match, because runs fail without it.
// An oidc gateway-only repository needs no secret.
func ProbeComponentsForConfig(ctx context.Context, client forge.Client, cfg ResolvedConfig, fc ForgeConfig, expectedVarValues map[string]string) ([]ComponentStatus, error) {
	return probeComponentsForConfig(ctx, client, cfg, fc, expectedVarValues, false, false)
}

// probeComponentsForConfig checks the credentials selected by the manifest.
// For a supplied OpenAI key or GCP project (including a declared
// inference.project), check only the local destination of the write.
func probeComponentsForConfig(ctx context.Context, client forge.Client, cfg ResolvedConfig, fc ForgeConfig, expectedVarValues map[string]string, openAIKeySupplied, vertexSupplied bool) ([]ComponentStatus, error) {
	creds := credentialProbe{
		gatewayOnly:       cfg.InferenceAuth == "",
		gatewayAPIKey:     cfg.requiresGatewayAPIKey(),
		openAIKeySupplied: openAIKeySupplied,
		vertexSupplied:    vertexSupplied || cfg.DeclaredInferenceProject != "",
	}
	return probeComponents(ctx, client, cfg.Owner, cfg.Repo, cfg.Forge, cfg.InferenceAuth, creds, fc, expectedVarValues)
}

type credentialProbe struct {
	gatewayOnly       bool
	gatewayAPIKey     bool
	openAIKeySupplied bool
	vertexSupplied    bool
}

// mayInherit reports whether a shared GitHub organization secret may
// satisfy the absent repository secret name: the selected configuration
// requires it and this run does not write it as a repository secret.
// Optional secrets (the GCP pair without vertex-wif) stay repository-local.
func (c credentialProbe) mayInherit(forgeName, auth, name string) bool {
	if forgeName != ForgeGitHub {
		return false
	}
	switch name {
	case forge.SecretOpenAIAPIKey:
		return !c.openAIKeySupplied
	case forge.SecretGCPProjectID, forge.SecretGCPWIFProvider:
		return !c.vertexSupplied && inferenceAuthHas(auth, InferenceAuthVertexWIF)
	case forge.SecretInferenceGatewayAPIKey:
		return c.gatewayOnly
	}
	return false
}

// inheritSecret marks cs, whose repository secret is absent, as satisfied
// when GitHub shares a matching organization secret with the repository.
// Only the effective credential check may inherit a secret; cleanup and
// orphan detection stay repository-local. A failed lookup is an error, not
// an absent secret.
func (c credentialProbe) inheritSecret(ctx context.Context, client forge.Client, owner, repo, forgeName, auth string, cs *ComponentStatus) error {
	name := DriftFieldName(cs.Name)
	if !c.mayInherit(forgeName, auth, name) {
		return nil
	}
	shared, err := client.InheritedRepoSecretExists(ctx, owner, repo, name)
	if err != nil {
		return fmt.Errorf("checking %s shared with %s/%s: %w", name, owner, repo, err)
	}
	cs.Inherited = shared
	cs.Present = shared
	cs.Match = shared
	return nil
}

// probeComponents implements ProbeComponents, ProbeComponentsForAuth, and
// ProbeComponentsForConfig. A gateway-only probe skips provider secrets
// and checks the gateway key only when the gateway requires it.
func probeComponents(ctx context.Context, client forge.Client, owner, repo, forgeName, auth string, creds credentialProbe, fc ForgeConfig, expectedVarValues map[string]string) ([]ComponentStatus, error) {
	var results []ComponentStatus

	// Workflow presence is the current carrier (WorkflowPaths).
	content, _, carrierPresent, err := readWorkflowMarker(ctx, client, owner, repo, fc)
	if err != nil {
		return nil, fmt.Errorf("checking workflow file: %w", err)
	}
	var workflowRef string
	if content != nil {
		workflowRef = extractWorkflowRef(content, fc)
	}
	workflowPresent := carrierPresent
	results = append(results, ComponentStatus{
		Name:    "workflow",
		Present: workflowPresent,
		Actual:  workflowRef,
		Match:   workflowPresent,
	})

	// Auxiliary GitLab scripts are sourced by the poll and agent templates
	// but are not themselves the workflow component. Probe them separately
	// so status and converge can detect and repair installs missing only
	// these files.
	if forgeName == ForgeGitLab {
		scriptPaths := gitlabAuxiliaryScriptPaths()
		// The webhook dispatcher template and script exist only in
		// scaffold versions whose pipeline wrapper includes them, so a
		// pre-dispatcher install must not report them missing. An
		// unchanged-ref rollout that has not yet rewritten the wrapper is
		// covered by CheckFileContentDrift, which compares against the
		// selected version's expected files.
		if gitlabWrapperReferencesDispatcher(content) {
			scriptPaths = append(scriptPaths, gitlabDispatcherPaths()...)
		}
		for _, path := range scriptPaths {
			_, err := client.GetFileContent(ctx, owner, repo, path)
			if err != nil && !forge.IsNotFound(err) {
				return nil, fmt.Errorf("checking GitLab scaffold file %s: %w", path, err)
			}
			present := err == nil
			results = append(results, ComponentStatus{
				Name:    "scaffold:" + path,
				Present: present,
				Match:   present,
			})
		}
	}

	// The fork pull request stub (GitHub only). Only a shim that triggers
	// on the stub's runs needs it, so an install from a release before the
	// stub does not report it missing; an unchanged-ref rollout that has
	// not yet rewritten the shim is covered by CheckFileContentDrift.
	if (forgeName == ForgeGitHub || forgeName == "") && scaffold.ShimReferencesForkPRStub(content) {
		_, stubErr := client.GetFileContent(ctx, owner, repo, scaffold.ForkPRStubPath)
		if stubErr != nil && !forge.IsNotFound(stubErr) {
			return nil, fmt.Errorf("checking fork pull request stub %s: %w", scaffold.ForkPRStubPath, stubErr)
		}
		present := stubErr == nil
		results = append(results, ComponentStatus{
			Name:    "scaffold:" + scaffold.ForkPRStubPath,
			Present: present,
			Match:   present,
		})
	}

	// Per-repo thin callers (GitHub only).
	if forgeName == ForgeGitHub || forgeName == "" {
		for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
			_, tcErr := client.GetFileContent(ctx, owner, repo, tcPath)
			if tcErr != nil {
				if forge.IsNotFound(tcErr) {
					results = append(results, ComponentStatus{
						Name:    "thin-caller:" + tcPath,
						Present: false,
						Match:   false,
					})
					continue
				}
				return nil, fmt.Errorf("checking thin caller %s: %w", tcPath, tcErr)
			}
			results = append(results, ComponentStatus{
				Name:    "thin-caller:" + tcPath,
				Present: true,
				Match:   true,
			})
		}
	}

	// Required variables (forge-specific list).
	probedVars := make(map[string]bool)
	for _, varName := range requiredVarsForForge(forgeName) {
		probedVars[varName] = true
		v, exists, err := client.GetRepoVariableInfo(ctx, owner, repo, varName)
		if err != nil {
			return nil, fmt.Errorf("checking variable %s: %w", varName, err)
		}
		cs := ComponentStatus{
			Name:            "var:" + varName,
			Present:         exists,
			Actual:          v.Value,
			ActualSensitive: v.Masked || v.FileType,
			Match:           exists,
		}
		if expectedVarValues != nil {
			if expected, hasExpected := expectedVarValues[varName]; hasExpected && expected != "" {
				cs.Expected = expected
				cs.Match = exists && v.Value == expected
			}
		}
		results = append(results, cs)
	}

	// Additional static variables from expectedVarValues that are not
	// in the required list. These are optional install-time variables
	// (e.g., FULLSEND_GCP_REGION, FULLSEND_REVIEW_CLIENT_ID) that
	// should be value-checked when expected values are provided.
	// Sort keys for deterministic ordering of ComponentStatus entries.
	var extraVarNames []string
	for varName := range expectedVarValues {
		if !probedVars[varName] && expectedVarValues[varName] != "" {
			extraVarNames = append(extraVarNames, varName)
		}
	}
	sort.Strings(extraVarNames)
	for _, varName := range extraVarNames {
		expected := expectedVarValues[varName]
		v, exists, err := client.GetRepoVariableInfo(ctx, owner, repo, varName)
		if err != nil {
			return nil, fmt.Errorf("checking variable %s: %w", varName, err)
		}
		// Only report drift when the variable is present — these
		// are optional, so absence is not a problem (the repo may
		// have been installed without the corresponding flag).
		// FULLSEND_GCP_REGION and FULLSEND_GCP_SERVICE_ACCOUNT are the
		// exceptions: a non-empty expected value means the effective
		// configuration declares inference.region or
		// inference.service_account, so a missing variable is drift that
		// convergence repairs and status reports.
		if !exists && (varName == forge.VarGCPRegion || varName == forge.VarGCPServiceAccount) {
			results = append(results, ComponentStatus{
				Name:     "var:" + varName,
				Present:  false,
				Expected: expected,
				Match:    false,
			})
			continue
		}
		if exists {
			results = append(results, ComponentStatus{
				Name:            "var:" + varName,
				Present:         true,
				Expected:        expected,
				Actual:          v.Value,
				ActualSensitive: v.Masked || v.FileType,
				Match:           v.Value == expected,
			})
		}
	}

	// Pipeline schedules (GitLab only — GitHub uses webhook dispatch).
	if forgeName == ForgeGitLab {
		schedules, schedErr := client.ListPipelineSchedules(ctx, owner, repo)
		if schedErr != nil {
			return nil, fmt.Errorf("checking pipeline schedules: %w", schedErr)
		}
		for _, spec := range pipelineScheduleSpecs {
			found := false
			active := false
			for _, s := range schedules {
				if s.Description == spec.Description {
					found = true
					if s.Active {
						active = true
						break
					}
				}
			}
			actual := ""
			if found {
				if active {
					actual = "active"
				} else {
					actual = "inactive"
				}
			}
			results = append(results, ComponentStatus{
				Name:     spec.ComponentName,
				Present:  found,
				Expected: "active",
				Actual:   actual,
				Match:    found && active,
			})
		}
	}

	// Required secrets (existence check only — values cannot be read back).
	probedSecrets := requiredSecretsForForge(forgeName)
	if auth != "" {
		probedSecrets = inferenceSecretsForAuth(auth)
	}
	if creds.gatewayOnly {
		probedSecrets = nil
		if creds.gatewayAPIKey {
			probedSecrets = []string{forge.SecretInferenceGatewayAPIKey}
		}
	}
	for _, secretName := range probedSecrets {
		if (inferenceAuthHas(auth, InferenceAuthOpenAIAPIKey) && secretName == forge.SecretOpenAIAPIKey) ||
			(creds.gatewayOnly && secretName == forge.SecretInferenceGatewayAPIKey) {
			// Existence alone is not readiness: jobs only get a masked,
			// protected, wildcard-scoped environment variable. Present
			// keeps meaning "exists"; Match reports usability.
			prot, err := client.GetRepoSecretProtection(ctx, owner, repo, secretName)
			if err != nil {
				return nil, fmt.Errorf("checking secret %s: %w", secretName, err)
			}
			cs := ComponentStatus{
				Name:    "secret:" + secretName,
				Present: prot.Exists,
				Match:   prot.Exists,
			}
			if !prot.Exists {
				if err := creds.inheritSecret(ctx, client, owner, repo, forgeName, auth, &cs); err != nil {
					return nil, err
				}
			}
			if defect := openAIKeyDefect(prot); defect != "" {
				cs.Expected = "masked, protected environment variable"
				cs.Actual = defect
				cs.Match = false
			}
			results = append(results, cs)
			continue
		}
		exists, err := client.RepoSecretExists(ctx, owner, repo, secretName)
		if err != nil {
			return nil, fmt.Errorf("checking secret %s: %w", secretName, err)
		}
		cs := ComponentStatus{
			Name:    "secret:" + secretName,
			Present: exists,
			Match:   exists,
		}
		if !exists {
			if err := creds.inheritSecret(ctx, client, owner, repo, forgeName, auth, &cs); err != nil {
				return nil, err
			}
		}
		results = append(results, cs)
	}
	if inferenceAuthHas(auth, InferenceAuthOpenAIWIF) {
		// Readiness is a complete identifier set on the default branch,
		// not a secret. The probed GCP pair stays optional below (unless
		// vertex-wif is also selected) so Vertex sub-agents of an OpenAI
		// parent keep working.
		ids, err := probeOpenAIWIFIdentifiers(ctx, client, owner, repo)
		if err != nil {
			return nil, err
		}
		results = append(results, ids)
		if workflowPresent {
			contract, err := probeOpenAIWIFWorkflows(ctx, client, owner, repo, fc, creds.mayInherit(forgeName, auth, forge.SecretGCPProjectID))
			if err != nil {
				return nil, err
			}
			results = append(results, contract)
		}
	} else if usesOpenAIKeyRoute(auth) && (anyComponentPresent(results) || hasComponent(results, "secret:"+forge.SecretOpenAIAPIKey)) {
		// A shared key can conflict with WIF even before the first install.
		// Check inherited identifiers and unread scopes on both forges.
		// Layered configuration overrides the key only on GitHub; the
		// residual probe ignores that source on GitLab.
		conflict, err := probeResidualOpenAIWIF(ctx, client, owner, repo, forgeName)
		if err != nil {
			return nil, err
		}
		results = append(results, conflict...)
		return results, nil
	}
	if creds.gatewayOnly || (auth != "" && (!inferenceAuthHas(auth, InferenceAuthOpenAIWIF) || inferenceAuthHas(auth, InferenceAuthVertexWIF))) {
		// The selected methods' credentials are required; a gateway-only
		// repository has none to probe.
		return results, nil
	}
	// Without a selected inference.auth (or with openai-wif and no
	// vertex-wif), Vertex is optional. Keep both GCP components visible so
	// a partial pair remains detectable and convergence can repair it when
	// values are supplied.
	var projectIndex, wifIndex = -1, -1
	for i := range results {
		switch results[i].Name {
		case "secret:" + forge.SecretGCPProjectID:
			projectIndex = i
		case "secret:" + forge.SecretGCPWIFProvider:
			wifIndex = i
		}
	}
	if projectIndex >= 0 && wifIndex >= 0 && !results[projectIndex].Present && !results[wifIndex].Present {
		results[projectIndex].Match = true
		results[wifIndex].Match = true
	}

	return results, nil
}
