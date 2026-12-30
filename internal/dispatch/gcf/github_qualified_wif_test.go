package gcf

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	qualifiedTestProvider  = "projects/123456789/locations/global/workloadIdentityPools/fullsend-inference/providers/gh-acme-widget"
	qualifiedTestPrincipal = "principalSet://iam.googleapis.com/projects/123456789/locations/global/workloadIdentityPools/fullsend-inference/attribute.repository/github.com/acme/widget"
	legacyTestPrincipal    = "principalSet://iam.googleapis.com/projects/123456789/locations/global/workloadIdentityPools/fullsend-inference/attribute.repository/acme/widget"
)

// gcpWriteCalls are the fake client methods that change GCP state in the
// qualified-identity path.
var gcpWriteCalls = []string{"CreateWIFPool", "CreateWIFProvider", "UpdateWIFProvider", "SetProjectIAMBinding", "SetProjectIAMBindingValidated"}

func newQualifiedTestProvisioner(fake *fakeGCFClient) *Provisioner {
	return NewProvisioner(Config{ProjectID: "my-project", Repo: "acme/widget", WIFPoolName: DefaultInferencePool}, fake)
}

// matchingQualifiedProvider returns provider info identical to what the
// qualified path would create for acme/widget.
func matchingQualifiedProvider(t *testing.T) *WIFProviderInfo {
	t.Helper()
	plan, err := PlanQualifiedGitHubRepoWIF("acme/widget")
	require.NoError(t, err)
	cfg := plan.providerConfig("123456789", DefaultInferencePool)
	return &WIFProviderInfo{
		AttributeCondition: cfg.AttributeCondition,
		// Audiences are compared as a set.
		AllowedAudiences: []string{cfg.AllowedAudiences[1], cfg.AllowedAudiences[0]},
		IssuerURI:        cfg.IssuerURI,
		AttributeMapping: qualifiedGitHubAttributeMapping(),
		State:            WIFProviderStateActive,
	}
}

func assertNoWrites(t *testing.T, calls []string) {
	t.Helper()
	for _, c := range calls {
		assert.False(t, slices.Contains(gcpWriteCalls, c), "unexpected GCP write %s in %v", c, calls)
	}
}

func TestPlanQualifiedGitHubRepoWIF(t *testing.T) {
	plan, err := PlanQualifiedGitHubRepoWIF("acme/widget")
	require.NoError(t, err)

	assert.Equal(t, "gh-acme-widget", plan.ProviderID)
	assert.Equal(t, "https://token.actions.githubusercontent.com", plan.IssuerURI)
	assert.Equal(t, "assertion.iss == 'https://token.actions.githubusercontent.com' && assertion.repository == 'acme/widget'", plan.AttributeCondition)
	assert.Equal(t, "'github.com/' + assertion.repository", plan.AttributeMapping["attribute.repository"])
	assert.Equal(t, "assertion.sub", plan.AttributeMapping["google.subject"])
	assert.Equal(t, "github.com/acme/widget", plan.Identity)
	assert.Equal(t, "attribute.repository/github.com/acme/widget", plan.PrincipalSetSuffix)
	assert.Equal(t, qualifiedTestPrincipal, plan.Principal("123456789", DefaultInferencePool))

	// The default mapping is not mutated by building the qualified one.
	assert.Equal(t, "assertion.repository", defaultGitHubAttributeMapping()["attribute.repository"])

	for _, bad := range []string{"", "acme", "acme/", "ac'me/widget", "acme/wid'get", "acme/..", "acme/widget.git"} {
		_, err := PlanQualifiedGitHubRepoWIF(bad)
		assert.Error(t, err, "repo %q", bad)
	}
}

func TestProvisionQualifiedGitHubRepoWIF_CreatesProviderAndBinding(t *testing.T) {
	fake := newFakeGCFClient()
	res, err := newQualifiedTestProvisioner(fake).ProvisionQualifiedGitHubRepoWIF(context.Background())
	require.NoError(t, err)

	assert.Equal(t, &QualifiedRepoWIFResult{
		WIFProvider:     qualifiedTestProvider,
		Principal:       qualifiedTestPrincipal,
		ProviderCreated: true,
		BindingGranted:  true,
	}, res)
	assert.Equal(t, []string{"GetProjectNumber", "GetWIFProvider", "GetProjectIAMRoleBindings", "CreateWIFPool", "CreateWIFProvider", "SetProjectIAMBindingValidated"}, fake.calls)

	assert.Equal(t, "gh-acme-widget", fake.lastWIFProviderID)
	cfg := fake.lastWIFProviderConfig
	assert.Equal(t, oidcIssuer, cfg.IssuerURI)
	assert.Equal(t, "assertion.iss == 'https://token.actions.githubusercontent.com' && assertion.repository == 'acme/widget'", cfg.AttributeCondition)
	assert.True(t, cfg.CreateOnly)
	assert.Empty(t, cfg.RequiredConditionClause)
	assert.Equal(t, qualifiedGitHubAttributeMapping(), cfg.AttributeMapping)
	assert.ElementsMatch(t, []string{"fullsend-mint", "https://iam.googleapis.com/" + qualifiedTestProvider}, cfg.AllowedAudiences)

	require.Len(t, fake.projectIAMBindings, 1)
	assert.Equal(t, projectIAMBinding{ProjectID: "my-project", Member: qualifiedTestPrincipal, Role: "roles/aiplatform.user"}, fake.projectIAMBindings[0])
}

func newGuardedQualifiedTestProvisioner(fake *fakeGCFClient, etag string) *Provisioner {
	return NewProvisioner(Config{ProjectID: "my-project", Repo: "acme/widget", WIFPoolName: DefaultInferencePool, ExpectedIAMPolicyEtag: etag}, fake)
}

func TestProvisionQualifiedGitHubRepoWIF_GuardedCreate(t *testing.T) {
	t.Run("matching etag creates the provider and binds the grant to it", func(t *testing.T) {
		fake := newFakeGCFClient()
		fake.projectIAMEtag = "E1"
		res, err := newGuardedQualifiedTestProvisioner(fake, "E1").ProvisionQualifiedGitHubRepoWIF(context.Background())
		require.NoError(t, err)
		assert.True(t, res.ProviderCreated)
		assert.True(t, res.BindingGranted)
		assert.Equal(t, []string{"GetProjectNumber", "GetWIFProvider", "GetProjectIAMRoleBindings", "CreateWIFProvider", "SetProjectIAMBindingValidated"}, fake.calls)
		assert.NotContains(t, fake.calls, "CreateWIFPool")
		assert.True(t, fake.lastWIFProviderConfig.RejectExisting)
		require.Len(t, fake.projectIAMBindings, 1)
		assert.Equal(t, qualifiedTestPrincipal, fake.projectIAMBindings[0].Member)
	})

	t.Run("missing parent pool fails without creating the pool or granting IAM", func(t *testing.T) {
		fake := newFakeGCFClient()
		fake.projectIAMEtag = "E1"
		fake.errs = map[string]error{"CreateWIFProvider": errors.New("unexpected status 404 creating WIF provider: pool not found")}
		res, err := newGuardedQualifiedTestProvisioner(fake, "E1").ProvisionQualifiedGitHubRepoWIF(context.Background())
		require.Error(t, err)
		assert.Nil(t, res)
		assert.Contains(t, err.Error(), "pool not found")
		assert.Contains(t, err.Error(), "the pool is not created")
		assert.Equal(t, []string{"GetProjectNumber", "GetWIFProvider", "GetProjectIAMRoleBindings", "CreateWIFProvider"}, fake.calls)
		assert.NotContains(t, fake.calls, "CreateWIFPool")
		assert.NotContains(t, fake.calls, "SetProjectIAMBindingValidated")
		assert.Empty(t, fake.projectIAMBindings)
	})

	t.Run("unguarded create does not reject an existing provider", func(t *testing.T) {
		fake := newFakeGCFClient()
		_, err := newQualifiedTestProvisioner(fake).ProvisionQualifiedGitHubRepoWIF(context.Background())
		require.NoError(t, err)
		assert.False(t, fake.lastWIFProviderConfig.RejectExisting)
	})

	t.Run("stale etag on the first read stops before any write", func(t *testing.T) {
		fake := newFakeGCFClient()
		fake.projectIAMEtag = "E2"
		_, err := newGuardedQualifiedTestProvisioner(fake, "E1").ProvisionQualifiedGitHubRepoWIF(context.Background())
		require.ErrorIs(t, err, ErrIAMPolicyChanged)
		assert.Contains(t, err.Error(), "no changes were made")
		assert.Equal(t, []string{"GetProjectNumber", "GetWIFProvider", "GetProjectIAMRoleBindings"}, fake.calls)
		assertNoWrites(t, fake.calls)
	})

	t.Run("policy changed before the write grants nothing and reports the created provider", func(t *testing.T) {
		fake := newFakeGCFClient()
		fake.projectIAMEtag = "E1"
		fake.iamWriteEtag = "E2"
		res, err := newGuardedQualifiedTestProvisioner(fake, "E1").ProvisionQualifiedGitHubRepoWIF(context.Background())
		require.ErrorIs(t, err, ErrIAMPolicyChanged)
		assert.Nil(t, res)
		assert.Contains(t, err.Error(), "created WIF provider gh-acme-widget")
		assert.Contains(t, err.Error(), "not deleted")
		assert.Empty(t, fake.projectIAMBindings)
		assert.Equal(t, 1, countCalls(fake.calls, "SetProjectIAMBindingValidated"), "must not retry against a newer revision")
		assert.NotContains(t, fake.calls, "DeleteWIFProvider")
	})

	t.Run("conditional write conflict is not retried", func(t *testing.T) {
		fake := newFakeGCFClient()
		fake.projectIAMEtag = "E1"
		fake.errs = map[string]error{"SetProjectIAMBindingValidated": fmt.Errorf("conflict: %w", ErrIAMPolicyChanged)}
		_, err := newGuardedQualifiedTestProvisioner(fake, "E1").ProvisionQualifiedGitHubRepoWIF(context.Background())
		require.ErrorIs(t, err, ErrIAMPolicyChanged)
		assert.Contains(t, err.Error(), "created WIF provider")
		assert.Equal(t, 1, countCalls(fake.calls, "SetProjectIAMBindingValidated"))
	})

	t.Run("existing matching provider on the first read stops before any write", func(t *testing.T) {
		fake := newFakeGCFClient()
		fake.projectIAMEtag = "E1"
		fake.wifProvider = matchingQualifiedProvider(t)
		_, err := newGuardedQualifiedTestProvisioner(fake, "E1").ProvisionQualifiedGitHubRepoWIF(context.Background())
		require.ErrorIs(t, err, ErrWIFProviderExists)
		assert.Equal(t, []string{"GetProjectNumber", "GetWIFProvider", "GetProjectIAMRoleBindings"}, fake.calls)
		assertNoWrites(t, fake.calls)
	})

	t.Run("create conflict stops before granting IAM", func(t *testing.T) {
		fake := newFakeGCFClient()
		fake.projectIAMEtag = "E1"
		fake.errs = map[string]error{"CreateWIFProvider": fmt.Errorf("WIF provider gh-acme-widget: %w", ErrWIFProviderExists)}
		_, err := newGuardedQualifiedTestProvisioner(fake, "E1").ProvisionQualifiedGitHubRepoWIF(context.Background())
		require.ErrorIs(t, err, ErrWIFProviderExists)
		assert.NotContains(t, fake.calls, "SetProjectIAMBindingValidated")
		assert.Empty(t, fake.projectIAMBindings)
	})
}

func countCalls(calls []string, name string) int {
	n := 0
	for _, c := range calls {
		if c == name {
			n++
		}
	}
	return n
}

func TestProvisionQualifiedGitHubRepoWIF_MatchingProviderAndBindingMakesNoWrites(t *testing.T) {
	fake := newFakeGCFClient()
	fake.wifProvider = matchingQualifiedProvider(t)
	fake.projectIAMRoleBindings = []ProjectIAMRoleBinding{
		{Members: []string{"user:someone@example.com", qualifiedTestPrincipal}},
		// An extra conditional grant alongside the unconditional one is fine.
		{Members: []string{qualifiedTestPrincipal}, Condition: "request.time < timestamp('2030-01-01T00:00:00Z')"},
	}

	res, err := newQualifiedTestProvisioner(fake).ProvisionQualifiedGitHubRepoWIF(context.Background())
	require.NoError(t, err)
	assert.False(t, res.ProviderCreated)
	assert.False(t, res.BindingGranted)
	assert.Equal(t, qualifiedTestProvider, res.WIFProvider)
	assert.Equal(t, []string{"GetProjectNumber", "GetWIFProvider", "GetProjectIAMRoleBindings"}, fake.calls)
}

func TestProvisionQualifiedGitHubRepoWIF_GrantsMissingBindingOnly(t *testing.T) {
	fake := newFakeGCFClient()
	fake.wifProvider = matchingQualifiedProvider(t)

	res, err := newQualifiedTestProvisioner(fake).ProvisionQualifiedGitHubRepoWIF(context.Background())
	require.NoError(t, err)
	assert.False(t, res.ProviderCreated)
	assert.True(t, res.BindingGranted)
	assert.Equal(t, []string{"GetProjectNumber", "GetWIFProvider", "GetProjectIAMRoleBindings", "SetProjectIAMBindingValidated"}, fake.calls)
}

func TestProvisionQualifiedGitHubRepoWIF_CreatesMissingProviderOnly(t *testing.T) {
	fake := newFakeGCFClient()
	fake.projectIAMRoleBindings = []ProjectIAMRoleBinding{{Members: []string{qualifiedTestPrincipal}}}

	res, err := newQualifiedTestProvisioner(fake).ProvisionQualifiedGitHubRepoWIF(context.Background())
	require.NoError(t, err)
	assert.True(t, res.ProviderCreated)
	assert.False(t, res.BindingGranted)
	assert.Equal(t, []string{"GetProjectNumber", "GetWIFProvider", "GetProjectIAMRoleBindings", "CreateWIFPool", "CreateWIFProvider"}, fake.calls)
}

func TestProvisionQualifiedGitHubRepoWIF_ProviderMismatchMakesNoWrites(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*WIFProviderInfo)
		wantMsg string
	}{
		{
			name: "default-mode provider",
			mutate: func(p *WIFProviderInfo) {
				p.AttributeCondition = "assertion.repository == 'acme/widget'"
				p.AttributeMapping = defaultGitHubAttributeMapping()
			},
			wantMsg: "attribute condition is \"assertion.repository == 'acme/widget'\"",
		},
		{
			name:    "condition matches but mapping is unqualified",
			mutate:  func(p *WIFProviderInfo) { p.AttributeMapping = defaultGitHubAttributeMapping() },
			wantMsg: "attribute mapping is {attribute.actor=assertion.actor",
		},
		{
			name:    "missing mapping",
			mutate:  func(p *WIFProviderInfo) { p.AttributeMapping = nil },
			wantMsg: "attribute mapping is {}",
		},
		{
			name:    "different issuer",
			mutate:  func(p *WIFProviderInfo) { p.IssuerURI = "https://example.com" },
			wantMsg: "issuer is \"https://example.com\"",
		},
		{
			name:    "different audiences",
			mutate:  func(p *WIFProviderInfo) { p.AllowedAudiences = []string{"fullsend-mint"} },
			wantMsg: "allowed audiences are",
		},
		{
			name:    "disabled",
			mutate:  func(p *WIFProviderInfo) { p.Disabled = true },
			wantMsg: "is disabled",
		},
		{
			name:    "soft-deleted",
			mutate:  func(p *WIFProviderInfo) { p.State = "DELETED" },
			wantMsg: `state is "DELETED"`,
		},
		{
			name:    "state not reported",
			mutate:  func(p *WIFProviderInfo) { p.State = "" },
			wantMsg: `state is ""`,
		},
		{
			name:    "static signing keys",
			mutate:  func(p *WIFProviderInfo) { p.JWKSJSON = `{"keys":[]}` },
			wantMsg: "static OIDC signing keys",
		},
		{
			name:    "discovery URI override",
			mutate:  func(p *WIFProviderInfo) { p.DiscoveryURI = "https://evil.example.com/.well-known/openid-configuration" },
			wantMsg: "discovery URI",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeGCFClient()
			fake.wifProvider = matchingQualifiedProvider(t)
			tc.mutate(fake.wifProvider)

			_, err := newQualifiedTestProvisioner(fake).ProvisionQualifiedGitHubRepoWIF(context.Background())
			require.Error(t, err)
			var mismatch *QualifiedIdentityMismatchError
			require.ErrorAs(t, err, &mismatch)
			assert.Contains(t, err.Error(), tc.wantMsg)
			assert.Contains(t, err.Error(), "no changes were made")
			assertNoWrites(t, fake.calls)
		})
	}
}

func TestProvisionQualifiedGitHubRepoWIF_BindingMismatchMakesNoWrites(t *testing.T) {
	tests := []struct {
		name     string
		bindings []ProjectIAMRoleBinding
		wantMsg  string
	}{
		{
			name:     "unqualified default-mode binding",
			bindings: []ProjectIAMRoleBinding{{Members: []string{legacyTestPrincipal}}},
			wantMsg:  "already granted to " + legacyTestPrincipal,
		},
		{
			name: "unqualified binding with different case",
			bindings: []ProjectIAMRoleBinding{{Members: []string{
				"principalSet://iam.googleapis.com/projects/123456789/locations/global/workloadIdentityPools/fullsend-inference/attribute.repository/Acme/Widget",
			}}},
			wantMsg: "attribute.repository/Acme/Widget",
		},
		{
			name: "qualified binding with different case",
			bindings: []ProjectIAMRoleBinding{{Members: []string{
				"principalSet://iam.googleapis.com/projects/123456789/locations/global/workloadIdentityPools/fullsend-inference/attribute.repository/github.com/Acme/widget",
			}}},
			wantMsg: "attribute.repository/github.com/Acme/widget",
		},
		{
			name:     "conditional binding only",
			bindings: []ProjectIAMRoleBinding{{Members: []string{qualifiedTestPrincipal}, Condition: "request.time < timestamp('2030-01-01T00:00:00Z')"}},
			wantMsg:  "has an IAM condition",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeGCFClient()
			fake.projectIAMRoleBindings = tc.bindings

			_, err := newQualifiedTestProvisioner(fake).ProvisionQualifiedGitHubRepoWIF(context.Background())
			require.Error(t, err)
			var mismatch *QualifiedIdentityMismatchError
			require.ErrorAs(t, err, &mismatch)
			assert.Contains(t, err.Error(), tc.wantMsg)
			assertNoWrites(t, fake.calls)
		})
	}
}

// A conflicting binding that appears after the preflight read must stop the
// write: the check runs against the policy snapshot the write is based on.
func TestProvisionQualifiedGitHubRepoWIF_BindingChangedAfterPreflightIsNotGranted(t *testing.T) {
	legacyAtWrite := []ProjectIAMRoleBinding{{Members: []string{legacyTestPrincipal}}}

	t.Run("existing provider", func(t *testing.T) {
		fake := newFakeGCFClient()
		fake.wifProvider = matchingQualifiedProvider(t)
		fake.iamWriteBindings = legacyAtWrite

		_, err := newQualifiedTestProvisioner(fake).ProvisionQualifiedGitHubRepoWIF(context.Background())
		var mismatch *QualifiedIdentityMismatchError
		require.ErrorAs(t, err, &mismatch)
		assert.Contains(t, err.Error(), "already granted to "+legacyTestPrincipal)
		assert.Contains(t, err.Error(), "no changes were made")
		// The validated write was attempted but aborted before changing the policy.
		assert.Empty(t, fake.projectIAMBindings)
		assertNoWrites(t, slices.DeleteFunc(slices.Clone(fake.calls), func(c string) bool { return c == "SetProjectIAMBindingValidated" }))
	})

	t.Run("provider created in this run", func(t *testing.T) {
		fake := newFakeGCFClient()
		fake.iamWriteBindings = legacyAtWrite

		_, err := newQualifiedTestProvisioner(fake).ProvisionQualifiedGitHubRepoWIF(context.Background())
		var mismatch *QualifiedIdentityMismatchError
		require.ErrorAs(t, err, &mismatch)
		assert.True(t, mismatch.ChangesMade)
		assert.Contains(t, err.Error(), "WIF provider was already created in this run")
		assert.NotContains(t, err.Error(), "no changes were made")
		assert.Empty(t, fake.projectIAMBindings)
	})

	t.Run("granted concurrently is not reported as granted by this run", func(t *testing.T) {
		fake := newFakeGCFClient()
		fake.wifProvider = matchingQualifiedProvider(t)
		fake.iamWriteBindings = []ProjectIAMRoleBinding{{Members: []string{qualifiedTestPrincipal}}}

		res, err := newQualifiedTestProvisioner(fake).ProvisionQualifiedGitHubRepoWIF(context.Background())
		require.NoError(t, err)
		assert.False(t, res.BindingGranted)
		assert.Empty(t, fake.projectIAMBindings)
	})
}

func TestProvisionQualifiedGitHubRepoWIF_ReportsProviderAndBindingMismatchesTogether(t *testing.T) {
	fake := newFakeGCFClient()
	fake.wifProvider = matchingQualifiedProvider(t)
	fake.wifProvider.AttributeMapping = defaultGitHubAttributeMapping()
	fake.projectIAMRoleBindings = []ProjectIAMRoleBinding{{Members: []string{legacyTestPrincipal, legacyTestPrincipal}}}

	_, err := newQualifiedTestProvisioner(fake).ProvisionQualifiedGitHubRepoWIF(context.Background())
	var mismatch *QualifiedIdentityMismatchError
	require.ErrorAs(t, err, &mismatch)
	assert.Len(t, mismatch.Mismatches, 2)
	assertNoWrites(t, fake.calls)
}

func TestProvisionQualifiedGitHubRepoWIF_InconclusiveReadMakesNoWrites(t *testing.T) {
	for _, method := range []string{"GetWIFProvider", "GetProjectIAMRoleBindings"} {
		t.Run(method, func(t *testing.T) {
			fake := newFakeGCFClient()
			fake.errs[method] = errors.New("permission denied")

			_, err := newQualifiedTestProvisioner(fake).ProvisionQualifiedGitHubRepoWIF(context.Background())
			require.Error(t, err)
			assert.Contains(t, err.Error(), "no changes were made")
			assert.Contains(t, err.Error(), "permission denied")
			assertNoWrites(t, fake.calls)
		})
	}
}

func TestProvisionQualifiedGitHubRepoWIF_Errors(t *testing.T) {
	t.Run("validation", func(t *testing.T) {
		for _, cfg := range []Config{
			{Repo: "acme/widget"},
			{ProjectID: "BAD", Repo: "acme/widget"},
			{ProjectID: "my-project"},
		} {
			fake := newFakeGCFClient()
			_, err := NewProvisioner(cfg, fake).ProvisionQualifiedGitHubRepoWIF(context.Background())
			assert.Error(t, err)
			assert.Empty(t, fake.calls)
		}
	})

	for _, method := range []string{"GetProjectNumber", "CreateWIFPool", "CreateWIFProvider", "SetProjectIAMBindingValidated"} {
		t.Run(method, func(t *testing.T) {
			fake := newFakeGCFClient()
			fake.errs[method] = errors.New("boom")
			_, err := newQualifiedTestProvisioner(fake).ProvisionQualifiedGitHubRepoWIF(context.Background())
			require.Error(t, err)
			assert.Contains(t, err.Error(), "boom")
		})
	}
}

// The default repo-scoped path must not change: unqualified condition and
// mapping, unqualified principal, and no IAM policy read.
func TestProvisionWIF_RepoScopedDefaultUnchanged(t *testing.T) {
	fake := newFakeGCFClient()
	p := NewProvisioner(Config{
		ProjectID:   "my-project",
		GitHubOrgs:  []string{"acme"},
		Repo:        "acme/widget",
		WIFPoolName: DefaultInferencePool,
	}, fake)

	_, err := p.ProvisionWIF(context.Background())
	require.NoError(t, err)
	assert.NotContains(t, fake.calls, "GetProjectIAMRoleBindings")
	assert.Equal(t, "assertion.repository == 'acme/widget'", fake.lastWIFProviderConfig.AttributeCondition)
	assert.Nil(t, fake.lastWIFProviderConfig.AttributeMapping)
	require.Len(t, fake.projectIAMBindings, 1)
	assert.Equal(t, legacyTestPrincipal, fake.projectIAMBindings[0].Member)
}

func TestFormatAttributeMapping(t *testing.T) {
	assert.Equal(t, "{}", FormatAttributeMapping(nil))
	assert.Equal(t, "{a=1, b=2}", FormatAttributeMapping(map[string]string{"b": "2", "a": "1"}))
}
