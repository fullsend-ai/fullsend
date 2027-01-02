package cli

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/fetch"
	"github.com/fullsend-ai/fullsend/internal/harness"
)

// TestLintCommand_OfflineMissAdviceNamesHarness pins lint's wiring of the
// shared lock-update hint — the one lockUpdateHint call without a test
// naming its arguments (run's copy is guarded by
// TestRunAgent_LockReplayCacheMissAdviceNamesHarness, lock's by the lock
// advice family): lint builds agentOpts.LockUpdateCommand with
// lockUpdateHint(agentName, fullsendDir, "", true)
// at lint.go, so its harness-failure advice names the full command. A
// stale fullsendDir or a swapped value in lint's wiring would ship
// silently everywhere else and fail here.
//
// Lint composes without the lock's pins (it replays no lock entry), so the
// advice arm it reaches is the offline miss: the child harness is locked
// under a non-default --fullsend-dir, the pinned base file's cached copy
// leaves the cache (a pruned cache or a fresh machine), and an offline
// lint reports the miss advising `fullsend lock code --update
// --fullsend-dir '<dir>'` exactly as the shared hint builds it.
func TestLintCommand_OfflineMissAdviceNamesHarness(t *testing.T) {
	// detectForgePlatform falls back to CI env vars; clear them so the
	// forge-less fixture child really composes without a platform, even
	// when the tests themselves run in CI.
	t.Setenv("GITHUB_ACTIONS", "")
	t.Setenv("GITLAB_CI", "")
	stubLintGitHubToken(t, "test-token")
	agentV1 := []byte("agent v1")
	s := newLockAdviceSetup(t, agentV1)
	require.NoError(t, s.runLock(t, false))

	// The pinned content leaves the cache; offline, lint cannot fetch it
	// and reports the miss with the named advice.
	dropCachedContent(t, s.dir, fetch.ComputeSHA256(agentV1))

	cmd := newLintCmd()
	_, err := executeCmd(cmd, []string{"--fullsend-dir", s.dir, "--offline"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not in cache and offline mode is enabled")
	assert.Contains(t, err.Error(), fmt.Sprintf("run fullsend lock code --update --fullsend-dir '%s' first", s.dir))
}

// A run caches only the files of overlays that match, and docs/cli/lint.md
// promises that an offline lint works after it. An online lint still checks
// every overlay's files.
func TestLintCommand_OfflineAfterRunSkipsUnmatchedOverlay(t *testing.T) {
	stubLintGitHubToken(t, "test-token")
	base := []byte(`agent: agents/a.md
policy: policies/p.yaml
role: test
overlays:
- when: 'runtime.forge == "gitlab"'
  pre_script: scripts/missing.sh
`)
	srv, policy := newLockTestServer(t, map[string][]byte{"/harness/base.yaml": base, "/agents/a.md": []byte("# a"), "/policies/p.yaml": []byte("version: 1\n")})
	prevPolicy := fetch.DefaultPolicy
	fetch.DefaultPolicy = policy
	t.Cleanup(func() { fetch.DefaultPolicy = prevPolicy })
	dir := t.TempDir()
	writeTestFiles(t, dir, map[string]string{
		"harness/code.yaml": fmt.Sprintf("base: %q\n", srv.URL+"/harness/base.yaml#sha256="+fetch.ComputeSHA256(base)),
		"config.yaml":       fmt.Sprintf("version: \"1\"\nallowed_remote_resources:\n  - %q\nagents:\n  - name: code\n    source: harness/code.yaml\n", srv.URL+"/"),
	})
	_, _, err := harness.LoadWithBase(context.Background(), filepath.Join(dir, "harness", "code.yaml"), harness.ComposeOpts{
		WorkspaceRoot: dir, FetchPolicy: policy, ForgePlatform: "github", OrgAllowlist: []string{srv.URL + "/"}, SkipUnmatchedOverlays: true,
	})
	require.NoError(t, err)

	_, err = executeCmd(newLintCmd(), []string{"--fullsend-dir", dir, "--forge", "github", "--offline"})
	require.NoError(t, err)
	_, err = executeCmd(newLintCmd(), []string{"--fullsend-dir", dir, "--forge", "github"})
	require.ErrorContains(t, err, "overlays[0].pre_script")
}
