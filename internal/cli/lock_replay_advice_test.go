package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/fetch"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/lock"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// TestResolveFromLock_CacheMissAdviceNamesHarness checks that the cache-miss
// error resolveFromLock returns advises the lock-update command its caller
// passes — runAgent builds it with the shared lockUpdateHint, so the advice
// names the harness and succeeds as written. The bare `fullsend lock` the
// message used to print fails without an agent name and, with the name added,
// still re-locks nothing while the entry is current. The cache-miss clause is
// worded for the run's mode (the offline parameter runAgent fills from the
// fetch policy): only an offline run is told to rerun without --offline, and
// an online run — whose fallback is already running — is told what that
// fallback does with the pinned content instead.
func TestResolveFromLock_CacheMissAdviceNamesHarness(t *testing.T) {
	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "agent",
				URL:    "https://example.com/agents/code.md",
				SHA256: "0000000000000000000000000000000000000000000000000000000000000000",
			},
		},
	}

	h := &harness.Harness{
		Agent:                  "https://example.com/agents/code.md#sha256=0000000000000000000000000000000000000000000000000000000000000000",
		AllowedRemoteResources: []string{"https://example.com/"},
	}

	for _, offline := range []bool{true, false} {
		printer := ui.New(os.Stdout)
		_, err := resolveFromLock(h, entry, lockUpdateHint("code", "/custom/dir", "", true), t.TempDir(), nil, offline, true, printer)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not in cache")
		assert.Contains(t, err.Error(), "fullsend lock code --update")
		assert.Contains(t, err.Error(), "--fullsend-dir")
		assert.NotContains(t, err.Error(), "'fullsend lock'")
		assert.Contains(t, err.Error(), "to re-pin to its source")
		// The advice names --update only as the re-pin path, so the message
		// must not promise a re-fetch in either mode.
		assert.NotContains(t, err.Error(), "to re-fetch")
		if offline {
			// An offline run is the one that can be told to rerun without
			// --offline: its fallback cannot fetch the pinned content.
			assert.Contains(t, err.Error(), "rerun without --offline to fetch the pinned content (run falls back to normal resolution), or run")
			assert.NotContains(t, err.Error(), "an online run re-fetches")
		} else {
			// An online run is already falling back to normal resolution,
			// which re-fetches the pinned content and verifies it, so the
			// message must not tell it to rerun without --offline.
			assert.Contains(t, err.Error(), "an online run re-fetches and verifies it (run falls back to normal resolution), or run")
			assert.NotContains(t, err.Error(), "rerun without --offline")
		}
	}
}

// TestResolveFromLock_AdviceArmsNameHarness pins the remaining advice arms
// of resolveFromLock — the allowlist rejection, the directory cache-miss and
// the plugins missing-lock-entry error — on the lock-update command its
// caller passes. runAgent builds that command with the shared lockUpdateHint,
// so each message names the harness and succeeds as written; the file
// cache-miss arm is pinned by TestResolveFromLock_CacheMissAdviceNamesHarness
// above.
func TestResolveFromLock_AdviceArmsNameHarness(t *testing.T) {
	const missing = "0000000000000000000000000000000000000000000000000000000000000000"
	agentURL := "https://example.com/agents/code.md"

	// The plugins case needs one resolvable dependency so the replay reaches
	// the plugin pre-validation: seed the agent's content in the cache and
	// pin its hash, while the harness's plugin URL has no lock entry.
	seeded := func(t *testing.T, root string) (*lock.HarnessLock, *harness.Harness) {
		t.Helper()
		content := []byte("agent v1")
		require.NoError(t, fetch.CachePut(root, agentURL, content))
		entry := &lock.HarnessLock{
			Dependencies: []lock.DependencyEntry{
				{Field: "agent", URL: agentURL, SHA256: fetch.ComputeSHA256(content)},
			},
		}
		h := &harness.Harness{
			Agent:                  agentURL + "#sha256=" + fetch.ComputeSHA256(content),
			AllowedRemoteResources: []string{"https://example.com/"},
			Plugins:                []harness.PluginSpec{{Path: "https://example.com/plugins/p"}},
		}
		return entry, h
	}

	directoryCase := func(t *testing.T, root string) (*lock.HarnessLock, *harness.Harness) {
		t.Helper()
		lockFile := &lock.HarnessLock{
			Dependencies: []lock.DependencyEntry{
				{Field: "agent", URL: agentURL, SHA256: missing, Type: "directory"},
			},
		}
		return lockFile, &harness.Harness{
			Agent:                  agentURL + "#sha256=" + missing,
			AllowedRemoteResources: []string{"https://example.com/"},
		}
	}

	cases := []struct {
		name     string
		offline  bool
		wantErr  string
		wantAlso []string
		build    func(t *testing.T, root string) (*lock.HarnessLock, *harness.Harness)
	}{
		{
			name:    "allowlist rejection advises the named command",
			wantErr: "no longer in allowed_remote_resources",
			build: func(t *testing.T, root string) (*lock.HarnessLock, *harness.Harness) {
				t.Helper()
				lockFile := &lock.HarnessLock{
					Dependencies: []lock.DependencyEntry{
						{Field: "agent", URL: agentURL, SHA256: missing},
					},
				}
				return lockFile, &harness.Harness{
					Agent:                  agentURL + "#sha256=" + missing,
					AllowedRemoteResources: []string{"https://allowed.example.com/"},
				}
			},
		},
		{
			name:    "directory cache-miss advises the named command on an offline run",
			offline: true,
			wantErr: "not in cache",
			// The directory arm of the cache-miss advice carries the same
			// mode-dependent wording as the file arm: an offline run is told
			// to rerun without --offline, and --update is named only as the
			// way to re-pin to the source, never as a re-fetch.
			wantAlso: []string{
				"rerun without --offline to fetch the pinned content (run falls back to normal resolution), or run",
				"to re-pin to its source",
			},
			build: directoryCase,
		},
		{
			name:    "directory cache-miss advises the named command on an online run",
			offline: false,
			wantErr: "not in cache",
			// Online, the same arm never mentions --offline: the fallback is
			// already running and re-fetches the pinned content itself.
			wantAlso: []string{
				"an online run re-fetches and verifies it (run falls back to normal resolution), or run",
				"to re-pin to its source",
			},
			build: directoryCase,
		},
		{
			name:    "plugins missing lock entry advises the named command",
			wantErr: "has no entry in the lock file",
			build:   seeded,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			entry, h := tc.build(t, root)
			printer := ui.New(os.Stdout)
			_, err := resolveFromLock(h, entry, lockUpdateHint("code", "/custom/dir", "", true), root, nil, tc.offline, true, printer)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.Contains(t, err.Error(), "fullsend lock code --update")
			assert.Contains(t, err.Error(), "--fullsend-dir")
			for _, want := range tc.wantAlso {
				assert.Contains(t, err.Error(), want)
			}
			if tc.offline {
				assert.NotContains(t, err.Error(), "an online run re-fetches")
			} else {
				assert.NotContains(t, err.Error(), "rerun without --offline")
			}
			assert.NotContains(t, err.Error(), "to re-fetch")
		})
	}
}

// TestRunAgent_LockReplayCacheMissAdviceNamesHarness pins the production
// wiring: runAgent passes composeOpts.LockUpdateCommand (the shared
// lockUpdateHint) and the fetch policy's offline flag to resolveFromLock, so
// a lock-replay cache-miss during a run advises a command that names the
// harness, worded for the run's mode. The child declares its own URL policy —
// composition localizes only the base's relative files, so the child's URL
// survives to the resolve step, where a current lock entry is replayed. The
// policy's pinned content leaves the cache (a pruned cache or a fresh
// machine), the replay reports the miss with the named advice and the run
// falls back to normal resolution. A regression of the run.go arguments to a
// bare literal (or an empty string) fails here while every other test
// passes. This run is online, so its advice must not tell the user to rerun
// without --offline.
func TestRunAgent_LockReplayCacheMissAdviceNamesHarness(t *testing.T) {
	usePreScriptStub(t)
	skip := []byte("#!/bin/bash\necho \"skipped=true\" >> \"${FULLSEND_PRESCRIPT_OUTPUT}\"\n")
	baseContent := []byte("agent: agents/triage.md\npolicy: policies/sandbox.yaml\nrole: test\npre_script: scripts/pre-code.sh\n")
	childPolicy := []byte("version: 1\n# child policy\n")
	srv, policy := newLockTestServer(t, map[string][]byte{
		"/harness/base.yaml":     baseContent,
		"/agents/triage.md":      []byte("# base agent\n"),
		"/policies/sandbox.yaml": []byte("version: 1\n"),
		"/scripts/pre-code.sh":   skip,
		"/policies/child.yaml":   childPolicy,
	})

	dir := t.TempDir()
	writeTestFiles(t, dir, map[string]string{
		"harness/code.yaml": fmt.Sprintf(
			"base: %q\npolicy: %q\n",
			srv.URL+"/harness/base.yaml#sha256="+fetch.ComputeSHA256(baseContent),
			srv.URL+"/policies/child.yaml#sha256="+fetch.ComputeSHA256(childPolicy)),
		"config.yaml": fmt.Sprintf("agents:\n  - harness/code.yaml\nallowed_remote_resources:\n  - %q\n", srv.URL+"/"),
	})

	fetch.DefaultPolicy = policy
	t.Cleanup(func() { fetch.DefaultPolicy = fetch.FetchPolicy{} })

	require.NoError(t, runLock(context.Background(), "code", dir, "", false, resolveFlags{}, ui.New(os.Stdout)))

	dropCachedContent(t, dir, fetch.ComputeSHA256(childPolicy))

	var out bytes.Buffer
	err := runAgent(context.Background(), "code", dir, "", t.TempDir(), "", nil, false, "", "", "",
		resolveFlags{maxDepth: 10, maxResources: 50}, statusOpts{}, ui.New(&out), false, runOverrideFlags{}, fixJiraDependencies{})
	require.NoError(t, err)
	assert.Contains(t, out.String(), "not in cache")
	assert.Contains(t, out.String(), "fullsend lock code --update")
	assert.Contains(t, out.String(), "--fullsend-dir")
	assert.Contains(t, out.String(), "to re-pin to its source")
	// This run is online (no --offline flag), so the advice says what the
	// already-running fallback does with the pinned content instead of
	// telling the user to rerun without --offline.
	assert.Contains(t, out.String(), "an online run re-fetches and verifies it")
	assert.NotContains(t, out.String(), "rerun without --offline")
	assert.NotContains(t, out.String(), "to re-fetch")
}
