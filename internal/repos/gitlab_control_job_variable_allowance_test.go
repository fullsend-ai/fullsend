package repos

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// controlJobGitStrategyLine is the line the next release's templates add to
// the managed control jobs' own variables (#10283).
const controlJobGitStrategyLine = "    GIT_STRATEGY: empty\n"

// controlJobDepthLine is the last line of the shipped control jobs' own
// variables: mapping; the tests insert new entries after it.
const controlJobDepthLine = "    GIT_DEPTH: \"1\"\n"

// setControlJobVariables inserts lines after GIT_DEPTH in the committed
// template at path, which must contain GIT_DEPTH exactly once.
func setControlJobVariables(t *testing.T, files map[string][]byte, prefix, path, lines string) {
	t.Helper()
	key := prefix + path
	content := string(files[key])
	require.Equal(t, 1, strings.Count(content, controlJobDepthLine), path)
	files[key] = []byte(strings.Replace(content, controlJobDepthLine, controlJobDepthLine+lines, 1))
}

// appendCommitted appends YAML to the committed file at path.
func appendCommitted(files map[string][]byte, prefix, path, extra string) {
	files[prefix+path] = append(files[prefix+path], []byte(extra)...)
}

// The shipped poll and dispatcher templates with GIT_STRATEGY: empty in the
// managed job's own variables pass the dispatch gate's unrelated-work scans,
// both with and without the agent child sources, and the webhook fast path's
// extra-work check.
func TestControlJobGitStrategyEmpty_ShippedTemplatesPass(t *testing.T) {
	for name, lines := range map[string]string{
		"plain":         controlJobGitStrategyLine,
		"double-quoted": "    GIT_STRATEGY: \"empty\"\n",
		"single-quoted": "    GIT_STRATEGY: 'empty'\n",
	} {
		t.Run(name, func(t *testing.T) {
			e := readyTriggerDispatchEnv(t)
			commitShippedScaffold(t, e)
			prefix := trigOwner + "/" + trigRepo + "/"
			setControlJobVariables(t, e.state.FileContents, prefix, fullsendPollTemplatePath, lines)
			setControlJobVariables(t, e.state.FileContents, prefix, fullsendDispatcherTemplatePath, lines)

			problems, err := GitLabDispatchExtraWorkProblems(context.Background(), e.state, trigOwner, trigRepo, trigBranch)
			require.NoError(t, err)
			assert.Empty(t, problems)

			problems, err = gitlabExtraWorkProblems(context.Background(), e.state, trigOwner, trigRepo, trigBranch, false)
			require.NoError(t, err)
			assert.Empty(t, problems)

			fastPath, err := gitlabTriggerExtraWorkProblem(context.Background(), e.state, trigOwner, trigRepo, trigBranch)
			require.NoError(t, err)
			assert.Empty(t, fastPath)
		})
	}
}

// The webhook fast path is provisioned with the next release's control job
// templates.
func TestControlJobGitStrategyEmpty_WebhookFastPathProvisions(t *testing.T) {
	c := newWebhookFake()
	forbidInheritedScopes(c)
	prefix := webhookTestOwner + "/" + webhookTestRepo + "/"
	setControlJobVariables(t, c.FileContents, prefix, fullsendPollTemplatePath, controlJobGitStrategyLine)
	setControlJobVariables(t, c.FileContents, prefix, fullsendDispatcherTemplatePath, controlJobGitStrategyLine)

	res := ensureWebhook(t, c, false, false)

	assert.NotEqual(t, "deferred", res.Action, res.Details)
	assert.NotEmpty(t, c.CreatedTriggerTokens)
}

// Every other value, shape, key or location of a checkout control in the
// committed files is still rejected.
func TestControlJobGitStrategyEmpty_RejectedInCommittedFiles(t *testing.T) {
	type edit struct {
		path   string
		insert string // inserted after GIT_DEPTH in the managed job's variables
		append string // appended to the file
	}
	pollAndDispatcher := func(insert string) []edit {
		return []edit{{path: fullsendPollTemplatePath, insert: insert}, {path: fullsendDispatcherTemplatePath, insert: insert}}
	}
	cases := map[string]struct {
		edits     []edit
		want      string
		agentOnly bool // reported only when the agent child sources are scanned
	}{
		"value none":   {edits: pollAndDispatcher("    GIT_STRATEGY: none\n"), want: "predefined-variable override prevents trigger isolation: GIT_STRATEGY"},
		"value fetch":  {edits: pollAndDispatcher("    GIT_STRATEGY: fetch\n"), want: "GIT_STRATEGY"},
		"value clone":  {edits: pollAndDispatcher("    GIT_STRATEGY: clone\n"), want: "GIT_STRATEGY"},
		"empty string": {edits: pollAndDispatcher("    GIT_STRATEGY: \"\"\n"), want: "GIT_STRATEGY"},
		"value form":   {edits: pollAndDispatcher("    GIT_STRATEGY: {value: empty}\n"), want: "GIT_STRATEGY"},
		"core tag":     {edits: pollAndDispatcher("    GIT_STRATEGY: !!str empty\n"), want: "GIT_STRATEGY"},
		"custom tag":   {edits: pollAndDispatcher("    GIT_STRATEGY: !custom empty\n"), want: "GIT_STRATEGY"},
		"anchored":     {edits: pollAndDispatcher("    GIT_STRATEGY: &e empty\n"), want: "GIT_STRATEGY"},
		"GIT_CHECKOUT alongside": {
			edits: pollAndDispatcher(controlJobGitStrategyLine + "    GIT_CHECKOUT: \"false\"\n"),
			want:  "predefined-variable override prevents trigger isolation: GIT_CHECKOUT",
		},
		"GIT_CLEAN_FLAGS alongside": {
			edits: pollAndDispatcher(controlJobGitStrategyLine + "    GIT_CLEAN_FLAGS: none\n"),
			want:  "predefined-variable override prevents trigger isolation: GIT_CLEAN_FLAGS",
		},
		"hidden job in the dispatcher template": {
			edits: []edit{{path: fullsendDispatcherTemplatePath, append: "\n.ctl:\n  variables:\n    GIT_STRATEGY: empty\n"}},
			want:  "GIT_STRATEGY",
		},
		"global variables in the dispatcher template": {
			edits: []edit{{path: fullsendDispatcherTemplatePath, append: "\nvariables:\n  GIT_STRATEGY: empty\n"}},
			want:  "GIT_STRATEGY",
		},
		"default variables in the dispatcher template": {
			edits: []edit{{path: fullsendDispatcherTemplatePath, append: "\ndefault:\n  variables:\n    GIT_STRATEGY: empty\n"}},
			want:  "GIT_STRATEGY",
		},
		"global variables in the poll template": {
			edits:     []edit{{path: fullsendPollTemplatePath, append: "\nvariables:\n  GIT_STRATEGY: empty\n"}},
			want:      "GIT_STRATEGY",
			agentOnly: true,
		},
		"rules variables in the poll job": {want: "GIT_STRATEGY", agentOnly: true},
		"dispatcher job name in .gitlab-ci.yml": {
			edits: []edit{{path: ".gitlab-ci.yml", append: "\n\"fullsend webhook dispatcher\":\n  variables:\n    GIT_STRATEGY: empty\n"}},
			want:  "the committed .gitlab-ci.yml: predefined-variable override prevents trigger isolation: GIT_STRATEGY",
		},
		"dispatcher job name in the wrapper": {
			edits: []edit{{path: fullsendPipelineInclude, append: "\n\"fullsend webhook dispatcher\":\n  variables:\n    GIT_STRATEGY: empty\n"}},
			want:  "the committed " + fullsendPipelineInclude + ": predefined-variable override prevents trigger isolation: GIT_STRATEGY",
		},
		"poll job name in .gitlab-ci.yml": {
			edits: []edit{{path: ".gitlab-ci.yml", append: "\n\"" + fullsendPollJobName + "\":\n  variables:\n    GIT_STRATEGY: empty\n"}},
			want:  "the committed .gitlab-ci.yml",
		},
		"agent template": {
			edits:     []edit{{path: fullsendAgentTemplatePath, append: "\n\"fullsend webhook dispatcher\":\n  variables:\n    GIT_STRATEGY: empty\n"}},
			want:      "the committed " + fullsendAgentTemplatePath + ": predefined-variable override prevents trigger isolation: GIT_STRATEGY",
			agentOnly: true,
		},
		// Without the anchor check, the walker would skip the alias as
		// already seen and the hidden job would inherit the admitted entry.
		"anchored job reused by a hidden job": {want: "GIT_STRATEGY"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := readyTriggerDispatchEnv(t)
			commitShippedScaffold(t, e)
			prefix := trigOwner + "/" + trigRepo + "/"
			files := e.state.FileContents
			switch name {
			case "rules variables in the poll job":
				key := prefix + fullsendPollTemplatePath
				rule := "        FULLSEND_POLL_MODE: \"slash\"\n"
				require.Contains(t, string(files[key]), rule)
				files[key] = []byte(strings.Replace(string(files[key]), rule, rule+"        GIT_STRATEGY: empty\n", 1))
			case "anchored job reused by a hidden job":
				key := prefix + fullsendDispatcherTemplatePath
				files[key] = []byte(strings.Replace(string(files[key]), "\"fullsend webhook dispatcher\":\n", "\"fullsend webhook dispatcher\": &ctljob\n", 1))
				require.Contains(t, string(files[key]), "&ctljob")
				setControlJobVariables(t, files, prefix, fullsendDispatcherTemplatePath, controlJobGitStrategyLine)
				appendCommitted(files, prefix, fullsendDispatcherTemplatePath, "\n.copy: *ctljob\n")
			}
			for _, ed := range tc.edits {
				if ed.insert != "" {
					setControlJobVariables(t, files, prefix, ed.path, ed.insert)
				}
				if ed.append != "" {
					appendCommitted(files, prefix, ed.path, ed.append)
				}
			}

			problem, err := gitlabDispatchExtraWorkProblem(context.Background(), e.state, trigOwner, trigRepo, trigBranch)
			require.NoError(t, err)
			assert.Contains(t, problem, tc.want)

			fastPath, err := gitlabTriggerExtraWorkProblem(context.Background(), e.state, trigOwner, trigRepo, trigBranch)
			require.NoError(t, err)
			if tc.agentOnly {
				return
			}
			assert.Contains(t, fastPath, tc.want)
		})
	}
}

func TestControlJobVariableAllowancesFor(t *testing.T) {
	poll := controlJobVariableAllowancesFor(fullsendPollTemplatePath)
	require.Len(t, poll, 1)
	assert.Equal(t, gitlabJobVariableAllowance{file: fullsendPollTemplatePath, job: fullsendPollJobName, key: "GIT_STRATEGY", value: "empty"}, poll[0])
	dispatcher := controlJobVariableAllowancesFor(fullsendDispatcherTemplatePath)
	require.Len(t, dispatcher, 1)
	assert.Equal(t, gitlabDispatcherJobName, dispatcher[0].job)
	for _, path := range []string{".gitlab-ci.yml", fullsendPipelineInclude, fullsendAgentTemplatePath} {
		assert.Nil(t, controlJobVariableAllowancesFor(path), path)
	}
}

// The matcher admits only the exact shape; everything else stays a
// predefined-variable override.
func TestTriggerVariableOverrideProblem_JobVariableAllowance(t *testing.T) {
	allow := []gitlabJobVariableAllowance{{file: "f", job: "ctl", key: "GIT_STRATEGY", value: "empty"}}
	env := map[string]*string{"GIT_STRATEGY": nil, "GIT_CHECKOUT": nil, "GIT_CLEAN_FLAGS": nil}
	const job = "ctl:\n  script: [x]\n  variables:\n"
	cases := map[string]struct {
		doc  string
		want string // "" means admitted
	}{
		"plain":                  {doc: job + "    GIT_STRATEGY: empty\n"},
		"double-quoted value":    {doc: job + "    GIT_STRATEGY: \"empty\"\n"},
		"single-quoted value":    {doc: job + "    GIT_STRATEGY: 'empty'\n"},
		"quoted job key":         {doc: "\"ctl\":\n  variables:\n    GIT_STRATEGY: empty\n"},
		"unrelated variable too": {doc: job + "    GIT_STRATEGY: empty\n    OTHER: x\n"},
		"value none":             {doc: job + "    GIT_STRATEGY: none\n", want: "GIT_STRATEGY"},
		"value fetch":            {doc: job + "    GIT_STRATEGY: fetch\n", want: "GIT_STRATEGY"},
		"value clone":            {doc: job + "    GIT_STRATEGY: clone\n", want: "GIT_STRATEGY"},
		"empty string":           {doc: job + "    GIT_STRATEGY: \"\"\n", want: "GIT_STRATEGY"},
		"null value":             {doc: job + "    GIT_STRATEGY:\n", want: "GIT_STRATEGY"},
		"value form":             {doc: job + "    GIT_STRATEGY: {value: empty}\n", want: "GIT_STRATEGY"},
		"block scalar":           {doc: job + "    GIT_STRATEGY: |-\n      empty\n", want: "GIT_STRATEGY"},
		"core-tagged value":      {doc: job + "    GIT_STRATEGY: !!str empty\n", want: "GIT_STRATEGY"},
		"custom-tagged value":    {doc: job + "    GIT_STRATEGY: !custom empty\n", want: "GIT_STRATEGY"},
		"quoted key":             {doc: job + "    \"GIT_STRATEGY\": empty\n", want: "GIT_STRATEGY"},
		"tagged key":             {doc: job + "    !!str GIT_STRATEGY: empty\n", want: "GIT_STRATEGY"},
		"GIT_CHECKOUT alongside": {doc: job + "    GIT_STRATEGY: empty\n    GIT_CHECKOUT: \"false\"\n", want: "GIT_CHECKOUT"},
		"GIT_CLEAN_FLAGS alongside": {
			doc: job + "    GIT_CLEAN_FLAGS: none\n    GIT_STRATEGY: empty\n", want: "GIT_CLEAN_FLAGS",
		},
		"other job":      {doc: "other:\n  variables:\n    GIT_STRATEGY: empty\n", want: "GIT_STRATEGY"},
		"hidden job":     {doc: ".ctl:\n  variables:\n    GIT_STRATEGY: empty\n", want: "GIT_STRATEGY"},
		"global":         {doc: "variables:\n  GIT_STRATEGY: empty\nctl:\n  script: [x]\n", want: "GIT_STRATEGY"},
		"default":        {doc: "default:\n  variables:\n    GIT_STRATEGY: empty\n", want: "GIT_STRATEGY"},
		"workflow rules": {doc: "workflow:\n  rules:\n    - variables:\n        GIT_STRATEGY: empty\n", want: "GIT_STRATEGY"},
		"job rules":      {doc: "ctl:\n  rules:\n    - variables:\n        GIT_STRATEGY: empty\n", want: "GIT_STRATEGY"},
		"nested mapping": {doc: "ctl:\n  nested:\n    variables:\n      GIT_STRATEGY: empty\n", want: "GIT_STRATEGY"},
		"anchored value": {doc: job + "    GIT_STRATEGY: &e empty\n", want: "GIT_STRATEGY"},
		"anchored key":   {doc: job + "    &k GIT_STRATEGY: empty\n", want: "GIT_STRATEGY"},
		// The walker already fails closed on an aliased variables: value.
		"anchored variables reused globally": {
			doc: "ctl:\n  variables: &v\n    GIT_STRATEGY: empty\nvariables: *v\n", want: "variables: at line",
		},
		"anchored job reused as default": {
			doc: "ctl: &j\n  variables:\n    GIT_STRATEGY: empty\ndefault: *j\n", want: "GIT_STRATEGY",
		},
		"anchored job reused": {
			doc: "ctl: &j\n  variables:\n    GIT_STRATEGY: empty\n.copy: *j\n", want: "GIT_STRATEGY",
		},
		"anchored variables key": {doc: "ctl:\n  &vk variables:\n    GIT_STRATEGY: empty\n", want: "GIT_STRATEGY"},
		"anchored job key":       {doc: "&jk ctl:\n  variables:\n    GIT_STRATEGY: empty\n", want: "GIT_STRATEGY"},
		"anchored root":          {doc: "--- &r\nctl:\n  variables:\n    GIT_STRATEGY: empty\n", want: "GIT_STRATEGY"},
		"aliased value":          {doc: ".v:\n  x: &e empty\n" + job + "    GIT_STRATEGY: *e\n", want: "GIT_STRATEGY"},
		"aliased job":            {doc: ".b: &b\n  variables:\n    GIT_STRATEGY: empty\nctl: *b\n", want: "GIT_STRATEGY"},
		"aliased variables":      {doc: ".b: &b\n  GIT_STRATEGY: empty\nctl:\n  variables: *b\n", want: "variables: at line"},
		"merged into job": {
			doc: ".b: &b\n  stage: x\nctl:\n  <<: *b\n  variables:\n    GIT_STRATEGY: empty\n", want: "GIT_STRATEGY",
		},
		"variables from merge": {
			doc: ".b: &b\n  variables:\n    GIT_STRATEGY: empty\nctl:\n  <<: *b\n", want: "GIT_STRATEGY",
		},
		"merge in variables": {
			doc: ".b: &b\n  A: x\nctl:\n  variables:\n    <<: *b\n    GIT_STRATEGY: empty\n", want: "predefined-variable override",
		},
		"merge at root": {
			doc: ".b: &b\n  stage: x\n<<: *b\nctl:\n  variables:\n    GIT_STRATEGY: empty\n", want: "GIT_STRATEGY",
		},
		"tagged job":       {doc: "ctl: !custom\n  variables:\n    GIT_STRATEGY: empty\n", want: "GIT_STRATEGY"},
		"tagged variables": {doc: "ctl:\n  variables: !custom\n    GIT_STRATEGY: empty\n", want: "GIT_STRATEGY"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var doc yaml.Node
			require.NoError(t, yaml.Unmarshal([]byte(tc.doc), &doc))
			got := triggerVariableOverrideProblem(doc.Content[0], env, nil, allow)
			if tc.want == "" {
				assert.Empty(t, got)
				return
			}
			assert.Contains(t, got, tc.want)
		})
	}

	t.Run("no allowance rejects the admitted shape", func(t *testing.T) {
		var doc yaml.Node
		require.NoError(t, yaml.Unmarshal([]byte(job+"    GIT_STRATEGY: empty\n"), &doc))
		assert.Contains(t, triggerVariableOverrideProblem(doc.Content[0], env, nil, nil), "GIT_STRATEGY")
	})

	t.Run("non-mapping root admits nothing", func(t *testing.T) {
		var doc yaml.Node
		require.NoError(t, yaml.Unmarshal([]byte("[a]\n"), &doc))
		assert.Nil(t, allowedJobVariableKeys(doc.Content[0], allow))
		assert.Nil(t, allowedJobVariableKeys(nil, allow))
	})

	t.Run("non-scalar key in job mapping admits nothing", func(t *testing.T) {
		var doc yaml.Node
		require.NoError(t, yaml.Unmarshal([]byte("ctl:\n  ? [a]\n  : b\n  variables:\n    GIT_STRATEGY: empty\n"), &doc))
		assert.Empty(t, allowedJobVariableKeys(doc.Content[0], allow))
	})
}
