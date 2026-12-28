package scaffold

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/fullsend-ai/fullsend/internal/harnessdispatch/input"
	"github.com/fullsend-ai/fullsend/internal/normevent"
)

// The PR relay path (fullsend-fork-pr.yaml -> the shim's
// workflow_run trigger -> reusable-dispatch.yml): stub and shim shape, the
// route job's PR resolution and routing, and the wiring that hands the
// resolved PR to the CEL route, the payload and the stage jobs.

// stubWorkflow decodes the parts of the stub the tests check.
type stubWorkflow struct {
	Name string `yaml:"name"`
	On   map[string]struct {
		Types []string `yaml:"types"`
	} `yaml:"on"`
	Permissions map[string]string `yaml:"permissions"`
	Jobs        map[string]struct {
		If    string `yaml:"if"`
		Steps []struct {
			If   string            `yaml:"if"`
			Uses string            `yaml:"uses"`
			Run  string            `yaml:"run"`
			With map[string]string `yaml:"with"`
		} `yaml:"steps"`
	} `yaml:"jobs"`
}

func TestForkPRStubTemplate(t *testing.T) {
	cases := []struct {
		name    string
		content func(t *testing.T) []byte
	}{
		{"template", loadScaffoldFile(ForkPRStubTemplate)},
		{"live", loadRepoFile(ForkPRStubPath)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			content := tc.content(t)
			var wf stubWorkflow
			require.NoError(t, yaml.Unmarshal(content, &wf))
			assert.Equal(t, ForkPRStubWorkflowName, wf.Name, "the shim's workflow_run trigger names the stub by its name")
			require.Len(t, wf.On, 2)
			assert.ElementsMatch(t, []string{"opened", "synchronize", "ready_for_review", "closed", "labeled", "unlabeled"}, wf.On["pull_request"].Types)
			assert.Equal(t, []string{"submitted"}, wf.On["pull_request_review"].Types)
			require.NotNil(t, wf.Permissions)
			require.Empty(t, wf.Permissions)
			require.Len(t, wf.Jobs, 1)
			job := wf.Jobs["fork-pr"]
			require.Contains(t, job.If, "github.event.action != 'labeled' && github.event.action != 'unlabeled'")
			require.Contains(t, job.If, "github.event_name == 'pull_request'")
			require.Contains(t, job.If, "github.actor != 'dependabot[bot]'")
			require.Len(t, job.Steps, 3)
			assert.Equal(t, "github.event.pull_request.head.repo.id != github.repository_id", job.Steps[0].If)
			assert.Empty(t, job.Steps[0].Uses)
			for _, step := range job.Steps[1:] {
				assert.Equal(t, "github.event.pull_request.head.repo.id == github.repository_id", step.If)
			}
			assert.Contains(t, job.Steps[2].Uses, "actions/upload-artifact@")
			assert.Equal(t, "fullsend-pr-${{ github.run_attempt }}", job.Steps[2].With["name"])
			assert.Contains(t, string(content), "runs-on: ubuntu-latest")
			assert.NotContains(t, string(content), "secrets.")
			assert.NotContains(t, string(content), "actions/checkout")
		})
	}
}

func TestForkPRStubRender(t *testing.T) {
	raw, err := FullsendRepoFile(ForkPRStubTemplate)
	require.NoError(t, err)
	f, err := RenderForkPRStub(raw, RenderOptions{RunnerImage: "my-runner"})
	require.NoError(t, err)
	assert.Equal(t, ForkPRStubPath, f.Path)
	assert.Equal(t, "100644", f.Mode)
	assert.True(t, strings.HasPrefix(string(f.Content), "# This file is managed by fullsend."))
	// The fork controls the stub copy that runs: it never takes the
	// repository's (possibly self-hosted) runner.
	assert.Contains(t, string(f.Content), "runs-on: ubuntu-latest")
	assert.NotContains(t, string(f.Content), "my-runner")
	assert.NotContains(t, string(f.Content), "__GH_RUNNER__")

	files, err := CollectPerRepoInstallFiles(false, "", "")
	require.NoError(t, err)
	var paths []string
	for _, f := range files {
		paths = append(paths, f.Path)
	}
	assert.Contains(t, paths, ForkPRStubPath, "per-repo installs ship the stub with the shim")
}

func TestShimWorkflowRunTrigger(t *testing.T) {
	cases := []struct {
		name    string
		content func(t *testing.T) []byte
	}{
		{"shim-per-repo", loadScaffoldFile("templates/shim-per-repo.yaml")},
		{"fullsend.yaml", loadRepoFile(".github/workflows/fullsend.yaml")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			content := tc.content(t)
			var doc struct {
				On map[string]struct {
					Workflows []string `yaml:"workflows"`
					Types     []string `yaml:"types"`
				} `yaml:"on"`
			}
			require.NoError(t, yaml.Unmarshal(content, &doc))
			require.Contains(t, doc.On, "workflow_run")
			assert.Equal(t, []string{ForkPRStubWorkflowName}, doc.On["workflow_run"].Workflows)
			assert.Equal(t, []string{"completed"}, doc.On["workflow_run"].Types)
			assert.True(t, ShimReferencesForkPRStub(content))

			var wf callerWorkflow
			require.NoError(t, yaml.Unmarshal(content, &wf))
			dispatch := wf.Jobs["dispatch"]
			for _, guard := range []string{"github.event.workflow_run.conclusion == 'success'", "github.event.workflow_run.event == 'pull_request'", "github.event.workflow_run.path == '" + ForkPRStubPath + "'", "github.event.workflow_run.event == 'pull_request_review'", "github.event.workflow_run.head_repository.id == github.repository_id"} {
				assert.Contains(t, dispatch.If, guard)
			}
		})
	}
}

func TestShimReferencesForkPRStub(t *testing.T) {
	assert.False(t, ShimReferencesForkPRStub([]byte("on:\n  pull_request:\n    types: [opened]\n")), "a shim from before the stub")
	assert.False(t, ShimReferencesForkPRStub([]byte("on:\n  workflow_run:\n    workflows: [Build]\n")))
	assert.False(t, ShimReferencesForkPRStub([]byte("on: [push")), "unparseable content")
	assert.False(t, ShimReferencesForkPRStub(nil))
	assert.True(t, ShimReferencesForkPRStub([]byte("on:\n  workflow_run:\n    workflows: [other, fullsend-fork-pr]\n")))
}

// forkPRStepEnv is the "Resolve fork pull request for workflow_run" env for
// a successful stub run from fork repository 222 created at forkRunCreated.
const (
	forkRunCreated = "2026-11-24T10:00:00Z"
	forkHeadSHA    = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	recentTime     = "2026-11-24T09:58:30Z" // 90 s before the run
	oldTime        = "2026-11-20T08:00:00Z"
)

func forkPRStepEnv(runnerTemp string) map[string]string {
	return map[string]string{
		"GITHUB_REPOSITORY": "acme/widgets",
		"REPOSITORY_ID":     "111",
		"STUB_PATH":         ".github/workflows/fullsend-fork-pr.yaml",
		"FORK_PR_WINDOW":    "300",
		"WR_EVENT":          "pull_request",
		"WR_CONCLUSION":     "success",
		"WR_PATH":           ".github/workflows/fullsend-fork-pr.yaml",
		"WR_HEAD_REPO_ID":   "222",
		"WR_HEAD_OWNER":     "contributor",
		"WR_HEAD_BRANCH":    "fix-typo",
		"WR_HEAD_SHA":       forkHeadSHA,
		"WR_CREATED_AT":     forkRunCreated,
		"RUNNER_TEMP":       runnerTemp,
	}
}

// forkPR is a pull request as the REST API returns it.
type forkPR struct {
	number   int
	state    string
	sha      string
	created  string
	closedAt string
	merged   bool
	mergedBy string
	draft    bool
	labels   []string
}

func (p forkPR) json() map[string]any {
	pr := map[string]any{
		"number":     p.number,
		"html_url":   "https://github.com/acme/widgets/pull/7",
		"state":      p.state,
		"draft":      p.draft,
		"created_at": p.created,
		"closed_at":  nil,
		"merged":     p.merged,
		"merged_by":  nil,
		"user":       map[string]any{"login": "contributor"},
		"labels":     []any{},
	}
	labels := make([]any, 0, len(p.labels))
	for _, l := range p.labels {
		labels = append(labels, map[string]any{"name": l})
	}
	pr["labels"] = labels
	for k, v := range map[string]any{
		"head": map[string]any{"ref": "fix-typo", "sha": p.sha,
			"repo": map[string]any{"id": 222, "full_name": "contributor/widgets"}},
		"base": map[string]any{"ref": "main", "sha": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			"repo": map[string]any{"id": 111, "full_name": "acme/widgets"}},
	} {
		pr[k] = v
	}
	if p.closedAt != "" {
		pr["closed_at"] = p.closedAt
	}
	if p.mergedBy != "" {
		pr["merged_by"] = map[string]any{"login": p.mergedBy}
	}
	return pr
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}

// forkPRGHStub answers the step's API calls from files, applying a --jq
// filter as gh does, and logs each call's arguments to gh.log; a missing
// file fails the call.
const forkPRGHStub = `#!/usr/bin/env bash
printf '%s\n' "$*" >> "${GH_LOG:-gh.log}"
case "$*" in
  *"/issues/"*"/events"*) cat events.json ;;
  *"/pulls/"[0-9]*) cat pr.json ;;
  *"/pulls"*)
    [[ -f pulls.json ]] || { printf 'boom%%0A::error::injected\n' >&2; exit 1; }
    cat pulls.json ;;
  *) exit 1 ;;
esac
`

func TestResolveForkPullRequestStep(t *testing.T) {
	requireBash4(t)
	open := forkPR{number: 7, state: "open", sha: forkHeadSHA, created: oldTime}
	opened := open
	opened.created = recentTime
	draft := open
	draft.draft = true
	closedMerged := forkPR{number: 7, state: "closed", sha: forkHeadSHA, created: oldTime, closedAt: recentTime, merged: true, mergedBy: "maintainer"}
	closedUnmerged := forkPR{number: 7, state: "closed", sha: forkHeadSHA, created: oldTime, closedAt: recentTime}
	closedLongAgo := closedUnmerged
	closedLongAgo.closedAt = oldTime
	moved := open
	moved.sha = "cccccccccccccccccccccccccccccccccccccccc"
	labeledPR := open
	labeledPR.labels = []string{"ready-for-review"}
	const labelTime = "2026-11-24T09:57:00Z" // 3 min before the run

	labeled := func(at, by string) map[string]any {
		return map[string]any{"event": "labeled", "created_at": at, "label": map[string]any{"name": "ready-for-review"}, "actor": map[string]any{"login": by}}
	}
	event := func(kind, at, by string) map[string]any {
		return map[string]any{"event": kind, "created_at": at, "actor": map[string]any{"login": by}}
	}

	cases := []struct {
		name     string
		env      map[string]string
		list     []forkPR
		pr       *forkPR
		events   []map[string]any
		want     map[string]string
		wantSkip string
		wantWarn string
	}{
		{name: "stub run that failed", env: map[string]string{"WR_CONCLUSION": "failure"}, wantSkip: "did not succeed"},
		{name: "stub run held for approval", env: map[string]string{"WR_CONCLUSION": "action_required"}, wantSkip: "did not succeed"},
		{name: "another workflow with the stub's name", env: map[string]string{"WR_PATH": ".github/workflows/evil.yaml"}, wantSkip: "is not .github/workflows/fullsend-fork-pr.yaml"},
		{name: "not a pull_request run", env: map[string]string{"WR_EVENT": "push"}, wantSkip: "not started by a pull_request event"},
		{name: "same-repository head", env: map[string]string{"WR_HEAD_REPO_ID": "111"}, wantSkip: "not a fork"},
		{name: "malformed head SHA", env: map[string]string{"WR_HEAD_SHA": "abc"}, wantSkip: "no valid head SHA"},
		{name: "no pull request", list: nil, wantSkip: "no pull request has the run's head SHA"},
		{name: "force-pushed after the run", list: []forkPR{moved}, wantSkip: "no longer the pull request head"},
		{name: "head moved between list and get", list: []forkPR{open}, pr: &moved, wantSkip: "no longer the pull request head"},
		{
			name: "push to an open PR", list: []forkPR{open}, pr: &open,
			want: map[string]string{"resolved": "true", "number": "7", "state": "open", "draft": "false", "action": "synchronize", "author": "contributor", "labeler": "", "closer": ""},
		},
		{
			name: "newly opened PR", list: []forkPR{opened}, pr: &opened,
			want: map[string]string{"resolved": "true", "action": "opened"},
		},
		{
			name: "marked ready for review", list: []forkPR{open}, pr: &open,
			events: []map[string]any{event("ready_for_review", recentTime, "contributor")},
			want:   map[string]string{"resolved": "true", "action": "ready_for_review"},
		},
		{
			// The draft flag is passed on; "Determine stage" skips review.
			name: "draft PR", list: []forkPR{draft}, pr: &draft,
			want: map[string]string{"resolved": "true", "state": "open", "draft": "true", "action": "synchronize"},
		},
		{
			// A ready-for-review label never routes a fork PR: even a
			// maintainer's label in the window leaves the author check.
			name: "ready-for-review label in the window", list: []forkPR{labeledPR}, pr: &labeledPR,
			events: []map[string]any{labeled(labelTime, "triager")},
			want:   map[string]string{"resolved": "true", "state": "open", "action": "synchronize"},
		},
		{
			name: "merged PR", list: []forkPR{closedMerged}, pr: &closedMerged,
			events: []map[string]any{event("closed", recentTime, "someone-else")},
			want:   map[string]string{"resolved": "true", "state": "closed", "action": "closed", "closer": "maintainer"},
		},
		{
			name: "closed without merge", list: []forkPR{closedUnmerged}, pr: &closedUnmerged,
			events: []map[string]any{event("closed", oldTime, "first"), event("reopened", oldTime, "first"), event("closed", recentTime, "closer")},
			want:   map[string]string{"resolved": "true", "state": "closed", "action": "closed", "closer": "closer"},
		},
		{
			name: "close events in reverse order", list: []forkPR{closedUnmerged}, pr: &closedUnmerged,
			events: []map[string]any{event("closed", recentTime, "closer"), event("reopened", oldTime, "first"), event("closed", oldTime, "first")},
			want:   map[string]string{"resolved": "true", "closer": "closer"},
		},
		{
			// The PR's closed_at is recent but the only close event is old:
			// the closer cannot be named for this close.
			name: "close event outside the window", list: []forkPR{closedUnmerged}, pr: &closedUnmerged,
			events:   []map[string]any{event("closed", oldTime, "first")},
			wantSkip: "no close event within 300 s before the run names the closer", wantWarn: "::warning::",
		},
		{name: "closed long before the run", list: []forkPR{closedLongAgo}, pr: &closedLongAgo, wantSkip: "did not close within 300 s before the run", wantWarn: "::warning::"},
		{
			// An open PR wins over a closed one on the same head SHA.
			name: "reopened as a new PR", list: []forkPR{{number: 3, state: "closed", sha: forkHeadSHA}, open}, pr: &open,
			want: map[string]string{"resolved": "true", "number": "7", "state": "open"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runnerTemp := t.TempDir()
			env := forkPRStepEnv(runnerTemp)
			for k, v := range tc.env {
				env[k] = v
			}
			list := make([]any, 0, len(tc.list))
			for _, p := range tc.list {
				list = append(list, p.json())
			}
			events := tc.events
			if events == nil {
				events = []map[string]any{}
			}
			files := map[string]string{
				"bin/gh":      forkPRGHStub,
				"pulls.json":  mustJSON(t, list),
				"events.json": mustJSON(t, events),
			}
			if tc.pr != nil {
				files["pr.json"] = mustJSON(t, tc.pr.json())
			}
			got := runRouteStep(t, "Resolve fork pull request for workflow_run", env, files)
			if tc.wantSkip != "" {
				assert.Equal(t, "false", got.outputs["resolved"])
				assert.Contains(t, got.stdout, "Fork pull request run not routed: ")
				assert.Contains(t, got.stdout, tc.wantSkip)
				if tc.wantWarn != "" {
					assert.Contains(t, got.stdout, tc.wantWarn)
				}
				assert.Empty(t, got.outputs["number"])
				return
			}
			if tc.wantWarn != "" {
				assert.Contains(t, got.stdout, "::warning::")
				assert.Contains(t, got.stdout, tc.wantWarn)
			} else {
				assert.NotContains(t, got.stdout, "::warning::")
			}
			assert.NotContains(t, got.outputs, "labeler", "a fork run never names a labeler")
			assert.NotEqual(t, "labeled", got.outputs["action"])
			for k, v := range tc.want {
				assert.Equal(t, v, got.outputs[k], "output %s", k)
			}
			prFile := got.outputs["pr_file"]
			require.FileExists(t, prFile)
			assert.True(t, strings.HasPrefix(prFile, runnerTemp))
		})
	}
}

// A fork branch name with a slash reaches the head= filter unchanged (gh
// encodes the query).
func TestResolveForkPullRequestStepSlashedBranch(t *testing.T) {
	requireBash4(t)
	pr := forkPR{number: 7, state: "open", sha: forkHeadSHA, created: oldTime}
	env := forkPRStepEnv(t.TempDir())
	env["WR_HEAD_BRANCH"] = "feature/x"
	files := map[string]string{
		"bin/gh":      forkPRGHStub,
		"pulls.json":  mustJSON(t, []any{pr.json()}),
		"pr.json":     mustJSON(t, pr.json()),
		"events.json": "[]",
	}
	ghLog := filepath.Join(t.TempDir(), "gh.log")
	env["GH_LOG"] = ghLog
	got := runRouteStep(t, "Resolve fork pull request for workflow_run", env, files)
	assert.Equal(t, "true", got.outputs["resolved"])
	log, err := os.ReadFile(ghLog)
	require.NoError(t, err)
	assert.Contains(t, string(log), "-f head=contributor:feature/x")
	assert.NotContains(t, string(log), "actions/workflows", "the step reads no Actions run history")
}

// The PR lookup filters on the fork owner and branch, and the step uses the
// read-only GITHUB_TOKEN it is given: it never mints a token.
func TestResolveForkPullRequestStepLookup(t *testing.T) {
	requireBash4(t)
	open := forkPR{number: 7, state: "open", sha: forkHeadSHA, created: oldTime}
	dir := t.TempDir()
	files := map[string]string{
		"bin/gh":      forkPRGHStub,
		"pulls.json":  mustJSON(t, []any{open.json()}),
		"pr.json":     mustJSON(t, open.json()),
		"events.json": "[]",
	}
	script := extractReusableDispatchStepScript(t, "route", "Resolve fork pull request for workflow_run")
	assert.NotContains(t, script, "mint")
	for rel, content := range files {
		p := filepath.Join(dir, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o755))
	}
	out := filepath.Join(dir, "out")
	require.NoError(t, os.WriteFile(out, nil, 0o644))
	runnerTemp := t.TempDir()
	newCmd := func() *exec.Cmd {
		cmd := exec.Command("bash", "-c", script)
		cmd.Dir = dir
		cmd.Env = []string{"PATH=" + filepath.Join(dir, "bin") + string(os.PathListSeparator) + os.Getenv("PATH"), "GITHUB_OUTPUT=" + out}
		for k, v := range forkPRStepEnv(runnerTemp) {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		return cmd
	}
	b, err := newCmd().CombinedOutput()
	require.NoError(t, err, string(b))
	log, err := os.ReadFile(filepath.Join(dir, "gh.log"))
	require.NoError(t, err)
	assert.Contains(t, string(log), "--method GET repos/acme/widgets/pulls -f state=all -f per_page=100 -f head=contributor:fix-typo")
	assert.Contains(t, string(log), "repos/acme/widgets/pulls/7")
	assert.Contains(t, string(log), "--paginate repos/acme/widgets/issues/7/events?per_page=100")

	// An API failure fails the step: nothing is routed, and the failure
	// shows on the run instead of passing as a skip.
	require.NoError(t, os.Remove(filepath.Join(dir, "pulls.json")))
	b, err = newCmd().CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(b), "::error::GitHub API call failed")
	// The API error text cannot add a workflow command: control
	// characters, colons and percent encodings are dropped.
	assert.NotContains(t, string(b), "%0A")
	assert.NotContains(t, string(b), "::error::injected")
}

// forkRouteEnv is the "Determine stage" env for a resolved fork PR. labeler
// sets FORK_PR_LABELER, which the workflow no longer reads: tests pass one
// to show that a labeler never routes a fork PR.
func forkRouteEnv(state, action, author, closer, labeler string) map[string]string {
	return map[string]string{
		"EVENT_NAME": "workflow_run", "EVENT_ACTION": "completed",
		"GITHUB_REPOSITORY": "acme/widgets",
		"FORK_PR_RESOLVED":  "true", "FORK_PR_STATE": state, "FORK_PR_ACTION": action,
		"FORK_PR_AUTHOR": author, "FORK_PR_CLOSER": closer, "FORK_PR_LABELER": labeler,
	}
}

// permissionGHStub answers the collaborator permission lookup per user.
const permissionGHStub = `#!/usr/bin/env bash
case "$*" in
  *collaborators/writer/*) echo write ;;
  *collaborators/triager/*) echo triage ;;
  *collaborators/unreachable/*) echo "HTTP 502: Bad Gateway" >&2; exit 1 ;;
  *) echo read ;;
esac
`

func TestDetermineStageWorkflowRun(t *testing.T) {
	requireBash4(t)
	requireYQ(t)
	forkDraft := func(action string) map[string]string {
		env := forkRouteEnv("open", action, "writer", "", "")
		env["FORK_PR_DRAFT"] = "true"
		return env
	}
	// Draft state must not suppress retro: an abandoned draft that a
	// write-authorized closer closes still routes retro.
	closedDraft := forkRouteEnv("closed", "closed", "outsider", "writer", "")
	closedDraft["FORK_PR_DRAFT"] = "true"
	cases := []struct {
		name       string
		env        map[string]string
		wantStage  string
		wantAction string
		wantSender string
	}{
		{"push by a triage author", forkRouteEnv("open", "synchronize", "triager", "", ""), "review", "synchronize", "triager"},
		{"opened by a write author", forkRouteEnv("open", "opened", "writer", "", ""), "review", "opened", "writer"},
		{"push by a read-only author", forkRouteEnv("open", "synchronize", "outsider", "", ""), "", "synchronize", "outsider"},
		// Any registered GitHub App can open a fork PR: a bot author is
		// checked like anyone else (the stub answers read for it).
		{"push by a bot author", forkRouteEnv("open", "synchronize", "helper[bot]", "", ""), "", "synchronize", "helper[bot]"},
		// Labels never route a fork PR, even if a labeler were passed in:
		// an outsider's PR is checked against its author only.
		{"labeler on an outsider's PR is ignored", forkRouteEnv("open", "synchronize", "outsider", "", "triager"), "", "synchronize", "outsider"},
		{"closed by a write user", forkRouteEnv("closed", "closed", "outsider", "writer", ""), "retro", "closed", "writer"},
		{"closed by a triage user", forkRouteEnv("closed", "closed", "outsider", "triager", ""), "", "closed", "triager"},
		{"closed by the read-only author", forkRouteEnv("closed", "closed", "outsider", "outsider", ""), "", "closed", "outsider"},
		{"closer unknown", forkRouteEnv("closed", "closed", "outsider", "", ""), "", "closed", ""},
		// Opening or pushing to a draft does not route review (#1715).
		// The draft flag decides even when the action is an inferred
		// ready_for_review: the author can re-draft after marking ready.
		{"push to a draft", forkDraft("synchronize"), "", "synchronize", "writer"},
		{"draft opened", forkDraft("opened"), "", "opened", "writer"},
		{"re-drafted after being marked ready", forkDraft("ready_for_review"), "", "ready_for_review", "writer"},
		{"closed draft by a write closer", closedDraft, "retro", "closed", "writer"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := runRouteStep(t, "Determine stage", tc.env, map[string]string{"bin/gh": permissionGHStub})
			assert.Equal(t, tc.wantStage, got.outputs["stage"])
			assert.Equal(t, tc.wantAction, got.outputs["event_action"])
			assert.Equal(t, tc.wantSender, got.outputs["event_sender"])
			if tc.env["FORK_PR_DRAFT"] == "true" && tc.wantStage == "" {
				// The fork notice offers mark-ready or /fs-review only: the
				// ready-for-review label never routes a fork PR.
				assert.Contains(t, got.stdout, "::notice::Draft pull request: default routing does not start a review. Mark it ready for review or comment /fs-review to review it.")
				assert.NotContains(t, got.stdout, "add the ready-for-review label", "the label cannot route a fork PR")
			} else {
				assert.NotContains(t, got.stdout, "Draft pull request")
			}
		})
	}

	// A failed permission lookup fails closed: no retro for that close.
	t.Run("closer permission lookup fails", func(t *testing.T) {
		got := runRouteStep(t, "Determine stage", forkRouteEnv("closed", "closed", "outsider", "unreachable", ""),
			map[string]string{"bin/gh": permissionGHStub})
		assert.Empty(t, got.outputs["stage"])
		assert.Equal(t, "closed", got.outputs["event_action"])
		assert.Contains(t, got.stdout, "::warning::Permission API call failed for unreachable")
	})

	t.Run("unresolved run routes nothing", func(t *testing.T) {
		env := forkRouteEnv("open", "synchronize", "writer", "", "")
		env["FORK_PR_RESOLVED"] = "false"
		got := runRouteStep(t, "Determine stage", env, map[string]string{"bin/gh": permissionGHStub})
		assert.Empty(t, got.outputs["stage"])
		assert.NotContains(t, got.outputs, "event_action")
	})

	// Regression for #1715 spanning both steps: the resolver infers
	// ready_for_review from the timeline while the API reports the PR is a
	// draft again (marked ready, re-drafted, pushed within the window). The
	// draft flag decides even for an authorized author: no review.
	t.Run("resolver ready_for_review with a draft flag routes no review", func(t *testing.T) {
		draft := forkPR{number: 7, state: "open", sha: forkHeadSHA, created: oldTime, draft: true}
		files := map[string]string{
			"bin/gh":      forkPRGHStub,
			"pulls.json":  mustJSON(t, []any{draft.json()}),
			"pr.json":     mustJSON(t, draft.json()),
			"events.json": mustJSON(t, []map[string]any{{"event": "ready_for_review", "created_at": recentTime, "actor": map[string]any{"login": "contributor"}}}),
		}
		resolved := runRouteStep(t, "Resolve fork pull request for workflow_run", forkPRStepEnv(t.TempDir()), files)
		require.Equal(t, "true", resolved.outputs["draft"])
		require.Equal(t, "ready_for_review", resolved.outputs["action"])

		env := forkRouteEnv("open", resolved.outputs["action"], "writer", "", "")
		env["FORK_PR_DRAFT"] = resolved.outputs["draft"]
		got := runRouteStep(t, "Determine stage", env, map[string]string{"bin/gh": permissionGHStub})
		assert.Empty(t, got.outputs["stage"])
		assert.Contains(t, got.stdout, "::notice::Draft pull request: default routing does not start a review. Mark it ready for review or comment /fs-review to review it.")
		assert.NotContains(t, got.stdout, "add the ready-for-review label", "the label cannot route a fork PR")
	})

	// The inverse timing: a push that happened while the PR was a draft is
	// reviewed anyway when the author marks it ready before the run
	// resolves. The fork path reads lookup-time state, not event-time.
	t.Run("draft push marked ready before resolution reviews", func(t *testing.T) {
		env := forkRouteEnv("open", "ready_for_review", "writer", "", "")
		env["FORK_PR_DRAFT"] = "false"
		got := runRouteStep(t, "Determine stage", env, map[string]string{"bin/gh": permissionGHStub})
		assert.Equal(t, "review", got.outputs["stage"])
	})
}

// Other events route exactly as before and never get the fork PR outputs:
// same-repo pull_request events, and the issue_comment /fs-* commands the
// fork PR path shares the dispatch job with.
func TestDetermineStageOtherEventsUnchangedByWorkflowRun(t *testing.T) {
	requireBash4(t)
	requireYQ(t)
	forkLeftovers := map[string]string{
		// Even if a caller set these, only workflow_run reads them.
		"FORK_PR_RESOLVED": "true", "FORK_PR_STATE": "closed", "FORK_PR_CLOSER": "writer",
		"GITHUB_REPOSITORY": "acme/widgets",
	}
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"same-repo opened", map[string]string{"EVENT_NAME": "pull_request", "EVENT_ACTION": "opened", "PR_USER_LOGIN": "writer", "PR_HEAD_REPO": "acme/widgets", "PR_BASE_REPO": "acme/widgets", "EVENT_ACTOR": "writer", "ORG_NAME": "acme"}, "review"},
		{"same-repo closed by write", map[string]string{"EVENT_NAME": "pull_request", "EVENT_ACTION": "closed", "PR_USER_LOGIN": "outsider", "PR_HEAD_REPO": "acme/widgets", "PR_BASE_REPO": "acme/widgets", "EVENT_SENDER_LOGIN": "writer", "EVENT_ACTOR": "writer"}, "retro"},
		{"fork on pull_request is still skipped", map[string]string{"EVENT_NAME": "pull_request", "EVENT_ACTION": "opened", "PR_USER_LOGIN": "writer", "PR_HEAD_REPO": "fork/widgets", "PR_BASE_REPO": "acme/widgets"}, ""},
		{"/fs-review on a PR", map[string]string{"EVENT_NAME": "issue_comment", "EVENT_ACTION": "created", "COMMENT_BODY": "/fs-review", "COMMENT_USER_LOGIN": "triager", "COMMENT_USER_TYPE": "User", "ISSUE_IS_PR": "true"}, "review"},
		{"/fs-retro", map[string]string{"EVENT_NAME": "issue_comment", "EVENT_ACTION": "created", "COMMENT_BODY": "/fs-retro", "COMMENT_USER_LOGIN": "writer", "COMMENT_USER_TYPE": "User", "ISSUE_IS_PR": "true"}, "retro"},
		{"/fs-retro by triage is denied", map[string]string{"EVENT_NAME": "issue_comment", "EVENT_ACTION": "created", "COMMENT_BODY": "/fs-retro", "COMMENT_USER_LOGIN": "triager", "COMMENT_USER_TYPE": "User", "ISSUE_IS_PR": "true"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range forkLeftovers {
				tc.env[k] = v
			}
			got := runRouteStep(t, "Determine stage", tc.env, map[string]string{"bin/gh": permissionGHStub})
			assert.Equal(t, tc.want, got.outputs["stage"])
			assert.NotContains(t, got.outputs, "event_action")
			assert.NotContains(t, got.outputs, "event_sender")
		})
	}
}

func TestCELRouteOptInWorkflowRun(t *testing.T) {
	requireYQ(t)
	files := map[string]string{".fullsend/config.yaml": "agents:\n" +
		"  - name: review\n    trigger: \"true\"\n" +
		"  - name: retro\n    trigger: \"true\"\n"}
	cases := []struct {
		action, bashStage, want string
	}{
		{"synchronize", "review", "review"},
		{"synchronize", "", "review"},
		{"closed", "retro", "retro"},
		{"closed", "", "retro"},
	}
	for _, tc := range cases {
		t.Run(tc.action+"/"+tc.bashStage, func(t *testing.T) {
			env := optInEnv("workflow_run", "false", tc.bashStage)
			env["EVENT_ACTION"] = "completed"
			env["ROUTED_ACTION"] = tc.action
			got := runRouteStep(t, "Detect CEL route opt-in", env, files)
			assert.Equal(t, tc.want, got.outputs["agent"])
			assert.Equal(t, "true", got.outputs["opt_in"])
		})
	}
}

// The CEL route evaluates a fork PR's workflow_run as the pull_request event
// rebuilt from the API: the CLI sees GITHUB_EVENT_NAME=pull_request, the
// action and an event file holding the API PR and the routed sender.
func TestEvaluateCELRouteWorkflowRun(t *testing.T) {
	script := extractReusableDispatchStepScript(t, "route", "Evaluate CEL route")
	open := forkPR{number: 7, state: "open", sha: forkHeadSHA, created: oldTime}
	for _, tc := range []struct {
		action, sender string
		kind           normevent.TransitionKind
	}{
		{"synchronize", "contributor", normevent.TransitionSynchronized},
		{"closed", "maintainer", normevent.TransitionClosed},
	} {
		t.Run(tc.action, func(t *testing.T) {
			dir := t.TempDir()
			runnerTemp := filepath.Join(dir, "runner-temp")
			bin := filepath.Join(runnerTemp, "fullsend")
			require.NoError(t, os.MkdirAll(bin, 0o755))
			workDir := filepath.Join(runnerTemp, "fullsend-fork-pr")
			require.NoError(t, os.MkdirAll(workDir, 0o755))
			prFile := filepath.Join(workDir, "pull_request.json")
			require.NoError(t, os.WriteFile(prFile, []byte(mustJSON(t, open.json())), 0o644))
			capture := filepath.Join(dir, "capture")
			stub := "#!/usr/bin/env bash\n" +
				"{ echo \"name=$GITHUB_EVENT_NAME\"; echo \"args=$*\"; cat \"$GITHUB_EVENT_PATH\"; } > " + capture + "\n" +
				"echo '{\"agent\":\"review\",\"decision\":\"run\",\"reason\":\"ok\",\"harness\":\"h\"}'\n"
			require.NoError(t, os.WriteFile(filepath.Join(bin, "fullsend"), []byte(stub), 0o755))
			out := filepath.Join(dir, "output")
			require.NoError(t, os.WriteFile(out, nil, 0o644))
			cmd := exec.Command("bash", "-c", script)
			cmd.Dir = dir
			cmd.Env = []string{
				"PATH=" + os.Getenv("PATH"),
				"RUNNER_TEMP=" + runnerTemp,
				"GITHUB_OUTPUT=" + out,
				"GITHUB_EVENT_NAME=workflow_run",
				"GITHUB_EVENT_PATH=/nonexistent/workflow_run.json",
				"EVENT_ACTION=completed",
				"ROUTE_AGENT=review",
				"FORK_PR_FILE=" + prFile,
				"ROUTED_ACTION=" + tc.action,
				"ROUTED_SENDER=" + tc.sender,
			}
			b, err := cmd.CombinedOutput()
			require.NoError(t, err, string(b))
			captured, err := os.ReadFile(capture)
			require.NoError(t, err)
			lines := strings.SplitN(string(captured), "\n", 3)
			assert.Equal(t, "name=pull_request", lines[0])
			assert.Contains(t, lines[1], "--event-action "+tc.action)
			var ev struct {
				Action      string         `json:"action"`
				PullRequest map[string]any `json:"pull_request"`
				Sender      struct {
					Login string `json:"login"`
					Type  string `json:"type"`
				} `json:"sender"`
				Label *struct {
					Name string `json:"name"`
				} `json:"label"`
			}
			require.NoError(t, json.Unmarshal([]byte(lines[2]), &ev))
			assert.Equal(t, tc.action, ev.Action)
			assert.EqualValues(t, 7, ev.PullRequest["number"])
			assert.Equal(t, tc.sender, ev.Sender.Login)
			assert.Equal(t, "User", ev.Sender.Type)
			assert.Nil(t, ev.Label, "a fork PR's rebuilt event never carries a label")

			// The same loader `fullsend dispatch --input-driver gha-event`
			// uses reads it as the pull_request event it stands for.
			eventFile := filepath.Join(dir, "rebuilt.json")
			require.NoError(t, os.WriteFile(eventFile, []byte(lines[2]), 0o644))
			norm, err := input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
				EventPath: eventFile, EventName: "pull_request", EventAction: tc.action, Repository: "acme/widgets",
			})
			require.NoError(t, err)
			assert.Equal(t, tc.kind, norm.Transition.Kind)
			assert.Equal(t, normevent.EntityChangeProposal, norm.Entity.Kind)
			assert.Equal(t, 7, norm.Entity.ID)
			assert.Equal(t, tc.sender, norm.Actor.ID)
			require.NotNil(t, norm.State.ChangeProposal)
			assert.True(t, norm.State.ChangeProposal.IsFork)
			assert.Equal(t, forkHeadSHA, norm.State.ChangeProposal.HeadSHA)
		})
	}
}

func TestDetermineStagePRRelay(t *testing.T) {
	requireBash4(t)
	requireYQ(t)
	const reviewBot = "fullsend-ai-review[bot]"
	for _, tc := range []struct {
		action, sender, label, verdict, want string
		draft                                bool
	}{
		{"synchronize", "writer", "", "", "review", false},
		{"opened", "writer", "", "", "", true},
		{"synchronize", "writer", "", "", "", true},
		{"synchronize", "acme-coder[bot]", "", "", "review", true},
		{"labeled", "writer", "fs:review:ready", "", "review", true},
		{"labeled", "writer", "question", "", "", false},
		{"labeled", "writer", "ready-for-review", "", "review", false},
		{"closed", "writer", "", "", "retro", false},
		{"closed", "triager", "", "", "", false},
		{"submitted", reviewBot, "", "changes_requested", "fix", false},
		{"submitted", reviewBot, "fullsend-no-fix", "changes_requested", "", false},
		{"submitted", "writer", "", "changes_requested", "", false},
		{"submitted", reviewBot, "", "approved", "", false},
	} {
		name := strings.Join([]string{tc.action, tc.sender, tc.label, tc.verdict}, "-")
		if tc.draft {
			name += "-draft"
		}
		t.Run(name, func(t *testing.T) {
			ref := map[string]any{"repo": map[string]string{"full_name": "acme/widgets"}}
			label := map[string]string{"name": tc.label}
			sender := map[string]string{"login": tc.sender}
			event := map[string]any{
				"action": tc.action, "sender": sender, "label": label,
				"pull_request": map[string]any{
					"head": ref, "base": ref, "user": map[string]string{"login": "builder[bot]"},
					"labels": []any{label}, "draft": tc.draft,
				},
			}
			kind := "pull_request"
			if tc.action == "submitted" {
				kind = "pull_request_review"
				event["review"] = map[string]any{"state": tc.verdict, "user": sender}
			}
			got := runRouteStep(t, "Determine stage", map[string]string{
				"EVENT_NAME": "workflow_run", "EVENT_ACTION": "completed", "EVENT_SENDER_LOGIN": "outsider",
				"GITHUB_REPOSITORY": "acme/widgets", "ORG_NAME": "acme", "ISSUE_LABELS": "",
				"RELAY_EVENT": mustJSON(t, event), "RELAY_KIND": kind,
			}, map[string]string{"bin/gh": permissionGHStub})
			assert.Equal(t, tc.want, got.outputs["stage"])
			if kind == "pull_request" {
				assert.Equal(t, tc.action, got.outputs["event_action"])
			} else {
				assert.NotContains(t, got.outputs, "event_action", "reviews must not enter the built-in pull_request CEL route")
			}
		})
	}
}

// The event payload of a fork PR's workflow_run carries the API PR, in the
// shape the issue_comment path gives the stage jobs.
func TestBuildEventPayloadWorkflowRun(t *testing.T) {
	dir := t.TempDir()
	event := filepath.Join(dir, "event.json")
	require.NoError(t, os.WriteFile(event, []byte(`{"action":"completed","workflow_run":{"event":"pull_request","pull_requests":[]}}`), 0o644))
	prJSON := `{"number":7,"html_url":"https://github.com/acme/widgets/pull/7","head":{"ref":"fix-typo","sha":"` + forkHeadSHA + `","repo":{"full_name":"contributor/widgets"}},"base":{"ref":"main","repo":{"full_name":"acme/widgets"}}}`
	script := extractReusableDispatchStepScript(t, "route", "Build event payload")
	out := filepath.Join(dir, "output")
	require.NoError(t, os.WriteFile(out, nil, 0o644))
	cmd := exec.Command("bash", "-c", script)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GITHUB_OUTPUT=" + out, "GITHUB_EVENT_PATH=" + event, "PR_HEAD_JSON=" + prJSON}
	b, err := cmd.CombinedOutput()
	require.NoError(t, err, string(b))
	raw, err := os.ReadFile(out)
	require.NoError(t, err)
	lines := strings.Split(string(raw), "\n")
	require.GreaterOrEqual(t, len(lines), 2)
	var payload struct {
		Issue       any            `json:"issue"`
		Comment     any            `json:"comment"`
		PullRequest map[string]any `json:"pull_request"`
	}
	require.NoError(t, json.Unmarshal([]byte(lines[1]), &payload))
	assert.Nil(t, payload.Issue)
	assert.Nil(t, payload.Comment)
	assert.EqualValues(t, 7, payload.PullRequest["number"])
	assert.Equal(t, forkHeadSHA, payload.PullRequest["head"].(map[string]any)["sha"])
}

// The wiring around the steps: the resolve step runs only on workflow_run
// and before "Determine stage", the payload and Finalize steps read the
// resolved PR, the review and retro groups fall back to its number, and
// the harness dispatch job (no CEL mapping for workflow_run) skips it.
func TestForkPRWorkflowRunWiring(t *testing.T) {
	content := loadRepoFile(".github/workflows/reusable-dispatch.yml")(t)
	var wf struct {
		Jobs map[string]struct {
			If          string            `yaml:"if"`
			Permissions map[string]string `yaml:"permissions"`
			Outputs     map[string]string `yaml:"outputs"`
			Concurrency struct {
				Group string `yaml:"group"`
			} `yaml:"concurrency"`
			Steps []struct {
				Name string            `yaml:"name"`
				ID   string            `yaml:"id"`
				If   string            `yaml:"if"`
				Env  map[string]string `yaml:"env"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(content, &wf))
	relay := wf.Jobs["pr-relay"]
	assert.Equal(t, map[string]string{"actions": "read", "contents": "read", "pull-requests": "read"}, relay.Permissions)
	assert.Contains(t, relay.If, "github.event.workflow_run.head_repository.id == github.repository_id")
	assert.Contains(t, relay.If, "github.event.workflow_run.path == '"+ForkPRStubPath+"'")
	for _, name := range []string{"route", "harness-dispatch"} {
		assert.Contains(t, wf.Jobs[name].If, "needs.pr-relay.outputs.event != ''", name)
	}
	route := wf.Jobs["route"]
	assert.Contains(t, route.If, "github.event.workflow_run.head_repository.id != github.repository_id")
	order := map[string]int{}
	for i, s := range route.Steps {
		order[s.ID] = i
		switch s.ID {
		case "fork-pr":
			assert.Equal(t, "github.event_name == 'workflow_run' && needs.pr-relay.outputs.event == ''", s.If)
			assert.Equal(t, "${{ github.token }}", s.Env["GH_TOKEN"], "the lookup uses the read-only workflow token")
			assert.Equal(t, ForkPRStubPath, s.Env["STUB_PATH"])
		case "route":
			assert.Contains(t, s.Env["CLOSED_PULL_REQUEST"], "(github.event_name == 'workflow_run' && steps.bash-route.outputs.event_action == 'closed')",
				"a closed fork PR fails closed on a CEL error like a closed pull_request")
		case "bash-route":
			assert.Equal(t, "${{ github.event.pull_request.draft && 'true' || 'false' }}", s.Env["PR_DRAFT"],
				"the direct draft flag reads the webhook pull request's draft state")
			assert.Equal(t, "${{ steps.fork-pr.outputs.draft }}", s.Env["FORK_PR_DRAFT"],
				"the fork draft flag reads the resolver's draft output")
			assert.Equal(t, "${{ github.actor }}", s.Env["EVENT_ACTOR"])
			assert.Equal(t, "${{ github.repository_owner }}", s.Env["ORG_NAME"])
			assert.Equal(t, "${{ vars.FULLSEND_APP_SET || 'fullsend-ai' }}", s.Env["FULLSEND_APP_SET"])
		case "review-cli-mode", "review-diff":
			assert.Equal(t, "steps.review-dedup-guard.outputs.allowed == 'true'", s.If, "step %q", s.Name)
			assert.Less(t, order["review-dedup-guard"], i, "step %q needs the dedup guard", s.Name)
			if s.ID == "review-diff" {
				assert.Equal(t, "${{ github.event.pull_request.number || needs.pr-relay.outputs.number || steps.fork-pr.outputs.number }}", s.Env["PR_NUMBER"])
			}
		case "payload":
			assert.Equal(t, "${{ steps.pr-head.outputs.pr_json || steps.fork-pr.outputs.pr_json }}", s.Env["PR_HEAD_JSON"])
		}
	}
	assert.Less(t, order["fork-pr"], order["bash-route"])
	assert.NotContains(t, route.Permissions, "actions", "the route job reads no Actions run history")

	// Direct and fork pushes deduplicate only after final routing.
	// An empty Bash route alone can still lead to a CEL review.
	forkSync := "(github.event_name == 'workflow_run' && steps.bash-route.outputs.event_action == 'synchronize')"
	var dedupSteps int
	for i, st := range route.Steps {
		if !strings.Contains(st.If, "inputs.event_action == 'synchronize'") {
			continue
		}
		dedupSteps++
		assert.Contains(t, st.If, forkSync, "step %q", st.Name)
		assert.Contains(t, st.If, "steps.route.outputs.stage == 'review'", "step %q", st.Name)
		assert.Less(t, order["route"], i, "step %q needs the final stage", st.Name)
		if pr, ok := st.Env["PR_NUMBER"]; ok {
			assert.Equal(t, "${{ github.event.pull_request.number || needs.pr-relay.outputs.number || steps.fork-pr.outputs.number }}", pr, "step %q", st.Name)
		}
	}
	assert.Equal(t, 8, dedupSteps)
	for _, s := range route.Steps {
		if strings.Contains(s.Name, "mint") || strings.Contains(s.Name, "Mint") {
			assert.Less(t, order["fork-pr"], order[s.ID], "the PR is resolved before any token mint")
		}
	}
	assert.Equal(t, "${{ needs.pr-relay.outputs.number || steps.fork-pr.outputs.number }}", route.Outputs["pr_number"])
	for _, job := range []string{"review", "fix", "retro"} {
		assert.Contains(t, wf.Jobs[job].Concurrency.Group,
			"${{ github.event.pull_request.number || github.event.issue.number || needs.route.outputs.pr_number }}", job)
	}
	assert.Contains(t, wf.Jobs["review"].Concurrency.Group, "fromJSON(needs.route.outputs.event_payload).pull_request.head.sha")
	assert.Contains(t, wf.Jobs["harness-run"].Concurrency.Group, "matrix.event_payload.pull_request.head.sha")
	assert.Contains(t, wf.Jobs["harness-dispatch"].If, "github.event_name != 'workflow_run'")
	assert.NotContains(t, wf.Jobs["harness-run"].If, "workflow_run", "a precomputed matrix may come from any event")
}

// Exercise the shell exactly where each dispatch path invokes the CLI.
// A missed override would feed a workflow_run "completed" event to the driver.
func TestPRRelayDispatchInputs(t *testing.T) {
	for _, tc := range []struct {
		job, step, kind, action string
	}{
		{"route", "Evaluate CEL route", "pull_request", "labeled"},
		{"harness-dispatch", "Run fullsend dispatch", "pull_request_review", "submitted"},
	} {
		t.Run(tc.job, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "fullsend")
			require.NoError(t, os.Mkdir(bin, 0o755))
			stub := `#!/usr/bin/env bash
set -eu
echo "$GITHUB_EVENT_NAME" > "$RUNNER_TEMP/event-name"
echo "$*" > "$RUNNER_TEMP/args"
cp "$GITHUB_EVENT_PATH" "$RUNNER_TEMP/input.json"
echo '{"decision":"run","include":[]}'
`
			require.NoError(t, os.WriteFile(filepath.Join(bin, "fullsend"), []byte(stub), 0o755))
			script := extractReusableDispatchStepScript(t, tc.job, tc.step)
			script = strings.ReplaceAll(script, "${{ steps.triggers.outputs.has_triggers }}", "true")
			body := mustJSON(t, map[string]any{
				"action": tc.action, "sender": map[string]string{"login": "writer"},
				"pull_request": map[string]int{"number": 7}, "label": map[string]string{"name": "ready-for-review"},
				"review": map[string]string{"state": "approved"},
			})
			cmd := exec.Command("bash", "-c", script)
			cmd.Dir = dir
			cmd.Env = []string{
				"PATH=" + bin + ":" + os.Getenv("PATH"), "RUNNER_TEMP=" + dir, "GITHUB_OUTPUT=" + filepath.Join(dir, "out"),
				"GITHUB_EVENT_PATH=/nonexistent/workflow_run.json", "GITHUB_EVENT_NAME=workflow_run",
				"EVENT_ACTION=completed", "ROUTE_AGENT=review", "ROUTED_ACTION=" + tc.action,
				"RELAY_KIND=" + tc.kind, "RELAY_EVENT=" + body,
			}
			log, err := cmd.CombinedOutput()
			require.NoError(t, err, string(log))
			read := func(name string) string {
				b, err := os.ReadFile(filepath.Join(dir, name))
				require.NoError(t, err)
				return strings.TrimSpace(string(b))
			}
			assert.Equal(t, tc.kind, read("event-name"))
			assert.Contains(t, read("args"), "--event-action "+tc.action)
			assert.JSONEq(t, body, read("input.json"))
		})
	}
}

func TestPRRelayEmulatorOverlay(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command("python3", "../../e2e/behaviour/github-emulator/pr-overlay.py", "fullsend-repo/templates", dir)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	var overlay struct{ Replace map[string]string }
	raw, err := os.ReadFile(filepath.Join(dir, "pr-overlay.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &overlay))
	load := func(template string) stubWorkflow {
		path, err := filepath.Abs(filepath.Join("fullsend-repo", template))
		require.NoError(t, err)
		raw, err := os.ReadFile(overlay.Replace[path])
		require.NoError(t, err)
		var wf stubWorkflow
		require.NoError(t, yaml.Unmarshal(raw, &wf))
		return wf
	}
	relay := load(ForkPRStubTemplate)
	assert.True(t, strings.HasPrefix(relay.Jobs["fork-pr"].If, "false &&"))
	shim := load("templates/shim-per-repo.yaml")
	for event, config := range relay.On {
		assert.Equal(t, config, shim.On[event], event)
	}
	assert.Contains(t, shim.Jobs["dispatch"].If, "github.event.pull_request.head.repo.id == github.repository_id")
	assert.Contains(t, shim.Jobs["dispatch"].If, "fullsend/scaffold-install")
}

func TestPRRelayBaseSelection(t *testing.T) {
	script := extractReusableDispatchStepScript(t, "pr-relay", "Verify PR selectors against GitHub")
	for _, tc := range []struct {
		branch, bases string
		allowed       bool
	}{
		{"main", "", true},
		{"release", "next\nrelease", true},
		{"release", "release-candidate", false},
		{"contributor", "", false},
	} {
		t.Run(tc.branch, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(dir, "pr-relay"), 0700))
			require.NoError(t, os.Mkdir(filepath.Join(dir, "fullsend"), 0700))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "pr-relay", "pr-event.json"), []byte("{}"), 0600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "fullsend", "fullsend"), []byte("#!/bin/sh\nprintf '%s\\n' \"$VERIFIED_EVENT\"\n"), 0700))
			event := `{"pull_request":{"number":7,"base":{"ref":"` + tc.branch + `","sha":"` + forkHeadSHA + `"}}}`
			output := filepath.Join(dir, "out")
			cmd := exec.Command("bash", "-c", script)
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "RUNNER_TEMP=" + dir, "GITHUB_OUTPUT=" + output, "VERIFIED_EVENT=" + event, "DEFAULT_BRANCH=main", "TRUSTED_BASES=" + tc.bases}
			log, err := cmd.CombinedOutput()
			if !tc.allowed {
				require.Error(t, err)
				require.Contains(t, string(log), "FULLSEND_TRUSTED_PR_BASES")
				require.NoFileExists(t, output)
				return
			}
			require.NoError(t, err, string(log))
			got, err := os.ReadFile(output)
			require.NoError(t, err)
			require.Contains(t, string(got), "base_sha="+forkHeadSHA+"\n")
		})
	}
}
