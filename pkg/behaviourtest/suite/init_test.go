package suite

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cucumber/godog"
	messages "github.com/cucumber/messages/go/v34"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/behaviourfail"
	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
	"github.com/fullsend-ai/fullsend/internal/runtime"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/drivers/ci"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/drivers/env"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/drivers/install"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/steps"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/world"
)

// panickingSCM is a fake scm.Driver whose CloseIssue panics.
// Used to verify that afterScenario's deferred driver.DeallocateRepo runs
// even when steps.CleanupScenario panics during issue cleanup.
type panickingSCM struct{}

func (p *panickingSCM) CreateIssue(context.Context, string, string, string, string, ...string) (*forge.Issue, error) {
	return nil, nil
}
func (p *panickingSCM) AddIssueLabels(context.Context, string, string, int, ...string) error {
	return nil
}
func (p *panickingSCM) EnsureLabel(context.Context, string, string, string) error {
	return nil
}
func (p *panickingSCM) AddComment(context.Context, string, string, int, string) (*forge.IssueComment, error) {
	return nil, nil
}
func (p *panickingSCM) GetIssue(context.Context, string, string, int) (*forge.Issue, error) {
	return nil, nil
}
func (p *panickingSCM) ListOpenIssues(context.Context, string, string, ...string) ([]forge.Issue, error) {
	return nil, nil
}
func (p *panickingSCM) GetFileContent(context.Context, string, string, string) ([]byte, error) {
	return nil, nil
}
func (p *panickingSCM) GetFileContentAtRef(context.Context, string, string, string, string) ([]byte, error) {
	return nil, nil
}
func (p *panickingSCM) CommitFile(context.Context, string, string, string, string, []byte) error {
	return nil
}
func (p *panickingSCM) CreateBranch(context.Context, string, string, string) error { return nil }
func (p *panickingSCM) DeleteBranch(context.Context, string, string, string) error { return nil }
func (p *panickingSCM) DeleteRepo(context.Context, string, string) error           { return nil }
func (p *panickingSCM) CommitFileToBranch(context.Context, string, string, string, string, string, []byte) error {
	return nil
}
func (p *panickingSCM) CreateChangeProposal(context.Context, string, string, string, string, string, string) (*forge.ChangeProposal, error) {
	return nil, nil
}
func (p *panickingSCM) SubmitPullRequestReview(context.Context, string, string, int, string) error {
	return nil
}
func (p *panickingSCM) CloseIssue(context.Context, string, string, int) error {
	panic("simulated cleanup panic in CloseIssue")
}
func (p *panickingSCM) CreateRepo(context.Context, string, string, string) error { return nil }
func (p *panickingSCM) EnsureRepoPublic(context.Context, string, string) error   { return nil }
func (p *panickingSCM) ListOpenChangeProposals(context.Context, string, string) ([]forge.ChangeProposal, error) {
	return nil, nil
}
func (p *panickingSCM) ListComments(context.Context, string, string, int) ([]forge.IssueComment, error) {
	return nil, nil
}
func (p *panickingSCM) GetDefaultBranch(context.Context, string, string) (string, error) {
	return "main", nil
}
func (p *panickingSCM) GetBranchRef(context.Context, string, string, string) (string, error) {
	return "abc123", nil
}
func (p *panickingSCM) CreateFork(context.Context, string, string, string) (string, error) {
	return "", nil
}
func (p *panickingSCM) CreateUserFork(context.Context, string, string) (string, string, error) {
	return "", "", nil
}
func (p *panickingSCM) CommitFileToFork(context.Context, string, string, string, string, string, []byte) error {
	return nil
}
func (p *panickingSCM) CreateForkChangeProposal(context.Context, string, string, string, string, string, string, string, string) (*forge.ChangeProposal, error) {
	return nil, nil
}
func (p *panickingSCM) ListPullRequestCommits(context.Context, string, string, int) ([]string, error) {
	return nil, nil
}

func (p *panickingSCM) ListPullRequestReviews(context.Context, string, string, int) ([]forge.PullRequestReview, error) {
	return nil, nil
}
func (p *panickingSCM) ListIssueReactions(context.Context, string, string, int) ([]forge.Reaction, error) {
	return nil, nil
}

// fakeDriver is a minimal install.Driver for unit testing suite hooks.
type fakeDriver struct {
	mu          sync.Mutex
	allocated   int
	deallocated int
	outstanding map[string]struct{}
	names       chan string

	// onDeallocate, when set, runs at the start of DeallocateRepo so
	// tests can observe state at the moment the lease ends.
	onDeallocate func()
}

func newFakeDriver(capacity int) *fakeDriver {
	names := make(chan string, capacity)
	for i := 1; i <= capacity; i++ {
		names <- fmt.Sprintf("test-repo-%02d", i)
	}
	return &fakeDriver{
		names:       names,
		outstanding: make(map[string]struct{}),
	}
}

func (f *fakeDriver) AllocateRepo(ctx context.Context) (string, error) {
	select {
	case name := <-f.names:
		f.mu.Lock()
		f.allocated++
		f.outstanding[name] = struct{}{}
		f.mu.Unlock()
		return name, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (f *fakeDriver) DeallocateRepo(_ context.Context, name string) error {
	if f.onDeallocate != nil {
		f.onDeallocate()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.outstanding[name]; !ok {
		return fmt.Errorf("not an outstanding lease: %s", name)
	}
	delete(f.outstanding, name)
	f.deallocated++
	f.names <- name
	return nil
}

func (f *fakeDriver) Finalize(_ context.Context) error { return nil }
func (f *fakeDriver) Capacity() int                    { return cap(f.names) }

var _ install.Driver = (*fakeDriver)(nil)

func TestTagNames(t *testing.T) {
	names := tagNames([]*messages.PickleTag{{Name: "@foo"}, {Name: "@bar"}})
	assert.Equal(t, []string{"@foo", "@bar"}, names)
}

func TestResetScenarioWorld_ClearsSharedState(t *testing.T) {
	w := &world.World{
		PRNumber:                   99,
		DispatchAgent:              "dispatch",
		IssueNumber:                1,
		ArtifactDir:                "/tmp/x",
		ForkOwner:                  "org",
		ForkRepo:                   "repo-fork",
		ForkPRNumber:               42,
		ForkPRBranch:               "branch",
		ForkSCM:                    &panickingSCM{},
		URLHarnessRepoOwner:        "org",
		URLHarnessRepoName:         "harness-host",
		AllowedResourcesOverridden: true,
		AllowedResourcesOriginal:   []string{"https://example.com/"},
		AgentsOverridden:           true,
		AgentsOriginal:             []config.AgentEntry{{Name: "test", Source: "harness/test.yaml"}},
		GatewayConfigOverridden:    true,
		GatewayConfigOriginal:      []byte("runtime: dummy\n"),
		PlaybackEntries:            []runtime.PlaybackEntry{{Result: "triage/bug"}},
		PlaybackCommitted:          true,
		ConsumedHarnessRunIDs:      map[string]map[int]bool{"review": {10: true}},
		JiraPollCLIOutput:          "{\n  \"dispatches\": []\n}\n",
		JiraPollCLIExitCode:        1,
		JiraPollCLIOutputPath:      "/tmp/jira-poll-output.json",
		JiraPollerLog:              "WARNING: skipping event x for issue PROJ-1",
		MintProbe:                  &world.MintProbe{Forge: "github"},
		BotRoleProbe:               &world.BotRoleProbe{Forge: "github"},
		SandboxDNSPreflightFailed:  true,
	}
	w.RememberCommittedFile("org", "repo", ".fullsend/config.yaml", []byte("runtime: dummy\n"))
	resetScenarioWorld(w)
	assert.False(t, w.SandboxDNSPreflightFailed)
	assert.Nil(t, w.MintProbe)
	assert.Nil(t, w.BotRoleProbe)
	assert.Equal(t, "", w.JiraPollCLIOutput)
	assert.Equal(t, 0, w.JiraPollCLIExitCode)
	assert.Equal(t, "", w.JiraPollCLIOutputPath)
	assert.Equal(t, "", w.JiraPollerLog)
	assert.Equal(t, 0, w.PRNumber)
	assert.Equal(t, "", w.DispatchAgent)
	assert.Equal(t, 0, w.IssueNumber)
	assert.Equal(t, "", w.ArtifactDir)
	assert.False(t, w.ScenarioStart.IsZero())
	assert.Equal(t, "", w.ForkOwner)
	assert.Equal(t, "", w.ForkRepo)
	assert.Equal(t, 0, w.ForkPRNumber)
	assert.Equal(t, "", w.ForkPRBranch)
	assert.Nil(t, w.ForkSCM)
	assert.Equal(t, "", w.URLHarnessRepoOwner)
	assert.Equal(t, "", w.URLHarnessRepoName)
	assert.False(t, w.AllowedResourcesOverridden)
	assert.Nil(t, w.AllowedResourcesOriginal)
	assert.False(t, w.AgentsOverridden)
	assert.Nil(t, w.AgentsOriginal)
	_, remembered := w.CommittedFile("org", "repo", ".fullsend/config.yaml")
	assert.False(t, remembered)
	assert.False(t, w.GatewayConfigOverridden)
	assert.Nil(t, w.GatewayConfigOriginal)
	assert.Nil(t, w.PlaybackEntries)
	assert.False(t, w.PlaybackCommitted)
	assert.Nil(t, w.ConsumedHarnessRunIDs)
}

func TestSkipErrorForTagNames(t *testing.T) {
	w := &world.World{Config: env.RunnerConfig{InstallMode: "per-repo", SCM: "github"}}
	playbackWorld := &world.World{
		Config: env.RunnerConfig{InstallMode: "per-repo", SCM: "github"},
		Driver: install.NewPlaybackDriver(newFakeDriver(1)),
	}

	tests := []struct {
		name    string
		tags    []string
		wantErr error
		cfg     env.RunnerConfig
		world   *world.World
	}{
		{name: "no tags", tags: nil, wantErr: nil},
		{name: "skip per-repo on per-repo", tags: []string{"@skip:per-repo"}, wantErr: godog.ErrSkip},
		{name: "skip gitlab on github", tags: []string{"@skip:gitlab"}, wantErr: nil},
		{name: "skip gitlab on gitlab", tags: []string{"@skip:gitlab"}, wantErr: godog.ErrSkip, cfg: env.RunnerConfig{SCM: "gitlab"}},
		{name: "requires capability undeclared", tags: []string{"@requires:capability:applier-branch-namespace"}, wantErr: godog.ErrSkip},
		{name: "requires capability declared", tags: []string{"@requires:capability:applier-branch-namespace"}, wantErr: nil,
			cfg: env.RunnerConfig{InstallMode: "per-repo", SCM: "github", Capabilities: []string{"applier-branch-namespace"}}},
		{name: "requires capability other declared", tags: []string{"@requires:capability:applier-branch-namespace"}, wantErr: godog.ErrSkip,
			cfg: env.RunnerConfig{InstallMode: "per-repo", SCM: "github", Capabilities: []string{"something-else"}}},
		{name: "playback tag outside playback suite", tags: []string{"@playback"}, wantErr: godog.ErrSkip},
		{name: "playback tag inside playback suite", tags: []string{"@playback"}, wantErr: nil, world: playbackWorld},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ww := w
			switch {
			case tt.world != nil:
				ww = tt.world
			case tt.cfg.InstallMode != "" || tt.cfg.SCM != "":
				ww = &world.World{Config: tt.cfg}
			}
			err := SkipErrorForTagNames(tt.tags, ww)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestSkipErrorForTagNames_MalformedCapabilityTag(t *testing.T) {
	w := &world.World{Config: env.RunnerConfig{InstallMode: "per-repo", SCM: "github"}}
	err := SkipErrorForTagNames([]string{"@requires:capability:"}, w)
	require.Error(t, err)
	assert.NotErrorIs(t, err, godog.ErrSkip, "an empty capability name is a tag-authoring mistake, not a normal skip")
	assert.Contains(t, err.Error(), "needs a name")
}

// --- Before/After hook tests ---

func TestBeforeScenario_ClonesAndResetsWorld(t *testing.T) {
	template := &world.World{
		Org:         "test-org",
		RepoName:    "test-repo",
		IssueNumber: 42, // scenario field — should be zeroed by reset
	}

	ctx, err := beforeScenario(context.Background(), nil, template, "a scenario", "features/a.feature")
	require.NoError(t, err)

	w := world.FromContext(ctx)
	require.NotNil(t, w)
	assert.NotSame(t, template, w)
	assert.Equal(t, "test-org", w.Org)
	assert.Equal(t, "test-repo", w.RepoName)
	assert.Equal(t, 0, w.IssueNumber, "scenario fields should be zeroed")
	assert.False(t, w.ScenarioStart.IsZero(), "ScenarioStart should be set")
	assert.Equal(t, w.ScenarioStart, w.ScenarioBegin, "ScenarioBegin should be set")
	assert.Equal(t, "a scenario", w.ScenarioName)
	assert.Equal(t, "features/a.feature", w.ScenarioURI)
}

func TestBeforeScenario_NoPoolAcquire(t *testing.T) {
	driver := newFakeDriver(3)
	template := &world.World{Org: "test-org", Driver: driver}

	ctx, err := beforeScenario(context.Background(), nil, template, "a scenario", "features/a.feature")
	require.NoError(t, err)

	w := world.FromContext(ctx)
	require.NotNil(t, w)
	// Before hook no longer acquires a pool lease — that is done by
	// AllocateRepo in the step.
	assert.Empty(t, w.LeasedRepoName, "Before hook should not acquire a lease")
	assert.Equal(t, 0, driver.allocated, "driver should not be called in Before")
}

func TestBeforeScenario_NilDriver(t *testing.T) {
	template := &world.World{Org: "test-org"}

	ctx, err := beforeScenario(context.Background(), nil, template, "a scenario", "features/a.feature")
	require.NoError(t, err)

	w := world.FromContext(ctx)
	require.NotNil(t, w)
	assert.Empty(t, w.LeasedRepoName, "no driver → no leased name")
}

func TestBeforeScenario_PlaybackDriverGetsRepoHint(t *testing.T) {
	base := newFakeDriver(1)
	pd := install.NewPlaybackDriver(base)
	template := &world.World{Org: "test-org", Driver: pd}

	// SetRepoHint on PlaybackDriver is a no-op (pool repos have stable
	// names), so this only verifies that beforeScenario's type assertion
	// finds the PlaybackDriver and calls it without error.
	ctx, err := beforeScenario(context.Background(), nil, template, "A Playback Scenario", "features/a.feature")
	require.NoError(t, err)

	w := world.FromContext(ctx)
	require.NotNil(t, w)
	assert.True(t, w.IsPlaybackMode())
}

func TestAfterScenario_NilWorld(t *testing.T) {
	// When Before fails (e.g. tag skip), the After hook receives a context
	// with no World. It returns nil: godog keeps the scenario's own error
	// (here ErrSkip) as the result when the hook reports no error.
	origErr := godog.ErrSkip
	ctx := context.Background() // no World stored

	_, err := afterScenario(ctx, nil, origErr)
	assert.NoError(t, err, "the hook returns only its own error")
}

func TestAfterScenario_DeallocatesRepo(t *testing.T) {
	driver := newFakeDriver(1)

	name, err := driver.AllocateRepo(context.Background())
	require.NoError(t, err)

	w := &world.World{LeasedRepoName: name}
	ctx := world.WithWorld(context.Background(), w)

	_, err = afterScenario(ctx, driver, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, driver.deallocated)

	// The deallocated name should be available for re-allocation.
	got, err := driver.AllocateRepo(context.Background())
	require.NoError(t, err)
	assert.Equal(t, name, got)
}

func TestAfterScenario_DoubleDeallocateSurfacesError(t *testing.T) {
	driver := newFakeDriver(2)

	name, err := driver.AllocateRepo(context.Background())
	require.NoError(t, err)

	// Deallocate before After — simulates a double-release.
	require.NoError(t, driver.DeallocateRepo(context.Background(), name))

	w := &world.World{LeasedRepoName: name}
	ctx := world.WithWorld(context.Background(), w)

	// After should surface the deallocation error, not panic.
	_, err = afterScenario(ctx, driver, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "deallocating repo")
}

// TestAfterScenario_FailedScenarioWithCleanTeardownReturnsNil checks
// the #9469 contract: the hook does not echo the scenario's own error
// (godog would prefix it with "after scenario hook failed:" and make a
// step failure read as a teardown failure), yet the failure is still
// recorded and the repo still deallocated.
func TestAfterScenario_FailedScenarioWithCleanTeardownReturnsNil(t *testing.T) {
	driver := newFakeDriver(2)

	name, err := driver.AllocateRepo(context.Background())
	require.NoError(t, err)

	rec := &behaviourfail.Recorder{}
	w := &world.World{LeasedRepoName: name, ScenarioName: "step fails", Failures: rec}
	ctx := world.WithWorld(context.Background(), w)

	origErr := assert.AnError
	_, err = afterScenario(ctx, driver, origErr)
	assert.NoError(t, err, "a clean teardown returns no hook error")
	assert.Equal(t, 1, driver.deallocated)
	record := requireRecordedFailure(t, rec, behaviourfail.Scenario, "step fails")
	assert.Equal(t, origErr.Error(), record.Message, "the step failure is still recorded")
}

func TestAfterScenario_DeallocatesOnCleanupPanic(t *testing.T) {
	driver := newFakeDriver(1)

	name, err := driver.AllocateRepo(context.Background())
	require.NoError(t, err)

	// Build a World whose cleanup will panic: panickingSCM.CloseIssue
	// panics, and IssueNumber > 0 triggers that code path in
	// steps.CleanupScenario.
	w := &world.World{
		SCM:            &panickingSCM{},
		IssueNumber:    1,
		LeasedRepoName: name,
	}
	ctx := world.WithWorld(context.Background(), w)

	// afterScenario should panic (from CleanupScenario), but the
	// deferred DeallocateRepo must still run during stack unwinding.
	assert.Panics(t, func() {
		afterScenario(ctx, driver, nil) //nolint:errcheck // panic prevents return
	})

	// The deferred DeallocateRepo ran: the leased name is back in the
	// driver and can be re-allocated.
	got, err := driver.AllocateRepo(context.Background())
	require.NoError(t, err)
	assert.Equal(t, name, got, "deferred DeallocateRepo should have returned the name")
}

func TestAfterScenario_NoLeaseNoDeallocation(t *testing.T) {
	driver := newFakeDriver(2)

	// Scenario that never allocated a repo.
	w := &world.World{}
	ctx := world.WithWorld(context.Background(), w)

	_, err := afterScenario(ctx, driver, nil)
	require.NoError(t, err)
	assert.Equal(t, 0, driver.deallocated, "should not deallocate when no lease exists")
}

func TestAfterScenario_AllocateBlocksUntilDeallocate(t *testing.T) {
	driver := newFakeDriver(1)

	name, err := driver.AllocateRepo(context.Background())
	require.NoError(t, err)

	// Allocate with a short-timeout context should fail (pool exhausted).
	shortCtx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	_, err = driver.AllocateRepo(shortCtx)
	require.Error(t, err)

	// After deallocates the first name.
	w := &world.World{LeasedRepoName: name}
	ctx := world.WithWorld(context.Background(), w)
	_, err = afterScenario(ctx, driver, nil)
	require.NoError(t, err)

	// Now a second allocation should succeed.
	name2, err := driver.AllocateRepo(context.Background())
	require.NoError(t, err)
	assert.NotEmpty(t, name2)
}

// TestAfterScenario_FailedScenarioWritesFailureSummaryBeforeDeallocating
// checks that a failed scenario leaves a failure summary under
// BEHAVIOUR_ARTIFACT_DIR, written before the leased repo — and with it
// the run logs — is deallocated, even when no step resolved a run.
func TestAfterScenario_FailedScenarioWritesFailureSummaryBeforeDeallocating(t *testing.T) {
	artifactDir := t.TempDir()
	t.Setenv("BEHAVIOUR_ARTIFACT_DIR", artifactDir)

	driver := newFakeDriver(1)
	name, err := driver.AllocateRepo(context.Background())
	require.NoError(t, err)

	summaryAtDealloc := 0
	driver.onDeallocate = func() {
		matches, _ := filepath.Glob(filepath.Join(artifactDir, "debug-scenario-*", "failure-summary.txt"))
		summaryAtDealloc = len(matches)
	}

	w := &world.World{LeasedRepoName: name, ScenarioName: "times out"}
	ctx := world.WithWorld(context.Background(), w)

	origErr := fmt.Errorf("harness agent did not complete")
	_, err = afterScenario(ctx, driver, origErr)
	assert.NoError(t, err)
	assert.Equal(t, 1, summaryAtDealloc, "the failure summary must exist before the repo is deallocated")
}

// TestAfterScenario_DeallocationFailureWritesFailureSummary checks that a
// passing scenario whose deferred deallocation fails still leaves a failure
// summary naming the deallocation error.
func TestAfterScenario_DeallocationFailureWritesFailureSummary(t *testing.T) {
	artifactDir := t.TempDir()
	t.Setenv("BEHAVIOUR_ARTIFACT_DIR", artifactDir)

	driver := newFakeDriver(2)
	name, err := driver.AllocateRepo(context.Background())
	require.NoError(t, err)
	// Deallocate before After — the hook's own deallocation then fails.
	require.NoError(t, driver.DeallocateRepo(context.Background(), name))

	w := &world.World{LeasedRepoName: name, ScenarioName: "passes but leaks"}
	ctx := world.WithWorld(context.Background(), w)

	_, err = afterScenario(ctx, driver, nil)
	require.Error(t, err)

	matches, globErr := filepath.Glob(filepath.Join(artifactDir, "debug-scenario-*", "failure-summary.txt"))
	require.NoError(t, globErr)
	require.Len(t, matches, 1)
	data, readErr := os.ReadFile(matches[0])
	require.NoError(t, readErr)
	assert.Contains(t, string(data), "Scenario: passes but leaks")
	assert.Contains(t, string(data), "deallocating repo")
}

// TestAfterScenario_SkipAfterLeaseDeallocationFailureWritesSummary checks
// that a scenario skipped after it took a lease (godog.ErrSkip from a
// step) and whose deallocation then fails is treated like a passing one:
// the deallocation failure is returned, recorded and gets a failure
// summary, since the skip itself recorded nothing.
func TestAfterScenario_SkipAfterLeaseDeallocationFailureWritesSummary(t *testing.T) {
	artifactDir := t.TempDir()
	t.Setenv("BEHAVIOUR_ARTIFACT_DIR", artifactDir)

	driver := newFakeDriver(2)
	name, err := driver.AllocateRepo(context.Background())
	require.NoError(t, err)
	// Deallocate before After — the hook's own deallocation then fails.
	require.NoError(t, driver.DeallocateRepo(context.Background(), name))

	rec := &behaviourfail.Recorder{}
	w := &world.World{LeasedRepoName: name, ScenarioName: "skipped but leaks", Failures: rec}
	ctx := world.WithWorld(context.Background(), w)

	_, err = afterScenario(ctx, driver, godog.ErrSkip)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "deallocating repo")

	record := requireRecordedFailure(t, rec, behaviourfail.Scenario, "skipped but leaks")
	assert.Contains(t, record.Message, "deallocating repo")

	matches, globErr := filepath.Glob(filepath.Join(artifactDir, "debug-scenario-*", "failure-summary.txt"))
	require.NoError(t, globErr)
	require.Len(t, matches, 1)
	data, readErr := os.ReadFile(matches[0])
	require.NoError(t, readErr)
	assert.Contains(t, string(data), "Scenario: skipped but leaks")
	assert.Contains(t, string(data), "deallocating repo")
}

// TestAfterScenario_SkippedScenarioCleanTeardownRecordsNothing checks
// that a scenario skipped after it took a lease, whose deallocation
// succeeds, records no failure and writes no failure summary.
func TestAfterScenario_SkippedScenarioCleanTeardownRecordsNothing(t *testing.T) {
	artifactDir := t.TempDir()
	t.Setenv("BEHAVIOUR_ARTIFACT_DIR", artifactDir)

	driver := newFakeDriver(1)
	name, err := driver.AllocateRepo(context.Background())
	require.NoError(t, err)

	rec := &behaviourfail.Recorder{}
	w := &world.World{LeasedRepoName: name, ScenarioName: "skipped cleanly", Failures: rec}
	ctx := world.WithWorld(context.Background(), w)

	_, err = afterScenario(ctx, driver, godog.ErrSkip)
	require.NoError(t, err)

	assert.Empty(t, rec.Snapshot(), "a skip with a clean teardown is not a failure")
	assert.Equal(t, 1, driver.deallocated, "the lease is still returned")
	entries, err := os.ReadDir(artifactDir)
	require.NoError(t, err)
	assert.Empty(t, entries, "a skip with a clean teardown writes no failure summary")
}

// countingListerCI is a ci.Driver that lists no workflow runs and counts
// the listings; every other method panics (embedded nil interface).
type countingListerCI struct {
	ci.Driver
	mu    sync.Mutex
	lists int
}

func (c *countingListerCI) ListRecentRuns(context.Context, string, string, int) ([]forge.WorkflowRun, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lists++
	return nil, nil
}

// TestAfterScenario_NotDispatchedPlusDeallocationFailure checks that a
// scenario that failed because no workflow run was dispatched, and whose
// deallocation then fails, records both failures but collects failure
// logs once: the dispatch grace wait runs once, not again for the
// teardown failure. The context is already cancelled so the grace wait
// returns at once instead of sleeping.
func TestAfterScenario_NotDispatchedPlusDeallocationFailure(t *testing.T) {
	// The grace budget is process-global; start from a fresh one.
	steps.ResetDispatchGraceForTest(t)
	artifactDir := t.TempDir()
	t.Setenv("BEHAVIOUR_ARTIFACT_DIR", artifactDir)

	driver := newFakeDriver(2)
	name, err := driver.AllocateRepo(context.Background())
	require.NoError(t, err)
	// Deallocate before After — the hook's own deallocation then fails.
	require.NoError(t, driver.DeallocateRepo(context.Background(), name))

	rec := &behaviourfail.Recorder{}
	lister := &countingListerCI{}
	w := &world.World{
		LeasedRepoName: name, Org: "org", RepoName: name, CI: lister,
		ScenarioName: "never dispatched", Failures: rec,
	}
	ctx, cancel := context.WithCancel(world.WithWorld(context.Background(), w))
	cancel()

	scenarioErr := fmt.Errorf("waiting for issue-open workflow: %w",
		&ci.NotDispatchedError{WorkflowFile: "fullsend.yaml", Event: "issues"})
	_, err = afterScenario(ctx, driver, scenarioErr)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "deallocating repo")

	records := rec.Snapshot()
	require.Len(t, records, 2, "the step failure and the deallocation failure are both recorded")
	assert.Contains(t, records[0].Message, "was not dispatched")
	assert.Contains(t, records[1].Message, "deallocating repo")
	for _, r := range records {
		assert.Equal(t, behaviourfail.Scenario, r.Class)
	}

	matches, globErr := filepath.Glob(filepath.Join(artifactDir, "debug-scenario-*", "failure-summary.txt"))
	require.NoError(t, globErr)
	require.Len(t, matches, 1)
	data, readErr := os.ReadFile(matches[0])
	require.NoError(t, readErr)
	assert.Equal(t, 1, strings.Count(string(data), "Dispatch diagnostics:"), "the grace wait runs once")
	assert.Equal(t, 1, strings.Count(string(data), "the grace period was cut short"))
	assert.Equal(t, 2, lister.lists, "one dispatch listing and one failure-log listing, not repeated for the teardown failure")
}

// TestAfterScenario_FreshRepoNoRunRecordedAsInfrastructure checks that
// the hook records the error CollectFailureLogs returns (#9779): a
// not-dispatched failure whose workflow never ran in a repo installed
// fresh for the scenario is infrastructure, and the same failure on a
// repo that was not freshly installed stays scenario.
func TestAfterScenario_FreshRepoNoRunRecordedAsInfrastructure(t *testing.T) {
	for _, tc := range []struct {
		fresh bool
		want  behaviourfail.Class
	}{
		{fresh: true, want: behaviourfail.Infrastructure},
		{fresh: false, want: behaviourfail.Scenario},
	} {
		t.Run(fmt.Sprintf("fresh=%v", tc.fresh), func(t *testing.T) {
			// A full grace wait, kept short; the listing never has a run.
			steps.ResetDispatchGraceForTest(t, time.Millisecond)
			t.Setenv("BEHAVIOUR_ARTIFACT_DIR", t.TempDir())

			rec := &behaviourfail.Recorder{}
			var logs []string
			w := &world.World{
				LeasedRepoName: "test-repo-04", Org: "halfsend-18", RepoName: "test-repo-04",
				RepoFreshlyInstalled: tc.fresh, CI: &countingListerCI{},
				ScenarioName: "OWNERS approver is not authorized when not opted in",
				ScenarioURI:  "features/dispatch/owners-auth.feature",
				Failures:     rec, Logf: captureLogf(&logs),
			}
			ctx := world.WithWorld(context.Background(), w)

			scenarioErr := fmt.Errorf("waiting for issue-open workflow: %w",
				&ci.NotDispatchedError{WorkflowFile: "fullsend.yaml", Event: "issues"})
			_, err := afterScenario(ctx, nil, scenarioErr)
			require.NoError(t, err)

			record := requireRecordedFailure(t, rec, tc.want, w.ScenarioName)
			assert.Equal(t, "features/dispatch/owners-auth.feature", record.Feature)
			assert.Contains(t, record.Message, "was not dispatched")
			lines := failureClassLines(logs)
			require.Len(t, lines, 1)
			assert.Contains(t, lines[0], string(tc.want))
		})
	}
}

func TestAfterScenario_NoFailureSummaryForPassingOrSkippedScenario(t *testing.T) {
	artifactDir := t.TempDir()
	t.Setenv("BEHAVIOUR_ARTIFACT_DIR", artifactDir)

	for _, scenarioErr := range []error{nil, godog.ErrSkip} {
		w := &world.World{ScenarioName: "fine"}
		ctx := world.WithWorld(context.Background(), w)
		_, err := afterScenario(ctx, nil, scenarioErr)
		assert.NoError(t, err)
	}

	entries, err := os.ReadDir(artifactDir)
	require.NoError(t, err)
	assert.Empty(t, entries, "only failed scenarios write a failure summary")
}

// --- failure classification recording (afterScenario records every
// non-skip failure with its class; see recordScenarioFailure) ---

// captureLogf returns a World.Logf that appends formatted lines to logs.
func captureLogf(logs *[]string) func(string, ...any) {
	return func(format string, args ...any) {
		*logs = append(*logs, fmt.Sprintf(format, args...))
	}
}

// failureClassLines returns the labelled [failure-class] log lines.
func failureClassLines(logs []string) []string {
	var labelled []string
	for _, line := range logs {
		if strings.Contains(line, "[failure-class]") {
			labelled = append(labelled, line)
		}
	}
	return labelled
}

// requireRecordedFailure asserts the recorder holds exactly one failure
// record with the given class, the "scenario" source label, and the given
// scenario name, returning that record.
func requireRecordedFailure(t *testing.T, rec *behaviourfail.Recorder, class behaviourfail.Class, scenario string) behaviourfail.FailureRecord {
	t.Helper()
	records := rec.Snapshot()
	require.Len(t, records, 1)
	assert.Equal(t, class, records[0].Class)
	assert.Equal(t, "scenario", records[0].Source)
	assert.Equal(t, scenario, records[0].Scenario)
	return records[0]
}

// TestAfterScenario_RecordsRateLimitScenarioFailureAsInfrastructure
// checks that a scenario failing with a rate-limit error records exactly
// one infrastructure failure with the redacted error message, and logs
// one labelled line naming the scenario and its class.
func TestAfterScenario_RecordsRateLimitScenarioFailureAsInfrastructure(t *testing.T) {
	artifactDir := t.TempDir()
	t.Setenv("BEHAVIOUR_ARTIFACT_DIR", artifactDir)

	driver := newFakeDriver(1)
	name, err := driver.AllocateRepo(context.Background())
	require.NoError(t, err)

	rec := &behaviourfail.Recorder{}
	var logs []string
	w := &world.World{
		LeasedRepoName: name,
		ScenarioName:   "collaborator invite rate limited",
		Failures:       rec,
		Logf:           captureLogf(&logs),
	}
	ctx := world.WithWorld(context.Background(), w)

	scenarioErr := fmt.Errorf("add label: %w", &gh.APIError{
		StatusCode: http.StatusTooManyRequests,
		Message:    "too many requests",
	})
	_, err = afterScenario(ctx, driver, scenarioErr)
	assert.NoError(t, err)

	record := requireRecordedFailure(t, rec, behaviourfail.Infrastructure, "collaborator invite rate limited")
	assert.Contains(t, record.Message, "add label")
	assert.Contains(t, record.Message, "too many requests")

	lines := failureClassLines(logs)
	require.Len(t, lines, 1, "one labelled line per failed scenario")
	assert.Contains(t, lines[0], `"collaborator invite rate limited"`)
	assert.Contains(t, lines[0], "infrastructure")
}

// TestAfterScenario_RecordsAssertionScenarioFailureAsScenario checks
// that a scenario failing with a plain assertion error records exactly
// one scenario failure — the conservative default that keeps product
// regressions visible instead of retried.
func TestAfterScenario_RecordsAssertionScenarioFailureAsScenario(t *testing.T) {
	artifactDir := t.TempDir()
	t.Setenv("BEHAVIOUR_ARTIFACT_DIR", artifactDir)

	rec := &behaviourfail.Recorder{}
	var logs []string
	w := &world.World{
		ScenarioName: "issue gets labelled",
		Failures:     rec,
		Logf:         captureLogf(&logs),
	}
	ctx := world.WithWorld(context.Background(), w)

	scenarioErr := errors.New("issue 42 missing label")
	_, err := afterScenario(ctx, nil, scenarioErr)
	assert.NoError(t, err)

	record := requireRecordedFailure(t, rec, behaviourfail.Scenario, "issue gets labelled")
	assert.Equal(t, "issue 42 missing label", record.Message)

	lines := failureClassLines(logs)
	require.Len(t, lines, 1, "one labelled line per failed scenario")
	assert.Contains(t, lines[0], ": scenario")
}

// TestAfterScenario_SkippedScenarioRecordsNothing checks that a skipped
// scenario leaves the run's failure recorder untouched — skips are not
// failures.
func TestAfterScenario_SkippedScenarioRecordsNothing(t *testing.T) {
	artifactDir := t.TempDir()
	t.Setenv("BEHAVIOUR_ARTIFACT_DIR", artifactDir)

	rec := &behaviourfail.Recorder{}
	var logs []string
	w := &world.World{
		ScenarioName: "skipped by tag",
		Failures:     rec,
		Logf:         captureLogf(&logs),
	}
	ctx := world.WithWorld(context.Background(), w)

	_, err := afterScenario(ctx, nil, godog.ErrSkip)
	assert.NoError(t, err)

	assert.Nil(t, rec.Snapshot())
	infrastructure, scenario := rec.Counts()
	assert.Zero(t, infrastructure)
	assert.Zero(t, scenario)
	assert.Empty(t, failureClassLines(logs))
}

// TestAfterScenario_RecordsDeallocationFailureOnPassingScenario checks
// that the deferred deallocation failure which fails an otherwise
// passing scenario is recorded — same source label and scenario name as
// a scenario failure, with the deallocation origin in the message.
func TestAfterScenario_RecordsDeallocationFailureOnPassingScenario(t *testing.T) {
	artifactDir := t.TempDir()
	t.Setenv("BEHAVIOUR_ARTIFACT_DIR", artifactDir)

	driver := newFakeDriver(2)
	name, err := driver.AllocateRepo(context.Background())
	require.NoError(t, err)
	// Deallocate before After — the hook's own deallocation then fails.
	require.NoError(t, driver.DeallocateRepo(context.Background(), name))

	rec := &behaviourfail.Recorder{}
	var logs []string
	w := &world.World{
		LeasedRepoName: name,
		ScenarioName:   "passes but leaks",
		Failures:       rec,
		Logf:           captureLogf(&logs),
	}
	ctx := world.WithWorld(context.Background(), w)

	_, err = afterScenario(ctx, driver, nil)
	require.Error(t, err)

	record := requireRecordedFailure(t, rec, behaviourfail.Scenario, "passes but leaks")
	assert.Contains(t, record.Message, "deallocating repo")

	lines := failureClassLines(logs)
	require.Len(t, lines, 1, "one labelled line per failed scenario")
	assert.Contains(t, lines[0], ": scenario")
}

// TestAfterScenario_DeallocationFailureOnFailedScenarioRecordsBoth
// checks that when the scenario already failed, the deallocation error
// is still recorded beside it: the scenario error here is
// infrastructure-classified, so the scenario-classified teardown
// failure is what keeps the run non-retryable — an infrastructure
// retry cannot mask it (#8036's no-masking contract). The World
// carries no Logf, which also covers that recording works without a
// console logger.
func TestAfterScenario_DeallocationFailureOnFailedScenarioRecordsBoth(t *testing.T) {
	artifactDir := t.TempDir()
	t.Setenv("BEHAVIOUR_ARTIFACT_DIR", artifactDir)

	driver := newFakeDriver(2)
	name, err := driver.AllocateRepo(context.Background())
	require.NoError(t, err)
	// Deallocate before After — the hook's own deallocation fails too,
	// and both failures must be recorded.
	require.NoError(t, driver.DeallocateRepo(context.Background(), name))

	rec := &behaviourfail.Recorder{}
	w := &world.World{
		LeasedRepoName: name,
		ScenarioName:   "fails and leaks",
		Failures:       rec,
	}
	ctx := world.WithWorld(context.Background(), w)

	scenarioErr := fmt.Errorf("add label: %w", &gh.APIError{
		StatusCode: http.StatusTooManyRequests,
		Message:    "too many requests",
	})
	_, err = afterScenario(ctx, driver, scenarioErr)
	require.Error(t, err, "a teardown failure beside a step error is the hook's own error")
	assert.Contains(t, err.Error(), "deallocating repo")
	assert.NotContains(t, err.Error(), "too many requests", "the step error is not echoed back")

	records := rec.Snapshot()
	require.Len(t, records, 2, "the scenario failure and the teardown failure are both recorded")
	assert.Equal(t, behaviourfail.Infrastructure, records[0].Class)
	assert.Contains(t, records[0].Message, "add label")
	assert.Equal(t, behaviourfail.Scenario, records[1].Class)
	assert.Contains(t, records[1].Message, "deallocating repo")
}

// TestBeforeToAfter_MalformedCapabilityTagWritesFailureSummary checks that a
// scenario failed by Before-hook tag validation still leaves a failure
// summary: Before attaches a named World even though it returns an error, so
// the After hook does not return at its nil-World guard.
func TestBeforeToAfter_MalformedCapabilityTagWritesFailureSummary(t *testing.T) {
	artifactDir := t.TempDir()
	t.Setenv("BEHAVIOUR_ARTIFACT_DIR", artifactDir)

	template := &world.World{Config: env.RunnerConfig{InstallMode: "per-repo", SCM: "github"}}
	ctx, beforeErr := beforeScenario(context.Background(), []string{"@requires:capability:"}, template, "malformed tag scenario", "features/a.feature")
	require.Error(t, beforeErr)
	require.NotErrorIs(t, beforeErr, godog.ErrSkip)
	require.NotNil(t, world.FromContext(ctx), "the failed Before hook must still attach a World")

	_, err := afterScenario(ctx, nil, fmt.Errorf("before scenario hook failed: %w", beforeErr))
	require.NoError(t, err)

	matches, globErr := filepath.Glob(filepath.Join(artifactDir, "debug-scenario-*", "failure-summary.txt"))
	require.NoError(t, globErr)
	require.Len(t, matches, 1)
	data, readErr := os.ReadFile(matches[0])
	require.NoError(t, readErr)
	assert.Contains(t, string(data), "Scenario: malformed tag scenario")
	assert.Contains(t, string(data), "needs a name")
}

// TestBeforeScenario_SkipDoesNotAttachWorld checks a normal tag skip keeps
// returning ErrSkip without a World, so the After hook does nothing for it.
func TestBeforeScenario_SkipDoesNotAttachWorld(t *testing.T) {
	template := &world.World{Config: env.RunnerConfig{InstallMode: "per-repo", SCM: "github"}}
	ctx, err := beforeScenario(context.Background(), []string{"@skip:per-repo"}, template, "skipped", "features/a.feature")
	require.ErrorIs(t, err, godog.ErrSkip)
	assert.Nil(t, world.FromContext(ctx))
}

// fakeLeaseDriver is a fakeDriver that also leases by (org, repo).
type fakeLeaseDriver struct {
	*fakeDriver
	released []string
	err      error
}

func (f *fakeLeaseDriver) AllocateLease(ctx context.Context) (install.RepoLease, error) {
	name, err := f.AllocateRepo(ctx)
	return install.RepoLease{Org: "halfsend-05", Repo: name}, err
}

func (f *fakeLeaseDriver) DeallocateLease(_ context.Context, org, repo string) error {
	f.released = append(f.released, org+"/"+repo)
	return f.err
}

func TestAfterScenario_DeallocatesLeaseWithItsOrg(t *testing.T) {
	driver := &fakeLeaseDriver{fakeDriver: newFakeDriver(1)}
	w := &world.World{LeasedRepoName: "test-repo-01", LeasedRepoOrg: "halfsend-05", Org: "halfsend-05"}
	ctx := world.WithWorld(context.Background(), w)

	_, err := afterScenario(ctx, driver, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"halfsend-05/test-repo-01"}, driver.released)
	assert.Zero(t, driver.deallocated, "a lease is released by org and repo, not by name")

	driver.err = errors.New("release failed")
	_, err = afterScenario(ctx, driver, nil)
	require.ErrorContains(t, err, "deallocating repo: release failed")
}

func TestResetScenarioWorld_ClearsLease(t *testing.T) {
	w := &world.World{LeasedRepoName: "test-repo-01", LeasedRepoOrg: "halfsend-02", MintURL: "https://mint", RepoFreshlyInstalled: true}
	w.LeaseOwned = func(context.Context) (bool, error) { return true, nil }
	resetScenarioWorld(w)
	assert.Nil(t, w.LeaseOwned)
	assert.Empty(t, w.LeasedRepoName)
	assert.Empty(t, w.LeasedRepoOrg)
	assert.Empty(t, w.MintURL)
	assert.False(t, w.RepoFreshlyInstalled)
}

// recordingSCM records every mutation scenario cleanup makes. The other
// scm.Driver methods come from panickingSCM and are no-ops.
type recordingSCM struct {
	panickingSCM
	mutations []string
}

func (r *recordingSCM) CloseIssue(_ context.Context, owner, repo string, n int) error {
	r.mutations = append(r.mutations, fmt.Sprintf("close %s/%s#%d", owner, repo, n))
	return nil
}

func (r *recordingSCM) DeleteBranch(_ context.Context, owner, repo, branch string) error {
	r.mutations = append(r.mutations, fmt.Sprintf("delete-branch %s/%s:%s", owner, repo, branch))
	return nil
}

func (r *recordingSCM) DeleteRepo(_ context.Context, owner, repo string) error {
	r.mutations = append(r.mutations, fmt.Sprintf("delete-repo %s/%s", owner, repo))
	return nil
}

func (r *recordingSCM) CommitFile(_ context.Context, owner, repo, path, _ string, _ []byte) error {
	r.mutations = append(r.mutations, fmt.Sprintf("commit %s/%s:%s", owner, repo, path))
	return nil
}

// verifyingLeaseDriver is a fakeLeaseDriver that also verifies lease
// ownership: the slot belongs to whichever holder is currently set.
type verifyingLeaseDriver struct {
	*fakeLeaseDriver
	holder string
	err    error
}

func (v *verifyingLeaseDriver) StillOwnsLease(_ context.Context, org, repo string) (bool, error) {
	if v.err != nil {
		return false, v.err
	}
	return v.holder == org+"/"+repo+"#scenario", nil
}

func leasedWorldWithResources(scm *recordingSCM) *world.World {
	return &world.World{
		LeasedRepoName: "test-repo-01", LeasedRepoOrg: "halfsend-05",
		Org: "halfsend-05", RepoOwner: "halfsend-05", RepoName: "test-repo-01",
		SCM:         scm,
		IssueNumber: 7, CreatedBranches: []string{"agent/7-fix"},
		ForkOwner: "halfsend-05", ForkRepo: "test-repo-01-fork",
	}
}

func TestAfterScenario_ReplacementHolder_CleanupSkippedAndOldLeaseReleased(t *testing.T) {
	scm := &recordingSCM{}
	driver := &verifyingLeaseDriver{fakeLeaseDriver: &fakeLeaseDriver{fakeDriver: newFakeDriver(1)}}
	w := leasedWorldWithResources(scm)
	ctx := world.WithWorld(context.Background(), w)

	// Another holder replaced the slot before the After hook.
	driver.holder = "halfsend-05/test-repo-01#replacement"

	_, err := afterScenario(ctx, driver, nil)
	require.NoError(t, err)
	assert.Empty(t, scm.mutations, "cleanup must not touch the replacement holder's resources")
	assert.Equal(t, []string{"halfsend-05/test-repo-01"}, driver.released,
		"this scenario's old lease is still released, by the driver's own ownership-checked release")
}

func TestAfterScenario_OwnedLease_CleansUpBeforeRelease(t *testing.T) {
	scm := &recordingSCM{}
	driver := &verifyingLeaseDriver{
		fakeLeaseDriver: &fakeLeaseDriver{fakeDriver: newFakeDriver(1)},
		holder:          "halfsend-05/test-repo-01#scenario",
	}
	w := leasedWorldWithResources(scm)
	ctx := world.WithWorld(context.Background(), w)

	_, err := afterScenario(ctx, driver, nil)
	require.NoError(t, err)
	assert.Contains(t, scm.mutations, "close halfsend-05/test-repo-01#7")
	assert.Contains(t, scm.mutations, "delete-branch halfsend-05/test-repo-01:agent/7-fix")
	assert.Contains(t, scm.mutations, "delete-repo halfsend-05/test-repo-01-fork")
	assert.Equal(t, []string{"halfsend-05/test-repo-01"}, driver.released)
}

func TestAfterScenario_UnverifiableLease_FailsClosedButStillReleases(t *testing.T) {
	scm := &recordingSCM{}
	driver := &verifyingLeaseDriver{
		fakeLeaseDriver: &fakeLeaseDriver{fakeDriver: newFakeDriver(1)},
		err:             errors.New("lookup unavailable"),
	}
	w := leasedWorldWithResources(scm)
	ctx := world.WithWorld(context.Background(), w)

	_, err := afterScenario(ctx, driver, nil)
	require.NoError(t, err)
	assert.Empty(t, scm.mutations)
	assert.Equal(t, []string{"halfsend-05/test-repo-01"}, driver.released)
}

func TestAfterScenario_LeaseDriverWithoutVerifier_FailsClosed(t *testing.T) {
	scm := &recordingSCM{}
	driver := &fakeLeaseDriver{fakeDriver: newFakeDriver(1)}
	w := leasedWorldWithResources(scm)
	ctx := world.WithWorld(context.Background(), w)

	_, err := afterScenario(ctx, driver, nil)
	require.NoError(t, err)
	assert.Empty(t, scm.mutations, "a cross-org lease that cannot be verified is not cleaned up by name")
	assert.Equal(t, []string{"halfsend-05/test-repo-01"}, driver.released)
}

func TestAfterScenario_NameOnlyLease_CleansUpUnguarded(t *testing.T) {
	scm := &recordingSCM{}
	driver := newFakeDriver(1)
	name, err := driver.AllocateRepo(context.Background())
	require.NoError(t, err)
	w := leasedWorldWithResources(scm)
	w.LeasedRepoOrg = ""
	w.LeasedRepoName, w.RepoName = name, name
	ctx := world.WithWorld(context.Background(), w)

	_, err = afterScenario(ctx, driver, nil)
	require.NoError(t, err)
	assert.Contains(t, scm.mutations, "close halfsend-05/test-repo-01#7")
	assert.Nil(t, w.LeaseOwned, "a name-only lease has no shared slot to lose")
}

func TestLeaseOwnership(t *testing.T) {
	ctx := context.Background()
	assert.Nil(t, steps.LeaseOwnership(&verifyingLeaseDriver{fakeLeaseDriver: &fakeLeaseDriver{fakeDriver: newFakeDriver(1)}}, "", "test-repo-01"))

	v := &verifyingLeaseDriver{
		fakeLeaseDriver: &fakeLeaseDriver{fakeDriver: newFakeDriver(1)},
		holder:          "o/r#scenario",
	}
	owns, err := steps.LeaseOwnership(v, "o", "r")(ctx)
	require.NoError(t, err)
	assert.True(t, owns)
	v.holder = "o/r#other"
	owns, err = steps.LeaseOwnership(v, "o", "r")(ctx)
	require.NoError(t, err)
	assert.False(t, owns)

	owns, err = steps.LeaseOwnership(&fakeLeaseDriver{fakeDriver: newFakeDriver(1)}, "o", "r")(ctx)
	require.ErrorContains(t, err, "cannot verify lease ownership of o/r")
	assert.False(t, owns)
}

// TestRecordScenarioFailure_RedactsWorldTokenWithoutPriorRegistration
// pins the recording site's redaction ordering (PR #8801 review): the
// scenario failure's message is redacted with the World's credential
// literals registered first, so an opaque token that no pattern
// recognizes is masked even in the very first failure the process
// records, before any debug-log collection has run.
func TestRecordScenarioFailure_RedactsWorldTokenWithoutPriorRegistration(t *testing.T) {
	token := "opaquescefirstrecording4c8d1e6f"
	rec := &behaviourfail.Recorder{}
	w := &world.World{
		Token:        token,
		ScenarioName: "first recorded failure",
		Failures:     rec,
	}

	recordScenarioFailure(w, fmt.Errorf("step failed with token %s", token))

	record := requireRecordedFailure(t, rec, behaviourfail.Scenario, "first recorded failure")
	assert.NotContains(t, record.Message, token,
		"the opaque token must be masked by registration, not by pattern luck")
	assert.Contains(t, record.Message, "step failed with token")
}

// TestRecordScenarioFailure_RedactsScenarioName pins that the report's
// scenario field gets the same redaction as its message: the report writer
// serializes both as recorded.
func TestRecordScenarioFailure_RedactsScenarioName(t *testing.T) {
	token := "opaquescenarioname7b2e9a1c"
	rec := &behaviourfail.Recorder{}
	w := &world.World{
		Token:        token,
		ScenarioName: "scenario using " + token,
		Failures:     rec,
	}

	recordScenarioFailure(w, errors.New("step failed"))

	snapshot := rec.Snapshot()
	require.Len(t, snapshot, 1)
	assert.NotContains(t, snapshot[0].Scenario, token)
	assert.Contains(t, snapshot[0].Scenario, "scenario using")
}

// TestRecordScenarioFailure_RecordsFeatureFile pins that a scenario
// failure carries its feature file, which a retried run uses to rerun
// only the failed scenarios.
func TestRecordScenarioFailure_RecordsFeatureFile(t *testing.T) {
	rec := &behaviourfail.Recorder{}
	w := &world.World{
		ScenarioName: "labels the issue",
		ScenarioURI:  "features/triage/labels.feature",
		Failures:     rec,
	}

	recordScenarioFailure(w, errors.New("step failed"))

	record := requireRecordedFailure(t, rec, behaviourfail.Scenario, "labels the issue")
	assert.Equal(t, "features/triage/labels.feature", record.Feature)
}

func TestFeatureFile(t *testing.T) {
	assert.Equal(t, "features/a.feature", featureFile("features/a.feature"))
	assert.Equal(t, "features/a.feature", featureFile("features/a.feature:12"))
	assert.Equal(t, "features/a.feature:", featureFile("features/a.feature:"))
	assert.Equal(t, "c:features/a.feature", featureFile("c:features/a.feature"))
}
