package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
		{"custom host", strings.Replace(fixOriginBody, "example.atlassian.net", "jira.example.com", 1), "available"},
		{"query", strings.Replace(fixOriginBody, `/browse/PROJ-42"`, `/browse/PROJ-42?x=1"`, 1), "invalid_origin"},
		{"context path", strings.Replace(fixOriginBody, "/browse/", "/jira/browse/", 1), "available"},
		{"nested context path", strings.Replace(fixOriginBody, "/browse/", "/a/b/browse/", 1), "available"},
		{"dot segments", strings.Replace(fixOriginBody, "/browse/", "/jira/../browse/", 1), "invalid_origin"},
		{"empty segment", strings.Replace(fixOriginBody, "/browse/", "/jira//browse/", 1), "invalid_origin"},
		{"encoded path", strings.Replace(fixOriginBody, "/browse/", "/ji%72a/browse/", 1), "invalid_origin"},
		{"browse is not the final segment", strings.Replace(fixOriginBody, "/browse/PROJ-42", "/browse/PROJ-42/extra", 1), "invalid_origin"},
		{"key under another segment", strings.Replace(fixOriginBody, "/browse/PROJ-42", "/other/PROJ-42", 1), "invalid_origin"},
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
		{"single-line pre after marker", fixOriginBody + "\n\n<pre>x</pre>\n", "available"},
		{"single-line pre before footer", "<pre>x</pre>\n\n" + fixOriginBody, "available"},
		{"single-line script after marker", fixOriginBody + "\n\n<script>x</script>\n", "available"},
		{"single-line script before footer", "<script>x</script>\n\n" + fixOriginBody, "available"},
		{"single-line XML after marker", fixOriginBody + "\n\n<?xml version=\"1.0\"?>\n", "available"},
		{"single-line XML before footer", "<?xml version=\"1.0\"?>\n\n" + fixOriginBody, "available"},
		{"single-line declaration after marker", fixOriginBody + "\n\n<!DOCTYPE html>\n", "available"},
		{"single-line declaration before footer", "<!DOCTYPE html>\n\n" + fixOriginBody, "available"},
		{"single-line CDATA after marker", fixOriginBody + "\n\n<![CDATA[x]]>\n", "available"},
		{"single-line CDATA before footer", "<![CDATA[x]]>\n\n" + fixOriginBody, "available"},
		{"single-line comment after marker", fixOriginBody + "\n\n<!-- note -->\n", "available"},
		{"single-line comment before footer", "<!-- note -->\n\n" + fixOriginBody, "available"},
		{"unclosed single-line pre", fixOriginBody + "\n\n<pre>x\n", "invalid_origin"},
		{"unclosed single-line XML", fixOriginBody + "\n\n<?xml version=\"1.0\"\n", "invalid_origin"},
		{"unclosed single-line declaration", fixOriginBody + "\n\n<!DOCTYPE html\n", "invalid_origin"},
		{"unclosed single-line CDATA", fixOriginBody + "\n\n<![CDATA[x\n", "invalid_origin"},
		{"unclosed single-line script", fixOriginBody + "\n\n<script>x\n", "invalid_origin"},
		{"multi-line pre", fixOriginBody + "\n\n<pre>\nx\n</pre>\n", "available"},
		{"multi-line comment", fixOriginBody + "\n\n<!--\nnote\n-->\n", "available"},
		{"multi-line XML", fixOriginBody + "\n\n<?xml\nversion=\"1.0\"?>\n", "available"},
		{"multi-line declaration", fixOriginBody + "\n\n<!DOCTYPE\nhtml>\n", "available"},
		{"multi-line CDATA", fixOriginBody + "\n\n<![CDATA[\nx\n]]>\n", "available"},
		{"unclosed multi-line pre", fixOriginBody + "\n\n<pre>\nx\ny\n", "invalid_origin"},
		{"unclosed multi-line CDATA", fixOriginBody + "\n\n<![CDATA[\nx\ny\n", "invalid_origin"},
		{"unclosed HTML before footer", "<pre>\n\n" + fixOriginBody, "invalid_origin"},
		{"invalid fence closer", "```\nexample\n``` trailing\n" + fixOriginBody, "no_origin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := readFixJiraOrigin(tc.body)
			assert.Equal(t, tc.status, origin.Status)
			if origin.Status == "available" {
				assert.Equal(t, "PROJ-42", origin.Key)
				wantURL := testJiraSite + "/browse/PROJ-42"
				switch tc.name {
				case "custom host":
					wantURL = "https://jira.example.com/browse/PROJ-42"
				case "context path":
					wantURL = testJiraSite + "/jira/browse/PROJ-42"
				case "nested context path":
					wantURL = testJiraSite + "/a/b/browse/PROJ-42"
				}
				assert.Equal(t, wantURL, origin.URL)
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
			origin := fetchFixJiraOrigin(context.Background(), tc.client, tc.repo, tc.number, tc.conn, nil)
			assert.Equal(t, tc.status, origin.Status)
		})
	}
	for _, mutate := range []func(*forge.PullRequestInfo){
		func(p *forge.PullRequestInfo) { p.HeadRepo = "fork/repo" },
		func(p *forge.PullRequestInfo) { p.BaseRepo = "other/repo" },
		func(p *forge.PullRequestInfo) { p.IsFork = true },
	} {
		client := fixOriginClient(fixOriginBody)
		info := client.PullRequestInfos["org/repo/42"]
		mutate(&info)
		client.PullRequestInfos["org/repo/42"] = info
		assert.Equal(t, "fork", fetchFixJiraOrigin(context.Background(), client, "org/repo", 42, jiraTracking(testJiraSite, ""), nil).Status)
	}

	assert.Equal(t, "unavailable", fetchFixJiraOrigin(context.Background(), nil, "org/repo", 42, jiraConn{}, nil).Status)
}

// The marker's context path is validated relative to the trusted
// connection's base path, never on its own.
func TestFetchFixJiraOriginContextPath(t *testing.T) {
	const site = "https://jira.example.com"
	marker := func(path string) string {
		return strings.ReplaceAll(fixOriginBody, "/browse/PROJ-42", path+"/browse/PROJ-42")
	}
	for _, tc := range []struct{ name, base, path, status string }{
		{"matching context path", site + "/jira", "/jira", "available"},
		{"trailing slash in connection", site + "/jira/", "/jira", "available"},
		{"nested context path", site + "/a/b", "/a/b", "available"},
		{"root site", site, "", "available"},
		{"marker omits context path", site + "/jira", "", "tenant_mismatch"},
		{"connection omits context path", site, "/jira", "tenant_mismatch"},
		{"different context path", site + "/jira", "/other", "tenant_mismatch"},
		{"sibling prefix", site + "/jira", "/jira2", "tenant_mismatch"},
		{"extra marker segment", site + "/jira", "/jira/extra", "tenant_mismatch"},
		{"different host", "https://other.example.com/jira", "/jira", "tenant_mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := strings.ReplaceAll(marker(tc.path), testJiraSite, site)
			origin := fetchFixJiraOrigin(context.Background(), fixOriginClient(body), "org/repo", 42, explicitJiraConn(tc.base, ""), nil)
			assert.Equal(t, tc.status, origin.Status)
			if tc.status == "available" {
				assert.Equal(t, "PROJ-42", origin.Key)
				assert.Equal(t, site+tc.path+"/browse/PROJ-42", origin.URL)
			} else {
				assert.Empty(t, origin.Key)
				assert.Empty(t, origin.URL)
			}
		})
	}
}

func TestFixJiraOriginConnectionCompatibility(t *testing.T) {
	for _, site := range []string{"https://nested.example.atlassian.net", "https://jira.example.com"} {
		body := strings.ReplaceAll(fixOriginBody, testJiraSite, site)
		body = strings.ReplaceAll(body, "PROJ-42", "OLD_PROJ-42")
		got := fetchFixJiraOrigin(context.Background(), fixOriginClient(body), "org/repo", 42, explicitJiraConn(site, ""), nil)
		assert.Equal(t, "available", got.Status)
		assert.Equal(t, "OLD_PROJ-42", got.Key)
		got = fetchFixJiraOrigin(context.Background(), fixOriginClient(body), "org/repo", 42, explicitJiraConn(testJiraSite, ""), nil)
		assert.Equal(t, "tenant_mismatch", got.Status)
	}
	for _, raw := range []string{"http://jira.example.com", "https://user@jira.example.com", "https://jira.example.com?token=x", "https://jira.example.com#fragment"} {
		assert.Equal(t, "invalid_origin", readFixJiraOrigin(strings.ReplaceAll(fixOriginBody, testJiraSite, raw)).Status)
	}
}

func TestGateFixJiraProviderPrecedence(t *testing.T) {
	for _, localJira := range []bool{false, true} {
		t.Run(fmt.Sprint(localJira), func(t *testing.T) {
			dir := t.TempDir()
			localType, remoteType := "unrelated", jiraProviderType
			if localJira {
				localType, remoteType = remoteType, localType
			}
			require.NoError(t, os.WriteFile(filepath.Join(dir, "alias.yaml"), []byte("name: alias\ntype: "+localType+"\n"), 0o600))
			h := &harness.Harness{Providers: []string{"alias"}}
			resolved := &resolve.ResolveResult{Providers: []resolve.ResolvedProvider{{Def: harness.ProviderDef{Name: "alias", Type: remoteType}}}}
			lookups := 0
			origin, plan, err := gateFixJiraProvider(context.Background(), "fix", "github", dir, 42, false, h, resolved,
				jiraTracking(testJiraSite, ""), jiraEnv(map[string]string{"REPO_FULL_NAME": "org/repo"}),
				func() (forge.Client, error) { lookups++; return fixOriginClient("No origin"), nil }, nil)
			require.NoError(t, err)
			assert.Empty(t, resolved.Providers, "a shadowed remote must never become active")
			if localJira {
				assert.Equal(t, "no_origin", origin.Status)
				assert.Empty(t, h.Providers)
				assert.Empty(t, plan.all)
				assert.Equal(t, 1, lookups)
			} else {
				assert.Equal(t, "not_configured", origin.Status)
				assert.Equal(t, []string{"alias"}, h.Providers)
				require.Len(t, plan.all, 1)
				assert.Equal(t, "unrelated", plan.all[0].Type)
				assert.Zero(t, lookups)
			}
		})
	}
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
			origin, _, err := gateFixJiraProvider(context.Background(), tc.agent, tc.platform, t.TempDir(), 0, tc.offline, h, resolved,
				jiraTracking(testJiraSite, ""), jiraEnv(map[string]string{"REPO_FULL_NAME": "org/repo", "PR_NUMBER": "42"}),
				func() (forge.Client, error) {
					calls++
					if tc.clientError {
						return nil, errors.New("no credential")
					}
					return fixOriginClient(tc.body), nil
				}, nil)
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

func TestGateFixJiraProviderFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name, agent, platform string
		harness               harness.Harness
		gated                 bool
		status                string
		lookups               int
	}{
		{"Forgejo fix", "fix", "forgejo", harness.Harness{}, true, "unavailable", 0},
		{"unknown forge fix", "fix", "other", harness.Harness{}, true, "unavailable", 0},
		{"derived fix on GitHub", "fix-extra", "github", harness.Harness{Agent: "/work/agents/fix.md"}, true, "available", 1},
		{"derived fix on Forgejo", "fix-extra", "forgejo", harness.Harness{Agent: "agents/fix.md"}, true, "unavailable", 0},
		{"derived fix from URL", "team-fix", "forgejo", harness.Harness{Agent: "https://example.com/agents/fix.md#sha256=abc"}, true, "unavailable", 0},
		{"derived fix on GitLab", "team-fix", "gitlab", harness.Harness{Agent: "agents/fix.md"}, true, "available", 1},
		{"coder role alone is not a fix agent", "team-code", "forgejo", harness.Harness{Role: "coder", Agent: "agents/code.md"}, false, "", 0},
		{"coder role on GitHub is unchanged", "code", "github", harness.Harness{Role: "coder", Agent: "agents/code.md"}, false, "", 0},
		{"unrelated agent file", "custom", "forgejo", harness.Harness{Agent: "agents/prefix-fix.md"}, false, "", 0},
		{"triage is unchanged", "triage", "forgejo", harness.Harness{Role: "triage", Agent: "agents/triage.md"}, false, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := tc.harness
			h.Providers = []string{"openai", "jira"}
			resolved := &resolve.ResolveResult{Providers: []resolve.ResolvedProvider{{Def: harness.ProviderDef{Name: "jira", Type: jiraProviderType}}}}
			lookups := 0
			origin, _, err := gateFixJiraProvider(context.Background(), tc.agent, tc.platform, t.TempDir(), 0, false, &h, resolved,
				jiraTracking(testJiraSite, ""), jiraEnv(map[string]string{"REPO_FULL_NAME": "org/repo", "PR_NUMBER": "42"}),
				func() (forge.Client, error) { lookups++; return fixOriginClient(fixOriginBody), nil }, nil)
			require.NoError(t, err)
			assert.Equal(t, tc.lookups, lookups)
			if !tc.gated {
				assert.Nil(t, origin)
				assert.Equal(t, []string{"openai", "jira"}, h.Providers)
				assert.Len(t, resolved.Providers, 1)
				return
			}
			require.NotNil(t, origin)
			assert.Equal(t, tc.status, origin.Status)
			if tc.status == "available" {
				assert.Contains(t, h.Providers, "jira")
			} else {
				assert.Equal(t, []string{"openai"}, h.Providers)
				assert.Empty(t, resolved.Providers, "a gated run must never keep a Jira provider")
			}
		})
	}
}

func TestValidFixRepo(t *testing.T) {
	for _, tc := range []struct {
		platform, repo string
		ok             bool
	}{
		{"github", "org/repo", true},
		{"github", "org/my.repo_1-x", true},
		{"github", "org/repo/extra", false},
		{"github", "org", false},
		{"github", "/repo", false},
		{"github", "org/", false},
		{"github", "org/..", false},
		{"github", "org/re po", false},
		{"github", "org/repo?x=1", false},
		{"gitlab", "group/project", true},
		{"gitlab", "group/sub/project", true},
		{"gitlab", "a/b/c/d", true},
		{"gitlab", "group", false},
		{"gitlab", "group//project", false},
		{"gitlab", "group/../project", false},
		{"gitlab", "group/sub/", false},
	} {
		assert.Equal(t, tc.ok, validFixRepo(tc.platform, tc.repo), "%s %q", tc.platform, tc.repo)
	}
}

func TestGateFixJiraRejectsMalformedRepository(t *testing.T) {
	for _, tc := range []struct{ platform, repo, status string }{
		{"github", "org/repo/extra", "unavailable"},
		{"github", "org", "unavailable"},
		{"gitlab", "group/sub/repo", "available"},
	} {
		t.Run(tc.platform+" "+tc.repo, func(t *testing.T) {
			h := &harness.Harness{Providers: []string{"jira"}}
			client := fixOriginClient(fixOriginBody)
			client.PullRequestInfos[tc.repo+"/42"] = client.PullRequestInfos["org/repo/42"]
			info := client.PullRequestInfos[tc.repo+"/42"]
			info.HeadRepo, info.BaseRepo = tc.repo, tc.repo
			client.PullRequestInfos[tc.repo+"/42"] = info
			lookups := 0
			origin, _, err := gateFixJiraProvider(context.Background(), "fix", tc.platform, t.TempDir(), 42, false, h, &resolve.ResolveResult{},
				jiraTracking(testJiraSite, ""), jiraEnv(map[string]string{"REPO_FULL_NAME": tc.repo}),
				func() (forge.Client, error) { lookups++; return client, nil }, nil)
			require.NoError(t, err)
			assert.Equal(t, tc.status, origin.Status)
			if tc.status != "available" {
				assert.Empty(t, h.Providers)
				assert.Zero(t, lookups, "a malformed repository must not reach the forge")
			} else {
				assert.Equal(t, 1, lookups)
			}
		})
	}
}

func TestGateFixJiraLocalProvider(t *testing.T) {
	for _, body := range []string{fixOriginBody, "No origin"} {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "custom-jira.yaml"), []byte("name: custom-jira\ntype: fullsend-jira\n"), 0o600))
		h := &harness.Harness{Providers: []string{"custom-jira"}}
		origin, _, err := gateFixJiraProvider(context.Background(), "fix", "github", dir, 0, false, h, &resolve.ResolveResult{},
			jiraTracking(testJiraSite, ""), jiraEnv(map[string]string{"REPO_FULL_NAME": "org/repo", "PR_NUMBER": "42"}),
			func() (forge.Client, error) { return fixOriginClient(body), nil }, nil)
		require.NoError(t, err)
		assert.Equal(t, readFixJiraOrigin(body).Status, origin.Status)
		assert.Equal(t, origin.Status == "available", slices.Contains(h.Providers, "custom-jira"))
	}
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "broken.yaml"), []byte("invalid: ["), 0o600))
	_, _, err := gateFixJiraProvider(context.Background(), "fix", "github", dir, 0, false, &harness.Harness{Providers: []string{"broken"}}, &resolve.ResolveResult{},
		jiraConn{}, os.Getenv, nil, nil)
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
			origin, _, err := gateFixJiraProvider(context.Background(), "fix", tc.platform, t.TempDir(), tc.number, false, h, &resolve.ResolveResult{},
				jiraTracking(testJiraSite, ""), jiraEnv(tc.env), func() (forge.Client, error) { return fixOriginClient(fixOriginBody), nil }, nil)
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
				dir := t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(configText), 0o600))
				var out bytes.Buffer
				lookups := 0
				cmd := newResolveFixJiraOriginCmd(func(gotPlatform, token, baseURL string) (forge.Client, error) {
					lookups++
					assert.Equal(t, platform, gotPlatform)
					assert.Empty(t, token)
					assert.Empty(t, baseURL)
					return fixOriginClient(fixOriginBody), nil
				})
				cmd.SetOut(&out)
				cmd.SetArgs([]string{"--repo", "org/repo", "--pr", "42", "--forge", platform, "--fullsend-dir", dir})
				require.NoError(t, cmd.Execute())
				var origin fixJiraOrigin
				require.NoError(t, json.Unmarshal(out.Bytes(), &origin))
				assert.Equal(t, "available", origin.Status)
				assert.Equal(t, 1, lookups)
				assert.NotContains(t, out.String(), "Description")
			})
		}
	}
}

func TestResolveFixJiraOriginCommandUnavailable(t *testing.T) {
	for _, args := range [][]string{
		{"--repo", "bad", "--pr", "42"},
		{"--repo", "org/repo/extra", "--pr", "42"},
		{"--repo", "org/repo/extra", "--pr", "42", "--forge", "github"},
		{"--repo", "group", "--pr", "42", "--forge", "gitlab"},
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
		got := fetchFixJiraOrigin(context.Background(), fixOriginClient(fixOriginBody), "org/repo", 42, lookupJiraConn(cfg), nil)
		assert.Equal(t, "available", got.Status, body)
	}
}

func TestRunAgentFixJiraProviderGate(t *testing.T) {
	for _, platform := range []string{"github", "gitlab"} {
		for _, tc := range []struct{ body, failure string }{
			{fixOriginBody, ""}, {"No Jira origin", ""}, {fixOriginMarker, ""}, {fixOriginBody, "discovery"}, {fixOriginBody, "token"},
		} {
			body := tc.body
			t.Run(platform+"/"+readFixJiraOrigin(body).Status+"/"+tc.failure, func(t *testing.T) {
				clearFixJiraEnvironment(t)
				t.Setenv("GITHUB_ACTIONS", "false")
				t.Setenv("GITLAB_TOKEN", "stale-token")
				t.Setenv(forge.SecretGitLabCoderToken, "selected-coder-token")
				t.Setenv("GITHUB_EVENT_PATH", "")
				t.Setenv("REPO_FULL_NAME", "org/repo")
				t.Setenv("PR_NUMBER", "42")
				t.Setenv("FULLSEND_JIRA_CLIENT_ID", testJiraClientID)
				t.Setenv("FULLSEND_JIRA_CLIENT_SECRET", testJiraClientSecret)
				calls := stubJiraProvider(t, time.Hour, func(int32) error {
					if tc.failure == "token" {
						return errors.New("fixture mint rejection")
					}
					return nil
				})
				dir := writeJiraFullsendDir(t, "jira", nil)
				harnessPath := filepath.Join(dir, "harness", "code.yaml")
				harnessData, err := os.ReadFile(harnessPath)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(harnessPath, bytes.ReplaceAll(harnessData, []byte("role: test"), []byte("role: coder")), 0o600))
				require.NoError(t, os.Rename(filepath.Join(dir, "harness", "code.yaml"), filepath.Join(dir, "harness", "fix.yaml")))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("agents:\n  - harness/fix.yaml\n"+testJiraTrackerConfig), 0o600))
				log := recordingProvidersStub(t)
				t.Setenv("GH_TOKEN", "fixture-forge-token")
				policyFile := newRunPolicyPath(t)
				var output bytes.Buffer
				err = runAgent(context.Background(), "fix", dir, "", t.TempDir(), fakeSandboxBinary(t), nil, false, "", platform, "",
					resolveFlags{maxDepth: 10, maxResources: 50}, statusOpts{}, ui.New(&output), false, runOverrideFlags{artifactPolicyFile: policyFile}, fixJiraDependencies{
						newClient: func() (forge.Client, error) {
							if platform == "gitlab" {
								assert.Equal(t, "selected-coder-token", os.Getenv("GITLAB_TOKEN"), "lookup must follow role selection")
							} else {
								assert.Equal(t, "fixture-forge-token", os.Getenv("GH_TOKEN"))
							}
							return fixOriginClient(body), nil
						},
						discover: func(context.Context, jira.ScopedConfig) (string, error) {
							if tc.failure == "discovery" {
								return "", errors.New("fixture discovery outage")
							}
							return "https://api.atlassian.com/ex/jira/" + testJiraCloudID, nil
						},
					})
				if tc.failure != "" {
					require.Error(t, err)
					if tc.failure == "discovery" {
						assert.Contains(t, err.Error(), "Jira-enabled fix: required Jira connection initialization failed")
						assert.Zero(t, calls.mints.Load())
						_, statErr := os.Stat(policyFile)
						assert.True(t, os.IsNotExist(statErr), "startup failed before the artifact policy was recorded")
					} else {
						assert.Contains(t, err.Error(), "fixture mint rejection")
						assert.Equal(t, int32(1), calls.mints.Load())
					}
					assert.Empty(t, calls.creates)
					return
				}
				policy, policyErr := readRunArtifactPolicy(policyFile)
				require.NoError(t, policyErr)
				assert.Equal(t, readFixJiraOrigin(body).Status == "available", policy.JiraAccess)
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

// Invalid artifact settings must not stop startup: the runner records content
// "none" and the real Jira-access decision, and the agent still starts.
func TestRunAgentInvalidArtifactSettingsContinue(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		jira       bool
	}{{"ordinary", "No Jira origin", false}, {"jira-enabled", fixOriginBody, true}} {
		t.Run(tc.name, func(t *testing.T) {
			clearFixJiraEnvironment(t)
			t.Setenv("GITHUB_ACTIONS", "false")
			t.Setenv("GITHUB_EVENT_PATH", "")
			t.Setenv("REPO_FULL_NAME", "org/repo")
			t.Setenv("PR_NUMBER", "42")
			t.Setenv("FULLSEND_JIRA_CLIENT_ID", testJiraClientID)
			t.Setenv("FULLSEND_JIRA_CLIENT_SECRET", testJiraClientSecret)
			t.Setenv("GH_TOKEN", "fixture-forge-token")
			stubJiraProvider(t, time.Hour, func(int32) error { return nil })
			dir := writeJiraFullsendDir(t, "jira", nil)
			harnessPath := filepath.Join(dir, "harness", "code.yaml")
			harnessData, err := os.ReadFile(harnessPath)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(harnessPath, bytes.ReplaceAll(harnessData, []byte("role: test"), []byte("role: coder")), 0o600))
			require.NoError(t, os.Rename(harnessPath, filepath.Join(dir, "harness", "fix.yaml")))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"),
				[]byte("agents:\n  - harness/fix.yaml\n"+testJiraTrackerConfig+"artifacts:\n  content: unsafe\n"), 0o600))
			log := recordingProvidersStub(t)
			policyFile := newRunPolicyPath(t)
			var output bytes.Buffer
			err = runAgent(context.Background(), "fix", dir, "", t.TempDir(), fakeSandboxBinary(t), nil, false, "", "github", "",
				resolveFlags{maxDepth: 10, maxResources: 50}, statusOpts{}, ui.New(&output), false, runOverrideFlags{artifactPolicyFile: policyFile}, fixJiraDependencies{
					newClient: func() (forge.Client, error) { return fixOriginClient(tc.body), nil },
					discover: func(context.Context, jira.ScopedConfig) (string, error) {
						return "https://api.atlassian.com/ex/jira/" + testJiraCloudID, nil
					},
				})
			require.Error(t, err, "the fake sandbox stops execution after creation")
			assert.NotContains(t, err.Error(), "artifacts.content", "invalid artifact settings must not stop startup")
			_, statErr := os.Stat(log)
			require.NoError(t, statErr, "startup must reach sandbox creation: "+output.String()+err.Error())
			assert.Contains(t, output.String(), "recording artifact content")
			policy, policyErr := readRunArtifactPolicy(policyFile)
			require.NoError(t, policyErr)
			assert.Equal(t, "none", policy.Content)
			assert.Equal(t, tc.jira, policy.JiraAccess)
			_, outDir, artifact := prepareFixture(t, "artifacts:\n  content: unsafe\n")
			_, err = runPrepareArtifacts(outDir, artifact, dir, "", &bytes.Buffer{}, policyFile)
			require.Error(t, err)
			assert.Empty(t, preparedFiles(t, artifact), "artifacts stay withheld")
		})
	}
}

// Clear both credential modes and legacy metadata before applying each fixture.
func clearFixJiraEnvironment(t *testing.T) {
	t.Helper()
	for _, key := range []string{"FULLSEND_JIRA_TOKEN", "FULLSEND_JIRA_EMAIL", "FULLSEND_JIRA_CLIENT_ID", "FULLSEND_JIRA_CLIENT_SECRET", "JIRA_TOKEN", "JIRA_USER_EMAIL", "JIRA_BASE_URL", "JIRA_API_URL", envJiraOrigin} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDerivedFixWithOverriddenPromptRemainsGated(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "base.yaml"), []byte("agent: agents/fix.md\nrole: coder\nproviders: [jira]\n"), 0600))
	file := filepath.Join(dir, "custom.yaml")
	require.NoError(t, os.WriteFile(file, []byte("base: base.yaml\nagent: agents/custom.md\nrole: coder\n"), 0600))
	h, _, err := harness.LoadWithBase(context.Background(), file, harness.ComposeOpts{})
	require.NoError(t, err)
	require.True(t, isFixAgent("custom", h))
	origin, _, err := gateFixJiraProvider(context.Background(), "custom", "forgejo", t.TempDir(), 42, false, h, &resolve.ResolveResult{}, jiraConn{}, jiraEnv(nil), func() (forge.Client, error) { t.Fatal("unsupported forge must not query origin"); return nil, nil }, nil)
	require.NoError(t, err)
	require.NotNil(t, origin)
	assert.Equal(t, "unavailable", origin.Status)
	assert.Empty(t, h.Providers)
}

// Endpoint validation must run before the parsed URLs are dereferenced.
func TestFetchFixJiraOriginMalformedConnectionFailsClosed(t *testing.T) {
	for _, base := range []string{"", "://", "jira.example.com", "https://[broken", "https://example.atlassian.net:%zz"} {
		got := fetchFixJiraOrigin(context.Background(), fixOriginClient(fixOriginBody), "org/repo", 42, explicitJiraConn(base, ""), nil)
		assert.Equal(t, "unavailable", got.Status)
	}
}

func TestFetchFixJiraOriginPorts(t *testing.T) {
	for _, tc := range []struct{ name, base, marker, status string }{
		{"default implicit", "https://jira.example.com", "https://jira.example.com", "available"},
		{"default explicit marker", "https://jira.example.com", "https://jira.example.com:443", "available"},
		{"default explicit connection", "https://jira.example.com:443", "https://jira.example.com", "available"},
		{"padded default port", "https://jira.example.com:00443", "https://jira.example.com", "available"},
		{"explicit default both", "https://jira.example.com:443", "https://jira.example.com:443", "available"},
		{"matching nondefault", "https://jira.example.com:8443", "https://jira.example.com:8443", "available"},
		{"hostname case", "https://JIRA.example.com:8443", "https://jira.EXAMPLE.com:8443", "available"},
		{"context path", "https://jira.example.com:8443/jira/", "https://jira.example.com:8443/jira", "available"},
		{"default context path", "https://jira.example.com:443/jira", "https://jira.example.com/jira", "available"},
		{"different ports", "https://jira.example.com:8443", "https://jira.example.com:9443", "tenant_mismatch"},
		{"missing marker port", "https://jira.example.com:8443", "https://jira.example.com", "tenant_mismatch"},
		{"missing connection port", "https://jira.example.com", "https://jira.example.com:8443", "tenant_mismatch"},
		{"context mismatch", "https://jira.example.com:8443/jira", "https://jira.example.com:8443/other", "tenant_mismatch"},
		{"wrong host", "https://jira.example.com:8443", "https://other.example.com:8443", "tenant_mismatch"},
		{"non numeric", "https://jira.example.com", "https://jira.example.com:abc", "invalid_origin"},
		{"empty port", "https://jira.example.com", "https://jira.example.com:", "invalid_origin"},
		{"zero port", "https://jira.example.com", "https://jira.example.com:0", "invalid_origin"},
		{"out of range", "https://jira.example.com", "https://jira.example.com:65536", "invalid_origin"},
		{"overflow", "https://jira.example.com", "https://jira.example.com:999999999999999999999", "invalid_origin"},
		{"invalid connection port", "https://jira.example.com:65536", "https://jira.example.com", "tenant_mismatch"},
		{"empty connection port", "https://jira.example.com:", "https://jira.example.com", "tenant_mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := strings.ReplaceAll(fixOriginBody, testJiraSite, tc.marker)
			got := fetchFixJiraOrigin(context.Background(), fixOriginClient(body), "org/repo", 42, explicitJiraConn(tc.base, ""), nil)
			assert.Equal(t, tc.status, got.Status)
			if tc.status == "available" {
				assert.Equal(t, "PROJ-42", got.Key)
				assert.Equal(t, tc.marker+"/browse/PROJ-42", got.URL)
			} else {
				assert.Empty(t, got.Key)
				assert.Empty(t, got.URL)
			}
		})
	}
}
