package scaffold

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// Verify the permissions and run the exact publisher with a recording client.
func TestReposDriftWorkflow(t *testing.T) {
	raw, err := os.ReadFile("../../.github/workflows/reusable-repos-drift.yml")
	require.NoError(t, err)
	var workflow struct {
		On          map[string]any
		Permissions map[string]string
		Concurrency struct {
			Group  string
			Cancel *bool `yaml:"cancel-in-progress"`
		}
		Jobs map[string]struct {
			If, Needs            string
			Permissions, Outputs map[string]string
			Steps                []struct {
				ID, Uses, Run, If string
				Dir               string `yaml:"working-directory"`
				Env, With         map[string]string
			}
		}
	}
	require.NoError(t, yaml.Unmarshal(raw, &workflow))
	require.Len(t, workflow.On, 1)
	require.Contains(t, workflow.On, "workflow_call")
	require.NotNil(t, workflow.Permissions)
	assert.Empty(t, workflow.Permissions)
	assert.Equal(t, "fullsend-repos-drift-${{ github.repository }}", workflow.Concurrency.Group)
	require.NotNil(t, workflow.Concurrency.Cancel)
	assert.False(t, *workflow.Concurrency.Cancel)

	require.Len(t, workflow.Jobs, 2)
	scan := workflow.Jobs["scan"]
	assert.Contains(t, scan.If, "github.event_name == 'schedule'")
	assert.Contains(t, scan.If, "github.event.repository.fork == false")
	assert.Contains(t, scan.If, "github.event.repository.default_branch")
	assert.Equal(t, map[string]string{"contents": "read", "id-token": "write"}, scan.Permissions)
	assert.Equal(t, map[string]string{"report": "${{ steps.status.outputs.report }}"}, scan.Outputs)
	require.Len(t, scan.Steps, 7)
	guard := scan.Steps[0]
	require.Empty(t, guard.If)
	require.Equal(t, map[string]string{
		"WORKFLOW_REPO": "${{ job.workflow_repository }}",
		"WORKFLOW_SHA":  "${{ job.workflow_sha }}",
	}, guard.Env)
	t.Run("upstream source before checkout", func(t *testing.T) {
		bash, err := exec.LookPath("bash")
		if err != nil {
			t.Skip("requires bash")
		}
		const upstream = "fullsend-ai/fullsend"
		sha := strings.Repeat("a", 40)
		for _, tc := range []struct {
			repo, ref string
			valid     bool
		}{
			{upstream, sha, true}, {"acme/vendored", sha, false},
			{"", sha, false}, {upstream, "", false}, {upstream, "main", false},
			{upstream, sha[:39], false}, {upstream, "g" + sha[1:], false},
		} {
			cmd := exec.Command(bash, "-c", guard.Run)
			cmd.Env = []string{"WORKFLOW_REPO=" + tc.repo, "WORKFLOW_SHA=" + tc.ref}
			out, err := cmd.CombinedOutput()
			if tc.valid {
				require.NoError(t, err, "%s", out)
			} else {
				require.Error(t, err, "unexpectedly accepted %s at %q", tc.repo, tc.ref)
				assert.Contains(t, string(out), "::error::")
			}
		}
	})
	for _, s := range scan.Steps {
		if s.Uses != "" && !strings.HasPrefix(s.Uses, "./") {
			assert.Regexp(t, "^actions/[^@]+@[a-f0-9]{40}$", s.Uses)
		}
		if s.ID != "status" {
			assert.NotContains(t, s.Env, "GH_TOKEN")
		}
	}
	source, target := scan.Steps[1], scan.Steps[4]
	assert.Equal(t, "fullsend-ai/fullsend", source.With["repository"])
	assert.Equal(t, "${{ job.workflow_sha }}", source.With["ref"])
	assert.Equal(t, "${{ github.sha }}", target.With["ref"])
	assert.Equal(t, "false", source.With["persist-credentials"])
	assert.Equal(t, "false", target.With["persist-credentials"])
	assert.NotEqual(t, source.With["path"], target.With["path"])
	build, token, status := scan.Steps[3], scan.Steps[5], scan.Steps[6]
	assert.Equal(t, source.With["path"], build.Dir)
	assert.Contains(t, build.Run, "git rev-parse HEAD")
	assert.Equal(t, "${{ job.workflow_sha }}", build.Env["WORKFLOW_SHA"])
	assert.Equal(t, "./"+source.With["path"]+"/.github/actions/mint-token", token.Uses)
	assert.Equal(t, "installer", token.With["role"])
	assert.Equal(t, "read", token.With["level"])
	assert.Equal(t, "${{ github.event.repository.name }}", token.With["repos"])
	assert.Equal(t, target.With["path"], status.Dir)
	assert.Equal(t, "${{ steps.installer.outputs.token }}", status.Env["GH_TOKEN"])

	job := workflow.Jobs["report"]
	assert.Equal(t, "scan", job.Needs)
	assert.Empty(t, job.If, "a failed or skipped scan must skip publication")
	assert.Equal(t, map[string]string{"issues": "write", "contents": "read"}, job.Permissions)
	require.Len(t, job.Steps, 1)
	step := job.Steps[0]
	assert.Regexp(t, "^actions/github-script@[a-f0-9]{40}$", step.Uses)
	assert.Equal(t, map[string]string{"DRIFT_REPORT": "${{ needs.scan.outputs.report }}"}, step.Env)
	require.Len(t, step.With, 1)
	script := step.With["script"]
	require.NotEmpty(t, script)
	require.NotContains(t, script, "${{")
	if testing.Short() {
		t.Skip("runs the publisher in a subprocess")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is required to exercise the drift publisher")
	}
	cmd := exec.Command(node, "--input-type=module", "-e", "async function publish(github, context, core, process) {\n"+script+"\n}\n"+driftChecks)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}

const driftChecks = `
import assert from 'node:assert/strict';
const repo = {owner: 'acme', repo: 'api'};
const context = {repo, sha: 'abc', payload: {repository: {default_branch: 'trunk'}}};
const counts = {version: 0, workflows: 0, settings: 0, owners: 0, other: 0};
const clean = {repository: 'acme/api', sha: 'abc', installed: true, counts};
const drift = {...clean, counts: {...counts, workflows: 2}};
const bot = {login: 'github-actions[bot]', type: 'Bot'};
const marker = '<!-- fullsend:repos-drift:v1 -->\n';
const prior = {number: 7, state: 'open', user: bot, body: marker+'old'};
const unrelated = [
  {...prior, number: 1, user: {login: 'someone', type: 'User'}},
  {...prior, number: 2, pull_request: {}},
  {...prior, number: 3, body: 'unrelated'},
  {...prior, number: 4, user: {login: 'someone[bot]', type: 'Bot'}},
];

async function run(report, issues = [], head = 'abc') {
  const writes = [], failures = [];
  const github = {
    rest: {
      issues: {
        listForRepo: 'list',
        create: async args => writes.push({create: true, ...args}),
        update: async args => writes.push({create: false, ...args}),
      },
      git: {getRef: async args => {
        assert.deepEqual(args, {...repo, ref: 'heads/trunk'});
        return {data: {object: {sha: head}}};
      }},
    },
    paginate: {iterator: async function* (api, args) {
      assert.equal(api, 'list');
      assert.deepEqual(args, {...repo, creator: bot.login, state: 'all', per_page: 100});
      yield {data: unrelated};
      yield {data: issues};
    }},
  };
  await publish(github, context, {setFailed: message => failures.push(message)}, {env: {
    DRIFT_REPORT: typeof report === 'string' ? report : JSON.stringify(report),
  }});
  return {writes, failures};
}
const nothing = {writes: [], failures: []};
assert.deepEqual(await run(clean), nothing);
const first = await run({...drift, detail: 'private', error: '@unexpected'});
assert.equal(first.failures.length, 0);
assert.equal(first.writes.length, 1);
const issue = first.writes[0];
assert.equal(issue.create, true);
assert.equal(issue.owner, repo.owner);
assert.equal(issue.repo, repo.repo);
assert.ok(issue.body.startsWith(marker));
assert.match(issue.body, /Workflows: 2/);
assert.match(issue.body, /fullsend repos status -f repos.yaml --repo acme\/api/);
assert.doesNotMatch(issue.body, /private|@unexpected/);
const open = {...prior, title: issue.title, body: issue.body};
assert.deepEqual(await run(drift, [open]), nothing);
const changed = await run({...clean, counts: {...counts, settings: 1}}, [open]);
assert.equal(changed.writes.length, 1);
assert.equal(changed.writes[0].issue_number, 7);
assert.match(changed.writes[0].body, /Settings and configuration: 1/);
assert.doesNotMatch(changed.writes[0].body, /Workflows: 2/);
const owners = await run({...clean, counts: {...counts, owners: 1}}, [open]);
assert.equal(owners.writes.length, 1);
assert.equal(owners.writes[0].issue_number, 7);
assert.match(owners.writes[0].body, /CODEOWNERS: 1/);
assert.doesNotMatch(owners.writes[0].body, /Workflows: 2|Other checks/);
const closed = {...open, state: 'closed'};
assert.deepEqual((await run(clean, [open])).writes,
  [{create: false, ...repo, issue_number: 7, state: 'closed', state_reason: 'completed'}]);
assert.deepEqual(await run(clean, [closed]), nothing);
const again = await run(drift, [closed]);
assert.equal(again.writes.length, 1);
assert.equal(again.writes[0].issue_number, 7);
assert.equal(again.writes[0].state, 'open');
assert.deepEqual(await run(drift, [{...closed, number: 9}, open]), nothing);
const missing = await run({...clean, installed: false});
assert.match(missing.writes[0].body, /not installed/);
for (const report of ['', 'not json', null, {}, {...clean, repository: 'other/repo'}, {...clean, sha: 'old'},
  {...clean, counts: {}}, {...clean, counts: {...counts, version: -1}}, {...clean, installed: 'true'},
  {...clean, counts: {...counts, unexpected: 1}}, {...clean, counts: {...counts, settings: 'private'}}]) {
  const bad = await run(report, [open]);
  assert.equal(bad.failures.length, 1);
  assert.deepEqual(bad.writes, []);
}
for (const [status, existing] of [[drift, []], [clean, [open]], [drift, [prior]]]) {
  const stale = await run(status, existing, 'newer');
  assert.equal(stale.failures.length, 1);
  assert.deepEqual(stale.writes, []);
}
`
