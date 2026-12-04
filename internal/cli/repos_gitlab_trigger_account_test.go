package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/gitlab"
	"github.com/fullsend-ai/fullsend/internal/repos"
	"github.com/fullsend-ai/fullsend/internal/scaffold"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// A client without the live GitLab API (the fake) has no trigger-account
// lifecycle: install neither fails nor reports anything.
func TestMaybeConvergeGitLabTriggerAccount_SkipsNonLiveClient(t *testing.T) {
	var buf bytes.Buffer
	err := maybeConvergeGitLabTriggerAccount(context.Background(), &reposInstallConfig{}, forge.NewFakeClient(), ui.New(&buf), "g", "p", true, false, nil)
	require.NoError(t, err)
	assert.Empty(t, buf.String())

	st := &repos.RepoStatus{Owner: "g", Repo: "p"}
	assert.False(t, appendGitLabTriggerAccountStatus(context.Background(), forge.NewFakeClient(), st))
	assert.Nil(t, st.GitLabTriggerAccount)
}

// gitlabDryRunServer answers the read-only requests a dry run makes: the
// project (default branch "main") and committed files (rootCI for the root
// .gitlab-ci.yml when non-empty; every other file is absent). Any other method
// fails the test, so the dry run makes no mutation. projectStatus overrides
// the project response status when non-zero.
func gitlabDryRunServer(t *testing.T, rootCI string, projectStatus int) forge.Client {
	t.Helper()
	s := newSATestServer(t)
	s.handle("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected request %s %s during a dry run", r.Method, r.URL.Path)
			http.Error(w, "unexpected", http.StatusInternalServerError)
			return
		}
		const proj = "/api/v4/projects/g%2Fp"
		p := r.URL.EscapedPath()
		switch {
		case p == proj && projectStatus != 0:
			w.WriteHeader(projectStatus)
			writeSAJSON(w, map[string]any{"message": "boom"})
		case p == proj:
			writeSAJSON(w, map[string]any{"id": 1, "path_with_namespace": "g/p", "default_branch": "main"})
		case p == proj+"/repository/files/.gitlab-ci.yml" && rootCI != "":
			writeSAJSON(w, map[string]any{"content": base64.StdEncoding.EncodeToString([]byte(rootCI)), "encoding": "base64"})
		case strings.HasPrefix(p, proj+"/repository/files/"):
			w.WriteHeader(http.StatusNotFound)
			writeSAJSON(w, map[string]any{"message": "404 File Not Found"})
		default:
			t.Errorf("unexpected request %s %s during a dry run", r.Method, p)
			http.Error(w, "unexpected", http.StatusInternalServerError)
		}
	})
	client := s.client("admin-token")
	var fc forge.Client = client
	_, isLive := fc.(*gitlab.LiveClient)
	require.True(t, isLive)
	return fc
}

// A dry run reports what would happen and only reads from GitLab. A project
// with no committed unrelated work prints no warning.
func TestMaybeConvergeGitLabTriggerAccount_DryRunMakesNoMutations(t *testing.T) {
	client := gitlabDryRunServer(t, "lint:\n  script: [./lint.sh]\n  rules:\n    - if: $CI_PIPELINE_SOURCE == \"merge_request_event\"\n", 0)
	var buf bytes.Buffer
	err := maybeConvergeGitLabTriggerAccount(context.Background(), &reposInstallConfig{dryRun: true}, client, ui.New(&buf), "g", "p", false, false, nil)
	require.NoError(t, err)
	assert.Contains(t, buf.String(), "Would converge the GitLab trigger account")
	assert.NotContains(t, buf.String(), "Unrelated CI work")
	assert.NotContains(t, buf.String(), "Could not verify")
}

// A dry run previews the unrelated-CI-work scan the real install runs
// (#10113): a committed root job guarded only by the default branch would run
// in the managed scheduled pipelines, so the preview warns and names it.
func TestMaybeConvergeGitLabTriggerAccount_DryRunReportsUnrelatedCIWork(t *testing.T) {
	client := gitlabDryRunServer(t, "deploy:\n  script: [./deploy.sh]\n  rules:\n    - if: $CI_COMMIT_BRANCH == $CI_DEFAULT_BRANCH\n", 0)
	var buf bytes.Buffer
	err := maybeConvergeGitLabTriggerAccount(context.Background(), &reposInstallConfig{dryRun: true}, client, ui.New(&buf), "g", "p", false, false, nil)
	require.NoError(t, err)
	out := buf.String()
	assert.Contains(t, out, "Would converge the GitLab trigger account")
	assert.Contains(t, out, "[g/p] Unrelated CI work would run in Fullsend pipelines on the protected default branch, including the managed polling schedules this install would run there")
	assert.Contains(t, out, "These findings would also defer trigger dispatch activation")
	assert.Contains(t, out, `the committed .gitlab-ci.yml has job "deploy"`)
	assert.Contains(t, out, "scheduled pipeline (source=schedule)")
}

// A dry run whose default branch cannot be read warns and still succeeds.
func TestMaybeConvergeGitLabTriggerAccount_DryRunRepoReadFailureWarns(t *testing.T) {
	client := gitlabDryRunServer(t, "", http.StatusForbidden)
	var buf bytes.Buffer
	err := maybeConvergeGitLabTriggerAccount(context.Background(), &reposInstallConfig{dryRun: true}, client, ui.New(&buf), "g", "p", false, false, nil)
	require.NoError(t, err)
	assert.Contains(t, buf.String(), "Would converge the GitLab trigger account")
	assert.Contains(t, buf.String(), "[g/p] Could not verify that unrelated CI jobs are excluded")
}

// --reactivate-schedules reaches the trigger account lifecycle only while the
// committed-template prerequisites convergeSchedules requires hold; a stale
// agent template keeps disabled schedules disabled during ownership
// reconciliation (#8508).
func TestGitLabReactivateSchedules_RequiresTemplateReadiness(t *testing.T) {
	const owner, repo = "g", "p"
	seed := func(t *testing.T) *forge.FakeClient {
		t.Helper()
		fc := forge.NewFakeClient()
		fc.Repos = append(fc.Repos, forge.Repository{FullName: owner + "/" + repo, DefaultBranch: "main"})
		fc.PipelineVarOverrideRoles[owner+"/"+repo] = forge.PipelineVarOverrideNoOneAllowed
		for _, path := range []string{".gitlab-ci.yml", ".gitlab/ci/fullsend-pipeline.yml", ".gitlab/ci/fullsend-agent.yml", ".gitlab/ci/fullsend-poll.yml"} {
			content, err := scaffold.GitLabPerRepoFile(path)
			require.NoError(t, err)
			fc.FileContents[owner+"/"+repo+"/"+path] = content
		}
		return fc
	}
	run := func(fc *forge.FakeClient, flag bool) (bool, string) {
		var out bytes.Buffer
		got := gitlabReactivateSchedules(context.Background(), &reposInstallConfig{reactivateSchedules: flag}, fc, ui.New(&out), owner, repo)
		return got, out.String()
	}

	got, out := run(seed(t), true)
	assert.True(t, got)
	assert.Empty(t, out)

	got, _ = run(seed(t), false)
	assert.False(t, got, "without the flag nothing is reactivated")

	stale := seed(t)
	key := owner + "/" + repo + "/.gitlab/ci/fullsend-agent.yml"
	stale.FileContents[key] = []byte(strings.ReplaceAll(string(stale.FileContents[key]), "event_payload_chunk_00", "event_payload_record"))
	got, out = run(stale, true)
	assert.False(t, got, "an unmerged agent template repair keeps disabled schedules disabled")
	assert.Contains(t, out, "Not reactivating disabled GitLab polling schedules")
}
