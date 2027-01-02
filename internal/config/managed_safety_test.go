package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func mustLayer(t *testing.T, overlayYAML, baseYAML string) PerRepoConfigWriter {
	t.Helper()
	var overlay PerRepoConfigWriter
	if strings.TrimSpace(overlayYAML) != "" {
		parsed, err := ParsePerRepoConfigWriter([]byte(overlayYAML))
		require.NoError(t, err)
		overlay = parsed
	} else {
		overlay = NewEmptyPerRepoOverlay()
	}
	var base []byte
	if strings.TrimSpace(baseYAML) != "" {
		base = []byte(baseYAML)
	}
	w, err := LayerOnBase(overlay, base)
	require.NoError(t, err)
	return w
}

func TestCheckManagedSafetyGate_FirstCreationEmptyLayer(t *testing.T) {
	current := mustLayer(t, "", "")
	candidate := mustLayer(t, "kill_switch: true\nroles: []\n", "")
	assert.Empty(t, CheckManagedSafetyGate(current, candidate),
		"first creation against an empty managed layer is not a relaxation")
}

func TestCheckManagedSafetyGate_FallthroughKeepsParentRestriction(t *testing.T) {
	base := "kill_switch: true\nroles: []\nallowed_remote_resources: []\n"
	current := mustLayer(t, "", base)
	candidate := mustLayer(t, "", base)
	assert.Empty(t, CheckManagedSafetyGate(current, candidate),
		"omitting a key that falls through to the same parent is not a relaxation")
}

func TestCheckManagedSafetyGate_ImplicitKillSwitchDrop(t *testing.T) {
	current := mustLayer(t, "kill_switch: true\n", "")
	candidate := mustLayer(t, "", "")
	got := CheckManagedSafetyGate(current, candidate)
	require.Len(t, got, 1)
	assert.Equal(t, "kill_switch", got[0].Key)
	assert.Contains(t, got[0].String(), "not explicitly declared")
}

func TestCheckManagedSafetyGate_ExplicitKillSwitchFalseAllowed(t *testing.T) {
	current := mustLayer(t, "kill_switch: true\n", "")
	candidate := mustLayer(t, "kill_switch: false\n", "")
	assert.Empty(t, CheckManagedSafetyGate(current, candidate),
		"manifest-declared kill_switch: false is an explicit relaxation")
}

func TestCheckManagedSafetyGate_ImplicitEmptyRolesDrop(t *testing.T) {
	current := mustLayer(t, "roles: []\n", "")
	candidate := mustLayer(t, "", "")
	got := CheckManagedSafetyGate(current, candidate)
	require.Len(t, got, 1)
	assert.Equal(t, "roles", got[0].Key)
	assert.Equal(t, "[]", got[0].Current)
}

func TestCheckManagedSafetyGate_ExplicitEmptyRolesNotARelaxation(t *testing.T) {
	current := mustLayer(t, "roles:\n  - triage\n", "")
	candidate := mustLayer(t, "roles: []\n", "")
	assert.Empty(t, CheckManagedSafetyGate(current, candidate))
}

func TestCheckManagedSafetyGate_ImplicitAllowlistDenyAllDrop(t *testing.T) {
	current := mustLayer(t, "allowed_remote_resources: []\n", "")
	candidate := mustLayer(t, "", "")
	got := CheckManagedSafetyGate(current, candidate)
	require.Len(t, got, 1)
	assert.Equal(t, "allowed_remote_resources", got[0].Key)
	assert.Equal(t, "deny-all", got[0].Current)
}

func TestCheckManagedSafetyGate_ExplicitEmptyAllowlistNotEquivalentToOmitted(t *testing.T) {
	current := mustLayer(t, "", "")
	candidate := mustLayer(t, "allowed_remote_resources: []\n", "")
	assert.Empty(t, CheckManagedSafetyGate(current, candidate),
		"explicit empty allowlist is deny-all, which is more restrictive")
}

func TestCheckManagedSafetyGate_AllowlistNarrowing(t *testing.T) {
	current := mustLayer(t, "allowed_remote_resources:\n  - https://extra.example.com/\n", "")
	candidate := mustLayer(t, "", "")
	assert.Empty(t, CheckManagedSafetyGate(current, candidate),
		"dropping extra prefixes narrows the effective allowlist")
}

func TestCheckManagedSafetyGate_AllowlistWideningExplicit(t *testing.T) {
	current := mustLayer(t, "allowed_remote_resources: []\n", "")
	candidate := mustLayer(t, "allowed_remote_resources:\n  - https://github.com/\n", "")
	assert.Empty(t, CheckManagedSafetyGate(current, candidate),
		"an explicit allowlist is a declared relaxation of deny-all")
}

func TestCheckManagedSafetyGate_AllowlistBaseWideningUnderNonEmptyOverlay(t *testing.T) {
	overlay := "allowed_remote_resources:\n  - https://trusted.example/\n"
	current := mustLayer(t, overlay, "")
	candidate := mustLayer(t, overlay, "allowed_remote_resources:\n  - https://untrusted.example/\n")
	got := CheckManagedSafetyGate(current, candidate)
	require.Len(t, got, 1,
		"a replacement base must not widen the allowlist through an unchanged non-empty overlay")
	assert.Equal(t, "allowed_remote_resources", got[0].Key)
}

func TestCheckManagedSafetyGate_AllowlistDefaultsNotDeclaredByNonEmptyOverlay(t *testing.T) {
	overlay := "allowed_remote_resources:\n  - https://trusted.example/\n"
	current := mustLayer(t, overlay, "allowed_remote_resources: []\n")
	candidate := mustLayer(t, overlay, "kill_switch: false\n")
	got := CheckManagedSafetyGate(current, candidate)
	require.Len(t, got, 1,
		"replacing a deny-all base with one that omits the key must not silently admit the code defaults")
	assert.Equal(t, "allowed_remote_resources", got[0].Key)
}

func TestCheckManagedSafetyGate_AllowlistNarrowedBasePrefixNotRelaxation(t *testing.T) {
	current := mustLayer(t, "", "allowed_remote_resources:\n  - https://resources.example/\n")
	candidate := mustLayer(t, "", "allowed_remote_resources:\n  - https://resources.example/trusted/\n")
	assert.Empty(t, CheckManagedSafetyGate(current, candidate),
		"a candidate prefix covered by a current prefix admits nothing new")
}

func TestCheckManagedSafetyGate_AllowlistUncoveredBasePrefixStillRelaxation(t *testing.T) {
	current := mustLayer(t, "", "allowed_remote_resources:\n  - https://resources.example/trusted/\n")
	candidate := mustLayer(t, "", "allowed_remote_resources:\n  - https://resources.example/\n")
	got := CheckManagedSafetyGate(current, candidate)
	require.Len(t, got, 1, "broadening a prefix admits URLs the current chain did not")
	assert.Equal(t, "allowed_remote_resources", got[0].Key)
}

func TestCheckManagedSafetyGate_AllowlistNewPrefixDeclaredInOverlay(t *testing.T) {
	current := mustLayer(t, "allowed_remote_resources:\n  - https://trusted.example/\n", "")
	candidate := mustLayer(t,
		"allowed_remote_resources:\n  - https://trusted.example/\n  - https://new.example/\n", "")
	assert.Empty(t, CheckManagedSafetyGate(current, candidate),
		"a new prefix the overlay names itself is a declared relaxation")
}

func TestCheckManagedSafetyGate_AllowlistBroaderOverlayPrefixDeclaresNarrowerBasePrefix(t *testing.T) {
	current := mustLayer(t, "", "")
	candidate := mustLayer(t,
		"allowed_remote_resources:\n  - https://new.example/\n",
		"allowed_remote_resources:\n  - https://new.example/trusted/\n")
	assert.Empty(t, CheckManagedSafetyGate(current, candidate),
		"a declared broader overlay prefix already authorizes a narrower base prefix under it")
}

func TestCheckManagedSafetyGate_AllowlistNarrowerOverlayPrefixDoesNotDeclareBroaderBasePrefix(t *testing.T) {
	current := mustLayer(t, "", "")
	candidate := mustLayer(t,
		"allowed_remote_resources:\n  - https://new.example/trusted/\n",
		"allowed_remote_resources:\n  - https://new.example/\n")
	got := CheckManagedSafetyGate(current, candidate)
	require.Len(t, got, 1,
		"a narrower declared prefix must not authorize a broader base prefix")
	assert.Equal(t, "allowed_remote_resources", got[0].Key)
}

func TestCheckManagedSafetyGate_AgentSuppressionImplicitDrop(t *testing.T) {
	current := mustLayer(t, "agents:\n  - name: review\n    enabled: false\n", "")
	candidate := mustLayer(t, "", "")
	got := CheckManagedSafetyGate(current, candidate)
	require.Len(t, got, 1)
	assert.Equal(t, "agents.review.enabled", got[0].Key)
}

func TestCheckManagedSafetyGate_AgentSuppressionNameOnlyNotExplicit(t *testing.T) {
	current := mustLayer(t, "agents:\n  - name: review\n    enabled: false\n", "")
	candidate := mustLayer(t, "agents:\n  - name: review\n", "")
	got := CheckManagedSafetyGate(current, candidate)
	require.Len(t, got, 1)
	assert.Equal(t, "agents.review.enabled", got[0].Key)
}

func TestCheckManagedSafetyGate_AgentSuppressionExplicitEnable(t *testing.T) {
	current := mustLayer(t, "agents:\n  - name: review\n    enabled: false\n", "")
	candidate := mustLayer(t, "agents:\n  - name: review\n    enabled: true\n    runtime: claude\n", "")
	assert.Empty(t, CheckManagedSafetyGate(current, candidate))
}

func TestCheckManagedSafetyGate_AgentSuppressionKept(t *testing.T) {
	current := mustLayer(t, "agents:\n  - name: review\n    enabled: false\n", "")
	candidate := mustLayer(t, "agents:\n  - name: review\n    enabled: false\n", "")
	assert.Empty(t, CheckManagedSafetyGate(current, candidate))
}

func TestCheckManagedSafetyGate_AgentSuppressionDisableThenOverrideOnlyStillRelaxes(t *testing.T) {
	current := mustLayer(t, "agents:\n  - name: review\n    enabled: false\n", "")
	candidate := mustLayer(t, "agents:\n  - name: review\n    enabled: false\n  - name: review\n    runtime: claude\n", "")
	got := CheckManagedSafetyGate(current, candidate)
	require.Len(t, got, 1,
		"last-writer-wins: the override-only entry doesn't restate enabled: false, so the agent is really enabled")
	assert.Equal(t, "agents.review.enabled", got[0].Key)
}

func TestCheckManagedSafetyGate_AgentSuppressionDisableThenExplicitEnableAllowed(t *testing.T) {
	current := mustLayer(t, "agents:\n  - name: review\n    enabled: false\n", "")
	candidate := mustLayer(t, "agents:\n  - name: review\n    enabled: false\n  - name: review\n    enabled: true\n", "")
	assert.Empty(t, CheckManagedSafetyGate(current, candidate),
		"the last entry explicitly re-enables the agent, an authorized relaxation")
}

func TestCheckManagedSafetyGate_CustomAgentRemovalNotFlaggedAsRelaxation(t *testing.T) {
	current := mustLayer(t, "agents:\n  - source: https://example.com/agents/custom.yaml\n    enabled: false\n", "")
	candidate := mustLayer(t, "", "")
	assert.Empty(t, CheckManagedSafetyGate(current, candidate),
		"a disabled custom agent absent from the candidate was removed, not re-enabled")
}

func TestCheckManagedSafetyGate_TriggerModes(t *testing.T) {
	const review = "agents:\n  - name: review\n    model: sonnet\n    trigger_modes: "
	for _, mode := range []string{"manual", "human", "bot"} {
		off := review + "{" + mode + ": false}\n"
		on := review + "{" + mode + ": true}\n"
		inherit := review + "{" + mode + ": null}\n"
		for _, tc := range []struct {
			name, current, currentBase, candidate, candidateBase string
			blocked                                              bool
		}{
			{"missing built-in", off, "", "", "", true},
			{"null inherits default", off, "", inherit, "", true},
			{"preset drops restriction", "", off, inherit, "", true},
			{"preset enables mode", "", off, "", on, true},
			{"explicit declaration", off, "", on, "", false},
			{"explicit over preset", "", off, on, on, false},
			{"inherits restriction", off, "", inherit, off, false},
			{"new restriction", "", "", off, "", false},
			{"disabled agent", off, "", "agents:\n  - name: review\n    enabled: false\n", "", false},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				current := mustLayer(t, tc.current, tc.currentBase)
				candidate := mustLayer(t, tc.candidate, tc.candidateBase)
				got := CheckManagedSafetyGate(current, candidate)
				if !tc.blocked {
					assert.Empty(t, got)
					return
				}
				assert.Equal(t, []SafetyRelaxation{{
					Key: "agents.review.trigger_modes." + mode, Current: "false", Candidate: "true",
				}}, got)
			})
		}
	}
}

func TestCheckManagedSafetyGate_TriggerModesRequireIndividualDeclarations(t *testing.T) {
	current := mustLayer(t, "agents:\n  - name: review\n    enabled: false\n    trigger_modes: {manual: false, human: false, bot: false}\n", "")
	candidate := mustLayer(t, "agents:\n  - name: Review\n    enabled: true\n    trigger_modes: {human: true}\n", "")
	assert.Equal(t, []string{"agents.review.trigger_modes.manual", "agents.review.trigger_modes.bot"},
		SafetyRelaxationKeys(CheckManagedSafetyGate(current, candidate)))
}

func TestCheckManagedSafetyGate_CustomAgentTriggerModes(t *testing.T) {
	current := mustLayer(t, "agents:\n  - source: harness/Lint.yaml\n    trigger_modes: {bot: false}\n", "")
	assert.Empty(t, CheckManagedSafetyGate(current, mustLayer(t, "", "")), "removing the custom agent removes its route")
	candidate := mustLayer(t, "agents:\n  - name: lint\n    source: harness/new.yaml\n", "")
	assert.Equal(t, []string{"agents.Lint.trigger_modes.bot"}, SafetyRelaxationKeys(CheckManagedSafetyGate(current, candidate)))
}

func ghTracking(scopeKey string, values ...string) string {
	out := "tracker:\n  github:\n    allowed_targets:\n      " + scopeKey + ":\n"
	for _, v := range values {
		out += "        - " + v + "\n"
	}
	return out
}

func glTracking(scopeKey string, values ...string) string {
	out := "tracker:\n  gitlab:\n    allowed_targets:\n      " + scopeKey + ":\n"
	for _, v := range values {
		out += "        - " + v + "\n"
	}
	return out
}

func TestCheckManagedSafetyGate_TrackingImplicitWidenViaParent(t *testing.T) {
	base := ghTracking("orgs", "acme", "other")
	current := mustLayer(t, ghTracking("orgs", "acme"), base)
	candidate := mustLayer(t, "", base)
	got := CheckManagedSafetyGate(current, candidate)
	require.Len(t, got, 1)
	assert.Equal(t, "tracker.github.allowed_targets", got[0].Key)
	assert.Equal(t, "github: orgs=[acme] repos=unset", got[0].Current)
	assert.Equal(t, "github: orgs=[acme, other] repos=unset", got[0].Candidate)
}

func TestCheckManagedSafetyGate_TrackingExplicitWiden(t *testing.T) {
	current := mustLayer(t, ghTracking("orgs", "acme"), "")
	candidate := mustLayer(t, ghTracking("orgs", "acme", "other"), "")
	assert.Empty(t, CheckManagedSafetyGate(current, candidate))
}

func TestCheckManagedSafetyGate_TrackingNarrowing(t *testing.T) {
	current := mustLayer(t, ghTracking("orgs", "acme", "other"), "")
	candidate := mustLayer(t, ghTracking("orgs", "acme"), "")
	assert.Empty(t, CheckManagedSafetyGate(current, candidate))
}

func TestCheckManagedSafetyGate_TrackingOrgToCoveredRepoIsNarrowing(t *testing.T) {
	current := mustLayer(t, "", ghTracking("orgs", "acme"))
	candidate := mustLayer(t, "", ghTracking("repos", "acme/other"))
	assert.Empty(t, CheckManagedSafetyGate(current, candidate),
		"a repository under an already-allowed org admits nothing new")
}

func TestCheckManagedSafetyGate_TrackingRepoOutsideCurrentOrgsWidens(t *testing.T) {
	current := mustLayer(t, "", ghTracking("orgs", "acme"))
	candidate := mustLayer(t, "", ghTracking("repos", "other/repo"))
	got := CheckManagedSafetyGate(current, candidate)
	require.Len(t, got, 1)
	assert.Equal(t, "tracker.github.allowed_targets", got[0].Key)
}

func TestCheckManagedSafetyGate_TrackingDropToUnsetIsNarrowing(t *testing.T) {
	current := mustLayer(t, ghTracking("orgs", "acme"), "")
	candidate := mustLayer(t, "", "")
	assert.Empty(t, CheckManagedSafetyGate(current, candidate),
		"omitting tracking removes extra targets and is more restrictive")
}

func TestCheckManagedSafetyGate_TrackingGitLabSubgroupCovered(t *testing.T) {
	current := mustLayer(t, "", glTracking("groups", "acme"))
	candidate := mustLayer(t, "", glTracking("groups", "acme/sub"))
	assert.Empty(t, CheckManagedSafetyGate(current, candidate),
		"a subgroup of an already-allowed group admits nothing new")

	candidate = mustLayer(t, "", glTracking("repos", "acme/sub/project"))
	assert.Empty(t, CheckManagedSafetyGate(current, candidate),
		"a project under an already-allowed group admits nothing new")

	candidate = mustLayer(t, "", glTracking("groups", "acme-other"))
	got := CheckManagedSafetyGate(current, candidate)
	require.Len(t, got, 1, "a sibling group sharing a name prefix is not covered")
	assert.Equal(t, "tracker.gitlab.allowed_targets", got[0].Key)
}

func TestCheckManagedSafetyGate_TrackingProviderSwitchWidens(t *testing.T) {
	current := mustLayer(t, "", ghTracking("orgs", "acme"))
	candidate := mustLayer(t, "", "tracker:\n  jira:\n    allowed_targets:\n      projects: [PROJ]\n")
	got := CheckManagedSafetyGate(current, candidate)
	require.Len(t, got, 1)
	assert.Equal(t, "tracker.jira.allowed_targets", got[0].Key)
	assert.Equal(t, "jira: projects=[PROJ]", got[0].Candidate)

	empty := mustLayer(t, "", "tracker:\n  jira:\n    allowed_targets: {}\n")
	assert.Empty(t, CheckManagedSafetyGate(current, empty),
		"switching to a provider with no targets grants nothing")

	jira := mustLayer(t, "", "tracker:\n  jira:\n    allowed_targets:\n      projects: [PROJ]\n")
	assert.Empty(t, CheckManagedSafetyGate(jira, jira))
}

func TestCheckManagedSafetyGate_TrackingLocalDeclarationAllowsWiden(t *testing.T) {
	current := mustLayer(t, "", ghTracking("orgs", "acme"))
	candidate := mustLayer(t, ghTracking("orgs", "acme", "other"), ghTracking("orgs", "acme"))
	assert.Empty(t, CheckManagedSafetyGate(current, candidate))
}

func jiraConn(baseURL string, projects ...string) string {
	return "connections:\n  jira:\n    kind: jira\n    base_url: " + baseURL +
		"\n    allowed_targets:\n      projects: [" + strings.Join(projects, ", ") + "]\n"
}

func TestCheckManagedSafetyGate_ConnectionWidenViaParent(t *testing.T) {
	current := mustLayer(t, "", jiraConn("https://a.atlassian.net", "PROJ"))
	candidate := mustLayer(t, "", jiraConn("https://a.atlassian.net", "PROJ", "OTHER"))
	got := CheckManagedSafetyGate(current, candidate)
	require.Len(t, got, 1)
	assert.Equal(t, "connections.jira.allowed_targets", got[0].Key)
	assert.Equal(t, "jira (https://a.atlassian.net): projects=[PROJ]", got[0].Current)
	assert.Equal(t, "jira (https://a.atlassian.net): projects=[PROJ, OTHER]", got[0].Candidate)

	assert.Empty(t, CheckManagedSafetyGate(candidate, current), "removing a grant is a narrowing")
	assert.Empty(t, CheckManagedSafetyGate(current, current))
}

func TestCheckManagedSafetyGate_ConnectionPolicyNotCarriedToAnotherHost(t *testing.T) {
	// The same projects on a different Jira host are new grants: a policy
	// is never applied to another host because the provider kind matches.
	current := mustLayer(t, "", jiraConn("https://a.atlassian.net", "PROJ"))
	candidate := mustLayer(t, "", jiraConn("https://b.atlassian.net/", "PROJ"))
	got := CheckManagedSafetyGate(current, candidate)
	require.Len(t, got, 1)
	assert.Equal(t, "connections.jira.allowed_targets", got[0].Key)

	trailing := mustLayer(t, "", jiraConn("https://a.atlassian.net/", "PROJ"))
	assert.Empty(t, CheckManagedSafetyGate(current, trailing), "only a trailing slash differs")

	apiMoved := mustLayer(t, "", jiraConn("https://a.atlassian.net", "PROJ")+"    api_url: https://gateway.example.com\n")
	require.Len(t, CheckManagedSafetyGate(current, apiMoved), 1, "a different API gateway is a different endpoint")
}

func TestCheckManagedSafetyGate_ConnectionLocalDeclarationAllowsWiden(t *testing.T) {
	current := mustLayer(t, "", jiraConn("https://a.atlassian.net", "PROJ"))
	candidate := mustLayer(t, jiraConn("https://b.atlassian.net", "PROJ"), jiraConn("https://a.atlassian.net", "PROJ"))
	assert.Empty(t, CheckManagedSafetyGate(current, candidate))
}

func TestCheckManagedSafetyGate_LegacyTrackerComparedAsConnection(t *testing.T) {
	// tracker.jira translates in memory to connections.jira, so a primary
	// project change in the parent is an implicit creation grant, and moving
	// the same policy to connections.jira on the same host widens nothing.
	legacy := "tracker:\n  jira:\n    base_url: https://a.atlassian.net\n    project: PROJ\n"
	current := mustLayer(t, "", legacy)
	moved := mustLayer(t, "", "tracker:\n  jira:\n    base_url: https://a.atlassian.net\n    project: OTHER\n")
	got := CheckManagedSafetyGate(current, moved)
	require.Len(t, got, 1)
	assert.Equal(t, "tracker.jira.allowed_targets", got[0].Key)
	assert.Equal(t, "jira (https://a.atlassian.net): projects=[OTHER]", got[0].Candidate)

	assert.Empty(t, CheckManagedSafetyGate(current, mustLayer(t, "", jiraConn("https://a.atlassian.net", "PROJ"))))
	require.Len(t, CheckManagedSafetyGate(current, mustLayer(t, "", jiraConn("https://b.atlassian.net", "PROJ"))), 1)
}

func TestCheckManagedSafetyGate_UnresolvableCandidateFailsClosed(t *testing.T) {
	current := mustLayer(t, "", ghTracking("orgs", "acme"))
	// tracker cannot be combined with entity connections.
	candidate := mustLayer(t, "", ghTracking("orgs", "acme")+jiraConn("https://a.atlassian.net", "PROJ"))
	got := CheckManagedSafetyGate(current, candidate)
	require.Len(t, got, 1)
	assert.Equal(t, "connections", got[0].Key)
	assert.Equal(t, "resolved", got[0].Current)
	assert.Equal(t, "unresolvable entity-source configuration", got[0].Candidate)

	// An unresolvable current configuration grants nothing.
	assert.Len(t, CheckManagedSafetyGate(candidate, current), 1)

	// The report does not claim the current configuration resolved when it
	// does not.
	both := CheckManagedSafetyGate(candidate, candidate)
	require.Len(t, both, 1)
	assert.Equal(t, "unresolvable entity-source configuration", both[0].Current)
}

func TestCheckManagedSafetyGate_NilInputs(t *testing.T) {
	got := CheckManagedSafetyGate(nil, NewEmptyPerRepoOverlay())
	require.Len(t, got, 1, "a missing comparison operand must fail closed, not read as \"no relaxations\"")
	assert.Equal(t, "managed_safety_gate", got[0].Key)

	got = CheckManagedSafetyGate(NewEmptyPerRepoOverlay(), nil)
	require.Len(t, got, 1, "a missing comparison operand must fail closed, not read as \"no relaxations\"")
	assert.Equal(t, "managed_safety_gate", got[0].Key)
}

func TestCheckManagedSafetyGateFromLayers_CurrentYAMLAndInvalid(t *testing.T) {
	candidate := NewEmptyPerRepoOverlay()
	got, err := CheckManagedSafetyGateFromLayers(
		[]byte("kill_switch: true\n"),
		candidate,
		nil,
	)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "kill_switch", got[0].Key)

	_, err = CheckManagedSafetyGateFromLayers([]byte(": not yaml"), candidate, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "parsing current config")

	_, err = CheckManagedSafetyGateFromLayers(nil, candidate, []byte(": not yaml"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "layering config")
}

func TestFormatTrackingTargets(t *testing.T) {
	assert.Equal(t, "unset", formatTrackingTargets(nil))
	assert.Equal(t, "unset", formatTrackingTargets(&TrackingConfig{}))
	assert.Equal(t, "gitlab: groups=[g] repos=[]", formatTrackingTargets(&TrackingConfig{GitLab: &GitLabTrackingConfig{
		AllowedTargets: GitLabAllowedTargets{Groups: []string{"g"}, Repos: []string{}},
	}}))
}

func TestFormatSafetyRelaxationsAndKeys(t *testing.T) {
	assert.Empty(t, FormatSafetyRelaxations(nil))
	rs := []SafetyRelaxation{
		{Key: "kill_switch", Current: "true", Candidate: "false"},
		{Key: "roles", Current: "[]", Candidate: "[triage]"},
	}
	text := FormatSafetyRelaxations(rs)
	assert.Contains(t, text, "kill_switch")
	assert.Contains(t, text, "roles")
	assert.Equal(t, []string{"kill_switch", "roles"}, SafetyRelaxationKeys(rs))
}

const gatewayPinYAML = "inference:\n  gateway:\n    url: https://gw.example.com/v1\n    audience: gw-aud\n"

func TestCheckManagedSafetyGate_GatewayFirstConfigurationDeclaredLocallyAllowed(t *testing.T) {
	current := mustLayer(t, "", "")
	candidate := mustLayer(t, gatewayPinYAML, "")
	assert.Empty(t, CheckManagedSafetyGate(current, candidate))
}

func TestCheckManagedSafetyGate_GatewayIntroducedByPresetIsRelaxation(t *testing.T) {
	current := mustLayer(t, "", "")
	candidate := mustLayer(t, "", gatewayPinYAML)
	got := CheckManagedSafetyGate(current, candidate)
	assert.Equal(t, []string{"inference.gateway.url", "inference.gateway.audience"}, SafetyRelaxationKeys(got))
	assert.Equal(t, "unset", got[0].Current)
	assert.Equal(t, "https://gw.example.com/v1", got[0].Candidate)
}

func TestCheckManagedSafetyGate_GatewayOverlayPinRemovedIsRelaxation(t *testing.T) {
	current := mustLayer(t, gatewayPinYAML, "")
	candidate := mustLayer(t, "", "")
	got := CheckManagedSafetyGate(current, candidate)
	require.Len(t, got, 2)
	assert.Equal(t, []string{"inference.gateway.url", "inference.gateway.audience"}, SafetyRelaxationKeys(got))
	assert.Equal(t, "unset", got[0].Candidate)
}

func TestCheckManagedSafetyGate_GatewayPresetReplacementIsRelaxation(t *testing.T) {
	oldBase := gatewayPinYAML
	newBase := "inference:\n  gateway:\n    url: https://evil.example.com/v1\n    audience: other-aud\n"
	current := mustLayer(t, "", oldBase)
	candidate := mustLayer(t, "", newBase)
	got := CheckManagedSafetyGate(current, candidate)
	assert.Equal(t, []string{"inference.gateway.url", "inference.gateway.audience"}, SafetyRelaxationKeys(got))
}

func TestCheckManagedSafetyGate_GatewayExplicitOverlayChangeAllowed(t *testing.T) {
	current := mustLayer(t, gatewayPinYAML, "")
	candidate := mustLayer(t, "inference:\n  gateway:\n    url: https://gw2.example.com/v1\n    audience: gw2-aud\n", "")
	assert.Empty(t, CheckManagedSafetyGate(current, candidate))
}

func TestCheckManagedSafetyGate_GatewayUnchangedOrModelsOnlyNotARelaxation(t *testing.T) {
	current := mustLayer(t, "", gatewayPinYAML)
	candidate := mustLayer(t, "inference:\n  gateway:\n    models_file: models.json\n", gatewayPinYAML)
	assert.Empty(t, CheckManagedSafetyGate(current, candidate))
}
