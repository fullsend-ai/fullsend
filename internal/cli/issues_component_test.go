package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/tracker"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

func TestNewIssuesComponentCmds_Flags(t *testing.T) {
	add := newIssuesAddComponentCmd()
	remove := newIssuesRemoveComponentCmd()
	list := newIssuesListComponentsCmd()
	assert.Equal(t, "add-component", add.Name())
	assert.Equal(t, "remove-component", remove.Name())
	assert.Equal(t, "list-components", list.Name())
	for _, f := range []string{"tracker", "project", "number", "component", "token", "fullsend-dir"} {
		assert.NotNil(t, add.Flags().Lookup(f), "add-component --%s", f)
		assert.NotNil(t, remove.Flags().Lookup(f), "remove-component --%s", f)
	}
	for _, f := range []string{"tracker", "project", "token", "fullsend-dir"} {
		assert.NotNil(t, list.Flags().Lookup(f), "list-components --%s", f)
	}

	found := map[string]bool{}
	for _, sub := range newIssuesCmd().Commands() {
		found[sub.Name()] = true
	}
	assert.True(t, found["add-component"])
	assert.True(t, found["remove-component"])
	assert.True(t, found["list-components"])
}

func TestIssuesComponentCmds_RequiredFlags(t *testing.T) {
	for _, args := range [][]string{
		{"--tracker", "jira", "--component", "A"},
		{"--tracker", "jira", "--number", "1"},
	} {
		for _, c := range []*cobra.Command{newIssuesAddComponentCmd(), newIssuesRemoveComponentCmd()} {
			c.SetArgs(args)
			c.SetOut(&bytes.Buffer{})
			c.SetErr(&bytes.Buffer{})
			err := c.Execute()
			require.Error(t, err)
			assert.Regexp(t, `required flag|\[number from-url\] is required`, err.Error())
		}
	}
}

// TestIssuesComponentCmds_MissingNumberKeepsLegacyMessage checks that
// omitting both --number and --from-url reports the same error as before
// --from-url existed.
func TestIssuesComponentCmds_MissingNumberKeepsLegacyMessage(t *testing.T) {
	for _, c := range []*cobra.Command{newIssuesAddComponentCmd(), newIssuesRemoveComponentCmd()} {
		c.SetArgs([]string{"--tracker", "jira", "--component", "A"})
		c.SetOut(&bytes.Buffer{})
		c.SetErr(&bytes.Buffer{})
		err := c.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), `required flag(s) "number" not set`)
	}
}

// newComponentJiraFake returns a Jira client over a fake holding issue 5
// in projects PROJ, OPS and SEC, each with component "keep", and the
// components each project defines.
func newComponentJiraFake(t *testing.T) (tracker.Client, *tracker.FakeJiraClient) {
	t.Helper()
	tc, fake, err := tracker.NewFakeJiraClientWithFake("https://acme.atlassian.net")
	require.NoError(t, err)
	defined := []jira.Component{{ID: "1", Name: "keep"}, {ID: "2", Name: "Backend", Description: "Server side"}}
	fake.Issues = map[string]*jira.Issue{}
	fake.ProjectComponents = map[string][]jira.Component{}
	for _, project := range []string{"PROJ", "OPS", "SEC"} {
		fake.Issues[project+"-5"] = &jira.Issue{Key: project + "-5", Fields: jira.IssueFields{
			Project:    &jira.ProjectRef{Key: project},
			Components: []jira.Component{{ID: "1", Name: "keep"}},
		}}
		fake.ProjectComponents[project] = defined
	}
	return tc, fake
}

func componentNames(issue *jira.Issue) []string {
	var names []string
	for _, c := range issue.Fields.Components {
		names = append(names, c.Name)
	}
	return names
}

func componentCfg(tc tracker.Client, project, component string) issuesComponentConfig {
	return issuesComponentConfig{
		trackerName: trackerJira,
		project:     project,
		number:      5,
		component:   component,
		testClient:  tc,
		testPrinter: ui.New(&bytes.Buffer{}),
	}
}

// assertComponentsUnsupported checks that err is an unsupported-operation
// failure with its own exit code, neither success nor a denial.
func assertComponentsUnsupported(t *testing.T, err error) {
	t.Helper()
	assertNotIssueTargetDenied(t, err)
	assert.True(t, tracker.IsNotSupported(err))
	var ec interface{ ExitCode() int }
	require.ErrorAs(t, err, &ec)
	assert.Equal(t, IssueOperationUnsupportedExitCode, ec.ExitCode())
	assert.Contains(t, err.Error(), "only jira has components")
}

func TestRunIssuesComponent_Jira(t *testing.T) {
	for _, project := range []string{"", "OPS"} {
		t.Run("project="+project, func(t *testing.T) {
			tc, fake := newComponentJiraFake(t)
			key := "PROJ-5"
			if project != "" {
				key = "OPS-5"
			}
			cfg := componentCfg(tc, project, "Backend")
			cfg.testConfigReader = jiraCreateConfig(t, "PROJ", "PROJ", "OPS")
			for range 2 {
				require.NoError(t, runIssuesComponent(context.Background(), &cfg, componentAdd))
				assert.Equal(t, []string{"keep", "Backend"}, componentNames(fake.Issues[key]))
			}
			for range 2 {
				require.NoError(t, runIssuesComponent(context.Background(), &cfg, componentRemove))
				assert.Equal(t, []string{"keep"}, componentNames(fake.Issues[key]))
			}
			assert.Equal(t, 2, fake.ComponentWrites, "repeats send no update")
		})
	}
}

func TestRunIssuesComponent_UndefinedComponent(t *testing.T) {
	tc, fake := newComponentJiraFake(t)
	cfg := componentCfg(tc, "PROJ", "Mobile")
	cfg.testConfigReader = jiraCreateConfig(t, "PROJ", "PROJ")
	err := runIssuesComponent(context.Background(), &cfg, componentAdd)
	assertNotIssueTargetDenied(t, err)
	assert.True(t, tracker.IsNotFound(err))
	assert.Contains(t, err.Error(), `add component "Mobile" on PROJ-5`)
	assert.Contains(t, err.Error(), `project PROJ defines no component named "Mobile"`)
	assert.Zero(t, fake.ComponentWrites)
	assert.Equal(t, []string{"keep"}, componentNames(fake.Issues["PROJ-5"]))
}

func TestRunIssuesComponent_Denied(t *testing.T) {
	for _, op := range []componentOp{componentAdd, componentRemove} {
		t.Run(op.verb, func(t *testing.T) {
			tc, fake := newComponentJiraFake(t)
			cfg := componentCfg(tc, "SEC", "keep")
			cfg.testConfigReader = jiraCreateConfig(t, "PROJ", "OPS")
			err := runIssuesComponent(context.Background(), &cfg, op)
			assertIssueTargetDenied(t, err)
			assert.Contains(t, err.Error(), `Jira project "SEC" is not allowed`)
			assert.Zero(t, fake.ComponentWrites)
			assert.Equal(t, []string{"keep"}, componentNames(fake.Issues["SEC-5"]))
		})
	}
}

func TestRunIssuesComponent_MovedIssueDenied(t *testing.T) {
	for _, op := range []componentOp{componentAdd, componentRemove} {
		t.Run(op.verb, func(t *testing.T) {
			tc, fake := newComponentJiraFake(t)
			// PROJ-5 is a historical key of an issue now in SEC.
			fake.Issues["PROJ-5"] = fake.Issues["SEC-5"]
			cfg := componentCfg(tc, "PROJ", "keep")
			cfg.testConfigReader = jiraCreateConfig(t, "PROJ", "PROJ")
			err := runIssuesComponent(context.Background(), &cfg, op)
			assertIssueTargetDenied(t, err)
			assert.Contains(t, err.Error(), `Jira project "SEC" is not allowed`)
			assert.Zero(t, fake.ComponentWrites)

			fake.Issues["PROJ-5"].Fields.Project = nil
			err = runIssuesComponent(context.Background(), &cfg, op)
			assertIssueTargetDenied(t, err)
			assert.Contains(t, err.Error(), "did not report its project")
		})
	}
}

// forbiddenReadClient refuses the issue read of every component change
// with a Jira HTTP 403.
type forbiddenReadClient struct{ *tracker.JiraClient }

func (forbiddenReadClient) AddIssueComponent(context.Context, string, int, string, tracker.ProjectAuthorizer) error {
	return fmt.Errorf("get issue: jira api: 403: %w", forge.ErrForbidden)
}

func (forbiddenReadClient) RemoveIssueComponent(context.Context, string, int, string, tracker.ProjectAuthorizer) error {
	return fmt.Errorf("get issue: jira api: 403: %w", forge.ErrForbidden)
}

// racingClient models an issue that moves from an allowed project to a
// disallowed one between two reads: a separate GetIssue reports PROJ, but
// the read a component change resolves from reports SEC. The change must be
// authorized from the latter.
type racingClient struct {
	*tracker.JiraClient
	writes int
}

func (c *racingClient) AddIssueComponent(_ context.Context, _ string, _ int, _ string, authorize tracker.ProjectAuthorizer) error {
	if err := authorize("SEC"); err != nil {
		return err
	}
	c.writes++
	return nil
}

func (c *racingClient) RemoveIssueComponent(_ context.Context, _ string, _ int, _ string, authorize tracker.ProjectAuthorizer) error {
	if err := authorize("SEC"); err != nil {
		return err
	}
	c.writes++
	return nil
}

func TestRunIssuesComponent_MovedDuringOperationDenied(t *testing.T) {
	for _, op := range []componentOp{componentAdd, componentRemove} {
		t.Run(op.verb, func(t *testing.T) {
			tc, fake := newComponentJiraFake(t)
			rc := &racingClient{JiraClient: tc.(*tracker.JiraClient)}
			cfg := componentCfg(rc, "PROJ", "keep")
			cfg.testConfigReader = jiraCreateConfig(t, "PROJ", "PROJ")
			err := runIssuesComponent(context.Background(), &cfg, op)
			assertIssueTargetDenied(t, err)
			assert.Contains(t, err.Error(), `Jira project "SEC" is not allowed`)
			assert.Zero(t, rc.writes)
			assert.Zero(t, fake.ComponentWrites)
		})
	}
}

func TestRunIssuesComponent_Refusal(t *testing.T) {
	tc, fake := newComponentJiraFake(t)
	fake.ComponentError = fmt.Errorf("jira api: 403: %w", forge.ErrForbidden)
	cfg := componentCfg(tc, "PROJ", "Backend")
	cfg.testConfigReader = jiraCreateConfig(t, "PROJ", "PROJ")
	err := runIssuesComponent(context.Background(), &cfg, componentAdd)
	assertIssueTargetDenied(t, err)
	assert.Contains(t, err.Error(), `Jira refused to add component "Backend" on PROJ-5`)

	fake.ComponentError = errors.New("boom")
	err = runIssuesComponent(context.Background(), &cfg, componentAdd)
	assertNotIssueTargetDenied(t, err)
	assert.Contains(t, err.Error(), `add component "Backend" on PROJ-5: boom`)

	cfg.testClient = forbiddenReadClient{tc.(*tracker.JiraClient)}
	err = runIssuesComponent(context.Background(), &cfg, componentRemove)
	assertIssueTargetDenied(t, err)
	assert.Contains(t, err.Error(), `Jira refused to remove component "Backend" on PROJ-5`)

	cfg.testClient = tc
	cfg.number = 99
	err = runIssuesComponent(context.Background(), &cfg, componentRemove)
	assertNotIssueTargetDenied(t, err)
	assert.True(t, tracker.IsNotFound(err))
	assert.Contains(t, err.Error(), "get issue PROJ-99")
}

func TestRunIssuesComponent_Unsupported(t *testing.T) {
	setIssueSourceEnv(t, "src/repo", "src/group/repo")
	for _, trackerName := range []string{trackerGitHub, trackerGitLab} {
		for _, op := range []componentOp{componentAdd, componentRemove} {
			t.Run(trackerName+"/"+op.verb, func(t *testing.T) {
				fc := newLabelFake("src/repo")
				cfg := issuesComponentConfig{
					trackerName: trackerName,
					project:     "src/repo",
					number:      5,
					component:   "Backend",
					testClient:  tracker.NewForgeClient(fc),
					testPrinter: ui.New(&bytes.Buffer{}),
				}
				err := runIssuesComponent(context.Background(), &cfg, op)
				assertComponentsUnsupported(t, err)
				assert.Contains(t, err.Error(), "--tracker "+trackerName)
			})
		}
	}

	t.Run("jira client without components", func(t *testing.T) {
		cfg := componentCfg(nonLabelerClient{}, "PROJ", "Backend")
		cfg.testConfigReader = jiraCreateConfig(t, "PROJ", "PROJ")
		assertComponentsUnsupported(t, runIssuesComponent(context.Background(), &cfg, componentAdd))
	})
}

func TestRunIssuesComponent_ValidationErrors(t *testing.T) {
	tests := []struct {
		name string
		cfg  issuesComponentConfig
		want string
	}{
		{"zero number", issuesComponentConfig{trackerName: trackerJira, project: "PROJ", component: "A"}, "--number must be a positive integer"},
		{"blank component", issuesComponentConfig{trackerName: trackerJira, project: "PROJ", number: 1, component: "  "}, "--component must not be empty"},
		{"unknown tracker", issuesComponentConfig{trackerName: "bitbucket", project: "PROJ", number: 1, component: "A"}, "unsupported --tracker"},
		{"no jira config", issuesComponentConfig{trackerName: trackerJira, number: 1, component: "A"}, "project"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfg
			cfg.testPrinter = ui.New(&bytes.Buffer{})
			err := runIssuesComponent(context.Background(), &cfg, componentAdd)
			assertNotIssueTargetDenied(t, err)
			assert.False(t, tracker.IsNotSupported(err))
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestRunIssuesComponent_JiraMissingCredentials(t *testing.T) {
	t.Setenv(jira.TokenEnvVar, "")
	t.Setenv(jira.ClientIDEnvVar, "")
	t.Setenv(jira.ClientSecretEnvVar, "")
	cfg := issuesComponentConfig{
		trackerName:      trackerJira,
		project:          "PROJ",
		number:           5,
		component:        "A",
		testPrinter:      ui.New(&bytes.Buffer{}),
		testConfigReader: jiraCreateConfig(t, "PROJ", "PROJ"),
	}
	err := runIssuesComponent(context.Background(), &cfg, componentAdd)
	assertNotIssueTargetDenied(t, err)
	assert.False(t, tracker.IsNotSupported(err))
}

func TestRunIssuesListComponents(t *testing.T) {
	tc, fake := newComponentJiraFake(t)
	var out bytes.Buffer
	cfg := issuesListComponentsConfig{
		trackerName:      trackerJira,
		testClient:       tc,
		testWriter:       &out,
		testConfigReader: jiraCreateConfig(t, "PROJ"),
	}
	require.NoError(t, runIssuesListComponents(context.Background(), &cfg))
	var got []map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &got))
	assert.Equal(t, []map[string]any{
		{"id": "1", "name": "keep"},
		{"id": "2", "name": "Backend", "description": "Server side"},
	}, got)

	fake.ProjectComponents["OPS"] = nil
	out.Reset()
	cfg.project = "OPS"
	require.NoError(t, runIssuesListComponents(context.Background(), &cfg))
	assert.JSONEq(t, "[]", out.String(), "a project without components prints []")

	cfg.project = "NOPE"
	err := runIssuesListComponents(context.Background(), &cfg)
	require.Error(t, err)
	assert.True(t, tracker.IsNotFound(err))
	assert.Contains(t, err.Error(), "listing components of project NOPE")
}

func TestRunIssuesListComponents_Unsupported(t *testing.T) {
	for _, trackerName := range []string{trackerGitHub, trackerGitLab} {
		t.Run(trackerName, func(t *testing.T) {
			var out bytes.Buffer
			cfg := issuesListComponentsConfig{trackerName: trackerName, project: "o/r", testWriter: &out}
			assertComponentsUnsupported(t, runIssuesListComponents(context.Background(), &cfg))
			assert.Empty(t, out.String(), "nothing is printed")
		})
	}
	t.Run("jira client without components", func(t *testing.T) {
		cfg := issuesListComponentsConfig{trackerName: trackerJira, project: "PROJ", testClient: nonLabelerClient{}}
		assertComponentsUnsupported(t, runIssuesListComponents(context.Background(), &cfg))
	})
	t.Run("unknown tracker", func(t *testing.T) {
		cfg := issuesListComponentsConfig{trackerName: "bitbucket", project: "PROJ"}
		err := runIssuesListComponents(context.Background(), &cfg)
		require.Error(t, err)
		assert.False(t, tracker.IsNotSupported(err))
	})
	t.Run("no jira project", func(t *testing.T) {
		cfg := issuesListComponentsConfig{trackerName: trackerJira}
		err := runIssuesListComponents(context.Background(), &cfg)
		require.Error(t, err)
		assert.False(t, tracker.IsNotSupported(err))
	})
	t.Run("missing credentials", func(t *testing.T) {
		t.Setenv(jira.TokenEnvVar, "")
		t.Setenv(jira.ClientIDEnvVar, "")
		t.Setenv(jira.ClientSecretEnvVar, "")
		cfg := issuesListComponentsConfig{trackerName: trackerJira, testConfigReader: jiraCreateConfig(t, "PROJ")}
		err := runIssuesListComponents(context.Background(), &cfg)
		require.Error(t, err)
		assert.False(t, tracker.IsNotSupported(err))
	})
}

func TestRunIssuesGet_Components(t *testing.T) {
	t.Run("jira", func(t *testing.T) {
		tc, fake := newComponentJiraFake(t)
		var out bytes.Buffer
		cfg := issuesGetConfig{project: "PROJ", number: 5, testClient: tc, testWriter: &out}
		require.NoError(t, runIssuesGet(context.Background(), &cfg))
		var got map[string]any
		require.NoError(t, json.Unmarshal(out.Bytes(), &got))
		assert.Equal(t, []any{"keep"}, got["components"])

		fake.Issues["PROJ-5"].Fields.Components = nil
		out.Reset()
		require.NoError(t, runIssuesGet(context.Background(), &cfg))
		got = nil
		require.NoError(t, json.Unmarshal(out.Bytes(), &got))
		assert.Equal(t, []any{}, got["components"], "a Jira issue without components emits []")
	})
	t.Run("github", func(t *testing.T) {
		var out bytes.Buffer
		cfg := issuesGetConfig{project: "acme/widgets", number: 5, testClient: tracker.NewForgeClient(newLabelFake("acme/widgets")), testWriter: &out}
		require.NoError(t, runIssuesGet(context.Background(), &cfg))
		var got map[string]any
		require.NoError(t, json.Unmarshal(out.Bytes(), &got))
		assert.NotContains(t, got, "components")
	})
}
