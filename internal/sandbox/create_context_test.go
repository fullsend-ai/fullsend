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

// setReadyCtxBuffer shortens the buffer added to the ready timeout for the
// create-command and readiness-context deadlines, for one test.
func setReadyCtxBuffer(t *testing.T, buffer time.Duration) {
	t.Helper()
	orig := readyCtxBuffer
	readyCtxBuffer = buffer
	t.Cleanup(func() { readyCtxBuffer = orig })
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

// A create call slower than the ready timeout is killed at
// timeout+readyCtxBuffer, not at a fixed deadline. The existence check and
// the readiness polling then run on a fresh context and reach Ready without a
// second create (#10208).
func TestCreateWithRetryContext_SlowCreateKilledAtReadyDeadlineThenReachesReady(t *testing.T) {
	callsFile := writeSlowCreateOpenshell(t, "exec sleep 30")
	const (
		timeout = 400 * time.Millisecond
		buffer  = 100 * time.Millisecond
	)
	setReadyCtxBuffer(t, buffer)

	start := time.Now()
	err := CreateWithRetryContext(context.Background(), "test-sandbox", nil, "", "", 3, timeout, false)
	elapsed := time.Since(start)

	require.NoError(t, err)
	assert.GreaterOrEqual(t, elapsed, timeout+buffer, "the create call runs until timeout+readyCtxBuffer")
	assert.Less(t, elapsed, 10*time.Second, "the create call is killed at its deadline, not left to finish")
	data, readErr := os.ReadFile(callsFile)
	require.NoError(t, readErr)
	assert.Equal(t, 1, strings.Count(string(data), "create\n"), "no second create")
	assert.Contains(t, string(data), "get\n", "polling on the fresh context reaches Ready")
	assert.NotContains(t, string(data), "delete")
}

// The create deadline follows the effective ready timeout: a smaller
// override shortens it.
func TestCreateWithRetryContext_SmallerReadyTimeoutShortensCreateDeadline(t *testing.T) {
	writeSlowCreateOpenshell(t, "exec sleep 30")
	const buffer = 100 * time.Millisecond
	setReadyCtxBuffer(t, buffer)

	createDuration := func(timeout time.Duration) time.Duration {
		start := time.Now()
		require.NoError(t, CreateWithRetryContext(context.Background(), "test-sandbox", nil, "", "", 1, timeout, false))
		return time.Since(start)
	}

	short := createDuration(200 * time.Millisecond)
	long := createDuration(2 * time.Second)

	assert.GreaterOrEqual(t, short, 200*time.Millisecond+buffer)
	assert.GreaterOrEqual(t, long, 2*time.Second+buffer)
	assert.Less(t, short, long, "a smaller ready timeout shortens the create deadline")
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
