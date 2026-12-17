package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/repos"
)

// actionsTestFlags skips the default-branch check for unrelated runAgent tests
// that simulate GitHub Actions without a checkout or forge credentials.
func actionsTestFlags() resolveFlags {
	return resolveFlags{
		maxDepth:     10,
		maxResources: 50,
		checkKillSwitch: func(context.Context, string, string, string, func(string) string, killSwitchReadOptions) (bool, error) {
			return false, nil
		},
	}
}

// newCheckoutDir creates dir (and its parents) under root with a .git
// directory whose origin remote is originURL, as actions/checkout leaves.
func newCheckoutDir(t *testing.T, dir, originURL string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".git"), 0o755))
	cfg := "[core]\n\trepositoryformatversion = 0\n[remote \"origin\"]\n\turl = " + originURL + "\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".git", "config"), []byte(cfg), 0o644))
}

// newWorkspace returns a GITHUB_WORKSPACE that is a checkout of acme/repo.
func newWorkspace(t *testing.T) string {
	t.Helper()
	workspace := t.TempDir()
	newCheckoutDir(t, workspace, "https://github.com/acme/repo")
	return workspace
}

// rawContentsClient serves GetRawFileContentAtRef from raw and fails the
// JSON-based GetFileContentAtRef, like a >1 MiB file the JSON read cannot
// carry.
type rawContentsClient struct {
	*forge.FakeClient
	raw map[string][]byte
}

func (c *rawContentsClient) GetFileContentAtRef(context.Context, string, string, string, string) ([]byte, error) {
	return nil, nil // the contents API JSON of a >1 MiB file: empty content
}

func (c *rawContentsClient) GetRawFileContentAtRef(_ context.Context, owner, repo, path, _ string) ([]byte, error) {
	if data, ok := c.raw[owner+"/"+repo+"/"+path]; ok {
		return data, nil
	}
	return nil, fmt.Errorf("%w: %s", forge.ErrNotFound, path)
}

// flakyContentsClient fails GetFileContentAtRef with failErr for its first
// failures calls, then serves the embedded fake.
type flakyContentsClient struct {
	*forge.FakeClient
	failures int
	failErr  error
	calls    int
}

func (c *flakyContentsClient) GetFileContentAtRef(ctx context.Context, owner, repo, path, ref string) ([]byte, error) {
	c.calls++
	if c.calls <= c.failures {
		return nil, c.failErr
	}
	return c.FakeClient.GetFileContentAtRef(ctx, owner, repo, path, ref)
}

// Only the pinned commit serves files, so a read by mutable branch name fails.
const killSwitchCommit = "aabbccddeeff00112233445566778899aabbccdd"

// newDefaultBranchFake serves files at the tip of acme/repo's main branch.
func newDefaultBranchFake(files map[string]string) *forge.FakeClient {
	fc := forge.NewFakeClient()
	fc.Repos = []forge.Repository{{Name: "repo", FullName: "acme/repo", DefaultBranch: "main"}}
	fc.BranchRefs = map[string]string{"acme/repo/main": killSwitchCommit}
	fc.FileContentsRef = map[string][]byte{}
	fc.DirContents["acme/repo/@"+killSwitchCommit] = []forge.DirectoryEntry{{Path: "README.md", Type: "file"}}
	for p, content := range files {
		fc.FileContentsRef["acme/repo/"+p+"@"+killSwitchCommit] = []byte(content)
	}
	return fc
}

// fakeKillSwitchCheck keeps the real checkout, retry and parsing logic with
// a per-run forge client and no retry delay.
func fakeKillSwitchCheck(client forge.Client) killSwitchCheckFunc {
	return killSwitchReader{newClient: func(string) forge.Client { return client }}.check
}

func recordingKillSwitchCheck(client forge.Client) (killSwitchCheckFunc, *[]string) {
	var tokens []string
	reader := killSwitchReader{newClient: func(token string) forge.Client {
		tokens = append(tokens, token)
		return client
	}}
	return reader.check, &tokens
}

// killSwitchActionsEnv returns a getenv for a GitHub Actions run of acme/repo with
// the given workspace.
func killSwitchActionsEnv(workspace string) func(string) string {
	env := map[string]string{
		"GITHUB_ACTIONS":    "true",
		"GITHUB_REPOSITORY": "acme/repo",
		"GITHUB_WORKSPACE":  workspace,
	}
	return func(k string) string { return env[k] }
}

func TestCheckDefaultBranchKillSwitch(t *testing.T) {
	for _, tt := range []struct {
		name          string
		files         map[string]string
		wantActive    bool
		noLocalConfig bool
	}{
		{name: "on in config.yaml", files: map[string]string{".fullsend/config.yaml": "kill_switch: true\n"}, wantActive: true},
		{name: "on in config.base.yaml", files: map[string]string{".fullsend/config.yaml": "agents: []\n", ".fullsend/config.base.yaml": "kill_switch: true\n"}, wantActive: true},
		{name: "on in a base-only config", files: map[string]string{".fullsend/config.base.yaml": "kill_switch: true\n"}, wantActive: true},
		{name: "off in both", files: map[string]string{".fullsend/config.yaml": "kill_switch: false\n", ".fullsend/config.base.yaml": "kill_switch: false\n"}},
		{name: "off in config.yaml over on in config.base.yaml", files: map[string]string{".fullsend/config.yaml": "kill_switch: false\n", ".fullsend/config.base.yaml": "kill_switch: true\n"}},
		{name: "no local or remote config", noLocalConfig: true},
		{name: "new config on the default branch", noLocalConfig: true, files: map[string]string{".fullsend/config.yaml": "kill_switch: true\n"}, wantActive: true},
		{name: "empty overlay is present", files: map[string]string{".fullsend/config.yaml": ""}},
		{name: "only sibling base is present", files: map[string]string{".fullsend/.fullsend/config.base.yaml": "kill_switch: false\n"}},
		{name: "only sibling overlay is present", files: map[string]string{".fullsend/.fullsend/config.yaml": "kill_switch: false\n"}},
		{name: "on in the sibling config with no config.yaml", files: map[string]string{".fullsend/.fullsend/config.yaml": "kill_switch: true\n"}, wantActive: true},
		{name: "base-only requested directory over a sibling base", files: map[string]string{".fullsend/config.base.yaml": "kill_switch: false\n", ".fullsend/.fullsend/config.base.yaml": "kill_switch: true\n"}},
		{name: "base-only requested directory on over a sibling base off", files: map[string]string{".fullsend/config.base.yaml": "kill_switch: true\n", ".fullsend/.fullsend/config.base.yaml": "kill_switch: false\n"}, wantActive: true},
		{name: "sibling config.yaml over a requested base", files: map[string]string{".fullsend/config.base.yaml": "kill_switch: false\n", ".fullsend/.fullsend/config.yaml": "kill_switch: true\n"}, wantActive: true},
		{name: "sibling config ignored next to config.yaml", files: map[string]string{".fullsend/config.yaml": "agents: []\n", ".fullsend/.fullsend/config.yaml": "kill_switch: true\n"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			check, tokens := recordingKillSwitchCheck(newDefaultBranchFake(tt.files))
			workspace := newWorkspace(t)
			active, err := check(context.Background(), repos.ForgeGitHub, filepath.Join(workspace, ".fullsend"), "ghs_job", killSwitchActionsEnv(workspace), killSwitchReadOptions{hasLocalConfig: !tt.noLocalConfig})
			require.NoError(t, err)
			assert.Equal(t, tt.wantActive, active)
			assert.Equal(t, []string{"ghs_job"}, *tokens, "the run's own token reads the config")
		})
	}
}

// TestCheckDefaultBranchKillSwitch_WorkspaceRoot covers the action's default
// --fullsend-dir, the workspace itself: the config is read at the root.
func TestCheckDefaultBranchKillSwitch_WorkspaceRoot(t *testing.T) {
	check := fakeKillSwitchCheck(newDefaultBranchFake(map[string]string{"config.yaml": "kill_switch: true\n"}))
	workspace := newWorkspace(t)
	active, err := check(context.Background(), repos.ForgeGitHub, workspace, "ghs_job", killSwitchActionsEnv(workspace), killSwitchReadOptions{hasLocalConfig: true})
	require.NoError(t, err)
	assert.True(t, active)
}

func TestCheckDefaultBranchKillSwitch_Skipped(t *testing.T) {
	workspace := newWorkspace(t)
	for _, tt := range []struct {
		name   string
		forge  string
		getenv func(string) string
	}{
		{name: "gitlab forge", forge: repos.ForgeGitLab, getenv: killSwitchActionsEnv(workspace)},
		{name: "forgejo forge", forge: repos.ForgeForgejo, getenv: killSwitchActionsEnv(workspace)},
		{name: "not in GitHub Actions", forge: repos.ForgeGitHub, getenv: func(string) string { return "" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			check, tokens := recordingKillSwitchCheck(newDefaultBranchFake(map[string]string{".fullsend/config.yaml": "kill_switch: true\n"}))
			active, err := check(context.Background(), tt.forge, filepath.Join(workspace, ".fullsend"), "ghs_job", tt.getenv, killSwitchReadOptions{hasLocalConfig: true})
			require.NoError(t, err)
			assert.False(t, active)
			assert.Empty(t, *tokens, "no remote read")
		})
	}
}

func TestCheckDefaultBranchKillSwitch_Offline(t *testing.T) {
	workspace := newWorkspace(t)
	check, tokens := recordingKillSwitchCheck(newDefaultBranchFake(nil))
	active, err := check(context.Background(), repos.ForgeGitHub, workspace, "ghs_job", killSwitchActionsEnv(workspace), killSwitchReadOptions{offline: true})
	require.ErrorIs(t, err, errDefaultBranchKillSwitchUnreadable)
	assert.ErrorContains(t, err, "--offline")
	assert.False(t, active)
	assert.Empty(t, *tokens)
}

// TestCheckDefaultBranchKillSwitch_UnresolvableTarget checks that a run in
// GitHub Actions whose --fullsend-dir cannot be mapped to a path in
// GITHUB_REPOSITORY fails closed, with no remote read.
func TestCheckDefaultBranchKillSwitch_UnresolvableTarget(t *testing.T) {
	workspace := newWorkspace(t)
	withEnv := func(key, value string) func(string) string {
		return func(k string) string {
			if k == key {
				return value
			}
			return killSwitchActionsEnv(workspace)(k)
		}
	}
	noGit := t.TempDir()
	foreign := t.TempDir()
	newCheckoutDir(t, foreign, "https://github.com/acme/other.git")
	nestedForeign := filepath.Join(workspace, "vendor")
	newCheckoutDir(t, nestedForeign, "git@github.com:acme/other.git")
	gitFile := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(gitFile, ".git"), []byte("gitdir: /elsewhere\n"), 0o644))
	noOrigin := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(noOrigin, ".git"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(noOrigin, ".git", "config"), []byte("[core]\n\tbare = false\n"), 0o644))
	badOrigin := t.TempDir()
	newCheckoutDir(t, badOrigin, "not-a-url")
	noConfig := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(noConfig, ".git"), 0o755))
	outside := newWorkspace(t)
	outsideAlias := filepath.Join(workspace, "outside-config")
	require.NoError(t, os.Symlink(outside, outsideAlias))
	inboundAlias := filepath.Join(outside, "inside-config")
	require.NoError(t, os.Symlink(workspace, inboundAlias))
	nested := filepath.Join(workspace, "nested")
	newCheckoutDir(t, nested, "https://github.com/acme/repo")
	require.NoError(t, os.Mkdir(filepath.Join(nested, "cfg"), 0o755))
	crossCheckoutAlias := filepath.Join(workspace, "cross-checkout")
	require.NoError(t, os.Symlink(filepath.Join(nested, "cfg"), crossCheckoutAlias))
	toNestedRoot := filepath.Join(workspace, ".fullsend")
	require.NoError(t, os.Symlink("nested", toNestedRoot))
	toParentDir := filepath.Join(nested, ".fullsend")
	require.NoError(t, os.Mkdir(filepath.Join(workspace, "cfg"), 0o755))
	require.NoError(t, os.Symlink("../cfg", toParentDir))
	danglingAlias := filepath.Join(workspace, "missing-config")
	require.NoError(t, os.Symlink("missing-target", danglingAlias))

	for _, tt := range []struct {
		name    string
		dir     string
		getenv  func(string) string
		wantErr string
	}{
		{name: "dir outside the workspace", dir: t.TempDir(), getenv: killSwitchActionsEnv(workspace), wantErr: "outside GITHUB_WORKSPACE"},
		{name: "alias outside the workspace points inside", dir: inboundAlias, getenv: killSwitchActionsEnv(workspace), wantErr: "outside GITHUB_WORKSPACE"},
		{name: "symlink outside the workspace", dir: outsideAlias, getenv: killSwitchActionsEnv(workspace), wantErr: "outside GITHUB_WORKSPACE"},
		{name: "symlink into another checkout below its root", dir: crossCheckoutAlias, getenv: killSwitchActionsEnv(workspace), wantErr: "verified checkout root"},
		{name: "symlink to nested checkout root", dir: toNestedRoot, getenv: killSwitchActionsEnv(workspace), wantErr: "verified checkout root"},
		{name: "symlink back to parent checkout", dir: toParentDir, getenv: killSwitchActionsEnv(workspace), wantErr: "verified checkout root"},
		{name: "dangling config symlink", dir: filepath.Join(danglingAlias, "child"), getenv: killSwitchActionsEnv(workspace), wantErr: "resolving --fullsend-dir"},
		{name: "no GITHUB_REPOSITORY", dir: filepath.Join(workspace, ".fullsend"), getenv: withEnv("GITHUB_REPOSITORY", ""), wantErr: "GITHUB_REPOSITORY"},
		{name: "malformed GITHUB_REPOSITORY", dir: filepath.Join(workspace, ".fullsend"), getenv: withEnv("GITHUB_REPOSITORY", "acme"), wantErr: "GITHUB_REPOSITORY"},
		{name: "no GITHUB_WORKSPACE", dir: filepath.Join(workspace, ".fullsend"), getenv: withEnv("GITHUB_WORKSPACE", ""), wantErr: "GITHUB_WORKSPACE is not set"},
		{name: "no git checkout", dir: filepath.Join(noGit, ".fullsend"), getenv: killSwitchActionsEnv(noGit), wantErr: "not in a git checkout"},
		{name: "checkout of another repository", dir: filepath.Join(foreign, ".fullsend"), getenv: killSwitchActionsEnv(foreign), wantErr: "does not match GITHUB_REPOSITORY acme/repo"},
		{name: "nested checkout of another repository", dir: filepath.Join(nestedForeign, ".fullsend"), getenv: killSwitchActionsEnv(workspace), wantErr: "does not match GITHUB_REPOSITORY acme/repo"},
		{name: ".git is not a directory", dir: filepath.Join(gitFile, ".fullsend"), getenv: killSwitchActionsEnv(gitFile), wantErr: "not a directory"},
		{name: "no origin remote", dir: filepath.Join(noOrigin, ".fullsend"), getenv: killSwitchActionsEnv(noOrigin), wantErr: "no origin remote"},
		{name: "unparseable origin URL", dir: filepath.Join(badOrigin, ".fullsend"), getenv: killSwitchActionsEnv(badOrigin), wantErr: "origin URL"},
		{name: "no git config", dir: filepath.Join(noConfig, ".fullsend"), getenv: killSwitchActionsEnv(noConfig), wantErr: "git config"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			check, tokens := recordingKillSwitchCheck(newDefaultBranchFake(map[string]string{
				".fullsend/config.yaml": "kill_switch: true\n",
				"config.yaml":           "kill_switch: false\n",
				"cfg/config.yaml":       "kill_switch: false\n",
			}))
			active, err := check(context.Background(), repos.ForgeGitHub, tt.dir, "ghs_job", tt.getenv, killSwitchReadOptions{hasLocalConfig: true})
			require.ErrorIs(t, err, errDefaultBranchKillSwitchUnreadable)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.False(t, active)
			assert.Empty(t, *tokens, "no remote read")
		})
	}
}

// TestCheckDefaultBranchKillSwitch_NestedCheckout checks that the config
// path is relative to the checkout's root, not to GITHUB_WORKSPACE, for a
// checkout with actions/checkout path: checkout.
func TestCheckDefaultBranchKillSwitch_NestedCheckout(t *testing.T) {
	check := fakeKillSwitchCheck(newDefaultBranchFake(map[string]string{".fullsend/config.yaml": "kill_switch: true\n"}))
	workspace := t.TempDir()
	newCheckoutDir(t, filepath.Join(workspace, "checkout"), "https://github.com/Acme/Repo.git")
	active, err := check(context.Background(), repos.ForgeGitHub, filepath.Join(workspace, "checkout", ".fullsend"), "ghs_job", killSwitchActionsEnv(workspace), killSwitchReadOptions{hasLocalConfig: true})
	require.NoError(t, err)
	assert.True(t, active, "reads .fullsend/config.yaml, not checkout/.fullsend/config.yaml")
}

func TestCheckDefaultBranchKillSwitch_SymlinkedConfigDir(t *testing.T) {
	client := &recordingContentsClient{FakeClient: newDefaultBranchFake(map[string]string{
		".fullsend/config.yaml": "kill_switch: true\n",
	})}
	check := fakeKillSwitchCheck(client)
	workspace := newWorkspace(t)
	require.NoError(t, os.Mkdir(filepath.Join(workspace, ".fullsend"), 0o755))
	alias := filepath.Join(workspace, "config-link")
	require.NoError(t, os.Symlink(".fullsend", alias))

	active, err := check(context.Background(), repos.ForgeGitHub, alias, "ghs_job", killSwitchActionsEnv(workspace), killSwitchReadOptions{hasLocalConfig: true})
	require.NoError(t, err)
	assert.True(t, active)
	assert.Contains(t, client.paths, "config-link/config.yaml")
	assert.Contains(t, client.paths, ".fullsend/config.yaml")
}

// The checkout can predate a change from a symlink to a real directory.
// An off switch at either path must not hide an active switch at the other.
func TestCheckDefaultBranchKillSwitch_ConfigLayoutDrift(t *testing.T) {
	for _, tt := range []struct {
		name   string
		target string
		files  map[string]string
	}{
		{name: "symlink replaced by directory", target: "cfg", files: map[string]string{
			".fullsend/config.yaml": "kill_switch: true\n",
		}},
		{name: "resolved path off", target: "cfg", files: map[string]string{
			".fullsend/config.yaml": "kill_switch: true\n",
			"cfg/config.yaml":       "kill_switch: false\n",
		}},
		{name: "requested path off", target: "cfg", files: map[string]string{
			".fullsend/config.yaml": "kill_switch: false\n",
			"cfg/config.base.yaml":  "kill_switch: true\n",
		}},
		{name: "link to checkout root", target: ".", files: map[string]string{
			".fullsend/config.yaml": "kill_switch: true\n",
			"config.yaml":           "kill_switch: false\n",
		}},
		{name: "link to git metadata", target: ".git", files: map[string]string{
			".fullsend/config.yaml": "kill_switch: true\n",
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			workspace := newWorkspace(t)
			if tt.target == "cfg" {
				require.NoError(t, os.Mkdir(filepath.Join(workspace, tt.target), 0o755))
			}
			dir := filepath.Join(workspace, ".fullsend")
			require.NoError(t, os.Symlink(tt.target, dir))
			check := fakeKillSwitchCheck(newDefaultBranchFake(tt.files))
			active, err := check(context.Background(), repos.ForgeGitHub, dir, "ghs_job", killSwitchActionsEnv(workspace), killSwitchReadOptions{hasLocalConfig: true})
			require.NoError(t, err)
			assert.True(t, active)
		})
	}
}

// symlinkContentsClient reports the symlinks of the default branch, which
// the contents API does not read through, and fails the paths in failPaths.
type symlinkContentsClient struct {
	*forge.FakeClient
	links     map[string]string
	failPaths map[string]error
}

func (c *symlinkContentsClient) GetSymlinkTargetAtRef(_ context.Context, _, _, path, ref string) (string, bool, error) {
	if ref != killSwitchCommit {
		return "", false, fmt.Errorf("symlink lookup at unpinned ref %q", ref)
	}
	if err := c.failPaths[path]; err != nil {
		return "", false, err
	}
	if target, ok := c.links[path]; ok {
		return target, true, nil
	}
	for file := range c.FileContentsRef {
		if strings.HasPrefix(file, "acme/repo/"+path+"/") {
			return "", false, nil
		}
	}
	return "", false, fmt.Errorf("%w: %s", forge.ErrNotFound, path)
}

// The checkout's symlink target can be stale: the default branch retargets
// .fullsend to a config with the switch on and still holds the old target's
// config with the switch off. The old target must not stand in for it.
func TestCheckDefaultBranchKillSwitch_RetargetedConfigSymlink(t *testing.T) {
	files := map[string]string{
		"dir/README.md":       "exists before parent traversal",
		"cfg-old/config.yaml": "kill_switch: false\n",
		"cfg-new/config.yaml": "kill_switch: true\n",
	}
	for _, tt := range []struct {
		name       string
		links      map[string]string
		failPaths  map[string]error
		newFiles   map[string]string
		wantActive bool
		wantErr    string
	}{
		{name: "retargeted to a config that is on", links: map[string]string{".fullsend": "cfg-new"}, wantActive: true},
		{name: "retargeted to a config that is off", links: map[string]string{".fullsend": "cfg-new"}, newFiles: map[string]string{"cfg-new/config.yaml": "kill_switch: false\n"}},
		{name: "retargeted through a parent link", links: map[string]string{".fullsend": "dir/../cfg-new"}, wantActive: true},
		{name: "link target is unverifiable", links: map[string]string{".fullsend": "/abs/cfg"}, wantErr: "cannot be resolved"},
		{name: "link leaves the repository", links: map[string]string{".fullsend": "../cfg-new"}, wantErr: "leaves the repository"},
		{name: "missing target before parent traversal", links: map[string]string{".fullsend": "gone/../cfg-new"}, wantErr: "gone"},
		{name: "missing target in nested link", links: map[string]string{".fullsend": "dir", "dir": "gone"}, wantErr: "gone"},
		{name: "link loop", links: map[string]string{".fullsend": ".fullsend"}, wantErr: "cannot be resolved"},
		{name: "symlink lookup fails", failPaths: map[string]error{".fullsend": errors.New("boom")}, wantErr: "boom"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			merged := map[string]string{}
			for k, v := range files {
				merged[k] = v
			}
			for k, v := range tt.newFiles {
				merged[k] = v
			}
			client := &symlinkContentsClient{FakeClient: newDefaultBranchFake(merged), links: tt.links, failPaths: tt.failPaths}
			check := fakeKillSwitchCheck(client)
			workspace := newWorkspace(t)
			require.NoError(t, os.Mkdir(filepath.Join(workspace, "cfg-old"), 0o755))
			dir := filepath.Join(workspace, ".fullsend")
			require.NoError(t, os.Symlink("cfg-old", dir))

			active, err := check(context.Background(), repos.ForgeGitHub, dir, "ghs_job", killSwitchActionsEnv(workspace), killSwitchReadOptions{hasLocalConfig: true})
			if tt.wantErr != "" {
				require.ErrorIs(t, err, errDefaultBranchKillSwitchUnreadable)
				assert.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantActive, active)
		})
	}
}

// Resolve the requested directory before considering a fallback. An
// unresolved alias looks empty to the contents API and can otherwise
// select a nested config that loadRunConfig would ignore.
func TestCheckDefaultBranchKillSwitch_RemoteAliasPrecedence(t *testing.T) {
	for _, file := range []string{"config.yaml", "config.base.yaml"} {
		t.Run(file, func(t *testing.T) {
			client := &symlinkContentsClient{
				FakeClient: newDefaultBranchFake(map[string]string{
					"cfg-new/" + file:           "kill_switch: false\n",
					"cfg-new/.fullsend/" + file: "kill_switch: true\n",
				}),
				links: map[string]string{".fullsend": "cfg-new"},
			}
			check := fakeKillSwitchCheck(client)
			workspace := newWorkspace(t)
			dir := filepath.Join(workspace, ".fullsend")
			active, err := check(context.Background(), repos.ForgeGitHub, dir, "ghs_job", killSwitchActionsEnv(workspace), killSwitchReadOptions{hasLocalConfig: true})
			require.NoError(t, err)
			assert.False(t, active)
		})
	}
}

// With --fullsend-dir at the checkout root, the sibling .fullsend directory
// can be a symlink on the default branch. The contents API does not read
// through it, so a config behind it must still be found, even when the root
// holds an inactive base.
func TestCheckDefaultBranchKillSwitch_SymlinkedSiblingConfigDir(t *testing.T) {
	const on = "kill_switch: true\n"
	const off = "kill_switch: false\n"
	for _, tt := range []struct {
		name       string
		files      map[string]string
		wantActive bool
		wantErr    bool
	}{
		{name: "active overlay behind the sibling link", files: map[string]string{"config.base.yaml": off, "cfg/config.yaml": on}, wantActive: true},
		{name: "inactive overlay behind the sibling link", files: map[string]string{"config.base.yaml": off, "cfg/config.yaml": off}},
		{name: "inactive overlay without root config", files: map[string]string{"cfg/config.yaml": off}},
		{name: "fallback base alone", files: map[string]string{"cfg/config.base.yaml": on}, wantActive: true},
		{name: "fallback overlay inherits its own base", files: map[string]string{"config.base.yaml": off, "cfg/config.yaml": "agents: []\n", "cfg/config.base.yaml": on}, wantActive: true},
		{name: "root base wins without overlays", files: map[string]string{"config.base.yaml": off, "cfg/config.base.yaml": "kill_switch: [\n"}},
		{name: "unselected broken link", files: map[string]string{"config.yaml": off}},
		{name: "broken link with inactive root base", files: map[string]string{"config.base.yaml": off}, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := &symlinkContentsClient{
				FakeClient: newDefaultBranchFake(tt.files),
				links:      map[string]string{".fullsend": "cfg"},
			}
			check := fakeKillSwitchCheck(client)
			workspace := newWorkspace(t)
			if base, ok := tt.files["config.base.yaml"]; ok {
				require.NoError(t, os.WriteFile(filepath.Join(workspace, "config.base.yaml"), []byte(base), 0o644))
			}

			active, err := check(context.Background(), repos.ForgeGitHub, workspace, "ghs_job", killSwitchActionsEnv(workspace), killSwitchReadOptions{hasLocalConfig: true})
			if tt.wantErr {
				require.ErrorIs(t, err, errDefaultBranchKillSwitchUnreadable)
				assert.ErrorContains(t, err, "cfg")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantActive, active)
		})
	}
}

func TestCheckDefaultBranchKillSwitch_SymlinkedWorkspaceWithMissingConfigDir(t *testing.T) {
	check := fakeKillSwitchCheck(newDefaultBranchFake(map[string]string{".fullsend/config.yaml": "kill_switch: true\n"}))
	parent := t.TempDir()
	workspace := filepath.Join(parent, "workspace")
	checkout := filepath.Join(workspace, "checkout")
	newCheckoutDir(t, checkout, "https://github.com/acme/repo")
	workspaceAlias := filepath.Join(parent, "workspace-link")
	require.NoError(t, os.Symlink("workspace", workspaceAlias))
	require.NoError(t, os.Symlink("checkout", filepath.Join(workspace, "checkout-link")))

	realWorkspace, err := filepath.EvalSymlinks(workspace)
	require.NoError(t, err)
	for _, prefix := range []string{workspaceAlias, realWorkspace} {
		dir := filepath.Join(prefix, "checkout-link", ".fullsend")
		active, err := check(context.Background(), repos.ForgeGitHub, dir, "ghs_job", killSwitchActionsEnv(workspaceAlias), killSwitchReadOptions{})
		require.NoError(t, err)
		assert.True(t, active, "the config directory may exist on the default branch only")
	}
}

func TestCheckDefaultBranchKillSwitch_SymlinksInsideNestedCheckout(t *testing.T) {
	workspace := t.TempDir()
	checkout := filepath.Join(workspace, "checkout")
	newCheckoutDir(t, checkout, "https://github.com/acme/repo")
	require.NoError(t, os.Symlink("checkout", filepath.Join(workspace, "checkout-link")))
	require.NoError(t, os.Mkdir(filepath.Join(checkout, "cfg"), 0o755))
	require.NoError(t, os.Symlink("cfg", filepath.Join(checkout, ".fullsend")))
	client := &recordingContentsClient{FakeClient: newDefaultBranchFake(map[string]string{
		".fullsend/config.yaml": "kill_switch: false\n",
		"cfg/config.yaml":       "kill_switch: false\n",
	})}
	check := fakeKillSwitchCheck(client)
	dir := filepath.Join(workspace, "checkout-link", ".fullsend")
	active, err := check(context.Background(), repos.ForgeGitHub, dir, "ghs_job", killSwitchActionsEnv(workspace), killSwitchReadOptions{hasLocalConfig: true})
	require.NoError(t, err)
	assert.False(t, active)
	assert.Contains(t, client.paths, ".fullsend/config.yaml")
	assert.Contains(t, client.paths, "cfg/config.yaml")
}

// TestCheckDefaultBranchKillSwitch_LargeConfig checks that a config the
// contents API JSON cannot carry (over 1 MiB) is read through the raw media
// type, not as an empty config with the switch off.
func TestCheckDefaultBranchKillSwitch_LargeConfig(t *testing.T) {
	client := &rawContentsClient{
		FakeClient: newDefaultBranchFake(nil),
		raw:        map[string][]byte{"acme/repo/.fullsend/config.yaml": []byte("kill_switch: true\n")},
	}
	check := fakeKillSwitchCheck(client)
	workspace := newWorkspace(t)
	active, err := check(context.Background(), repos.ForgeGitHub, filepath.Join(workspace, ".fullsend"), "ghs_job", killSwitchActionsEnv(workspace), killSwitchReadOptions{hasLocalConfig: true})
	require.NoError(t, err)
	assert.True(t, active)
}

func TestParseRemoteOwnerRepo(t *testing.T) {
	for remote, want := range map[string]string{
		"https://github.com/acme/repo":               "github.com acme/repo",
		"https://github.com/acme/repo.git":           "github.com acme/repo",
		"https://ghes.example.com/acme/repo.git/":    "ghes.example.com acme/repo",
		"https://x-access-token:t@github.com/acme/r": "github.com acme/r",
		"git@github.com:acme/repo.git":               "github.com acme/repo",
		"ssh://git@github.com:22/acme/repo.git":      "github.com acme/repo",
		"not-a-url":                                  "",
		"https://github.com/acme":                    "",
		"https://github.com/group/sub/repo":          "",
	} {
		host, owner, repo, err := parseRemoteOwnerRepo(remote)
		if want == "" {
			require.Error(t, err, remote)
			continue
		}
		require.NoError(t, err, remote)
		assert.Equal(t, want, host+" "+owner+"/"+repo, remote)
	}
}

// TestParseRemoteOwnerRepo_ErrorOmitsURL checks that a credential embedded in
// an origin URL that cannot be parsed does not reach the error, and so not the
// job log.
func TestParseRemoteOwnerRepo_ErrorOmitsURL(t *testing.T) {
	const secret = "fake-credential-do-not-log"
	for _, remote := range []string{
		"https://user:" + secret + "@github.com/acme",
		"https://user:" + secret + "@github.com/group/sub/repo",
		"user:" + secret + "@nowhere",
	} {
		_, _, _, err := parseRemoteOwnerRepo(remote)
		require.Error(t, err, remote)
		assert.NotContains(t, err.Error(), secret, remote)
	}

	// The same through the check, which reports the error to the job log.
	workspace := t.TempDir()
	newCheckoutDir(t, workspace, "https://user:"+secret+"@github.com/acme")
	check, tokens := recordingKillSwitchCheck(newDefaultBranchFake(nil))
	_, err := check(context.Background(), repos.ForgeGitHub, filepath.Join(workspace, ".fullsend"), "ghs_job", killSwitchActionsEnv(workspace), killSwitchReadOptions{hasLocalConfig: true})
	require.ErrorIs(t, err, errDefaultBranchKillSwitchUnreadable)
	assert.NotContains(t, err.Error(), secret)
	assert.Empty(t, *tokens, "no remote read")
}

// TestCheckDefaultBranchKillSwitch_ServerInstance checks that the checkout's
// origin must be on the GitHub instance GITHUB_SERVER_URL names, not just
// have the owner/repo of GITHUB_REPOSITORY.
func TestCheckDefaultBranchKillSwitch_ServerInstance(t *testing.T) {
	for _, tt := range []struct {
		name      string
		origin    string
		serverURL string
		apiURL    string
		wantErr   bool
	}{
		{name: "github.com, server URL set", origin: "https://github.com/acme/repo", serverURL: "https://github.com"},
		{name: "github.com, server URL unset", origin: "https://github.com/acme/repo"},
		{name: "enterprise host matches", origin: "https://ghe.example.com/acme/repo.git", serverURL: "https://ghe.example.com", apiURL: "https://ghe.example.com/api/v3"},
		{name: "enterprise host, ssh origin", origin: "git@GHE.example.com:acme/repo.git", serverURL: "https://ghe.example.com", apiURL: "https://ghe.example.com/api/v3"},
		{name: "GHE.com host matches", origin: "https://octo.ghe.com/acme/repo", serverURL: "https://octo.ghe.com", apiURL: "https://api.octo.ghe.com"},
		{name: "same owner/repo on another instance", origin: "https://ghe.example.com/acme/repo", serverURL: "https://github.com", wantErr: true},
		{name: "enterprise server, github.com origin", origin: "https://github.com/acme/repo", serverURL: "https://ghe.example.com", apiURL: "https://ghe.example.com/api/v3", wantErr: true},
		{name: "invalid server URL", origin: "https://github.com/acme/repo", serverURL: "://bad", wantErr: true},
		{name: "enterprise host, GITHUB_API_URL missing", origin: "https://ghe.example.com/acme/repo", serverURL: "https://ghe.example.com", wantErr: true},
		{name: "enterprise host, GITHUB_API_URL of another instance", origin: "https://ghe.example.com/acme/repo", serverURL: "https://ghe.example.com", apiURL: "https://other.example.com/api/v3", wantErr: true},
		{name: "enterprise host, GITHUB_API_URL is api.github.com", origin: "https://ghe.example.com/acme/repo", serverURL: "https://ghe.example.com", apiURL: "https://api.github.com", wantErr: true},
		{name: "server URL the client configuration rejects (http)", origin: "https://ghe.example.com/acme/repo", serverURL: "http://ghe.example.com", apiURL: "http://ghe.example.com/api/v3", wantErr: true},
		{name: "server URL the client configuration rejects (path)", origin: "https://ghe.example.com/acme/repo", serverURL: "https://ghe.example.com/prefix", apiURL: "https://ghe.example.com/api/v3", wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			check, tokens := recordingKillSwitchCheck(newDefaultBranchFake(map[string]string{".fullsend/config.yaml": "kill_switch: true\n"}))
			workspace := t.TempDir()
			newCheckoutDir(t, workspace, tt.origin)
			base := killSwitchActionsEnv(workspace)
			getenv := func(k string) string {
				switch k {
				case "GITHUB_SERVER_URL":
					return tt.serverURL
				case "GITHUB_API_URL":
					return tt.apiURL
				}
				return base(k)
			}
			active, err := check(context.Background(), repos.ForgeGitHub, filepath.Join(workspace, ".fullsend"), "ghs_job", getenv, killSwitchReadOptions{hasLocalConfig: true})
			if tt.wantErr {
				require.ErrorIs(t, err, errDefaultBranchKillSwitchUnreadable)
				assert.False(t, active)
				assert.Empty(t, *tokens, "no remote read")
				return
			}
			require.NoError(t, err)
			assert.True(t, active, "the config on the matching instance is read")
		})
	}
}

func TestCheckDefaultBranchKillSwitch_ReadFailures(t *testing.T) {
	serverErr := errors.New("http GET /repos/acme/repo/contents/.fullsend/config.yaml: 502 Bad Gateway")
	for _, tt := range []struct {
		name         string
		client       func() forge.Client
		token        string
		wantAttempts int
	}{
		{name: "contents API fails on every attempt", token: "ghs_job", wantAttempts: 3, client: func() forge.Client {
			return &flakyContentsClient{FakeClient: newDefaultBranchFake(nil), failures: 100, failErr: serverErr}
		}},
		{name: "repository not visible to the token", token: "ghs_job", wantAttempts: 3, client: func() forge.Client {
			return forge.NewFakeClient()
		}},
		{name: "repository visible but contents unreadable", token: "ghs_job", wantAttempts: 3, client: func() forge.Client {
			fc := newDefaultBranchFake(map[string]string{".fullsend/config.yaml": "kill_switch: true\n"})
			fc.DirContents = map[string][]forge.DirectoryEntry{} // contents reads answer 404
			fc.FileContentsRef = map[string][]byte{}
			return fc
		}},
		{name: "repository lookup fails", token: "ghs_job", wantAttempts: 3, client: func() forge.Client {
			fc := newDefaultBranchFake(nil)
			fc.Errors = map[string]error{"GetRepo": serverErr}
			return fc
		}},
		{name: "default branch lookup fails", token: "ghs_job", wantAttempts: 3, client: func() forge.Client {
			fc := newDefaultBranchFake(nil)
			fc.Errors = map[string]error{"GetBranchRef": serverErr}
			return fc
		}},
		{name: "default branch has no commit", token: "ghs_job", wantAttempts: 3, client: func() forge.Client {
			fc := newDefaultBranchFake(nil)
			fc.BranchRefs["acme/repo/main"] = ""
			return fc
		}},
		{name: "unparseable default-branch config", token: "ghs_job", wantAttempts: 1, client: func() forge.Client {
			return newDefaultBranchFake(map[string]string{".fullsend/config.yaml": "kill_switch: [\n"})
		}},
		{name: "no token", client: func() forge.Client { return newDefaultBranchFake(nil) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := &killSwitchProbe{Client: tt.client()}
			check := fakeKillSwitchCheck(client)
			workspace := newWorkspace(t)
			active, err := check(context.Background(), repos.ForgeGitHub, filepath.Join(workspace, ".fullsend"), tt.token, killSwitchActionsEnv(workspace), killSwitchReadOptions{hasLocalConfig: true})
			require.ErrorIs(t, err, errDefaultBranchKillSwitchUnreadable)
			assert.False(t, active)
			assert.NotContains(t, err.Error(), "kill switch active", "a read failure is not reported as an active switch")
			assert.Equal(t, tt.wantAttempts, client.attempts)
		})
	}
}

// recordingContentsClient records the paths GetFileContentAtRef is asked for
// and fails those in failPaths with failErr.
type recordingContentsClient struct {
	*forge.FakeClient
	failPaths map[string]bool
	failErr   error
	paths     []string
}

func (c *recordingContentsClient) GetFileContentAtRef(ctx context.Context, owner, repo, path, ref string) ([]byte, error) {
	c.paths = append(c.paths, path)
	if c.failPaths[path] {
		return nil, c.failErr
	}
	return c.FakeClient.GetFileContentAtRef(ctx, owner, repo, path, ref)
}

// With no overlay in either directory, the requested directory's base is the
// selected config, so the sibling base is neither fetched nor parsed.
func TestCheckDefaultBranchKillSwitch_RequestedBaseSkipsSiblingBase(t *testing.T) {
	client := &recordingContentsClient{FakeClient: newDefaultBranchFake(map[string]string{
		".fullsend/config.base.yaml":           "kill_switch: false\n",
		".fullsend/.fullsend/config.base.yaml": "kill_switch: [\n",
	})}
	check := fakeKillSwitchCheck(client)
	workspace := newWorkspace(t)
	active, err := check(context.Background(), repos.ForgeGitHub, filepath.Join(workspace, ".fullsend"), "ghs_job", killSwitchActionsEnv(workspace), killSwitchReadOptions{hasLocalConfig: true})
	require.NoError(t, err)
	assert.False(t, active)
	assert.NotContains(t, client.paths, ".fullsend/.fullsend/config.base.yaml", "the unselected sibling base is never requested")
	assert.Contains(t, client.paths, ".fullsend/.fullsend/config.yaml", "the sibling overlay is probed")
}

// A sibling overlay is read together with the sibling base.
func TestCheckDefaultBranchKillSwitch_SiblingOverlayReadsSiblingBase(t *testing.T) {
	client := &recordingContentsClient{FakeClient: newDefaultBranchFake(map[string]string{
		".fullsend/config.base.yaml":           "kill_switch: false\n",
		".fullsend/.fullsend/config.yaml":      "agents: []\n",
		".fullsend/.fullsend/config.base.yaml": "kill_switch: true\n",
	})}
	check := fakeKillSwitchCheck(client)
	workspace := newWorkspace(t)
	active, err := check(context.Background(), repos.ForgeGitHub, filepath.Join(workspace, ".fullsend"), "ghs_job", killSwitchActionsEnv(workspace), killSwitchReadOptions{hasLocalConfig: true})
	require.NoError(t, err)
	assert.True(t, active)
	assert.Contains(t, client.paths, ".fullsend/.fullsend/config.base.yaml")
}

// An error probing for the sibling overlay fails closed rather than reading
// as an absent overlay.
func TestCheckDefaultBranchKillSwitch_SiblingOverlayProbeError(t *testing.T) {
	client := &recordingContentsClient{
		FakeClient: newDefaultBranchFake(map[string]string{".fullsend/config.base.yaml": "kill_switch: false\n"}),
		failPaths:  map[string]bool{".fullsend/.fullsend/config.yaml": true},
		failErr:    errors.New("http GET: 502 Bad Gateway"),
	}
	check := fakeKillSwitchCheck(client)
	workspace := newWorkspace(t)
	active, err := check(context.Background(), repos.ForgeGitHub, filepath.Join(workspace, ".fullsend"), "ghs_job", killSwitchActionsEnv(workspace), killSwitchReadOptions{hasLocalConfig: true})
	require.ErrorIs(t, err, errDefaultBranchKillSwitchUnreadable)
	assert.False(t, active)
}

func TestCheckDefaultBranchKillSwitch_TransientFailureThenSuccess(t *testing.T) {
	client := &flakyContentsClient{
		FakeClient: newDefaultBranchFake(map[string]string{".fullsend/config.yaml": "kill_switch: false\n"}),
		failures:   1,
		failErr:    errors.New("connection refused"),
	}
	probe := &killSwitchProbe{Client: client}
	check := fakeKillSwitchCheck(probe)
	workspace := newWorkspace(t)
	active, err := check(context.Background(), repos.ForgeGitHub, filepath.Join(workspace, ".fullsend"), "ghs_job", killSwitchActionsEnv(workspace), killSwitchReadOptions{hasLocalConfig: true})
	require.NoError(t, err)
	assert.False(t, active)
	assert.Equal(t, 2, probe.attempts)
}

// setupDefaultBranchRun lays out a GitHub Actions workspace whose
// .fullsend/ has the local kill switch off, and returns the --fullsend-dir.
func setupDefaultBranchRun(t *testing.T) string {
	t.Helper()
	useFakeOpenshell(t)
	fixture := writeKillSwitchFixture(t, "kill_switch: false\n", "")
	workspace := newWorkspace(t)
	dir := filepath.Join(workspace, ".fullsend")
	require.NoError(t, os.Rename(fixture, dir))
	t.Setenv("GITHUB_ACTIONS", "true")
	t.Setenv("GITHUB_REPOSITORY", "acme/repo")
	t.Setenv("GITHUB_WORKSPACE", workspace)
	t.Setenv("GH_TOKEN", "ghs_job_token")
	return dir
}

// TestRunAgent_DefaultBranchKillSwitchStopsRun checks that a switch turned
// on on the default branch after dispatch stops a run whose own config has
// it off, before Vault or harness resolution, with the kill switch comment.
func TestRunAgent_DefaultBranchKillSwitchStopsRun(t *testing.T) {
	statusFC, _ := stubConfigErrStatus(t, nil)
	dir := setupDefaultBranchRun(t)
	withVaultEnv(t, map[string]string{})
	check := fakeKillSwitchCheck(newDefaultBranchFake(map[string]string{".fullsend/config.yaml": "kill_switch: true\n"}))

	var buf bytes.Buffer
	err := runDefaultBranchAgent(t, dir, resolveFlags{checkKillSwitch: check}, configErrStatusOpts, &buf)
	require.Error(t, err)
	assert.Equal(t, "kill switch active; set kill_switch: false in config.yaml to resume", err.Error())
	assert.Contains(t, buf.String(), "Kill switch is active")
	assert.NotContains(t, buf.String(), "Loading harness", "the run stops before harness resolution")
	comments := statusFC.IssueComments["org/my-repo/42"]
	require.Len(t, comments, 1, "output: %s", buf.String())
	assert.Contains(t, comments[0].Body, "kill switch active; set kill_switch: false in config.yaml to resume")
}

// TestRunAgent_DefaultBranchKillSwitchReadFailure checks that a run whose
// default-branch config cannot be read stops with a distinct error and
// comment, before harness resolution.
func TestRunAgent_DefaultBranchKillSwitchReadFailure(t *testing.T) {
	statusFC, _ := stubConfigErrStatus(t, nil)
	dir := setupDefaultBranchRun(t)
	fc := newDefaultBranchFake(nil)
	fc.Errors = map[string]error{"GetRepo": errors.New("503 Service Unavailable")}
	check := fakeKillSwitchCheck(fc)

	var buf bytes.Buffer
	err := runDefaultBranchAgent(t, dir, resolveFlags{checkKillSwitch: check}, configErrStatusOpts, &buf)
	require.ErrorIs(t, err, errDefaultBranchKillSwitchUnreadable)
	assert.NotContains(t, err.Error(), "kill switch active")
	assert.Contains(t, buf.String(), "Could not read the kill switch from the default branch")
	assert.NotContains(t, buf.String(), "Loading harness", "the run stops before harness resolution")
	comments := statusFC.IssueComments["org/my-repo/42"]
	require.Len(t, comments, 1, "output: %s", buf.String())
	assert.Contains(t, comments[0].Body, "could not read")
	assert.NotContains(t, comments[0].Body, "503", "the raw error stays in the job log")
}

func TestRunAgent_DefaultBranchKillSwitchConfigMoved(t *testing.T) {
	statusFC, _ := stubConfigErrStatus(t, nil)
	dir := setupDefaultBranchRun(t)
	require.NoError(t, os.Rename(dir, filepath.Join(filepath.Dir(dir), "cfg")))
	require.NoError(t, os.Symlink("cfg", dir))
	check := fakeKillSwitchCheck(newDefaultBranchFake(map[string]string{
		"moved/config.yaml": "kill_switch: true\n",
	}))

	var buf bytes.Buffer
	err := runDefaultBranchAgent(t, dir, resolveFlags{checkKillSwitch: check}, configErrStatusOpts, &buf)
	require.ErrorIs(t, err, errDefaultBranchKillSwitchUnreadable)
	assert.NotContains(t, buf.String(), "Loading harness")
	comments := statusFC.IssueComments["org/my-repo/42"]
	require.Len(t, comments, 1)
	assert.Contains(t, comments[0].Body, "could not read")
}

func TestRunAgent_DefaultBranchKillSwitchOffline(t *testing.T) {
	statusFC, _ := stubConfigErrStatus(t, nil)
	dir := setupDefaultBranchRun(t)
	check, tokens := recordingKillSwitchCheck(newDefaultBranchFake(nil))

	var buf bytes.Buffer
	err := runDefaultBranchAgent(t, dir, resolveFlags{offline: true, checkKillSwitch: check}, configErrStatusOpts, &buf)
	require.ErrorIs(t, err, errDefaultBranchKillSwitchUnreadable)
	assert.ErrorContains(t, err, "--offline")
	assert.Empty(t, *tokens, "offline mode must not build a default-branch client")
	assert.Contains(t, buf.String(), "Could not read the kill switch from the default branch")
	assert.NotContains(t, buf.String(), "Loading harness")
	comments := statusFC.IssueComments["org/my-repo/42"]
	require.Len(t, comments, 1)
	assert.Contains(t, comments[0].Body, errDefaultBranchKillSwitchUnreadable.Error())
}
