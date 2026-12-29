package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/fetch"
	"github.com/fullsend-ai/fullsend/internal/gitfetch"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/lock"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// lockThenReplay runs `fullsend lock` for the "code" harness under dir, then
// loads the harness offline and replays the lock entry onto it, as
// `fullsend run` does on a locked run. It returns the harness before and
// after the replay.
func lockThenReplay(t *testing.T, dir string, policy fetch.FetchPolicy, allowlist []string, treeFetcher gitfetch.TreeFetchFunc) (before, after *harness.Harness) {
	t.Helper()
	printer := ui.New(io.Discard)

	// The global policy is flipped only for the lock run and restored right
	// after, so the helper never touches package state past this point; the
	// loads below take their policy through ComposeOpts.FetchPolicy. Tests
	// in this suite must not use t.Parallel while fetch.DefaultPolicy is
	// global package state.
	prevPolicy := fetch.DefaultPolicy
	fetch.DefaultPolicy = policy
	lockErr := runLock(context.Background(), "code", dir, "", false, resolveFlags{treeFetcher: treeFetcher}, printer)
	fetch.DefaultPolicy = prevPolicy
	require.NoError(t, lockErr)

	lf, err := lock.Load(filepath.Join(dir, "lock.yaml"))
	require.NoError(t, err)
	require.NotNil(t, lf)
	entry := lf.Lookup("code")
	require.NotNil(t, entry)

	offline := policy
	offline.Offline = true
	load := func() *harness.Harness {
		h, _, err := harness.LoadWithBase(context.Background(), filepath.Join(dir, "harness", "code.yaml"), harness.ComposeOpts{
			WorkspaceRoot: dir,
			FetchPolicy:   offline,
			OrgAllowlist:  allowlist,
			TreeFetcher:   treeFetcher,
		})
		require.NoError(t, err)
		require.NoError(t, h.ResolveRelativeTo(dir))
		require.True(t, h.HasURLReferences(), "the child must hold a URL so a run reads the lock")
		return h
	}

	before = load()
	after = load()
	_, err = resolveFromLock(after, entry, "fullsend lock --update", dir, allowlist, false, true, printer)
	require.NoError(t, err)
	return before, after
}

func writeTestFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	}
}

// A URL base's relative agent is recorded in the lock as "agent". On replay
// it must not replace the child's own local agent (#8977).
func TestResolveFromLock_URLBaseAgentKeepsChildAgent(t *testing.T) {
	baseContent := []byte("agent: agents/shared.md\nrole: test\n")
	policyContent := []byte("# child policy\n")
	srv, policy := newLockTestServer(t, map[string][]byte{
		"/harness/base.yaml": baseContent,
		"/agents/shared.md":  []byte("# shared agent\n"),
		"/policies/p.yaml":   policyContent,
	})

	dir := t.TempDir()
	writeTestFiles(t, dir, map[string]string{
		"agents/mine.md": "# my agent\n",
		"harness/code.yaml": fmt.Sprintf("base: %q\nagent: agents/mine.md\npolicy: %q\nallowed_remote_resources:\n  - %q\n",
			srv.URL+"/harness/base.yaml#sha256="+fetch.ComputeSHA256(baseContent),
			srv.URL+"/policies/p.yaml#sha256="+fetch.ComputeSHA256(policyContent),
			srv.URL+"/"),
		"config.yaml": fmt.Sprintf("allowed_remote_resources:\n  - %q\n", srv.URL+"/"),
	})

	before, after := lockThenReplay(t, dir, policy, []string{srv.URL + "/"}, nil)

	assert.Equal(t, filepath.Join(dir, "agents", "mine.md"), before.Agent)
	assert.Equal(t, before.Agent, after.Agent, "the base's lock entry must not replace the child's agent")
	assert.False(t, harness.IsURL(after.Policy), "the child's URL policy is still replaced by its cached path")
	got, err := os.ReadFile(after.Policy)
	require.NoError(t, err)
	assert.Equal(t, policyContent, got)
}

// The same as above for policy.
func TestResolveFromLock_URLBasePolicyKeepsChildPolicy(t *testing.T) {
	baseContent := []byte("agent: agents/shared.md\nrole: test\npolicy: policies/shared.yaml\n")
	agentContent := []byte("# child agent\n")
	srv, policy := newLockTestServer(t, map[string][]byte{
		"/harness/base.yaml":    baseContent,
		"/agents/shared.md":     []byte("# shared agent\n"),
		"/policies/shared.yaml": []byte("# shared policy\n"),
		"/agents/child.md":      agentContent,
	})

	dir := t.TempDir()
	writeTestFiles(t, dir, map[string]string{
		"policies/mine.yaml": "# my policy\n",
		"harness/code.yaml": fmt.Sprintf("base: %q\nagent: %q\npolicy: policies/mine.yaml\nallowed_remote_resources:\n  - %q\n",
			srv.URL+"/harness/base.yaml#sha256="+fetch.ComputeSHA256(baseContent),
			srv.URL+"/agents/child.md#sha256="+fetch.ComputeSHA256(agentContent),
			srv.URL+"/"),
		"config.yaml": fmt.Sprintf("allowed_remote_resources:\n  - %q\n", srv.URL+"/"),
	})

	before, after := lockThenReplay(t, dir, policy, []string{srv.URL + "/"}, nil)

	assert.Equal(t, filepath.Join(dir, "policies", "mine.yaml"), before.Policy)
	assert.Equal(t, before.Policy, after.Policy, "the base's lock entry must not replace the child's policy")
	assert.False(t, harness.IsURL(after.Agent), "the child's URL agent is still replaced by its cached path")
	got, err := os.ReadFile(after.Agent)
	require.NoError(t, err)
	assert.Equal(t, agentContent, got)
}

// A URL base records its skills as skills[N] with N its own index. When the
// merged list holds a different skill at that index (here the child's own
// beta replaces the base's), replay must leave each skill's source alone,
// and still resolve the child's URL skill.
func TestResolveFromLock_URLBaseSkillsKeepTheirSources(t *testing.T) {
	skillFiles := func(name string) map[string][]byte {
		return map[string][]byte{"SKILL.md": []byte("---\nname: " + name + "\n---\n" + name + " body\n")}
	}
	treeFetcher := gitfetch.TreeFetchFunc(func(_ context.Context, _, p, _, _ string) (map[string][]byte, error) {
		return skillFiles(path.Base(p)), nil
	})

	// The base is served from the cache, so its raw URL needs no network;
	// its skills come through the tree fetcher.
	baseURL := "https://raw.githubusercontent.com/test-org/base-repo/main/harness/base.yaml"
	baseContent := []byte("role: test\nskills:\n  - skills/alpha\n  - skills/beta\n")
	gammaURL := "https://github.com/test-org/skills-repo/tree/main/skills/gamma#sha256=" + fetch.ComputeTreeHash(skillFiles("gamma"))
	allowlist := []string{"https://raw.githubusercontent.com/test-org/", "https://github.com/test-org/"}

	dir := t.TempDir()
	require.NoError(t, fetch.CachePut(dir, baseURL, baseContent))
	writeTestFiles(t, dir, map[string]string{
		"agents/mine.md":       "# my agent\n",
		"skills/beta/SKILL.md": "---\nname: beta\n---\nchild beta\n",
		"harness/code.yaml": fmt.Sprintf("base: %q\nagent: agents/mine.md\nskills:\n  - skills/beta\n  - %q\nallowed_remote_resources:\n  - %q\n  - %q\n",
			baseURL+"#sha256="+fetch.ComputeSHA256(baseContent), gammaURL, allowlist[0], allowlist[1]),
		"config.yaml": fmt.Sprintf("allowed_remote_resources:\n  - %q\n  - %q\n", allowlist[0], allowlist[1]),
	})

	before, after := lockThenReplay(t, dir, fetch.FetchPolicy{}, allowlist, treeFetcher)

	require.Len(t, before.Skills, 3)
	assert.Equal(t, filepath.Join(dir, "skills", "beta"), before.Skills[1].Source, "the child's beta replaces the base's")

	require.Len(t, after.Skills, 3)
	assert.Equal(t, before.Skills[0].Source, after.Skills[0].Source, "the base's alpha keeps its resolved source")
	assert.Equal(t, before.Skills[1].Source, after.Skills[1].Source, "the base's beta entry must not replace the child's beta")
	assert.Equal(t, "gamma", filepath.Base(after.Skills[2].Source), "the child's URL skill is still resolved from the lock")
	for i, want := range []string{"alpha body", "child beta", "gamma body"} {
		got, err := os.ReadFile(filepath.Join(after.Skills[i].Source, "SKILL.md"))
		require.NoError(t, err)
		assert.Contains(t, string(got), want, "skills[%d]", i)
	}
}

// resolveBaseScripts records a URL base's scripts as pre_script and
// post_script. On replay they must not replace the child's own scripts,
// and an inherited script keeps the executable cached path LoadWithBase set.
func TestResolveFromLock_URLBaseScriptsKeepChildScripts(t *testing.T) {
	baseContent := []byte("agent: agents/shared.md\nrole: test\npre_script: scripts/pre.sh\npost_script: scripts/post.sh\n")
	policyContent := []byte("# child policy\n")
	srv, policy := newLockTestServer(t, map[string][]byte{
		"/harness/base.yaml": baseContent,
		"/agents/shared.md":  []byte("# shared agent\n"),
		"/scripts/pre.sh":    []byte("#!/bin/sh\necho base pre\n"),
		"/scripts/post.sh":   []byte("#!/bin/sh\necho base post\n"),
		"/policies/p.yaml":   policyContent,
	})

	dir := t.TempDir()
	writeTestFiles(t, dir, map[string]string{
		"scripts/mine-pre.sh": "#!/bin/sh\necho child pre\n",
		"harness/code.yaml": fmt.Sprintf("base: %q\npre_script: scripts/mine-pre.sh\npolicy: %q\nallowed_remote_resources:\n  - %q\n",
			srv.URL+"/harness/base.yaml#sha256="+fetch.ComputeSHA256(baseContent),
			srv.URL+"/policies/p.yaml#sha256="+fetch.ComputeSHA256(policyContent),
			srv.URL+"/"),
		"config.yaml": fmt.Sprintf("allowed_remote_resources:\n  - %q\n", srv.URL+"/"),
	})

	before, after := lockThenReplay(t, dir, policy, []string{srv.URL + "/"}, nil)

	assert.Equal(t, filepath.Join(dir, "scripts", "mine-pre.sh"), before.PreScript)
	assert.Equal(t, before.PreScript, after.PreScript, "the base's lock entry must not replace the child's pre_script")
	assert.Equal(t, before.PostScript, after.PostScript, "the inherited post_script keeps the path LoadWithBase resolved")
	got, err := os.ReadFile(after.PostScript)
	require.NoError(t, err)
	assert.Contains(t, string(got), "base post")
	info, err := os.Stat(after.PostScript)
	require.NoError(t, err)
	assert.NotZero(t, info.Mode()&0o111, "the inherited post_script is executable")
}

// A URL base's api_servers[].script is recorded in the lock as
// api_servers[N].script. The replay does not resolve it: the offline
// LoadWithBase already set the cached copy fetched from the base's source,
// and the replay verifies the pinned cache (readable, executable, same
// path) instead of a path resolved against the local .fullsend directory.
// The write path — an entry replacing a slot that still holds its URL — is
// pinned by TestResolveFromLock_APIServerScriptEntryReplacesURLHolder.
func TestResolveFromLock_URLBaseAPIServerScriptReplayVerifiesPinnedCache(t *testing.T) {
	apiScript := []byte("#!/bin/sh\necho base api\n")
	policyContent := []byte("# child policy\n")
	baseContent := []byte("role: test\napi_servers:\n  - name: api\n    script: scripts/api.sh\n")
	srv, policy := newLockTestServer(t, map[string][]byte{
		"/harness/base.yaml": baseContent,
		"/scripts/api.sh":    apiScript,
		"/policies/p.yaml":   policyContent,
	})

	dir := t.TempDir()
	writeTestFiles(t, dir, map[string]string{
		"agents/mine.md": "# my agent\n",
		"harness/code.yaml": fmt.Sprintf("base: %q\nagent: agents/mine.md\npolicy: %q\nallowed_remote_resources:\n  - %q\n",
			srv.URL+"/harness/base.yaml#sha256="+fetch.ComputeSHA256(baseContent),
			srv.URL+"/policies/p.yaml#sha256="+fetch.ComputeSHA256(policyContent),
			srv.URL+"/"),
		"config.yaml": fmt.Sprintf("allowed_remote_resources:\n  - %q\n", srv.URL+"/"),
	})

	prevPolicy := fetch.DefaultPolicy
	before, after := lockThenReplay(t, dir, policy, []string{srv.URL + "/"}, nil)
	assert.Equal(t, prevPolicy, fetch.DefaultPolicy, "lockThenReplay restores the global fetch policy")

	// fullsend lock records the script as a dependency.
	lf, err := lock.Load(filepath.Join(dir, "lock.yaml"))
	require.NoError(t, err)
	entry := lf.Lookup("code")
	require.NotNil(t, entry)
	var scriptDep *lock.DependencyEntry
	for i := range entry.Dependencies {
		if entry.Dependencies[i].Field == "api_servers[0].script" {
			scriptDep = &entry.Dependencies[i]
		}
	}
	require.NotNil(t, scriptDep, "the lock must record api_servers[0].script as a dependency")
	assert.Equal(t, srv.URL+"/scripts/api.sh", scriptDep.URL)
	assert.Equal(t, fetch.ComputeSHA256(apiScript), scriptDep.SHA256)

	// Replay verifies the pinned cache: LoadWithBase set this path, and the
	// entry must keep it.
	require.Len(t, after.APIServers, 1)
	assert.Equal(t, "api", after.APIServers[0].Name)
	assert.False(t, harness.IsURL(after.APIServers[0].Script))
	got, err := os.ReadFile(after.APIServers[0].Script)
	require.NoError(t, err, "the replayed api_servers[0].script must name a readable local file")
	assert.Equal(t, apiScript, got)
	info, err := os.Stat(after.APIServers[0].Script)
	require.NoError(t, err)
	assert.NotZero(t, info.Mode()&0o111, "the replayed api server script is executable")
	assert.Equal(t, before.APIServers[0].Script, after.APIServers[0].Script,
		"replay keeps the cached path LoadWithBase resolved")
}

// The lock entry api_servers[0].script was recorded for the base's slot 0.
// When the merged list also holds the child's own entry, the offline
// LoadWithBase sets the base's slot to its cached copy and leaves the child's
// local script alone; the replay only verifies the pinned cache.
func TestResolveFromLock_URLBaseAPIServerScriptKeepsChildEntry(t *testing.T) {
	apiScript := []byte("#!/bin/sh\necho base api\n")
	policyContent := []byte("# child policy\n")
	baseContent := []byte("role: test\napi_servers:\n  - name: api\n    script: scripts/api.sh\n")
	srv, policy := newLockTestServer(t, map[string][]byte{
		"/harness/base.yaml": baseContent,
		"/scripts/api.sh":    apiScript,
		"/policies/p.yaml":   policyContent,
	})

	dir := t.TempDir()
	writeTestFiles(t, dir, map[string]string{
		"agents/mine.md":      "# my agent\n",
		"scripts/mine-api.sh": "#!/bin/sh\necho child api\n",
		"harness/code.yaml": fmt.Sprintf("base: %q\nagent: agents/mine.md\npolicy: %q\napi_servers:\n  - name: mine\n    script: scripts/mine-api.sh\nallowed_remote_resources:\n  - %q\n",
			srv.URL+"/harness/base.yaml#sha256="+fetch.ComputeSHA256(baseContent),
			srv.URL+"/policies/p.yaml#sha256="+fetch.ComputeSHA256(policyContent),
			srv.URL+"/"),
		"config.yaml": fmt.Sprintf("allowed_remote_resources:\n  - %q\n", srv.URL+"/"),
	})

	before, after := lockThenReplay(t, dir, policy, []string{srv.URL + "/"}, nil)

	require.Len(t, before.APIServers, 2)
	require.Len(t, after.APIServers, 2)
	assert.Equal(t, "mine", after.APIServers[1].Name)
	assert.Equal(t, filepath.Join(dir, "scripts", "mine-api.sh"), after.APIServers[1].Script,
		"the child's own api server script must keep its local path")
	got, err := os.ReadFile(after.APIServers[0].Script)
	require.NoError(t, err)
	assert.Equal(t, apiScript, got, "the base's api server script is the cached copy LoadWithBase fetched from its source")
}

// A raw.githubusercontent.com base fetches api_servers[].script with its
// containing directory (the production shape for GitHub-hosted bases), so
// fullsend lock records a directory-type dependency. The replay resolves the
// named script inside the named directory — the write path's shape is pinned
// by the directory row of TestResolveFromLock_APIServerScriptReplayContract —
// and the slot keeps the path LoadWithBase resolved.
func TestResolveFromLock_URLBaseAPIServerScriptDirectoryDependency(t *testing.T) {
	apiScript := []byte("#!/bin/sh\necho base api\n")
	skillFiles := map[string][]byte{"SKILL.md": []byte("---\nname: gamma\n---\ngamma body\n")}
	treeFetcher := gitfetch.TreeFetchFunc(func(_ context.Context, _, p, _, _ string) (map[string][]byte, error) {
		if path.Base(p) == "scripts" {
			return map[string][]byte{"api.sh": apiScript}, nil
		}
		return skillFiles, nil
	})

	// The base is served from the cache, so its raw URL needs no network;
	// its api server script comes through the tree fetcher, with its
	// containing directory.
	baseURL := "https://raw.githubusercontent.com/test-org/base-repo/main/harness/base.yaml"
	baseContent := []byte("role: test\napi_servers:\n  - name: api\n    script: scripts/api.sh\n")
	gammaURL := "https://github.com/test-org/skills-repo/tree/main/skills/gamma#sha256=" + fetch.ComputeTreeHash(skillFiles)
	allowlist := []string{"https://raw.githubusercontent.com/test-org/", "https://github.com/test-org/"}

	dir := t.TempDir()
	require.NoError(t, fetch.CachePut(dir, baseURL, baseContent))
	writeTestFiles(t, dir, map[string]string{
		"agents/mine.md": "# my agent\n",
		"harness/code.yaml": fmt.Sprintf("base: %q\nagent: agents/mine.md\nskills:\n  - %q\nallowed_remote_resources:\n  - %q\n  - %q\n",
			baseURL+"#sha256="+fetch.ComputeSHA256(baseContent), gammaURL, allowlist[0], allowlist[1]),
		"config.yaml": fmt.Sprintf("allowed_remote_resources:\n  - %q\n  - %q\n", allowlist[0], allowlist[1]),
	})

	before, after := lockThenReplay(t, dir, fetch.FetchPolicy{}, allowlist, treeFetcher)

	// fullsend lock records the script as a directory-type dependency, the
	// shape a raw.githubusercontent.com base produces for a script with a
	// directory component.
	lf, err := lock.Load(filepath.Join(dir, "lock.yaml"))
	require.NoError(t, err)
	entry := lf.Lookup("code")
	require.NotNil(t, entry)
	var scriptDep *lock.DependencyEntry
	for i := range entry.Dependencies {
		if entry.Dependencies[i].Field == "api_servers[0].script" {
			scriptDep = &entry.Dependencies[i]
		}
	}
	require.NotNil(t, scriptDep, "the lock must record api_servers[0].script as a dependency")
	assert.Equal(t, "https://raw.githubusercontent.com/test-org/base-repo/main/scripts/api.sh", scriptDep.URL)
	assert.Equal(t, "directory", scriptDep.Type)
	assert.Equal(t, fetch.ComputeTreeHash(map[string][]byte{"api.sh": apiScript}), scriptDep.SHA256)

	// The restored path names the script file inside the directory named
	// after the script's source directory, not the anonymous cache tree.
	require.Len(t, after.APIServers, 1)
	assert.Equal(t, "api", after.APIServers[0].Name)
	assert.False(t, harness.IsURL(after.APIServers[0].Script))
	assert.Equal(t, "api.sh", filepath.Base(after.APIServers[0].Script))
	assert.Equal(t, "scripts", filepath.Base(filepath.Dir(after.APIServers[0].Script)))
	got, err := os.ReadFile(after.APIServers[0].Script)
	require.NoError(t, err, "the replayed api_servers[0].script must name a readable local file")
	assert.Equal(t, apiScript, got)
	info, err := os.Stat(after.APIServers[0].Script)
	require.NoError(t, err)
	assert.NotZero(t, info.Mode()&0o111, "the replayed api server script is executable")
	assert.Equal(t, before.APIServers[0].Script, after.APIServers[0].Script,
		"replay keeps the cached path LoadWithBase resolved")
}

// Each row pins one edge of the api_servers lock-replay contract, replaying a
// hand-written entry against a hand-built harness (the recorder side is
// compose's, pinned by the lockThenReplay tests above at index 0): an entry
// dispatches on its recorded field name and replaces only a merged slot that
// still holds the recorded URL, so it can never write a foreign slot — not at
// another index, not through another field family's entry, not with a
// malformed or non-canonical index — and a directory-type entry resolves the
// named script inside its named directory.
func TestResolveFromLock_APIServerScriptReplayContract(t *testing.T) {
	content := []byte("#!/bin/sh\necho locked\n")
	hash := fetch.ComputeSHA256(content)
	const slotURL = "https://example.com/scripts/api.sh"
	const otherURL = "https://example.com/scripts/other.sh"
	// A directory-type dependency, the shape a raw.githubusercontent.com base
	// produces for a script with a directory component: its replay resolves
	// the named script inside the named directory.
	const dirURL = "https://example.com/scripts-dir"
	const dirScriptURL = "https://example.com/scripts-dir/api.sh"
	dirFiles := map[string][]byte{"api.sh": content}
	dirTreeHash := fetch.ComputeTreeHash(dirFiles)

	for name, tc := range map[string]struct {
		entry      lock.DependencyEntry
		slots      []harness.APIServer
		hostFiles  []harness.HostFile
		changed    map[int]bool
		wantSuffix string
	}{
		"an entry at index 1 replaces merged slot 1": {
			entry: lock.DependencyEntry{Field: "api_servers[1].script", URL: slotURL, SHA256: hash},
			slots: []harness.APIServer{
				{Name: "local", Script: "/work/scripts/local.sh"},
				{Name: "api", Script: slotURL},
			},
			changed: map[int]bool{1: true},
		},
		"a slot holding a different URL is not replaced": {
			entry: lock.DependencyEntry{Field: "api_servers[0].script", URL: slotURL, SHA256: hash},
			slots: []harness.APIServer{{Name: "api", Script: otherURL}},
		},
		"an out-of-range index is a no-op": {
			entry: lock.DependencyEntry{Field: "api_servers[9].script", URL: slotURL, SHA256: hash},
			slots: []harness.APIServer{{Name: "api", Script: slotURL}},
		},
		"a host_files entry never writes an api_servers slot": {
			entry:     lock.DependencyEntry{Field: "host_files[0].src", URL: slotURL, SHA256: hash},
			slots:     []harness.APIServer{{Name: "api", Script: slotURL}},
			hostFiles: []harness.HostFile{{Src: slotURL}},
		},
		"an api_servers entry never writes a host_files slot": {
			entry:     lock.DependencyEntry{Field: "api_servers[0].script", URL: slotURL, SHA256: hash},
			slots:     []harness.APIServer{{Name: "api", Script: slotURL}},
			hostFiles: []harness.HostFile{{Src: slotURL}},
			changed:   map[int]bool{0: true},
		},
		"a directory-type entry replaces the slot with the named script inside its named directory": {
			entry:      lock.DependencyEntry{Field: "api_servers[0].script", URL: dirScriptURL, SHA256: dirTreeHash, Type: "directory"},
			slots:      []harness.APIServer{{Name: "api", Script: dirScriptURL}},
			changed:    map[int]bool{0: true},
			wantSuffix: "/scripts-dir/api.sh",
		},
		"a malformed index is a no-op": {
			entry: lock.DependencyEntry{Field: "api_servers[zero].script", URL: slotURL, SHA256: hash},
			slots: []harness.APIServer{{Name: "api", Script: slotURL}},
		},
		"a non-canonical index format is a no-op": {
			entry: lock.DependencyEntry{Field: "api_servers[+0].script", URL: slotURL, SHA256: hash},
			slots: []harness.APIServer{{Name: "api", Script: slotURL}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, fetch.CachePut(root, slotURL, content))
			_, err := fetch.CachePutDir(root, dirURL, dirFiles)
			require.NoError(t, err)

			h := &harness.Harness{
				APIServers:             tc.slots,
				HostFiles:              tc.hostFiles,
				AllowedRemoteResources: []string{"https://example.com/"},
			}
			before := make([]string, len(h.APIServers))
			for i, s := range h.APIServers {
				before[i] = s.Script
			}
			beforeHost := ""
			if len(h.HostFiles) > 0 {
				beforeHost = h.HostFiles[0].Src
			}

			wantSuffix := tc.wantSuffix
			if wantSuffix == "" {
				wantSuffix = "/content"
			}

			entry := &lock.HarnessLock{Dependencies: []lock.DependencyEntry{tc.entry}}
			_, err = resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
			require.NoError(t, err)

			for i, s := range h.APIServers {
				if tc.changed[i] {
					assert.True(t, strings.HasSuffix(s.Script, wantSuffix), "slot %d replaced by the cached copy", i)
					got, err := os.ReadFile(s.Script)
					require.NoError(t, err)
					assert.Equal(t, content, got, "slot %d", i)
					info, err := os.Stat(s.Script)
					require.NoError(t, err)
					assert.NotZero(t, info.Mode()&0o111, "slot %d is executable", i)
				} else {
					assert.Equal(t, before[i], s.Script, "slot %d untouched", i)
				}
			}
			if len(h.HostFiles) > 0 {
				assert.Equal(t, beforeHost, h.HostFiles[0].Src, "the replay never writes host_files slots; LoadWithBase already set the cached path")
			}
		})
	}
}

// Script entries replace a field that holds their URL and nothing else.
func TestResolveFromLock_ScriptEntriesReplaceOnlyMatchingFields(t *testing.T) {
	content := []byte("#!/bin/sh\necho locked\n")
	hash := fetch.ComputeSHA256(content)
	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, "https://example.com/scripts/post.sh", content))
	require.NoError(t, fetch.CachePut(root, "https://example.com/scripts/validate.sh", content))

	entry := &lock.HarnessLock{Dependencies: []lock.DependencyEntry{
		{Field: "post_script", URL: "https://example.com/scripts/post.sh", SHA256: hash},
		{Field: "validation_loop.script", URL: "https://example.com/scripts/validate.sh", SHA256: hash},
	}}
	newHarness := func(post, validate string) *harness.Harness {
		return &harness.Harness{
			PostScript:             post,
			ValidationLoop:         &harness.ValidationLoop{Script: validate},
			AllowedRemoteResources: []string{"https://example.com/"},
		}
	}

	h := newHarness("https://example.com/scripts/post.sh#sha256="+hash, "https://example.com/scripts/validate.sh")
	_, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
	require.NoError(t, err)
	for _, p := range []string{h.PostScript, h.ValidationLoop.Script} {
		assert.True(t, strings.HasSuffix(p, "/content"), p)
		info, err := os.Stat(p)
		require.NoError(t, err)
		assert.NotZero(t, info.Mode()&0o111, "a replaced script is executable")
	}

	h = newHarness("/work/scripts/post.sh", "/work/scripts/validate.sh")
	_, err = resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
	require.NoError(t, err)
	assert.Equal(t, "/work/scripts/post.sh", h.PostScript)
	assert.Equal(t, "/work/scripts/validate.sh", h.ValidationLoop.Script)
}

func TestLockFieldHolds(t *testing.T) {
	const u = "https://example.com/agents/a.md"
	for _, tc := range []struct {
		value, url string
		want       bool
	}{
		{u, u, true},
		{u + "#sha256=" + strings.Repeat("a", 64), u, true},
		{u + "#other", u, true},
		{"https://example.com/agents/b.md", u, false},
		{"/work/.fullsend-cache/resources/sha256/abc/content", u, false},
		{"agents/a.md", u, false},
		{"", "", false},
	} {
		assert.Equal(t, tc.want, lockFieldHolds(tc.value, tc.url), "lockFieldHolds(%q, %q)", tc.value, tc.url)
	}
}

// In a nested URL base chain (child -> B -> A), each base records its
// relative plugins as plugins[N] with N its own index, but A's plugins are
// merged in front of B's. B's plugins[1] entry must not replace B's own
// plugins[0] in merged slot 1, and the child's own URL plugin is still
// resolved.
func TestResolveFromLock_NestedURLBasePluginsKeepTheirPaths(t *testing.T) {
	pluginFiles := func(name string) map[string][]byte {
		return map[string][]byte{"plugin.json": []byte(`{"name":"` + name + `"}`)}
	}
	treeFetcher := gitfetch.TreeFetchFunc(func(_ context.Context, _, p, _, _ string) (map[string][]byte, error) {
		return pluginFiles(path.Base(p)), nil
	})

	// Both bases are served from the cache; their plugins come through the
	// tree fetcher.
	aURL := "https://raw.githubusercontent.com/test-org/base-a/main/harness/a.yaml"
	aContent := []byte("role: test\nplugins:\n  - plugins/pa\n")
	bURL := "https://raw.githubusercontent.com/test-org/base-b/main/harness/b.yaml"
	bContent := []byte(fmt.Sprintf("base: %q\nrole: test\nplugins:\n  - plugins/pb0\n  - plugins/pb1\n", aURL+"#sha256="+fetch.ComputeSHA256(aContent)))
	pcURL := "https://github.com/test-org/plugins-repo/tree/main/plugins/pc#sha256=" + fetch.ComputeTreeHash(pluginFiles("pc"))
	allowlist := []string{"https://raw.githubusercontent.com/test-org/", "https://github.com/test-org/"}

	dir := t.TempDir()
	require.NoError(t, fetch.CachePut(dir, aURL, aContent))
	require.NoError(t, fetch.CachePut(dir, bURL, bContent))
	writeTestFiles(t, dir, map[string]string{
		"agents/mine.md": "# my agent\n",
		"harness/code.yaml": fmt.Sprintf("base: %q\nagent: agents/mine.md\nplugins:\n  - %q\nallowed_remote_resources:\n  - %q\n  - %q\n",
			bURL+"#sha256="+fetch.ComputeSHA256(bContent), pcURL, allowlist[0], allowlist[1]),
		"config.yaml": fmt.Sprintf("allowed_remote_resources:\n  - %q\n  - %q\n", allowlist[0], allowlist[1]),
	})

	before, after := lockThenReplay(t, dir, fetch.FetchPolicy{}, allowlist, treeFetcher)

	names := []string{"pa", "pb0", "pb1", "pc"}
	require.Len(t, before.Plugins, len(names))
	for i, name := range names[:3] {
		assert.Equal(t, name, filepath.Base(before.Plugins[i].Path), "before plugins[%d]", i)
	}

	require.Len(t, after.Plugins, len(names), "every base plugin must survive the replay of the bases' plugins[N] entries")
	for i := range names[:3] {
		assert.Equal(t, before.Plugins[i].Path, after.Plugins[i].Path, "base plugins[%d] keeps the path LoadWithBase resolved", i)
	}
	assert.False(t, harness.IsURL(after.Plugins[3].Path), "the child's URL plugin is replaced by its cached path")
	for i, name := range names {
		assert.Equal(t, name, filepath.Base(after.Plugins[i].Path), "plugins[%d]", i)
		got, err := os.ReadFile(filepath.Join(after.Plugins[i].Path, "plugin.json"))
		require.NoError(t, err)
		assert.Contains(t, string(got), `"name":"`+name+`"`, "plugins[%d]", i)
	}
}

// A URL base's relative host file is recorded as host_files[N].src. Replay
// must leave it to LoadWithBase and not append it as a skill (#8979).
func TestResolveFromLock_URLBaseHostFileIsNotASkill(t *testing.T) {
	baseContent := []byte("agent: agents/shared.md\nrole: test\nhost_files:\n  - src: files/data.txt\n    dest: /tmp/data.txt\n")
	policyContent := []byte("# child policy\n")
	srv, policy := newLockTestServer(t, map[string][]byte{
		"/harness/base.yaml": baseContent,
		"/agents/shared.md":  []byte("# shared agent\n"),
		"/files/data.txt":    []byte("data\n"),
		"/policies/p.yaml":   policyContent,
	})

	dir := t.TempDir()
	writeTestFiles(t, dir, map[string]string{
		"harness/code.yaml": fmt.Sprintf("base: %q\npolicy: %q\nallowed_remote_resources:\n  - %q\n",
			srv.URL+"/harness/base.yaml#sha256="+fetch.ComputeSHA256(baseContent),
			srv.URL+"/policies/p.yaml#sha256="+fetch.ComputeSHA256(policyContent),
			srv.URL+"/"),
		"config.yaml": fmt.Sprintf("allowed_remote_resources:\n  - %q\n", srv.URL+"/"),
	})

	before, after := lockThenReplay(t, dir, policy, []string{srv.URL + "/"}, nil)

	assert.Empty(t, after.Skills, "a host file must not become a skill")
	require.Len(t, after.HostFiles, 1)
	assert.Equal(t, before.HostFiles[0].Src, after.HostFiles[0].Src)
}

// The lock pins every overlay's files, but a run fetches only those of the
// overlays that match. On a machine whose cache was filled by runs, not by
// `fullsend lock`, the other overlays' files are missing, and the lock must
// still be used.
func TestResolveFromLock_UnmatchedOverlayFilesNotCached(t *testing.T) {
	baseContent := []byte(`agent: agents/shared.md
role: test
overlays:
- when: 'runtime.forge == "github"'
  pre_script: scripts/github.sh
- when: 'runtime.forge == "gitlab"'
  pre_script: scripts/gitlab.sh
`)
	policyContent := []byte("# child policy\n")
	gitlabScript := []byte("#!/bin/sh\necho gitlab\n")
	srv, policy := newLockTestServer(t, map[string][]byte{
		"/harness/base.yaml": baseContent,
		"/agents/shared.md":  []byte("# shared agent\n"),
		"/scripts/github.sh": []byte("#!/bin/sh\necho github\n"),
		"/scripts/gitlab.sh": gitlabScript,
		"/policies/p.yaml":   policyContent,
	})
	allowlist := []string{srv.URL + "/"}

	dir := t.TempDir()
	writeTestFiles(t, dir, map[string]string{
		"harness/code.yaml": fmt.Sprintf("base: %q\npolicy: %q\nallowed_remote_resources:\n  - %q\n",
			srv.URL+"/harness/base.yaml#sha256="+fetch.ComputeSHA256(baseContent),
			srv.URL+"/policies/p.yaml#sha256="+fetch.ComputeSHA256(policyContent),
			srv.URL+"/"),
		"config.yaml": fmt.Sprintf("allowed_remote_resources:\n  - %q\n", srv.URL+"/"),
	})
	prevPolicy := fetch.DefaultPolicy
	fetch.DefaultPolicy = policy
	lockErr := runLock(context.Background(), "code", dir, "", false, resolveFlags{}, ui.New(io.Discard))
	fetch.DefaultPolicy = prevPolicy
	require.NoError(t, lockErr)

	// Another machine: an earlier run cached the policy, nothing else is there.
	require.NoError(t, os.RemoveAll(filepath.Join(dir, ".fullsend-cache")))
	require.NoError(t, fetch.CachePut(dir, srv.URL+"/policies/p.yaml", policyContent))

	harnessPath := filepath.Join(dir, "harness", "code.yaml")
	state, err := readRunLock(dir, "code", harnessPath, nil)
	require.NoError(t, err)
	require.NotNil(t, state.entry)
	require.False(t, state.stale)
	h, _, err := harness.LoadWithBase(context.Background(), harnessPath, harness.ComposeOpts{
		WorkspaceRoot:         dir,
		FetchPolicy:           policy,
		ForgePlatform:         "github",
		OrgAllowlist:          allowlist,
		LockedPins:            state.pins,
		SkipUnmatchedOverlays: true,
	})
	require.NoError(t, err)
	require.NoError(t, h.ResolveRelativeTo(dir))
	cached, _, err := fetch.CacheGet(dir, fetch.ComputeSHA256(gitlabScript))
	require.NoError(t, err)
	require.Nil(t, cached, "the run must not have fetched the GitLab script")
	preScript := h.PreScript

	// An entry that also stands for the harness's own URL is needed.
	for _, field := range []string{"agent", "policy"} {
		needed := *h
		if field == "agent" {
			needed.Agent = srv.URL + "/scripts/gitlab.sh"
		} else {
			needed.Policy = srv.URL + "/scripts/gitlab.sh"
		}
		_, err = resolveFromLock(&needed, state.entry, "fullsend lock --update", dir, allowlist, false, true, ui.New(io.Discard))
		require.ErrorContains(t, err, "has no entry of its own")
	}

	// Otherwise it is skipped, and so is an overlay's directory.
	entry := *state.entry
	entry.Dependencies = append(entry.Dependencies[:len(entry.Dependencies):len(entry.Dependencies)], lock.DependencyEntry{
		Field:  "overlays[1].skills[0]",
		URL:    srv.URL + "/skills/gitlab",
		SHA256: strings.Repeat("a", 64),
		Type:   "directory",
	})
	result, err := resolveFromLock(h, &entry, "fullsend lock --update", dir, allowlist, false, true, ui.New(io.Discard))
	require.NoError(t, err)
	assert.Equal(t, preScript, h.PreScript)
	got, err := os.ReadFile(h.Policy)
	require.NoError(t, err)
	assert.Equal(t, policyContent, got)
	for _, d := range result.Deps {
		assert.NotContains(t, d.Field, "overlays[1]")
	}
}
