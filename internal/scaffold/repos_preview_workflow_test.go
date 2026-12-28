package scaffold

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// Run the actual github-script body with a recording client, without any
// credentials, checkouts or network access.
func TestReposPreviewWorkflow(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the preview workflow in a subprocess")
	}
	contents, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "reusable-repos-preview.yml"))
	require.NoError(t, err)
	var flow struct {
		On map[string]struct {
			Inputs map[string]struct {
				Type    string  `yaml:"type"`
				Default *string `yaml:"default"`
			} `yaml:"inputs"`
		} `yaml:"on"`
		Permissions map[string]string `yaml:"permissions"`
		Jobs        map[string]struct {
			If          string            `yaml:"if"`
			Permissions map[string]string `yaml:"permissions"`
			Concurrency struct {
				Group  string `yaml:"group"`
				Cancel *bool  `yaml:"cancel-in-progress"`
			} `yaml:"concurrency"`
			Steps []struct {
				Uses string            `yaml:"uses"`
				Env  map[string]string `yaml:"env"`
				With map[string]string `yaml:"with"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(contents, &flow))
	require.Len(t, flow.On, 1)
	require.Contains(t, flow.On, "workflow_call")
	inputs := flow.On["workflow_call"].Inputs
	for name, fallback := range map[string]string{"report": "", "installer_access": "unknown"} {
		assert.Equal(t, "string", inputs[name].Type)
		require.NotNil(t, inputs[name].Default)
		assert.Equal(t, fallback, *inputs[name].Default)
	}
	require.NotNil(t, flow.Permissions)
	assert.Empty(t, flow.Permissions)
	require.Len(t, flow.Jobs, 1)
	job := flow.Jobs["comment"]
	assert.Equal(t, "fullsend-repos-preview-${{ github.repository }}-${{ github.event.pull_request.number }}", job.Concurrency.Group)
	require.NotNil(t, job.Concurrency.Cancel)
	assert.False(t, *job.Concurrency.Cancel)
	assert.Contains(t, job.If, "github.event_name == 'pull_request'")
	assert.Contains(t, job.If, "github.event.pull_request.head.repo.full_name == github.repository")
	assert.Equal(t, map[string]string{"pull-requests": "write"}, job.Permissions)
	require.Len(t, job.Steps, 1)
	step := job.Steps[0]
	assert.Regexp(t, "^actions/github-script@[a-f0-9]{40}$", step.Uses)
	assert.Equal(t, "${{ inputs.report }}", step.Env["PREVIEW_REPORT"])
	assert.Equal(t, "${{ inputs.installer_access }}", step.Env["INSTALLER_ACCESS"])
	script := step.With["script"]
	require.NotEmpty(t, script)
	assert.NotContains(t, script, "${{")
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is required to run the preview publisher")
	}
	cmd := exec.Command(node, "--input-type=module", "-e", "async function publish(github, context, core, process) {\n"+script+"\n}\n"+previewChecks)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}

const previewChecks = `
import assert from 'node:assert/strict';
const repo = { owner: 'acme', repo: 'api' };
const head = { sha: 'abcdef1', repo: { full_name: 'acme/api' } };
const context = { repo, payload: { pull_request: { number: 7, head } } };
const row = {
  owner: 'acme', name: 'api', forge: 'github', outcome: 'updated',
  actions: [
    { component: 'workflow', action: 'update', detail: 'private', new: 'private' },
    { component: 'var:ENV', action: 'none' },
  ],
};
const plan = { schema_version: 1, dry_run: true, success: true, repos: [row] };
const bot = { type: 'Bot', login: 'github-actions[bot]' };
async function run({report = plan, access = 'available', comments = [], file = {filename:'repos.yaml'}, latest = head, state = 'open', afterWrite = latest} = {}) {
  const writes = [];
  const failures = [];
  const pulls = {listFiles: 'files', get: async () => ({data:{state, head: writes.length ? afterWrite : latest}})};
  const issues = {
    listComments: 'comments',
    createComment: async arg => {
      writes.push({create:true,...arg});
      return {data:{id:42}};
    },
    updateComment: async arg => {
      writes.push({create:false,...arg});
      return {data:{id:arg.comment_id}};
    },
  };
  const github = {rest:{pulls, issues}, paginate: async call => call === 'files' ?
    [file] : comments};
  await publish(github,context,{setFailed: msg=>failures.push(msg)},{env:{
    PREVIEW_REPORT: typeof report === 'string' ? report : JSON.stringify(report),
    INSTALLER_ACCESS: access,
  }});
  return {writes,failures};
}
const first = await run();
assert.equal(first.writes.length,1);
assert.equal(first.failures.length,0);
const comment = first.writes[0];
assert.equal(comment.issue_number,7);
assert.equal(comment.create,true);
assert.match(comment.body,/update .workflow/);
assert.doesNotMatch(comment.body,/private|var:ENV/);
for (const action of ['add', 'update', 'none']) {
  const actions = [{component: 'code-owners', action, detail: 'private owner'}];
  const preview = await run({report: {...plan, repos: [{...row, actions}]}});
  assert.equal(preview.failures.length, 0);
  assert.equal(preview.writes.length, 1);
  const body = preview.writes[0].body;
  assert.doesNotMatch(body, /private owner/);
  if (action === 'none') assert.doesNotMatch(body, /code-owners/);
  else assert.ok(body.includes(action + ' \x60code-owners\x60'));
}
const prior = {id:12,user:bot,body:comment.body};
assert.equal((await run({comments:[prior]})).writes.length,0);
assert.equal((await run({file:{filename:'README.md'}})).writes.length,0);
assert.equal((await run({file:{filename:'moved.yaml',previous_filename:'repos.yaml'}})).writes.length,1);
assert.equal((await run({state:'closed'})).writes.length,0);
const crowded = [
  ...Array.from({length:81}, (_,i)=>({component:'workflow-'+i,action:'add'})),
  ...Array.from({length:31}, (_,i)=>({component:'missing-secret:FULLSEND_KEY_'+i,action:'error'})),
];
const clipped = await run({report:{...plan,repos:[{...row,actions:crowded}]}});
const clippedBody = clipped.writes[0].body;
assert.match(clippedBody,/workflow-79/);
assert.match(clippedBody,/FULLSEND_KEY_29/);
assert.doesNotMatch(clippedBody,/workflow-80|FULLSEND_KEY_30/);
assert.match(clippedBody,/More changes/);
assert.match(clippedBody,/More prerequisites/);
assert.equal((await run({latest:{...head,sha:'new'}})).writes.length,0);
assert.equal((await run({latest:{...head,repo:{full_name:'other/api'}}})).writes.length,0);
for (const comments of [[], [{...prior, body:prior.body + ' old'}]]) {
  const stale = await run({comments, afterWrite:{...head,sha:'new'}});
  assert.equal(stale.writes.length,2);
  const notice = stale.writes[1];
  assert.equal(notice.comment_id,comments.length ? prior.id : 42);
  assert.match(notice.body,/^<!-- fullsend:repos-preview:v1 -->\n/);
  assert.match(notice.body,/preview is outdated/);
  assert.doesNotMatch(notice.body,/Planned changes|Would update/);
}
const current = await run({report:{...plan,repos:[{...row,outcome:'already-current',actions:[
  {component:'prerequisite:cli-version',action:'pending'},
]}]}});
assert.equal(current.failures.length,0);
assert.match(current.writes[0].body,/No repository changes detected/);
assert.match(current.writes[0].body,/Upgrade the CLI/);
assert.doesNotMatch(current.writes[0].body,/Planned changes/);
const unknown = await run({report:{...plan,repos:[{...row,outcome:'already-current',actions:[
  {component:'prerequisite:cli-version-unknown',action:'pending'},
]}]}});
assert.equal(unknown.failures.length,0);
assert.match(unknown.writes[0].body,/Could not verify the CLI version/);
assert.doesNotMatch(unknown.writes[0].body,/Planned changes|Upgrade the CLI/);
const spoof = {...prior,id:5,user:{login:'author',type:'User'}};
const failed = {...plan,success:false,repos:[{...row,outcome:'failed',error:'private',actions:[
  {component:'missing-secret:FULLSEND_OPENAI_API_KEY',action:'error'},
  {component:'prerequisite:cli-version',action:'pending'},
  {component:'@unexpected/mention',action:'add'},
]}]};
const update = await run({comments:[spoof,prior],report:failed,access:'missing'});
assert.equal(update.writes.length,1);
assert.equal(update.writes[0].comment_id,12);
assert.equal(update.failures.length,1);
assert.match(update.writes[0].body,/FULLSEND_OPENAI_API_KEY/);
assert.match(update.writes[0].body,/older than/);
assert.match(update.writes[0].body,/grant it access/);
assert.match(update.writes[0].body,/Review the dry-run job for additional findings/);
assert.doesNotMatch(update.writes[0].body,/private|@unexpected/);
for (const [report, expected] of [
  ['', /No dry-run report was received/],
  [{...plan,success:false,error:'private',repos:[]}, /Planning failed before/],
  ['invalid', /No usable dry-run report/],
]) {
  const failedPlan = await run({report});
  assert.equal(failedPlan.failures.length,1);
  assert.match(failedPlan.writes[0].body,expected);
  assert.match(failedPlan.writes[0].body,/fullsend repos install --dry-run -f repos.yaml acme\/api/);
  assert.doesNotMatch(failedPlan.writes[0].body,/private|Planned changes/);
}
for (const report of ['invalid', {...plan,dry_run:false}, {...plan,schema_version:2},
    {...plan,repos:[]}, {...plan,repos:[row,row]}, {...plan,repos:[{...row,owner:'elsewhere'}]}]) {
  const result = await run({report,access:'unknown'});
  assert.equal(result.failures.length,1);
  assert.match(result.writes[0].body,/No usable dry-run/);
  assert.match(result.writes[0].body,/inconclusive/);
  assert.doesNotMatch(result.writes[0].body,/Planned changes|elsewhere/);
}
`

func TestReposPreviewPlan(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the preview plan in a subprocess")
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "actions", "repos-preview", "action.yml"))
	require.NoError(t, err)
	var action struct {
		Outputs map[string]struct {
			Value string `yaml:"value"`
		} `yaml:"outputs"`
		Runs struct {
			Steps []struct {
				ID  string `yaml:"id"`
				If  string `yaml:"if"`
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"runs"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &action))
	require.Len(t, action.Runs.Steps, 1)
	step := action.Runs.Steps[0]
	assert.Equal(t, "plan", step.ID)
	assert.Equal(t, "${{ steps.plan.outputs.report }}", action.Outputs["report"].Value)
	assert.Contains(t, step.If, "github.event_name == 'pull_request'")
	assert.Contains(t, step.If, "github.event.pull_request.head.repo.full_name == github.repository")
	for _, tool := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is required for the planning action", tool)
		}
	}
	dir := t.TempDir()
	manifest := filepath.Join(dir, "repos.yaml")
	output := filepath.Join(dir, "output")
	// Emulate the CLI on PATH, including a failing dry run with a usable report.
	const cli = `#!/usr/bin/env bash
set -eu
[[ "$*" == "repos install --dry-run --json -f repos.yaml acme/api" ]] || exit 99
echo 'private error text' >&2
echo "$FIXTURE"
exit "$STATUS"
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "fullsend"), []byte(cli), 0o700))
	for _, tc := range []struct {
		name, fixture, status string
		wantReport            bool
	}{
		{"success", `{"schema_version":1,"dry_run":true,"success":true,"repos":[{"forge":"github","owner":"acme","name":"api","outcome":"updated","actions":[{"component":"workflow","action":"update","new":"private"},{"component":"code-owners","action":"add","detail":"private owner"}],"manifest_edits":[{"value":"private"}]}]}`, "0", true},
		{"failed", `{"schema_version":1,"dry_run":true,"success":false,"error":"private","repos":[]}`, "7", true},
		{"missing token", "private", "1", false},
		{"missing repository", "private", "1", false},
		{"missing manifest", "private", "1", false},
		{"symlink", "private", "1", false},
		{"oversized", `{"schema_version":1,"dry_run":true,"success":true,"repos":[{"name":"` + strings.Repeat("x", 60001) + `"}]}`, "1", false},
		{"invalid", "private", "1", false},
		{"multiple documents", "{} {}", "1", false},
		{"live install", `{"schema_version":1,"dry_run":false,"success":true,"repos":[]}`, "1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			switch tc.name {
			case "missing manifest":
				require.NoFileExists(t, manifest)
			case "symlink":
				require.NoError(t, os.Symlink(filepath.Join(dir, "fullsend"), manifest))
			default:
				require.NoError(t, os.WriteFile(manifest, []byte("version: 1"), 0o600))
			}
			if tc.name != "missing manifest" {
				t.Cleanup(func() { require.NoError(t, os.Remove(manifest)) })
			}
			require.NoError(t, os.WriteFile(output, nil, 0o600))
			cmd := exec.Command("bash", "-c", step.Run)
			cmd.Dir = dir
			cmd.Env = []string{"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"), "GITHUB_OUTPUT=" + output, "FIXTURE=" + tc.fixture, "STATUS=" + tc.status}
			if tc.name != "missing token" {
				cmd.Env = append(cmd.Env, "GH_TOKEN=test")
			}
			if tc.name != "missing repository" {
				cmd.Env = append(cmd.Env, "GITHUB_REPOSITORY=acme/api")
			}
			logs, err := cmd.CombinedOutput()
			switch tc.name {
			case "missing token":
				assert.Contains(t, string(logs), "Supply the short-lived installer read token")
			case "missing repository":
				assert.Contains(t, string(logs), "Missing calling repository")
			case "missing manifest", "symlink":
				assert.Contains(t, string(logs), "Expected a regular repos.yaml")
			case "oversized":
				assert.Contains(t, string(logs), "too large")
			}
			if tc.status == "0" {
				require.NoError(t, err, "%s", logs)
			} else {
				require.Error(t, err)
				assert.Equal(t, "exit status "+tc.status, err.Error())
			}
			result, readErr := os.ReadFile(output)
			require.NoError(t, readErr)
			assert.NotContains(t, string(result)+string(logs), "private")
			if tc.wantReport {
				require.Regexp(t, "^report=.+\\n$", string(result))
				assert.True(t, json.Valid(result[len("report="):]))
				if tc.status == "0" {
					assert.Contains(t, string(result), `"component":"workflow"`)
					assert.Contains(t, string(result), `"component":"code-owners","action":"add"`)
				}
			} else {
				assert.Empty(t, result)
			}
		})
	}
}
