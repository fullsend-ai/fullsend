package cli

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/fetch"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/gitfetch"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/lock"
	"github.com/fullsend-ai/fullsend/internal/resolve"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

func newLockTestServer(t *testing.T, contents map[string][]byte) (*httptest.Server, fetch.FetchPolicy) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if data, ok := contents[r.URL.Path]; ok {
			w.Write(data)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	hostPort := strings.TrimPrefix(srv.URL, "https://")
	hostname, port, _ := net.SplitHostPort(hostPort)

	tlsCfg := srv.TLS.Clone()
	tlsCfg.InsecureSkipVerify = true

	return srv, fetch.NewTestPolicy(tlsCfg, []string{hostname}, []string{port})
}

func setupLockTestDir(t *testing.T, srv *httptest.Server, agentHash, policyHash string) string {
	t.Helper()
	dir := t.TempDir()

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))

	harnessContent := fmt.Sprintf(`agent: "%s/agents/code.md#sha256=%s"
role: test
policy: "%s/policies/sandbox.yaml#sha256=%s"
allowed_remote_resources:
  - "%s/"
`, srv.URL, agentHash, srv.URL, policyHash, srv.URL)

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "code.yaml"),
		[]byte(harnessContent),
		0o644,
	))

	orgConfig := fmt.Sprintf(`allowed_remote_resources:
  - "%s/"
`, srv.URL)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte(orgConfig),
		0o644,
	))

	return dir
}

func TestRunLock_GeneratesLockFile(t *testing.T) {
	agentContent := []byte("You are a coding agent.")
	agentHash := fetch.ComputeSHA256(agentContent)
	policyContent := []byte("sandbox: strict")
	policyHash := fetch.ComputeSHA256(policyContent)

	srv, policy := newLockTestServer(t, map[string][]byte{
		"/agents/code.md":        agentContent,
		"/policies/sandbox.yaml": policyContent,
	})

	dir := setupLockTestDir(t, srv, agentHash, policyHash)

	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = fetch.FetchPolicy{} }()

	printer := ui.New(os.Stdout)
	err := runLock(context.Background(), "code", dir, "", false, resolveFlags{}, printer)
	require.NoError(t, err)

	lockPath := filepath.Join(dir, "lock.yaml")
	lf, err := lock.Load(lockPath)
	require.NoError(t, err)
	require.NotNil(t, lf)

	entry := lf.Lookup("code")
	require.NotNil(t, entry)
	assert.Equal(t, "harness/code.yaml", entry.Source)
	assert.NotEmpty(t, entry.SHA256)
	require.Len(t, entry.Dependencies, 2)

	assert.Equal(t, "agent", entry.Dependencies[0].Field)
	assert.Equal(t, fmt.Sprintf("%s/agents/code.md", srv.URL), entry.Dependencies[0].URL)
	assert.Equal(t, agentHash, entry.Dependencies[0].SHA256)

	assert.Equal(t, "policy", entry.Dependencies[1].Field)
	assert.Equal(t, fmt.Sprintf("%s/policies/sandbox.yaml", srv.URL), entry.Dependencies[1].URL)
	assert.Equal(t, policyHash, entry.Dependencies[1].SHA256)
}

func TestRunLock_SkillDirectoryType(t *testing.T) {
	agentContent := []byte("You are a coding agent.")
	agentHash := fetch.ComputeSHA256(agentContent)

	skillMD := []byte("# Test skill\nA test skill.")
	helperSh := []byte("#!/bin/bash\necho hello")
	skillFiles := map[string][]byte{
		"SKILL.md":          skillMD,
		"scripts/helper.sh": helperSh,
	}
	treeHash := fetch.ComputeTreeHash(skillFiles)

	srv, policy := newLockTestServer(t, map[string][]byte{
		"/agents/code.md": agentContent,
	})

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))

	skillURL := fmt.Sprintf("https://github.com/test-org/test-repo/tree/main/skills/test#sha256=%s", treeHash)
	harnessContent := fmt.Sprintf(`agent: "%s/agents/code.md#sha256=%s"
role: test
skills:
  - "%s"
allowed_remote_resources:
  - "%s/"
  - "https://github.com/test-org/"
`, srv.URL, agentHash, skillURL, srv.URL)

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "code.yaml"),
		[]byte(harnessContent),
		0o644,
	))

	orgConfig := fmt.Sprintf(`allowed_remote_resources:
  - "%s/"
  - "https://github.com/test-org/"
`, srv.URL)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte(orgConfig),
		0o644,
	))

	fakeFetcher := func(_ context.Context, _, _, _, _ string) (map[string][]byte, error) {
		return skillFiles, nil
	}

	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = fetch.FetchPolicy{} }()

	printer := ui.New(os.Stdout)
	err := runLock(context.Background(), "code", dir, "", false, resolveFlags{treeFetcher: gitfetch.TreeFetchFunc(fakeFetcher)}, printer)
	require.NoError(t, err)

	lockPath := filepath.Join(dir, "lock.yaml")
	lf, err := lock.Load(lockPath)
	require.NoError(t, err)
	require.NotNil(t, lf)

	entry := lf.Lookup("code")
	require.NotNil(t, entry)

	var skillDep *lock.DependencyEntry
	for i := range entry.Dependencies {
		if strings.HasPrefix(entry.Dependencies[i].Field, "skills[") {
			skillDep = &entry.Dependencies[i]
			break
		}
	}
	require.NotNil(t, skillDep, "should have a skill dependency")
	assert.Equal(t, "directory", skillDep.Type)
	assert.Equal(t, treeHash, skillDep.SHA256)
	require.Len(t, skillDep.Files, 2)

	fileNames := make([]string, len(skillDep.Files))
	for i, f := range skillDep.Files {
		fileNames[i] = f.Path
	}
	assert.Contains(t, fileNames, "SKILL.md")
	assert.Contains(t, fileNames, "scripts/helper.sh")
}

func TestRunLock_SkillDirectoryRoundTrip(t *testing.T) {
	agentContent := []byte("You are a coding agent.")
	agentHash := fetch.ComputeSHA256(agentContent)

	skillMD := []byte("# Test skill\nA test skill.")
	helperSh := []byte("#!/bin/bash\necho hello")
	skillFiles := map[string][]byte{
		"SKILL.md":          skillMD,
		"scripts/helper.sh": helperSh,
	}
	treeHash := fetch.ComputeTreeHash(skillFiles)

	srv, policy := newLockTestServer(t, map[string][]byte{
		"/agents/code.md": agentContent,
	})

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))

	skillURL := fmt.Sprintf("https://github.com/test-org/test-repo/tree/main/skills/test#sha256=%s", treeHash)
	harnessContent := fmt.Sprintf(`agent: "%s/agents/code.md#sha256=%s"
role: test
skills:
  - "%s"
allowed_remote_resources:
  - "%s/"
  - "https://github.com/test-org/"
`, srv.URL, agentHash, skillURL, srv.URL)

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "code.yaml"),
		[]byte(harnessContent),
		0o644,
	))

	orgConfig := fmt.Sprintf(`allowed_remote_resources:
  - "%s/"
  - "https://github.com/test-org/"
`, srv.URL)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte(orgConfig),
		0o644,
	))

	fakeFetcher := func(_ context.Context, _, _, _, _ string) (map[string][]byte, error) {
		return skillFiles, nil
	}

	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = fetch.FetchPolicy{} }()

	printer := ui.New(os.Stdout)

	// Step 1: Generate the lock file.
	err := runLock(context.Background(), "code", dir, "", false, resolveFlags{treeFetcher: gitfetch.TreeFetchFunc(fakeFetcher)}, printer)
	require.NoError(t, err)

	lockPath := filepath.Join(dir, "lock.yaml")
	lf, err := lock.Load(lockPath)
	require.NoError(t, err)
	entry := lf.Lookup("code")
	require.NotNil(t, entry)

	// Step 2: Reload the harness (runLock mutated it) and resolve from lock.
	h2, err := harness.Load(filepath.Join(dir, "harness", "code.yaml"))
	require.NoError(t, err)
	require.NoError(t, h2.ResolveRelativeTo(dir))

	lockResult, err := resolveFromLock(h2, entry, "fullsend lock --update", dir, nil, false, true, printer)
	require.NoError(t, err)

	// Verify the round-trip: agent resolved as file, skill resolved as directory.
	require.Len(t, lockResult.Deps, 2)

	var agentDep, skillDep *resolve.Dependency
	for i := range lockResult.Deps {
		switch {
		case lockResult.Deps[i].Field == "agent":
			agentDep = &lockResult.Deps[i]
		case strings.HasPrefix(lockResult.Deps[i].Field, "skills["):
			skillDep = &lockResult.Deps[i]
		}
	}
	require.NotNil(t, agentDep, "should have agent dependency")
	require.NotNil(t, skillDep, "should have skill dependency")

	assert.Equal(t, "file", agentDep.Type)
	assert.True(t, agentDep.CacheHit)

	assert.Equal(t, "directory", skillDep.Type)
	assert.Equal(t, treeHash, skillDep.SHA256)
	assert.True(t, skillDep.CacheHit)
	assert.Equal(t, "test", filepath.Base(h2.Skills[0].Source), "skill path basename should be the skill directory name")
}

func TestRunLock_NoURLReferences(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))

	harnessContent := `agent: agents/code.md
role: test
skills:
  - skills/rust
`
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "local.yaml"),
		[]byte(harnessContent),
		0o644,
	))

	printer := ui.New(os.Stdout)
	err := runLock(context.Background(), "local", dir, "", false, resolveFlags{}, printer)
	require.NoError(t, err)

	_, err = os.Stat(filepath.Join(dir, "lock.yaml"))
	assert.True(t, os.IsNotExist(err), "lock file should not be created for local-only harness")
}

func TestRunLock_FetchOnlyHarnessRemoteResourcesNotSubset(t *testing.T) {
	// A harness with no URL references that opts into runtime fetching
	// (allow_runtime_fetch + allowed_remote_resources) still starts the
	// fetch service at run time, so lock must check its allowlist against
	// config.yaml's — not only when HasURLReferences() is true (#9291).
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))

	harnessContent := `agent: agents/code.md
role: test
allow_runtime_fetch: true
allowed_remote_resources:
  - "https://disallowed.example.com/"
`
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "local.yaml"),
		[]byte(harnessContent),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("version: \"1\"\nallowed_remote_resources:\n  - \"https://allowed.example.com/\"\n"),
		0o644,
	))

	printer := ui.New(os.Stdout)
	err := runLock(context.Background(), "local", dir, "", false, resolveFlags{}, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "validating allowed remote resources")
	assert.Contains(t, err.Error(), `"https://disallowed.example.com/" is not covered by the org allowlist`)
}

func TestRunLock_AlreadyUpToDate(t *testing.T) {
	agentContent := []byte("You are a coding agent.")
	agentHash := fetch.ComputeSHA256(agentContent)
	policyContent := []byte("sandbox: strict")
	policyHash := fetch.ComputeSHA256(policyContent)

	srv, policy := newLockTestServer(t, map[string][]byte{
		"/agents/code.md":        agentContent,
		"/policies/sandbox.yaml": policyContent,
	})

	dir := setupLockTestDir(t, srv, agentHash, policyHash)

	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = fetch.FetchPolicy{} }()

	printer := ui.New(os.Stdout)

	// First lock.
	require.NoError(t, runLock(context.Background(), "code", dir, "", false, resolveFlags{}, printer))

	// Second lock without --update should detect it's current.
	require.NoError(t, runLock(context.Background(), "code", dir, "", false, resolveFlags{}, printer))

	// Verify lock file still exists and is valid.
	lf, err := lock.Load(filepath.Join(dir, "lock.yaml"))
	require.NoError(t, err)
	require.NotNil(t, lf.Lookup("code"))
}

func TestRunLock_UpdateForceReResolve(t *testing.T) {
	agentContent := []byte("You are a coding agent.")
	agentHash := fetch.ComputeSHA256(agentContent)
	policyContent := []byte("sandbox: strict")
	policyHash := fetch.ComputeSHA256(policyContent)

	srv, policy := newLockTestServer(t, map[string][]byte{
		"/agents/code.md":        agentContent,
		"/policies/sandbox.yaml": policyContent,
	})

	dir := setupLockTestDir(t, srv, agentHash, policyHash)

	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = fetch.FetchPolicy{} }()

	printer := ui.New(os.Stdout)

	// First lock.
	require.NoError(t, runLock(context.Background(), "code", dir, "", false, resolveFlags{}, printer))

	lf1, _ := lock.Load(filepath.Join(dir, "lock.yaml"))
	entry1 := lf1.Lookup("code")
	resolvedAt1 := entry1.ResolvedAt

	// Second lock with --update should re-resolve.
	require.NoError(t, runLock(context.Background(), "code", dir, "", true, resolveFlags{}, printer))

	lf2, _ := lock.Load(filepath.Join(dir, "lock.yaml"))
	entry2 := lf2.Lookup("code")

	assert.True(t, entry2.ResolvedAt.After(resolvedAt1) || entry2.ResolvedAt.Equal(resolvedAt1))
}

func TestRunLock_MultiForgeLockAllVariants(t *testing.T) {
	agentContent := []byte("You are a coding agent.")
	agentHash := fetch.ComputeSHA256(agentContent)
	policyContent := []byte("sandbox: strict")
	policyHash := fetch.ComputeSHA256(policyContent)

	srv, policy := newLockTestServer(t, map[string][]byte{
		"/agents/code.md":        agentContent,
		"/policies/sandbox.yaml": policyContent,
	})

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))

	// Forge overrides use local skills (no URL validation needed) and the
	// agent/policy URLs are shared. Each variant adds a different pre_script.
	harnessContent := fmt.Sprintf(`agent: "%s/agents/code.md#sha256=%s"
role: test
policy: "%s/policies/sandbox.yaml#sha256=%s"
allowed_remote_resources:
  - "%s/"
forge:
  github:
    pre_script: scripts/gh-pre.sh
  gitlab:
    pre_script: scripts/gl-pre.sh
`, srv.URL, agentHash, srv.URL, policyHash, srv.URL)

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "multi.yaml"),
		[]byte(harnessContent),
		0o644,
	))

	orgConfig := fmt.Sprintf("allowed_remote_resources:\n  - \"%s/\"\n", srv.URL)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(orgConfig), 0o644))

	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = fetch.FetchPolicy{} }()

	printer := ui.New(os.Stdout)
	err := runLock(context.Background(), "multi", dir, "", false, resolveFlags{}, printer)
	require.NoError(t, err)

	lf, err := lock.Load(filepath.Join(dir, "lock.yaml"))
	require.NoError(t, err)

	entry := lf.Lookup("multi")
	require.NotNil(t, entry)

	// Both variants share the same agent+policy URLs → 2 deps (deduped).
	assert.Equal(t, 2, len(entry.Dependencies))

	urls := make(map[string]bool)
	for _, dep := range entry.Dependencies {
		urls[dep.URL] = true
	}
	assert.True(t, urls[fmt.Sprintf("%s/agents/code.md", srv.URL)])
	assert.True(t, urls[fmt.Sprintf("%s/policies/sandbox.yaml", srv.URL)])
}

func TestRunLock_ForgeSelectsSingleVariant(t *testing.T) {
	agentContent := []byte("You are a coding agent.")
	agentHash := fetch.ComputeSHA256(agentContent)
	policyContent := []byte("sandbox: strict")
	policyHash := fetch.ComputeSHA256(policyContent)

	srv, policy := newLockTestServer(t, map[string][]byte{
		"/agents/code.md":        agentContent,
		"/policies/sandbox.yaml": policyContent,
	})

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))

	harnessContent := fmt.Sprintf(`agent: "%s/agents/code.md#sha256=%s"
role: test
policy: "%s/policies/sandbox.yaml#sha256=%s"
allowed_remote_resources:
  - "%s/"
forge:
  github:
    pre_script: scripts/gh-pre.sh
  gitlab:
    pre_script: scripts/gl-pre.sh
`, srv.URL, agentHash, srv.URL, policyHash, srv.URL)

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "single.yaml"),
		[]byte(harnessContent),
		0o644,
	))

	orgConfig := fmt.Sprintf("allowed_remote_resources:\n  - \"%s/\"\n", srv.URL)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(orgConfig), 0o644))

	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = fetch.FetchPolicy{} }()

	printer := ui.New(os.Stdout)
	// Lock only the github variant — should still lock all URL deps.
	err := runLock(context.Background(), "single", dir, "github", false, resolveFlags{}, printer)
	require.NoError(t, err)

	lf, err := lock.Load(filepath.Join(dir, "lock.yaml"))
	require.NoError(t, err)

	entry := lf.Lookup("single")
	require.NotNil(t, entry)

	// Single variant still resolves agent+policy URLs.
	assert.Equal(t, 2, len(entry.Dependencies))
}

func TestRunLock_ForgeDeduplicatesAcrossVariants(t *testing.T) {
	agentContent := []byte("You are a coding agent.")
	agentHash := fetch.ComputeSHA256(agentContent)
	policyContent := []byte("sandbox: strict")
	policyHash := fetch.ComputeSHA256(policyContent)

	srv, policy := newLockTestServer(t, map[string][]byte{
		"/agents/code.md":        agentContent,
		"/policies/sandbox.yaml": policyContent,
	})

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))

	// Both forge variants share the same base agent+policy URLs. Each variant
	// adds a different local pre_script. The lock should deduplicate the
	// shared URLs across variants.
	harnessContent := fmt.Sprintf(`agent: "%s/agents/code.md#sha256=%s"
role: test
policy: "%s/policies/sandbox.yaml#sha256=%s"
allowed_remote_resources:
  - "%s/"
forge:
  github:
    pre_script: scripts/gh-pre.sh
  gitlab:
    pre_script: scripts/gl-pre.sh
`, srv.URL, agentHash, srv.URL, policyHash, srv.URL)

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "dedup.yaml"),
		[]byte(harnessContent),
		0o644,
	))

	orgConfig := fmt.Sprintf("allowed_remote_resources:\n  - \"%s/\"\n", srv.URL)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(orgConfig), 0o644))

	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = fetch.FetchPolicy{} }()

	printer := ui.New(os.Stdout)
	err := runLock(context.Background(), "dedup", dir, "", false, resolveFlags{}, printer)
	require.NoError(t, err)

	lf, err := lock.Load(filepath.Join(dir, "lock.yaml"))
	require.NoError(t, err)

	entry := lf.Lookup("dedup")
	require.NotNil(t, entry)

	// Agent + policy = 2 deps (deduped across both forge variants).
	assert.Equal(t, 2, len(entry.Dependencies))
}

func TestResolveFromLock_Success(t *testing.T) {
	agentContent := []byte("You are a coding agent.")
	agentHash := fetch.ComputeSHA256(agentContent)

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, "https://example.com/agents/code.md", agentContent))

	entry := &lock.HarnessLock{
		Source: "harness/code.yaml",
		SHA256: "abc",
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "agent",
				URL:    "https://example.com/agents/code.md",
				SHA256: agentHash,
			},
		},
	}

	h := &harness.Harness{
		Agent:                  "https://example.com/agents/code.md#sha256=" + agentHash,
		AllowedRemoteResources: []string{"https://example.com/", "https://github.com/"},
	}

	printer := ui.New(os.Stdout)
	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.NoError(t, err)
	require.Len(t, lockResult.Deps, 1)

	assert.Equal(t, "agent", lockResult.Deps[0].Field)
	assert.Equal(t, agentHash, lockResult.Deps[0].SHA256)
	assert.True(t, lockResult.Deps[0].CacheHit)
	assert.True(t, strings.HasSuffix(h.Agent, "/content"))
}

func TestResolveFromLock_MissingCache(t *testing.T) {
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
		AllowedRemoteResources: []string{"https://example.com/", "https://github.com/"},
	}

	printer := ui.New(os.Stdout)
	_, err := resolveFromLock(h, entry, "fullsend lock --update", t.TempDir(), nil, false, true, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not in cache")
}

func TestResolveFromLock_SkillSlots(t *testing.T) {
	skillA := []byte("skill A content")
	hashA := fetch.ComputeSHA256(skillA)
	skillB := []byte("skill B content")
	hashB := fetch.ComputeSHA256(skillB)

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, "https://example.com/skills/a", skillA))
	require.NoError(t, fetch.CachePut(root, "https://example.com/skills/b", skillB))

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{Field: "skills[0]", URL: "https://example.com/skills/a", SHA256: hashA},
			{Field: "skills[1]", URL: "https://example.com/skills/b", SHA256: hashB},
		},
	}

	h := &harness.Harness{
		Agent:                  "agents/code.md",
		Skills:                 []harness.SkillEntry{{Source: "https://example.com/skills/a#sha256=" + hashA}, {Source: "https://example.com/skills/b#sha256=" + hashB}},
		AllowedRemoteResources: []string{"https://example.com/", "https://github.com/"},
	}

	printer := ui.New(os.Stdout)
	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.NoError(t, err)
	require.Len(t, lockResult.Deps, 2)

	assert.True(t, strings.HasSuffix(h.Skills[0].Source, "/content"))
	assert.True(t, strings.HasSuffix(h.Skills[1].Source, "/content"))
}

// TestResolveFromLock_SkillPinMismatch checks that a skill whose #sha256 pin
// differs from the locked hash fails replay instead of running the locked
// revision: the lock keeps one pin per URL across forge variants (#8988).
func TestResolveFromLock_SkillPinMismatch(t *testing.T) {
	const skillURL = "https://example.com/skills/a"
	content := []byte("skill A content")
	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, skillURL, content))
	entry := &lock.HarnessLock{Dependencies: []lock.DependencyEntry{
		{Field: "skills[0]", URL: skillURL, SHA256: fetch.ComputeSHA256(content)},
	}}
	otherSource := skillURL + "#sha256=" + fetch.ComputeSHA256([]byte("another revision"))
	h := &harness.Harness{
		Agent:                  "agents/code.md",
		Skills:                 []harness.SkillEntry{{Source: otherSource}},
		AllowedRemoteResources: []string{"https://example.com/"},
	}

	_, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "pinned to another revision than the lock file records")
	assert.Equal(t, otherSource, h.Skills[0].Source, "the run must keep its pinned URL to resolve without the lock")
}

func TestResolveFromLock_TransitiveDeps(t *testing.T) {
	skillContent := []byte("transitive skill")
	skillHash := fetch.ComputeSHA256(skillContent)

	mainContent := []byte("main skill")
	mainHash := fetch.ComputeSHA256(mainContent)

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, "https://example.com/skills/transitive", skillContent))
	require.NoError(t, fetch.CachePut(root, "https://example.com/main", mainContent))

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{Field: "skills[0]", URL: "https://example.com/main", SHA256: mainHash},
			{Field: "skills[https://example.com/main:dep0]", URL: "https://example.com/skills/transitive", SHA256: skillHash},
		},
	}

	h := &harness.Harness{
		Agent: "agents/code.md",
		// The transitive dependency's parent skill is part of the harness.
		Skills:                 []harness.SkillEntry{{Source: "https://example.com/main"}},
		AllowedRemoteResources: []string{"https://example.com/", "https://github.com/"},
	}

	printer := ui.New(os.Stdout)
	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.NoError(t, err)
	require.Len(t, lockResult.Deps, 2)

	// The parent is replaced by its cached path; transitive deps are
	// appended as new skill entries.
	require.Len(t, h.Skills, 2)
	assert.True(t, strings.HasSuffix(h.Skills[0].Source, "/content"))
	assert.True(t, strings.HasSuffix(h.Skills[1].Source, "/content"))
}

func TestResolveFromLock_DiamondDependency(t *testing.T) {
	// Same URL appears as transitive dep in the lock but also as a direct
	// skill URL in the harness. The direct URL should be filtered out
	// (the transitive dep covers it).
	sharedContent := []byte("shared skill content")
	sharedHash := fetch.ComputeSHA256(sharedContent)

	parentContent := []byte("parent skill content")
	parentHash := fetch.ComputeSHA256(parentContent)

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, "https://example.com/skills/shared.md", sharedContent))
	require.NoError(t, fetch.CachePut(root, "https://example.com/parent", parentContent))

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{Field: "skills[0]", URL: "https://example.com/parent", SHA256: parentHash},
			{Field: "skills[https://example.com/parent:dep0]", URL: "https://example.com/skills/shared.md", SHA256: sharedHash},
		},
	}

	h := &harness.Harness{
		Agent: "agents/code.md",
		Skills: []harness.SkillEntry{
			{Source: "https://example.com/parent"},
			{Source: "https://example.com/skills/shared.md#sha256=" + sharedHash},
		},
		AllowedRemoteResources: []string{"https://example.com/", "https://github.com/"},
	}

	printer := ui.New(os.Stdout)
	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.NoError(t, err)
	require.Len(t, lockResult.Deps, 2)

	// The direct URL reference should be filtered out.
	// Only the parent and the transitive dep (appended) should remain.
	require.Len(t, h.Skills, 2)
	sharedPath := lockResult.Deps[1].LocalPath
	assert.True(t, strings.HasSuffix(h.Skills[0].Source, "/content"))
	assert.Equal(t, sharedPath, h.Skills[1].Source)
}

func TestResolveFromLock_OverrideSlots(t *testing.T) {
	overrideContent := []byte("custom security agent")
	overrideHash := fetch.ComputeSHA256(overrideContent)

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, "https://example.com/overrides/security.md", overrideContent))

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "skills[0].overrides[sub-agents/security.md]",
				URL:    "https://example.com/overrides/security.md",
				SHA256: overrideHash,
			},
		},
	}

	h := &harness.Harness{
		Agent: "agents/code.md",
		Skills: []harness.SkillEntry{{
			Source:    "skills/pr-review",
			Overrides: map[string]*string{"sub-agents/security.md": strPtr("https://example.com/overrides/security.md#sha256=" + overrideHash)},
		}},
		AllowedRemoteResources: []string{"https://example.com/"},
	}

	printer := ui.New(os.Stdout)
	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.NoError(t, err)
	require.Len(t, lockResult.Deps, 1)

	require.NotNil(t, h.Skills[0].Overrides)
	require.Contains(t, h.Skills[0].Overrides, "sub-agents/security.md")
	assert.True(t, strings.HasSuffix(*h.Skills[0].Overrides["sub-agents/security.md"], "/content"))
}

func TestResolveFromLock_OverrideSlotsPreservesExisting(t *testing.T) {
	overrideA := []byte("override A")
	hashA := fetch.ComputeSHA256(overrideA)
	overrideB := []byte("override B")
	hashB := fetch.ComputeSHA256(overrideB)

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, "https://example.com/overrides/a.md", overrideA))
	require.NoError(t, fetch.CachePut(root, "https://example.com/overrides/b.md", overrideB))

	existing := "local/existing.md"
	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{Field: "skills[0].overrides[sub-agents/a.md]", URL: "https://example.com/overrides/a.md", SHA256: hashA},
			{Field: "skills[0].overrides[sub-agents/b.md]", URL: "https://example.com/overrides/b.md", SHA256: hashB},
		},
	}

	h := &harness.Harness{
		Agent: "agents/code.md",
		Skills: []harness.SkillEntry{{
			Source: "skills/pr-review",
			Overrides: map[string]*string{
				"sub-agents/local.md": &existing,
				"sub-agents/a.md":     strPtr("https://example.com/overrides/a.md#sha256=" + hashA),
				"sub-agents/b.md":     strPtr("https://example.com/overrides/b.md#sha256=" + hashB),
			},
		}},
		AllowedRemoteResources: []string{"https://example.com/"},
	}

	printer := ui.New(os.Stdout)
	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.NoError(t, err)
	require.Len(t, lockResult.Deps, 2)

	require.Len(t, h.Skills[0].Overrides, 3)
	assert.Equal(t, "local/existing.md", *h.Skills[0].Overrides["sub-agents/local.md"])
	assert.True(t, strings.HasSuffix(*h.Skills[0].Overrides["sub-agents/a.md"], "/content"))
	assert.True(t, strings.HasSuffix(*h.Skills[0].Overrides["sub-agents/b.md"], "/content"))
}

// runLock and resolve keep one lock entry per URL, so an override URL can be
// recorded under any field. The replay maps it by URL (#8974).
func TestResolveFromLock_OverrideURLRecordedUnderOtherField(t *testing.T) {
	agentContent := []byte("# shared agent")
	agentHash := fetch.ComputeSHA256(agentContent)
	forgeX := []byte("forge x")
	forgeHash := fetch.ComputeSHA256(forgeX)
	const agentURL = "https://example.com/agents/shared.md"
	const forgeURL = "https://example.com/overrides/forge-x.md"

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, agentURL, agentContent))
	require.NoError(t, fetch.CachePut(root, forgeURL, forgeX))
	entry := &lock.HarnessLock{Dependencies: []lock.DependencyEntry{
		{Field: "agent", URL: agentURL, SHA256: agentHash},
		{Field: "forge.github.skills[0].overrides[sub-agents/y.md]", URL: forgeURL, SHA256: forgeHash},
	}}

	h := &harness.Harness{
		Agent: agentURL + "#sha256=" + agentHash,
		Skills: []harness.SkillEntry{{
			Source: "skills/pr-review",
			Overrides: map[string]*string{
				"sub-agents/x.md": strPtr(agentURL + "#sha256=" + agentHash),
				"sub-agents/y.md": strPtr(forgeURL),
			},
		}},
		AllowedRemoteResources: []string{"https://example.com/"},
	}
	_, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
	require.NoError(t, err)

	for key, want := range map[string][]byte{"sub-agents/x.md": agentContent, "sub-agents/y.md": forgeX} {
		got := h.Skills[0].Overrides[key]
		require.NotNil(t, got, key)
		require.False(t, harness.IsURL(*got), "%s still a URL: %s", key, *got)
		data, err := os.ReadFile(*got)
		require.NoError(t, err, key)
		assert.Equal(t, string(want), string(data), key)
	}
}

// A URL override with no lock entry fails the replay with the harness
// unchanged, so run falls back to normal resolution.
func TestResolveFromLock_OverrideURLMissingFromLock(t *testing.T) {
	agentContent := []byte("# agent")
	agentHash := fetch.ComputeSHA256(agentContent)
	const agentURL = "https://example.com/agents/code.md"
	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, agentURL, agentContent))
	entry := &lock.HarnessLock{Dependencies: []lock.DependencyEntry{
		{Field: "agent", URL: agentURL, SHA256: agentHash},
	}}

	const missing = "https://example.com/overrides/missing.md"
	newHarness := func() *harness.Harness {
		return &harness.Harness{
			Agent: agentURL,
			Skills: []harness.SkillEntry{{
				Source:    "skills/pr-review",
				Overrides: map[string]*string{"sub-agents/x.md": strPtr(missing)},
			}},
			AllowedRemoteResources: []string{"https://example.com/"},
		}
	}
	h := newHarness()
	// An independent copy: no slice, map or pointer is shared with h.
	want := newHarness()
	_, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
	require.Error(t, err)
	assert.Contains(t, err.Error(), `skills[0]: override "sub-agents/x.md" URL `+missing+" has no entry in the lock file (it may come from an overlay that did not match at lock time); resolving without the lock")
	assert.Equal(t, want, h, "the harness is unchanged")
}

func TestResolveFromLock_OverrideDoesNotCorruptSource(t *testing.T) {
	overrideContent := []byte("override content")
	overrideHash := fetch.ComputeSHA256(overrideContent)

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, "https://example.com/overrides/x.md", overrideContent))

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{Field: "skills[0].overrides[sub-agents/x.md]", URL: "https://example.com/overrides/x.md", SHA256: overrideHash},
		},
	}

	h := &harness.Harness{
		Agent:                  "agents/code.md",
		Skills:                 []harness.SkillEntry{{Source: "skills/pr-review"}},
		AllowedRemoteResources: []string{"https://example.com/"},
	}

	printer := ui.New(os.Stdout)
	_, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.NoError(t, err)

	assert.Equal(t, "skills/pr-review", h.Skills[0].Source)
}

// A URL base and its child both override sub-agents/x.md on skill index 0,
// so their lock entries share the skills[0].overrides[...] field. After
// `fullsend lock` and an offline load, the replay maps cached override files
// by URL, so the merged harness keeps the child's override whatever the
// entry order (#8974). The lock format is unchanged, so each entry is also
// what an older fullsend wrote.
func TestRunLock_BaseAndChildOverrideSameFile(t *testing.T) {
	skillFiles := map[string][]byte{
		"SKILL.md":        []byte("---\nname: pr-review\n---\nbody\n"),
		"sub-agents/x.md": []byte("upstream x"),
	}
	treeHash := fetch.ComputeTreeHash(skillFiles)
	skillURL := "https://github.com/test-org/test-repo/tree/main/skills/pr-review#sha256=" + treeHash

	baseX := []byte("base x")
	childX := []byte("child x")
	baseContent := []byte(fmt.Sprintf(`agent: agents/shared.md
role: test
skills:
  - "%s":
      sub-agents/x.md: overrides/base-x.md
`, skillURL))
	baseHash := fetch.ComputeSHA256(baseContent)

	srv, policy := newLockTestServer(t, map[string][]byte{
		"/base.yaml":            baseContent,
		"/agents/shared.md":     []byte("# shared agent"),
		"/overrides/base-x.md":  baseX,
		"/overrides/child-x.md": childX,
	})
	fakeFetcher := func(_ context.Context, _, _, _, _ string) (map[string][]byte, error) {
		return skillFiles, nil
	}
	baseURL := srv.URL + "/overrides/base-x.md"
	childURL := srv.URL + "/overrides/child-x.md"

	for _, tc := range []struct {
		name          string
		childOverride string
		wantURLs      []string // override URLs the lock records
		want          []byte
		wantCached    bool // the override is the fetch cache's file
	}{
		{
			name:          "child URL override",
			childOverride: fmt.Sprintf("\"%s#sha256=%s\"", childURL, fetch.ComputeSHA256(childX)),
			wantURLs:      []string{baseURL, childURL},
			want:          childX,
		},
		{
			name:          "child local override",
			childOverride: "overrides/child-x.md",
			wantURLs:      []string{baseURL},
			want:          childX,
		},
		{
			// runLock keeps one entry per URL, the base's.
			name:          "child URL override names the base's URL",
			childOverride: fmt.Sprintf("\"%s#sha256=%s\"", baseURL, fetch.ComputeSHA256(baseX)),
			wantURLs:      []string{baseURL},
			want:          baseX,
			wantCached:    true,
		},
		{
			// The lock records the URL once, under the base's agent field.
			name:          "child URL override names the base agent's URL",
			childOverride: fmt.Sprintf("\"%s/agents/shared.md#sha256=%s\"", srv.URL, fetch.ComputeSHA256([]byte("# shared agent"))),
			wantURLs:      []string{baseURL},
			want:          []byte("# shared agent"),
			wantCached:    true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
			require.NoError(t, os.MkdirAll(filepath.Join(dir, "overrides"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "overrides", "child-x.md"), childX, 0o644))
			childContent := fmt.Sprintf(`base: "%s/base.yaml#sha256=%s"
skills:
  - "%s":
      sub-agents/x.md: %s
allowed_remote_resources:
  - "%s/"
  - "https://github.com/test-org/"
`, srv.URL, baseHash, skillURL, tc.childOverride, srv.URL)
			harnessPath := filepath.Join(dir, "harness", "code.yaml")
			require.NoError(t, os.WriteFile(harnessPath, []byte(childContent), 0o644))
			orgConfig := fmt.Sprintf("allowed_remote_resources:\n  - \"%s/\"\n  - \"https://github.com/test-org/\"\n", srv.URL)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(orgConfig), 0o644))

			fetch.DefaultPolicy = policy
			defer func() { fetch.DefaultPolicy = fetch.FetchPolicy{} }()
			printer := ui.New(io.Discard)
			require.NoError(t, runLock(context.Background(), "code", dir, "", false,
				resolveFlags{treeFetcher: gitfetch.TreeFetchFunc(fakeFetcher)}, printer))

			lf, err := lock.Load(filepath.Join(dir, "lock.yaml"))
			require.NoError(t, err)
			entry := lf.Lookup("code")
			require.NotNil(t, entry)
			var overrideURLs []string
			for _, d := range entry.Dependencies {
				if d.Field == "skills[0].overrides[sub-agents/x.md]" {
					overrideURLs = append(overrideURLs, d.URL)
				}
			}
			assert.ElementsMatch(t, tc.wantURLs, overrideURLs)

			reversed := *entry
			reversed.Dependencies = nil
			for i := len(entry.Dependencies) - 1; i >= 0; i-- {
				reversed.Dependencies = append(reversed.Dependencies, entry.Dependencies[i])
			}

			for _, e := range []struct {
				name  string
				entry *lock.HarnessLock
			}{{"lock order", entry}, {"reversed order", &reversed}} {
				// Offline load, as fullsend run does with a current lock entry.
				fetch.DefaultPolicy = fetch.FetchPolicy{Offline: true}
				h, _, err := harness.LoadWithBase(context.Background(), harnessPath, harness.ComposeOpts{
					WorkspaceRoot: dir,
					FetchPolicy:   fetch.FetchPolicy{Offline: true},
					OrgAllowlist:  []string{srv.URL + "/", "https://github.com/test-org/"},
				})
				require.NoError(t, err, e.name)
				require.NoError(t, h.ResolveRelativeTo(dir), e.name)
				_, err = resolveFromLock(h, e.entry, "fullsend lock --update", dir, nil, false, true, printer)
				require.NoError(t, err, e.name)

				require.Len(t, h.Skills, 1, e.name)
				got := h.Skills[0].Overrides["sub-agents/x.md"]
				require.NotNil(t, got, e.name)
				require.False(t, harness.IsURL(*got), "%s: override still a URL: %s", e.name, *got)
				data, err := os.ReadFile(*got)
				require.NoError(t, err, e.name)
				assert.Equal(t, string(tc.want), string(data), e.name)
				if tc.wantCached {
					cachePath, err := fetch.CachePath(dir, fetch.ComputeSHA256(tc.want))
					require.NoError(t, err)
					assert.Equal(t, filepath.Join(cachePath, "content"), *got, e.name)
				}
			}
		})
	}
}

func TestResolveFromLock_DirectoryType(t *testing.T) {
	skillMD := []byte("# Skill\nA test skill.")
	helperSh := []byte("#!/bin/bash\necho hello")
	skillFiles := map[string][]byte{
		"SKILL.md":          skillMD,
		"scripts/helper.sh": helperSh,
	}
	treeHash := fetch.ComputeTreeHash(skillFiles)

	root := t.TempDir()
	_, err := fetch.CachePutDir(root, "https://github.com/org/repo/tree/main/skills/test", skillFiles)
	require.NoError(t, err)

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "skills[0]",
				URL:    "https://github.com/org/repo/tree/main/skills/test",
				SHA256: treeHash,
				Type:   "directory",
				Files: []lock.FileEntry{
					{Path: "SKILL.md", SHA256: fetch.ComputeSHA256(skillMD)},
					{Path: "scripts/helper.sh", SHA256: fetch.ComputeSHA256(helperSh)},
				},
			},
		},
	}

	h := &harness.Harness{
		Agent:                  "agents/code.md",
		Skills:                 []harness.SkillEntry{{Source: "https://github.com/org/repo/tree/main/skills/test#sha256=" + treeHash}},
		AllowedRemoteResources: []string{"https://example.com/", "https://github.com/"},
	}

	printer := ui.New(os.Stdout)
	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.NoError(t, err)
	require.Len(t, lockResult.Deps, 1)

	assert.Equal(t, "directory", lockResult.Deps[0].Type)
	assert.Equal(t, treeHash, lockResult.Deps[0].SHA256)
	assert.True(t, lockResult.Deps[0].CacheHit)
	assert.Equal(t, "test", filepath.Base(h.Skills[0].Source), "skill basename must be the real skill name, not 'tree'")
}

func TestResolveFromLock_DirectoryTypeScript(t *testing.T) {
	scriptContent := []byte("#!/bin/bash\necho running")
	helperContent := []byte("#!/bin/bash\necho helper")
	files := map[string][]byte{
		"pre-code.sh": scriptContent,
		"helper.sh":   helperContent,
	}
	treeHash := fetch.ComputeTreeHash(files)

	root := t.TempDir()
	_, err := fetch.CachePutDir(root, "https://raw.githubusercontent.com/org/repo/main/scripts", files)
	require.NoError(t, err)

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "pre_script",
				URL:    "https://raw.githubusercontent.com/org/repo/main/scripts/pre-code.sh",
				SHA256: treeHash,
				Type:   "directory",
				Files: []lock.FileEntry{
					{Path: "pre-code.sh", SHA256: fetch.ComputeSHA256(scriptContent)},
					{Path: "helper.sh", SHA256: fetch.ComputeSHA256(helperContent)},
				},
			},
		},
	}

	// Replay only replaces a field that still holds the entry's URL.
	h := &harness.Harness{
		PreScript:              "https://raw.githubusercontent.com/org/repo/main/scripts/pre-code.sh",
		AllowedRemoteResources: []string{"https://raw.githubusercontent.com/"},
	}

	printer := ui.New(os.Stdout)
	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.NoError(t, err)
	require.Len(t, lockResult.Deps, 1)

	assert.Equal(t, "directory", lockResult.Deps[0].Type)
	assert.Equal(t, treeHash, lockResult.Deps[0].SHA256)
	assert.True(t, lockResult.Deps[0].CacheHit)

	// The harness field must point to the specific script file, not the tree root.
	assert.True(t, strings.HasSuffix(h.PreScript, "/pre-code.sh"),
		"expected PreScript to end with /pre-code.sh, got %s", h.PreScript)

	// The script file must be executable.
	info, err := os.Stat(h.PreScript)
	require.NoError(t, err)
	assert.True(t, info.Mode()&0o111 != 0, "script should be executable")
}

func TestResolveFromLock_EmptyTypeDefaultsToFile(t *testing.T) {
	content := []byte("skill content")
	hash := fetch.ComputeSHA256(content)

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, "https://example.com/skills/a", content))

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "skills[0]",
				URL:    "https://example.com/skills/a",
				SHA256: hash,
				Type:   "", // pre-directory-model lock file
			},
		},
	}

	h := &harness.Harness{
		Agent:                  "agents/code.md",
		Skills:                 []harness.SkillEntry{{Source: "https://example.com/skills/a#sha256=" + hash}},
		AllowedRemoteResources: []string{"https://example.com/", "https://github.com/"},
	}

	printer := ui.New(os.Stdout)
	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.NoError(t, err)
	require.Len(t, lockResult.Deps, 1)
	assert.Equal(t, "file", lockResult.Deps[0].Type, "empty Type should default to file for backward compatibility")
}

func TestResolveFromLock_TransitivePolicySkipped(t *testing.T) {
	policyContent := []byte("transitive policy content")
	policyHash := fetch.ComputeSHA256(policyContent)

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, "https://example.com/policies/transitive.yaml", policyContent))

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{Field: "policy[https://example.com/skills/main]", URL: "https://example.com/policies/transitive.yaml", SHA256: policyHash},
		},
	}

	h := &harness.Harness{
		Agent:                  "agents/code.md",
		Skills:                 []harness.SkillEntry{},
		AllowedRemoteResources: []string{"https://example.com/", "https://github.com/"},
	}

	printer := ui.New(os.Stdout)
	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.NoError(t, err)
	require.Len(t, lockResult.Deps, 1)

	// Transitive policy should NOT be appended to skills.
	assert.Empty(t, h.Skills)
	// Policy field should remain unchanged (transitive policies are leaf nodes).
	assert.Empty(t, h.Policy)
}

func TestResolveFromLock_NoPartialMutation(t *testing.T) {
	// First dep is in cache, second is not. Harness should remain unchanged.
	agentContent := []byte("agent content")
	agentHash := fetch.ComputeSHA256(agentContent)

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, "https://example.com/agents/code.md", agentContent))

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{Field: "agent", URL: "https://example.com/agents/code.md", SHA256: agentHash},
			{Field: "policy", URL: "https://example.com/policies/ro.yaml", SHA256: "0000000000000000000000000000000000000000000000000000000000000000"},
		},
	}

	originalAgent := "https://example.com/agents/code.md#sha256=" + agentHash
	h := &harness.Harness{
		Agent:                  originalAgent,
		Policy:                 "https://example.com/policies/ro.yaml#sha256=0000000000000000000000000000000000000000000000000000000000000000",
		AllowedRemoteResources: []string{"https://example.com/", "https://github.com/"},
	}

	printer := ui.New(os.Stdout)
	_, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.Error(t, err)

	// Harness should be unchanged — no partial mutations.
	assert.Equal(t, originalAgent, h.Agent)
}

// TestResolveFromLock_ErrorAfterMutationLeavesHarnessUnchanged forces each
// error that fires after replay has started rewriting harness fields and
// checks the harness still equals its input, so the run's fallback resolves
// the original URLs (#8992).
func TestResolveFromLock_ErrorAfterMutationLeavesHarnessUnchanged(t *testing.T) {
	const (
		agentURL    = "https://example.com/agents/code.md"
		sharedURL   = "https://example.com/skills/shared.md"
		overrideURL = "https://example.com/overrides/x.md"
		scriptsURL  = "https://raw.githubusercontent.com/org/repo/main/scripts"
		pluginURL   = "https://github.com/org/repo/tree/main/plugins/broken"
		providerURL = "https://example.com/providers/p.yaml"
		profileURL  = "https://example.com/profiles/p.yaml"
	)
	agentContent := []byte("agent content")
	sharedContent := []byte("shared skill content")
	overrideContent := []byte("override content")
	providerContent := []byte("name: p\ntype: openai\n")
	profileContent := []byte("id: p\nshell: bash\n")
	agentHash := fetch.ComputeSHA256(agentContent)
	sharedHash := fetch.ComputeSHA256(sharedContent)
	overrideHash := fetch.ComputeSHA256(overrideContent)

	// The script tree has no missing.sh, so chmod on the named script fails.
	scriptFiles := map[string][]byte{"other.sh": []byte("#!/bin/sh\n")}
	scriptHash := fetch.ComputeTreeHash(scriptFiles)
	scriptURL := scriptsURL + "/missing.sh"
	apiScriptURL := scriptsURL + "/other.sh"

	pluginFiles := map[string][]byte{"plugin.json": []byte(`{"name": "broken"}`)}
	pluginHash := fetch.ComputeTreeHash(pluginFiles)

	// These entries are applied before the failing one: the agent is
	// rewritten, the transitive skill appended and the override planned.
	commonDeps := []lock.DependencyEntry{
		{Field: "agent", URL: agentURL, SHA256: agentHash},
		{Field: "skills[https://example.com/parent:dep0]", URL: sharedURL, SHA256: sharedHash},
		{Field: "skills[0].overrides[x.md]", URL: overrideURL, SHA256: overrideHash},
		{Field: "providers[0]", URL: providerURL, SHA256: fetch.ComputeSHA256(providerContent)},
		{Field: "openshell.profiles[0]", URL: profileURL, SHA256: fetch.ComputeSHA256(profileContent)},
	}
	scriptDep := func(field string) lock.DependencyEntry {
		return lock.DependencyEntry{Field: field, URL: scriptURL, SHA256: scriptHash, Type: "directory"}
	}

	tests := []struct {
		name    string
		failing lock.DependencyEntry
		// extra entries are applied before the failing one; each must
		// succeed, so the failure lands mid-replay, after a write.
		extra   []lock.DependencyEntry
		set     func(h *harness.Harness)
		wantErr string
	}{
		{
			name:    "pre_script chmod",
			failing: scriptDep("pre_script"),
			set:     func(h *harness.Harness) { h.PreScript = scriptURL },
			wantErr: "cached pre_script",
		},
		{
			name:    "post_script chmod",
			failing: scriptDep("post_script"),
			set:     func(h *harness.Harness) { h.PostScript = scriptURL },
			wantErr: "cached post_script",
		},
		{
			name:    "validation_loop.script chmod",
			failing: scriptDep("validation_loop.script"),
			set:     func(h *harness.Harness) { h.ValidationLoop.Script = scriptURL },
			wantErr: "cached validation_loop.script",
		},
		{
			name:    "api_servers script write then pre_script chmod",
			failing: scriptDep("pre_script"),
			extra:   []lock.DependencyEntry{{Field: "api_servers[0].script", URL: apiScriptURL, SHA256: scriptHash, Type: "directory"}},
			set: func(h *harness.Harness) {
				h.APIServers = append(h.APIServers, harness.APIServer{Name: "api", Script: apiScriptURL})
				h.PreScript = scriptURL
			},
			wantErr: "cached pre_script",
		},
		{
			name:    "api_servers script chmod",
			failing: scriptDep("api_servers[0].script"),
			set: func(h *harness.Harness) {
				h.APIServers = append(h.APIServers, harness.APIServer{Name: "api", Script: scriptURL})
			},
			wantErr: "cached api_servers[0].script",
		},
		{
			name:    "plugin chmodDirFiles",
			failing: lock.DependencyEntry{Field: "plugins[1]", URL: pluginURL, SHA256: pluginHash, Type: "directory"},
			set: func(h *harness.Harness) {
				h.Plugins = append(h.Plugins, harness.PluginSpec{Path: pluginURL + "#sha256=" + pluginHash})
			},
			wantErr: "setting plugin permissions",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, fetch.CachePut(root, agentURL, agentContent))
			require.NoError(t, fetch.CachePut(root, sharedURL, sharedContent))
			require.NoError(t, fetch.CachePut(root, overrideURL, overrideContent))
			require.NoError(t, fetch.CachePut(root, providerURL, providerContent))
			require.NoError(t, fetch.CachePut(root, profileURL, profileContent))
			_, err := fetch.CachePutDir(root, scriptsURL, scriptFiles)
			require.NoError(t, err)
			_, err = fetch.CachePutDir(root, pluginURL, pluginFiles)
			require.NoError(t, err)

			// A dangling symlink in the plugin tree is skipped by the cache
			// integrity walk but makes chmodDirFiles fail.
			pluginTree, _, err := fetch.CacheGetDir(root, pluginHash)
			require.NoError(t, err)
			require.NoError(t, os.Symlink("does-not-exist", filepath.Join(pluginTree, "dangling")))

			newHarness := func() *harness.Harness {
				h := &harness.Harness{
					Agent: agentURL + "#sha256=" + agentHash,
					Skills: []harness.SkillEntry{
						{Source: "skills/local", Overrides: map[string]*string{"x.md": strPtr(overrideURL + "#sha256=" + overrideHash)}},
						{Source: sharedURL + "#sha256=" + sharedHash},
					},
					Plugins:                []harness.PluginSpec{{Path: "plugins/local", Env: map[string]string{"A": "1"}}},
					Providers:              []string{providerURL, "bare"},
					OpenShell:              &harness.OpenShellConfig{Profiles: []string{profileURL, "profiles/local.yaml"}},
					ValidationLoop:         &harness.ValidationLoop{Script: "scripts/validate.sh", MaxIterations: 2},
					AllowedRemoteResources: []string{"https://example.com/", "https://github.com/", "https://raw.githubusercontent.com/"},
				}
				tt.set(h)
				return h
			}

			entry := &lock.HarnessLock{Dependencies: append(append(slices.Clone(commonDeps), tt.extra...), tt.failing)}
			h := newHarness()
			_, err = resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
			require.ErrorContains(t, err, tt.wantErr)
			assert.Equal(t, newHarness(), h, "harness must equal its input after a lock replay error")
		})
	}
}

func TestRunLock_WithLocalBase(t *testing.T) {
	// A child harness with a local base field should succeed with no lock file
	// created when neither base nor child has URL references.
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))

	baseContent := `agent: agents/shared.md
role: test
skills:
  - skills/common
`
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "base.yaml"),
		[]byte(baseContent),
		0o644,
	))

	childContent := `base: base.yaml
skills:
  - skills/extra
`
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "child.yaml"),
		[]byte(childContent),
		0o644,
	))

	printer := ui.New(os.Stdout)
	err := runLock(context.Background(), "child", dir, "", false, resolveFlags{}, printer)
	require.NoError(t, err)

	// No URL deps means no lock file should be created.
	_, err = os.Stat(filepath.Join(dir, "lock.yaml"))
	assert.True(t, os.IsNotExist(err), "lock file should not be created for local-only base harness")
}

func TestResolveFromLock_BaseFieldNoOp(t *testing.T) {
	// A lock entry with a "base" field dependency should not corrupt skills
	// or other harness fields. The base dep is a no-op in resolveFromLock
	// because LoadWithBase already resolved the base composition.
	agentContent := []byte("You are a coding agent.")
	agentHash := fetch.ComputeSHA256(agentContent)
	baseContent := []byte("agent: agents/shared.md\nrole: test\nskills:\n  - skills/common\n")
	baseHash := fetch.ComputeSHA256(baseContent)
	skillContent := []byte("# Skill A")
	skillHash := fetch.ComputeSHA256(skillContent)

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, "https://example.com/agents/code.md", agentContent))
	require.NoError(t, fetch.CachePut(root, "https://example.com/base.yaml", baseContent))
	require.NoError(t, fetch.CachePut(root, "https://example.com/skills/a", skillContent))

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{Field: "base", URL: "https://example.com/base.yaml", SHA256: baseHash},
			{Field: "agent", URL: "https://example.com/agents/code.md", SHA256: agentHash},
			{Field: "skills[0]", URL: "https://example.com/skills/a", SHA256: skillHash},
		},
	}

	h := &harness.Harness{
		Agent:                  "https://example.com/agents/code.md#sha256=" + agentHash,
		Skills:                 []harness.SkillEntry{{Source: "https://example.com/skills/a#sha256=" + skillHash}},
		AllowedRemoteResources: []string{"https://example.com/", "https://github.com/"},
	}

	printer := ui.New(os.Stdout)
	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.NoError(t, err)

	// All three deps should be returned (base, agent, skill).
	require.Len(t, lockResult.Deps, 3)

	// Agent should be resolved to a cache path.
	assert.True(t, strings.HasSuffix(h.Agent, "/content"), "agent should be resolved to cache path")

	// Skills should have exactly one entry (the resolved skill), not two.
	// The base dep must NOT be appended to skills.
	require.Len(t, h.Skills, 1, "base dep must not be appended to skills")
	assert.True(t, strings.HasSuffix(h.Skills[0].Source, "/content"), "skill should be resolved to cache path")

	// Verify the base dep has the correct field and is a cache hit.
	var baseDep *resolve.Dependency
	for i := range lockResult.Deps {
		if lockResult.Deps[i].Field == "base" {
			baseDep = &lockResult.Deps[i]
			break
		}
	}
	require.NotNil(t, baseDep, "should have a base dependency in returned deps")
	assert.Equal(t, "https://example.com/base.yaml", baseDep.URL)
	assert.True(t, baseDep.CacheHit)
}

func TestResolveFromLock_AgentSourceNoOp(t *testing.T) {
	// A lock entry with an "agent_source" field dependency should not corrupt
	// skills or other harness fields. The agent_source dep is informational —
	// the harness is already loaded from the resolved path.
	//
	// The agent_source URL deliberately uses a different domain
	// (org-registry.example.com) that is NOT in the harness's own
	// AllowedRemoteResources. Agent source URLs are validated against the
	// org-level allowlist during lock creation, so resolveFromLock must
	// skip the harness-level allowlist check for agent_source entries.
	agentContent := []byte("You are a coding agent.")
	agentHash := fetch.ComputeSHA256(agentContent)
	harnessSource := []byte("agent: agents/code.md\nrole: test\n")
	harnessSourceHash := fetch.ComputeSHA256(harnessSource)
	skillContent := []byte("# Skill A")
	skillHash := fetch.ComputeSHA256(skillContent)

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, "https://example.com/agents/code.md", agentContent))
	require.NoError(t, fetch.CachePut(root, "https://org-registry.example.com/harness/code.yaml", harnessSource))
	require.NoError(t, fetch.CachePut(root, "https://example.com/skills/a", skillContent))

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{Field: "agent_source", URL: "https://org-registry.example.com/harness/code.yaml", SHA256: harnessSourceHash},
			{Field: "agent", URL: "https://example.com/agents/code.md", SHA256: agentHash},
			{Field: "skills[0]", URL: "https://example.com/skills/a", SHA256: skillHash},
		},
	}

	h := &harness.Harness{
		Agent:                  "https://example.com/agents/code.md#sha256=" + agentHash,
		Skills:                 []harness.SkillEntry{{Source: "https://example.com/skills/a#sha256=" + skillHash}},
		AllowedRemoteResources: []string{"https://example.com/"},
	}

	printer := ui.New(os.Stdout)
	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.NoError(t, err)

	// All three deps should be returned.
	require.Len(t, lockResult.Deps, 3)

	// Skills should have exactly one entry — the agent_source dep must NOT
	// be appended to skills.
	require.Len(t, h.Skills, 1, "agent_source dep must not be appended to skills")
	assert.True(t, strings.HasSuffix(h.Skills[0].Source, "/content"), "skill should be resolved to cache path")
}

func TestResolveFromLock_ValidationLoopSchema(t *testing.T) {
	agentContent := []byte("You are a coding agent.")
	agentHash := fetch.ComputeSHA256(agentContent)
	schemaContent := []byte(`{"type":"object"}`)
	schemaHash := fetch.ComputeSHA256(schemaContent)

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, "https://example.com/agents/code.md", agentContent))
	require.NoError(t, fetch.CachePut(root, "https://example.com/schemas/result.json", schemaContent))

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{Field: "agent", URL: "https://example.com/agents/code.md", SHA256: agentHash},
			{Field: "validation_loop.schema", URL: "https://example.com/schemas/result.json", SHA256: schemaHash},
		},
	}

	h := &harness.Harness{
		Agent: "https://example.com/agents/code.md#sha256=" + agentHash,
		ValidationLoop: &harness.ValidationLoop{
			Script: "scripts/validate.sh",
			Schema: "https://example.com/schemas/result.json#sha256=" + schemaHash,
		},
		AllowedRemoteResources: []string{"https://example.com/", "https://github.com/"},
	}

	printer := ui.New(os.Stdout)
	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.NoError(t, err)
	require.Len(t, lockResult.Deps, 2)

	assert.Equal(t, "validation_loop.schema", lockResult.Deps[1].Field)
	assert.True(t, lockResult.Deps[1].CacheHit)
	assert.True(t, strings.HasSuffix(h.ValidationLoop.Schema, "/content"))
}

func TestRunLock_URLBaseOnlyDeps(t *testing.T) {
	// A child harness with a URL base and no other URL references.
	// The baseDeps conversion loop runs and the base-only-deps path is taken
	// (skip ResolveHarness, still record deps in lock file).
	baseContent := []byte("agent: agents/shared.md\nrole: test\n")
	baseHash := fetch.ComputeSHA256(baseContent)

	srv, policy := newLockTestServer(t, map[string][]byte{
		"/base.yaml":        baseContent,
		"/agents/shared.md": []byte("# shared agent"),
	})

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))

	childContent := fmt.Sprintf("base: \"%s/base.yaml#sha256=%s\"\nskills:\n  - skills/extra\n", srv.URL, baseHash)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "urlbase.yaml"),
		[]byte(childContent),
		0o644,
	))

	orgConfig := fmt.Sprintf("allowed_remote_resources:\n  - \"%s/\"\n", srv.URL)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(orgConfig), 0o644))

	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = fetch.FetchPolicy{} }()

	printer := ui.New(os.Stdout)
	err := runLock(context.Background(), "urlbase", dir, "", false, resolveFlags{}, printer)
	require.NoError(t, err)

	lockPath := filepath.Join(dir, "lock.yaml")
	lf, err := lock.Load(lockPath)
	require.NoError(t, err)
	require.NotNil(t, lf)

	entry := lf.Lookup("urlbase")
	require.NotNil(t, entry)

	// Dependencies: base + agent resource
	require.Len(t, entry.Dependencies, 2)
	assert.Equal(t, "base", entry.Dependencies[0].Field)
	assert.Equal(t, fmt.Sprintf("%s/base.yaml", srv.URL), entry.Dependencies[0].URL)
	assert.Equal(t, baseHash, entry.Dependencies[0].SHA256)
	assert.Equal(t, "file", entry.Dependencies[0].Type)

	assert.Equal(t, "agent", entry.Dependencies[1].Field)
	assert.Equal(t, fmt.Sprintf("%s/agents/shared.md", srv.URL), entry.Dependencies[1].URL)
	assert.Equal(t, "resource", entry.Dependencies[1].Type)
}

func TestRunLock_URLBaseOnlyDepsWithPlatform(t *testing.T) {
	// Same as above but with a forge platform set, exercising the platform != "" branch
	// in the base-only-deps logging path.
	baseContent := []byte("agent: agents/shared.md\nrole: test\n")
	baseHash := fetch.ComputeSHA256(baseContent)

	srv, policy := newLockTestServer(t, map[string][]byte{
		"/base.yaml":        baseContent,
		"/agents/shared.md": []byte("# shared agent"),
	})

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))

	childContent := fmt.Sprintf("base: \"%s/base.yaml#sha256=%s\"\nskills:\n  - skills/extra\nforge:\n  github:\n    pre_script: scripts/gh.sh\n", srv.URL, baseHash)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "urlbase-forge.yaml"),
		[]byte(childContent),
		0o644,
	))

	orgConfig := fmt.Sprintf("allowed_remote_resources:\n  - \"%s/\"\n", srv.URL)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(orgConfig), 0o644))

	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = fetch.FetchPolicy{} }()

	printer := ui.New(os.Stdout)
	// Lock only the github variant.
	err := runLock(context.Background(), "urlbase-forge", dir, "github", false, resolveFlags{}, printer)
	require.NoError(t, err)

	lockPath := filepath.Join(dir, "lock.yaml")
	lf, err := lock.Load(lockPath)
	require.NoError(t, err)

	entry := lf.Lookup("urlbase-forge")
	require.NotNil(t, entry)
	require.Len(t, entry.Dependencies, 2)
	assert.Equal(t, "base", entry.Dependencies[0].Field)
}

// setupThinChildOverForgeBase writes a thin child harness (no forge: block)
// over a URL base that declares forge.github and forge.gitlab files, the
// setup from docs/guides/user/customizing-with-skills.md (#8988).
func setupThinChildOverForgeBase(t *testing.T) (dir, harnessPath, srvURL string) {
	t.Helper()
	baseContent := []byte(`agent: agents/shared.md
role: test
forge:
  github:
    policy: policies/github.yaml
    host_files:
      - src: files/gh.conf
        dest: /tmp/gh.conf
  gitlab:
    policy: policies/gitlab.yaml
`)
	baseHash := fetch.ComputeSHA256(baseContent)

	srv, policy := newLockTestServer(t, map[string][]byte{
		"/base.yaml":            baseContent,
		"/agents/shared.md":     []byte("# shared agent"),
		"/policies/github.yaml": []byte("github: policy\n"),
		"/policies/gitlab.yaml": []byte("gitlab: policy\n"),
		"/files/gh.conf":        []byte("gh conf\n"),
	})

	dir = t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	harnessPath = filepath.Join(dir, "harness", "thin.yaml")
	childContent := fmt.Sprintf("base: \"%s/base.yaml#sha256=%s\"\n", srv.URL, baseHash)
	require.NoError(t, os.WriteFile(harnessPath, []byte(childContent), 0o644))

	orgConfig := fmt.Sprintf("allowed_remote_resources:\n  - \"%s/\"\n", srv.URL)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(orgConfig), 0o644))

	fetch.DefaultPolicy = policy
	t.Cleanup(func() { fetch.DefaultPolicy = fetch.FetchPolicy{} })
	return dir, harnessPath, srv.URL
}

// lockedFields returns the lock entry's dependency fields keyed by URL.
func lockedFields(t *testing.T, dir, agentName string) map[string]string {
	t.Helper()
	lf, err := lock.Load(filepath.Join(dir, "lock.yaml"))
	require.NoError(t, err)
	require.NotNil(t, lf)
	entry := lf.Lookup(agentName)
	require.NotNil(t, entry)
	fields := make(map[string]string, len(entry.Dependencies))
	for _, dep := range entry.Dependencies {
		fields[dep.URL] = dep.Field
	}
	return fields
}

// loadThinChildOffline composes the harness as fullsend run --forge github
// does with no network access, so base files must come from the cache.
func loadThinChildOffline(dir, harnessPath, srvURL string) (*harness.Harness, error) {
	policy := fetch.DefaultPolicy
	policy.Offline = true
	h, _, err := harness.LoadWithBase(context.Background(), harnessPath, harness.ComposeOpts{
		WorkspaceRoot: dir,
		FetchPolicy:   policy,
		ForgePlatform: "github",
		OrgAllowlist:  []string{srvURL + "/"},
	})
	return h, err
}

func TestRunLock_ThinChildLocksBaseForgeVariants(t *testing.T) {
	dir, harnessPath, srvURL := setupThinChildOverForgeBase(t)
	printer := ui.New(io.Discard)

	require.NoError(t, runLock(context.Background(), "thin", dir, "", false, resolveFlags{}, printer))

	assert.Equal(t, map[string]string{
		srvURL + "/base.yaml":            "base",
		srvURL + "/agents/shared.md":     "agent",
		srvURL + "/policies/github.yaml": "forge.github.policy",
		srvURL + "/files/gh.conf":        "forge.github.host_files[0].src",
		srvURL + "/policies/gitlab.yaml": "forge.gitlab.policy",
	}, lockedFields(t, dir, "thin"))

	h, err := loadThinChildOffline(dir, harnessPath, srvURL)
	require.NoError(t, err)
	policyData, err := os.ReadFile(h.Policy)
	require.NoError(t, err)
	assert.Equal(t, "github: policy\n", string(policyData))
	require.Len(t, h.HostFiles, 1)
	hostData, err := os.ReadFile(h.HostFiles[0].Src)
	require.NoError(t, err)
	assert.Equal(t, "gh conf\n", string(hostData))
}

// TestRunLock_ThinChildLockHintsPinBaseForgeFiles checks that the lock hints
// (the stale-entry hint in fullsend run, which suggests fullsend lock, and the
// offline "not in cache" errors, which suggest fullsend lock first) pin a
// base forge file when followed without --forge. A --forge gitlab lock stands
// in for an entry that is missing the github variant.
func TestRunLock_ThinChildLockHintsPinBaseForgeFiles(t *testing.T) {
	githubFields := []string{"forge.github.policy", "forge.github.host_files[0].src"}

	t.Run("lock after stale entry", func(t *testing.T) {
		dir, harnessPath, srvURL := setupThinChildOverForgeBase(t)
		printer := ui.New(io.Discard)
		require.NoError(t, runLock(context.Background(), "thin", dir, "gitlab", false, resolveFlags{}, printer))

		data, err := os.ReadFile(harnessPath)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(harnessPath, append(data, []byte("# edited\n")...), 0o644))

		require.NoError(t, runLock(context.Background(), "thin", dir, "", false, resolveFlags{}, printer))
		fields := lockedFields(t, dir, "thin")
		for _, field := range githubFields {
			assert.Contains(t, slices.Collect(maps.Values(fields)), field)
		}
		_, err = loadThinChildOffline(dir, harnessPath, srvURL)
		require.NoError(t, err)
	})

	t.Run("lock --update after offline cache miss", func(t *testing.T) {
		dir, harnessPath, srvURL := setupThinChildOverForgeBase(t)
		printer := ui.New(io.Discard)
		require.NoError(t, runLock(context.Background(), "thin", dir, "gitlab", false, resolveFlags{}, printer))

		_, err := loadThinChildOffline(dir, harnessPath, srvURL)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "forge.github.policy")
		assert.Contains(t, err.Error(), "run fullsend lock --update first")

		require.NoError(t, runLock(context.Background(), "thin", dir, "", true, resolveFlags{}, printer))
		fields := lockedFields(t, dir, "thin")
		for _, field := range githubFields {
			assert.Contains(t, slices.Collect(maps.Values(fields)), field)
		}
		_, err = loadThinChildOffline(dir, harnessPath, srvURL)
		require.NoError(t, err)
	})
}

// TestRunLock_ChildForgeKeysLimitBaseVariants checks that a child with its
// own forge block locks only its own platforms: a run on a platform the child
// does not list fails in ResolveForge, so the base's other platforms are not
// locked (and locking them would fail).
func TestRunLock_ChildForgeKeysLimitBaseVariants(t *testing.T) {
	dir, harnessPath, srvURL := setupThinChildOverForgeBase(t)
	data, err := os.ReadFile(harnessPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(harnessPath, append(data, []byte("forge:\n  gitlab:\n    model: opus\n")...), 0o644))

	require.NoError(t, runLock(context.Background(), "thin", dir, "", false, resolveFlags{}, ui.New(io.Discard)))

	fields := lockedFields(t, dir, "thin")
	assert.Equal(t, "forge.gitlab.policy", fields[srvURL+"/policies/gitlab.yaml"])
	assert.NotContains(t, fields, srvURL+"/policies/github.yaml")
}

// TestRunLock_ThinChildReplaysOnlySelectedPlatformURLResources locks a thin
// child over a base whose forge.github and forge.gitlab variants declare
// distinct absolute-URL providers and profiles. Composition promotes those URLs
// into the top-level lists, so the lock records them with no forge prefix; a
// GitHub replay must still attach and import only the GitHub resources (#8988).
func TestRunLock_ThinChildReplaysOnlySelectedPlatformURLResources(t *testing.T) {
	ghProvider := []byte("name: gh-provider\ntype: github\n")
	glProvider := []byte("name: gl-provider\ntype: gitlab\n")
	ghProfile := []byte("id: gh-profile\nshell: bash\n")
	glProfile := []byte("id: gl-profile\nshell: bash\n")

	// The map is read per request, so the base can be added once srv.URL is
	// known and can name the provider and profile URLs.
	contents := map[string][]byte{
		"/agents/shared.md":     []byte("# shared agent"),
		"/providers/gh.yaml":    ghProvider,
		"/providers/gl.yaml":    glProvider,
		"/profiles/gh.yaml":     ghProfile,
		"/profiles/gl.yaml":     glProfile,
		"/policies/github.yaml": []byte("github: policy\n"),
		"/policies/gitlab.yaml": []byte("gitlab: policy\n"),
	}
	srv, policy := newLockTestServer(t, contents)
	baseContent := []byte(fmt.Sprintf(`agent: agents/shared.md
role: test
forge:
  github:
    policy: policies/github.yaml
    providers:
      - %[1]s/providers/gh.yaml#sha256=%[2]s
    openshell:
      profiles:
        - %[1]s/profiles/gh.yaml#sha256=%[4]s
  gitlab:
    policy: policies/gitlab.yaml
    providers:
      - %[1]s/providers/gl.yaml#sha256=%[3]s
    openshell:
      profiles:
        - %[1]s/profiles/gl.yaml#sha256=%[5]s
`, srv.URL, fetch.ComputeSHA256(ghProvider), fetch.ComputeSHA256(glProvider), fetch.ComputeSHA256(ghProfile), fetch.ComputeSHA256(glProfile)))
	contents["/base.yaml"] = baseContent

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	harnessPath := filepath.Join(dir, "harness", "thin.yaml")
	childContent := fmt.Sprintf("base: \"%s/base.yaml#sha256=%s\"\n", srv.URL, fetch.ComputeSHA256(baseContent))
	require.NoError(t, os.WriteFile(harnessPath, []byte(childContent), 0o644))
	orgConfig := fmt.Sprintf("allowed_remote_resources:\n  - \"%s/\"\n", srv.URL)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(orgConfig), 0o644))
	fetch.DefaultPolicy = policy
	t.Cleanup(func() { fetch.DefaultPolicy = fetch.FetchPolicy{} })

	printer := ui.New(io.Discard)
	for _, update := range []bool{false, true} {
		t.Run(fmt.Sprintf("update=%v", update), func(t *testing.T) {
			require.NoError(t, runLock(context.Background(), "thin", dir, "", update, resolveFlags{}, printer))

			lf, err := lock.Load(filepath.Join(dir, "lock.yaml"))
			require.NoError(t, err)
			require.NotNil(t, lf)
			entry := lf.Lookup("thin")
			require.NotNil(t, entry)
			// Both platforms' resources are locked.
			for _, path := range []string{"/providers/gh.yaml", "/providers/gl.yaml", "/profiles/gh.yaml", "/profiles/gl.yaml"} {
				require.NotNil(t, entry.LookupDep(srv.URL+path), path)
			}

			h, err := loadThinChildOffline(dir, harnessPath, srv.URL)
			require.NoError(t, err)
			lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", dir, []string{srv.URL + "/"}, true, true, printer)
			require.NoError(t, err)

			// Every entry is still verified against the cache.
			for _, path := range []string{"/providers/gh.yaml", "/providers/gl.yaml", "/profiles/gh.yaml", "/profiles/gl.yaml"} {
				var found bool
				for _, d := range lockResult.Deps {
					found = found || d.URL == srv.URL+path
				}
				assert.True(t, found, path)
			}
			var providerNames, profileIDs []string
			for _, p := range lockResult.Providers {
				providerNames = append(providerNames, p.Def.Name)
			}
			for _, p := range lockResult.Profiles {
				profileIDs = append(profileIDs, p.ID)
			}
			assert.Equal(t, []string{"gh-provider"}, providerNames)
			assert.Equal(t, []string{"gh-profile"}, profileIDs)
		})
	}
}

func TestRunLock_URLRefsNoOrgConfigError(t *testing.T) {
	// A harness with URL references but no config.yaml should fail
	// with a clear error about the missing org config.
	agentContent := []byte("You are a coding agent.")
	agentHash := fetch.ComputeSHA256(agentContent)

	srv, policy := newLockTestServer(t, map[string][]byte{
		"/agents/code.md": agentContent,
	})

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))

	harnessContent := fmt.Sprintf("agent: \"%s/agents/code.md#sha256=%s\"\nrole: test\n", srv.URL, agentHash)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "noconfig.yaml"),
		[]byte(harnessContent),
		0o644,
	))

	// Deliberately do NOT create config.yaml.

	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = fetch.FetchPolicy{} }()

	printer := ui.New(os.Stdout)
	err := runLock(context.Background(), "noconfig", dir, "", false, resolveFlags{}, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "URL-referenced resources require a config.yaml")
	assert.Contains(t, err.Error(), "allowed_remote_resources")
}

func TestRunLock_MalformedOrgConfig(t *testing.T) {
	// An existing config.yaml that fails to load must be reported rather
	// than treated as absent, even for a local-only harness.
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "simple.yaml"),
		[]byte("agent: agents/code.md\nrole: test\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("{{invalid yaml"),
		0o644,
	))

	printer := ui.New(os.Stdout)
	err := runLock(context.Background(), "simple", dir, "", false, resolveFlags{}, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "parsing config.yaml")
}

func TestRunLock_MalformedOrgConfigWithURLRefs(t *testing.T) {
	// A malformed config.yaml with URL-referenced resources should fail
	// with a parse error on the re-attempt.
	agentContent := []byte("You are a coding agent.")
	agentHash := fetch.ComputeSHA256(agentContent)

	srv, policy := newLockTestServer(t, map[string][]byte{
		"/agents/code.md": agentContent,
	})

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))

	harnessContent := fmt.Sprintf("agent: \"%s/agents/code.md#sha256=%s\"\nrole: test\n", srv.URL, agentHash)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "badcfg.yaml"),
		[]byte(harnessContent),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("{{invalid yaml"),
		0o644,
	))

	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = fetch.FetchPolicy{} }()

	printer := ui.New(os.Stdout)
	err := runLock(context.Background(), "badcfg", dir, "", false, resolveFlags{}, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "parsing config.yaml")
}

func TestRunLock_NoOrgConfigNoURLRefs(t *testing.T) {
	// When there's no config.yaml and the harness has no URL references,
	// runLock should succeed via the best-effort org config loading path.
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))

	harnessContent := `agent: agents/code.md
role: test
`
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "simple.yaml"),
		[]byte(harnessContent),
		0o644,
	))

	// Deliberately do NOT create config.yaml.

	printer := ui.New(os.Stdout)
	err := runLock(context.Background(), "simple", dir, "", false, resolveFlags{}, printer)
	require.NoError(t, err)

	// No URL deps means no lock file should be created.
	_, err = os.Stat(filepath.Join(dir, "lock.yaml"))
	assert.True(t, os.IsNotExist(err), "lock file should not be created for local-only harness without config.yaml")
}

func TestRunLock_OrgAllowlistSyncedAfterReAttempt(t *testing.T) {
	// Verifies that after the re-attempt successfully parses org config,
	// orgAllowlist is updated so subsequent loop iterations use the
	// correct allowlist for LoadWithBase.
	agentContent := []byte("You are a coding agent.")
	agentHash := fetch.ComputeSHA256(agentContent)

	srv, policy := newLockTestServer(t, map[string][]byte{
		"/agents/code.md": agentContent,
	})

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))

	// Harness with URL agent refs — exercises the re-attempt path when
	// config.yaml is initially malformed.
	harnessContent := fmt.Sprintf("agent: \"%s/agents/code.md#sha256=%s\"\nrole: test\n", srv.URL, agentHash)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "urlrefs.yaml"),
		[]byte(harnessContent),
		0o644,
	))

	// Config.yaml is initially invalid — re-attempt path fires and fails
	// with parse error.
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("{{invalid yaml"),
		0o644,
	))

	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = fetch.FetchPolicy{} }()

	printer := ui.New(os.Stdout)
	err := runLock(context.Background(), "urlrefs", dir, "", false, resolveFlags{}, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "parsing config.yaml")
}

func TestRunLock_URLBaseAndURLRefsNoOrgConfig(t *testing.T) {
	// Harness with both a URL base and other URL references but no config.yaml.
	// LoadWithBase should fail at the URL base fetch (not at HasURLReferences).
	baseContent := []byte("agent: agents/shared.md\nrole: test\n")
	baseHash := fetch.ComputeSHA256(baseContent)
	agentContent := []byte("You are a coding agent.")
	agentHash := fetch.ComputeSHA256(agentContent)

	srv, policy := newLockTestServer(t, map[string][]byte{
		"/base.yaml":      baseContent,
		"/agents/code.md": agentContent,
	})

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))

	harnessContent := fmt.Sprintf("base: \"%s/base.yaml#sha256=%s\"\nrole: test\nagent: \"%s/agents/code.md#sha256=%s\"\n",
		srv.URL, baseHash, srv.URL, agentHash)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "combo.yaml"),
		[]byte(harnessContent),
		0o644,
	))

	// No config.yaml at all.

	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = fetch.FetchPolicy{} }()

	printer := ui.New(os.Stdout)
	err := runLock(context.Background(), "combo", dir, "", false, resolveFlags{}, printer)
	require.Error(t, err)
	// Should fail with a clear error about missing org config.
	assert.Contains(t, err.Error(), "config.yaml")
}

func TestRunLock_ErrorOnMissingRole(t *testing.T) {
	// Verifies that runLock fails with a hard error when harness has no role.
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "agents", "code.md"),
		[]byte("You are a coding agent."),
		0o644,
	))
	// Harness without role field
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "code.yaml"),
		[]byte("agent: agents/code.md\n"),
		0o644,
	))

	var buf strings.Builder
	printer := ui.New(&buf)
	err := runLock(context.Background(), "code", dir, "", false, resolveFlags{}, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid harness: role field is required")
}

func TestResolveFromLock_ProfileReconstruction(t *testing.T) {
	profileContent := []byte("id: anthropic\nname: Anthropic\n")
	profileHash := fetch.ComputeSHA256(profileContent)

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, "https://example.com/profiles/anthropic.yaml", profileContent))

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "openshell.profiles[0]",
				URL:    "https://example.com/profiles/anthropic.yaml",
				SHA256: profileHash,
			},
		},
	}

	h := &harness.Harness{
		Agent: "agents/code.md",
		OpenShell: &harness.OpenShellConfig{
			Profiles: []string{"https://example.com/profiles/anthropic.yaml#sha256=" + profileHash},
		},
		AllowedRemoteResources: []string{"https://example.com/", "https://github.com/"},
	}

	printer := ui.New(os.Stdout)
	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.NoError(t, err)
	require.Len(t, lockResult.Deps, 1)
	require.Len(t, lockResult.Profiles, 1)
	assert.Equal(t, "anthropic", lockResult.Profiles[0].ID)
	assert.True(t, lockResult.Deps[0].CacheHit)
	assert.True(t, strings.HasSuffix(lockResult.Profiles[0].LocalPath, ".yaml"),
		"profile LocalPath should end with .yaml for openshell compatibility, got %s",
		lockResult.Profiles[0].LocalPath)
	assert.Equal(t, "anthropic.yaml", filepath.Base(lockResult.Profiles[0].LocalPath),
		"profile LocalPath basename should be <id>.yaml")
	assert.Equal(t, lockResult.Profiles[0].LocalPath, lockResult.Deps[0].LocalPath,
		"Dependency.LocalPath should match the renamed profile path, not the pre-rename cache path")

	// The named path must be a symlink (not a copy) so its relative "content"
	// target keeps resolving after the cache dir is bind-mounted into the sandbox.
	info, err := os.Lstat(lockResult.Profiles[0].LocalPath)
	require.NoError(t, err)
	assert.True(t, info.Mode()&os.ModeSymlink != 0,
		"profile LocalPath should be a symlink, got mode %s", info.Mode())

	// Verify the symlink target is readable and contains the profile content.
	got, err := os.ReadFile(lockResult.Profiles[0].LocalPath)
	require.NoError(t, err)
	assert.Equal(t, profileContent, got)
}

// TestResolveFromLock_ProfileSymlinkError covers the error branch in
// resolveFromLock when CacheNamedSymlink fails: the cache is populated but its
// directory is made unwritable, so naming the cached profile returns a wrapped
// error rather than a bare path.
func TestResolveFromLock_ProfileSymlinkError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root bypasses directory permission checks")
	}
	profileContent := []byte("id: anthropic\nname: Anthropic\n")
	profileHash := fetch.ComputeSHA256(profileContent)

	root := t.TempDir()
	url := "https://example.com/profiles/anthropic.yaml"
	require.NoError(t, fetch.CachePut(root, url, profileContent))

	cacheDir, err := fetch.CachePath(root, profileHash)
	require.NoError(t, err)
	require.NoError(t, os.Chmod(cacheDir, 0o500)) // read+execute, no write
	t.Cleanup(func() { _ = os.Chmod(cacheDir, 0o700) })

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{Field: "openshell.profiles[0]", URL: url, SHA256: profileHash},
		},
	}
	h := &harness.Harness{
		Agent: "agents/code.md",
		OpenShell: &harness.OpenShellConfig{
			Profiles: []string{url + "#sha256=" + profileHash},
		},
		AllowedRemoteResources: []string{"https://example.com/"},
	}

	printer := ui.New(os.Stdout)
	_, err = resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "naming cached profile")
}

func TestResolveFromLock_ProfileEmptyID(t *testing.T) {
	profileContent := []byte("name: NoID\n")
	profileHash := fetch.ComputeSHA256(profileContent)

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, "https://example.com/profiles/noid.yaml", profileContent))

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "openshell.profiles[0]",
				URL:    "https://example.com/profiles/noid.yaml",
				SHA256: profileHash,
			},
		},
	}

	h := &harness.Harness{
		Agent: "agents/code.md",
		OpenShell: &harness.OpenShellConfig{
			Profiles: []string{"https://example.com/profiles/noid.yaml#sha256=" + profileHash},
		},
		AllowedRemoteResources: []string{"https://example.com/", "https://github.com/"},
	}

	printer := ui.New(os.Stdout)
	_, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "has no id")
}

func TestResolveFromLock_ProviderReconstruction(t *testing.T) {
	providerContent := []byte("name: my-provider\ntype: anthropic\ncredentials:\n  API_KEY: ${ANTHROPIC_KEY}\n")
	providerHash := fetch.ComputeSHA256(providerContent)

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, "https://example.com/providers/my.yaml", providerContent))

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "providers[0]",
				URL:    "https://example.com/providers/my.yaml",
				SHA256: providerHash,
			},
		},
	}

	h := &harness.Harness{
		Agent:                  "agents/code.md",
		Providers:              []string{"https://example.com/providers/my.yaml#sha256=" + providerHash},
		AllowedRemoteResources: []string{"https://example.com/"},
	}

	printer := ui.New(os.Stdout)
	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.NoError(t, err)
	require.Len(t, lockResult.Providers, 1)
	assert.Equal(t, "my-provider", lockResult.Providers[0].Def.Name)
	assert.Equal(t, "anthropic", lockResult.Providers[0].Def.Type)
	assert.Empty(t, lockResult.Deps[0].Warning)
}

func TestResolveFromLock_ProviderMissingName(t *testing.T) {
	providerContent := []byte("type: anthropic\n")
	providerHash := fetch.ComputeSHA256(providerContent)

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, "https://example.com/providers/noname.yaml", providerContent))

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "providers[0]",
				URL:    "https://example.com/providers/noname.yaml",
				SHA256: providerHash,
			},
		},
	}

	h := &harness.Harness{
		Agent:                  "agents/code.md",
		Providers:              []string{"https://example.com/providers/noname.yaml#sha256=" + providerHash},
		AllowedRemoteResources: []string{"https://example.com/"},
	}

	printer := ui.New(os.Stdout)
	_, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "has no name")
}

func TestResolveFromLock_ProviderMissingType(t *testing.T) {
	providerContent := []byte("name: my-provider\n")
	providerHash := fetch.ComputeSHA256(providerContent)

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, "https://example.com/providers/notype.yaml", providerContent))

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "providers[0]",
				URL:    "https://example.com/providers/notype.yaml",
				SHA256: providerHash,
			},
		},
	}

	h := &harness.Harness{
		Agent:                  "agents/code.md",
		Providers:              []string{"https://example.com/providers/notype.yaml#sha256=" + providerHash},
		AllowedRemoteResources: []string{"https://example.com/"},
	}

	printer := ui.New(os.Stdout)
	_, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "has no type")
}

func TestResolveFromLock_ProviderLiteralCredentialWarning(t *testing.T) {
	providerContent := []byte("name: my-provider\ntype: anthropic\ncredentials:\n  API_KEY: sk-hardcoded-secret\n")
	providerHash := fetch.ComputeSHA256(providerContent)

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, "https://example.com/providers/literal.yaml", providerContent))

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "providers[0]",
				URL:    "https://example.com/providers/literal.yaml",
				SHA256: providerHash,
			},
		},
	}

	h := &harness.Harness{
		Agent:                  "agents/code.md",
		Providers:              []string{"https://example.com/providers/literal.yaml#sha256=" + providerHash},
		AllowedRemoteResources: []string{"https://example.com/"},
	}

	printer := ui.New(os.Stdout)
	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.NoError(t, err)
	require.Len(t, lockResult.Deps, 1)
	assert.NotEmpty(t, lockResult.Deps[0].Warning)
	assert.Contains(t, lockResult.Deps[0].Warning, "API_KEY")
}

func TestResolveFromLock_RejectsDisallowedURL(t *testing.T) {
	agentContent := []byte("You are a coding agent.")
	agentHash := fetch.ComputeSHA256(agentContent)

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, "https://example.com/agents/code.md", agentContent))

	entry := &lock.HarnessLock{
		Source: "harness/code.yaml",
		SHA256: "abc",
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "agent",
				URL:    "https://example.com/agents/code.md",
				SHA256: agentHash,
			},
		},
	}

	h := &harness.Harness{
		Agent:                  "https://example.com/agents/code.md#sha256=" + agentHash,
		AllowedRemoteResources: []string{"https://other-domain.com/"},
	}

	printer := ui.New(os.Stdout)
	_, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no longer in allowed_remote_resources")
	assert.Contains(t, err.Error(), "example.com")
}

func TestResolveFromLock_OrgAllowlistFallback(t *testing.T) {
	agentContent := []byte("You are a coding agent.")
	agentHash := fetch.ComputeSHA256(agentContent)

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, "https://example.com/agents/code.md", agentContent))

	entry := &lock.HarnessLock{
		Source: "harness/code.yaml",
		SHA256: "abc",
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "agent",
				URL:    "https://example.com/agents/code.md",
				SHA256: agentHash,
			},
		},
	}

	// Harness-level allowlist does NOT cover example.com, but the org-level
	// allowlist does. The fallback should allow the URL.
	h := &harness.Harness{
		Agent:                  "https://example.com/agents/code.md#sha256=" + agentHash,
		AllowedRemoteResources: []string{"https://other-domain.com/"},
	}

	printer := ui.New(os.Stdout)
	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, []string{"https://example.com/"}, false, true, printer)
	require.NoError(t, err)
	require.Len(t, lockResult.Deps, 1)
	assert.Equal(t, "agent", lockResult.Deps[0].Field)
	assert.Equal(t, agentHash, lockResult.Deps[0].SHA256)
	assert.True(t, lockResult.Deps[0].CacheHit)
}

func TestResolveFromLock_EmptyAllowlistDeniesURLs(t *testing.T) {
	agentContent := []byte("You are a coding agent.")
	agentHash := fetch.ComputeSHA256(agentContent)

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, "https://example.com/agents/code.md", agentContent))

	entry := &lock.HarnessLock{
		Source: "harness/code.yaml",
		SHA256: "abc",
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "agent",
				URL:    "https://example.com/agents/code.md",
				SHA256: agentHash,
			},
		},
	}

	h := &harness.Harness{
		Agent:                  "https://example.com/agents/code.md#sha256=" + agentHash,
		AllowedRemoteResources: nil,
	}

	printer := ui.New(os.Stdout)
	_, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no longer in allowed_remote_resources")
}

func TestResolveFromLock_PluginMalformedFieldError(t *testing.T) {
	// A lock file with a malformed plugins[N] field (e.g. from a hand-edited
	// or merge-conflicted lock.yaml) should return an explicit error, not
	// silently drop the plugin.
	manifestJSON := []byte(`{"name": "gopls-lsp"}`)
	pluginFiles := map[string][]byte{"plugin.json": manifestJSON}
	treeHash := fetch.ComputeTreeHash(pluginFiles)

	root := t.TempDir()
	_, err := fetch.CachePutDir(root, "https://github.com/org/repo/tree/main/plugins/gopls-lsp", pluginFiles)
	require.NoError(t, err)

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "plugins[bad]", // malformed index
				URL:    "https://github.com/org/repo/tree/main/plugins/gopls-lsp",
				SHA256: treeHash,
				Type:   "directory",
				Files: []lock.FileEntry{
					{Path: "plugin.json", SHA256: fetch.ComputeSHA256(manifestJSON)},
				},
			},
		},
	}

	h := &harness.Harness{
		Agent:                  "agents/code.md",
		Plugins:                []harness.PluginSpec{{Path: "https://github.com/org/repo/tree/main/plugins/gopls-lsp#sha256=" + treeHash}},
		AllowedRemoteResources: []string{"https://github.com/"},
	}

	printer := ui.New(os.Stdout)
	_, err = resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot parse plugin index")
}

func TestResolveFromLock_PluginOutOfRangeError(t *testing.T) {
	// A lock file with an out-of-range plugins[N] index should return an
	// explicit error, not silently drop the plugin.
	manifestJSON := []byte(`{"name": "gopls-lsp"}`)
	pluginFiles := map[string][]byte{"plugin.json": manifestJSON}
	treeHash := fetch.ComputeTreeHash(pluginFiles)

	root := t.TempDir()
	_, err := fetch.CachePutDir(root, "https://github.com/org/repo/tree/main/plugins/gopls-lsp", pluginFiles)
	require.NoError(t, err)

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "plugins[5]", // out of range (only 1 plugin in harness)
				URL:    "https://github.com/org/repo/tree/main/plugins/gopls-lsp",
				SHA256: treeHash,
				Type:   "directory",
				Files: []lock.FileEntry{
					{Path: "plugin.json", SHA256: fetch.ComputeSHA256(manifestJSON)},
				},
			},
		},
	}

	h := &harness.Harness{
		Agent:                  "agents/code.md",
		Plugins:                []harness.PluginSpec{{Path: "https://github.com/org/repo/tree/main/plugins/gopls-lsp#sha256=" + treeHash}},
		AllowedRemoteResources: []string{"https://github.com/"},
	}

	printer := ui.New(os.Stdout)
	_, err = resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "out of range")
}

func TestResolveFromLock_PluginExecutablePermissions(t *testing.T) {
	// Plugin files resolved from the lock path should have executable
	// permissions (0755), not the cache default of 0600.
	initSh := []byte("#!/bin/bash\necho init")
	manifestJSON := []byte(`{"name": "exec-plugin"}`)
	pluginFiles := map[string][]byte{
		"plugin.json":     manifestJSON,
		"scripts/init.sh": initSh,
	}
	treeHash := fetch.ComputeTreeHash(pluginFiles)

	root := t.TempDir()
	_, err := fetch.CachePutDir(root, "https://github.com/org/repo/tree/main/plugins/exec-plugin", pluginFiles)
	require.NoError(t, err)

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "plugins[0]",
				URL:    "https://github.com/org/repo/tree/main/plugins/exec-plugin",
				SHA256: treeHash,
				Type:   "directory",
				Files: []lock.FileEntry{
					{Path: "plugin.json", SHA256: fetch.ComputeSHA256(manifestJSON)},
					{Path: "scripts/init.sh", SHA256: fetch.ComputeSHA256(initSh)},
				},
			},
		},
	}

	h := &harness.Harness{
		Agent:                  "agents/code.md",
		Plugins:                []harness.PluginSpec{{Path: "https://github.com/org/repo/tree/main/plugins/exec-plugin#sha256=" + treeHash}},
		AllowedRemoteResources: []string{"https://github.com/"},
	}

	printer := ui.New(os.Stdout)
	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.NoError(t, err)
	require.Len(t, lockResult.Deps, 1)

	// Verify plugin files have executable permissions.
	scriptPath := filepath.Join(h.Plugins[0].Path, "scripts", "init.sh")
	info, statErr := os.Stat(scriptPath)
	require.NoError(t, statErr)
	assert.True(t, info.Mode()&0o100 != 0,
		"plugin script should have executable permission, got %s", info.Mode())
}

func TestResolveFromLock_PluginSlots(t *testing.T) {
	manifestJSON := []byte(`{"name": "gopls-lsp"}`)
	initSh := []byte("#!/bin/bash\necho init")
	pluginFiles := map[string][]byte{
		"plugin.json":     manifestJSON,
		"scripts/init.sh": initSh,
	}
	treeHash := fetch.ComputeTreeHash(pluginFiles)

	root := t.TempDir()
	_, err := fetch.CachePutDir(root, "https://github.com/org/repo/tree/main/plugins/gopls-lsp", pluginFiles)
	require.NoError(t, err)

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "plugins[0]",
				URL:    "https://github.com/org/repo/tree/main/plugins/gopls-lsp",
				SHA256: treeHash,
				Type:   "directory",
				Files: []lock.FileEntry{
					{Path: "plugin.json", SHA256: fetch.ComputeSHA256(manifestJSON)},
					{Path: "scripts/init.sh", SHA256: fetch.ComputeSHA256(initSh)},
				},
			},
		},
	}

	h := &harness.Harness{
		Agent:                  "agents/code.md",
		Plugins:                []harness.PluginSpec{{Path: "https://github.com/org/repo/tree/main/plugins/gopls-lsp#sha256=" + treeHash}},
		AllowedRemoteResources: []string{"https://github.com/"},
	}

	printer := ui.New(os.Stdout)
	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.NoError(t, err)
	require.Len(t, lockResult.Deps, 1)

	assert.Equal(t, "directory", lockResult.Deps[0].Type)
	assert.Equal(t, "gopls-lsp", filepath.Base(h.Plugins[0].Path), "plugin basename must be the real plugin name, not 'tree'")
	assert.False(t, harness.IsURL(h.Plugins[0].Path))
}

func TestResolveFromLock_PluginSharedURLWithSkill(t *testing.T) {
	// When a plugin and skill share the same URL, the lock file deduplicates
	// by URL and records only skills[0]. The plugin should still be resolved
	// using the shared dep's local path, not silently dropped.
	manifestJSON := []byte(`{"name": "shared-dir"}`)
	pluginFiles := map[string][]byte{"plugin.json": manifestJSON}
	treeHash := fetch.ComputeTreeHash(pluginFiles)
	sharedURL := "https://github.com/org/repo/tree/main/shared-dir"

	root := t.TempDir()
	_, err := fetch.CachePutDir(root, sharedURL, pluginFiles)
	require.NoError(t, err)

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "skills[0]",
				URL:    sharedURL,
				SHA256: treeHash,
				Type:   "directory",
				Files: []lock.FileEntry{
					{Path: "plugin.json", SHA256: fetch.ComputeSHA256(manifestJSON)},
				},
			},
		},
	}

	h := &harness.Harness{
		Agent:                  "agents/code.md",
		Skills:                 []harness.SkillEntry{{Source: sharedURL + "#sha256=" + treeHash}},
		Plugins:                []harness.PluginSpec{{Path: sharedURL + "#sha256=" + treeHash}},
		AllowedRemoteResources: []string{"https://github.com/"},
	}

	printer := ui.New(os.Stdout)
	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.NoError(t, err)
	require.Len(t, lockResult.Deps, 1)

	assert.Len(t, h.Skills, 1, "skill should survive lock replay")
	assert.Len(t, h.Plugins, 1, "plugin should survive lock replay when sharing URL with skill")
	assert.False(t, harness.IsURL(h.Plugins[0].Path), "plugin should be resolved to a local path")
	assert.Equal(t, "shared-dir", filepath.Base(h.Plugins[0].Path))
}

func TestResolveFromLock_PluginRawContentURL(t *testing.T) {
	// Legacy base-composed plugin locks use raw.githubusercontent.com URLs
	// ending in /plugin.json. resolveFromLock must parse these via
	// ParseRawContentURL (not ParseForgeURL, which rejects non-github.com
	// hosts) to extract the plugin directory name.
	manifestJSON := []byte(`{"name": "gopls-lsp"}`)
	pluginFiles := map[string][]byte{
		"plugin.json": manifestJSON,
	}
	treeHash := fetch.ComputeTreeHash(pluginFiles)

	root := t.TempDir()
	pluginFileURL := "https://raw.githubusercontent.com/fullsend-ai/agents/abc123/plugins/gopls-lsp/plugin.json"
	_, err := fetch.CachePutDir(root, pluginFileURL, pluginFiles)
	require.NoError(t, err)

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "plugins[0]",
				URL:    pluginFileURL,
				SHA256: treeHash,
				Type:   "directory",
				Files: []lock.FileEntry{
					{Path: "plugin.json", SHA256: fetch.ComputeSHA256(manifestJSON)},
				},
			},
		},
	}

	h := &harness.Harness{
		Agent: "agents/code.md",
		// The slot holds the entry's URL, so replay replaces it (#8977).
		Plugins:                []harness.PluginSpec{{Path: pluginFileURL}},
		AllowedRemoteResources: []string{"https://raw.githubusercontent.com/fullsend-ai/"},
	}

	printer := ui.New(os.Stdout)
	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.NoError(t, err)
	require.Len(t, lockResult.Deps, 1)

	assert.Equal(t, "gopls-lsp", filepath.Base(h.Plugins[0].Path),
		"plugin basename must be derived from the URL directory, not the marker file")
	assert.False(t, harness.IsURL(h.Plugins[0].Path))
	assert.FileExists(t, filepath.Join(h.Plugins[0].Path, "plugin.json"))
}

func TestResolveFromLock_SkillRawContentURL(t *testing.T) {
	// Base-composed skills use raw.githubusercontent.com URLs ending in
	// /SKILL.md (see fetchBaseSkill). resolveFromLock must strip the marker
	// file to derive the skill directory name — otherwise every skill is
	// materialized under a directory literally named "SKILL.md", the
	// identity fallback and the bootstrap log label, which collides for
	// skills whose SKILL.md declares no valid name. Two skills reproduce
	// the collision the fix exists to prevent.
	putSkill := func(t *testing.T, root, slug string) lock.DependencyEntry {
		t.Helper()
		skillMD := []byte("---\nname: " + slug + "\n---\n")
		skillFiles := map[string][]byte{"SKILL.md": skillMD}
		skillFileURL := "https://raw.githubusercontent.com/fullsend-ai/agents/abc123/skills/" + slug + "/SKILL.md"
		_, err := fetch.CachePutDir(root, skillFileURL, skillFiles)
		require.NoError(t, err)
		return lock.DependencyEntry{
			URL:    skillFileURL,
			SHA256: fetch.ComputeTreeHash(skillFiles),
			Type:   "directory",
			Files: []lock.FileEntry{
				{Path: "SKILL.md", SHA256: fetch.ComputeSHA256(skillMD)},
			},
		}
	}

	root := t.TempDir()
	depA := putSkill(t, root, "pr-review")
	depA.Field = "skills[0]"
	depB := putSkill(t, root, "code-review")
	depB.Field = "skills[1]"

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{depA, depB},
	}

	// LoadWithBase has already resolved base skills to local paths, so the
	// replay verifies them without replacing the harness fields (#8977).
	h := &harness.Harness{
		Agent:                  "agents/code.md",
		Skills:                 []harness.SkillEntry{{Source: "skills/pr-review"}, {Source: "skills/code-review"}},
		AllowedRemoteResources: []string{"https://raw.githubusercontent.com/fullsend-ai/"},
	}

	printer := ui.New(os.Stdout)
	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.NoError(t, err)
	require.Len(t, lockResult.Deps, 2)
	assert.Equal(t, []harness.SkillEntry{{Source: "skills/pr-review"}, {Source: "skills/code-review"}}, h.Skills)

	assert.Equal(t, "pr-review", filepath.Base(lockResult.Deps[0].LocalPath),
		"skill basename must be derived from the URL directory, not the SKILL.md marker file")
	assert.Equal(t, "code-review", filepath.Base(lockResult.Deps[1].LocalPath),
		"skills must keep distinct basenames — the basename is the identity fallback when SKILL.md declares no valid name")
	for _, d := range lockResult.Deps {
		assert.FileExists(t, filepath.Join(d.LocalPath, "SKILL.md"))
	}
}

func TestResolveFromLock_ForgeScopedSkillNoMutation(t *testing.T) {
	// Forge-scoped base skills are locked under forge.<platform>.skills[N]
	// (see resolveBaseResources). Their paths were already merged into
	// h.Skills by ResolveForge during LoadWithBase, so resolveFromLock must
	// verify the cache entry but leave h.Skills alone — appending would
	// duplicate the skill under the cache's internal tree name.
	skillMD := []byte("---\nname: pr-review\n---\n")
	skillFiles := map[string][]byte{"SKILL.md": skillMD}
	treeHash := fetch.ComputeTreeHash(skillFiles)

	root := t.TempDir()
	skillFileURL := "https://raw.githubusercontent.com/fullsend-ai/agents/abc123/skills/pr-review/SKILL.md"
	_, err := fetch.CachePutDir(root, skillFileURL, skillFiles)
	require.NoError(t, err)
	treePath, _, err := fetch.CacheGetDir(root, treeHash)
	require.NoError(t, err)
	mergedPath, err := fetch.CacheNamedSymlink(treePath, "pr-review")
	require.NoError(t, err)
	require.True(t, filepath.IsAbs(mergedPath),
		"merged path must live in the cache, not the test working directory")

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "forge.github.skills[0]",
				URL:    skillFileURL,
				SHA256: treeHash,
				Type:   "directory",
				Files: []lock.FileEntry{
					{Path: "SKILL.md", SHA256: fetch.ComputeSHA256(skillMD)},
				},
			},
		},
	}

	h := &harness.Harness{
		Agent:                  "agents/code.md",
		Skills:                 []harness.SkillEntry{{Source: mergedPath}},
		AllowedRemoteResources: []string{"https://raw.githubusercontent.com/fullsend-ai/"},
	}

	printer := ui.New(os.Stdout)
	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.NoError(t, err)
	require.Len(t, lockResult.Deps, 1)

	require.Len(t, h.Skills, 1, "forge-scoped skill lock entries must not append to h.Skills")
	assert.Equal(t, mergedPath, h.Skills[0].Source)
}

func TestResolveFromLock_OverlayScopedSkillNoMutation(t *testing.T) {
	// Overlay-scoped skills are locked under overlays[N].skills[M]
	// (see resolveBaseResources). Their paths were already merged into
	// h.Skills by ResolveForge during LoadWithBase, so resolveFromLock must
	// verify the cache entry but leave h.Skills alone — appending would
	// duplicate the skill under the cache's internal tree name.
	skillMD := []byte("---\nname: pr-review\n---\n")
	skillFiles := map[string][]byte{"SKILL.md": skillMD}
	treeHash := fetch.ComputeTreeHash(skillFiles)

	root := t.TempDir()
	skillFileURL := "https://raw.githubusercontent.com/fullsend-ai/agents/abc123/skills/pr-review/SKILL.md"
	_, err := fetch.CachePutDir(root, skillFileURL, skillFiles)
	require.NoError(t, err)
	treePath, _, err := fetch.CacheGetDir(root, treeHash)
	require.NoError(t, err)
	mergedPath, err := fetch.CacheNamedSymlink(treePath, "pr-review")
	require.NoError(t, err)
	require.True(t, filepath.IsAbs(mergedPath),
		"merged path must live in the cache, not the test working directory")

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "overlays[0].skills[0]",
				URL:    skillFileURL,
				SHA256: treeHash,
				Type:   "directory",
				Files: []lock.FileEntry{
					{Path: "SKILL.md", SHA256: fetch.ComputeSHA256(skillMD)},
				},
			},
		},
	}

	h := &harness.Harness{
		Agent:                  "agents/code.md",
		Skills:                 []harness.SkillEntry{{Source: mergedPath}},
		AllowedRemoteResources: []string{"https://raw.githubusercontent.com/fullsend-ai/"},
	}

	printer := ui.New(os.Stdout)
	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.NoError(t, err)
	require.Len(t, lockResult.Deps, 1)

	require.Len(t, h.Skills, 1, "overlay-scoped skill lock entries must not append to h.Skills")
	assert.Equal(t, mergedPath, h.Skills[0].Source)
}

func TestResolveFromLock_OverlayScriptNoMutation(t *testing.T) {
	// Overlay scripts (pre_script, post_script, validation_loop.script) are
	// resolved during LoadWithBase and already set in the harness, so
	// resolveFromLock must verify the cache entry but not mutate the harness.
	script := []byte("#!/bin/bash\necho overlay\n")
	scriptHash := fetch.ComputeSHA256(script)

	root := t.TempDir()
	scriptURL := "https://raw.githubusercontent.com/fullsend-ai/agents/abc123/overlays/pre.sh"
	require.NoError(t, fetch.CachePut(root, scriptURL, script))

	cachePath, err := fetch.CachePath(root, scriptHash)
	require.NoError(t, err)
	cachePath = filepath.Join(cachePath, "content")

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "overlays[0].pre_script",
				URL:    scriptURL,
				SHA256: scriptHash,
				Type:   "file",
			},
		},
	}

	h := &harness.Harness{
		Agent:                  "agents/code.md",
		PreScript:              cachePath,
		AllowedRemoteResources: []string{"https://raw.githubusercontent.com/fullsend-ai/"},
	}

	printer := ui.New(os.Stdout)
	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.NoError(t, err)
	require.Len(t, lockResult.Deps, 1)

	// PreScript should remain unchanged — overlay scripts are already resolved
	assert.Equal(t, cachePath, h.PreScript)
	// Should not be appended to Skills
	assert.Len(t, h.Skills, 0)
}

func TestResolveFromLock_OverlayProviderParsed(t *testing.T) {
	// Overlay providers must be parsed and added to ResolvedProvider list,
	// not incorrectly appended as skills.
	providerYAML := []byte("name: test\ntype: openai\n")
	providerHash := fetch.ComputeSHA256(providerYAML)

	root := t.TempDir()
	providerURL := "https://raw.githubusercontent.com/fullsend-ai/agents/abc123/overlays/provider.yaml"
	require.NoError(t, fetch.CachePut(root, providerURL, providerYAML))

	cachePath, err := fetch.CachePath(root, providerHash)
	require.NoError(t, err)
	cachePath = filepath.Join(cachePath, "content")

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "overlays[0].providers[0]",
				URL:    providerURL,
				SHA256: providerHash,
				Type:   "file",
			},
		},
	}

	h := &harness.Harness{
		Agent:                  "agents/code.md",
		Providers:              []string{providerURL},
		AllowedRemoteResources: []string{"https://raw.githubusercontent.com/fullsend-ai/"},
	}

	printer := ui.New(os.Stdout)
	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.NoError(t, err)
	require.Len(t, lockResult.Deps, 1)

	// Should be in ResolvedProvider list
	require.Len(t, lockResult.Providers, 1)
	assert.Equal(t, "test", lockResult.Providers[0].Def.Name)
	assert.Equal(t, "openai", lockResult.Providers[0].Def.Type)
	assert.Equal(t, cachePath, lockResult.Providers[0].LocalPath)

	// Should not be appended to Skills
	assert.Len(t, h.Skills, 0)
}

func TestResolveFromLock_OverlayProfileParsed(t *testing.T) {
	// Overlay profiles must be parsed and added to ResolvedProfile list,
	// not incorrectly appended as skills.
	profileYAML := []byte("id: test-profile\nshell: bash\n")
	profileHash := fetch.ComputeSHA256(profileYAML)

	root := t.TempDir()
	profileURL := "https://raw.githubusercontent.com/fullsend-ai/agents/abc123/overlays/profile.yaml"
	require.NoError(t, fetch.CachePut(root, profileURL, profileYAML))

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "overlays[0].openshell.profiles[0]",
				URL:    profileURL,
				SHA256: profileHash,
				Type:   "file",
			},
		},
	}

	h := &harness.Harness{
		Agent: "agents/code.md",
		OpenShell: &harness.OpenShellConfig{
			Profiles: []string{profileURL},
		},
		AllowedRemoteResources: []string{"https://raw.githubusercontent.com/fullsend-ai/"},
	}

	printer := ui.New(os.Stdout)
	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.NoError(t, err)
	require.Len(t, lockResult.Deps, 1)

	// Should be in ResolvedProfile list
	require.Len(t, lockResult.Profiles, 1)
	assert.Equal(t, "test-profile", lockResult.Profiles[0].ID)
	assert.True(t, lockResult.Profiles[0].FromURL)

	// Should not be appended to Skills
	assert.Len(t, h.Skills, 0)
}

// A lock that records per-forge providers and profiles (a thin child over a
// base declaring forge.github and forge.gitlab variants, #8988) must replay
// only the variant the composed harness selects: a GitHub run must not attach
// or import the GitLab-only provider or profile. The selected variant is
// covered in both forms the harness can hold: the pinned URL, and the cache
// content path LoadWithBase leaves for base-composed files.
func TestResolveFromLock_ForgeVariantsReplayOnlySelectedPlatform(t *testing.T) {
	const prefix = "https://raw.githubusercontent.com/fullsend-ai/agents/abc123/"
	ghProvider := []byte("name: gh-provider\ntype: github\n")
	glProvider := []byte("name: gl-provider\ntype: gitlab\n")
	ghProfile := []byte("id: gh-profile\nshell: bash\n")
	glProfile := []byte("id: gl-profile\nshell: bash\n")

	root := t.TempDir()
	type locked struct {
		field, url string
		content    []byte
	}
	items := []locked{
		{"forge.github.providers[0]", prefix + "providers/gh.yaml", ghProvider},
		{"forge.gitlab.providers[0]", prefix + "providers/gl.yaml", glProvider},
		{"forge.github.openshell.profiles[0]", prefix + "profiles/gh.yaml", ghProfile},
		{"forge.gitlab.openshell.profiles[0]", prefix + "profiles/gl.yaml", glProfile},
	}
	entry := &lock.HarnessLock{}
	for _, it := range items {
		require.NoError(t, fetch.CachePut(root, it.url, it.content))
		entry.Dependencies = append(entry.Dependencies, lock.DependencyEntry{
			Field: it.field, URL: it.url, SHA256: fetch.ComputeSHA256(it.content), Type: "file",
		})
	}
	contentPath := func(content []byte) string {
		p, err := fetch.CachePath(root, fetch.ComputeSHA256(content))
		require.NoError(t, err)
		return filepath.Join(p, "content")
	}

	tests := []struct {
		name      string
		providers []string
		profiles  []string
	}{
		{
			name:      "selected by URL",
			providers: []string{prefix + "providers/gh.yaml#sha256=" + fetch.ComputeSHA256(ghProvider)},
			profiles:  []string{prefix + "profiles/gh.yaml"},
		},
		{
			name:      "selected by cache path",
			providers: []string{contentPath(ghProvider)},
			profiles:  []string{contentPath(ghProfile)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := &harness.Harness{
				Agent:                  "agents/code.md",
				Providers:              tt.providers,
				OpenShell:              &harness.OpenShellConfig{Profiles: tt.profiles},
				AllowedRemoteResources: []string{"https://raw.githubusercontent.com/fullsend-ai/"},
			}
			lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
			require.NoError(t, err)

			// Every entry is still verified against the cache.
			assert.Len(t, lockResult.Deps, len(items))

			var providerNames []string
			for _, p := range lockResult.Providers {
				providerNames = append(providerNames, p.Def.Name)
			}
			var profileIDs []string
			for _, p := range lockResult.Profiles {
				profileIDs = append(profileIDs, p.ID)
			}
			assert.NotContains(t, providerNames, "gl-provider")
			assert.NotContains(t, profileIDs, "gl-profile")
			if tt.name == "selected by URL" {
				assert.Equal(t, []string{"gh-provider"}, providerNames)
				assert.Equal(t, []string{"gh-profile"}, profileIDs)
			}
		})
	}
}

// TestResolveFromLock_ForgeVariantsReplayOnlySelectedTransitiveSkills checks
// that the transitive skills the lock records for a platform the run did not
// select are verified but not added to the run's skills (#8988). Nested
// dependencies are recorded before their parent, as resolve does.
func TestResolveFromLock_ForgeVariantsReplayOnlySelectedTransitiveSkills(t *testing.T) {
	const prefix = "https://github.com/fullsend-ai/agents/tree/main/skills/"
	root := t.TempDir()

	type skill struct{ name, field string }
	urlOf := func(name string) string { return prefix + name }
	hashes := make(map[string]string)
	files := make(map[string]map[string][]byte)
	for _, name := range []string{"gh-skill", "gh-dep", "gh-nested", "gl-skill", "gl-dep"} {
		files[name] = map[string][]byte{"SKILL.md": []byte("---\nname: " + name + "\n---\n")}
		hashes[name] = fetch.ComputeTreeHash(files[name])
		_, err := fetch.CachePutDir(root, urlOf(name), files[name])
		require.NoError(t, err)
	}
	var deps []lock.DependencyEntry
	for _, s := range []skill{
		{"gh-skill", "skills[0]"},
		{"gh-nested", "skills[" + urlOf("gh-dep") + ":dep0]"},
		{"gh-dep", "skills[" + urlOf("gh-skill") + ":dep0]"},
		{"gl-skill", "skills[0]"},
		{"gl-dep", "skills[" + urlOf("gl-skill") + ":dep0]"},
	} {
		deps = append(deps, lock.DependencyEntry{
			Field: s.field, URL: urlOf(s.name), SHA256: hashes[s.name], Type: "directory",
			Files: []lock.FileEntry{{Path: "SKILL.md", SHA256: fetch.ComputeSHA256(files[s.name]["SKILL.md"])}},
		})
	}
	entry := &lock.HarnessLock{Dependencies: deps}

	treePath, _, err := fetch.CacheGetDir(root, hashes["gh-skill"])
	require.NoError(t, err)
	namedPath, err := fetch.CacheNamedSymlink(treePath, "gh-skill")
	require.NoError(t, err)

	tests := []struct {
		name   string
		source string
		want   []string
	}{
		{"selected by URL", urlOf("gh-skill"), []string{"gh-skill", "gh-dep", "gh-nested"}},
		{"selected by cache path", namedPath, []string{"gh-skill", "gh-dep", "gh-nested"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := &harness.Harness{
				Agent:                  "agents/code.md",
				Skills:                 []harness.SkillEntry{{Source: tt.source}},
				AllowedRemoteResources: []string{"https://github.com/fullsend-ai/"},
			}
			lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
			require.NoError(t, err)
			// Every entry is still verified against the cache.
			assert.Len(t, lockResult.Deps, len(deps))

			var names []string
			for _, s := range h.Skills {
				names = append(names, filepath.Base(s.Source))
			}
			assert.ElementsMatch(t, tt.want, names)
		})
	}
}

// TestResolveFromLock_ForgeVariantsSharedTransitiveSkill checks that a
// transitive skill shared by two forge variants' skills is replayed for the
// later variant although the lock, which deduplicates dependencies by URL,
// records it under the first variant's parent only (#8988). Its nested
// dependencies follow, and a dependency only the other variant declares stays
// verification-only.
func TestResolveFromLock_ForgeVariantsSharedTransitiveSkill(t *testing.T) {
	const prefix = "https://github.com/fullsend-ai/agents/tree/main/skills/"
	root := t.TempDir()

	urlOf := func(name string) string { return prefix + name }
	frontmatter := map[string]string{
		"gh-skill": "---\nname: gh-skill\ndependencies:\n  - ../skills/shared\n  - ../skills/gh-only\n---\n",
		"gl-skill": "---\nname: gl-skill\ndependencies:\n  - ../skills/shared\n---\n",
		"shared":   "---\nname: shared\ndependencies:\n  - ../skills/nested\n---\n",
		"nested":   "---\nname: nested\n---\n",
		"gh-only":  "---\nname: gh-only\n---\n",
	}
	hashes := make(map[string]string)
	files := make(map[string]map[string][]byte)
	for name, md := range frontmatter {
		files[name] = map[string][]byte{"SKILL.md": []byte(md)}
		hashes[name] = fetch.ComputeTreeHash(files[name])
		_, err := fetch.CachePutDir(root, urlOf(name), files[name])
		require.NoError(t, err)
	}
	// The shared skill is recorded under the github parent only, and its
	// nested dependency before it, as resolve does.
	var deps []lock.DependencyEntry
	for _, s := range []struct{ name, field string }{
		{"gh-skill", "skills[0]"},
		{"nested", "skills[" + urlOf("shared") + ":dep0]"},
		{"shared", "skills[" + urlOf("gh-skill") + ":dep0]"},
		{"gh-only", "skills[" + urlOf("gh-skill") + ":dep1]"},
		{"gl-skill", "skills[0]"},
	} {
		deps = append(deps, lock.DependencyEntry{
			Field: s.field, URL: urlOf(s.name), SHA256: hashes[s.name], Type: "directory",
			Files: []lock.FileEntry{{Path: "SKILL.md", SHA256: fetch.ComputeSHA256(files[s.name]["SKILL.md"])}},
		})
	}
	entry := &lock.HarnessLock{Dependencies: deps}

	h := &harness.Harness{
		Agent:                  "agents/code.md",
		Skills:                 []harness.SkillEntry{{Source: urlOf("gl-skill")}},
		AllowedRemoteResources: []string{"https://github.com/fullsend-ai/"},
	}
	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
	require.NoError(t, err)
	assert.Len(t, lockResult.Deps, len(deps))

	var names []string
	for _, s := range h.Skills {
		names = append(names, filepath.Base(s.Source))
	}
	assert.ElementsMatch(t, []string{"gl-skill", "shared", "nested"}, names)
}

// lockSkillTreeFixture caches SKILL.md-only skill trees under prefix+name and
// returns their lock entries' content hashes and file lists.
func lockSkillTreeFixture(t *testing.T, root, prefix string, frontmatter map[string]string) (hashes map[string]string, files map[string]map[string][]byte) {
	t.Helper()
	hashes = make(map[string]string)
	files = make(map[string]map[string][]byte)
	for name, md := range frontmatter {
		files[name] = map[string][]byte{"SKILL.md": []byte(md)}
		hashes[name] = fetch.ComputeTreeHash(files[name])
		_, err := fetch.CachePutDir(root, prefix+name, files[name])
		require.NoError(t, err)
	}
	return hashes, files
}

// TestResolveFromLock_ForgeVariantsDependencyListedDirectlyByOtherVariant
// checks that a skill one forge variant lists directly and another variant's
// skill depends on is replayed for the second variant although the lock
// records it under the first variant's direct field only (#8988).
func TestResolveFromLock_ForgeVariantsDependencyListedDirectlyByOtherVariant(t *testing.T) {
	const prefix = "https://github.com/fullsend-ai/agents/tree/main/skills/"
	root := t.TempDir()
	urlOf := func(name string) string { return prefix + name }
	hashes, files := lockSkillTreeFixture(t, root, prefix, map[string]string{
		"a":        "---\nname: a\n---\n",
		"gl-skill": "---\nname: gl-skill\ndependencies:\n  - ../skills/a\n---\n",
	})
	var deps []lock.DependencyEntry
	for _, s := range []struct{ name, field string }{
		{"a", "skills[0]"},
		{"gl-skill", "skills[0]"},
	} {
		deps = append(deps, lock.DependencyEntry{
			Field: s.field, URL: urlOf(s.name), SHA256: hashes[s.name], Type: "directory",
			Files: []lock.FileEntry{{Path: "SKILL.md", SHA256: fetch.ComputeSHA256(files[s.name]["SKILL.md"])}},
		})
	}
	entry := &lock.HarnessLock{Dependencies: deps}

	h := &harness.Harness{
		Agent:                  "agents/code.md",
		Skills:                 []harness.SkillEntry{{Source: urlOf("gl-skill")}},
		AllowedRemoteResources: []string{"https://github.com/fullsend-ai/"},
	}
	_, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
	require.NoError(t, err)

	var names []string
	for _, s := range h.Skills {
		names = append(names, filepath.Base(s.Source))
	}
	assert.Equal(t, []string{"gl-skill", "a"}, names)
}

// TestResolveFromLock_NoTransitiveSkipsSkillDependencies replays the same lock
// with transitive resolution off (--max-depth 0): resolve would not expand
// gl-skill's SKILL.md, so replay must not add a, which only another forge
// variant lists directly.
func TestResolveFromLock_NoTransitiveSkipsSkillDependencies(t *testing.T) {
	const prefix = "https://github.com/fullsend-ai/agents/tree/main/skills/"
	root := t.TempDir()
	urlOf := func(name string) string { return prefix + name }
	hashes, files := lockSkillTreeFixture(t, root, prefix, map[string]string{
		"a":        "---\nname: a\n---\n",
		"b":        "---\nname: b\n---\n",
		"gl-skill": "---\nname: gl-skill\ndependencies:\n  - ../skills/a\n  - ../skills/b\n---\n",
	})
	// a is another variant's direct skill; b is recorded as gl-skill's own
	// dependency. Neither is resolved at --max-depth 0.
	fields := map[string]string{"a": "skills[0]", "gl-skill": "skills[0]", "b": "skills[" + urlOf("gl-skill") + ":dep1]"}
	var deps []lock.DependencyEntry
	for _, name := range []string{"a", "gl-skill", "b"} {
		deps = append(deps, lock.DependencyEntry{
			Field: fields[name], URL: urlOf(name), SHA256: hashes[name], Type: "directory",
			Files: []lock.FileEntry{{Path: "SKILL.md", SHA256: fetch.ComputeSHA256(files[name]["SKILL.md"])}},
		})
	}
	entry := &lock.HarnessLock{Dependencies: deps}

	h := &harness.Harness{
		Agent:                  "agents/code.md",
		Skills:                 []harness.SkillEntry{{Source: urlOf("gl-skill")}},
		AllowedRemoteResources: []string{"https://github.com/fullsend-ai/"},
	}
	_, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, false, ui.New(io.Discard))
	require.NoError(t, err)

	var names []string
	for _, s := range h.Skills {
		names = append(names, filepath.Base(s.Source))
	}
	assert.Equal(t, []string{"gl-skill"}, names)
}

// TestResolveFromLock_URLSkillAtAnotherVariantsSlot checks that a URL skill the
// lock recorded at another forge variant's skills[N] index is still replayed
// from its cached path rather than dropped (#8985).
func TestResolveFromLock_URLSkillAtAnotherVariantsSlot(t *testing.T) {
	const prefix = "https://github.com/fullsend-ai/agents/tree/main/skills/"
	root := t.TempDir()
	hashes, _ := lockSkillTreeFixture(t, root, prefix, map[string]string{
		"xskill": "---\nname: xskill\n---\n",
		"yskill": "---\nname: yskill\n---\n",
	})
	// github lists [yskill] and gitlab [xskill, yskill]; github is locked first.
	entry := &lock.HarnessLock{Dependencies: []lock.DependencyEntry{
		{Field: "skills[0]", URL: prefix + "yskill", SHA256: hashes["yskill"], Type: "directory"},
		{Field: "skills[0]", URL: prefix + "xskill", SHA256: hashes["xskill"], Type: "directory"},
	}}
	h := &harness.Harness{
		Agent: "agents/code.md",
		Skills: []harness.SkillEntry{
			{Source: prefix + "xskill#sha256=" + hashes["xskill"]},
			{Source: prefix + "yskill#sha256=" + hashes["yskill"]},
		},
		AllowedRemoteResources: []string{"https://github.com/fullsend-ai/"},
	}
	_, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
	require.NoError(t, err)
	var names []string
	for _, s := range h.Skills {
		names = append(names, filepath.Base(s.Source))
	}
	assert.Equal(t, []string{"xskill", "yskill"}, names)
}

// TestResolveFromLock_TransitiveSkillAlreadyHeldNotDuplicated checks that a
// transitive skill the run already holds by cache path is not appended again.
func TestResolveFromLock_TransitiveSkillAlreadyHeldNotDuplicated(t *testing.T) {
	const prefix = "https://github.com/fullsend-ai/agents/tree/main/skills/"
	root := t.TempDir()
	hashes, _ := lockSkillTreeFixture(t, root, prefix, map[string]string{
		"parent": "---\nname: parent\ndependencies:\n  - ../skills/dep\n---\n",
		"dep":    "---\nname: dep\n---\n",
	})
	entry := &lock.HarnessLock{Dependencies: []lock.DependencyEntry{
		{Field: "skills[" + prefix + "parent:dep0]", URL: prefix + "dep", SHA256: hashes["dep"], Type: "directory"},
		{Field: "skills[0]", URL: prefix + "parent", SHA256: hashes["parent"], Type: "directory"},
	}}
	treePath, _, err := fetch.CacheGetDir(root, hashes["dep"])
	require.NoError(t, err)
	depPath, err := fetch.CacheNamedSymlink(treePath, "dep")
	require.NoError(t, err)

	h := &harness.Harness{
		Agent:                  "agents/code.md",
		Skills:                 []harness.SkillEntry{{Source: prefix + "parent"}, {Source: depPath}},
		AllowedRemoteResources: []string{"https://github.com/fullsend-ai/"},
	}
	_, err = resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
	require.NoError(t, err)
	var names []string
	for _, s := range h.Skills {
		names = append(names, filepath.Base(s.Source))
	}
	assert.Equal(t, []string{"parent", "dep"}, names)
}

// TestResolveFromLock_CachePathSkillDependenciesNotExpanded checks that a
// skill composed to a cache path (from a base) does not pull in the
// dependencies its SKILL.md declares, which resolve never expands for it,
// even when another variant's entry holds one of them.
func TestResolveFromLock_CachePathSkillDependenciesNotExpanded(t *testing.T) {
	const prefix = "https://github.com/fullsend-ai/agents/tree/main/skills/"
	root := t.TempDir()
	hashes, _ := lockSkillTreeFixture(t, root, prefix, map[string]string{
		"base-skill": "---\nname: base-skill\ndependencies:\n  - ../skills/other\n---\n",
		"other":      "---\nname: other\n---\n",
	})
	entry := &lock.HarnessLock{Dependencies: []lock.DependencyEntry{
		{Field: "forge.github.skills[0]", URL: prefix + "base-skill", SHA256: hashes["base-skill"], Type: "directory"},
		{Field: "skills[0]", URL: prefix + "other", SHA256: hashes["other"], Type: "directory"},
	}}
	treePath, _, err := fetch.CacheGetDir(root, hashes["base-skill"])
	require.NoError(t, err)
	namedPath, err := fetch.CacheNamedSymlink(treePath, "base-skill")
	require.NoError(t, err)

	h := &harness.Harness{
		Agent:                  "agents/code.md",
		Skills:                 []harness.SkillEntry{{Source: namedPath}},
		AllowedRemoteResources: []string{"https://github.com/fullsend-ai/"},
	}
	_, err = resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
	require.NoError(t, err)
	require.Len(t, h.Skills, 1)
	assert.Equal(t, namedPath, h.Skills[0].Source)
}

// TestResolveFromLock_TransitiveSkillPinMismatch checks that a selected skill
// whose SKILL.md pins a dependency to another revision than the lock records
// fails replay, because the lock collapses variants naming one URL to the
// first pin recorded (#8988).
func TestResolveFromLock_TransitiveSkillPinMismatch(t *testing.T) {
	const prefix = "https://github.com/fullsend-ai/agents/tree/main/skills/"
	root := t.TempDir()
	urlOf := func(name string) string { return prefix + name }
	otherPin := fetch.ComputeSHA256([]byte("another revision"))
	sharedPin := fetch.ComputeTreeHash(map[string][]byte{"SKILL.md": []byte("---\nname: shared\n---\n")})

	run := func(t *testing.T, glPin string) (*harness.Harness, error) {
		t.Helper()
		hashes, files := lockSkillTreeFixture(t, root, prefix, map[string]string{
			"gh-skill": "---\nname: gh-skill\ndependencies:\n  - \"../skills/shared\"\n---\n",
			"gl-skill": "---\nname: gl-skill\ndependencies:\n  - \"../skills/shared#sha256=" + glPin + "\"\n---\n",
			"shared":   "---\nname: shared\n---\n",
		})
		var deps []lock.DependencyEntry
		for _, s := range []struct{ name, field string }{
			{"gh-skill", "skills[0]"},
			{"shared", "skills[" + urlOf("gh-skill") + ":dep0]"},
			{"gl-skill", "skills[0]"},
		} {
			deps = append(deps, lock.DependencyEntry{
				Field: s.field, URL: urlOf(s.name), SHA256: hashes[s.name], Type: "directory",
				Files: []lock.FileEntry{{Path: "SKILL.md", SHA256: fetch.ComputeSHA256(files[s.name]["SKILL.md"])}},
			})
		}
		h := &harness.Harness{
			Agent:                  "agents/code.md",
			Skills:                 []harness.SkillEntry{{Source: urlOf("gl-skill")}},
			AllowedRemoteResources: []string{"https://github.com/fullsend-ai/"},
		}
		_, err := resolveFromLock(h, &lock.HarnessLock{Dependencies: deps}, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
		return h, err
	}

	t.Run("mismatched pin", func(t *testing.T) {
		_, err := run(t, otherPin)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "pinned to another revision")
	})
	t.Run("matching pin", func(t *testing.T) {
		h, err := run(t, sharedPin)
		require.NoError(t, err)
		require.Len(t, h.Skills, 2)
		assert.Equal(t, "gl-skill", filepath.Base(h.Skills[0].Source))
		assert.Equal(t, "shared", filepath.Base(h.Skills[1].Source))
	})
	t.Run("selected skill pinned to another revision", func(t *testing.T) {
		// The run's own skill pins a revision the lock did not record, so
		// expanding the locked SKILL.md would select another revision's
		// dependencies.
		hashes, _ := lockSkillTreeFixture(t, root, prefix, map[string]string{
			"gl-skill": "---\nname: gl-skill\n---\n",
		})
		entry := &lock.HarnessLock{Dependencies: []lock.DependencyEntry{
			{Field: "skills[0]", URL: urlOf("gl-skill"), SHA256: hashes["gl-skill"], Type: "directory"},
		}}
		h := &harness.Harness{
			Agent:                  "agents/code.md",
			Skills:                 []harness.SkillEntry{{Source: urlOf("gl-skill") + "#sha256=" + otherPin}},
			AllowedRemoteResources: []string{"https://github.com/fullsend-ai/"},
		}
		_, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "pinned to another revision")
	})
}

// TestResolveFromLock_ForgeEntryPinMismatch checks that a provider or profile
// whose declared #sha256 pin differs from the locked hash fails replay: the
// lock collapses forge variants naming one URL to the first pin recorded, so
// replaying it would run another revision's bytes (#8988).
func TestResolveFromLock_ForgeEntryPinMismatch(t *testing.T) {
	const prefix = "https://raw.githubusercontent.com/fullsend-ai/agents/abc123/"
	provider := []byte("name: shared-provider\ntype: github\n")
	profile := []byte("id: shared-profile\nshell: bash\n")
	otherPin := fetch.ComputeSHA256([]byte("another revision"))

	root := t.TempDir()
	items := []struct {
		field, url string
		content    []byte
	}{
		{"forge.github.providers[0]", prefix + "providers/shared.yaml", provider},
		{"forge.github.openshell.profiles[0]", prefix + "profiles/shared.yaml", profile},
	}
	entry := &lock.HarnessLock{}
	for _, it := range items {
		require.NoError(t, fetch.CachePut(root, it.url, it.content))
		entry.Dependencies = append(entry.Dependencies, lock.DependencyEntry{
			Field: it.field, URL: it.url, SHA256: fetch.ComputeSHA256(it.content), Type: "file",
		})
	}

	newHarness := func(providerPin, profilePin string) *harness.Harness {
		return &harness.Harness{
			Agent:                  "agents/code.md",
			Providers:              []string{items[0].url + "#sha256=" + providerPin},
			OpenShell:              &harness.OpenShellConfig{Profiles: []string{items[1].url + "#sha256=" + profilePin}},
			AllowedRemoteResources: []string{"https://raw.githubusercontent.com/fullsend-ai/"},
		}
	}
	locked := []string{fetch.ComputeSHA256(provider), fetch.ComputeSHA256(profile)}

	_, err := resolveFromLock(newHarness(locked[0], locked[1]), entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
	require.NoError(t, err)

	_, err = resolveFromLock(newHarness(otherPin, locked[1]), entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "forge.github.providers[0]")
	assert.Contains(t, err.Error(), "pinned to another revision")

	_, err = resolveFromLock(newHarness(locked[0], otherPin), entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "forge.github.openshell.profiles[0]")
}

func TestResolveFromLock_SkillRepoRootURLRejected(t *testing.T) {
	// A skills[N] lock entry whose URL is a forge repo root has no directory
	// segment to name the skill after; resolveFromLock must surface the
	// lockTreeDirName error instead of materializing a misnamed skill.
	skillMD := []byte("---\nname: x\n---\n")
	skillFiles := map[string][]byte{"SKILL.md": skillMD}

	root := t.TempDir()
	repoRootURL := "https://github.com/fullsend-ai/agents/tree/main"
	_, err := fetch.CachePutDir(root, repoRootURL, skillFiles)
	require.NoError(t, err)

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "skills[0]",
				URL:    repoRootURL,
				SHA256: fetch.ComputeTreeHash(skillFiles),
				Type:   "directory",
				Files: []lock.FileEntry{
					{Path: "SKILL.md", SHA256: fetch.ComputeSHA256(skillMD)},
				},
			},
		},
	}

	h := &harness.Harness{
		Agent:                  "agents/code.md",
		Skills:                 []harness.SkillEntry{{Source: "skills/x"}},
		AllowedRemoteResources: []string{"https://github.com/fullsend-ai/"},
	}

	printer := ui.New(os.Stdout)
	_, err = resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "skills[0]: URL must point to a directory inside the repo, not the repo root")
}

func TestResolveFromLock_PluginInvalidBasenameRejected(t *testing.T) {
	// A plugins[N] lock entry whose derived directory name fails
	// ValidPluginBasename must be rejected — CacheNamedSymlink would
	// otherwise silently substitute a reserved internal name.
	manifest := []byte(`{"name": "bad"}`)
	pluginFiles := map[string][]byte{"plugin.json": manifest}

	root := t.TempDir()
	pluginFileURL := "https://raw.githubusercontent.com/fullsend-ai/agents/abc123/plugins/bad.name/plugin.json"
	_, err := fetch.CachePutDir(root, pluginFileURL, pluginFiles)
	require.NoError(t, err)

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "plugins[0]",
				URL:    pluginFileURL,
				SHA256: fetch.ComputeTreeHash(pluginFiles),
				Type:   "directory",
				Files: []lock.FileEntry{
					{Path: "plugin.json", SHA256: fetch.ComputeSHA256(manifest)},
				},
			},
		},
	}

	h := &harness.Harness{
		Agent:                  "agents/code.md",
		Plugins:                []harness.PluginSpec{{Path: "plugins/bad.name"}},
		AllowedRemoteResources: []string{"https://raw.githubusercontent.com/fullsend-ai/"},
	}

	printer := ui.New(os.Stdout)
	_, err = resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "contains invalid characters")
}

func TestLockTreeDirName(t *testing.T) {
	tests := []struct {
		name    string
		field   string
		url     string
		want    string
		wantErr string
	}{
		{
			name:  "forge tree URL uses deepest path segment",
			field: "skills[0]",
			url:   "https://github.com/org/repo/tree/main/skills/pr-review",
			want:  "pr-review",
		},
		{
			name:    "forge repo root rejected",
			field:   "skills[0]",
			url:     "https://github.com/org/repo/tree/main",
			wantErr: "must point to a directory inside the repo",
		},
		{
			name:  "raw SKILL.md marker stripped",
			field: "skills[0]",
			url:   "https://raw.githubusercontent.com/org/repo/abc123/skills/pr-review/SKILL.md",
			want:  "pr-review",
		},
		{
			name:  "raw plugin.json marker stripped",
			field: "plugins[0]",
			url:   "https://raw.githubusercontent.com/org/repo/abc123/plugins/gopls-lsp/plugin.json",
			want:  "gopls-lsp",
		},
		{
			name:  "raw plugin directory URL uses directory basename",
			field: "plugins[0]",
			url:   "https://raw.githubusercontent.com/org/repo/abc123/plugins/gopls-lsp/",
			want:  "gopls-lsp",
		},
		{
			name:    "raw marker at ref root rejected",
			field:   "skills[0]",
			url:     "https://raw.githubusercontent.com/org/repo/abc123/SKILL.md",
			wantErr: "must point to a marker file inside a directory",
		},
		{
			name:  "raw non-marker URL keeps last segment",
			field: "skills[0]",
			url:   "https://raw.githubusercontent.com/org/repo/abc123/skills/pr-review",
			want:  "pr-review",
		},
		{
			name:  "unparseable URL falls back to last segment",
			field: "skills[0]",
			url:   "https://example.com/skills/my-skill",
			want:  "my-skill",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := lockTreeDirName(tt.field, tt.url)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestLockTreeDirName_ConfiguredGitHubHost pins that a raw marker URL on the
// configured GitHub host (GHES) names the skill or plugin directory, as
// fetchBaseSkillDir does, rather than the marker file (#9037).
func TestLockTreeDirName_ConfiguredGitHubHost(t *testing.T) {
	skillURL := "https://ghe.example.com/org/repo/raw/abc123/skills/triage/SKILL.md"

	t.Setenv(forge.GitHubServerURLEnv, "")
	got, err := lockTreeDirName("skills[0]", skillURL)
	require.NoError(t, err)
	assert.Equal(t, "SKILL.md", got, "without the configured host the URL is not parsed as raw content")

	t.Setenv(forge.GitHubServerURLEnv, "https://ghe.example.com")
	got, err = lockTreeDirName("skills[0]", skillURL)
	require.NoError(t, err)
	assert.Equal(t, "triage", got)

	got, err = lockTreeDirName("plugins[0]", "https://ghe.example.com/org/repo/raw/abc123/plugins/gopls-lsp/plugin.json")
	require.NoError(t, err)
	assert.Equal(t, "gopls-lsp", got)

	_, err = lockTreeDirName("skills[0]", "https://ghe.example.com/org/repo/raw/abc123/SKILL.md")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must point to a marker file inside a directory")
}

func TestResolveFromLock_LocalPathsSurviveStrip(t *testing.T) {
	// When a harness has URL resources (with lock deps) AND local-path
	// profiles/providers (without lock deps), the lock strip must keep the
	// local-path entries so the second ResolveHarness pass can process them.
	skillContent := []byte("id: my-skill\nname: My Skill\n")
	skillHash := fetch.ComputeSHA256(skillContent)

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, "https://example.com/skills/my.yaml", skillContent))

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "skills[0]",
				URL:    "https://example.com/skills/my.yaml",
				SHA256: skillHash,
			},
		},
	}

	h := &harness.Harness{
		Agent:  "agents/code.md",
		Skills: []harness.SkillEntry{{Source: "https://example.com/skills/my.yaml#sha256=" + skillHash}},
		OpenShell: &harness.OpenShellConfig{
			Profiles: []string{"/workspace/.fullsend/profiles/claude-code.yaml"},
		},
		Providers:              []string{"local-bare-name", "/workspace/.fullsend/providers/custom.yaml"},
		AllowedRemoteResources: []string{"https://example.com/"},
	}

	printer := ui.New(os.Stdout)
	_, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.NoError(t, err)

	// Local-path profile must survive the strip.
	require.Len(t, h.OpenShell.Profiles, 1)
	assert.Equal(t, "/workspace/.fullsend/profiles/claude-code.yaml", h.OpenShell.Profiles[0])

	// Bare name AND local-path provider must survive; URL was stripped.
	require.Len(t, h.Providers, 2)
	assert.Equal(t, "local-bare-name", h.Providers[0])
	assert.Equal(t, "/workspace/.fullsend/providers/custom.yaml", h.Providers[1])
}

func TestResolveFromLock_ProfileAndProviderReconstruction(t *testing.T) {
	profileContent := []byte("id: anthropic\nname: Anthropic\n")
	profileHash := fetch.ComputeSHA256(profileContent)

	providerContent := []byte("name: my-provider\ntype: anthropic\ncredentials:\n  API_KEY: ${ANTHROPIC_KEY}\n")
	providerHash := fetch.ComputeSHA256(providerContent)

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, "https://example.com/profiles/anthropic.yaml", profileContent))
	require.NoError(t, fetch.CachePut(root, "https://example.com/providers/my.yaml", providerContent))

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{
				Field:  "openshell.profiles[0]",
				URL:    "https://example.com/profiles/anthropic.yaml",
				SHA256: profileHash,
			},
			{
				Field:  "providers[0]",
				URL:    "https://example.com/providers/my.yaml",
				SHA256: providerHash,
			},
		},
	}

	h := &harness.Harness{
		Agent: "agents/code.md",
		OpenShell: &harness.OpenShellConfig{
			Profiles: []string{"https://example.com/profiles/anthropic.yaml#sha256=" + profileHash},
		},
		Providers:              []string{"https://example.com/providers/my.yaml#sha256=" + providerHash},
		AllowedRemoteResources: []string{"https://example.com/"},
	}

	printer := ui.New(os.Stdout)
	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, printer)
	require.NoError(t, err)
	require.Len(t, lockResult.Profiles, 1)
	assert.Equal(t, "anthropic", lockResult.Profiles[0].ID)
	require.Len(t, lockResult.Providers, 1)
	assert.Equal(t, "my-provider", lockResult.Providers[0].Def.Name)
	assert.Equal(t, "anthropic", lockResult.Providers[0].Def.Type)
	require.Len(t, lockResult.Deps, 2)
}

func TestResolveFromLock_URLBaseHostFilesNotSkills(t *testing.T) {
	// A URL base's relative host_files are fetched by resolveBaseHostFiles
	// and locked as host_files[N].src, forge.<platform>.host_files[N].src
	// and overlays[N].host_files[M].src. LoadWithBase already rewrites each
	// src to its cached path, so replaying the lock must leave h.Skills and
	// h.HostFiles unchanged instead of appending the files as skills.
	// forge and overlays cannot coexist in one harness, so each scope is
	// its own base.
	tests := []struct {
		name  string
		field string
		block string
	}{
		{
			name:  "top-level",
			field: "host_files[0].src",
			block: "host_files:\n  - src: files/data.txt\n    dest: /tmp/data.txt\n",
		},
		{
			name:  "forge",
			field: "forge.github.host_files[0].src",
			block: "forge:\n  github:\n    host_files:\n      - src: files/data.txt\n        dest: /tmp/data.txt\n",
		},
		{
			name:  "overlays",
			field: "overlays[0].host_files[0].src",
			block: "overlays:\n  - when: 'runtime.forge == \"github\"'\n    host_files:\n      - src: files/data.txt\n        dest: /tmp/data.txt\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testURLBaseHostFileReplay(t, tt.block, tt.field)
		})
	}
}

func testURLBaseHostFileReplay(t *testing.T, hostFilesBlock, wantField string) {
	t.Helper()
	baseContent := []byte("agent: agents/shared.md\nrole: test\n" + hostFilesBlock)
	baseHash := fetch.ComputeSHA256(baseContent)
	policyContent := []byte("version: 1\n")
	policyHash := fetch.ComputeSHA256(policyContent)

	srv, policy := newLockTestServer(t, map[string][]byte{
		"/harness/base.yaml": baseContent,
		"/agents/shared.md":  []byte("# shared agent"),
		"/files/data.txt":    []byte("data"),
		"/policies/p.yaml":   policyContent,
	})

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	childContent := fmt.Sprintf("base: \"%s/harness/base.yaml#sha256=%s\"\npolicy: \"%s/policies/p.yaml#sha256=%s\"\nallowed_remote_resources:\n  - \"%s/\"\n",
		srv.URL, baseHash, srv.URL, policyHash, srv.URL)
	harnessPath := filepath.Join(dir, "harness", "code.yaml")
	require.NoError(t, os.WriteFile(harnessPath, []byte(childContent), 0o644))
	orgConfig := fmt.Sprintf("allowed_remote_resources:\n  - \"%s/\"\n", srv.URL)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(orgConfig), 0o644))

	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = fetch.FetchPolicy{} }()

	printer := ui.New(os.Stdout)
	require.NoError(t, runLock(context.Background(), "code", dir, "github", false, resolveFlags{}, printer))

	lf, err := lock.Load(filepath.Join(dir, "lock.yaml"))
	require.NoError(t, err)
	require.NotNil(t, lf)
	entry := lf.Lookup("code")
	require.NotNil(t, entry)
	fields := make([]string, 0, len(entry.Dependencies))
	for _, d := range entry.Dependencies {
		fields = append(fields, d.Field)
	}
	require.Contains(t, fields, wantField)

	// Replay offline, as fullsend run does.
	orgAllowlist := []string{srv.URL + "/"}
	h, _, err := harness.LoadWithBase(context.Background(), harnessPath, harness.ComposeOpts{
		WorkspaceRoot: dir,
		FetchPolicy:   fetch.FetchPolicy{Offline: true},
		ForgePlatform: "github",
		OrgAllowlist:  orgAllowlist,
	})
	require.NoError(t, err)
	require.NoError(t, h.ResolveRelativeTo(dir))

	require.Len(t, h.HostFiles, 1)
	assert.True(t, strings.HasPrefix(h.HostFiles[0].Src, filepath.Join(dir, ".fullsend-cache")),
		"host file must point into the cache before replay, got %s", h.HostFiles[0].Src)
	assert.Equal(t, "/tmp/data.txt", h.HostFiles[0].Dest)
	hostFilesBefore := append([]harness.HostFile(nil), h.HostFiles...)
	skillsBefore := append([]harness.SkillEntry(nil), h.Skills...)

	_, err = resolveFromLock(h, entry, "fullsend lock --update", dir, orgAllowlist, false, true, printer)
	require.NoError(t, err)

	assert.Equal(t, skillsBefore, h.Skills, "host_files lock entries must not be appended as skills")
	assert.Equal(t, hostFilesBefore, h.HostFiles, "host_files must keep their cached paths")
}

func TestResolveFromLock_UnknownFieldNotSkill(t *testing.T) {
	// A lock entry whose field has no harness slot is cache-verified but
	// must not be appended to h.Skills.
	content := []byte("unknown dependency")
	hash := fetch.ComputeSHA256(content)

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, "https://example.com/unknown", content))

	entry := &lock.HarnessLock{
		Dependencies: []lock.DependencyEntry{
			{Field: "mystery[0].src", URL: "https://example.com/unknown", SHA256: hash},
		},
	}

	h := &harness.Harness{
		Agent:                  "agents/code.md",
		AllowedRemoteResources: []string{"https://example.com/"},
	}

	lockResult, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(os.Stdout))
	require.NoError(t, err)
	require.Len(t, lockResult.Deps, 1)
	assert.Empty(t, h.Skills)
}

func TestIsTransitiveSkillLockField(t *testing.T) {
	for field, want := range map[string]bool{
		"skills[https://example.com/main:dep0]":  true,
		"skills[https://example.com/main:dep12]": true,
		"skills[0]":                              false,
		"skills[https://example.com/main:dep]":   false,
		"skills[https://example.com/main:depx]":  false,
		"skills[:dep0]":                          false,
		"skills[0].overrides[a.md]":              false,
		"host_files[0].src":                      false,
		"forge.github.skills[x:dep0]":            false,
	} {
		assert.Equal(t, want, isTransitiveSkillLockField(field), field)
	}
}

// An api_servers[N].script lock entry replaces a harness field that still
// holds its URL with the cached, executable copy, and leaves any other value
// alone (the replay write path itself — the LoadWithBase-based
// replay tests resolve the script to a cache path before replay, so they never
// reach the write).
func TestResolveFromLock_APIServerScriptEntryReplacesURLHolder(t *testing.T) {
	content := []byte("#!/bin/sh\necho base api\n")
	hash := fetch.ComputeSHA256(content)
	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, "https://example.com/scripts/api.sh", content))

	entry := &lock.HarnessLock{Dependencies: []lock.DependencyEntry{
		{Field: "api_servers[0].script", URL: "https://example.com/scripts/api.sh", SHA256: hash},
	}}
	newHarness := func(script string) *harness.Harness {
		return &harness.Harness{
			APIServers:             []harness.APIServer{{Name: "api", Script: script}},
			AllowedRemoteResources: []string{"https://example.com/"},
		}
	}

	h := newHarness("https://example.com/scripts/api.sh#sha256=" + hash)
	_, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
	require.NoError(t, err)
	assert.False(t, harness.IsURL(h.APIServers[0].Script), "the URL holder is replaced by the cached copy")
	info, err := os.Stat(h.APIServers[0].Script)
	require.NoError(t, err)
	assert.NotZero(t, info.Mode()&0o111, "a replaced api server script is executable")

	h = newHarness("/work/scripts/api.sh")
	_, err = resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
	require.NoError(t, err)
	assert.Equal(t, "/work/scripts/api.sh", h.APIServers[0].Script,
		"a local path the lock entry does not name is left alone")
}
