package steps

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/world"
)

// The triggers jira-poll-dispatch.feature's Background registers: on Jira a
// person asks for an agent with a label (ADR 0096).
const (
	jiraPollTriageTrigger = `event.transition.kind == "label_changed" && event.transition.label.action == "added" && event.transition.label.name == "ready-for-triage"`
	jiraPollCodeTrigger   = `event.transition.kind == "label_changed" && event.transition.label.action == "added" && event.transition.label.name == "ready-to-code"`
)

func newJiraPollWorld(t *testing.T) *world.World {
	t.Helper()
	w := &world.World{Logf: t.Logf}
	require.NoError(t, givenMockJiraServer(w))
	t.Cleanup(func() {
		CleanupScenario(context.Background(), w)
	})
	require.NoError(t, givenLocalHarness(w, "triage", "triage", jiraPollTriageTrigger))
	require.NoError(t, givenLocalHarness(w, "code", "coder", jiraPollCodeTrigger))
	return w
}

// TestJiraPoll_TriageLabel mirrors "Jira ready-for-triage label produces
// triage dispatch".
func TestJiraPoll_TriageLabel(t *testing.T) {
	t.Parallel()
	w := newJiraPollWorld(t)

	require.NoError(t, givenJiraIssue(w, "PROJ-101", "bug"))
	require.NoError(t, whenJiraLabelAdded(w, "PROJ-101", "ready-for-triage"))
	require.NoError(t, whenJiraPollerRuns(context.Background(), w))
	require.NoError(t, thenDispatchContains(w, "triage", "PROJ-101"))
}

func TestJiraPoll_LabelChange(t *testing.T) {
	t.Parallel()
	w := newJiraPollWorld(t)

	require.NoError(t, givenJiraIssue(w, "PROJ-202", "backlog"))
	require.NoError(t, whenJiraLabelAdded(w, "PROJ-202", "ready-to-code"))
	require.NoError(t, whenJiraPollerRuns(context.Background(), w))
	require.NoError(t, thenDispatchContains(w, "code", "PROJ-202"))
	require.NoError(t, thenDispatchNotContains(w, "PROJ-999"))
}

// TestJiraPoll_GroupBackedRoleMember mirrors "Jira label from a group-backed
// role member resolves the correct role": the mock adds labels as
// changer-001, a direct member of the Developers role (write), so the admin
// role can only come from the group behind the Administrators role.
func TestJiraPoll_GroupBackedRoleMember(t *testing.T) {
	t.Parallel()
	w := newJiraPollWorld(t)

	require.NoError(t, givenJiraIssue(w, "PROJ-303", "bug"))
	require.NoError(t, givenRoleBackedByGroup(w, "Administrators", "admin-group-001"))
	require.NoError(t, givenUserInGroup(w, "changer-001", "admin-group-001"))
	require.NoError(t, whenJiraLabelAdded(w, "PROJ-303", "ready-for-triage"))
	require.NoError(t, whenJiraPollerRuns(context.Background(), w))
	require.NoError(t, thenDispatchContains(w, "triage", "PROJ-303"))
	require.NoError(t, thenDispatchActorRole(w, "PROJ-303", "changer-001", "admin"))
	assert.ErrorContains(t, thenDispatchActorRole(w, "PROJ-303", "changer-001", "write"), `role = "admin", want "write"`)
	assert.ErrorContains(t, thenDispatchActorRole(w, "PROJ-999", "changer-001", "admin"), "no dispatch found for issue PROJ-999")
}

func TestJiraPoll_NoDispatchForUnknownIssue(t *testing.T) {
	t.Parallel()
	w := newJiraPollWorld(t)

	require.NoError(t, givenJiraIssue(w, "PROJ-300", "bug"))
	// No comment or label change — only "opened" event, which no trigger matches.
	require.NoError(t, whenJiraPollerRuns(context.Background(), w))
	require.NoError(t, thenDispatchNotContains(w, "PROJ-300"))
}

func TestJiraPoll_InvalidEventSkipped(t *testing.T) {
	t.Parallel()
	w := newJiraPollWorld(t)

	require.NoError(t, givenJiraIssue(w, "PROJ-505", "bug"))
	require.NoError(t, givenJiraIssueID(w, "PROJ-505", "not-a-number"))
	require.NoError(t, givenJiraIssue(w, "PROJ-506", "bug"))
	require.NoError(t, whenJiraLabelAdded(w, "PROJ-505", "ready-for-triage"))
	require.NoError(t, whenJiraLabelAdded(w, "PROJ-506", "ready-for-triage"))
	require.NoError(t, whenJiraPollerRuns(context.Background(), w))
	require.NoError(t, thenDispatchNotContains(w, "PROJ-505"))
	require.NoError(t, thenPollLogSaysEventSkipped(w, "PROJ-505"))
	require.NoError(t, thenDispatchContains(w, "triage", "PROJ-506"))
	// The skip assertion is specific: an issue whose events all validated
	// has no skip warning in the captured log.
	err := thenPollLogSaysEventSkipped(w, "PROJ-506")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "poll log lacks")
}

// TestJiraPoll_CycleLimit mirrors "Jira poll cycle stops at its dispatch
// record limit and the next cycle serves the rest".
func TestJiraPoll_CycleLimit(t *testing.T) {
	t.Parallel()
	w := newJiraPollWorld(t)

	for _, key := range []string{"PROJ-601", "PROJ-602", "PROJ-603", "PROJ-604"} {
		require.NoError(t, givenJiraIssue(w, key, "backlog"))
	}
	require.NoError(t, givenJiraLabelAddedAgo(w, "PROJ-601", "documentation", 40))
	require.NoError(t, givenJiraLabelAddedAgo(w, "PROJ-602", "ready-to-code", 10))
	require.NoError(t, givenJiraLabelAddedAgo(w, "PROJ-603", "ready-to-code", 20))
	require.NoError(t, givenJiraLabelAddedAgo(w, "PROJ-604", "ready-to-code", 30))

	require.NoError(t, whenJiraPollerRunsWithLimit(context.Background(), w, 2))
	require.NoError(t, thenDispatchCount(w, 2))
	require.NoError(t, thenDispatchContains(w, "code", "PROJ-604"))
	require.NoError(t, thenDispatchContains(w, "code", "PROJ-603"))

	require.NoError(t, whenJiraPollerRunsWithLimit(context.Background(), w, 2))
	require.NoError(t, thenDispatchCount(w, 1))
	require.NoError(t, thenDispatchContains(w, "code", "PROJ-602"))
}

// The cycle limit step refuses a limit the configuration refuses, and the
// label step refuses a label 60 or more minutes old.
func TestJiraPoll_CycleLimitStepBounds(t *testing.T) {
	t.Parallel()
	w := newJiraPollWorld(t)

	require.NoError(t, givenJiraIssue(w, "PROJ-611", "backlog"))
	require.NoError(t, givenJiraIssue(w, "PROJ-612", "backlog"))
	require.Error(t, givenJiraLabelAddedAgo(w, "PROJ-611", "ready-to-code", 60))
	require.NoError(t, givenJiraLabelAddedAgo(w, "PROJ-611", "ready-to-code", 59))
	require.NoError(t, givenJiraLabelAddedAgo(w, "PROJ-612", "ready-to-code", 30))
	for _, limit := range []int{0, 251} {
		require.Error(t, whenJiraPollerRunsWithLimit(context.Background(), w, limit), "limit %d", limit)
	}

	require.NoError(t, whenJiraPollerRunsWithLimit(context.Background(), w, 1))
	require.NoError(t, thenDispatchCount(w, 1))
	require.NoError(t, thenDispatchContains(w, "code", "PROJ-611"))

	require.NoError(t, whenJiraPollerRunsWithLimit(context.Background(), w, 250))
	require.NoError(t, thenDispatchCount(w, 1))
	require.NoError(t, thenDispatchContains(w, "code", "PROJ-612"))
}

func TestJiraPoll_IssueIDUnknownIssue(t *testing.T) {
	t.Parallel()

	w := &world.World{Logf: t.Logf}

	require.NoError(t, givenMockJiraServer(w))
	t.Cleanup(func() {
		CleanupScenario(context.Background(), w)
	})

	err := givenJiraIssueID(w, "PROJ-404", "1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
	assert.Error(t, givenJiraIssueID(&world.World{Logf: t.Logf}, "PROJ-1", "1"))
}

func TestJiraPollCLI_RefusalRecordedAndChecked(t *testing.T) {
	t.Parallel()
	w := &world.World{Logf: t.Logf}
	require.NoError(t, givenMockJiraServer(w))
	t.Cleanup(func() { CleanupScenario(context.Background(), w) })

	assert.ErrorContains(t, thenJiraPollCLIFails(w, "x"), "has not run")

	w.CLIBinary = writeFakeCLI(t, t.TempDir(), fmt.Sprintf("printf '%%s\\n' %q\nexit %d", "Error: --target-repo \"test-org/..\" must not contain '..'", 1))
	require.NoError(t, whenJiraPollCLIRuns(context.Background(), w, "test-org/.."))
	assert.Equal(t, 1, w.JiraPollCLIExitCode)
	require.NoError(t, thenJiraPollCLIFails(w, "must not contain '..'"))
	assert.ErrorContains(t, thenJiraPollCLIFails(w, "something else"), "without \"something else\"")

	// A run that succeeds fails the step, and so does one that wrote output.
	w.CLIBinary = writeFakeCLI(t, t.TempDir(), fmt.Sprintf("printf '%%s\\n' %q\nexit %d", "poll complete", 0))
	require.NoError(t, whenJiraPollCLIRuns(context.Background(), w, "test-org/.."))
	assert.ErrorContains(t, thenJiraPollCLIFails(w, "must not contain"), "succeeded")
	w.JiraPollCLIExitCode = 1
	w.JiraPollCLIOutput = "must not contain '..'"
	require.NoError(t, os.WriteFile(w.JiraPollCLIOutputPath, []byte("[]"), 0o644))
	assert.ErrorContains(t, thenJiraPollCLIFails(w, "must not contain"), "wrote dispatch output")
}

func TestJiraPollCLI_Preconditions(t *testing.T) {
	t.Parallel()
	assert.ErrorContains(t, whenJiraPollCLIRuns(context.Background(), &world.World{}, "a/b"), "not initialized")
	w := &world.World{Logf: t.Logf}
	require.NoError(t, givenMockJiraServer(w))
	t.Cleanup(func() { CleanupScenario(context.Background(), w) })
	assert.ErrorContains(t, whenJiraPollCLIRuns(context.Background(), w, "a/b"), "no fullsend CLI binary")
}

func TestJiraPoll_MissingMockServer(t *testing.T) {
	t.Parallel()

	w := &world.World{Logf: t.Logf}

	err := givenJiraIssue(w, "PROJ-1", "bug")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not initialized")
}

// TestJiraPollCLIEnv: the fullsend poll child gets the passthrough variables
// and the placeholder scoped Jira credentials only; the behaviour job's
// secrets and any real Jira token stay out.
func TestJiraPollCLIEnv(t *testing.T) {
	env := jiraPollCLIEnv([]string{
		"PATH=/usr/bin",
		"TMPDIR=/tmp/x",
		"CLOUDFLARE_API_TOKEN=secret",
		"TEST_BOT_PEM=-----BEGIN",
		"FULLSEND_JIRA_TOKEN=real-token",
		"HOME=/home/runner",
	}, "/tmp/home")
	assert.Contains(t, env, "PATH=/usr/bin")
	assert.Contains(t, env, "TMPDIR=/tmp/x")
	assert.Contains(t, env, "HOME=/tmp/home")
	assert.Contains(t, env, "FULLSEND_JIRA_TOKEN=test-token")
	assert.Contains(t, env, "FULLSEND_JIRA_EMAIL=poller@example.com")
	for _, kv := range env {
		assert.NotContains(t, kv, "secret")
		assert.NotContains(t, kv, "BEGIN")
		assert.NotEqual(t, "FULLSEND_JIRA_TOKEN=real-token", kv)
		assert.NotEqual(t, "HOME=/home/runner", kv)
	}
}

// TestJiraPollCLI_WritesTrackerConfig: the step writes tracker.jira into the
// scenario config (#9077 moved the Jira site, project, and poll settings from
// --jira-url/--jira-project into config.yaml), so a `fullsend poll` run reads
// its Jira settings from the config and cannot pass the removed flags. The
// base_url is a syntactically valid HTTPS URL rather than the mock's plain
// HTTP one: the CLI validates the connection (https required) before the
// argument checks, and the scenarios using this step refuse during argument
// validation, before any Jira contact.
func TestJiraPollCLI_WritesTrackerConfig(t *testing.T) {
	t.Parallel()
	w := &world.World{Logf: t.Logf}
	require.NoError(t, givenMockJiraServer(w))
	t.Cleanup(func() { CleanupScenario(context.Background(), w) })
	w.CLIBinary = writeFakeCLI(t, t.TempDir(), fmt.Sprintf("printf '%%s\\n' %q\nexit %d", "refused", 1))

	require.NoError(t, whenJiraPollCLIRuns(context.Background(), w, "test-org/.."))

	data, err := os.ReadFile(filepath.Join(w.JiraConfigDir, ".fullsend", "config.yaml"))
	require.NoError(t, err)
	want := "version: \"1\"\n" +
		"tracker:\n" +
		"  jira:\n" +
		"    base_url: https://jira.invalid\n" +
		"    project: PROJ\n" +
		"    poll:\n" +
		"      enabled: true\n"
	assert.Equal(t, want, string(data))
}
