package gcf

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/mintcore/mintconsts"
)

// githubForgeHost qualifies GitHub repository identities so they cannot
// collide with identities from other forges in a shared WIF pool.
const githubForgeHost = "github.com"

// vertexAIUserRole is the role granted for Agent Platform inference.
const vertexAIUserRole = "roles/aiplatform.user"

// GitHubQualifiedRepoPlan describes the provider and IAM binding that
// ProvisionQualifiedGitHubRepoWIF creates for a GitHub repository in
// forge-qualified identity mode. The condition, mapping, and principal all
// derive from the same repository, so they cannot drift apart. Building
// a plan needs no GCP calls, so dry runs can print it.
type GitHubQualifiedRepoPlan struct {
	// Repo is the owner/repo slug as given. CEL comparison is
	// case-sensitive, so it must be the canonical case.
	Repo       string
	ProviderID string
	IssuerURI  string
	// AttributeCondition checks both the GitHub OIDC issuer and the exact
	// repository.
	AttributeCondition string
	// AttributeMapping maps attribute.repository to the forge-qualified
	// identity.
	AttributeMapping map[string]string
	// Identity is the forge-qualified repository identity the mapping
	// produces for this repository ("github.com/owner/repo").
	Identity string
	// PrincipalSetSuffix is the pool-relative principal set granted
	// roles/aiplatform.user ("attribute.repository/github.com/owner/repo").
	PrincipalSetSuffix string
}

// PlanQualifiedGitHubRepoWIF validates repo and returns the forge-qualified
// provider and IAM binding that would be provisioned for it.
func PlanQualifiedGitHubRepoWIF(repo string) (*GitHubQualifiedRepoPlan, error) {
	providerID, err := repoScopedProviderID(repo)
	if err != nil {
		return nil, err
	}
	identity := githubForgeHost + "/" + repo
	return &GitHubQualifiedRepoPlan{
		Repo:               repo,
		ProviderID:         providerID,
		IssuerURI:          oidcIssuer,
		AttributeCondition: fmt.Sprintf("assertion.iss == '%s' && assertion.repository == '%s'", oidcIssuer, repo),
		AttributeMapping:   qualifiedGitHubAttributeMapping(),
		Identity:           identity,
		PrincipalSetSuffix: "attribute.repository/" + identity,
	}, nil
}

// qualifiedGitHubAttributeMapping is the GitHub Actions mapping with
// attribute.repository prefixed by the forge host.
func qualifiedGitHubAttributeMapping() map[string]string {
	m := defaultGitHubAttributeMapping()
	m["attribute.repository"] = fmt.Sprintf("'%s/' + assertion.repository", githubForgeHost)
	return m
}

// Principal returns the full principal set granted roles/aiplatform.user.
func (pl *GitHubQualifiedRepoPlan) Principal(projectNumber, pool string) string {
	return fmt.Sprintf("principalSet://iam.googleapis.com/projects/%s/locations/global/workloadIdentityPools/%s/%s",
		projectNumber, pool, pl.PrincipalSetSuffix)
}

// legacyPrincipal is the unqualified principal set the default repo-scoped
// mode grants for the same repository.
func (pl *GitHubQualifiedRepoPlan) legacyPrincipal(projectNumber, pool string) string {
	return fmt.Sprintf("principalSet://iam.googleapis.com/projects/%s/locations/global/workloadIdentityPools/%s/attribute.repository/%s",
		projectNumber, pool, pl.Repo)
}

// providerConfig returns the OIDC provider configuration for the plan.
// CreateOnly makes CreateWIFProvider's create-conflict handling re-read the
// provider and never write: a provider created concurrently is accepted only
// when it matches the plan exactly.
func (pl *GitHubQualifiedRepoPlan) providerConfig(projectNumber, pool string) OIDCProviderConfig {
	return OIDCProviderConfig{
		IssuerURI:          pl.IssuerURI,
		AttributeCondition: pl.AttributeCondition,
		AllowedAudiences:   []string{mintconsts.OIDCAudience, iamAudience(projectNumber, pool, pl.ProviderID)},
		AttributeMapping:   maps.Clone(pl.AttributeMapping),
		CreateOnly:         true,
	}
}

// QualifiedRepoWIFResult reports what ProvisionQualifiedGitHubRepoWIF did.
type QualifiedRepoWIFResult struct {
	// WIFProvider is the full provider resource path.
	WIFProvider string
	// Principal is the principal set bound to roles/aiplatform.user.
	Principal string
	// ProviderCreated is true when the provider did not exist and was
	// created in this run.
	ProviderCreated bool
	// BindingGranted is true when the IAM binding did not exist and was
	// added in this run.
	BindingGranted bool
}

// QualifiedIdentityMismatchError reports existing GCP configuration that
// differs from the forge-qualified identity plan. It is returned before any
// write, so nothing was changed, unless ChangesMade is set: the IAM policy
// then changed between the preflight and the binding write, after this run
// had already created the provider.
type QualifiedIdentityMismatchError struct {
	Mismatches  []string
	ChangesMade bool
}

func (e *QualifiedIdentityMismatchError) Error() string {
	outcome := "no changes were made"
	if e.ChangesMade {
		outcome = "the WIF provider was already created in this run, but no IAM binding was granted"
	}
	return "existing configuration does not match forge-qualified identity mode; " + outcome + ":\n  - " +
		strings.Join(e.Mismatches, "\n  - ") +
		"\nmigrating existing providers and IAM bindings is not supported; resolve the differences manually and re-run"
}

// ProvisionQualifiedGitHubRepoWIF provisions a repo-scoped GitHub provider in
// forge-qualified identity mode: the condition checks the GitHub OIDC issuer
// and the exact repository, attribute.repository maps to
// "github.com/<owner>/<repo>", and roles/aiplatform.user is granted on that
// qualified principal set.
//
// Unlike the default repo-scoped path, it never modifies existing
// configuration. It reads the provider and the project IAM policy first and
// fails before any write if either read fails, if an existing provider
// differs from the plan (including a disabled or deleted one), or if
// roles/aiplatform.user is bound to this repository in any other form (with
// an IAM condition, with a different case, or on the unqualified principal
// the default mode grants). Otherwise it creates whichever of the provider
// and binding is missing; a re-run against a matching provider and binding
// makes no writes.
//
// With Config.ExpectedIAMPolicyEtag set, it is a guarded create instead: the
// provider must not exist on the first read and creation must not report
// AlreadyExists (a matching provider is not accepted as this call's), and the
// grant is bound to the project IAM policy revision with that etag. It
// creates the provider only under the existing pool and never creates the
// pool; a missing pool fails the provider create before any grant. A
// different etag on the first read, or a conflict on the conditional write,
// stops without granting access and is never retried against a newer
// revision. If this call already created the provider, the error says so; it
// does not delete it.
func (p *Provisioner) ProvisionQualifiedGitHubRepoWIF(ctx context.Context) (*QualifiedRepoWIFResult, error) {
	if p.cfg.ProjectID == "" {
		return nil, fmt.Errorf("GCP project ID is required")
	}
	if !gcpProjectIDPattern.MatchString(p.cfg.ProjectID) {
		return nil, fmt.Errorf("invalid GCP project ID: %q", p.cfg.ProjectID)
	}
	plan, err := PlanQualifiedGitHubRepoWIF(p.cfg.Repo)
	if err != nil {
		return nil, err
	}

	projectNumber, err := p.gcpAPI.GetProjectNumber(ctx, p.cfg.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("getting project number: %w", err)
	}
	pool := p.cfg.WIFPoolName
	desired := plan.providerConfig(projectNumber, pool)
	result := &QualifiedRepoWIFResult{
		WIFProvider: fmt.Sprintf("projects/%s/locations/global/workloadIdentityPools/%s/providers/%s",
			projectNumber, pool, plan.ProviderID),
		Principal: plan.Principal(projectNumber, pool),
	}

	existing, err := p.gcpAPI.GetWIFProvider(ctx, projectNumber, pool, plan.ProviderID)
	if err != nil {
		return nil, fmt.Errorf("reading WIF provider %s (no changes were made): %w", plan.ProviderID, err)
	}
	bindings, etag, err := p.gcpAPI.GetProjectIAMRoleBindings(ctx, p.cfg.ProjectID, vertexAIUserRole)
	if err != nil {
		return nil, fmt.Errorf("reading %s bindings on project %s (no changes were made): %w", vertexAIUserRole, p.cfg.ProjectID, err)
	}

	// A guarded create needs a provider this call creates and the policy
	// revision the caller verified. Check both before any write.
	expectedEtag := p.cfg.ExpectedIAMPolicyEtag
	guarded := expectedEtag != ""
	if guarded {
		if existing != nil {
			return nil, fmt.Errorf("WIF provider %s already exists; an expected IAM policy etag requires a new provider (no changes were made): %w",
				plan.ProviderID, ErrWIFProviderExists)
		}
		if etag != expectedEtag {
			return nil, fmt.Errorf("project %s IAM policy etag is %q, expected %q (no changes were made): %w",
				p.cfg.ProjectID, etag, expectedEtag, ErrIAMPolicyChanged)
		}
		desired.RejectExisting = true
	}

	var mismatches []string
	if existing != nil {
		mismatches = append(mismatches, qualifiedProviderMismatches(plan.ProviderID, existing, desired)...)
	}
	granted, bindingMismatches := qualifiedBindingState(bindings, result.Principal, plan.legacyPrincipal(projectNumber, pool))
	mismatches = append(mismatches, bindingMismatches...)
	if len(mismatches) > 0 {
		return nil, &QualifiedIdentityMismatchError{Mismatches: mismatches}
	}

	if existing == nil {
		// A guarded create only adds the provider under the existing pool;
		// it never creates the pool, so a missing pool fails the provider
		// create before any IAM grant.
		if !guarded {
			if err := p.gcpAPI.CreateWIFPool(ctx, projectNumber, pool, "Fullsend GitHub OIDC Pool"); err != nil {
				return nil, fmt.Errorf("creating WIF pool: %w", err)
			}
		}
		if err := p.gcpAPI.CreateWIFProvider(ctx, projectNumber, pool, plan.ProviderID, desired); err != nil {
			if guarded {
				return nil, fmt.Errorf("creating WIF provider %s under existing pool %s (the pool is not created; no IAM binding was granted): %w", plan.ProviderID, pool, err)
			}
			return nil, fmt.Errorf("creating WIF provider: %w", err)
		}
		result.ProviderCreated = true
	}
	if !granted {
		// Validate the policy snapshot the write is based on, not just the
		// preflight read: another provisioner may have changed the policy
		// since. The check repeats after every etag conflict.
		legacy := plan.legacyPrincipal(projectNumber, pool)
		var writeOpts []IAMWriteOption
		if guarded {
			writeOpts = append(writeOpts, WithExpectedPolicyEtag(expectedEtag))
		}
		wrote, err := p.gcpAPI.SetProjectIAMBindingValidated(ctx, p.cfg.ProjectID, result.Principal, vertexAIUserRole,
			func(bindings []ProjectIAMRoleBinding) (bool, error) {
				granted, mismatches := qualifiedBindingState(bindings, result.Principal, legacy)
				if len(mismatches) > 0 {
					return false, &QualifiedIdentityMismatchError{Mismatches: mismatches, ChangesMade: result.ProviderCreated}
				}
				return granted, nil
			}, writeOpts...)
		if err != nil {
			var mismatch *QualifiedIdentityMismatchError
			if errors.As(err, &mismatch) {
				return nil, err
			}
			if guarded && result.ProviderCreated {
				return nil, fmt.Errorf("granting Agent Platform access for repo %s failed after this run created WIF provider %s; no IAM binding was granted and the provider was not deleted: %w",
					plan.Identity, plan.ProviderID, err)
			}
			return nil, fmt.Errorf("granting Agent Platform access for repo %s: %w", plan.Identity, err)
		}
		if wrote {
			result.BindingGranted = true
			log.Printf("granted %s to %s (propagation may take several minutes)", vertexAIUserRole, plan.Identity)
		}
	}
	return result, nil
}

// qualifiedProviderMismatches lists how an existing provider differs from
// the desired forge-qualified configuration. The condition and mapping are
// compared exactly; audiences as a set. The provider must be ACTIVE and
// must discover its signing keys from the issuer rather than pin static ones.
func qualifiedProviderMismatches(providerID string, existing *WIFProviderInfo, desired OIDCProviderConfig) []string {
	var out []string
	if existing.Disabled {
		out = append(out, fmt.Sprintf("WIF provider %s is disabled", providerID))
	}
	// An empty state is not ACTIVE: the provider's usability cannot be
	// verified, so it is rejected like any other non-ACTIVE state.
	if existing.State != WIFProviderStateActive {
		out = append(out, fmt.Sprintf("WIF provider %s state is %q, want %q", providerID, existing.State, WIFProviderStateActive))
	}
	// The provider must verify tokens with keys discovered from the issuer.
	// Static keys (oidc.jwksJson) go stale when the issuer rotates them.
	if existing.JWKSJSON != "" {
		out = append(out, fmt.Sprintf("WIF provider %s uses static OIDC signing keys (jwksJson), want keys discovered from issuer %s", providerID, desired.IssuerURI))
	}
	// An explicit discovery URI can point key discovery away from the issuer.
	// Only the default (unset, or the issuer's standard discovery document)
	// is accepted.
	if !defaultDiscoveryURI(existing.DiscoveryURI, desired.IssuerURI) {
		out = append(out, fmt.Sprintf("WIF provider %s discovery URI is %q, want the default discovery for issuer %s", providerID, existing.DiscoveryURI, desired.IssuerURI))
	}
	if existing.IssuerURI != desired.IssuerURI {
		out = append(out, fmt.Sprintf("WIF provider %s issuer is %q, want %q", providerID, existing.IssuerURI, desired.IssuerURI))
	}
	if existing.AttributeCondition != desired.AttributeCondition {
		out = append(out, fmt.Sprintf("WIF provider %s attribute condition is %q, want %q", providerID, existing.AttributeCondition, desired.AttributeCondition))
	}
	if !maps.Equal(existing.AttributeMapping, desired.AttributeMapping) {
		out = append(out, fmt.Sprintf("WIF provider %s attribute mapping is %s, want %s", providerID, FormatAttributeMapping(existing.AttributeMapping), FormatAttributeMapping(desired.AttributeMapping)))
	}
	have := slices.Clone(existing.AllowedAudiences)
	want := slices.Clone(desired.AllowedAudiences)
	slices.Sort(have)
	slices.Sort(want)
	if !slices.Equal(have, want) {
		out = append(out, fmt.Sprintf("WIF provider %s allowed audiences are %q, want %q", providerID, have, want))
	}
	return out
}

// defaultDiscoveryURI reports whether uri is the default OIDC discovery
// configuration for issuer: unset, or the issuer's standard
// /.well-known/openid-configuration document.
func defaultDiscoveryURI(uri, issuer string) bool {
	return uri == "" || uri == strings.TrimSuffix(issuer, "/")+"/.well-known/openid-configuration"
}

// qualifiedBindingState reports whether principal already holds an
// unconditional roles/aiplatform.user binding, and lists bindings that grant
// the role to this repository in another form.
func qualifiedBindingState(bindings []ProjectIAMRoleBinding, principal, legacyPrincipal string) (granted bool, mismatches []string) {
	var conditions []string
	reported := map[string]bool{}
	for _, b := range bindings {
		for _, m := range b.Members {
			switch {
			case m == principal:
				if b.Condition == "" {
					granted = true
				} else {
					conditions = append(conditions, b.Condition)
				}
			case strings.EqualFold(m, principal), strings.EqualFold(m, legacyPrincipal):
				if !reported[m] {
					reported[m] = true
					mismatches = append(mismatches, fmt.Sprintf("%s is already granted to %s, want %s", vertexAIUserRole, m, principal))
				}
			}
		}
	}
	if !granted && len(conditions) > 0 {
		mismatches = append(mismatches, fmt.Sprintf("%s binding for %s has an IAM condition (%q), want an unconditional binding", vertexAIUserRole, principal, conditions))
	}
	return granted, mismatches
}

// FormatAttributeMapping renders an attribute mapping with sorted keys, for
// mismatch reports and dry-run output.
func FormatAttributeMapping(m map[string]string) string {
	if len(m) == 0 {
		return "{}"
	}
	keys := slices.Sorted(maps.Keys(m))
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%s", k, m[k]))
	}
	return "{" + strings.Join(parts, ", ") + "}"
}
