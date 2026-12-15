package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/tracker"
)

// setIssueSourceEnv pins the CI variables that name the source repository,
// so tests do not depend on the runner's own GITHUB_REPOSITORY or
// CI_PROJECT_PATH.
func setIssueSourceEnv(t *testing.T, githubRepo, gitlabProject string) {
	t.Helper()
	t.Setenv("GITHUB_REPOSITORY", githubRepo)
	t.Setenv("GITHUB_SERVER_URL", "")
	t.Setenv("CI_PROJECT_PATH", gitlabProject)
	t.Setenv("CI_SERVER_URL", "https://gitlab.example.com")
	t.Setenv("GITHUB_API_URL", "")
	t.Setenv("FULLSEND_GITLAB_URL", "")
	t.Setenv("GITLAB_API_URL", "")
}

// assertIssueTargetDenied checks that err is the stable denial error.
func assertIssueTargetDenied(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	assert.ErrorIs(t, err, errIssueTargetDenied)
	var denied *issueTargetDeniedError
	require.ErrorAs(t, err, &denied)
	var ec interface{ ExitCode() int }
	require.ErrorAs(t, err, &ec)
	assert.Equal(t, IssueTargetDeniedExitCode, ec.ExitCode())
}

// assertNotIssueTargetDenied checks that err is an ordinary failure.
func assertNotIssueTargetDenied(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	assert.NotErrorIs(t, err, errIssueTargetDenied)
	var denied *issueTargetDeniedError
	assert.False(t, errors.As(err, &denied))
}

// writeLayeredConfig writes config.base.yaml and config.yaml into a temp
// directory and returns it, for configs inherited from the base layer.
func writeLayeredConfig(t *testing.T, base, overlay string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.base.yaml"), []byte("version: \"1\"\n"+base), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("version: \"1\"\n"+overlay), 0o600))
	return dir
}

// runForgeCreate runs issues create against a fake forge client and returns
// the fake and the error, so callers can check that nothing was created.
func runForgeCreate(t *testing.T, cfg issuesCreateConfig) (*forge.FakeClient, error) {
	t.Helper()
	fc := forge.NewFakeClient()
	cfg.title = "t"
	cfg.testClient = tracker.NewForgeClient(fc)
	cfg.testWriter = &bytes.Buffer{}
	return fc, runIssuesCreate(context.Background(), &cfg)
}

const githubConnectionsConfig = `connections:
  github:
    kind: github
    allowed_targets:
      orgs: [acme]
      repos: [other/tools]
`

const githubLegacyConfig = `tracker:
  github:
    allowed_targets:
      orgs: [acme]
      repos: [other/tools]
`

const gitlabConnectionsConfig = `connections:
  gitlab:
    kind: gitlab
    allowed_targets:
      groups: [grp, platform/team]
      repos: [solo/proj]
`

const gitlabLegacyConfig = `tracker:
  gitlab:
    allowed_targets:
      groups: [grp, platform/team]
      repos: [solo/proj]
`

func TestRunIssuesCreate_ForgeAllowedTargets(t *testing.T) {
	type configForm struct {
		name string
		cfg  func(t *testing.T) issuesCreateConfig
	}
	forms := func(conns, legacy string) []configForm {
		return []configForm{
			{"connections", func(t *testing.T) issuesCreateConfig {
				return issuesCreateConfig{testConfigReader: parseTestConfig(t, conns)}
			}},
			{"legacy tracker", func(t *testing.T) issuesCreateConfig {
				return issuesCreateConfig{testConfigReader: parseTestConfig(t, legacy)}
			}},
			{"inherited from base layer", func(t *testing.T) issuesCreateConfig {
				return issuesCreateConfig{fullsendDir: writeLayeredConfig(t, conns, "")}
			}},
		}
	}

	tests := []struct {
		tracker string
		conns   string
		legacy  string
		allowed []string
		denied  []string
	}{
		{
			tracker: trackerGitHub,
			conns:   githubConnectionsConfig,
			legacy:  githubLegacyConfig,
			allowed: []string{"acme/widgets", "ACME/Widgets", "other/tools", "Other/Tools", "src/repo"},
			denied:  []string{"evil/widgets", "other/tools2", "acmeco/widgets", "other/widgets"},
		},
		{
			tracker: trackerGitLab,
			conns:   gitlabConnectionsConfig,
			legacy:  gitlabLegacyConfig,
			allowed: []string{"grp/proj", "grp/sub/deep/proj", "GRP/Sub/proj", "platform/team/proj", "solo/proj", "src/group/repo"},
			denied:  []string{"grp-other/proj", "grpx/proj", "platform/proj", "platform/teamx/proj", "solo/proj2", "solo/proj/sub"},
		},
	}
	for _, tt := range tests {
		for _, form := range forms(tt.conns, tt.legacy) {
			t.Run(tt.tracker+"/"+form.name, func(t *testing.T) {
				setIssueSourceEnv(t, "src/repo", "src/group/repo")
				for _, project := range tt.allowed {
					cfg := form.cfg(t)
					cfg.trackerName, cfg.project = tt.tracker, project
					fc, err := runForgeCreate(t, cfg)
					require.NoError(t, err, "project %q", project)
					assert.Len(t, fc.CreatedIssues, 1, "project %q", project)
				}
				for _, project := range tt.denied {
					cfg := form.cfg(t)
					cfg.trackerName, cfg.project = tt.tracker, project
					fc, err := runForgeCreate(t, cfg)
					assertIssueTargetDenied(t, err)
					assert.Contains(t, err.Error(), "is not allowed")
					assert.Empty(t, fc.CreatedIssues, "project %q must not be created", project)
				}
			})
		}
	}
}

func TestRunIssuesCreate_ForgeDeniedNamesSetting(t *testing.T) {
	setIssueSourceEnv(t, "", "")
	_, err := runForgeCreate(t, issuesCreateConfig{trackerName: trackerGitHub, project: "evil/x", testConfigReader: parseTestConfig(t, githubLegacyConfig)})
	assertIssueTargetDenied(t, err)
	assert.Contains(t, err.Error(), "tracker.github.allowed_targets.repos")

	_, err = runForgeCreate(t, issuesCreateConfig{trackerName: trackerGitLab, project: "evil/x", testConfigReader: parseTestConfig(t, gitlabConnectionsConfig)})
	assertIssueTargetDenied(t, err)
	assert.Contains(t, err.Error(), "connections.gitlab.allowed_targets.groups")
}

func TestRunIssuesCreate_ForgeWithoutConfig(t *testing.T) {
	t.Run("source repository allowed", func(t *testing.T) {
		setIssueSourceEnv(t, "acme/widgets", "grp/sub/proj")
		fc, err := runForgeCreate(t, issuesCreateConfig{trackerName: trackerGitHub, project: "acme/widgets"})
		require.NoError(t, err)
		assert.Len(t, fc.CreatedIssues, 1)
		fc, err = runForgeCreate(t, issuesCreateConfig{trackerName: trackerGitLab, project: "grp/sub/proj"})
		require.NoError(t, err)
		assert.Len(t, fc.CreatedIssues, 1)
	})
	t.Run("other repository denied", func(t *testing.T) {
		setIssueSourceEnv(t, "acme/widgets", "grp/sub/proj")
		fc, err := runForgeCreate(t, issuesCreateConfig{trackerName: trackerGitHub, project: "acme/other"})
		assertIssueTargetDenied(t, err)
		assert.Contains(t, err.Error(), "connections.github.allowed_targets")
		assert.Empty(t, fc.CreatedIssues)
	})
	t.Run("no source repository", func(t *testing.T) {
		setIssueSourceEnv(t, "", "")
		fc, err := runForgeCreate(t, issuesCreateConfig{trackerName: trackerGitLab, project: "grp/sub/proj"})
		assertIssueTargetDenied(t, err)
		assert.Empty(t, fc.CreatedIssues)
	})
	t.Run("source of another tracker is not implicit", func(t *testing.T) {
		setIssueSourceEnv(t, "acme/widgets", "")
		fc, err := runForgeCreate(t, issuesCreateConfig{trackerName: trackerGitLab, project: "acme/widgets"})
		assertIssueTargetDenied(t, err)
		assert.Empty(t, fc.CreatedIssues)
	})
}

func TestRunIssuesCreate_ForgeMalformedProject(t *testing.T) {
	setIssueSourceEnv(t, "acme/widgets", "")
	for _, tc := range []struct{ tracker, project string }{
		{trackerGitHub, "acme/sub/widgets"},
		{trackerGitHub, "acme"},
		{trackerGitHub, "../widgets"},
		{trackerGitLab, "grp/../evil"},
		{trackerGitLab, "grp//proj"},
		{trackerGitLab, "grp/proj/"},
	} {
		fc, err := runForgeCreate(t, issuesCreateConfig{trackerName: tc.tracker, project: tc.project, testConfigReader: parseTestConfig(t, gitlabConnectionsConfig)})
		assertNotIssueTargetDenied(t, err)
		assert.Contains(t, err.Error(), "--project")
		assert.Empty(t, fc.CreatedIssues, "project %q", tc.project)
	}
}

func TestRunIssuesCreate_DeniedBeforeClientIsBuilt(t *testing.T) {
	setIssueSourceEnv(t, "", "")
	built := false
	cfg := &issuesCreateConfig{
		trackerName: trackerGitHub,
		project:     "evil/x",
		title:       "t",
		testWriter:  &bytes.Buffer{},
		testForgeClient: func(string, string, string) (tracker.Client, error) {
			built = true
			return nil, errors.New("unexpected client")
		},
	}
	assertIssueTargetDenied(t, runIssuesCreate(context.Background(), cfg))
	assert.False(t, built, "no client is built for a denied destination")
}

func TestRunIssuesCreate_ProviderRefusal(t *testing.T) {
	setIssueSourceEnv(t, "acme/widgets", "")
	tests := []struct {
		name   string
		err    error
		denied bool
	}{
		{"forbidden", fmt.Errorf("create issue: %w", forge.ErrForbidden), true},
		{"not found", fmt.Errorf("create issue: %w", forge.ErrNotFound), false},
		{"transport", errors.New("dial tcp: connection refused"), false},
		{"validation", errors.New("github api: 422 Validation Failed"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc := forge.NewFakeClient()
			fc.Errors = map[string]error{"CreateIssue": tt.err}
			cfg := &issuesCreateConfig{
				trackerName: trackerGitHub,
				project:     "acme/widgets",
				title:       "t",
				testClient:  tracker.NewForgeClient(fc),
				testWriter:  &bytes.Buffer{},
			}
			err := runIssuesCreate(context.Background(), cfg)
			if tt.denied {
				assertIssueTargetDenied(t, err)
				assert.Contains(t, err.Error(), `GitHub refused to create an issue in "acme/widgets"`)
				assert.True(t, forge.IsForbidden(err), "the tracker error stays in the chain")
				return
			}
			assertNotIssueTargetDenied(t, err)
			assert.Contains(t, err.Error(), "creating issue:")
		})
	}
	t.Run("jira forbidden", func(t *testing.T) {
		tc, fake, err := tracker.NewFakeJiraClientWithFake("https://acme.atlassian.net")
		require.NoError(t, err)
		fake.CreateIssueError = fmt.Errorf("create issue in project %q: %w", "PROJ", forge.ErrForbidden)
		cfg := &issuesCreateConfig{
			trackerName:      trackerJira,
			project:          "PROJ",
			issueType:        "Task",
			title:            "t",
			testClient:       tc,
			testWriter:       &bytes.Buffer{},
			testConfigReader: jiraCreateConfig(t, "PROJ"),
		}
		assertIssueTargetDenied(t, runIssuesCreate(context.Background(), cfg))
	})
}

func TestRunIssuesCreate_JiraDeniedIsTyped(t *testing.T) {
	tc, fake, err := tracker.NewFakeJiraClientWithFake("https://acme.atlassian.net")
	require.NoError(t, err)
	cfg := &issuesCreateConfig{
		trackerName:      trackerJira,
		project:          "SEC",
		issueType:        "Task",
		title:            "t",
		testClient:       tc,
		testWriter:       &bytes.Buffer{},
		testConfigReader: jiraCreateConfig(t, "PROJ", "OPS"),
	}
	err = runIssuesCreate(context.Background(), cfg)
	assertIssueTargetDenied(t, err)
	assert.Contains(t, err.Error(), `Jira project "SEC" is not allowed`)
	assert.Empty(t, fake.CreatedIssues)
}

const jiraConnectionsConfig = `connections:
  jira:
    kind: jira
    base_url: https://acme.atlassian.net
    allowed_targets:
      projects: [PROJ, OPS]
`

func TestRunIssuesCreate_JiraConnectionForms(t *testing.T) {
	forms := map[string]func(t *testing.T) issuesCreateConfig{
		"connections": func(t *testing.T) issuesCreateConfig {
			return issuesCreateConfig{testConfigReader: parseTestConfig(t, jiraConnectionsConfig)}
		},
		"connections with --connection jira": func(t *testing.T) issuesCreateConfig {
			return issuesCreateConfig{connection: "jira", testConfigReader: parseTestConfig(t, jiraConnectionsConfig)}
		},
		"inherited from base layer": func(t *testing.T) issuesCreateConfig {
			return issuesCreateConfig{fullsendDir: writeLayeredConfig(t, jiraConnectionsConfig, "")}
		},
	}
	for name, form := range forms {
		t.Run(name, func(t *testing.T) {
			for project, allowed := range map[string]bool{"OPS": true, "ops": true, "SEC": false} {
				tc, fake, err := tracker.NewFakeJiraClientWithFake("https://acme.atlassian.net")
				require.NoError(t, err)
				cfg := form(t)
				cfg.trackerName, cfg.project, cfg.issueType, cfg.title = trackerJira, project, "Task", "t"
				cfg.testClient, cfg.testWriter = tc, &bytes.Buffer{}
				err = runIssuesCreate(context.Background(), &cfg)
				if allowed {
					require.NoError(t, err, "project %q", project)
					assert.Len(t, fake.CreatedIssues, 1)
					continue
				}
				assertIssueTargetDenied(t, err)
				assert.Contains(t, err.Error(), "connections.jira.allowed_targets.projects")
				assert.Empty(t, fake.CreatedIssues)
			}
		})
	}
}

const namedConnectionsConfig = `connections:
  github:
    kind: github
  upstream:
    kind: github
    base_url: https://github.example.com
    allowed_targets:
      orgs: [corp]
  gl:
    kind: gitlab
  otherjira:
    kind: jira
    base_url: https://other.atlassian.net
`

func TestRunIssuesCreate_ConnectionSelection(t *testing.T) {
	setIssueSourceEnv(t, "src/repo", "")
	reader := func(t *testing.T) config.PerRepoConfigReader { return parseTestConfig(t, namedConnectionsConfig) }

	t.Run("named connection allows its targets and supplies base_url", func(t *testing.T) {
		var gotBaseURL string
		fc := forge.NewFakeClient()
		cfg := &issuesCreateConfig{
			trackerName: trackerGitHub, project: "corp/app", title: "t", connection: "upstream",
			testWriter: &bytes.Buffer{}, testConfigReader: reader(t),
			testForgeClient: func(trackerName, _, baseURL string) (tracker.Client, error) {
				assert.Equal(t, trackerGitHub, trackerName)
				gotBaseURL = baseURL
				return tracker.NewForgeClient(fc), nil
			},
		}
		require.NoError(t, runIssuesCreate(context.Background(), cfg))
		assert.Equal(t, "https://github.example.com", gotBaseURL)
		assert.Len(t, fc.CreatedIssues, 1)
	})
	t.Run("default connection does not inherit another connection's targets", func(t *testing.T) {
		var gotBaseURL = "unset"
		cfg := &issuesCreateConfig{
			trackerName: trackerGitHub, project: "src/repo", title: "t",
			testWriter: &bytes.Buffer{}, testConfigReader: reader(t),
			testForgeClient: func(_, _, baseURL string) (tracker.Client, error) {
				gotBaseURL = baseURL
				return tracker.NewForgeClient(forge.NewFakeClient()), nil
			},
		}
		require.NoError(t, runIssuesCreate(context.Background(), cfg))
		assert.Empty(t, gotBaseURL, "connections.github has no base_url")

		fc, err := runForgeCreate(t, issuesCreateConfig{trackerName: trackerGitHub, project: "corp/app", testConfigReader: reader(t)})
		assertIssueTargetDenied(t, err)
		assert.Empty(t, fc.CreatedIssues)
	})
	t.Run("source repository on another instance is not implicit", func(t *testing.T) {
		fc, err := runForgeCreate(t, issuesCreateConfig{trackerName: trackerGitHub, project: "src/repo", connection: "upstream", testConfigReader: reader(t)})
		assertIssueTargetDenied(t, err)
		assert.Empty(t, fc.CreatedIssues)

		t.Setenv("GITHUB_SERVER_URL", "https://GitHub.example.com/")
		fc, err = runForgeCreate(t, issuesCreateConfig{trackerName: trackerGitHub, project: "src/repo", connection: "upstream", testConfigReader: reader(t)})
		require.NoError(t, err)
		assert.Len(t, fc.CreatedIssues, 1)
	})

	errorCases := []struct {
		name    string
		cfg     issuesCreateConfig
		wantErr string
	}{
		{"unknown connection", issuesCreateConfig{trackerName: trackerGitHub, project: "src/repo", connection: "missing", testConfigReader: reader(t)}, `--connection "missing": no connection`},
		{"kind mismatch", issuesCreateConfig{trackerName: trackerGitHub, project: "src/repo", connection: "gl", testConfigReader: reader(t)}, `has kind "gitlab", which does not match --tracker github`},
		{"no config", issuesCreateConfig{trackerName: trackerGitHub, project: "src/repo", connection: "upstream"}, "requires --fullsend-dir"},
		{"jira connection without credential binding", issuesCreateConfig{trackerName: trackerJira, project: "PROJ", issueType: "Task", connection: "otherjira", testConfigReader: reader(t)}, "only connections.jira uses the FULLSEND_JIRA_* credentials"},
	}
	for _, tt := range errorCases {
		t.Run(tt.name, func(t *testing.T) {
			fc, err := runForgeCreate(t, tt.cfg)
			assertNotIssueTargetDenied(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Empty(t, fc.CreatedIssues)
		})
	}
}

func TestIssueTargetDeniedError_Unwrap(t *testing.T) {
	local := issueTargetDenied("denied %s", "x")
	assert.Equal(t, "denied x", local.Error())
	assert.ErrorIs(t, local, errIssueTargetDenied)

	refusal := issueCreateRefused(trackerGitLab, "grp/proj", forge.ErrForbidden)
	assert.ErrorIs(t, refusal, errIssueTargetDenied)
	assert.ErrorIs(t, refusal, forge.ErrForbidden)
	assert.Contains(t, refusal.Error(), `GitLab refused to create an issue in "grp/proj"`)
}

func TestTrackerDisplayName(t *testing.T) {
	assert.Equal(t, "GitHub", trackerDisplayName(trackerGitHub))
	assert.Equal(t, "GitLab", trackerDisplayName(trackerGitLab))
	assert.Equal(t, "Jira", trackerDisplayName(trackerJira))
	assert.Equal(t, "other", trackerDisplayName("other"))
}

func TestIssueSourceRepository_GitLabInstance(t *testing.T) {
	t.Setenv("CI_PROJECT_PATH", "grp/proj")
	t.Setenv("CI_SERVER_URL", "https://gitlab.example.com")
	assert.Equal(t, "grp/proj", issueSourceRepository(trackerGitLab, config.ResolvedConnection{}))
	assert.Equal(t, "grp/proj", issueSourceRepository(trackerGitLab, config.ResolvedConnection{BaseURL: "https://gitlab.example.com/"}))
	assert.Empty(t, issueSourceRepository(trackerGitLab, config.ResolvedConnection{BaseURL: "https://gitlab.com"}))
	assert.Empty(t, issueSourceRepository(trackerJira, config.ResolvedConnection{}))
}

func TestNormalizeInstanceURL_DefaultPorts(t *testing.T) {
	cases := map[string]string{
		"https://ghe.example.com:443":        "https://ghe.example.com",
		"https://GHE.example.com:443/":       "https://ghe.example.com",
		"http://ghe.example.com:80":          "http://ghe.example.com",
		"https://ghe.example.com:443/api/v3": "https://ghe.example.com/api/v3",
		"https://ghe.example.com:8443":       "https://ghe.example.com:8443",
		"http://ghe.example.com:443":         "http://ghe.example.com:443",
		"https://ghe.example.com:80":         "https://ghe.example.com:80",
		"https://[::1]:443":                  "https://[::1]",
		"https://ghe.example.com":            "https://ghe.example.com",
		"not a url":                          "not a url",
	}
	for in, want := range cases {
		assert.Equal(t, want, normalizeInstanceURL(in), in)
	}
}

func TestGitHubClientTargetsServer_ExplicitDefaultPort(t *testing.T) {
	assert.True(t, githubClientTargetsServer("https://ghe.example.com:443", "https://ghe.example.com"))
	assert.True(t, githubClientTargetsServer("https://ghe.example.com", "https://ghe.example.com:443"))
	assert.True(t, githubClientTargetsServer("http://ghe.example.com:80", "http://ghe.example.com"))
	assert.False(t, githubClientTargetsServer("https://ghe.example.com:8443", "https://ghe.example.com"))

	t.Setenv("GITHUB_API_URL", "https://ghe.example.com:443/api/v3")
	assert.True(t, githubClientTargetsServer("", "https://ghe.example.com"))
}

func TestIssueSourceRepository_EmptyBaseURLEnvFallbacks(t *testing.T) {
	setIssueSourceEnv(t, "src/repo", "grp/proj")
	empty := config.ResolvedConnection{}

	t.Run("github", func(t *testing.T) {
		assert.Equal(t, "src/repo", issueSourceRepository(trackerGitHub, empty), "default instance")

		t.Setenv("GITHUB_API_URL", "https://api.github.com")
		assert.Equal(t, "src/repo", issueSourceRepository(trackerGitHub, empty))

		t.Setenv("GITHUB_API_URL", "https://ghes.example.com/api/v3")
		assert.Empty(t, issueSourceRepository(trackerGitHub, empty), "API of another instance than the runner")

		t.Setenv("GITHUB_SERVER_URL", "https://ghes.example.com")
		assert.Equal(t, "src/repo", issueSourceRepository(trackerGitHub, empty), "API of the runner's instance")

		t.Setenv("GITHUB_API_URL", "")
		assert.Empty(t, issueSourceRepository(trackerGitHub, empty), "default API is public GitHub, not the runner's instance")
	})

	t.Run("gitlab", func(t *testing.T) {
		assert.Equal(t, "grp/proj", issueSourceRepository(trackerGitLab, empty))

		t.Setenv("GITLAB_API_URL", "https://gitlab.example.com/")
		assert.Equal(t, "grp/proj", issueSourceRepository(trackerGitLab, empty))

		t.Setenv("GITLAB_API_URL", "https://other.example.com")
		assert.Empty(t, issueSourceRepository(trackerGitLab, empty))

		t.Setenv("GITLAB_API_URL", "")
		t.Setenv("FULLSEND_GITLAB_URL", "https://other.example.com")
		assert.Empty(t, issueSourceRepository(trackerGitLab, empty))

		// FULLSEND_GITLAB_URL wins over GITLAB_API_URL, as in newForgeClient.
		t.Setenv("GITLAB_API_URL", "https://gitlab.example.com")
		assert.Empty(t, issueSourceRepository(trackerGitLab, empty))

		t.Setenv("FULLSEND_GITLAB_URL", "")
		t.Setenv("CI_SERVER_URL", "")
		assert.Empty(t, issueSourceRepository(trackerGitLab, empty), "runner instance unknown")
	})
}

func TestCheckForgeIssueTarget_UnsupportedTracker(t *testing.T) {
	err := checkForgeIssueTarget("bitbucket", config.ResolvedConnection{}, "a/b")
	assertNotIssueTargetDenied(t, err)
}
