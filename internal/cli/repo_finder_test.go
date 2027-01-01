package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/jirapoll"
	"github.com/fullsend-ai/fullsend/internal/mintclient"
	"github.com/fullsend-ai/fullsend/internal/repofinder"
	"github.com/fullsend-ai/fullsend/internal/repos"
)

func TestRunRepoFinderEnv(t *testing.T) {
	e := runRepoFinderEnv(envOf(map[string]string{"GITHUB_REPOSITORY": "acme/platform", "FULLSEND_MINT_URL": "https://mint", "GITHUB_REPOSITORY_OWNER": "acme"}))
	assert.Equal(t, repoFinderEnv{forge: repos.ForgeGitHub, repo: "acme/platform", callerOrg: "acme", mintURL: "https://mint"}, e)
	target, err := e.target()
	require.NoError(t, err)
	assert.Equal(t, jirapoll.RunTarget{Forge: jirapoll.TargetForgeGitHub, Repo: "acme/platform"}, target)

	e = runRepoFinderEnv(envOf(map[string]string{"FULLSEND_FORGE": "gitlab", "REPO_FULL_NAME": "group/proj", "CI_PROJECT_PATH": "other/proj"}))
	target, err = e.target()
	require.NoError(t, err)
	assert.Equal(t, jirapoll.RunTarget{Forge: jirapoll.TargetForgeGitLab, Repo: "group/proj", GitLabURL: "https://gitlab.com"}, target)

	_, err = runRepoFinderEnv(envOf(map[string]string{"FULLSEND_FORGE": "gitlab", "CI_PROJECT_PATH": "g/p", "CI_SERVER_URL": "http://insecure"})).target()
	assert.ErrorContains(t, err, "must be an https URL")
	_, err = runRepoFinderEnv(envOf(nil)).target()
	assert.ErrorContains(t, err, "no repository")
	_, err = runRepoFinderEnv(envOf(map[string]string{"FULLSEND_FORGE": "forgejo", "REPO_FULL_NAME": "a/b"})).target()
	assert.ErrorContains(t, err, `do not support forge "forgejo"`)
}

func TestSplitRepoID(t *testing.T) {
	tests := []struct {
		id, instance, forge string
		owner, repo         string
		ok                  bool
	}{
		{"github.com/acme/app", "github.com", repos.ForgeGitHub, "acme", "app", true},
		{"github.com/acme/app/extra", "github.com", repos.ForgeGitHub, "", "", false},
		{"ghe.example.com/acme/app", "github.com", repos.ForgeGitHub, "", "", false},
		{"github.com/acme", "github.com", repos.ForgeGitHub, "", "", false},
		{"gitlab.example.com/gl/group/sub/proj", "gitlab.example.com/gl", repos.ForgeGitLab, "group/sub", "proj", true},
		{"gitlab.example.com/gl/proj", "gitlab.example.com/gl", repos.ForgeGitLab, "", "", false},
		{"github.com/acme/app", "", repos.ForgeGitHub, "", "", false},
	}
	for _, tt := range tests {
		owner, repo, ok := splitRepoID(tt.id, tt.instance, tt.forge)
		assert.Equal(t, []any{tt.owner, tt.repo, tt.ok}, []any{owner, repo, ok}, tt.id)
	}
}

// repoFinderFakes replaces the forge client and the mint for one test.
func repoFinderFakes(t *testing.T, fc forge.Client, fcErr error) *[]mintclient.MintRequest {
	t.Helper()
	oldClient, oldMint, oldAnon := repoFinderForgeClient, repoFinderMint, repoFinderAnonymousVisibility
	var minted []mintclient.MintRequest
	repoFinderForgeClient = func(string) (forge.Client, error) { return fc, fcErr }
	repoFinderAnonymousVisibility = func(context.Context, string) jirapoll.Visibility { return jirapoll.VisibilityUnknown }
	repoFinderMint = func(_ context.Context, req mintclient.MintRequest) (*mintclient.MintResult, error) {
		minted = append(minted, req)
		if req.Repos[0] == "denied" {
			return nil, errors.New("403 no grant")
		}
		if req.Repos[0] == "empty" {
			return nil, nil
		}
		return &mintclient.MintResult{Token: "minted"}, nil
	}
	t.Cleanup(func() {
		repoFinderForgeClient, repoFinderMint, repoFinderAnonymousVisibility = oldClient, oldMint, oldAnon
	})
	return &minted
}

func TestRepoFinderSources(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.Repos = []forge.Repository{
		{FullName: "acme/platform", Visibility: "private"},
		{FullName: "acme/open", Visibility: "public"},
		{FullName: "acme/inner", Visibility: "internal"},
	}
	minted := repoFinderFakes(t, fc, nil)
	env := repoFinderEnv{forge: repos.ForgeGitHub, repo: "acme/platform", callerOrg: "acme", mintURL: "https://mint"}
	target, _ := env.target()
	src, err := repoFinderSources(context.Background(), env, target, "")
	require.NoError(t, err)
	assert.Equal(t, "github.com/acme/platform", src.Self)
	assert.True(t, src.SelfPrivate)
	assert.Nil(t, src.SelfTree)
	ctx := context.Background()
	assert.Equal(t, jirapoll.VisibilityPublic, src.Visibility(ctx, "github.com/acme/open"))
	assert.Equal(t, jirapoll.VisibilityUnknown, src.Visibility(ctx, "github.com/acme/inner"), "internal is not public")
	assert.Equal(t, jirapoll.VisibilityUnknown, src.Visibility(ctx, "github.com/acme/missing"))
	assert.Equal(t, jirapoll.VisibilityUnknown, src.Visibility(ctx, "gitlab.com/acme/open"), "another instance")

	token, err := src.MintRead(ctx, "github.com/acme/secret")
	require.NoError(t, err)
	assert.Equal(t, "minted", token)
	_, err = src.MintRead(ctx, "github.com/partner/lib")
	require.NoError(t, err)
	assert.Equal(t, []mintclient.MintRequest{
		{MintURL: "https://mint", Role: "triage", Level: "read", Repos: []string{"secret"}},
		{MintURL: "https://mint", Role: "triage", Level: "read", Repos: []string{"lib"}, TargetOrg: "partner"},
	}, *minted)
	_, err = src.MintRead(ctx, "github.com/acme/denied")
	assert.ErrorContains(t, err, "403 no grant")
	_, err = src.MintRead(ctx, "github.com/acme/empty")
	assert.ErrorContains(t, err, "no token")
	_, err = src.MintRead(ctx, "gitlab.com/acme/x")
	assert.ErrorContains(t, err, "not a repository on the run's GitHub host")

	// No mint, or GitLab: no mint route; a failed forge client knows nothing.
	// No mint: no mint route.
	env.mintURL = ""
	src, err = repoFinderSources(ctx, env, target, t.TempDir())
	require.NoError(t, err)
	assert.Nil(t, src.MintRead)
	assert.NotNil(t, src.SelfTree)

	// Without a forge client every candidate would read as unknown: fail.
	repoFinderFakes(t, nil, errors.New("no token"))
	_, err = repoFinderSources(ctx, env, target, t.TempDir())
	assert.ErrorContains(t, err, "a github client to read repository visibility: no token")

	_, err = repoFinderSources(ctx, env, jirapoll.RunTarget{Forge: jirapoll.TargetForgeGitLab, Repo: "g/p"}, "")
	assert.Error(t, err, "a GitLab target without a URL has no identity")
}

func TestRepoFinderSources_GitLab(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.Repos = []forge.Repository{{FullName: "group/sub/proj", Visibility: "public"}}
	repoFinderFakes(t, fc, nil)
	env := runRepoFinderEnv(envOf(map[string]string{"FULLSEND_FORGE": "gitlab", "REPO_FULL_NAME": "group/own", "FULLSEND_GITLAB_URL": "https://gitlab.example.com/gl", "FULLSEND_MINT_URL": "https://mint"}))
	target, err := env.target()
	require.NoError(t, err)
	src, err := repoFinderSources(context.Background(), env, target, "")
	require.NoError(t, err)
	assert.Equal(t, "gitlab.example.com/gl/group/own", src.Self)
	assert.Nil(t, src.MintRead, "the mint reads GitHub only")
	assert.Equal(t, jirapoll.VisibilityPublic, src.Visibility(context.Background(), "gitlab.example.com/gl/group/sub/proj"))
}

func TestCheckoutTree(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	run("init", "-q")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "src"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "src", "main.go"), []byte("package main"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "untracked.txt"), []byte("x"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "big.bin"), bytes.Repeat([]byte("x"), repofinder.MaxFileBytes+1), 0o644))
	require.NoError(t, os.Symlink("/etc/passwd", filepath.Join(dir, "link")))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "gone.txt"), []byte("x"), 0o644))
	run("add", "src/main.go", "link", "gone.txt", "big.bin")
	require.NoError(t, os.Remove(filepath.Join(dir, "gone.txt")))
	files, err := checkoutTree(context.Background(), dir)
	require.NoError(t, err)
	assert.Equal(t, map[string][]byte{"src/main.go": []byte("package main")}, files)

	_, err = checkoutTree(context.Background(), filepath.Join(dir, "missing"))
	assert.ErrorContains(t, err, "listing the checkout")
}

// fakeRepoFinderJira records the apply step's Jira writes.
type fakeRepoFinderJira struct {
	added    []string
	removed  []string
	comments []string
}

func (f *fakeRepoFinderJira) RemoveIssueLabel(_ context.Context, _, label string) error {
	f.removed = append(f.removed, label)
	return nil
}

func (f *fakeRepoFinderJira) GetIssue(context.Context, string) (*jira.Issue, error) {
	return &jira.Issue{Key: "PROJ-7"}, nil
}

func (f *fakeRepoFinderJira) AddIssueLabel(_ context.Context, _, label string) error {
	f.added = append(f.added, label)
	return nil
}

func (f *fakeRepoFinderJira) CreateCommentWithProperties(_ context.Context, _, body string, _ []jira.CommentProperty) (*jira.Comment, error) {
	f.comments = append(f.comments, body)
	return &jira.Comment{}, nil
}

// repoFinderWorkspace writes a manifest and a result for the apply step.
func repoFinderWorkspace(t *testing.T, turn jirapoll.RunTurn, issue string, result string) (workspace, resultPath string) {
	t.Helper()
	workspace = t.TempDir()
	m := repofinder.Manifest{Issue: issue, Turn: turn, Candidates: []repofinder.Candidate{
		{ID: "github.com/acme/open", Readable: true, Public: true, Dir: "candidates/0"},
		{ID: "github.com/acme/secret", Readable: true, Dir: "candidates/1"},
	}}
	raw, err := json.Marshal(m)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(workspace, repofinder.ManifestFile), raw, 0o644))
	resultPath = filepath.Join(t.TempDir(), "repo-finder-result.json")
	require.NoError(t, os.WriteFile(resultPath, []byte(result), 0o644))
	return workspace, resultPath
}

func runRepoFinderCmd(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newRepoFinderCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	err := cmd.ExecuteContext(ctx)
	return out.String(), err
}

// repoFinderStep sets up a repo-finder step on PROJ-7 that acme/platform
// leads: the poller holds its request and the run of the live lead turn,
// and acme/platform, acme/open and acme/secret registered as candidates in
// time. acme/open is public.
func repoFinderStep(t *testing.T) *fakeLeaseClient {
	t.Helper()
	now := time.Now().Truncate(time.Second)
	client := newFakeLeaseClient(now, "fullsend.poll.acme.platform.holds", "github.com/acme/platform")
	request, leadAt := now.Add(-40*time.Minute), now.Add(-20*time.Minute)
	holds, err := json.Marshal(map[string]string{
		"repo-finder":     request.UTC().Format(time.RFC3339Nano),
		"repo-finder:run": leadAt.UTC().Format(time.RFC3339Nano),
	})
	require.NoError(t, err)
	client.properties[client.holdsKey] = holds
	self := jira.User{AccountID: "fullsend-bot", AccountType: "atlassian"}
	// Keep the lead: label and its addition; drop the triage request.
	client.issue.Fields.Labels = []string{client.leadLabel}
	client.changelog = client.changelog[1:]
	for i, repo := range []string{"acme/platform", "acme/open", "acme/secret"} {
		label := "candidate:github.com/" + repo
		client.issue.Fields.Labels = append(client.issue.Fields.Labels, label)
		client.changelog = append(client.changelog, jira.ChangelogEntry{
			ID: fmt.Sprint(i + 10), Created: request.Add(time.Duration(i) * time.Minute).Format(leaseJiraTime), Author: self,
			Items: []jira.ChangeItem{{Field: "labels", ToString: label}},
		})
	}
	sharedLeaseSetup(t, client, nil)
	repoFinderFakes(t, repoFinderStepForge(), nil)
	t.Setenv("FULLSEND_FORGE", "github")
	t.Setenv("REPO_FULL_NAME", "acme/platform")
	t.Setenv("FULLSEND_MINT_URL", "")
	return client
}

// repoFinderStepForge knows the visibility of repoFinderStep's
// repositories: only acme/open is public.
func repoFinderStepForge() *forge.FakeClient {
	fc := forge.NewFakeClient()
	fc.Repos = []forge.Repository{
		{FullName: "acme/platform", Visibility: "private"},
		{FullName: "acme/open", Visibility: "public"},
		{FullName: "acme/secret", Visibility: "private"},
	}
	return fc
}

func TestRepoFinderApplyCmd(t *testing.T) {
	fullsendDir := writeLayeredConfig(t, jiraConnectionsConfig, "")
	client := repoFinderStep(t)
	fake := &fakeRepoFinderJira{}
	old := repoFinderJiraWriter
	repoFinderJiraWriter = func(config.ResolvedConnection) (repofinder.JiraWriter, error) { return fake, nil }
	t.Cleanup(func() { repoFinderJiraWriter = old })

	workspace, result := repoFinderWorkspace(t, client.turn, "PROJ-7", `{"targets":["github.com/acme/secret","github.com/acme/nope"],"reason":"acme/secret holds it"}`)
	out, err := runRepoFinderCmd(t, "apply", "--fullsend-dir", fullsendDir, "--issue", "PROJ-7", "--workspace", workspace, "--result", result)
	require.NoError(t, err)
	assert.Equal(t, []string{"target:github.com/acme/secret"}, fake.added)
	assert.Equal(t, []string{"target:github.com/acme/secret"}, fake.removed, "the target is added afresh in this turn")
	assert.Contains(t, out, "::warning::repo-finder chose 1 target(s) that were not readable candidates")
	assert.Contains(t, out, "repo-finder: set 1 code target(s)")
	require.Len(t, fake.comments, 1)
	assert.NotContains(t, fake.comments[0], "secret")

	fake.added = nil
	workspace, result = repoFinderWorkspace(t, client.turn, "PROJ-7", `{"targets":[],"reason":"none fits"}`)
	out, err = runRepoFinderCmd(t, "apply", "--fullsend-dir", fullsendDir, "--issue", "PROJ-7", "--workspace", workspace, "--result", result)
	require.NoError(t, err)
	assert.Equal(t, []string{"fs:repo-finder:needs-human"}, fake.added)
	assert.Contains(t, out, "the step waits for a person")
}

// A manifest changed in the workspace after the snapshot cannot make a
// private candidate public or add a candidate the step does not list.
func TestRepoFinderApplyCmd_TamperedManifest(t *testing.T) {
	fullsendDir := writeLayeredConfig(t, jiraConnectionsConfig, "")
	client := repoFinderStep(t)
	fake := &fakeRepoFinderJira{}
	old := repoFinderJiraWriter
	repoFinderJiraWriter = func(config.ResolvedConnection) (repofinder.JiraWriter, error) { return fake, nil }
	t.Cleanup(func() { repoFinderJiraWriter = old })

	workspace := t.TempDir()
	raw, err := json.Marshal(repofinder.Manifest{Issue: "PROJ-7", Turn: client.turn, Candidates: []repofinder.Candidate{
		{ID: "github.com/acme/secret", Readable: true, Public: true},
		{ID: "github.com/acme/injected", Readable: true, Public: true},
	}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(workspace, repofinder.ManifestFile), raw, 0o644))
	result := filepath.Join(t.TempDir(), "r.json")
	require.NoError(t, os.WriteFile(result, []byte(`{"targets":["github.com/acme/secret","github.com/acme/injected"],"reason":"secret it is"}`), 0o644))
	out, err := runRepoFinderCmd(t, "apply", "--fullsend-dir", fullsendDir, "--issue", "PROJ-7", "--workspace", workspace, "--result", result)
	require.NoError(t, err)
	assert.Equal(t, []string{"target:github.com/acme/secret"}, fake.added)
	assert.Contains(t, out, "chose 1 target(s) that were not readable candidates")
	require.Len(t, fake.comments, 1)
	assert.NotContains(t, fake.comments[0], "secret")
}

func TestRepoFinderApplyCmd_Errors(t *testing.T) {
	fullsendDir := writeLayeredConfig(t, jiraConnectionsConfig, "")
	client := repoFinderStep(t)
	workspace, result := repoFinderWorkspace(t, client.turn, "PROJ-7", `{"targets":[],"reason":""}`)
	_, err := runRepoFinderCmd(t, "apply", "--fullsend-dir", fullsendDir, "--issue", "PROJ-8", "--workspace", workspace, "--result", result)
	assert.ErrorContains(t, err, "the workspace is for PROJ-7, not PROJ-8")
	_, err = runRepoFinderCmd(t, "apply", "--fullsend-dir", fullsendDir, "--issue", "PROJ-7", "--workspace", t.TempDir(), "--result", result)
	assert.ErrorContains(t, err, "reading candidates.json")
	_, err = runRepoFinderCmd(t, "apply", "--fullsend-dir", fullsendDir, "--issue", "PROJ-7", "--workspace", workspace, "--result", filepath.Join(t.TempDir(), "none.json"))
	assert.ErrorContains(t, err, "reading result")

	// Nothing is written unless the run still leads the snapshot's turn.
	noTurn, _ := repoFinderWorkspace(t, jirapoll.RunTurn{}, "PROJ-7", `{"targets":[],"reason":""}`)
	_, err = runRepoFinderCmd(t, "apply", "--fullsend-dir", fullsendDir, "--issue", "PROJ-7", "--workspace", noTurn, "--result", result)
	assert.ErrorContains(t, err, "the workspace names no lead turn")
	earlier := client.turn
	earlier.LeadAt = earlier.LeadAt.Add(-time.Minute)
	otherTurn, _ := repoFinderWorkspace(t, earlier, "PROJ-7", `{"targets":[],"reason":""}`)
	_, err = runRepoFinderCmd(t, "apply", "--fullsend-dir", fullsendDir, "--issue", "PROJ-7", "--workspace", otherTurn, "--result", result)
	assert.ErrorContains(t, err, "the Jira lead lease is not held")
	byHolds := client.turn
	byHolds.Request = time.Time{}
	holdsTurn, _ := repoFinderWorkspace(t, byHolds, "PROJ-7", `{"targets":[],"reason":""}`)
	client.holdsErr = errors.New("Jira is down")
	_, err = runRepoFinderCmd(t, "apply", "--fullsend-dir", fullsendDir, "--issue", "PROJ-7", "--workspace", holdsTurn, "--result", result)
	assert.ErrorContains(t, err, "cannot read the lead lease")
	client.holdsErr = nil
	t.Setenv("REPO_FULL_NAME", "")
	t.Setenv("GITHUB_REPOSITORY", "")
	t.Setenv("CI_PROJECT_PATH", "")
	_, err = runRepoFinderCmd(t, "apply", "--fullsend-dir", fullsendDir, "--issue", "PROJ-7", "--workspace", workspace, "--result", result)
	assert.ErrorContains(t, err, "no repository")
	t.Setenv("REPO_FULL_NAME", "acme/platform")
	sharedLeaseSetup(t, nil, errors.New("no lease client"))
	_, err = runRepoFinderCmd(t, "apply", "--fullsend-dir", fullsendDir, "--issue", "PROJ-7", "--workspace", workspace, "--result", result)
	assert.ErrorContains(t, err, "no lease client")
	sharedLeaseSetup(t, client, nil)

	old := repoFinderJiraWriter
	repoFinderJiraWriter = func(config.ResolvedConnection) (repofinder.JiraWriter, error) {
		return nil, errors.New("no Jira credentials")
	}
	t.Cleanup(func() { repoFinderJiraWriter = old })
	_, err = runRepoFinderCmd(t, "apply", "--fullsend-dir", fullsendDir, "--issue", "PROJ-7", "--workspace", workspace, "--result", result)
	assert.ErrorContains(t, err, "no Jira credentials")
	_, err = runRepoFinderCmd(t, "apply", "--fullsend-dir", writeLayeredConfig(t, "version: [", ""), "--issue", "PROJ-7", "--workspace", workspace, "--result", result)
	assert.ErrorContains(t, err, "loading config")
}

// The snapshot step reads the step's candidates from the poller's holds;
// with none it fails before reading any repository.
func TestRepoFinderSnapshotCmd_NoStep(t *testing.T) {
	fullsendDir := writeLayeredConfig(t, jiraConnectionsConfig, "")
	now := time.Now().Truncate(time.Second)
	client := newFakeLeaseClient(now, "fullsend.poll.acme.platform.holds", "github.com/acme/platform")
	sharedLeaseSetup(t, client, nil)
	t.Setenv("FULLSEND_FORGE", "github")
	t.Setenv("REPO_FULL_NAME", "acme/platform")
	_, err := runRepoFinderCmd(t, "snapshot", "--fullsend-dir", fullsendDir, "--issue", "PROJ-7", "--out", t.TempDir())
	assert.ErrorContains(t, err, "the poller holds no repo-finder step on PROJ-7")

	t.Setenv("REPO_FULL_NAME", "")
	t.Setenv("GITHUB_REPOSITORY", "")
	t.Setenv("CI_PROJECT_PATH", "")
	_, err = runRepoFinderCmd(t, "snapshot", "--fullsend-dir", fullsendDir, "--issue", "PROJ-7", "--out", t.TempDir())
	assert.ErrorContains(t, err, "no repository")

	t.Setenv("REPO_FULL_NAME", "acme/platform")
	sharedLeaseSetup(t, nil, errors.New("no Jira credentials"))
	_, err = runRepoFinderCmd(t, "snapshot", "--fullsend-dir", fullsendDir, "--issue", "PROJ-7", "--out", t.TempDir())
	assert.ErrorContains(t, err, "no Jira credentials")
}

// The snapshot step reads this repository from its checkout and a public
// candidate anonymously; a private candidate is unreadable from here
// without a mint.
func TestRepoFinderSnapshotCmd(t *testing.T) {
	fullsendDir := writeLayeredConfig(t, jiraConnectionsConfig, "")
	repoFinderStep(t)
	var fetched []string
	oldFetch := repoFinderFetch
	repoFinderFetch = func(_ context.Context, cloneURL, token string) (map[string][]byte, error) {
		fetched = append(fetched, cloneURL+" token="+token)
		return map[string][]byte{"README.md": []byte("open")}, nil
	}
	t.Cleanup(func() { repoFinderFetch = oldFetch })
	repoDir := t.TempDir()
	cmd := exec.Command("git", "-C", repoDir, "init", "-q")
	require.NoError(t, cmd.Run())
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main"), 0o644))
	require.NoError(t, exec.Command("git", "-C", repoDir, "add", "main.go").Run())

	out := t.TempDir()
	stdout, err := runRepoFinderCmd(t, "snapshot", "--fullsend-dir", fullsendDir, "--issue", "PROJ-7", "--out", out, "--repo-dir", repoDir)
	require.NoError(t, err)
	assert.Contains(t, stdout, "repo-finder: read 2 of 3 candidate repositories into "+out)
	assert.Equal(t, []string{"https://github.com/acme/open token="}, fetched)
	m, err := repofinder.ReadManifest(out)
	require.NoError(t, err)
	readable := map[string]bool{}
	for _, c := range m.Candidates {
		readable[c.ID] = c.Readable
	}
	assert.Equal(t, map[string]bool{"github.com/acme/open": true, "github.com/acme/platform": true, "github.com/acme/secret": false}, readable)
}

// A repository this forge cannot answer for is public only when an
// anonymous read on its own host says so.
func TestRepoFinderForge_AnonymousFallback(t *testing.T) {
	repoFinderFakes(t, repoFinderStepForge(), nil)
	repoFinderAnonymousVisibility = func(_ context.Context, id string) jirapoll.Visibility {
		if id == "gitlab.com/group/public" {
			return jirapoll.VisibilityPublic
		}
		return jirapoll.VisibilityUnknown
	}
	_, _, vis, err := repoFinderForge(repoFinderEnv{forge: repos.ForgeGitHub}, jirapoll.RunTarget{Forge: jirapoll.TargetForgeGitHub, Repo: "acme/platform"})
	require.NoError(t, err)
	ctx := context.Background()
	assert.Equal(t, jirapoll.VisibilityPublic, vis(ctx, "github.com/acme/open"))
	assert.Equal(t, jirapoll.VisibilityPrivate, vis(ctx, "github.com/acme/secret"))
	assert.Equal(t, jirapoll.VisibilityPublic, vis(ctx, "gitlab.com/group/public"))
	assert.Equal(t, jirapoll.VisibilityUnknown, vis(ctx, "gitlab.com/group/hidden"))
}
