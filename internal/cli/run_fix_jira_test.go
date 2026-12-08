package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/resolve"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

const fixOriginMarker = `<!-- fullsend:work-item {"source":"jira","key":"PROJ-42","url":"https://example.atlassian.net/browse/PROJ-42"} -->`
const fixOriginBody = "Description\n\n### Post-script verification\n" + fixOriginMarker + "\n\n- [x] Verified"

func TestReadFixJiraOrigin(t *testing.T) {
	for _, tc := range []struct{ name, body, status string }{
		{"valid", fixOriginBody, "available"},
		{"CRLF", strings.ReplaceAll(fixOriginBody, "\n", "\r\n"), "available"},
		{"empty", "", "no_origin"},
		{"incidental link", "https://example.atlassian.net/browse/PROJ-42", "no_origin"},
		{"no footer", fixOriginMarker, "invalid_origin"},
		{"before footer", fixOriginMarker + "\n\n### Post-script verification", "invalid_origin"},
		{"duplicate", fixOriginBody + "\n\n" + fixOriginMarker, "invalid_origin"},
		{"earlier footer", fixOriginBody + "\n\n### Post-script verification\n", "invalid_origin"},
		{"wrong source", strings.Replace(fixOriginBody, `"jira"`, `"github"`, 1), "invalid_origin"},
		{"mismatched URL", strings.Replace(fixOriginBody, "/browse/PROJ-42", "/browse/PROJ-43", 1), "invalid_origin"},
		{"wrong host", strings.Replace(fixOriginBody, "example.atlassian.net", "evil.example", 1), "invalid_origin"},
		{"query", strings.Replace(fixOriginBody, `/browse/PROJ-42"`, `/browse/PROJ-42?x=1"`, 1), "invalid_origin"},
		{"extra JSON key", strings.Replace(fixOriginBody, `"source":`, `"extra":"x","source":`, 1), "invalid_origin"},
		{"non-string JSON", strings.Replace(fixOriginBody, `"key":"PROJ-42"`, `"key":42`, 1), "invalid_origin"},
		{"broken JSON", strings.Replace(fixOriginBody, `{"source"`, `{source`, 1), "invalid_origin"},
		{"unclosed comment", "### Post-script verification\n" + strings.TrimSuffix(fixOriginMarker, " -->"), "invalid_origin"},
		{"inline example", "`" + fixOriginMarker + "`", "no_origin"},
		{"multiline span", "`example\ntext " + fixOriginMarker + "\nend`", "no_origin"},
		{"comment interrupts paragraph", "`example\n" + fixOriginMarker + "\nend`", "invalid_origin"},
		{"fenced example", "```html\n" + fixOriginBody + "\n```", "no_origin"},
		{"indented example", "    " + fixOriginMarker, "no_origin"},
		{"example and real", "`" + fixOriginMarker + "`\n\n" + fixOriginBody, "available"},
		{"quoted footer", "> ### Post-script verification\n\n" + fixOriginMarker, "invalid_origin"},
		{"hidden footer", "<!--\n### Post-script verification\n-->\n" + fixOriginMarker, "invalid_origin"},
		{"unclosed HTML", fixOriginBody + "\n\n<pre>\n", "invalid_origin"},
		{"invalid fence closer", "```\nexample\n``` trailing\n" + fixOriginBody, "no_origin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := readFixJiraOrigin(tc.body)
			assert.Equal(t, tc.status, origin.Status)
			if origin.Status == "available" {
				assert.Equal(t, "PROJ-42", origin.Key)
				assert.Equal(t, "https://example.atlassian.net/browse/PROJ-42", origin.URL)
			} else {
				assert.Empty(t, origin.Key)
				assert.Empty(t, origin.URL)
			}
		})
	}
}

func fixOriginClient(body string) *forge.FakeClient {
	return &forge.FakeClient{PullRequestInfos: map[string]forge.PullRequestInfo{
		"org/repo/42": {Number: 42, HeadRepo: "org/repo", BaseRepo: "org/repo", Body: body},
	}}
}

func TestFetchFixJiraOrigin(t *testing.T) {
	for _, tc := range []struct {
		name, repo, status string
		number             int
		client             *forge.FakeClient
		conn               jiraConn
	}{
		{"available", "org/repo", "available", 42, fixOriginClient(fixOriginBody), jiraTracking(testJiraSite, "")},
		{"explicit connection", "org/repo", "available", 42, fixOriginClient(fixOriginBody), explicitJiraConn(testJiraSite+"/", "")},
		{"absent", "org/repo", "no_origin", 42, fixOriginClient(""), jiraTracking(testJiraSite, "")},
		{"bad repo", "repo", "unavailable", 42, fixOriginClient(fixOriginBody), jiraTracking(testJiraSite, "")},
		{"bad number", "org/repo", "unavailable", 0, fixOriginClient(fixOriginBody), jiraTracking(testJiraSite, "")},
		{"lookup fails", "org/repo", "unavailable", 43, fixOriginClient(fixOriginBody), jiraTracking(testJiraSite, "")},
		{"no connection", "org/repo", "unavailable", 42, fixOriginClient(fixOriginBody), jiraConn{}},
		{"wrong tenant", "org/repo", "tenant_mismatch", 42, fixOriginClient(fixOriginBody), jiraTracking("https://other.atlassian.net", "")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := fetchFixJiraOrigin(context.Background(), tc.client, tc.repo, tc.number, tc.conn)
			assert.Equal(t, tc.status, origin.Status)
		})
	}
	client := fixOriginClient(fixOriginBody)
	info := client.PullRequestInfos["org/repo/42"]
	info.HeadRepo = "fork/repo"
	client.PullRequestInfos["org/repo/42"] = info
	assert.Equal(t, "fork", fetchFixJiraOrigin(context.Background(), client, "org/repo", 42, jiraTracking(testJiraSite, "")).Status)
	assert.Equal(t, "unavailable", fetchFixJiraOrigin(context.Background(), nil, "org/repo", 42, jiraConn{}).Status)
}

func TestGateFixJiraProvider(t *testing.T) {
	for _, tc := range []struct {
		name, agent, platform, body, status string
		offline, selected, clientError      bool
	}{
		{"GitHub", "fix", "github", fixOriginBody, "available", false, true, false},
		{"local default", "fix", "", fixOriginBody, "available", false, true, false},
		{"GitLab", "fix", "gitlab", fixOriginBody, "available", false, true, false},
		{"no origin", "fix", "github", "", "no_origin", false, true, false},
		{"invalid origin", "fix", "github", fixOriginMarker, "invalid_origin", false, true, false},
		{"offline", "fix", "github", fixOriginBody, "unavailable", true, true, false},
		{"no credentials", "fix", "github", fixOriginBody, "unavailable", false, true, true},
		{"no provider", "fix", "github", fixOriginBody, "not_configured", false, false, false},
		{"code unchanged", "code", "github", fixOriginBody, "", false, true, false},
		{"triage unchanged", "triage", "jira", fixOriginBody, "", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &harness.Harness{Providers: []string{"openai"}}
			resolved := &resolve.ResolveResult{}
			if tc.selected {
				h.Providers = append(h.Providers, "jira", "local-jira")
				resolved.Providers = []resolve.ResolvedProvider{{Def: harness.ProviderDef{Name: "local-jira", Type: jiraProviderType}}}
			}
			calls := 0
			origin, err := gateFixJiraProvider(context.Background(), tc.agent, tc.platform, t.TempDir(), 0, tc.offline, h, resolved,
				jiraTracking(testJiraSite, ""), jiraEnv(map[string]string{"REPO_FULL_NAME": "org/repo", "PR_NUMBER": "42"}),
				func() (forge.Client, error) {
					calls++
					if tc.clientError {
						return nil, errors.New("no credential")
					}
					return fixOriginClient(tc.body), nil
				})
			require.NoError(t, err)
			if tc.status == "" {
				assert.Nil(t, origin)
				assert.Contains(t, h.Providers, "jira")
				assert.Zero(t, calls)
				return
			}
			require.NotNil(t, origin)
			assert.Equal(t, tc.status, origin.Status)
			if tc.status == "available" {
				assert.Contains(t, h.Providers, "jira")
				require.Len(t, resolved.Providers, 1)
			} else {
				assert.Equal(t, []string{"openai"}, h.Providers)
				assert.Empty(t, resolved.Providers)
			}
			if tc.offline || !tc.selected {
				assert.Zero(t, calls)
			}
		})
	}
}

func TestGateFixJiraLocalProvider(t *testing.T) {
	for _, body := range []string{fixOriginBody, "No origin"} {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "custom-jira.yaml"), []byte("name: custom-jira\ntype: fullsend-jira\n"), 0o600))
		h := &harness.Harness{Providers: []string{"custom-jira"}}
		origin, err := gateFixJiraProvider(context.Background(), "fix", "github", dir, 0, false, h, &resolve.ResolveResult{},
			jiraTracking(testJiraSite, ""), jiraEnv(map[string]string{"REPO_FULL_NAME": "org/repo", "PR_NUMBER": "42"}),
			func() (forge.Client, error) { return fixOriginClient(body), nil })
		require.NoError(t, err)
		assert.Equal(t, readFixJiraOrigin(body).Status, origin.Status)
		assert.Equal(t, origin.Status == "available", slices.Contains(h.Providers, "custom-jira"))
	}
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "broken.yaml"), []byte("invalid: ["), 0o600))
	_, err := gateFixJiraProvider(context.Background(), "fix", "github", dir, 0, false, &harness.Harness{Providers: []string{"broken"}}, &resolve.ResolveResult{},
		jiraConn{}, os.Getenv, nil)
	require.ErrorContains(t, err, "loading fix provider definitions")
}

func TestGateFixJiraTargetNumber(t *testing.T) {
	for _, tc := range []struct {
		name, platform string
		number         int
		env            map[string]string
	}{
		{"status flag", "github", 42, map[string]string{"PR_NUMBER": "99"}},
		{"GitLab MR", "gitlab", 0, map[string]string{"MR_NUMBER": "42"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.env["REPO_FULL_NAME"] = "org/repo"
			h := &harness.Harness{Providers: []string{"jira"}}
			origin, err := gateFixJiraProvider(context.Background(), "fix", tc.platform, t.TempDir(), tc.number, false, h, &resolve.ResolveResult{},
				jiraTracking(testJiraSite, ""), jiraEnv(tc.env), func() (forge.Client, error) { return fixOriginClient(fixOriginBody), nil })
			require.NoError(t, err)
			assert.Equal(t, "available", origin.Status)
		})
	}
}

func TestResolveFixJiraOriginCommand(t *testing.T) {
	for _, platform := range []string{"github", "gitlab"} {
		for _, configText := range []string{
			"tracker:\n  jira:\n    base_url: https://example.atlassian.net\n    project: PROJ\n",
			"connections:\n  jira:\n    kind: jira\n    base_url: https://example.atlassian.net\n",
		} {
			t.Run(platform+configText[:7], func(t *testing.T) {
				srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					assert.Equal(t, http.MethodGet, r.Method)
					if platform == "github" {
						assert.Equal(t, "/repos/org/repo/pulls/42", r.URL.Path)
						_ = json.NewEncoder(w).Encode(map[string]any{"number": 42, "body": fixOriginBody,
							"head": map[string]any{"repo": map[string]any{"full_name": "org/repo"}},
							"base": map[string]any{"repo": map[string]any{"full_name": "org/repo"}}})
					} else {
						assert.Contains(t, r.URL.Path, "merge_requests/42")
						_ = json.NewEncoder(w).Encode(map[string]any{"iid": 42, "description": fixOriginBody, "source_project_id": 1, "target_project_id": 1})
					}
				}))
				t.Cleanup(srv.Close)
				old := http.DefaultTransport
				http.DefaultTransport = srv.Client().Transport
				t.Cleanup(func() { http.DefaultTransport = old })
				t.Setenv("GH_TOKEN", "fixture-token")
				t.Setenv("GITLAB_TOKEN", "fixture-token")
				t.Setenv("GITHUB_API_URL", srv.URL)
				t.Setenv("GITLAB_API_URL", srv.URL)
				dir := t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(configText), 0o600))
				var out bytes.Buffer
				cmd := newResolveFixJiraOriginCmd()
				cmd.SetOut(&out)
				cmd.SetArgs([]string{"--repo", "org/repo", "--pr", "42", "--forge", platform, "--fullsend-dir", dir})
				require.NoError(t, cmd.Execute())
				var origin fixJiraOrigin
				require.NoError(t, json.Unmarshal(out.Bytes(), &origin))
				assert.Equal(t, "available", origin.Status)
				assert.NotContains(t, out.String(), "fixture-token")
				assert.NotContains(t, out.String(), "Description")
			})
		}
	}
}

func TestResolveFixJiraOriginCommandUnavailable(t *testing.T) {
	for _, args := range [][]string{
		{"--repo", "bad", "--pr", "42"},
		{"--repo", "org/repo", "--pr", "0"},
		{"--repo", "org/repo", "--pr", "42", "--forge", "jira"},
	} {
		cmd := newResolveFixJiraOriginCmd()
		cmd.SetArgs(args)
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		assert.Error(t, cmd.Execute())
	}
	dir := t.TempDir()
	for _, data := range []string{"", "bad: ["} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(data), 0o600))
		cmd := newResolveFixJiraOriginCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"--repo", "org/repo", "--pr", "42", "--fullsend-dir", dir})
		require.NoError(t, cmd.Execute())
		assert.JSONEq(t, `{"status":"unavailable"}`, out.String())
	}
}

func TestFixJiraOriginEnvironment(t *testing.T) {
	origin := readFixJiraOrigin(fixOriginBody)
	assert.Contains(t, origin.envLine(), "export FULLSEND_JIRA_ORIGIN=")
	assert.NotContains(t, origin.envLine(), "Description")
	assert.True(t, isReservedSandboxKey(envJiraOrigin))
	assert.True(t, runnerSecretNameRefused(envJiraOrigin))
	// A valid marker uses the same canonical connection on either config path.
	for _, body := range []string{"tracker:\n  jira:\n    base_url: " + testJiraSite + "\n    project: PROJ\n", "connections:\n  jira:\n    kind: jira\n    base_url: " + testJiraSite + "\n"} {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(body), 0o600))
		cfg, err := config.LoadConfig(dir, config.LoadOpts{})
		require.NoError(t, err)
		got := fetchFixJiraOrigin(context.Background(), fixOriginClient(fixOriginBody), "org/repo", 42, lookupJiraConn(cfg))
		assert.Equal(t, "available", got.Status, body)
	}
}

func TestRunAgentFixJiraProviderGate(t *testing.T) {
	for _, platform := range []string{"github", "gitlab"} {
		for _, body := range []string{fixOriginBody, "No Jira origin", fixOriginMarker} {
			t.Run(platform+"/"+readFixJiraOrigin(body).Status, func(t *testing.T) {
				unsetJiraToken(t)
				t.Setenv("GITHUB_ACTIONS", "false")
				t.Setenv("GH_TOKEN", "fixture-forge-token")
				t.Setenv("GITLAB_TOKEN", "stale-token")
				t.Setenv(forge.SecretGitLabCoderToken, "selected-coder-token")
				t.Setenv("GITHUB_EVENT_PATH", "")
				t.Setenv("REPO_FULL_NAME", "org/repo")
				t.Setenv("PR_NUMBER", "42")
				t.Setenv("FULLSEND_JIRA_CLIENT_ID", testJiraClientID)
				t.Setenv("FULLSEND_JIRA_CLIENT_SECRET", testJiraClientSecret)
				calls := stubJiraProvider(t, time.Hour, nil)
				prServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if platform == "gitlab" {
						assert.Contains(t, r.URL.Path, "merge_requests/42")
						assert.Equal(t, "selected-coder-token", r.Header.Get("PRIVATE-TOKEN"), "origin lookup must follow role selection")
						_ = json.NewEncoder(w).Encode(map[string]any{"iid": 42, "description": body, "source_project_id": 1, "target_project_id": 1})
						return
					}
					assert.Equal(t, "/repos/org/repo/pulls/42", r.URL.Path)
					_ = json.NewEncoder(w).Encode(map[string]any{"number": 42, "body": body,
						"head": map[string]any{"repo": map[string]any{"full_name": "org/repo"}},
						"base": map[string]any{"repo": map[string]any{"full_name": "org/repo"}}})
				}))
				t.Cleanup(prServer.Close)
				old := http.DefaultTransport
				http.DefaultTransport = prServer.Client().Transport
				t.Cleanup(func() { http.DefaultTransport = old })
				t.Setenv("GITHUB_API_URL", prServer.URL)
				t.Setenv("GITLAB_API_URL", prServer.URL)
				t.Setenv("CI_SERVER_URL", prServer.URL)
				jiraServer := newTenantInfoServer(t, http.StatusOK, nil)
				jiraURL, err := url.Parse(jiraServer.URL)
				require.NoError(t, err)
				jiraClient := jiraServer.Client()
				transport := jiraClient.Transport
				jiraClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					r = r.Clone(r.Context())
					r.URL.Scheme, r.URL.Host = jiraURL.Scheme, jiraURL.Host
					return transport.RoundTrip(r)
				})
				oldOptions := jiraScopedTestOptions
				jiraScopedTestOptions = []jira.Option{jira.WithHTTPClient(jiraClient)}
				t.Cleanup(func() { jiraScopedTestOptions = oldOptions })
				dir := writeJiraFullsendDir(t, "jira", nil)
				harnessPath := filepath.Join(dir, "harness", "code.yaml")
				harnessData, err := os.ReadFile(harnessPath)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(harnessPath, bytes.ReplaceAll(harnessData, []byte("role: test"), []byte("role: coder")), 0o600))
				require.NoError(t, os.Rename(filepath.Join(dir, "harness", "code.yaml"), filepath.Join(dir, "harness", "fix.yaml")))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("agents:\n  - harness/fix.yaml\n"+testJiraTrackerConfig), 0o600))
				log := recordingProvidersStub(t)
				var output bytes.Buffer
				err = runAgent(context.Background(), "fix", dir, "", t.TempDir(), fakeSandboxBinary(t), nil, false, "", platform, "",
					resolveFlags{maxDepth: 10, maxResources: 50}, statusOpts{}, ui.New(&output), false, runOverrideFlags{})
				require.Error(t, err, "the fake sandbox stops execution after creation")
				data, readErr := os.ReadFile(log)
				require.NoError(t, readErr, output.String()+err.Error())
				lines := strings.Split(string(data), "\n")
				if readFixJiraOrigin(body).Status == "available" {
					assert.Equal(t, int32(1), calls.mints.Load(), output.String()+err.Error())
					require.Len(t, calls.creates, 1)
					assert.Contains(t, string(data), "--provider jira-")
				} else {
					assert.Zero(t, calls.mints.Load(), "an absent/invalid origin must never mint Jira credentials")
					assert.Empty(t, calls.creates)
					for _, line := range linesWithPrefix(lines, "sandbox create ") {
						assert.NotContains(t, line, "--provider jira")
					}
				}
				assert.NotContains(t, string(data), testJiraClientSecret)
				assert.NotContains(t, output.String(), body)
			})
		}
	}
}
