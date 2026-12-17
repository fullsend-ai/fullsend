package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
	gl "github.com/fullsend-ai/fullsend/internal/forge/gitlab"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/tracker"
)

// dupTitle carries query syntax for every provider: quotes, a qualifier,
// an operator, a backslash, and parentheses. Only "properly" and "handle"
// may reach a provider query.
const dupTitle = `Retro: handle "quoted" AND title:x\path (#12) properly`

// dupIssue is an issue served by the fake provider servers.
type dupIssue struct {
	number int
	title  string
	closed bool
}

// dupCandidates returns 100 near-miss candidates numbered 1..100 and,
// when exact is non-zero, the exact match with that number on the
// second page.
func dupCandidates(exact int) []dupIssue {
	issues := make([]dupIssue, 0, 101)
	for i := 1; i <= 100; i++ {
		title := strings.ToLower(dupTitle) // differs only by case
		if i%2 == 0 {
			title = dupTitle + " again"
		}
		issues = append(issues, dupIssue{number: i, title: title})
	}
	if exact != 0 {
		issues = append(issues, dupIssue{number: exact, title: "  Retro: handle \"quoted\"  AND title:x\\path (#12) properly ", closed: true})
	}
	return issues
}

// dupServer serves issue searches for one provider and records the
// provider queries it received.
type dupServer struct {
	mu       sync.Mutex
	queries  []string
	failPage int // 1-based page answered with an error; 0 for none
	issues   []dupIssue
}

func (d *dupServer) record(q string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.queries = append(d.queries, q)
}

func (d *dupServer) page(p, size int) (items []dupIssue, more bool) {
	start := (p - 1) * size
	if start >= len(d.issues) {
		return nil, false
	}
	end := min(start+size, len(d.issues))
	return d.issues[start:end], end < len(d.issues)
}

// dupProvider builds a find-duplicates config wired to a provider server.
type dupProvider struct {
	name string
	// setup starts the server and returns the config, the expected
	// provider query, and the URL prefix of issue links.
	setup func(t *testing.T, d *dupServer, state string) (cfg issuesFindDuplicatesConfig, wantQuery, urlPrefix string)
}

var dupProviders = []dupProvider{
	{
		name: "github",
		setup: func(t *testing.T, d *dupServer, state string) (issuesFindDuplicatesConfig, string, string) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/search/issues", r.URL.Path)
				d.record(r.URL.Query().Get("q"))
				p, _ := strconv.Atoi(r.URL.Query().Get("page"))
				if p == d.failPage {
					w.WriteHeader(http.StatusUnprocessableEntity)
					_, _ = w.Write([]byte(`{"message":"Validation Failed"}`))
					return
				}
				items, _ := d.page(p, 100)
				out := []map[string]any{}
				for _, it := range items {
					st := "open"
					if it.closed {
						st = "closed"
					}
					out = append(out, map[string]any{"id": 9000 + it.number, "number": it.number, "title": it.title, "state": st,
						"html_url": fmt.Sprintf("https://github.com/acme/widgets/issues/%d", it.number)})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(d.issues), "items": out})
			}))
			t.Cleanup(srv.Close)
			want := "repo:acme/widgets is:issue in:title properly handle"
			if state != tracker.IssueStateAll {
				want = "repo:acme/widgets is:issue in:title is:" + state + " properly handle"
			}
			return issuesFindDuplicatesConfig{
				trackerName: trackerGitHub,
				project:     "acme/widgets",
				testForgeClient: func(string, string, string) (tracker.Client, error) {
					return tracker.NewForgeClient(gh.New("t").WithBaseURL(srv.URL)), nil
				},
			}, want, "https://github.com/acme/widgets/issues/"
		},
	},
	{
		name: "gitlab",
		setup: func(t *testing.T, d *dupServer, state string) (issuesFindDuplicatesConfig, string, string) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				assert.Equal(t, "title", q.Get("in"))
				d.record(q.Get("search") + " state=" + q.Get("state"))
				p, _ := strconv.Atoi(q.Get("page"))
				if p == d.failPage {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"message":"bad"}`))
					return
				}
				items, more := d.page(p, 100)
				next := ""
				if more {
					next = strconv.Itoa(p + 1)
				}
				w.Header().Set("X-Next-Page", next)
				out := []map[string]any{}
				for _, it := range items {
					st := "opened"
					if it.closed {
						st = "closed"
					}
					out = append(out, map[string]any{"id": 9000 + it.number, "iid": it.number, "title": it.title, "state": st,
						"web_url": fmt.Sprintf("https://gitlab.example/grp/sub/app/-/issues/%d", it.number)})
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(out)
			}))
			t.Cleanup(srv.Close)
			glState := map[string]string{tracker.IssueStateAll: "all", tracker.IssueStateOpen: "opened", tracker.IssueStateClosed: "closed"}[state]
			return issuesFindDuplicatesConfig{
				trackerName: trackerGitLab,
				project:     "grp/sub/app",
				testForgeClient: func(string, string, string) (tracker.Client, error) {
					c, err := gl.New("t", gl.WithBaseURL(srv.URL))
					if err != nil {
						return nil, err
					}
					return tracker.NewForgeClient(c), nil
				},
			}, "properly handle state=" + glState, "https://gitlab.example/grp/sub/app/-/issues/"
		},
	},
	{
		name: "jira",
		setup: func(t *testing.T, d *dupServer, state string) (issuesFindDuplicatesConfig, string, string) {
			srv := newDupJiraServer(t, d)
			want := `project = "PROJ" AND summary ~ "properly" AND summary ~ "handle" ORDER BY created ASC`
			switch state {
			case tracker.IssueStateOpen:
				want = `project = "PROJ" AND summary ~ "properly" AND summary ~ "handle" AND statusCategory != Done ORDER BY created ASC`
			case tracker.IssueStateClosed:
				want = `project = "PROJ" AND summary ~ "properly" AND summary ~ "handle" AND statusCategory = Done ORDER BY created ASC`
			}
			conf := "tracker:\n  jira:\n    base_url: " + srv.URL + "/site\n    api_url: " + srv.URL + "/gw\n    project: PROJ\n"
			return issuesFindDuplicatesConfig{
				trackerName:      trackerJira,
				testConfigReader: parseTestConfig(t, conf),
			}, want, srv.URL + "/site/browse/PROJ-"
		},
	},
}

// newDupJiraServer starts a TLS server standing in for a Jira site
// (cloud ID discovery) and its API gateway, serving d's issues from the
// JQL search endpoint, and points the Jira client and credentials at it.
func newDupJiraServer(t *testing.T, d *dupServer) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/site/_edge/tenant_info", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"cloudId":"` + testCloudID + `"}`))
	})
	mux.HandleFunc("/gw/ex/jira/"+testCloudID+"/rest/api/3/search/jql", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			JQL           string `json:"jql"`
			MaxResults    int    `json:"maxResults"`
			NextPageToken string `json:"nextPageToken"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		d.record(body.JQL)
		p := 1
		if body.NextPageToken != "" {
			p, _ = strconv.Atoi(strings.TrimPrefix(body.NextPageToken, "p"))
		}
		if p == d.failPage {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"errorMessages":["bad"]}`))
			return
		}
		items, more := d.page(p, 100)
		issues := []map[string]any{}
		for _, it := range items {
			cat := "new"
			if it.closed {
				cat = "done"
			}
			issues = append(issues, map[string]any{"id": strconv.Itoa(9000 + it.number), "key": fmt.Sprintf("PROJ-%d", it.number),
				"fields": map[string]any{"summary": it.title, "status": map[string]any{"name": "S", "statusCategory": map[string]any{"key": cat}}}})
		}
		resp := map[string]any{"issues": issues, "isLast": !more}
		if more {
			resp["nextPageToken"] = fmt.Sprintf("p%d", p+1)
		}
		_ = json.NewEncoder(w).Encode(resp)
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	orig := jiraScopedTestOptions
	jiraScopedTestOptions = []jira.Option{jira.WithHTTPClient(srv.Client())}
	t.Cleanup(func() { jiraScopedTestOptions = orig })
	for _, key := range []string{jira.EmailEnvVar, jira.ClientIDEnvVar, jira.ClientSecretEnvVar, "JIRA_TOKEN"} {
		t.Setenv(key, "")
	}
	t.Setenv(jira.TokenEnvVar, "jira-token")
	return srv
}

// runDup runs find-duplicates and decodes its JSON output, if any.
func runDup(t *testing.T, cfg issuesFindDuplicatesConfig) (issueFindDuplicatesResult, string, error) {
	t.Helper()
	var buf bytes.Buffer
	cfg.testWriter = &buf
	if cfg.title == "" {
		cfg.title = dupTitle
	}
	if cfg.state == "" {
		cfg.state = tracker.IssueStateAll
	}
	if cfg.maxCandidates == 0 {
		cfg.maxCandidates = defaultDuplicateSearchCandidates
	}
	err := runIssuesFindDuplicates(context.Background(), &cfg)
	var res issueFindDuplicatesResult
	if buf.Len() > 0 {
		require.NoError(t, json.Unmarshal(buf.Bytes(), &res))
	}
	return res, buf.String(), err
}

func TestFindDuplicates_ExactMatchAcrossPages(t *testing.T) {
	for _, p := range dupProviders {
		t.Run(p.name, func(t *testing.T) {
			d := &dupServer{issues: dupCandidates(150)}
			cfg, wantQuery, urlPrefix := p.setup(t, d, tracker.IssueStateAll)
			res, _, err := runDup(t, cfg)
			require.NoError(t, err)
			assert.True(t, res.Found)
			assert.True(t, res.Complete)
			assert.Equal(t, 101, res.CandidatesExamined)
			assert.Equal(t, `Retro: handle "quoted" AND title:x\path (#12) properly`, res.Title)
			assert.Equal(t, p.name, res.Tracker)
			require.Len(t, res.Matches, 1, "case and suffix near-misses are excluded")
			assert.Equal(t, 150, res.Matches[0].Number)
			assert.Equal(t, urlPrefix+"150", res.Matches[0].URL, "canonical issue URL")
			assert.Equal(t, "closed", res.Matches[0].State)
			if p.name == trackerJira {
				assert.Equal(t, "PROJ-150", res.Matches[0].Key)
			}
			require.Len(t, d.queries, 2, "both pages are read")
			for _, q := range d.queries {
				assert.Equal(t, wantQuery, q, "only plain title words reach the provider query")
			}
		})
	}
}

func TestFindDuplicates_CompleteWithoutMatch(t *testing.T) {
	for _, p := range dupProviders {
		t.Run(p.name, func(t *testing.T) {
			d := &dupServer{issues: dupCandidates(0)}
			cfg, _, _ := p.setup(t, d, tracker.IssueStateAll)
			res, _, err := runDup(t, cfg)
			require.NoError(t, err, "a complete search without a match succeeds")
			assert.False(t, res.Found)
			assert.True(t, res.Complete)
			assert.Equal(t, 100, res.CandidatesExamined)
			assert.Equal(t, []issueDuplicateMatchResult{}, res.Matches)
		})
	}
}

func TestFindDuplicates_IncompleteWithoutMatch(t *testing.T) {
	for _, p := range dupProviders {
		t.Run(p.name, func(t *testing.T) {
			d := &dupServer{issues: dupCandidates(150)}
			cfg, _, _ := p.setup(t, d, tracker.IssueStateAll)
			cfg.maxCandidates = 50
			res, out, err := runDup(t, cfg)
			require.Error(t, err, "an incomplete search can never report no duplicate")
			var exit interface{ ExitCode() int }
			require.True(t, errors.As(err, &exit))
			assert.Equal(t, DuplicateSearchIncompleteExitCode, exit.ExitCode())
			assert.Contains(t, err.Error(), "incomplete")
			require.NotEmpty(t, out, "the JSON result is still printed")
			assert.False(t, res.Found)
			assert.False(t, res.Complete)
			assert.Equal(t, 50, res.CandidatesExamined)
		})
	}
}

func TestFindDuplicates_ProviderFailureIsNotAnEmptyResult(t *testing.T) {
	for _, p := range dupProviders {
		t.Run(p.name, func(t *testing.T) {
			d := &dupServer{issues: dupCandidates(150), failPage: 2}
			cfg, _, _ := p.setup(t, d, tracker.IssueStateAll)
			_, out, err := runDup(t, cfg)
			require.Error(t, err)
			var exit interface{ ExitCode() int }
			assert.False(t, errors.As(err, &exit), "a failure exits 1, not with a result code")
			assert.Empty(t, out, "nothing is printed for a failed search")
			assert.Contains(t, err.Error(), "searching issues in")
		})
	}
}

func TestFindDuplicates_StateScope(t *testing.T) {
	for _, p := range dupProviders {
		for _, state := range []string{tracker.IssueStateOpen, tracker.IssueStateClosed} {
			t.Run(p.name+"/"+state, func(t *testing.T) {
				d := &dupServer{issues: dupCandidates(150)}
				cfg, wantQuery, _ := p.setup(t, d, state)
				cfg.state = strings.ToUpper(state)
				res, _, err := runDup(t, cfg)
				require.NoError(t, err)
				assert.Equal(t, state, res.State)
				require.NotEmpty(t, d.queries)
				assert.Equal(t, wantQuery, d.queries[0])
				// The fake servers ignore the state filter; the closed exact
				// match is still excluded from an open search client-side.
				assert.Equal(t, state == tracker.IssueStateClosed, res.Found)
			})
		}
	}
}

func TestFindDuplicates_JiraConfigForms(t *testing.T) {
	var outputs []string
	for _, form := range []string{"legacy", "canonical", "inherited"} {
		t.Run(form, func(t *testing.T) {
			d := &dupServer{issues: dupCandidates(150)}
			srv := newDupJiraServer(t, d)
			cfg := issuesFindDuplicatesConfig{trackerName: trackerJira}
			switch form {
			case "legacy":
				cfg.testConfigReader = parseTestConfig(t, "tracker:\n  jira:\n    base_url: "+srv.URL+"/site\n    api_url: "+srv.URL+"/gw\n    project: PROJ\n")
			case "canonical":
				cfg.project = "PROJ"
				cfg.testConfigReader = parseTestConfig(t, "connections:\n  jira:\n    kind: jira\n    base_url: "+srv.URL+"/site\n    api_url: "+srv.URL+"/gw\n")
			case "inherited":
				cfg.trackerName = "" // the tracker is inherited too
				cfg.fullsendDir = writeLayeredConfig(t, "tracker:\n  jira:\n    base_url: "+srv.URL+"/site\n    api_url: "+srv.URL+"/gw\n    project: PROJ\n", "")
			}
			_, out, err := runDup(t, cfg)
			require.NoError(t, err)
			outputs = append(outputs, strings.ReplaceAll(out, srv.URL, "SRV"))
		})
	}
	require.Len(t, outputs, 3)
	assert.Equal(t, outputs[0], outputs[1], "legacy and canonical connections behave the same")
	assert.Equal(t, outputs[0], outputs[2], "an inherited connection behaves the same")
}

func TestFindDuplicates_JiraTenantDiscoveryFailure(t *testing.T) {
	mux := http.NewServeMux()
	searched := false
	mux.HandleFunc("/site/_edge/tenant_info", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"cloudId":"../../evil"}`))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { searched = true })
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()
	orig := jiraScopedTestOptions
	jiraScopedTestOptions = []jira.Option{jira.WithHTTPClient(srv.Client())}
	defer func() { jiraScopedTestOptions = orig }()
	t.Setenv(jira.TokenEnvVar, "jira-token")
	t.Setenv(jira.EmailEnvVar, "")

	_, out, err := runDup(t, issuesFindDuplicatesConfig{
		trackerName:      trackerJira,
		testConfigReader: parseTestConfig(t, "tracker:\n  jira:\n    base_url: "+srv.URL+"/site\n    api_url: "+srv.URL+"/gw\n    project: PROJ\n"),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cloud ID")
	assert.Empty(t, out)
	assert.False(t, searched, "no search is sent to an unverified tenant")
}

func TestFindDuplicates_JiraCredentialsAndConfig(t *testing.T) {
	t.Run("token flag refused", func(t *testing.T) {
		_, _, err := runDup(t, issuesFindDuplicatesConfig{trackerName: trackerJira, token: "x", testConfigReader: parseTestConfig(t, testJiraConfig)})
		require.ErrorContains(t, err, "--token is not supported with --tracker jira")
	})
	t.Run("no Jira connection", func(t *testing.T) {
		_, _, err := runDup(t, issuesFindDuplicatesConfig{trackerName: trackerJira, project: "PROJ"})
		require.ErrorContains(t, err, "tracker.jira.base_url")
	})
	t.Run("connection other than jira", func(t *testing.T) {
		conf := "connections:\n  jira:\n    kind: jira\n    base_url: https://acme.atlassian.net\n  other:\n    kind: jira\n    base_url: https://other.atlassian.net\n"
		_, _, err := runDup(t, issuesFindDuplicatesConfig{trackerName: trackerJira, project: "PROJ", connection: "other", testConfigReader: parseTestConfig(t, conf)})
		require.ErrorContains(t, err, "only connections.jira")
	})
}

func TestFindDuplicates_ForgeConnectionBaseURL(t *testing.T) {
	conf := "connections:\n  upstream:\n    kind: github\n    base_url: https://github.example.com\n"
	fc := forge.NewFakeClient()
	_, err := fc.CreateIssue(context.Background(), "corp", "app", "Same title", "")
	require.NoError(t, err)
	var gotBaseURL string
	res, _, err := runDup(t, issuesFindDuplicatesConfig{
		trackerName:      trackerGitHub,
		project:          "corp/app",
		title:            "Same title",
		connection:       "upstream",
		testConfigReader: parseTestConfig(t, conf),
		testForgeClient: func(_, _, baseURL string) (tracker.Client, error) {
			gotBaseURL = baseURL
			return tracker.NewForgeClient(fc), nil
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "https://github.example.com", gotBaseURL, "the same instance issues create would write to")
	assert.True(t, res.Found)

	_, _, err = runDup(t, issuesFindDuplicatesConfig{
		trackerName: trackerGitHub,
		project:     "corp/app",
		testForgeClient: func(string, string, string) (tracker.Client, error) {
			return nil, errors.New("no token")
		},
	})
	require.ErrorContains(t, err, "no token")

	_, _, err = runDup(t, issuesFindDuplicatesConfig{trackerName: trackerGitHub, project: "corp/app", connection: "missing", testConfigReader: parseTestConfig(t, conf)})
	require.ErrorContains(t, err, `--connection "missing"`)
}

// plainTrackerClient implements tracker.Client without title search.
type plainTrackerClient struct{ tracker.Client }

func TestFindDuplicates_ValidationAndUnsupported(t *testing.T) {
	ok := tracker.NewForgeClient(forge.NewFakeClient())
	for _, tc := range []struct {
		name    string
		cfg     issuesFindDuplicatesConfig
		wantErr string
	}{
		{"blank title", issuesFindDuplicatesConfig{title: " \n "}, "--title must not be empty"},
		{"bad state", issuesFindDuplicatesConfig{state: "merged"}, "--state must be open, closed, or all"},
		{"too many candidates", issuesFindDuplicatesConfig{maxCandidates: maxDuplicateSearchCandidates + 1}, "--max-candidates must be between"},
		{"negative candidates", issuesFindDuplicatesConfig{maxCandidates: -1}, "--max-candidates must be between"},
		{"github project shape", issuesFindDuplicatesConfig{project: "a/b/c"}, "must be owner/repo"},
		{"gitlab project shape", issuesFindDuplicatesConfig{trackerName: trackerGitLab, project: "nogroup"}, "must be a full project path"},
		{"missing project", issuesFindDuplicatesConfig{project: " "}, "--project must not be empty"},
		{"unknown tracker", issuesFindDuplicatesConfig{trackerName: "bugzilla"}, "unsupported --tracker"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			if cfg.trackerName == "" {
				cfg.trackerName = trackerGitHub
			}
			if cfg.project == "" {
				cfg.project = "acme/widgets"
			}
			cfg.testClient = ok
			_, _, err := runDup(t, cfg)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}

	_, _, err := runDup(t, issuesFindDuplicatesConfig{trackerName: trackerGitHub, project: "acme/widgets", testClient: plainTrackerClient{ok}})
	var exit interface{ ExitCode() int }
	require.True(t, errors.As(err, &exit))
	assert.Equal(t, IssueOperationUnsupportedExitCode, exit.ExitCode())
}

func TestNewIssuesFindDuplicatesCmd_Flags(t *testing.T) {
	cmd := newIssuesFindDuplicatesCmd()
	assert.Equal(t, "find-duplicates", cmd.Name())
	assert.Equal(t, "all", cmd.Flags().Lookup("state").DefValue)
	assert.Equal(t, strconv.Itoa(defaultDuplicateSearchCandidates), cmd.Flags().Lookup("max-candidates").DefValue)
	for _, name := range []string{"tracker", "project", "title", "token", "fullsend-dir", "connection"} {
		assert.NotNil(t, cmd.Flags().Lookup(name), name)
	}
	cmd.SetArgs([]string{"--tracker", "github", "--project", "a/b"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	require.ErrorContains(t, cmd.Execute(), `required flag(s) "title" not set`)

	found := false
	for _, sub := range newIssuesCmd().Commands() {
		found = found || sub.Name() == "find-duplicates"
	}
	assert.True(t, found, "registered under fullsend issues")
}
