package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
	"github.com/fullsend-ai/fullsend/internal/tracker"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// assertLabelSkipped checks that err is the --only-if-exists skip outcome,
// distinct from success, denial, and failure.
func assertLabelSkipped(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	var skipped *labelSkippedError
	require.ErrorAs(t, err, &skipped)
	var ec interface{ ExitCode() int }
	require.ErrorAs(t, err, &ec)
	assert.Equal(t, LabelSkippedExitCode, ec.ExitCode())
	assertNotIssueTargetDenied(t, err)
}

func TestIssuesAddLabelCmd_CatalogFlags(t *testing.T) {
	add := newIssuesAddLabelCmd()
	remove := newIssuesRemoveLabelCmd()
	for _, f := range []string{"only-if-exists", "color", "description"} {
		assert.NotNil(t, add.Flags().Lookup(f), "add-label --%s", f)
		assert.Nil(t, remove.Flags().Lookup(f), "remove-label has no --%s", f)
	}

	for _, conflicting := range [][]string{{"--color", "0e8a16"}, {"--description", "d"}} {
		c := newIssuesAddLabelCmd()
		c.SetArgs(append([]string{"--tracker", "github", "--project", "o/r", "--number", "1", "--label", "x", "--only-if-exists"}, conflicting...))
		c.SetOut(&bytes.Buffer{})
		c.SetErr(&bytes.Buffer{})
		err := c.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "none of the others can be")
	}
}

func TestLabelSpecFromFlags(t *testing.T) {
	tests := []struct {
		name    string
		cfg     issuesLabelConfig
		want    tracker.LabelSpec
		wantErr string
	}{
		{"none", issuesLabelConfig{}, tracker.LabelSpec{}, ""},
		{"hash and upper case", issuesLabelConfig{color: "#0E8A16", description: "d"}, tracker.LabelSpec{Color: "0e8a16", Description: "d"}, ""},
		{"bare hex", issuesLabelConfig{color: "ededed"}, tracker.LabelSpec{Color: "ededed"}, ""},
		{"short hex", issuesLabelConfig{color: "fff"}, tracker.LabelSpec{}, "must be six hexadecimal digits"},
		{"not hex", issuesLabelConfig{color: "green"}, tracker.LabelSpec{}, "must be six hexadecimal digits"},
		{"only-if-exists with color", issuesLabelConfig{onlyIfExists: true, color: "0e8a16"}, tracker.LabelSpec{}, "cannot be combined with --only-if-exists"},
		{"only-if-exists with description", issuesLabelConfig{onlyIfExists: true, description: "d"}, tracker.LabelSpec{}, "cannot be combined with --only-if-exists"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := labelSpecFromFlags(&tt.cfg)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestRunIssuesLabel_OnlyIfExists(t *testing.T) {
	setIssueSourceEnv(t, "src/repo", "")
	cfg := issuesLabelConfig{trackerName: trackerGitHub, project: "src/repo", number: 5, label: "triaged", onlyIfExists: true}

	t.Run("missing label is skipped", func(t *testing.T) {
		fc := newLabelFake("src/repo", "bug")
		for range 2 {
			assertLabelSkipped(t, runForgeLabel(t, cfg, labelAdd, fc))
			assert.Equal(t, []string{"bug"}, fakeIssueLabels(t, fc, "src/repo"), "the issue is not changed")
		}
		assert.Empty(t, fc.RepoLabels, "no label is created")
	})

	t.Run("existing label is added", func(t *testing.T) {
		fc := newLabelFake("src/repo", "bug")
		fc.RepoLabels = map[string][]string{"src/repo": {"triaged"}}
		for range 2 {
			require.NoError(t, runForgeLabel(t, cfg, labelAdd, fc))
			assert.Equal(t, []string{"bug", "triaged"}, fakeIssueLabels(t, fc, "src/repo"))
		}
	})

	t.Run("label already on the issue needs no lookup or write", func(t *testing.T) {
		unexpected := errors.New("unexpected request")
		for _, c := range []issuesLabelConfig{cfg, {trackerName: trackerGitHub, project: "src/repo", number: 5, label: "triaged", color: "0e8a16"}} {
			fc := newLabelFake("src/repo", "bug", "triaged")
			fc.Errors = map[string]error{"LabelExists": unexpected, "CreateLabel": unexpected, "AddIssueLabels": unexpected}
			require.NoError(t, runForgeLabel(t, c, labelAdd, fc))
			assert.Equal(t, []string{"bug", "triaged"}, fakeIssueLabels(t, fc, "src/repo"))
			assert.Empty(t, fc.CreatedLabels)
		}
	})

	t.Run("label differing only in case is still looked up", func(t *testing.T) {
		fc := newLabelFake("src/repo", "Triaged")
		fc.Errors = map[string]error{"LabelExists": errors.New("connection reset")}
		err := runForgeLabel(t, cfg, labelAdd, fc)
		require.ErrorContains(t, err, `look up label "triaged"`)
	})
}

func TestRunIssuesLabel_CreateWithMetadata(t *testing.T) {
	setIssueSourceEnv(t, "src/repo", "")
	cfg := issuesLabelConfig{
		trackerName: trackerGitHub, project: "src/repo", number: 5, label: "ready-for-triage",
		color: "#0E8A16", description: "Triggers triage agent dispatch",
	}

	t.Run("missing label is created with metadata", func(t *testing.T) {
		fc := newLabelFake("src/repo")
		for range 2 {
			require.NoError(t, runForgeLabel(t, cfg, labelAdd, fc))
			assert.Equal(t, []string{"ready-for-triage"}, fakeIssueLabels(t, fc, "src/repo"))
		}
		assert.Equal(t, []forge.LabelDefinition{{Name: "ready-for-triage", Color: "0e8a16", Description: "Triggers triage agent dispatch"}},
			fc.CreatedLabels["src/repo"], "created once, with normalized color")
	})

	t.Run("existing label keeps its metadata", func(t *testing.T) {
		fc := newLabelFake("src/repo")
		fc.RepoLabels = map[string][]string{"src/repo": {"ready-for-triage"}}
		require.NoError(t, runForgeLabel(t, cfg, labelAdd, fc))
		assert.Empty(t, fc.CreatedLabels, "an existing label is not recreated or edited")
		assert.Equal(t, []string{"ready-for-triage"}, fakeIssueLabels(t, fc, "src/repo"))
	})

	t.Run("invalid color fails before any request", func(t *testing.T) {
		bad := cfg
		bad.color = "green"
		bad.testForgeClient = func(string, string, string) (tracker.Client, error) {
			t.Fatal("no client is built for invalid input")
			return nil, nil
		}
		bad.testPrinter = ui.New(&bytes.Buffer{})
		err := runIssuesLabel(context.Background(), &bad, labelAdd)
		assertNotIssueTargetDenied(t, err)
		assert.Contains(t, err.Error(), "--color")
	})
}

func TestRunIssuesLabel_CatalogRefusal(t *testing.T) {
	setIssueSourceEnv(t, "src/repo", "")
	refused := fmt.Errorf("github api: 403: %w", forge.ErrForbidden)
	tests := []struct {
		name         string
		onlyIfExists bool
		method       string
		err          error
		denied       bool
		wantMsg      string
	}{
		{"lookup refused", true, "LabelExists", refused, true, "GitHub refused to add label"},
		{"lookup failed", true, "LabelExists", errors.New("connection reset"), false, `look up label "y"`},
		{"create lookup refused", false, "LabelExists", refused, true, "GitHub refused to add label"},
		{"create refused", false, "CreateLabel", refused, true, "GitHub refused to add label"},
		{"create failed", false, "CreateLabel", errors.New("connection reset"), false, `create label "y"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc := newLabelFake("src/repo", "x")
			fc.Errors = map[string]error{tt.method: tt.err}
			cfg := issuesLabelConfig{trackerName: trackerGitHub, project: "src/repo", number: 5, label: "y", onlyIfExists: tt.onlyIfExists}
			if !tt.onlyIfExists {
				cfg.color = "0e8a16"
			}
			err := runForgeLabel(t, cfg, labelAdd, fc)
			if tt.denied {
				assertIssueTargetDenied(t, err)
				assert.ErrorIs(t, err, forge.ErrForbidden, "the tracker error stays in the chain")
			} else {
				assertNotIssueTargetDenied(t, err)
				var skipped *labelSkippedError
				assert.False(t, errors.As(err, &skipped), "a failure is not a skip")
			}
			assert.Contains(t, err.Error(), tt.wantMsg)
			assert.Equal(t, []string{"x"}, fakeIssueLabels(t, fc, "src/repo"), "the issue is not changed")
		})
	}
}

func TestRunIssuesLabel_OnlyIfExistsDeniedLocally(t *testing.T) {
	setIssueSourceEnv(t, "src/repo", "")
	cfg := issuesLabelConfig{
		trackerName:      trackerGitHub,
		project:          "evil/widgets",
		number:           5,
		label:            "x",
		onlyIfExists:     true,
		testConfigReader: parseTestConfig(t, githubConnectionsConfig),
		testPrinter:      ui.New(&bytes.Buffer{}),
		testForgeClient: func(string, string, string) (tracker.Client, error) {
			t.Fatal("no client is built for a denied project")
			return nil, nil
		},
	}
	assertIssueTargetDenied(t, runIssuesLabel(context.Background(), &cfg, labelAdd))
}

// labelerOnlyClient is a tracker.Client with Labeler but without LabelCatalog.
type labelerOnlyClient struct {
	tracker.Client
	tracker.Labeler
}

func TestRunIssuesLabel_NoLabelCatalog(t *testing.T) {
	setIssueSourceEnv(t, "src/repo", "")
	fc := newLabelFake("src/repo")
	fcl := tracker.NewForgeClient(fc)
	for _, cfg := range []issuesLabelConfig{
		{onlyIfExists: true},
		{description: "d"},
	} {
		cfg.trackerName = trackerGitHub
		cfg.project = "src/repo"
		cfg.number = 5
		cfg.label = "x"
		cfg.testClient = labelerOnlyClient{Client: fcl, Labeler: fcl}
		cfg.testPrinter = ui.New(&bytes.Buffer{})
		err := runIssuesLabel(context.Background(), &cfg, labelAdd)
		require.ErrorIs(t, err, tracker.ErrNotSupported)
		assert.Empty(t, fakeIssueLabels(t, fc, "src/repo"))
	}
}

func TestRunIssuesLabel_JiraCatalog(t *testing.T) {
	base := issuesLabelConfig{
		trackerName: trackerJira,
		project:     "PROJ",
		number:      5,
		label:       "triaged",
		testPrinter: ui.New(&bytes.Buffer{}),
	}

	t.Run("only-if-exists skips a label outside the catalog", func(t *testing.T) {
		tc, fake := newLabelJiraFake(t, "keep")
		cfg := base
		cfg.onlyIfExists = true
		cfg.testClient = tc
		cfg.testConfigReader = jiraCreateConfig(t, "PROJ")
		assertLabelSkipped(t, runIssuesLabel(context.Background(), &cfg, labelAdd))
		assert.Equal(t, []string{"keep"}, fake.Issues["PROJ-5"].Fields.Labels)
		assert.Zero(t, fake.LabelWrites)
	})

	t.Run("only-if-exists adds a catalog label", func(t *testing.T) {
		tc, fake := newLabelJiraFake(t, "keep")
		fake.CatalogLabels = []string{"triaged"}
		cfg := base
		cfg.onlyIfExists = true
		cfg.testClient = tc
		cfg.testConfigReader = jiraCreateConfig(t, "PROJ")
		require.NoError(t, runIssuesLabel(context.Background(), &cfg, labelAdd))
		assert.Equal(t, []string{"keep", "triaged"}, fake.Issues["PROJ-5"].Fields.Labels)
	})

	t.Run("only-if-exists accepts a label already on the issue without a catalog lookup", func(t *testing.T) {
		tc, fake := newLabelJiraFake(t, "keep", "triaged")
		// A catalog lookup would fail, as it did on sites with more
		// labels than could be paged through.
		fake.CatalogError = fmt.Errorf("list labels: %w", forge.ErrPaginationLimit)
		cfg := base
		cfg.onlyIfExists = true
		cfg.testClient = tc
		cfg.testConfigReader = jiraCreateConfig(t, "PROJ")
		require.NoError(t, runIssuesLabel(context.Background(), &cfg, labelAdd))
		assert.Equal(t, []string{"keep", "triaged"}, fake.Issues["PROJ-5"].Fields.Labels)
		assert.Zero(t, fake.LabelWrites)
	})

	t.Run("catalog refusal is a denial", func(t *testing.T) {
		tc, fake := newLabelJiraFake(t, "keep")
		fake.CatalogError = fmt.Errorf("jira api: 403: %w", forge.ErrForbidden)
		cfg := base
		cfg.onlyIfExists = true
		cfg.testClient = tc
		cfg.testConfigReader = jiraCreateConfig(t, "PROJ")
		err := runIssuesLabel(context.Background(), &cfg, labelAdd)
		assertIssueTargetDenied(t, err)
		assert.Zero(t, fake.LabelWrites)
	})

	t.Run("metadata is accepted and ignored", func(t *testing.T) {
		tc, fake := newLabelJiraFake(t, "keep")
		cfg := base
		cfg.color = "0e8a16"
		cfg.description = "d"
		cfg.testClient = tc
		cfg.testConfigReader = jiraCreateConfig(t, "PROJ")
		require.NoError(t, runIssuesLabel(context.Background(), &cfg, labelAdd))
		assert.Equal(t, []string{"keep", "triaged"}, fake.Issues["PROJ-5"].Fields.Labels)
	})
}

// TestRunIssuesLabel_GitHubCatalogOverHTTP drives the real GitHub client:
// the label lookup and creation go to the issue's current repository, and
// a missing label under --only-if-exists sends no write.
func TestRunIssuesLabel_GitHubCatalogOverHTTP(t *testing.T) {
	setIssueSourceEnv(t, "src/repo", "")
	tests := []struct {
		name         string
		onlyIfExists bool
		labelStatus  int
		wantRequests []string
		skipped      bool
	}{
		{"only-if-exists missing", true, http.StatusNotFound, []string{
			"GET /repos/acme/widgets/issues/5",
			"GET /repos/acme/renamed/issues/5",
			"GET /repos/acme/renamed/labels/new",
		}, true},
		{"only-if-exists present", true, http.StatusOK, []string{
			"GET /repos/acme/widgets/issues/5",
			"GET /repos/acme/renamed/issues/5",
			"GET /repos/acme/renamed/labels/new",
			"GET /repos/acme/renamed/issues/5",
			"POST /repos/acme/renamed/issues/5/labels",
		}, false},
		{"create missing with metadata", false, http.StatusNotFound, []string{
			"GET /repos/acme/widgets/issues/5",
			"GET /repos/acme/renamed/issues/5",
			"GET /repos/acme/renamed/labels/new",
			"POST /repos/acme/renamed/labels",
			"GET /repos/acme/renamed/issues/5",
			"POST /repos/acme/renamed/issues/5/labels",
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requests []string
			var srv *httptest.Server
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests = append(requests, r.Method+" "+r.URL.Path)
				switch {
				case r.URL.Path == "/repos/acme/widgets/issues/5":
					http.Redirect(w, r, srv.URL+"/repos/acme/renamed/issues/5", http.StatusMovedPermanently)
				case r.URL.Path == "/repos/acme/renamed/issues/5":
					_, _ = w.Write([]byte(`{"number":5,"html_url":"https://github.com/acme/renamed/issues/5","labels":[]}`))
				case r.URL.Path == "/repos/acme/renamed/labels/new":
					w.WriteHeader(tt.labelStatus)
					_, _ = w.Write([]byte(`{"name":"new"}`))
				case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/renamed/labels":
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`{"name":"new"}`))
				case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/renamed/issues/5/labels":
					_, _ = w.Write([]byte(`[]`))
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
			}))
			defer srv.Close()

			cfg := issuesLabelConfig{
				trackerName:      trackerGitHub,
				project:          "acme/widgets",
				number:           5,
				label:            "new",
				onlyIfExists:     tt.onlyIfExists,
				testConfigReader: parseTestConfig(t, githubConnectionsConfig),
				testPrinter:      ui.New(&bytes.Buffer{}),
				testClient:       tracker.NewForgeClient(gh.New("test-token").WithBaseURL(srv.URL)),
			}
			if !tt.onlyIfExists {
				cfg.color = "0e8a16"
			}
			err := runIssuesLabel(context.Background(), &cfg, labelAdd)
			if tt.skipped {
				assertLabelSkipped(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantRequests, requests)
		})
	}
}
