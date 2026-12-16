package repos

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// promotionRule is a protected promotion branch nobody may push to and only
// Maintainers may merge into, which does not admit a Developer.
func promotionRule() *forge.ProtectedBranchRule {
	return &forge.ProtectedBranchRule{
		PushAccessLevels:  []forge.ProtectedBranchAccess{{AccessLevel: 0}},
		MergeAccessLevels: []forge.ProtectedBranchAccess{{AccessLevel: forge.GitLabAccessLevelMaintainer}},
	}
}

func TestProtectedRuleMayAdmit(t *testing.T) {
	const uid = int64(77)
	dev := forge.GitLabAccessLevelDeveloper
	cases := map[string]struct {
		rule forge.ProtectedBranchRule
		want string // substring of the reason; "" means provably not admitted
	}{
		"push no one, merge maintainers": {rule: *promotionRule()},
		"push and merge no one": {rule: forge.ProtectedBranchRule{
			PushAccessLevels:  []forge.ProtectedBranchAccess{{AccessLevel: 0}},
			MergeAccessLevels: []forge.ProtectedBranchAccess{{AccessLevel: 0}},
		}},
		"grant for another user": {rule: forge.ProtectedBranchRule{
			PushAccessLevels:  []forge.ProtectedBranchAccess{{AccessLevel: 0}},
			MergeAccessLevels: []forge.ProtectedBranchAccess{{AccessLevel: forge.GitLabAccessLevelMaintainer, UserID: 12}},
		}},
		"merge admits developers": {
			rule: forge.ProtectedBranchRule{MergeAccessLevels: []forge.ProtectedBranchAccess{{AccessLevel: dev}}},
			want: "role level 30",
		},
		"push admits developers": {
			rule: forge.ProtectedBranchRule{
				PushAccessLevels:  []forge.ProtectedBranchAccess{{AccessLevel: dev}},
				MergeAccessLevels: []forge.ProtectedBranchAccess{{AccessLevel: forge.GitLabAccessLevelMaintainer}},
			},
			want: "role level 30",
		},
		"user grant for the owner": {
			rule: forge.ProtectedBranchRule{MergeAccessLevels: []forge.ProtectedBranchAccess{{AccessLevel: forge.GitLabAccessLevelMaintainer, UserID: int(uid)}}},
			want: "directly",
		},
		"group grant": {
			rule: forge.ProtectedBranchRule{MergeAccessLevels: []forge.ProtectedBranchAccess{{AccessLevel: forge.GitLabAccessLevelMaintainer, GroupID: 9}}},
			want: "group grant",
		},
		"custom role grant": {
			rule: forge.ProtectedBranchRule{MergeAccessLevels: []forge.ProtectedBranchAccess{{MemberRoleID: 3}}},
			want: "custom-role grant",
		},
		"deploy key grant": {
			rule: forge.ProtectedBranchRule{
				PushAccessLevels:  []forge.ProtectedBranchAccess{{AccessLevel: forge.GitLabAccessLevelMaintainer, DeployKeyID: 5}},
				MergeAccessLevels: []forge.ProtectedBranchAccess{{AccessLevel: 0}},
			},
			want: "deploy-key grant",
		},
		"unknown access level": {
			rule: forge.ProtectedBranchRule{MergeAccessLevels: []forge.ProtectedBranchAccess{{AccessLevel: -1}}},
			want: "unknown access level",
		},
		"no readable access": {
			rule: forge.ProtectedBranchRule{},
			want: "could not be read",
		},
		// Hidden grants: the principal is withheld, so the level (often 0)
		// says nothing about who the grant admits.
		"hidden principal at level 0": {
			rule: forge.ProtectedBranchRule{
				PushAccessLevels:  []forge.ProtectedBranchAccess{{AccessLevel: 0, UnresolvedPrincipal: true}},
				MergeAccessLevels: []forge.ProtectedBranchAccess{{AccessLevel: forge.GitLabAccessLevelMaintainer}},
			},
			want: "did not identify",
		},
		"hidden principal at maintainer level in merge": {
			rule: forge.ProtectedBranchRule{
				PushAccessLevels:  []forge.ProtectedBranchAccess{{AccessLevel: 0}},
				MergeAccessLevels: []forge.ProtectedBranchAccess{{AccessLevel: forge.GitLabAccessLevelMaintainer, UnresolvedPrincipal: true}},
			},
			want: "did not identify",
		},
		// Half-read rules: an omitted or null list is not an empty one.
		"push list missing": {
			rule: forge.ProtectedBranchRule{
				PushAccessLevelsMissing: true,
				MergeAccessLevels:       []forge.ProtectedBranchAccess{{AccessLevel: forge.GitLabAccessLevelMaintainer}},
			},
			want: "only partly read",
		},
		"merge list missing": {
			rule: forge.ProtectedBranchRule{
				PushAccessLevels:         []forge.ProtectedBranchAccess{{AccessLevel: 0}},
				MergeAccessLevelsMissing: true,
			},
			want: "only partly read",
		},
		"explicitly empty push list stays readable": {
			rule: forge.ProtectedBranchRule{
				PushAccessLevels:  []forge.ProtectedBranchAccess{},
				MergeAccessLevels: []forge.ProtectedBranchAccess{{AccessLevel: forge.GitLabAccessLevelMaintainer}},
			},
		},
		"explicitly empty merge list stays readable": {
			rule: forge.ProtectedBranchRule{
				PushAccessLevels:  []forge.ProtectedBranchAccess{{AccessLevel: 0}},
				MergeAccessLevels: []forge.ProtectedBranchAccess{},
			},
		},
		// Only documented role levels can be compared with the owner's level.
		"unrecognized level above developer": {
			rule: forge.ProtectedBranchRule{
				PushAccessLevels:  []forge.ProtectedBranchAccess{{AccessLevel: 0}},
				MergeAccessLevels: []forge.ProtectedBranchAccess{{AccessLevel: 45}},
			},
			want: "unknown access level 45",
		},
		"unrecognized level between documented ones": {
			rule: forge.ProtectedBranchRule{
				PushAccessLevels:  []forge.ProtectedBranchAccess{{AccessLevel: 35}},
				MergeAccessLevels: []forge.ProtectedBranchAccess{{AccessLevel: forge.GitLabAccessLevelMaintainer}},
			},
			want: "unknown access level 35",
		},
		"documented owner and admin levels do not admit a developer": {
			rule: forge.ProtectedBranchRule{
				PushAccessLevels:  []forge.ProtectedBranchAccess{{AccessLevel: forge.GitLabAccessLevelOwner}},
				MergeAccessLevels: []forge.ProtectedBranchAccess{{AccessLevel: 60}},
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := protectedRuleMayAdmit(tc.rule, uid, dev)
			if tc.want == "" {
				assert.Empty(t, got)
			} else {
				assert.Contains(t, got, tc.want)
			}
		})
	}
}

func TestOtherProtectedBranchAdmissions(t *testing.T) {
	admitting := forge.ProtectedBranchRule{Name: "release/*", MergeAccessLevels: []forge.ProtectedBranchAccess{{AccessLevel: forge.GitLabAccessLevelDeveloper}}}
	safe := *promotionRule()
	safe.Name = "prod"
	// The default branch rule admitting the owner is expected, not a problem.
	def := forge.ProtectedBranchRule{Name: "main", MergeAccessLevels: []forge.ProtectedBranchAccess{{AccessLevel: forge.GitLabAccessLevelDeveloper}}}

	got := otherProtectedBranchAdmissions([]forge.ProtectedBranchRule{def, safe, admitting}, "main", 7, forge.GitLabAccessLevelDeveloper)
	require.Len(t, got, 1)
	assert.Contains(t, got[0], `protected branch "release/*"`)

	assert.Empty(t, otherProtectedBranchAdmissions([]forge.ProtectedBranchRule{def, safe}, "main", 7, forge.GitLabAccessLevelDeveloper))
}

// A project with protected promotion branches that do not admit the trigger
// owner gets the fast path, and opening one of them to Developers later
// revokes the managed trigger and webhook.
func TestEnsureGitLabWebhookFastPath_NonAdmittingOtherProtectedBranches(t *testing.T) {
	prefix := webhookTestOwner + "/" + webhookTestRepo + "/"
	c := newWebhookFake()
	c.ProtectedBranchRules[prefix+"preprod"] = promotionRule()
	c.ProtectedBranchRules[prefix+"prod"] = &forge.ProtectedBranchRule{
		PushAccessLevels:  []forge.ProtectedBranchAccess{{AccessLevel: 0}},
		MergeAccessLevels: []forge.ProtectedBranchAccess{{AccessLevel: 0}},
	}

	res := ensureWebhook(t, c, false, false)
	assert.NotEqual(t, "deferred", res.Action, "details: %v", res.Details)
	require.Len(t, c.triggers(), 1)
	require.Len(t, c.hooks(), 1)

	needs, err := GitLabWebhookNeedsProvisioning(context.Background(), c, webhookTestBase, webhookTestOwner, webhookTestRepo)
	require.NoError(t, err)
	assert.False(t, needs)

	// A later converge sees the promotion branch opened to Developers.
	c.ProtectedBranchRules[prefix+"preprod"].MergeAccessLevels = []forge.ProtectedBranchAccess{{AccessLevel: forge.GitLabAccessLevelDeveloper}}
	needs, err = GitLabWebhookNeedsProvisioning(context.Background(), c, webhookTestBase, webhookTestOwner, webhookTestRepo)
	require.NoError(t, err)
	assert.True(t, needs)

	res = ensureWebhook(t, c, false, false)
	joined := ""
	for _, d := range res.Details {
		joined += d + "\n"
	}
	assert.Contains(t, joined, `protected branch "preprod"`)
	assert.Empty(t, c.triggers(), "managed trigger token is revoked")
	assert.Empty(t, c.hooks(), "owned webhook is deleted")
	assert.Len(t, c.CreatedTriggerTokens, 1, "nothing new is minted")
}

// A fresh install on a project whose other protected branch admits the
// trigger owner revokes the token it minted before storing it or wiring a
// webhook to it.
func TestEnsureGitLabWebhookFastPath_OtherProtectedBranchAdmittingOwnerDefers(t *testing.T) {
	prefix := webhookTestOwner + "/" + webhookTestRepo + "/"
	cases := map[string]*forge.ProtectedBranchRule{
		"admits developers": {MergeAccessLevels: []forge.ProtectedBranchAccess{{AccessLevel: forge.GitLabAccessLevelDeveloper}}},
		"group grant": {
			PushAccessLevels:  []forge.ProtectedBranchAccess{{AccessLevel: 0}},
			MergeAccessLevels: []forge.ProtectedBranchAccess{{AccessLevel: forge.GitLabAccessLevelMaintainer}, {GroupID: 9, AccessLevel: forge.GitLabAccessLevelDeveloper}},
		},
	}
	for name, rule := range cases {
		t.Run(name, func(t *testing.T) {
			c := newWebhookFake()
			c.ProtectedBranchRules[prefix+"release"] = rule

			res := ensureWebhook(t, c, false, false)
			assert.Equal(t, "deferred", res.Action)
			require.NotEmpty(t, res.Details)
			assert.Contains(t, res.Details[0], `protected branch "release"`)
			assert.Empty(t, c.triggers(), "the minted token is revoked")
			assert.Empty(t, c.hooks())
			assert.Empty(t, c.variable(forge.SecretTriggerToken))
		})
	}
}

func TestEnsureGitLabWebhookFastPath_OtherProtectedBranchesUnreadableFailsClosed(t *testing.T) {
	c := newWebhookFake()
	ensureWebhook(t, c, false, false)
	require.Len(t, c.triggers(), 1)

	c.Errors = map[string]error{"ListProtectedBranches": errors.New("boom")}
	_, err := EnsureGitLabWebhookFastPath(context.Background(), c, webhookTestBase, webhookTestOwner, webhookTestRepo, false, false)
	require.Error(t, err)
	assert.Empty(t, c.triggers())
}

// The Poller handoff evaluates the replacement account against the other
// protected branches before raising it, and proceeds when none admits it.
func TestHandoffPollerGeneration_OtherProtectedBranches(t *testing.T) {
	key := handoffOwner + "/" + handoffRepo + "/release"
	t.Run("non-admitting rule", func(t *testing.T) {
		f := newHandoffFake()
		f.c.ProtectedBranchRules[key] = promotionRule()

		res, err := f.run(t)
		require.NoError(t, err)
		require.NotNil(t, res.Trigger, "defer reason: %s", res.DeferReason)
	})
	t.Run("user grant for the replacement account", func(t *testing.T) {
		f := newHandoffFake()
		f.c.ProtectedBranchRules[key] = &forge.ProtectedBranchRule{
			PushAccessLevels:  []forge.ProtectedBranchAccess{{AccessLevel: 0}},
			MergeAccessLevels: []forge.ProtectedBranchAccess{{AccessLevel: forge.GitLabAccessLevelMaintainer, UserID: int(handoffNewUID)}},
		}

		res, err := f.run(t)
		require.NoError(t, err)
		assert.Nil(t, res.Trigger)
		assert.Contains(t, res.DeferReason, `protected branch "release"`)
		assert.Contains(t, res.DeferReason, "directly")
		assert.NotContains(t, f.events, "elevate")
		assert.Zero(t, f.triggerCreates)
		assert.Equal(t, PollerPhaseAccountRecorded, f.state(t).Pending.Phase)
	})
	t.Run("unreadable rules", func(t *testing.T) {
		f := newHandoffFake()
		f.c.Errors = map[string]error{"ListProtectedBranches": errors.New("500")}

		res, err := f.run(t)
		require.Error(t, err)
		assert.Nil(t, res.Trigger)
		assert.Zero(t, f.triggerCreates)
	})
}

// The trigger account keeps its published credential while other protected
// branches do not admit it, and contains it once one grants it directly.
func TestConvergeGitLabTriggerAccount_OtherProtectedBranchAdmission(t *testing.T) {
	ctx := context.Background()
	e := newTrigEnv()
	e.useRecreatingSink()
	e.state.ProtectedBranches[trigOwner+"/"+trigRepo+"/main"] = true
	e.state.ProtectedBranchRules[trigOwner+"/"+trigRepo+"/release"] = promotionRule()
	opts := e.unpublishClearsAttributes(e.opts())
	opts.EnforceWebhookSafety = true

	res, err := ConvergeGitLabTriggerAccount(ctx, opts)
	require.NoError(t, err)
	require.Empty(t, res.Deferred)
	require.True(t, e.sinkPresent())
	require.Contains(t, e.f.triggers, res.TriggerTokenID)

	st, ok := e.ledger(t)
	require.True(t, ok)
	require.NotZero(t, st.AccountID)
	e.state.ProtectedBranchRules[trigOwner+"/"+trigRepo+"/release"].MergeAccessLevels = []forge.ProtectedBranchAccess{{AccessLevel: forge.GitLabAccessLevelMaintainer, UserID: st.AccountID}}

	again, err := ConvergeGitLabTriggerAccount(ctx, opts)
	require.NoError(t, err)
	assert.Contains(t, again.Deferred, `protected branch "release"`)
	assert.Contains(t, again.Deferred, "directly")
	assert.False(t, e.sinkPresent(), "the published credential is removed")
	assert.NotContains(t, e.f.triggers, res.TriggerTokenID, "the owned trigger is revoked")
}

// An interrupted rotation leaves the retired generation's bearer published.
// A promotion branch that grants only the retired account directly is not
// admitting the current account, but containment must still remove the sink
// and revoke the retired trigger.
func TestContainGitLabTriggerAccount_RetiredGenerationOtherProtectedBranchAdmission(t *testing.T) {
	ctx := context.Background()
	e := newTrigEnv()
	e.state.ProtectedBranches[trigOwner+"/"+trigRepo+"/main"] = true
	e.state.ProtectedBranchRules[trigOwner+"/"+trigRepo+"/release"] = promotionRule()
	o := e.opts()
	o.DeferRetirement = true
	o.EnforceWebhookSafety = true

	old, err := ConvergeGitLabTriggerAccount(ctx, o)
	require.NoError(t, err)
	require.Empty(t, old.Deferred)
	e.f.fail["Unpublish"] = true
	_, err = RotateGitLabTriggerAccount(ctx, o)
	require.Error(t, err)
	delete(e.f.fail, "Unpublish")

	st, ok := e.ledger(t)
	require.True(t, ok)
	require.Len(t, st.Retired, 1)
	retired := st.Retired[0]
	require.True(t, retired.PublishStarted)
	require.NotEqual(t, retired.AccountID, st.AccountID)
	require.True(t, e.sinkPresent())
	require.Contains(t, e.f.triggers, old.TriggerTokenID)

	// Nothing admits either account yet: the retired bearer is kept.
	require.NoError(t, ContainGitLabTriggerAccount(ctx, o))
	require.True(t, e.sinkPresent())
	require.Contains(t, e.f.triggers, old.TriggerTokenID)

	e.state.ProtectedBranchRules[trigOwner+"/"+trigRepo+"/release"].MergeAccessLevels = []forge.ProtectedBranchAccess{{AccessLevel: forge.GitLabAccessLevelMaintainer, UserID: retired.AccountID}}
	require.NoError(t, ContainGitLabTriggerAccount(ctx, o))
	assert.False(t, e.sinkPresent(), "the published credential is removed")
	assert.NotContains(t, e.f.triggers, old.TriggerTokenID, "the retired trigger is revoked")
}

// Once containment has revoked the retired generation's trigger, a promotion
// branch rule that still names the retired account must not keep convergence
// deferred: recovery publishes the replacement and retires the old generation.
func TestConvergeGitLabTriggerAccount_RetiredGenerationRevokedGrantDoesNotBlockRecovery(t *testing.T) {
	ctx := context.Background()
	e := newTrigEnv()
	e.state.ProtectedBranches[trigOwner+"/"+trigRepo+"/main"] = true
	e.state.ProtectedBranchRules[trigOwner+"/"+trigRepo+"/release"] = promotionRule()
	o := e.opts()
	o.DeferRetirement = true
	o.EnforceWebhookSafety = true

	old, err := ConvergeGitLabTriggerAccount(ctx, o)
	require.NoError(t, err)
	require.Empty(t, old.Deferred)
	e.f.fail["Unpublish"] = true
	_, err = RotateGitLabTriggerAccount(ctx, o)
	require.Error(t, err)
	delete(e.f.fail, "Unpublish")

	st, ok := e.ledger(t)
	require.True(t, ok)
	require.Len(t, st.Retired, 1)
	retired := st.Retired[0]
	e.state.ProtectedBranchRules[trigOwner+"/"+trigRepo+"/release"].MergeAccessLevels = []forge.ProtectedBranchAccess{{AccessLevel: forge.GitLabAccessLevelMaintainer, UserID: retired.AccountID}}
	require.NoError(t, ContainGitLabTriggerAccount(ctx, o))
	require.NotContains(t, e.f.triggers, old.TriggerTokenID)

	// The grant still names the retired account, whose trigger is revoked.
	res, err := ConvergeGitLabTriggerAccount(ctx, o)
	require.NoError(t, err)
	assert.Empty(t, res.Deferred, "a revoked retired bearer does not block convergence")
	assert.True(t, e.sinkPresent(), "the replacement is published")
	assert.Contains(t, e.f.triggers, res.TriggerTokenID)
	assert.NotContains(t, e.f.triggers, old.TriggerTokenID)
}

// A stored FULLSEND_TRIGGER_TOKEN could belong to an unmanaged trigger owned by
// a Developer other than the managed owner. A promotion branch that grants
// only that unmanaged owner is not caught by the managed owner's check, so the
// stored credential and managed webhook are removed, and the unmanaged
// trigger is left alone.
func TestGitLabWebhookSafety_UnmanagedOwnerAdmittedByOtherProtectedBranch(t *testing.T) {
	const unmanagedOwner = 3003
	for _, tc := range []struct {
		name    string
		rule    func() *forge.ProtectedBranchRule
		removed bool
	}{
		{"grant names only the unmanaged owner", func() *forge.ProtectedBranchRule {
			return &forge.ProtectedBranchRule{
				PushAccessLevels:  []forge.ProtectedBranchAccess{{AccessLevel: 0}},
				MergeAccessLevels: []forge.ProtectedBranchAccess{{AccessLevel: forge.GitLabAccessLevelMaintainer, UserID: unmanagedOwner}},
			}
		}, true},
		{"rule admits neither owner", promotionRule, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newWebhookFake()
			ownedBy(c, webhookDeveloperUserID, forge.GitLabAccessLevelDeveloper)
			key := webhookTestOwner + "/" + webhookTestRepo
			c.ProtectedBranchRules[key+"/release"] = promotionRule()
			ensureWebhook(t, c, false, false)
			require.Len(t, c.triggers(), 1)
			require.Len(t, c.hooks(), 1)
			managedID := c.triggers()[0].ID

			c.ProjectMemberAccess[unmanagedOwner] = forge.GitLabAccessLevelDeveloper
			c.PipelineTriggerTokens[key] = append(c.PipelineTriggerTokens[key], forge.PipelineTriggerToken{
				ID: 777, Description: "ci deploy", OwnerID: unmanagedOwner,
			})
			c.ProtectedBranchRules[key+"/release"] = tc.rule()

			res, err := ReconcileGitLabWebhookSafety(context.Background(), c, webhookTestOwner, webhookTestRepo, false)
			require.NoError(t, err)
			assert.NotContains(t, c.RevokedTriggerTokenIDs, int64(777), "the unmanaged trigger is not revoked")
			if tc.removed {
				assert.Equal(t, "update", res.Action)
				assert.Empty(t, c.variable(forge.SecretTriggerToken))
				assert.Empty(t, c.hooks())
				assert.Contains(t, c.RevokedTriggerTokenIDs, managedID)
				return
			}
			assert.NotEmpty(t, c.variable(forge.SecretTriggerToken))
			assert.Len(t, c.hooks(), 1)
			assert.NotContains(t, c.RevokedTriggerTokenIDs, managedID)
		})
	}
}

// When the project lookup fails the default branch is unknown, so the stored
// FULLSEND_TRIGGER_TOKEN could still be an unmanaged Developer-owned bearer
// admitted to a protected promotion branch. The owner check must not be
// skipped: the stored credential is removed, and the unmanaged trigger is left
// alone.
func TestGitLabWebhookSafety_ProjectLookupFailureChecksUnmanagedOwnerAdmission(t *testing.T) {
	const unmanagedOwner = 3003
	c := newWebhookFake()
	ownedBy(c, webhookDeveloperUserID, forge.GitLabAccessLevelDeveloper)
	key := webhookTestOwner + "/" + webhookTestRepo
	c.ProtectedBranchRules[key+"/release"] = promotionRule()
	ensureWebhook(t, c, false, false)
	require.Len(t, c.triggers(), 1)
	managedID := c.triggers()[0].ID
	require.NotEmpty(t, c.variable(forge.SecretTriggerToken))

	c.ProjectMemberAccess[unmanagedOwner] = forge.GitLabAccessLevelDeveloper
	c.PipelineTriggerTokens[key] = append(c.PipelineTriggerTokens[key], forge.PipelineTriggerToken{
		ID: 777, Description: "ci deploy", OwnerID: unmanagedOwner,
	})
	c.ProtectedBranchRules[key+"/release"] = &forge.ProtectedBranchRule{
		PushAccessLevels:  []forge.ProtectedBranchAccess{{AccessLevel: 0}},
		MergeAccessLevels: []forge.ProtectedBranchAccess{{AccessLevel: forge.GitLabAccessLevelMaintainer, UserID: unmanagedOwner}},
	}
	lookupErr := errors.New("lookup boom")
	c.Errors = map[string]error{"GetRepo": lookupErr}

	_, err := ReconcileGitLabWebhookSafety(context.Background(), c, webhookTestOwner, webhookTestRepo, false)

	require.Error(t, err)
	assert.ErrorIs(t, err, lookupErr)
	assert.Empty(t, c.variable(forge.SecretTriggerToken), "the stored bearer is removed")
	assert.Empty(t, c.hooks())
	assert.Contains(t, c.RevokedTriggerTokenIDs, managedID, "the managed trigger is revoked")
	assert.NotContains(t, c.RevokedTriggerTokenIDs, int64(777), "the unmanaged trigger is not revoked")
}

// trigEnvWithPromotionBranch is a trigger-account project whose default branch
// is protected and which has a non-admitting "release" branch.
func trigEnvWithPromotionBranch() (*trigEnv, *forge.ProtectedBranchRule) {
	e := newTrigEnv()
	e.state.ProtectedBranches[trigOwner+"/"+trigRepo+"/main"] = true
	rule := promotionRule()
	e.state.ProtectedBranchRules[trigOwner+"/"+trigRepo+"/release"] = rule
	return e, rule
}

// webhookSafetyDeferral runs before the account is known, with ID 0, so a
// direct user grant cannot match there. An account recovered by its nonce name
// after a lost create response is judged once its ID is resolved, before
// anything is bootstrapped for it.
func TestConvergeGitLabTriggerAccount_RecoveredAccountAdmittedByOtherProtectedBranchDefers(t *testing.T) {
	ctx := context.Background()
	e, rule := trigEnvWithPromotionBranch()
	o := e.opts()
	o.EnforceWebhookSafety = true

	e.f.lose["CreateProjectServiceAccount"] = true
	_, err := ConvergeGitLabTriggerAccount(ctx, o)
	require.Error(t, err)
	accounts := e.managedAccounts()
	require.Len(t, accounts, 1)
	rule.MergeAccessLevels = []forge.ProtectedBranchAccess{{AccessLevel: forge.GitLabAccessLevelMaintainer, UserID: accounts[0].ID}}

	res, err := ConvergeGitLabTriggerAccount(ctx, o)
	require.NoError(t, err)
	assert.Contains(t, res.Deferred, `protected branch "release"`)
	assert.Contains(t, res.Deferred, "directly")
	assert.Empty(t, e.f.triggers, "no trigger is minted for the recovered account")
	assert.Zero(t, e.activePATs(), "no bootstrap token is created for it")
	assert.False(t, e.sinkPresent())
	st, ok := e.ledger(t)
	require.True(t, ok)
	assert.Equal(t, accounts[0].ID, st.AccountID, "the recovered ID is recorded, so later checks name it")
}

// The recovered account is also judged when its rules cannot be read.
func TestConvergeGitLabTriggerAccount_RecoveredAccountUnreadableRulesFailClosed(t *testing.T) {
	ctx := context.Background()
	e, _ := trigEnvWithPromotionBranch()
	o := e.opts()
	o.EnforceWebhookSafety = true

	e.f.lose["CreateProjectServiceAccount"] = true
	_, err := ConvergeGitLabTriggerAccount(ctx, o)
	require.Error(t, err)

	// The project invariants pass while the ledger still records no account
	// ID; once the recovered ID is recorded, the rules cannot be read.
	e.state.listProtectedBranchesHook = func() error {
		if st, ok := e.ledger(t); ok && st.AccountID != 0 {
			return errors.New("injected rules failure")
		}
		return nil
	}
	_, err = ConvergeGitLabTriggerAccount(ctx, o)
	require.ErrorContains(t, err, "listing protected branches")
	st, ok := e.ledger(t)
	require.True(t, ok)
	require.NotZero(t, st.AccountID, "the failure came after the recovered ID was recorded")
	assert.Empty(t, e.f.triggers)
	assert.Zero(t, e.activePATs())
}

// A grant that appears while the account is bootstrapped is caught before the
// minted trigger is published, and the unpublished trigger is revoked.
func TestConvergeGitLabTriggerAccount_MintedTriggerAdmittedBeforePublishIsRevoked(t *testing.T) {
	ctx := context.Background()
	e, rule := trigEnvWithPromotionBranch()
	o := e.opts()
	o.EnforceWebhookSafety = true
	bootstrap := o.Bootstrap
	o.Bootstrap = func(token string) (GitLabTriggerBootstrapAPI, error) {
		st, ok := e.ledger(t)
		require.True(t, ok)
		rule.MergeAccessLevels = []forge.ProtectedBranchAccess{{AccessLevel: forge.GitLabAccessLevelMaintainer, UserID: st.AccountID}}
		return bootstrap(token)
	}

	res, err := ConvergeGitLabTriggerAccount(ctx, o)
	require.NoError(t, err)
	assert.Contains(t, res.Deferred, `protected branch "release"`)
	assert.Empty(t, e.f.triggers, "the minted trigger is revoked")
	assert.Empty(t, e.f.published, "nothing is published")
	assert.False(t, e.sinkPresent())
	assert.Zero(t, e.activePATs())
}

// When the check before publication cannot run, the minted trigger is revoked
// too, and the error is returned.
func TestConvergeGitLabTriggerAccount_MintedTriggerUncheckableBeforePublishIsRevoked(t *testing.T) {
	ctx := context.Background()
	e, _ := trigEnvWithPromotionBranch()
	o := e.opts()
	o.EnforceWebhookSafety = true
	bootstrap := o.Bootstrap
	o.Bootstrap = func(token string) (GitLabTriggerBootstrapAPI, error) {
		e.state.listProtectedBranchesHook = func() error { return errors.New("injected rules failure") }
		return bootstrap(token)
	}

	_, err := ConvergeGitLabTriggerAccount(ctx, o)
	require.Error(t, err)
	assert.Empty(t, e.f.triggers, "the minted trigger is revoked")
	assert.Empty(t, e.f.published, "nothing is published")
	assert.False(t, e.sinkPresent())
}
