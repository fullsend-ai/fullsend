package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeCreateContextOpenshell installs a fake openshell that logs each
// subcommand, fails "create", reports the sandbox as missing on "get" when
// getScript is empty (or runs getScript), and fails "delete" when deleteFails.
func writeCreateContextOpenshell(t *testing.T, getScript string, deleteFails bool) string {
	t.Helper()
	dir := t.TempDir()
	callsFile := filepath.Join(dir, "calls.log")
	deleteExit := "0"
	if deleteFails {
		deleteExit = "1"
	}
	if getScript == "" {
		getScript = `echo "Error: sandbox not found" >&2; exit 1`
	}
	script := `#!/bin/sh
echo "$2" >> ` + callsFile + `
case "$2" in
  create) echo "create failed" >&2; exit 1 ;;
  get) ` + getScript + ` ;;
  delete) echo "delete refused" >&2; exit ` + deleteExit + ` ;;
esac
exit 0
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", dir)

	orig := RetrySleepFn
	RetrySleepFn = func(time.Duration) {}
	t.Cleanup(func() { RetrySleepFn = orig })
	return callsFile
}

func TestCreateWithRetryContext_ReportsCleanupFailure(t *testing.T) {
	writeCreateContextOpenshell(t, "", true)

	err := CreateWithRetryContext(context.Background(), "test-sandbox", nil, "", "", 1, 5*time.Second, false)

	require.Error(t, err)
	assert.ErrorIs(t, err, ErrCleanupFailed, "a sandbox that could not be deleted is reported")
	assert.Contains(t, err.Error(), "test-sandbox")
	assert.Contains(t, err.Error(), "sandbox creation failed after 1 attempts")
}

func TestCreateWithRetryContext_CleanupSuccessIsNotAnError(t *testing.T) {
	writeCreateContextOpenshell(t, "", false)

	err := CreateWithRetryContext(context.Background(), "test-sandbox", nil, "", "", 1, 5*time.Second, false)

	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrCleanupFailed)
}

func TestCreateWithRetryContext_CanceledStopsRetriesButStillDeletes(t *testing.T) {
	callsFile := writeCreateContextOpenshell(t, "", false)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := CreateWithRetryContext(ctx, "test-sandbox", nil, "", "", 3, 5*time.Second, false)

	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	data, readErr := os.ReadFile(callsFile)
	require.NoError(t, readErr)
	assert.Equal(t, 1, strings.Count(string(data), "delete\n"), "the failed sandbox is still deleted")
	assert.NotContains(t, string(data), "create\ncreate", "no further attempt after cancellation")
}

func TestCreateWithRetryContext_CancelStopsReadinessPolling(t *testing.T) {
	// create succeeds and get reports a sandbox that never becomes ready.
	dir := t.TempDir()
	script := `#!/bin/sh
case "$2" in
  get) echo "Phase: Provisioning" ;;
esac
exit 0
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", dir)

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)

	start := time.Now()
	err := CreateWithRetryContext(ctx, "test-sandbox", nil, "", "", 1, time.Minute, false)

	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Less(t, time.Since(start), 20*time.Second, "cancellation must not wait for the ready timeout")
}

func TestCreateWithRetryContext_CancelStopsBackoff(t *testing.T) {
	callsFile := writeCreateContextOpenshell(t, "", false)
	release := make(chan struct{})
	entered := make(chan struct{})
	exited := make(chan struct{})
	RetrySleepFn = func(time.Duration) {
		defer close(exited)
		close(entered)
		<-release
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- CreateWithRetryContext(ctx, "test-sandbox", nil, "", "", 3, 5*time.Second, false)
	}()

	// Cancel only once the backoff is in progress, so the test does not
	// depend on timing.
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("retry backoff never started")
	}
	cancel()

	select {
	case err := <-done:
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(10 * time.Second):
		t.Fatal("cancellation did not interrupt the retry backoff")
	}

	// Let the hook return and wait for it, so no goroutine outlives the test
	// or reads RetrySleepFn after the helper's cleanup restores it.
	close(release)
	<-exited

	data, readErr := os.ReadFile(callsFile)
	require.NoError(t, readErr)
	assert.Equal(t, 1, strings.Count(string(data), "create\n"), "no attempt after cancellation")
}

func TestCreateWithRetryContext_CancelStopsDefaultBackoff(t *testing.T) {
	callsFile := writeCreateContextOpenshell(t, "", false)
	RetrySleepFn = nil // use the real, cancellable timer

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)

	start := time.Now()
	err := CreateWithRetryContext(ctx, "test-sandbox", nil, "", "", 3, 5*time.Second, false)

	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Less(t, time.Since(start), retryInitialBackoff-time.Second, "cancellation must not wait out the backoff")
	data, readErr := os.ReadFile(callsFile)
	require.NoError(t, readErr)
	assert.Equal(t, 1, strings.Count(string(data), "create\n"), "no attempt after cancellation")
}

// setCreateDeadlines shortens the create-command and readiness-context
// deadlines for one test.
func setCreateDeadlines(t *testing.T, createCmd, buffer time.Duration) {
	t.Helper()
	origCreate, origBuffer := createCommandTimeout, readyCtxBuffer
	createCommandTimeout, readyCtxBuffer = createCmd, buffer
	t.Cleanup(func() { createCommandTimeout, readyCtxBuffer = origCreate, origBuffer })
}

// writeSlowCreateOpenshell installs a fake openshell whose create runs
// createScript, whose get reports Ready, and which logs create, get and
// delete calls.
func writeSlowCreateOpenshell(t *testing.T, createScript string) string {
	t.Helper()
	dir := t.TempDir()
	callsFile := filepath.Join(dir, "calls.log")
	script := `#!/bin/sh
case "$2" in
  create) echo create >> ` + callsFile + `; ` + createScript + ` ;;
  get) echo get >> ` + callsFile + `; echo "Phase: Ready" ;;
  delete) echo delete >> ` + callsFile + ` ;;
esac
exit 0
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	orig := RetrySleepFn
	RetrySleepFn = func(time.Duration) {}
	t.Cleanup(func() { RetrySleepFn = orig })
	return callsFile
}

// A create call that outlasts timeout+readyCtxBuffer is not killed by the
// ready timeout, and the sandbox reaches Ready without a retry (#10208).
func TestCreateWithRetryContext_SlowCreateReachesReadyWithoutRetry(t *testing.T) {
	callsFile := writeSlowCreateOpenshell(t, "sleep 2")
	setCreateDeadlines(t, time.Minute, 100*time.Millisecond)

	err := CreateWithRetryContext(context.Background(), "test-sandbox", nil, "", "", 3, 500*time.Millisecond, false)

	require.NoError(t, err)
	data, readErr := os.ReadFile(callsFile)
	require.NoError(t, readErr)
	assert.Equal(t, 1, strings.Count(string(data), "create\n"), "no retry")
	assert.NotContains(t, string(data), "delete")
}

// When the create call is killed at its own deadline but the sandbox
// exists, the existence check and the readiness polling run on a fresh
// context and reach Ready.
func TestCreateWithRetryContext_KilledCreatePollsOnFreshContext(t *testing.T) {
	callsFile := writeSlowCreateOpenshell(t, "exec sleep 30")
	setCreateDeadlines(t, 300*time.Millisecond, readyCtxBuffer)

	start := time.Now()
	err := CreateWithRetryContext(context.Background(), "test-sandbox", nil, "", "", 3, 5*time.Second, false)

	require.NoError(t, err)
	assert.Less(t, time.Since(start), 20*time.Second, "the create call is bounded by its own deadline")
	data, readErr := os.ReadFile(callsFile)
	require.NoError(t, readErr)
	assert.Equal(t, 1, strings.Count(string(data), "create\n"), "no retry")
	assert.NotContains(t, string(data), "delete")
}

// When the failed sandbox cannot be deleted because a driver operation is
// still pending, the next attempt waits for the existing sandbox instead of
// creating it again under the same name ("already exists").
func TestCreateWithRetryContext_BlockedDeleteWaitsForExistingSandbox(t *testing.T) {
	dir := t.TempDir()
	callsFile := filepath.Join(dir, "calls.log")
	countFile := filepath.Join(dir, "get.count")
	// get reports Provisioning for the first attempt's poll and the
	// existence check, then Ready.
	script := `#!/bin/sh
case "$2" in
  create)
    echo create >> ` + callsFile + `
    if [ -f ` + countFile + ` ]; then echo "Error: sandbox 'test-sandbox' already exists" >&2; exit 1; fi
    ;;
  get)
    echo get >> ` + callsFile + `
    n=$(cat ` + countFile + ` 2>/dev/null || echo 0); n=$((n+1)); echo $n > ` + countFile + `
    if [ "$n" -le 2 ]; then echo "Phase: Provisioning"; else echo "Phase: Ready"; fi
    ;;
  delete)
    echo delete >> ` + callsFile + `
    echo "previous driver operation is still pending; retry and deletion are blocked" >&2
    exit 1
    ;;
esac
exit 0
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	orig := RetrySleepFn
	RetrySleepFn = func(time.Duration) {}
	t.Cleanup(func() { RetrySleepFn = orig })

	err := CreateWithRetryContext(context.Background(), "test-sandbox", nil, "", "", 3, 500*time.Millisecond, false)

	require.NoError(t, err)
	data, readErr := os.ReadFile(callsFile)
	require.NoError(t, readErr)
	assert.Equal(t, 1, strings.Count(string(data), "create\n"), "no second create under the same name")
	assert.Equal(t, 1, strings.Count(string(data), "delete\n"))
}

// When the failed sandbox cannot be deleted and the existence check after the
// cleanup fails transiently, existence is unknown: the next attempt keeps
// waiting for the sandbox instead of creating it again.
func TestCreateWithRetryContext_UnknownExistenceAfterBlockedDeleteDoesNotRecreate(t *testing.T) {
	dir := t.TempDir()
	callsFile := filepath.Join(dir, "calls.log")
	countFile := filepath.Join(dir, "get.count")
	// The fake create succeeds, so there is no initial existence check. get:
	// call 1 (the only readiness poll of the first attempt) reports
	// Provisioning, call 2 (the check after the failed cleanup) fails with a
	// gateway connection error, later calls (the adopted wait) report Ready.
	script := `#!/bin/sh
case "$2" in
  create)
    echo create >> ` + callsFile + `
    if [ -f ` + countFile + ` ]; then echo "Error: sandbox 'test-sandbox' already exists" >&2; exit 1; fi
    ;;
  get)
    echo get >> ` + callsFile + `
    n=$(cat ` + countFile + ` 2>/dev/null || echo 0); n=$((n+1)); echo $n > ` + countFile + `
    if [ "$n" -eq 1 ]; then echo "Phase: Provisioning"
    elif [ "$n" -eq 2 ]; then echo "Error: transport error: connection refused" >&2; exit 1
    else echo "Phase: Ready"; fi
    ;;
  delete)
    echo delete >> ` + callsFile + `
    echo "previous driver operation is still pending; retry and deletion are blocked" >&2
    exit 1
    ;;
esac
exit 0
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	orig := RetrySleepFn
	RetrySleepFn = func(time.Duration) {}
	t.Cleanup(func() { RetrySleepFn = orig })

	err := CreateWithRetryContext(context.Background(), "test-sandbox", nil, "", "", 2, 500*time.Millisecond, false)

	require.NoError(t, err)
	data, readErr := os.ReadFile(callsFile)
	require.NoError(t, readErr)
	assert.Equal(t, "create\nget\ndelete\nget\nget\n", string(data),
		"no second create when existence is unknown; the adopted wait polls until Ready")
}

// A failed delete of a sandbox that no longer exists does not block the
// retry: the next attempt creates the sandbox again.
func TestCreateWithRetryContext_FailedDeleteOfMissingSandboxRetriesCreate(t *testing.T) {
	callsFile := writeCreateContextOpenshell(t, "", true)

	err := CreateWithRetryContext(context.Background(), "test-sandbox", nil, "", "", 2, 5*time.Second, false)

	require.Error(t, err)
	assert.ErrorIs(t, err, ErrCleanupFailed)
	assert.Contains(t, err.Error(), "sandbox creation failed after 2 attempts")
	data, readErr := os.ReadFile(callsFile)
	require.NoError(t, readErr)
	assert.Equal(t, 2, strings.Count(string(data), "create\n"), "the retry still creates the sandbox")
}
