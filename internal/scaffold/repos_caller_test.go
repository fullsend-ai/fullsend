package scaffold

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

const callerCommit = "0123456789abcdef0123456789abcdef01234567"

var callerWorkflows = []string{
	".github/workflows/reusable-repos-plan.yml",
	".github/workflows/reusable-repos-preview.yml",
	".github/workflows/reusable-repos-apply.yml",
	".github/workflows/reusable-repos-drift.yml",
}

func TestReposCallerRequiresCompleteRevision(t *testing.T) {
	for _, ref := range []string{"", "main", "v1.2.3", callerCommit[:39], strings.ToUpper(callerCommit), "g" + callerCommit[1:]} {
		file, err := RenderReposCaller(ref, callerWorkflows)
		require.Error(t, err, "ref %q", ref)
		assert.Empty(t, file)
	}
	for i, missing := range callerWorkflows {
		paths := append([]string{}, callerWorkflows[:i]...)
		file, err := RenderReposCaller(callerCommit, append(paths, callerWorkflows[i+1:]...))
		require.ErrorContains(t, err, missing)
		assert.Empty(t, file)
	}
}

func TestReposCallerRoutes(t *testing.T) {
	file, err := RenderReposCaller(callerCommit, callerWorkflows)
	require.NoError(t, err)
	assert.Equal(t, ".github/workflows/fullsend-repos.yml", file.Path)
	assert.NotContains(t, PerRepoThinCallerPaths(), file.Path, "only render the repos caller after checking its pinned workflows")
	assert.Equal(t, "100644", file.Mode)
	assert.NotContains(t, string(file.Content), "__FULLSEND_AI_REF__")
	assert.Contains(t, string(file.Content), "# fullsend-component: repos")
	again, err := RenderReposCaller(callerCommit, callerWorkflows)
	require.NoError(t, err)
	assert.Equal(t, file, again)
	// An upgrade keeps the bootstrap path and changes only the three pins.
	nextCommit := strings.Repeat("a", 40)
	upgrade, err := RenderReposCaller(nextCommit, callerWorkflows)
	require.NoError(t, err)
	assert.Equal(t, file.Path, upgrade.Path)
	assert.Equal(t, 3, strings.Count(string(upgrade.Content), "@"+nextCommit))
	assert.Equal(t, strings.ReplaceAll(string(file.Content), callerCommit, nextCommit), string(upgrade.Content))

	var flow struct {
		On          map[string]any    `yaml:"on"`
		Permissions map[string]string `yaml:"permissions"`
		Jobs        map[string]struct {
			If          string            `yaml:"if"`
			Uses        string            `yaml:"uses"`
			Permissions map[string]string `yaml:"permissions"`
			Extra       map[string]any    `yaml:",inline"`
		} `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(file.Content, &flow))
	assert.Equal(t, map[string]any{
		"pull_request": map[string]any{"paths": []any{"repos.yaml"}},
		"push":         map[string]any{"branches": []any{"**"}, "paths": []any{"repos.yaml"}},
		"schedule":     []any{map[string]any{"cron": "23 5 * * *"}},
	}, flow.On)
	assert.Equal(t, map[string]string{}, flow.Permissions)
	require.Len(t, flow.Jobs, 3)
	for name, target := range map[string]string{"preview": "plan", "apply": "apply", "drift": "drift"} {
		job := flow.Jobs[name]
		assert.Equal(t, "fullsend-ai/fullsend/.github/workflows/reusable-repos-"+target+".yml@"+callerCommit, job.Uses)
		assert.Empty(t, job.Extra, "no secrets or caller-controlled inputs for %s", name)
		want := map[string]string{"contents": "read", "id-token": "write"}
		switch name {
		case "preview":
			want["pull-requests"] = "write"
		case "drift":
			want["issues"] = "write"
		}
		assert.Equal(t, want, job.Permissions)
	}

	// These guards use only equality, && and format. Run the expressions
	// from the rendered YAML with a non-main default branch.
	runReposCallerScript(t, `
import assert from 'node:assert/strict';
const format = (pattern, name) => pattern.replace('{0}', name);
function routes(github) {
  const jobs = [];
  if (`+flow.Jobs["preview"].If+`) jobs.push('preview');
  if (`+flow.Jobs["apply"].If+`) jobs.push('apply');
  if (`+flow.Jobs["drift"].If+`) jobs.push('drift');
  return jobs;
}
function check(event_name, expect, {ref = 'refs/heads/stable', fork = false,
                deleted = false, state = 'open', head = 'acme/api'} = {}) {
  const event = {repository: {default_branch: 'stable', fork}, deleted};
  if (event_name === 'pull_request') event.pull_request = {state, head: {repo: {full_name: head}}};
  assert.deepEqual(routes({event_name, ref, repository: 'acme/api', event}), expect);
}
check('pull_request', ['preview'], {ref: 'refs/pull/2/merge'});
check('pull_request', [], {head: 'other/api'});
check('pull_request', [], {state: 'closed'});
check('push', ['apply']);
check('push', [], {ref: 'refs/heads/topic'});
check('push', [], {ref: 'refs/tags/stable'});
check('push', [], {deleted: true});
check('push', [], {fork: true});
check('schedule', ['drift']);
check('schedule', [], {fork: true});
check('schedule', [], {ref: 'refs/heads/topic'});
check('workflow_dispatch', []);
check('pull_request_target', []);
`)
}

func runReposCallerScript(t *testing.T, script string) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is required to exercise the workflow script")
	}
	cmd := exec.Command(node, "--input-type=module", "-e", script)
	cmd.Dir = t.TempDir()
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}

func TestReposPlanWorkflow(t *testing.T) {
	contents, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "reusable-repos-plan.yml"))
	require.NoError(t, err)
	var flow struct {
		On          map[string]any    `yaml:"on"`
		Permissions map[string]string `yaml:"permissions"`
		Jobs        map[string]struct {
			If          string            `yaml:"if"`
			Needs       string            `yaml:"needs"`
			Uses        string            `yaml:"uses"`
			With        map[string]string `yaml:"with"`
			Outputs     map[string]string `yaml:"outputs"`
			Permissions map[string]string `yaml:"permissions"`
			Steps       []struct {
				ID               string            `yaml:"id"`
				WorkingDirectory string            `yaml:"working-directory"`
				If               string            `yaml:"if"`
				Shell            string            `yaml:"shell"`
				ContinueOnError  string            `yaml:"continue-on-error"`
				Uses             string            `yaml:"uses"`
				Run              string            `yaml:"run"`
				With             map[string]string `yaml:"with"`
				Env              map[string]string `yaml:"env"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(contents, &flow))
	assert.Equal(t, map[string]any{"workflow_call": nil}, flow.On)
	assert.Equal(t, map[string]string{}, flow.Permissions)
	require.Len(t, flow.Jobs, 2)
	plan, publish := flow.Jobs["plan"], flow.Jobs["publish"]
	assert.Equal(t, "github.event_name == 'pull_request' && github.event.pull_request.state == 'open' && "+
		"github.event.pull_request.head.repo.full_name == github.repository", plan.If)
	assert.Equal(t, map[string]string{"contents": "read", "pull-requests": "read", "id-token": "write"}, plan.Permissions)
	assert.Equal(t, map[string]string{
		"changed":          "${{ steps.manifest.outputs.changed == 'true' && steps.current.outputs.result != 'false' }}",
		"report":           "${{ steps.preview.outputs.report }}",
		"installer_access": "${{ steps.installer.outputs.token != '' && 'available' || 'unknown' }}",
	}, plan.Outputs)
	require.Len(t, plan.Steps, 9)
	guard := plan.Steps[0]
	assert.Empty(t, guard.If)
	assert.Empty(t, guard.ContinueOnError)
	assert.Equal(t, "bash", guard.Shell)
	assert.Equal(t, map[string]string{
		"CALLER_REF": "${{ github.workflow_ref }}",
		"CALLER_SHA": "${{ github.workflow_sha }}",
	}, guard.Env)
	require.NotEmpty(t, guard.Run)
	testReposCallerIdentity(t, guard.Run)
	for _, step := range plan.Steps[2:7] {
		assert.Equal(t, "steps.manifest.outputs.changed == 'true'", step.If)
	}
	reader, checkout, build := plan.Steps[1], plan.Steps[2], plan.Steps[4]
	assert.Regexp(t, "^actions/github-script@[a-f0-9]{40}$", reader.Uses)
	assert.Equal(t, "${{ job.workflow_repository }}", reader.Env["WORKFLOW_REPO"])
	assert.Equal(t, "${{ job.workflow_sha }}", reader.Env["WORKFLOW_SHA"])
	assert.Equal(t, "fullsend-ai/fullsend", checkout.With["repository"])
	assert.Equal(t, "${{ job.workflow_sha }}", checkout.With["ref"])
	assert.Equal(t, "false", checkout.With["persist-credentials"])
	assert.Equal(t, "${{ job.workflow_sha }}", build.Env["WORKFLOW_SHA"])
	assert.Contains(t, build.Run, `"$(git rev-parse HEAD)" == "$WORKFLOW_SHA"`)
	server, current, installer, preview := plan.Steps[5], plan.Steps[6], plan.Steps[7], plan.Steps[8]
	assert.Equal(t, "server", server.ID)
	assert.Equal(t, "fullsend", server.WorkingDirectory)
	assert.Equal(t, "go run -mod=readonly ./hack/check-repos-preview", server.Run)
	assert.Empty(t, server.ContinueOnError)
	assert.Empty(t, server.Env)
	assert.Equal(t, "current", current.ID)
	assert.Equal(t, reader.Uses, current.Uses)
	assert.Equal(t, "steps.server.outcome == 'success' && steps.current.outputs.result == 'true'", installer.If)
	assert.Equal(t, installer.If, preview.If)
	assert.Equal(t, "./fullsend/.github/actions/mint-token", installer.Uses)
	assert.Equal(t, map[string]string{
		"role": "installer", "level": "read", "repos": "${{ github.event.repository.name }}",
		"mint_url": "${{ vars.FULLSEND_MINT_URL }}",
	}, installer.With)
	assert.Equal(t, "./fullsend/.github/actions/repos-preview", preview.Uses)
	assert.Equal(t, map[string]string{"GH_TOKEN": "${{ steps.installer.outputs.token }}"}, preview.Env)
	assert.Equal(t, "plan", publish.Needs)
	assert.Equal(t, "${{ !cancelled() && needs.plan.outputs.changed == 'true' }}", publish.If)
	assert.Equal(t, map[string]string{"pull-requests": "write"}, publish.Permissions)
	assert.Equal(t, "./.github/workflows/reusable-repos-preview.yml", publish.Uses)
	assert.Equal(t, map[string]string{
		"report":           "${{ needs.plan.outputs.report }}",
		"installer_access": "${{ needs.plan.outputs.installer_access || 'unknown' }}",
	}, publish.With)
	assert.NotContains(t, string(contents), "secrets:")
	script := reader.With["script"]
	require.NotEmpty(t, script)
	assert.NotContains(t, script, "${{")
	require.NotEmpty(t, current.With["script"])
	assert.NotContains(t, current.With["script"], "${{")
	runReposCallerScript(t, "async function read(github, context, core, require, process) {\n"+script+"\n}\n"+
		"async function isCurrent(github, context) {\n"+current.With["script"]+"\n}\n"+manifestReaderChecks)
}

// Exercise the real first step in isolation. The PR uses its merge ref and
// commit. Push cases cover the same identity check for a default-branch
// push, independently of the plan job's PR-only event filter.
func testReposCallerIdentity(t *testing.T, script string) {
	t.Helper()
	const (
		pull   = "refs/pull/5/merge"
		push   = "refs/heads/stable"
		caller = "Acme/API/" + ReposCallerPath + "@"
	)
	for _, tc := range []struct {
		name, ref, workflowRef, workflowSHA string
		allow                               bool
	}{
		{"PR merge", pull, caller + pull, callerCommit, true},
		{"other workflow on same PR", pull, "acme/api/.github/workflows/other.yml@" + pull, callerCommit, false},
		{"stale PR workflow", pull, caller + pull, strings.Repeat("b", 40), false},
		{"managed push", push, caller + push, callerCommit, true},
		{"other workflow on same push", push, "acme/api/.github/workflows/other.yml@" + push, callerCommit, false},
		{"other repository", push, "acme/copy/" + ReposCallerPath + "@" + push, callerCommit, false},
		{"different path case", push, "acme/api/.github/workflows/Fullsend-repos.yml@" + push, callerCommit, false},
		{"different ref case", push, caller + "refs/heads/Stable", callerCommit, false},
		{"tag with branch name", push, caller + "refs/tags/stable", callerCommit, false},
		{"different commit", push, caller + push, strings.Repeat("a", 40), false},
		{"missing caller ref", push, "", callerCommit, false},
		{"missing caller SHA", pull, caller + pull, "", false},
		{"PR head instead of merge", pull, caller + "refs/heads/topic", callerCommit, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", script)
			cmd.Dir = t.TempDir()
			cmd.Env = []string{
				"GITHUB_REPOSITORY=acme/api", "GITHUB_REF=" + tc.ref, "GITHUB_SHA=" + callerCommit,
				"CALLER_REF=" + tc.workflowRef, "CALLER_SHA=" + tc.workflowSHA,
			}
			out, err := cmd.CombinedOutput()
			if tc.allow {
				require.NoError(t, err, "%s", out)
				return
			}
			require.Error(t, err)
			assert.Contains(t, string(out), "::error::Expected the managed repos caller")
		})
	}
}

// Exercise the actual reader against a recording GitHub client and filesystem.
const manifestReaderChecks = `
import assert from 'node:assert/strict';
const head = {sha: 'head', repo: {full_name: 'acme/api'}};
const context = {repo: {owner: 'acme', repo: 'api'}, payload: {pull_request: {number: 5, head}}};
async function afterBuild(latest, state = 'open') {
  const get = async options => {
    assert.deepEqual(options, {...context.repo, pull_number: 5});
    return {data: {state, head: latest}};
  };
  return isCurrent({rest: {pulls: {get}}}, context);
}
assert.equal(await afterBuild(head), true);
assert.equal(await afterBuild({...head, sha: 'new'}), false);
assert.equal(await afterBuild(head, 'closed'), false);
assert.equal(await afterBuild({...head, repo: {full_name: 'other/api'}}), false);
assert.equal(await afterBuild({...head, repo: null}), false);
const content = Buffer.from('version: 1');
async function run({latest = head, state = 'open', filename = 'repos.yaml', mode = '100644',
                    size = content.length, encoding = 'base64', workflowSHA = 'a'.repeat(40),
                    truncated = false, missing = false, upstream = 'fullsend-ai/fullsend'} = {}) {
  const calls = [];
  const pulls = {get: async () => ({data: {state, head: latest}}), listFiles: 'files'};
  const git = {
    getCommit: async ({commit_sha}) => {
      assert.equal(commit_sha, head.sha);
      return {data: {tree: {sha: 'root'}}};
    },
    getTree: async ({tree_sha}) => {
      assert.equal(tree_sha, 'root');
      return {data: {truncated, tree: missing ? [] : [{path: 'repos.yaml', type: 'blob', mode, size, sha: 'blob'}]}};
    },
    getBlob: async ({file_sha}) => {
      calls.push('blob');
      assert.equal(file_sha, 'blob');
      return {data: {encoding, content: content.toString('base64')}};
    },
  };
  const github = {rest: {pulls, git}, paginate: async () => [{filename}]};
  const core = {setFailed: () => calls.push('failed'), setOutput: (k, v) => calls.push(k + '=' + v)};
  const fs = {writeFileSync: (name, data, opts) => {
    assert.equal(name, 'repos.yaml');
    assert.equal(opts.flag, 'wx');
    assert.equal(data.toString(), 'version: 1');
    calls.push('write');
  }};
  await read(github, context, core, () => fs, {env: {WORKFLOW_REPO: upstream, WORKFLOW_SHA: workflowSHA}});
  return calls;
}
assert.deepEqual(await run(), ['changed=true', 'blob', 'write']);
assert.deepEqual(await run({upstream: 'acme/copy'}), ['failed']);
assert.deepEqual(await run({workflowSHA: 'main'}), ['failed']);
assert.deepEqual(await run({latest: {...head, sha: 'new'}}), []);
assert.deepEqual(await run({state: 'closed'}), []);
assert.deepEqual(await run({filename: 'nested/repos.yaml'}), []);
for (const options of [{mode: '120000'}, {truncated: true}, {missing: true},
                       {size: 0}, {size: null}, {size: 1024 * 1024 + 1}]) {
  assert.deepEqual(await run(options), ['changed=true', 'failed']);
}
assert.deepEqual(await run({size: content.length + 1}), ['changed=true', 'blob', 'failed']);
assert.deepEqual(await run({encoding: 'unknown'}), ['changed=true', 'blob', 'failed']);
`
