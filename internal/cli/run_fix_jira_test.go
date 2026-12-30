package cli

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/resolve"
	"github.com/fullsend-ai/fullsend/internal/sandbox"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

const fixOriginTestKey = "test-only-jira-origin-hmac-key-with-more-than-32-bytes"
const fixOriginMarker = `<!-- fullsend:work-item {"source":"jira","key":"PROJ-42","url":"https://example.atlassian.net/browse/PROJ-42","signature":"placeholder"} -->`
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
			if got, want := origin.Status, tc.status; got != want {
				t.Errorf("origin.Status = %v, want %v", got, want)
			}
			if origin.Status == "available" {
				if origin.Source != "jira" {
					t.Errorf("source = %q, want jira", origin.Source)
				}
				if got, want := origin.Key, "PROJ-42"; got != want {
					t.Errorf("origin.Key = %v, want %v", got, want)
				}
				wantURL := testJiraSite + "/browse/PROJ-42"
				switch tc.name {
				case "custom host":
					wantURL = "https://jira.example.com/browse/PROJ-42"
				case "context path":
					wantURL = testJiraSite + "/jira/browse/PROJ-42"
				case "nested context path":
					wantURL = testJiraSite + "/a/b/browse/PROJ-42"
				}
				if got, want := origin.URL, wantURL; got != want {
					t.Errorf("origin.URL = %v, want %v", got, want)
				}
			} else {
				if n := len(origin.Key); n != 0 {
					t.Errorf("len(origin.Key) = %d, want 0", n)
				}
				if n := len(origin.URL); n != 0 {
					t.Errorf("len(origin.URL) = %d, want 0", n)
				}
			}
		})
	}
}

func fixOriginClient(body string) *forge.FakeClient {
	return fixOriginClientForPlatform(body, "github")
}

func fixOriginClientForPlatform(body, platform string) *forge.FakeClient {
	if platform == "" {
		platform = "github"
	}
	return fixOriginClientFor(body, platform, "org/repo")
}

func fixOriginClientFor(body, platform, repo string) *forge.FakeClient {
	body = signedFixOriginBody(body, platform, repo)
	return &forge.FakeClient{PullRequestInfos: map[string]forge.PullRequestInfo{
		repo + "/42": {Number: 42, HeadRepo: repo, BaseRepo: repo, Body: body},
	}}
}

func signedFixOriginBody(body, platform, repo string) string {
	start := workItemMarkerStart.FindStringIndex(body)
	if start == nil {
		return body
	}
	end := strings.Index(body[start[0]:], "-->")
	if end < 0 {
		return body
	}
	markerText := body[start[0] : start[0]+end+3]
	match := workItemMarker.FindStringSubmatch(markerText)
	if match == nil {
		return body
	}
	var record map[string]string
	if err := json.Unmarshal([]byte(match[1]), &record); err != nil {
		return body
	}
	origin := fixJiraOrigin{Source: record["source"], Key: record["key"], URL: record["url"]}
	mac := hmac.New(sha256.New, []byte(fixOriginTestKey))
	_, _ = mac.Write(fixJiraOriginSignaturePayload(platform, repo, 42, origin))
	record["signature"] = base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	signed, err := json.Marshal(record)
	if err != nil {
		return body
	}
	marker := "<!-- fullsend:work-item " + string(signed) + " -->"
	return strings.Replace(body, match[0], marker, 1)
}

func TestFetchFixJiraOrigin(t *testing.T) {
	t.Setenv(envJiraOriginHMACKey, fixOriginTestKey)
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
			if got, want := origin.Status, tc.status; got != want {
				t.Errorf("origin.Status = %v, want %v", got, want)
			}
		})
	}
	for _, tc := range []struct {
		name   string
		mutate func(*forge.PullRequestInfo)
	}{
		{"different head repository", func(p *forge.PullRequestInfo) { p.HeadRepo = "fork/repo" }},
		{"different base repository", func(p *forge.PullRequestInfo) { p.BaseRepo = "other/repo" }},
		{"forge reports fork", func(p *forge.PullRequestInfo) { p.IsFork = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fixOriginClient(fixOriginBody)
			info := client.PullRequestInfos["org/repo/42"]
			tc.mutate(&info)
			client.PullRequestInfos["org/repo/42"] = info
			if got, want := fetchFixJiraOrigin(context.Background(), client, "org/repo", 42, jiraTracking(testJiraSite, ""), nil).Status, "fork"; got != want {
				t.Errorf("fetchFixJiraOrigin = %v, want %v", got, want)
			}
		})
	}

	if got, want := fetchFixJiraOrigin(context.Background(), nil, "org/repo", 42, jiraConn{}, nil).Status, "unavailable"; got != want {
		t.Errorf("fetchFixJiraOrigin = %v, want %v", got, want)
	}
}

func TestFetchFixJiraOriginRequiresBoundSignature(t *testing.T) {
	t.Setenv(envJiraOriginHMACKey, fixOriginTestKey)
	valid := fixOriginClient(fixOriginBody)
	info := valid.PullRequestInfos["org/repo/42"]
	info.Body = strings.Replace(info.Body, `"url":"https://example.atlassian.net/browse/PROJ-42"`, `"url":"https://other.atlassian.net/browse/PROJ-42"`, 1)
	valid.PullRequestInfos["org/repo/42"] = info
	if got, want := fetchFixJiraOrigin(context.Background(), valid, "org/repo", 42, jiraTracking(testJiraSite, ""), nil).Status, "invalid_origin"; got != want {
		t.Errorf("tampered origin status = %q, want %q", got, want)
	}
	for _, tc := range []struct {
		name, platform, repo string
		client               *forge.FakeClient
	}{
		{"wrong forge", "gitlab", "org/repo", fixOriginClient(fixOriginBody)},
		{"wrong repository", "github", "other/repo", fixOriginClient(fixOriginBody)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := tc.client
			if tc.repo == "other/repo" {
				info := client.PullRequestInfos["org/repo/42"]
				client.PullRequestInfos = map[string]forge.PullRequestInfo{"other/repo/42": info}
				info.HeadRepo, info.BaseRepo = "other/repo", "other/repo"
				client.PullRequestInfos["other/repo/42"] = info
			}
			got := fetchFixJiraOriginForPlatform(context.Background(), client, tc.platform, tc.repo, 42, jiraTracking(testJiraSite, ""), nil)
			if got.Status != "invalid_origin" {
				t.Errorf("origin status = %q, want invalid_origin", got.Status)
			}
		})
	}
	t.Run("missing key", func(t *testing.T) {
		t.Setenv(envJiraOriginHMACKey, "")
		got := fetchFixJiraOrigin(context.Background(), fixOriginClient(fixOriginBody), "org/repo", 42, jiraTracking(testJiraSite, ""), nil)
		if got.Status != "invalid_origin" {
			t.Errorf("origin status = %q, want invalid_origin", got.Status)
		}
	})
}

// The marker's context path is validated relative to the trusted
// connection's base path, never on its own.
func TestFetchFixJiraOriginContextPath(t *testing.T) {
	t.Setenv(envJiraOriginHMACKey, fixOriginTestKey)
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
			if got, want := origin.Status, tc.status; got != want {
				t.Errorf("origin.Status = %v, want %v", got, want)
			}
			if tc.status == "available" {
				if got, want := origin.Key, "PROJ-42"; got != want {
					t.Errorf("origin.Key = %v, want %v", got, want)
				}
				if got, want := origin.URL, site+tc.path+"/browse/PROJ-42"; got != want {
					t.Errorf("origin.URL = %v, want %v", got, want)
				}
			} else {
				if n := len(origin.Key); n != 0 {
					t.Errorf("len(origin.Key) = %d, want 0", n)
				}
				if n := len(origin.URL); n != 0 {
					t.Errorf("len(origin.URL) = %d, want 0", n)
				}
			}
		})
	}
}

func TestFixJiraOriginConnectionCompatibility(t *testing.T) {
	t.Setenv(envJiraOriginHMACKey, fixOriginTestKey)
	for _, site := range []string{"https://nested.example.atlassian.net", "https://jira.example.com"} {
		body := strings.ReplaceAll(fixOriginBody, testJiraSite, site)
		body = strings.ReplaceAll(body, "PROJ-42", "OLD_PROJ-42")
		got := fetchFixJiraOrigin(context.Background(), fixOriginClient(body), "org/repo", 42, explicitJiraConn(site, ""), nil)
		if got, want := got.Status, "available"; got != want {
			t.Errorf("got.Status = %v, want %v", got, want)
		}
		if got, want := got.Key, "OLD_PROJ-42"; got != want {
			t.Errorf("got.Key = %v, want %v", got, want)
		}
		got = fetchFixJiraOrigin(context.Background(), fixOriginClient(body), "org/repo", 42, explicitJiraConn(testJiraSite, ""), nil)
		if got, want := got.Status, "tenant_mismatch"; got != want {
			t.Errorf("got.Status = %v, want %v", got, want)
		}
	}
	for _, raw := range []string{"http://jira.example.com", "https://user@jira.example.com", "https://jira.example.com?token=x", "https://jira.example.com#fragment"} {
		if got, want := readFixJiraOrigin(strings.ReplaceAll(fixOriginBody, testJiraSite, raw)).Status, "invalid_origin"; got != want {
			t.Errorf("readFixJiraOrigin = %v, want %v", got, want)
		}
	}
}

func TestGateFixJiraProviderPrecedence(t *testing.T) {
	t.Setenv(envJiraOriginHMACKey, fixOriginTestKey)
	for _, localJira := range []bool{false, true} {
		t.Run(fmt.Sprint(localJira), func(t *testing.T) {
			dir := t.TempDir()
			localType, remoteType := "unrelated", jiraProviderType
			if localJira {
				localType, remoteType = remoteType, localType
			}
			if err := os.WriteFile(filepath.Join(dir, "alias.yaml"), []byte("name: alias\ntype: "+localType+"\n"), 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			h := &harness.Harness{Providers: []string{"alias"}}
			resolved := &resolve.ResolveResult{Providers: []resolve.ResolvedProvider{{Def: harness.ProviderDef{Name: "alias", Type: remoteType}}}}
			lookups := 0
			origin, plan, err := gateFixJiraProvider(context.Background(), "fix", "github", dir, 42, false, h, resolved,
				jiraTracking(testJiraSite, ""), jiraEnv(map[string]string{"REPO_FULL_NAME": "org/repo"}),
				func() (forge.Client, error) { lookups++; return fixOriginClient("No origin"), nil }, nil)
			if err != nil {
				t.Fatalf("%v", err)
			}
			if n := len(resolved.Providers); n != 0 {
				t.Errorf("len(resolved.Providers) = %d, want 0: a shadowed remote must never become active", n)
			}
			if localJira {
				if got, want := origin.Status, "no_origin"; got != want {
					t.Errorf("origin.Status = %v, want %v", got, want)
				}
				if n := len(h.Providers); n != 0 {
					t.Errorf("len(h.Providers) = %d, want 0", n)
				}
				if n := len(plan.all); n != 0 {
					t.Errorf("len(plan.all) = %d, want 0", n)
				}
				if got, want := lookups, 1; got != want {
					t.Errorf("lookups = %v, want %v", got, want)
				}
			} else {
				if got, want := origin.Status, "not_configured"; got != want {
					t.Errorf("origin.Status = %v, want %v", got, want)
				}
				if got, want := h.Providers, []string{"alias"}; !reflect.DeepEqual(got, want) {
					t.Errorf("h.Providers = %v, want %v", got, want)
				}
				if n := len(plan.all); n != 1 {
					t.Fatalf("len(plan.all) = %d, want 1", n)
				}
				if got, want := plan.all[0].Type, "unrelated"; got != want {
					t.Errorf("got %v, want %v", got, want)
				}
				if got := lookups; got != 0 {
					t.Errorf("lookups = %v, want 0", got)
				}
			}
		})
	}
}

func TestGateFixJiraProvider(t *testing.T) {
	t.Setenv(envJiraOriginHMACKey, fixOriginTestKey)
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
					return fixOriginClientForPlatform(tc.body, tc.platform), nil
				}, nil)
			if err != nil {
				t.Fatalf("%v", err)
			}
			if tc.status == "" {
				if got := origin; got != nil {
					t.Errorf("origin = %v, want nil", got)
				}
				if got, part := h.Providers, "jira"; !slices.Contains(got, part) {
					t.Errorf("missing %q in %q", part, got)
				}
				if got := calls; got != 0 {
					t.Errorf("calls = %v, want 0", got)
				}
				return
			}
			if got := origin; got == nil {
				t.Fatalf("origin = %v, want non-nil", got)
			}
			if got, want := origin.Status, tc.status; got != want {
				t.Errorf("origin.Status = %v, want %v", got, want)
			}
			if tc.status == "available" {
				if got, want := h.Providers, []string{"openai", "jira", "local-jira"}; !reflect.DeepEqual(got, want) {
					t.Errorf("h.Providers = %v, want %v", got, want)
				}
				if got, want := resolved.Providers, []resolve.ResolvedProvider{{Def: harness.ProviderDef{Name: "local-jira", Type: jiraProviderType}}}; !reflect.DeepEqual(got, want) {
					t.Errorf("resolved.Providers = %v, want %v", got, want)
				}
			} else {
				if got, want := h.Providers, []string{"openai"}; !reflect.DeepEqual(got, want) {
					t.Errorf("h.Providers = %v, want %v", got, want)
				}
				if n := len(resolved.Providers); n != 0 {
					t.Errorf("len(resolved.Providers) = %d, want 0", n)
				}
			}
			if tc.offline || !tc.selected {
				if got := calls; got != 0 {
					t.Errorf("calls = %v, want 0", got)
				}
			}
		})
	}
}

func TestGateFixJiraProviderFailsClosed(t *testing.T) {
	t.Setenv(envJiraOriginHMACKey, fixOriginTestKey)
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
				func() (forge.Client, error) {
					lookups++
					return fixOriginClientForPlatform(fixOriginBody, tc.platform), nil
				}, nil)
			if err != nil {
				t.Fatalf("%v", err)
			}
			if got, want := lookups, tc.lookups; got != want {
				t.Errorf("lookups = %v, want %v", got, want)
			}
			if !tc.gated {
				if got := origin; got != nil {
					t.Errorf("origin = %v, want nil", got)
				}
				if got, want := h.Providers, []string{"openai", "jira"}; !reflect.DeepEqual(got, want) {
					t.Errorf("h.Providers = %v, want %v", got, want)
				}
				if n := len(resolved.Providers); n != 1 {
					t.Errorf("len(resolved.Providers) = %d, want 1", n)
				}
				return
			}
			if got := origin; got == nil {
				t.Fatalf("origin = %v, want non-nil", got)
			}
			if got, want := origin.Status, tc.status; got != want {
				t.Errorf("origin.Status = %v, want %v", got, want)
			}
			if tc.status == "available" {
				if got, want := h.Providers, []string{"openai", "jira"}; !reflect.DeepEqual(got, want) {
					t.Errorf("h.Providers = %v, want %v", got, want)
				}
				if got, want := resolved.Providers, []resolve.ResolvedProvider{{Def: harness.ProviderDef{Name: "jira", Type: jiraProviderType}}}; !reflect.DeepEqual(got, want) {
					t.Errorf("resolved.Providers = %v, want %v", got, want)
				}
			} else {
				if got, want := h.Providers, []string{"openai"}; !reflect.DeepEqual(got, want) {
					t.Errorf("h.Providers = %v, want %v", got, want)
				}
				if n := len(resolved.Providers); n != 0 {
					t.Errorf("len(resolved.Providers) = %d, want 0: a gated run must never keep a Jira provider", n)
				}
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
		if got, want := validFixRepo(tc.platform, tc.repo), tc.ok; got != want {
			t.Errorf("validFixRepo = %v, want %v: %s %q", got, want, tc.platform, tc.repo)
		}
	}
}

func TestGateFixJiraRejectsMalformedRepository(t *testing.T) {
	t.Setenv(envJiraOriginHMACKey, fixOriginTestKey)
	for _, tc := range []struct{ platform, repo, status string }{
		{"github", "org/repo/extra", "unavailable"},
		{"github", "org", "unavailable"},
		{"gitlab", "group/sub/repo", "available"},
	} {
		t.Run(tc.platform+" "+tc.repo, func(t *testing.T) {
			h := &harness.Harness{Providers: []string{"jira"}}
			client := fixOriginClientFor(fixOriginBody, tc.platform, tc.repo)
			lookups := 0
			origin, _, err := gateFixJiraProvider(context.Background(), "fix", tc.platform, t.TempDir(), 42, false, h, &resolve.ResolveResult{},
				jiraTracking(testJiraSite, ""), jiraEnv(map[string]string{"REPO_FULL_NAME": tc.repo}),
				func() (forge.Client, error) { lookups++; return client, nil }, nil)
			if err != nil {
				t.Fatalf("%v", err)
			}
			if got, want := origin.Status, tc.status; got != want {
				t.Errorf("origin.Status = %v, want %v", got, want)
			}
			if tc.status != "available" {
				if n := len(h.Providers); n != 0 {
					t.Errorf("len(h.Providers) = %d, want 0", n)
				}
				if got := lookups; got != 0 {
					t.Errorf("lookups = %v, want 0: a malformed repository must not reach the forge", got)
				}
			} else {
				if got, want := lookups, 1; got != want {
					t.Errorf("lookups = %v, want %v", got, want)
				}
			}
		})
	}
}

func TestGateFixJiraLocalProvider(t *testing.T) {
	t.Setenv(envJiraOriginHMACKey, fixOriginTestKey)
	for _, tc := range []struct {
		body, status string
		providers    []string
	}{
		{fixOriginBody, "available", []string{"custom-jira"}},
		{"No origin", "no_origin", []string{}},
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "custom-jira.yaml"), []byte("name: custom-jira\ntype: fullsend-jira\n"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		h := &harness.Harness{Providers: []string{"custom-jira"}}
		origin, _, err := gateFixJiraProvider(context.Background(), "fix", "github", dir, 0, false, h, &resolve.ResolveResult{},
			jiraTracking(testJiraSite, ""), jiraEnv(map[string]string{"REPO_FULL_NAME": "org/repo", "PR_NUMBER": "42"}),
			func() (forge.Client, error) { return fixOriginClient(tc.body), nil }, nil)
		if err != nil {
			t.Fatalf("%v", err)
		}
		if got, want := origin.Status, tc.status; got != want {
			t.Errorf("origin.Status = %v, want %v", got, want)
		}
		if got, want := h.Providers, tc.providers; !reflect.DeepEqual(got, want) {
			t.Errorf("h.Providers = %v, want %v", got, want)
		}
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "broken.yaml"), []byte("invalid: ["), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	_, _, err := gateFixJiraProvider(context.Background(), "fix", "github", dir, 0, false, &harness.Harness{Providers: []string{"broken"}}, &resolve.ResolveResult{},
		jiraConn{}, os.Getenv, nil, nil)
	if err, want := err, "loading fix provider definitions"; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v, want substring %q", err, want)
	}
}

func TestGateFixJiraTargetNumber(t *testing.T) {
	t.Setenv(envJiraOriginHMACKey, fixOriginTestKey)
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
				jiraTracking(testJiraSite, ""), jiraEnv(tc.env), func() (forge.Client, error) { return fixOriginClientForPlatform(fixOriginBody, tc.platform), nil }, nil)
			if err != nil {
				t.Fatalf("%v", err)
			}
			if got, want := origin.Status, "available"; got != want {
				t.Errorf("origin.Status = %v, want %v", got, want)
			}
		})
	}
}

func TestResolveFixJiraOriginCommand(t *testing.T) {
	t.Setenv(envJiraOriginHMACKey, fixOriginTestKey)
	for _, platform := range []string{"github", "gitlab"} {
		for _, configText := range []string{
			"tracker:\n  jira:\n    base_url: https://example.atlassian.net\n    project: PROJ\n",
			"connections:\n  jira:\n    kind: jira\n    base_url: https://example.atlassian.net\n",
		} {
			t.Run(platform+configText[:7], func(t *testing.T) {
				dir := t.TempDir()
				if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(configText), 0o600); err != nil {
					t.Fatalf("WriteFile: %v", err)
				}
				var out bytes.Buffer
				lookups := 0
				cmd := newResolveFixJiraOriginCmd(func(gotPlatform, token, baseURL string) (forge.Client, error) {
					lookups++
					if got, want := gotPlatform, platform; got != want {
						t.Errorf("gotPlatform = %v, want %v", got, want)
					}
					if n := len(token); n != 0 {
						t.Errorf("len(token) = %d, want 0", n)
					}
					if n := len(baseURL); n != 0 {
						t.Errorf("len(baseURL) = %d, want 0", n)
					}
					return fixOriginClientForPlatform(fixOriginBody, platform), nil
				})
				cmd.SetOut(&out)
				cmd.SetArgs([]string{"--repo", "org/repo", "--pr", "42", "--forge", platform, "--fullsend-dir", dir})
				if err := cmd.Execute(); err != nil {
					t.Fatalf("Execute: %v", err)
				}
				var origin fixJiraOrigin
				if err := json.Unmarshal(out.Bytes(), &origin); err != nil {
					t.Fatalf("Unmarshal: %v", err)
				}
				if got, want := origin.Status, "available"; got != want {
					t.Errorf("origin.Status = %v, want %v", got, want)
				}
				if got, want := lookups, 1; got != want {
					t.Errorf("lookups = %v, want %v", got, want)
				}
				if got, part := out.String(), "Description"; strings.Contains(got, part) {
					t.Errorf("unexpected %q in %q", part, got)
				}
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
		if err := cmd.Execute(); err == nil {
			t.Errorf("expected an error from Execute")
		}
	}
	dir := t.TempDir()
	for _, data := range []string{"", "bad: ["} {
		if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(data), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		cmd := newResolveFixJiraOriginCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"--repo", "org/repo", "--pr", "42", "--fullsend-dir", dir})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if got, want := decodedJiraTestJSON(t, out.String()), decodedJiraTestJSON(t, `{"status":"unavailable"}`); !reflect.DeepEqual(got, want) {
			t.Errorf("JSON = %v, want %v", got, want)
		}
	}
}

func TestFixJiraOriginEnvironment(t *testing.T) {
	t.Setenv(envJiraOriginHMACKey, fixOriginTestKey)
	origin := readFixJiraOrigin(fixOriginBody)
	// Source the export in a fresh shell and compare its decoded fields.
	checkFixJiraStagedOrigin(t, "printf '%s\\n' "+shellQuote(origin.envLine())+" > "+shellQuote(sandbox.SandboxWorkspace+"/.env"), "available")
	if strings.Contains(origin.envLine(), "Description") {
		t.Error("origin export contains PR description text")
	}
	if !isReservedSandboxKey(envJiraOrigin) {
		t.Error("Jira origin must be reserved in the sandbox")
	}
	if !runnerSecretNameRefused(envJiraOrigin) {
		t.Error("runner secrets must refuse the Jira origin name")
	}
	for _, body := range []string{"tracker:\n  jira:\n    base_url: " + testJiraSite + "\n    project: PROJ\n", "connections:\n  jira:\n    kind: jira\n    base_url: " + testJiraSite + "\n"} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.LoadConfig(dir, config.LoadOpts{})
		if err != nil {
			t.Fatal(err)
		}
		got := fetchFixJiraOrigin(context.Background(), fixOriginClient(fixOriginBody), "org/repo", 42, lookupJiraConn(cfg), nil)
		if got.Status != "available" {
			t.Errorf("origin status = %q, want available for config %q", got.Status, body)
		}
	}
}

func TestRunAgentFixJiraProviderGate(t *testing.T) {
	t.Setenv(envJiraOriginHMACKey, fixOriginTestKey)
	if testing.Short() {
		t.Skip("executes sandbox startup fixtures")
	}
	for _, platform := range []string{"github", "gitlab"} {
		for _, tc := range []struct{ body, status, failure string }{
			{fixOriginBody, "available", ""}, {"No Jira origin", "no_origin", ""}, {fixOriginMarker, "invalid_origin", ""},
			{fixOriginBody, "available", "discovery"}, {fixOriginBody, "available", "token"},
		} {
			body := tc.body
			t.Run(platform+"/"+tc.status+"/"+tc.failure, func(t *testing.T) {
				clearFixJiraEnvironment(t)
				t.Setenv(envJiraOriginHMACKey, fixOriginTestKey)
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
				if err != nil {
					t.Fatalf("%v", err)
				}
				if err := os.WriteFile(harnessPath, bytes.ReplaceAll(harnessData, []byte("role: test"), []byte("role: coder")), 0o600); err != nil {
					t.Fatalf("WriteFile: %v", err)
				}
				if err := os.Rename(filepath.Join(dir, "harness", "code.yaml"), filepath.Join(dir, "harness", "fix.yaml")); err != nil {
					t.Fatalf("Rename: %v", err)
				}
				if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("agents:\n  - harness/fix.yaml\nartifacts:\n  content: metadata\n"+testJiraTrackerConfig), 0o600); err != nil {
					t.Fatalf("WriteFile: %v", err)
				}
				log := recordingProvidersStub(t)
				stagingFile := captureFixJiraStaging(t, log)
				t.Setenv("GH_TOKEN", "fixture-forge-token")
				policyFile := newRunPolicyPath(t)
				var output bytes.Buffer
				err = runAgent(context.Background(), "fix", dir, "", t.TempDir(), fakeSandboxBinary(t), nil, false, "", platform, "",
					resolveFlags{maxDepth: 10, maxResources: 50}, statusOpts{}, ui.New(&output), false, runOverrideFlags{artifactPolicyFile: policyFile}, fixJiraDependencies{
						newClient: func() (forge.Client, error) {
							if platform == "gitlab" {
								if got, want := os.Getenv("GITLAB_TOKEN"), "selected-coder-token"; got != want {
									t.Errorf("Getenv = %v, want %v: lookup must follow role selection", got, want)
								}
							} else {
								if got, want := os.Getenv("GH_TOKEN"), "fixture-forge-token"; got != want {
									t.Errorf("Getenv = %v, want %v", got, want)
								}
							}
							return fixOriginClientForPlatform(body, platform), nil
						},
						discover: func(context.Context, jira.ScopedConfig) (string, error) {
							if tc.failure == "discovery" {
								return "", errors.New("fixture discovery outage")
							}
							return "https://api.atlassian.com/ex/jira/" + testJiraCloudID, nil
						},
					})
				if tc.failure != "" {
					if err == nil {
						t.Fatalf("expected an error")
					}
					if tc.failure == "discovery" {
						if got, part := err.Error(), "Jira-enabled fix: required Jira connection initialization failed"; !strings.Contains(got, part) {
							t.Errorf("missing %q in %q", part, got)
						}
						if got := calls.mints.Load(); got != 0 {
							t.Errorf("value = %v, want 0", got)
						}
						_, statErr := os.Stat(policyFile)
						if !(os.IsNotExist(statErr)) {
							t.Errorf("expected os.IsNotExist(statErr) to be true: startup failed before the artifact policy was recorded")
						}
					} else {
						if got, part := err.Error(), "fixture mint rejection"; !strings.Contains(got, part) {
							t.Errorf("missing %q in %q", part, got)
						}
						if got, want := calls.mints.Load(), int32(1); got != want {
							t.Errorf("got %v, want %v", got, want)
						}
					}
					if n := len(calls.creates); n != 0 {
						t.Errorf("len(calls.creates) = %d, want 0", n)
					}
					return
				}
				policy, policyErr := readRunArtifactPolicy(policyFile)
				if err := policyErr; err != nil {
					t.Fatalf("policyErr: %v", err)
				}
				if got, want := policy, (runArtifactPolicy{Version: 1, Content: "metadata", JiraAccess: tc.status == "available"}); got != want {
					t.Errorf("policy = %v, want %v", got, want)
				}
				policyData, policyReadErr := os.ReadFile(policyFile)
				if err := policyReadErr; err != nil {
					t.Fatalf("policyReadErr: %v", err)
				}
				if got, want := decodedJiraTestJSON(t, string(policyData)), decodedJiraTestJSON(t, fmt.Sprintf(`{"version":1,"content":"metadata","jira_access":%t}`, tc.status == "available")); !reflect.DeepEqual(got, want) {
					t.Errorf("JSON = %v, want %v", got, want)
				}
				if err, want := err, "staging fix Jira origin"; err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("error = %v, want substring %q", err, want)
				}
				if err, want := err, "fixture-origin-staging-stop"; err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("error = %v, want substring %q", err, want)
				}
				staged, stagingErr := os.ReadFile(stagingFile)
				if err := stagingErr; err != nil {
					t.Fatalf("stagingErr: %v: startup must reach the origin staging command", err)
				}
				checkFixJiraStagedOrigin(t, string(staged), tc.status)
				data, readErr := os.ReadFile(log)
				if err := readErr; err != nil {
					t.Fatalf("readErr: %v: %s", err, output.String()+err.Error())
				}
				lines := strings.Split(string(data), "\n")
				if tc.status == "available" {
					if got, want := calls.mints.Load(), int32(1); got != want {
						t.Errorf("got %v, want %v: %s", got, want, output.String()+err.Error())
					}
					if n := len(calls.creates); n != 1 {
						t.Fatalf("len(calls.creates) = %d, want 1", n)
					}
					if got, part := string(data), "--provider jira-"; !strings.Contains(got, part) {
						t.Errorf("missing %q in %q", part, got)
					}
				} else {
					if got := calls.mints.Load(); got != 0 {
						t.Errorf("value = %v, want 0: an absent/invalid origin must never mint Jira credentials", got)
					}
					if n := len(calls.creates); n != 0 {
						t.Errorf("len(calls.creates) = %d, want 0", n)
					}
					for _, line := range linesWithPrefix(lines, "sandbox create ") {
						if got, part := line, "--provider jira"; strings.Contains(got, part) {
							t.Errorf("unexpected %q in %q", part, got)
						}
					}
				}
				if got, part := string(data), testJiraClientSecret; strings.Contains(got, part) {
					t.Errorf("unexpected %q in %q", part, got)
				}
				if got, part := output.String(), body; strings.Contains(got, part) {
					t.Errorf("unexpected %q in %q", part, got)
				}
			})
		}
	}
}

// Invalid artifact settings must not stop startup: the runner records content
// "none" and the real Jira-access decision, and the agent still starts.
func TestRunAgentInvalidArtifactSettingsContinue(t *testing.T) {
	t.Setenv(envJiraOriginHMACKey, fixOriginTestKey)
	if testing.Short() {
		t.Skip("executes sandbox startup fixtures")
	}
	for _, tc := range []struct {
		name, agent, body string
		jira              bool
	}{{"ordinary fix", "fix", "No Jira origin", false}, {"jira-enabled", "fix", fixOriginBody, true}, {"non-fix agent", "code", "No Jira origin", false}} {
		t.Run(tc.name, func(t *testing.T) {
			clearFixJiraEnvironment(t)
			t.Setenv(envJiraOriginHMACKey, fixOriginTestKey)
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
			if err != nil {
				t.Fatalf("%v", err)
			}
			if err := os.WriteFile(harnessPath, bytes.ReplaceAll(harnessData, []byte("role: test"), []byte("role: coder")), 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			if tc.agent != "code" {
				if err := os.Rename(harnessPath, filepath.Join(dir, "harness", tc.agent+".yaml")); err != nil {
					t.Fatalf("Rename: %v", err)
				}
			}
			if err := os.WriteFile(filepath.Join(dir, "config.yaml"),
				[]byte("agents:\n  - harness/"+tc.agent+".yaml\n"+testJiraTrackerConfig+"artifacts:\n  content: unsafe\n"), 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			log := recordingProvidersStub(t)
			policyFile := newRunPolicyPath(t)
			var output bytes.Buffer
			err = runAgent(context.Background(), tc.agent, dir, "", t.TempDir(), fakeSandboxBinary(t), nil, false, "", "github", "",
				resolveFlags{maxDepth: 10, maxResources: 50}, statusOpts{}, ui.New(&output), false, runOverrideFlags{artifactPolicyFile: policyFile}, fixJiraDependencies{
					newClient: func() (forge.Client, error) { return fixOriginClient(tc.body), nil },
					discover: func(context.Context, jira.ScopedConfig) (string, error) {
						return "https://api.atlassian.com/ex/jira/" + testJiraCloudID, nil
					},
				})
			if err == nil {
				t.Fatalf("expected an error: the fake sandbox stops execution after creation")
			}
			if got, part := err.Error(), "artifacts.content"; strings.Contains(got, part) {
				t.Errorf("unexpected %q in %q: invalid artifact settings must not stop startup", part, got)
			}
			_, statErr := os.Stat(log)
			if err := statErr; err != nil {
				t.Fatalf("statErr: %v: %s", err, "startup must reach sandbox creation: "+output.String()+err.Error())
			}
			if got, part := output.String(), "recording artifact content"; !strings.Contains(got, part) {
				t.Errorf("missing %q in %q", part, got)
			}
			policy, policyErr := readRunArtifactPolicy(policyFile)
			if err := policyErr; err != nil {
				t.Fatalf("policyErr: %v", err)
			}
			if got, want := policy.Content, "none"; got != want {
				t.Errorf("policy.Content = %v, want %v", got, want)
			}
			if got, want := policy.JiraAccess, tc.jira; got != want {
				t.Errorf("policy.JiraAccess = %v, want %v", got, want)
			}
			_, outDir, artifact := prepareFixture(t, "artifacts:\n  content: unsafe\n")
			_, err = runPrepareArtifacts(outDir, artifact, dir, "", &bytes.Buffer{}, policyFile)
			if err == nil {
				t.Fatalf("expected an error")
			}
			if n := len(preparedFiles(t, artifact)); n != 0 {
				t.Errorf("len(preparedFiles) = %d, want 0: artifacts stay withheld", n)
			}
		})
	}
}

// Clear both credential modes and legacy metadata before applying each fixture.
func clearFixJiraEnvironment(t *testing.T) {
	t.Helper()
	for _, key := range []string{"FULLSEND_JIRA_TOKEN", "FULLSEND_JIRA_EMAIL", "FULLSEND_JIRA_CLIENT_ID", "FULLSEND_JIRA_CLIENT_SECRET", envJiraOriginHMACKey, "JIRA_TOKEN", "JIRA_USER_EMAIL", "JIRA_BASE_URL", "JIRA_API_URL", envJiraOrigin} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDerivedFixWithOverriddenPromptRemainsGated(t *testing.T) {
	t.Setenv(envJiraOriginHMACKey, fixOriginTestKey)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "base.yaml"), []byte("agent: agents/fix.md\nrole: coder\nproviders: [jira]\n"), 0600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	file := filepath.Join(dir, "custom.yaml")
	if err := os.WriteFile(file, []byte("base: base.yaml\nagent: agents/custom.md\nrole: coder\n"), 0600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	h, _, err := harness.LoadWithBase(context.Background(), file, harness.ComposeOpts{})
	if err != nil {
		t.Fatalf("%v", err)
	}
	if !(isFixAgent("custom", h)) {
		t.Fatalf("expected isFixAgent(\"custom\", h) to be true")
	}
	origin, _, err := gateFixJiraProvider(context.Background(), "custom", "forgejo", t.TempDir(), 42, false, h, &resolve.ResolveResult{}, jiraConn{}, jiraEnv(nil), func() (forge.Client, error) { t.Fatal("unsupported forge must not query origin"); return nil, nil }, nil)
	if err != nil {
		t.Fatalf("%v", err)
	}
	if got := origin; got == nil {
		t.Fatalf("origin = %v, want non-nil", got)
	}
	if got, want := origin.Status, "unavailable"; got != want {
		t.Errorf("origin.Status = %v, want %v", got, want)
	}
	if n := len(h.Providers); n != 0 {
		t.Errorf("len(h.Providers) = %d, want 0", n)
	}
}

// Endpoint validation must run before the parsed URLs are dereferenced.
func TestFetchFixJiraOriginMalformedConnectionFailsClosed(t *testing.T) {
	t.Setenv(envJiraOriginHMACKey, fixOriginTestKey)
	for _, base := range []string{"", "://", "jira.example.com", "https://[broken", "https://example.atlassian.net:%zz"} {
		got := fetchFixJiraOrigin(context.Background(), fixOriginClient(fixOriginBody), "org/repo", 42, explicitJiraConn(base, ""), nil)
		if got, want := got.Status, "unavailable"; got != want {
			t.Errorf("got.Status = %v, want %v", got, want)
		}
	}
}

func TestFetchFixJiraOriginPorts(t *testing.T) {
	t.Setenv(envJiraOriginHMACKey, fixOriginTestKey)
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
			if got, want := got.Status, tc.status; got != want {
				t.Errorf("got.Status = %v, want %v", got, want)
			}
			if tc.status == "available" {
				if got, want := got.Key, "PROJ-42"; got != want {
					t.Errorf("got.Key = %v, want %v", got, want)
				}
				if got, want := got.URL, tc.marker+"/browse/PROJ-42"; got != want {
					t.Errorf("got.URL = %v, want %v", got, want)
				}
			} else {
				if n := len(got.Key); n != 0 {
					t.Errorf("len(got.Key) = %d, want 0", n)
				}
				if n := len(got.URL); n != 0 {
					t.Errorf("len(got.URL) = %d, want 0", n)
				}
			}
		})
	}
}

// captureFixJiraStaging lets bootstrap complete, then stops at the origin
// append. The startup test fails if the production staging block is removed.
func captureFixJiraStaging(t *testing.T, log string) string {
	t.Helper()
	bin := filepath.Dir(log)
	base := filepath.Join(bin, "openshell-base")
	if err := os.Rename(filepath.Join(bin, "openshell"), base); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	capture := filepath.Join(bin, "origin-command")
	script := `#!/bin/sh
case "$1 $2" in
  'sandbox upload') exit 0 ;;
  'sandbox exec')
    for last; do :; done
    case "$last" in
      "command -p cat '/sandbox/fullsend-jira/token'")
        printf '%s' ` + shellQuoteForTest(ph("v1_JIRA_TOKEN")) + `
        exit 0 ;;
      *FULLSEND_JIRA_ORIGIN*)
        printf '%s' "$last" > ` + shellQuoteForTest(capture) + `
        echo fixture-origin-staging-stop >&2
        exit 73 ;;
    esac
    exit 0 ;;
esac
exec ` + shellQuoteForTest(base) + ` "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "openshell"), []byte(script), 0o700); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return capture
}

func checkFixJiraStagedOrigin(t *testing.T, command, status string) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "env")
	// Execute the emitted append and source the result, checking shell quoting
	// as well as the exact JSON the sandbox would receive.
	command = strings.ReplaceAll(command, sandbox.SandboxWorkspace+"/.env", file)
	cmd := exec.Command("sh", "-c", command+"\n. "+shellQuote(file)+"\nprintf '%s' \"$FULLSEND_JIRA_ORIGIN\"")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, string(out))
	}
	want := `{"status":"` + status + `"}`
	if status == "available" {
		want = `{"status":"available","source":"jira","key":"PROJ-42","url":"https://example.atlassian.net/browse/PROJ-42"}`
	}
	if got, want := decodedJiraTestJSON(t, string(out)), decodedJiraTestJSON(t, want); !reflect.DeepEqual(got, want) {
		t.Errorf("JSON = %v, want %v", got, want)
	}
}

func TestFixJiraOriginReservedNameMigration(t *testing.T) {
	for _, key := range []string{envJiraOrigin, "fullsend_jira_origin"} {
		t.Run(key, func(t *testing.T) {
			h := &harness.Harness{Env: &harness.EnvConfig{Sandbox: map[string]string{
				key: "old-custom-value", "CUSTOM_JIRA_CONTEXT": "kept",
			}}}
			diags := reservedSandboxEnvDiagnostics(h)
			if n := len(diags); n != 1 {
				t.Fatalf("len(diags) = %d, want 1", n)
			}
			if got, want := diags[0].Severity, harness.SeverityWarning; got != want {
				t.Errorf("got %v, want %v", got, want)
			}
			if got, part := diags[0].Message, key; !strings.Contains(got, part) {
				t.Errorf("missing %q in %q", part, got)
			}
			if got, want := buildSandboxEnvLines(h), []string{"export CUSTOM_JIRA_CONTEXT='kept'"}; !reflect.DeepEqual(got, want) {
				t.Errorf("buildSandboxEnvLines = %v, want %v", got, want)
			}
		})
	}
}

func TestFixJiraOriginReservedOverrideFailsBeforeScript(t *testing.T) {
	if testing.Short() {
		t.Skip("executes startup fixtures")
	}
	for _, section := range []string{"runner", "sandbox"} {
		t.Run(section, func(t *testing.T) {
			usePreScriptStub(t)
			marker := filepath.Join(t.TempDir(), "pre-script")
			dir := newHarnessBlockRunDir(t, marker, "    harness:\n      env:\n        "+section+":\n          FULLSEND_JIRA_ORIGIN: old-custom-value\n")
			var output bytes.Buffer
			err := runRunnerSecretAgentTo(t, dir, &output)
			if err, want := err, "harness.env."+section+".FULLSEND_JIRA_ORIGIN: fullsend reserves this name"; err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %v, want substring %q", err, want)
			}
			if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("expected %q to be absent, stat error = %v", marker, err)
			}
		})
	}
}

func TestClearFixJiraEnvironmentRestoresCallerValues(t *testing.T) {
	for _, key := range []string{envJiraOrigin, envJiraOriginHMACKey, "FULLSEND_JIRA_TOKEN", "FULLSEND_JIRA_CLIENT_ID", "FULLSEND_JIRA_CLIENT_SECRET"} {
		t.Setenv(key, "caller-value")
		t.Run(key, func(t *testing.T) {
			clearFixJiraEnvironment(t)
			_, present := os.LookupEnv(key)
			if present {
				t.Errorf("expected present to be false")
			}
		})
		if got, want := os.Getenv(key), "caller-value"; got != want {
			t.Errorf("Getenv = %v, want %v: subtest cleanup must restore the parent environment", got, want)
		}
	}
}

func TestResolveFixJiraRepoDiagnostics(t *testing.T) {
	for _, tc := range []struct{ platform, repo, want string }{
		{"github", "org/repo/extra", "--repo must be in GitHub owner/repository format"},
		{"gitlab", "group", "--repo must be a GitLab namespace/project path (nested namespaces are supported)"},
	} {
		t.Run(tc.platform, func(t *testing.T) {
			cmd := newResolveFixJiraOriginCmd()
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			cmd.SetArgs([]string{"--repo", tc.repo, "--pr", "42", "--forge", tc.platform})
			if err, want := cmd.Execute(), tc.want; err == nil || err.Error() != want {
				t.Fatalf("error = %v, want %q", err, want)
			}
			if got, part := cmd.Flags().Lookup("repo").Usage, "nested namespaces supported"; !strings.Contains(got, part) {
				t.Errorf("missing %q in %q", part, got)
			}
		})
	}
}

func decodedJiraTestJSON(t *testing.T, raw string) any {
	t.Helper()
	var value any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	return value
}
