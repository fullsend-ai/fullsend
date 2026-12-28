package cli

import (
	"bytes"
	"context"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/runtime"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// A credential refresh that already saw the sandbox up is still polling it
// when the replacement starts. The replacement must wait for that hand-off
// to finish before it deletes the sandbox: a read of a deleted sandbox
// would stop the refresher for good (#10474).
func TestReplaceRunSandbox_WaitsForInFlightJiraRefresh(t *testing.T) {
	stubJiraProvider(t, time.Hour, nil)
	var calls []string
	useFakeSandboxLifecycle(t, &calls, nil)
	var got []any
	useFakeReplaceSandboxCreate(t, &got)

	prevSeed := seedJiraTokenFileFn
	t.Cleanup(func() { seedJiraTokenFileFn = prevSeed })
	seedJiraTokenFileFn = func(context.Context, jiraProviderHandle, *ui.Printer) error { return nil }

	// The refresh is paused inside its hand-off, after its readiness check.
	var handOffDone, deletedAfterHandOff atomic.Bool
	inHandOff, release := make(chan struct{}), make(chan struct{})
	prevReseed := reseedJiraFn
	t.Cleanup(func() { reseedJiraFn = prevReseed })
	reseedJiraFn = func(context.Context, string, string, runtime.CredentialSeed, string, *seedGenerations, []string, *ui.Printer) (string, error) {
		close(inHandOff)
		<-release
		handOffDone.Store(true)
		return ph("v2_JIRA_TOKEN"), nil
	}
	origDelete := deleteSandboxFn
	t.Cleanup(func() { deleteSandboxFn = origDelete })
	deleteSandboxFn = func(string) error {
		deletedAfterHandOff.Store(handOffDone.Load())
		return nil
	}

	up := &atomic.Bool{}
	up.Store(true)
	h := jiraProviderHandle{name: "jira-abc", sandbox: "fs-x", creds: testJiraCreds(), sandboxUp: up, state: &jiraSeedState{placeholder: ph("v1_JIRA_TOKEN")}, unrecorded: &seedGenerations{}}

	refreshed := make(chan error, 1)
	go func() {
		_, err := refreshJiraProvider(context.Background(), h, time.Minute, ui.New(io.Discard))
		refreshed <- err
	}()
	<-inHandOff

	r := newRunSandboxReplacement(context.Background(), "fs-x", nil, "img", "", 0, nil, nil, []jiraProviderHandle{h}, ui.New(&bytes.Buffer{}))
	replaced := make(chan error, 1)
	go func() { replaced <- replaceRunSandbox("fs-x", "", 1, r, ui.New(&bytes.Buffer{})) }()

	// Give a replacement that does not wait the chance to delete first.
	time.Sleep(50 * time.Millisecond)
	close(release)

	require.NoError(t, <-refreshed)
	require.NoError(t, <-replaced)
	assert.True(t, deletedAfterHandOff.Load(), "the sandbox was deleted while a refresh was still handing off to it")
	assert.True(t, up.Load(), "the Jira token file is seeded again after the replacement")
}

// The OpenAI and gateway refreshers hold their handle's refreshMu for a
// whole refresh. A replacement waits for it, and a refresh that starts
// during the replacement waits for the new sandbox.
func TestReplaceRunSandbox_WaitsForRefreshLocks(t *testing.T) {
	var calls []string
	useFakeSandboxLifecycle(t, &calls, nil)
	var got []any
	useFakeReplaceSandboxCreate(t, &got)

	oUp, gUp := &atomic.Bool{}, &atomic.Bool{}
	oUp.Store(true)
	gUp.Store(true)
	oh := openAIProviderHandle{sandboxUp: oUp, refreshMu: &sync.Mutex{}}
	gh := gatewayProviderHandle{sandboxUp: gUp, refreshMu: &sync.Mutex{}}
	r := newRunSandboxReplacement(context.Background(), "sb", nil, "img", "", 0,
		[]openAIProviderHandle{oh}, []gatewayProviderHandle{gh}, nil, ui.New(&bytes.Buffer{}))

	unlockRefresh := lockRefresh(gh.refreshMu) // a refresh in flight
	replaced := make(chan error, 1)
	go func() { replaced <- replaceRunSandbox("sb", "", 1, r, ui.New(&bytes.Buffer{})) }()

	time.Sleep(50 * time.Millisecond)
	assert.True(t, gUp.Load(), "nothing changes while a refresh is in flight")
	select {
	case err := <-replaced:
		t.Fatalf("the replacement did not wait for the in-flight refresh (err %v)", err)
	default:
	}
	unlockRefresh()
	require.NoError(t, <-replaced)
	assert.Equal(t, []string{"logs sb ", "delete sb"}, calls)

	// Every lock is free again once the replacement is done.
	for _, mu := range []*sync.Mutex{oh.refreshMu, gh.refreshMu} {
		require.True(t, mu.TryLock(), "the replacement left a refresh lock held")
		mu.Unlock()
	}
	assert.True(t, oUp.Load())
	assert.True(t, gUp.Load())
}

func TestReplaceRunSandbox_ReleasesRefreshLocksOnFailure(t *testing.T) {
	var calls []string
	useFakeSandboxLifecycle(t, &calls, assert.AnError)
	mu := &sync.Mutex{}
	err := replaceRunSandbox("sb", "", 1, sandboxReplacement{
		create:       func() error { return nil },
		refreshLocks: []*sync.Mutex{mu},
	}, ui.New(&bytes.Buffer{}))
	require.Error(t, err)
	require.True(t, mu.TryLock(), "a failed replacement left a refresh lock held")
	mu.Unlock()
}

func TestSandboxRefreshLocks(t *testing.T) {
	o, g := &sync.Mutex{}, &sync.Mutex{}
	js := &jiraSeedState{}
	locks := sandboxRefreshLocks(
		[]openAIProviderHandle{{refreshMu: o}, {}},
		[]gatewayProviderHandle{{refreshMu: g}},
		[]jiraProviderHandle{{state: js}, {}},
	)
	assert.Equal(t, []*sync.Mutex{o, g, &js.rotateMu}, locks)
	assert.Empty(t, sandboxRefreshLocks(nil, nil, nil))
}

func TestLockRefresh_NilIsNoop(t *testing.T) {
	lockRefresh(nil)()
	mu := &sync.Mutex{}
	unlock := lockRefresh(mu)
	assert.False(t, mu.TryLock())
	unlock()
	assert.True(t, mu.TryLock())
}

// The re-seed runs under the rotation lock the replacement already holds,
// so a rotation queued during the replacement cannot slip in between the
// new sandbox and its token file.
func TestReplaceRunSandbox_ReseedsJiraUnderRotationLock(t *testing.T) {
	var calls []string
	useFakeSandboxLifecycle(t, &calls, nil)
	var got []any
	useFakeReplaceSandboxCreate(t, &got)

	h := jiraProviderHandle{name: "jira-abc", sandbox: "sb", sandboxUp: &atomic.Bool{}, state: &jiraSeedState{}, unrecorded: &seedGenerations{}}
	prevSeed := seedJiraTokenFileFn
	t.Cleanup(func() { seedJiraTokenFileFn = prevSeed })
	var heldDuringSeed bool
	seedJiraTokenFileFn = func(context.Context, jiraProviderHandle, *ui.Printer) error {
		heldDuringSeed = !h.state.rotateMu.TryLock()
		return nil
	}

	r := newRunSandboxReplacement(context.Background(), "sb", nil, "img", "", 0, nil, nil, []jiraProviderHandle{h}, ui.New(&bytes.Buffer{}))
	require.NoError(t, replaceRunSandbox("sb", "", 1, r, ui.New(&bytes.Buffer{})))
	assert.True(t, heldDuringSeed, "the Jira re-seed must run with the rotation lock held")
	assert.True(t, h.sandboxUp.Load())
	require.True(t, h.state.rotateMu.TryLock(), "the replacement left the rotation lock held")
	h.state.rotateMu.Unlock()
}
