package cli

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/artifacts"
)

const (
	prepareTestRunDir = "fs-cod-abc123"
	// prepareJiraEvent and prepareGitHubEvent are valid normalized events
	// (the _normalized_event values of the dispatch payloads below).
	prepareJiraEvent   = `{"repo":"org/repo","entity":{"kind":"work_item","id":10042,"key":"PROJ-1","url":"https://example.atlassian.net/browse/PROJ-1"},"transition":{"kind":"comment_added","comment":{"body":"/fs-code","command":"/fs-code"}},"actor":{"id":"u1","kind":"human","role":"write","is_entity_author":false},"state":{"labels":[]},"source":{"system":"jira","raw_type":"comment"}}`
	prepareGitHubEvent = `{"repo":"org/repo","entity":{"kind":"work_item","id":10,"url":"https://github.com/org/repo/issues/10"},"transition":{"kind":"label_changed","label":{"name":"ready-to-code","action":"added"}},"actor":{"id":"u1","kind":"human","role":"write","is_entity_author":false},"state":{"labels":["ready-to-code"]},"source":{"system":"github","raw_type":"issues"}}`
)

func TestArtifactStagingError(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
		want  string
	}{
		{"missing run identity", artifacts.ErrMissingRunIdentity, "no scan snapshot is available and no current run directory could be identified; nothing is prepared"},
		{"oversized file", artifacts.ErrOutputFileTooLarge, "preparing artifacts: an output file exceeds the 256 MiB limit"},
		{"generic failure", os.ErrPermission, "preparing artifacts failed; nothing is prepared"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cause := fmt.Errorf("output/private-report.json: %w", tc.cause)
			err := &artifactStagingError{cause: cause}
			if got := err.Error(); got != tc.want {
				t.Errorf("public error = %q, want %q", got, tc.want)
			}
			if !errors.Is(err, cause) || !errors.Is(err, tc.cause) {
				t.Error("staging error must retain its underlying cause")
			}
		})
	}
}

// prepareFixture lays out a fullsend dir with config, and a run output dir
// holding run-level metadata plus transcript files.
func prepareFixture(t *testing.T, configYAML string) (fullsendDir, outputDir, artifactDir string) {
	t.Helper()
	t.Setenv("GITHUB_EVENT_PATH", "")
	t.Setenv("GITHUB_ACTIONS", "")
	t.Setenv("GITHUB_EVENT_NAME", "")
	t.Setenv("GITLAB_CI", "")
	t.Setenv("CI_PROJECT_VISIBILITY", "")
	fullsendDir = t.TempDir()
	if configYAML != "" {
		require.NoError(t, os.WriteFile(filepath.Join(fullsendDir, "config.yaml"), []byte(configYAML), 0o644))
	}
	outputDir = t.TempDir()
	run := filepath.Join(outputDir, prepareTestRunDir)
	require.NoError(t, os.MkdirAll(filepath.Join(run, "iteration-1", "transcripts"), 0o755))
	for rel, content := range map[string]string{
		"metrics.json":                      `{}`,
		"run-telemetry.jsonl":               `{"resourceSpans":[]}` + "\n",
		"iteration-1/output.jsonl":          "conversation\n",
		"iteration-1/transcripts/t.jsonl":   "transcript\n",
		"iteration-1/output/agent-out.json": "{}",
	} {
		p := filepath.Join(run, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	}
	artifactDir = filepath.Join(t.TempDir(), "artifact")
	return fullsendDir, outputDir, artifactDir
}

func preparedFiles(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	require.NoError(t, err)
	return out
}

func runPrepareCmd(t *testing.T, args ...string) (string, error) {
	t.Helper()
	level, _, err := runPrepareCmdStderr(t, args...)
	return level, err
}

// runPrepareCmdStderr runs prepare-artifacts and returns stdout (trimmed) and
// stderr separately: stdout must hold only the level.
func runPrepareCmdStderr(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	cmd := newRootCmd()
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)
	cmd.SetArgs(append([]string{"prepare-artifacts"}, args...))
	err := cmd.Execute()
	return strings.TrimSpace(stdout.String()), stderr.String(), err
}

// Without a valid normalized event the source is unknown: the level is the
// strictest of content and every by_source entry, never the forge's level,
// even on a forge CI runner. A dispatch payload that names a source it
// cannot back makes the source unknown too.
func TestPrepareArtifactsCmd_UnknownSourceUsesStrictest(t *testing.T) {
	tests := []struct {
		name       string
		config     string
		gitlabCI   bool
		payload    string
		want       string
		wantReason string
	}{
		{name: "missing event, jira none", config: "version: \"1\"\nartifacts:\n  by_source:\n    jira: none\n    github: all\n", gitlabCI: true, want: "none", wantReason: "no valid normalized event"},
		{name: "missing event, only github metadata", config: "version: \"1\"\nartifacts:\n  by_source:\n    github: metadata\n", want: "metadata", wantReason: "no valid normalized event"},
		{name: "missing event, no artifacts key", config: "version: \"1\"\n", want: "all", wantReason: "no valid normalized event"},
		{
			name:       "payload claims an external source but fails validation",
			config:     "version: \"1\"\nartifacts:\n  by_source:\n    linear: none\n",
			payload:    `{"_normalized_event":{"source":{"system":"linear"}}}`,
			want:       "none",
			wantReason: `names source "linear" but its normalized event is invalid`,
		},
		{
			name:       "payload claims jira but fails validation",
			config:     "version: \"1\"\nartifacts:\n  by_source:\n    jira: metadata\n",
			payload:    `{"_normalized_event":{"source":{"system":"jira"}}}`,
			want:       "metadata",
			wantReason: `names source "jira" but its normalized event is invalid`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fullsendDir, outputDir, artifactDir := prepareFixture(t, tc.config)
			if tc.gitlabCI {
				t.Setenv("GITLAB_CI", "true")
			}
			if tc.payload != "" {
				writeDispatchPayload(t, fullsendDir, tc.payload)
			}
			level, stderr, err := runPrepareCmdStderr(t, "--output-dir", outputDir, "--artifact-dir", artifactDir, "--fullsend-dir", fullsendDir)
			require.NoError(t, err)
			assert.Equal(t, tc.want, level)
			assert.Contains(t, stderr, "Run artifact level "+tc.want+": run source unknown (")
			assert.Contains(t, stderr, tc.wantReason)
			assert.Contains(t, stderr, "using the strictest of artifacts.content and every artifacts.by_source entry")
		})
	}
}

// The standard GitHub stage jobs get no normalized event: a native forge
// event on GitHub Actions, with no payload claiming a source, is github.
// Anything else stays unknown.
func TestPrepareArtifactsCmd_NativeGitHubEvent(t *testing.T) {
	nativeEvent := `{"action":"created","issue":{"number":10},"comment":{"id":1,"body":"/fs-code"},"repository":{"full_name":"org/repo","visibility":"private"}}`
	tests := []struct {
		name       string
		config     string
		actions    string
		eventName  string
		eventBody  string
		payload    string
		want       string
		wantStderr string
	}{
		{name: "issue_comment ignores jira entry", config: "version: \"1\"\nartifacts:\n  by_source:\n    jira: metadata\n", actions: "true", eventName: "issue_comment", eventBody: nativeEvent, want: "all", wantStderr: `run source "github" (native issue_comment event)`},
		{name: "native event uses github entry", config: "version: \"1\"\nartifacts:\n  by_source:\n    github: metadata\n    jira: none\n", actions: "true", eventName: "pull_request_target", eventBody: `{"pull_request":{"number":3}}`, want: "metadata", wantStderr: `run source "github" (native pull_request_target event)`},
		{name: "workflow_run after the fork pull request stub uses github entry", config: "version: \"1\"\nartifacts:\n  by_source:\n    github: metadata\n    jira: none\n", actions: "true", eventName: "workflow_run", eventBody: `{"action":"completed","workflow_run":{"event":"pull_request","path":".github/workflows/fullsend-fork-pr.yaml","pull_requests":[]}}`, want: "metadata", wantStderr: `run source "github" (native workflow_run event)`},
		{name: "workflow_run after another workflow's pull_request run is unknown", config: "version: \"1\"\nartifacts:\n  by_source:\n    jira: none\n", actions: "true", eventName: "workflow_run", eventBody: `{"action":"completed","workflow_run":{"event":"pull_request","path":".github/workflows/ci.yml"}}`, want: "none", wantStderr: "run source unknown (no valid normalized event)"},
		{name: "workflow_run after another event is unknown", config: "version: \"1\"\nartifacts:\n  by_source:\n    jira: none\n", actions: "true", eventName: "workflow_run", eventBody: `{"action":"completed","workflow_run":{"event":"workflow_dispatch"}}`, want: "none", wantStderr: "run source unknown (no valid normalized event)"},
		{name: "workflow_run without a run is unknown", config: "version: \"1\"\nartifacts:\n  by_source:\n    jira: none\n", actions: "true", eventName: "workflow_run", eventBody: `{"action":"completed"}`, want: "none", wantStderr: "run source unknown (no valid normalized event)"},
		{name: "workflow_dispatch without payload is unknown", config: "version: \"1\"\nartifacts:\n  by_source:\n    jira: metadata\n", actions: "true", eventName: "workflow_dispatch", eventBody: `{"inputs":{}}`, want: "metadata", wantStderr: "run source unknown (no valid normalized event)"},
		{name: "native event with invalid jira payload is unknown", config: "version: \"1\"\nartifacts:\n  by_source:\n    jira: none\n", actions: "true", eventName: "issue_comment", eventBody: nativeEvent, payload: `{"_normalized_event":{"source":{"system":"jira"}}}`, want: "none", wantStderr: `names source "jira" but its normalized event is invalid`},
		{name: "native event with an unclaimed normalized event key is unknown", config: "version: \"1\"\nartifacts:\n  by_source:\n    jira: none\n", actions: "true", eventName: "issues", eventBody: nativeEvent, payload: `{"_normalized_event":{}}`, want: "none", wantStderr: "run source unknown (no valid normalized event)"},
		{name: "event itself claims a source", config: "version: \"1\"\nartifacts:\n  by_source:\n    jira: none\n", actions: "true", eventName: "issues", eventBody: `{"source":{"system":"jira"}}`, want: "none", wantStderr: "run source unknown"},
		{name: "GITHUB_ACTIONS unset is unknown", config: "version: \"1\"\nartifacts:\n  by_source:\n    jira: metadata\n", eventName: "issue_comment", eventBody: nativeEvent, want: "metadata", wantStderr: "run source unknown (no valid normalized event)"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fullsendDir, outputDir, artifactDir := prepareFixture(t, tc.config)
			t.Setenv("GITHUB_ACTIONS", tc.actions)
			t.Setenv("GITHUB_EVENT_NAME", tc.eventName)
			ev := filepath.Join(t.TempDir(), "event.json")
			require.NoError(t, os.WriteFile(ev, []byte(tc.eventBody), 0o644))
			t.Setenv("GITHUB_EVENT_PATH", ev)
			if tc.payload != "" {
				writeDispatchPayload(t, fullsendDir, tc.payload)
			}
			level, stderr, err := runPrepareCmdStderr(t, "--output-dir", outputDir, "--artifact-dir", artifactDir, "--fullsend-dir", fullsendDir)
			require.NoError(t, err)
			assert.Equal(t, tc.want, level)
			assert.Contains(t, stderr, tc.wantStderr)
		})
	}
}

// An unknown source that tightens the level beyond artifacts.content is a
// warning (and an annotation on GitHub Actions), not an info line.
func TestPrepareArtifactsCmd_UnknownSourceStricterThanContentWarns(t *testing.T) {
	fullsendDir, outputDir, artifactDir := prepareFixture(t, "version: \"1\"\nartifacts:\n  by_source:\n    jira: metadata\n")
	t.Setenv("GITHUB_ACTIONS", "true")
	t.Setenv("GITHUB_EVENT_NAME", "schedule")
	level, stderr, err := runPrepareCmdStderr(t, "--output-dir", outputDir, "--artifact-dir", artifactDir, "--fullsend-dir", fullsendDir)
	require.NoError(t, err)
	assert.Equal(t, "metadata", level, "stdout holds only the level")
	assert.Contains(t, stderr, "::warning::Run artifact level metadata: run source unknown (no valid normalized event)")

	// When the unknown source does not tighten anything, it stays info.
	fullsendDir, outputDir, artifactDir = prepareFixture(t, "version: \"1\"\nartifacts:\n  content: metadata\n")
	t.Setenv("GITHUB_ACTIONS", "true")
	_, stderr, err = runPrepareCmdStderr(t, "--output-dir", outputDir, "--artifact-dir", artifactDir, "--fullsend-dir", fullsendDir)
	require.NoError(t, err)
	assert.NotContains(t, stderr, "::warning::Run artifact level")
}

// A valid event whose source differs from another dispatch payload's
// claim leaves the source unknown.
func TestPrepareArtifactsCmd_ConflictingPayloadSourceIsUnknown(t *testing.T) {
	fullsendDir, outputDir, artifactDir := prepareFixture(t, "version: \"1\"\nartifacts:\n  by_source:\n    jira: none\n")
	writeDispatchPayload(t, fullsendDir, `{"_normalized_event":`+prepareGitHubEvent+`}`)
	ghEvent := filepath.Join(t.TempDir(), "gh-event.json")
	inner := strings.ReplaceAll(`{"_normalized_event":`+prepareJiraEvent+`}`, `"`, `\"`)
	require.NoError(t, os.WriteFile(ghEvent, []byte(`{"inputs":{"event_payload":"`+inner+`"}}`), 0o644))
	t.Setenv("GITHUB_EVENT_PATH", ghEvent)
	level, stderr, err := runPrepareCmdStderr(t, "--output-dir", outputDir, "--artifact-dir", artifactDir, "--fullsend-dir", fullsendDir)
	require.NoError(t, err)
	assert.Equal(t, "none", level)
	assert.Contains(t, stderr, `names source "jira", not the run's source "github"`)
}

// An event source in another case still matches its lowercase key, and a
// by_source key that is not lowercase fails closed at prepare time.
func TestPrepareArtifactsCmd_SourceCase(t *testing.T) {
	t.Run("event source is lowercased", func(t *testing.T) {
		fullsendDir, outputDir, artifactDir := prepareFixture(t, "version: \"1\"\nartifacts:\n  by_source:\n    jira: none\n")
		writeDispatchPayload(t, fullsendDir, `{"_normalized_event":`+strings.Replace(prepareJiraEvent, `"system":"jira"`, `"system":"Jira"`, 1)+`}`)
		level, err := runPrepareCmd(t, "--output-dir", outputDir, "--artifact-dir", artifactDir, "--fullsend-dir", fullsendDir)
		require.NoError(t, err)
		assert.Equal(t, "none", level)
	})
	t.Run("uppercase by_source key fails closed", func(t *testing.T) {
		fullsendDir, outputDir, artifactDir := prepareFixture(t, "version: \"1\"\nartifacts:\n  by_source:\n    Jira: metadata\n")
		writeDispatchPayload(t, fullsendDir, `{"_normalized_event":`+prepareJiraEvent+`}`)
		level, err := runPrepareCmd(t, "--output-dir", outputDir, "--artifact-dir", artifactDir, "--fullsend-dir", fullsendDir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `invalid artifacts.by_source key "Jira"`)
		assert.Empty(t, level)
		assert.Empty(t, preparedFiles(t, artifactDir))
	})
}

func TestPrepareArtifactsCmd_NoForgeFlag(t *testing.T) {
	fullsendDir, outputDir, artifactDir := prepareFixture(t, "version: \"1\"\n")
	_, err := runPrepareCmd(t, "--output-dir", outputDir, "--artifact-dir", artifactDir, "--fullsend-dir", fullsendDir, "--forge", "gitlab")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown flag")
}

func TestDetectRepoVisibility_GitHub(t *testing.T) {
	writeEvent := func(t *testing.T, body string) string {
		p := filepath.Join(t.TempDir(), "event.json")
		require.NoError(t, os.WriteFile(p, []byte(body), 0o644))
		return p
	}
	tests := []struct {
		name string
		path func(t *testing.T) string
		want repoVisibility
	}{
		{name: "no GITHUB_EVENT_PATH", path: func(*testing.T) string { return "" }, want: repoVisibilityUnknown},
		{name: "unreadable file", path: func(t *testing.T) string { return filepath.Join(t.TempDir(), "missing.json") }, want: repoVisibilityUnknown},
		{name: "bad JSON", path: func(t *testing.T) string { return writeEvent(t, "{not json") }, want: repoVisibilityUnknown},
		{name: "visibility internal", path: func(t *testing.T) string {
			return writeEvent(t, `{"repository":{"visibility":"internal","private":true}}`)
		}, want: repoVisibilityNotPrivate},
		{name: "visibility private", path: func(t *testing.T) string {
			return writeEvent(t, `{"repository":{"visibility":"private","private":true}}`)
		}, want: repoVisibilityPrivate},
		{name: "visibility public", path: func(t *testing.T) string {
			return writeEvent(t, `{"repository":{"visibility":"public","private":false}}`)
		}, want: repoVisibilityNotPrivate},
		{name: "only private true", path: func(t *testing.T) string { return writeEvent(t, `{"repository":{"private":true}}`) }, want: repoVisibilityPrivate},
		{name: "only private false", path: func(t *testing.T) string { return writeEvent(t, `{"repository":{"private":false}}`) }, want: repoVisibilityNotPrivate},
		{name: "no repository", path: func(t *testing.T) string { return writeEvent(t, `{}`) }, want: repoVisibilityUnknown},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GITLAB_CI", "")
			t.Setenv("GITHUB_ACTIONS", "true")
			t.Setenv("GITHUB_EVENT_PATH", tc.path(t))
			assert.Equal(t, tc.want, detectRepoVisibility())
		})
	}
}

const prepareWarningText = "Run started from jira: the run artifact publishes the full transcript"

func TestPrepareArtifactsCmd_PublicTranscriptWarning(t *testing.T) {
	tests := []struct {
		name     string
		config   string
		event    string
		env      map[string]string
		ghaEvent string
		wantWarn bool
	}{
		{name: "jira with nothing set", event: prepareJiraEvent, wantWarn: true},
		{name: "jira with only another source set", config: "version: \"1\"\nartifacts:\n  by_source:\n    linear: none\n", event: prepareJiraEvent, wantWarn: true},
		{name: "explicit content all", config: "version: \"1\"\nartifacts:\n  content: all\n", event: prepareJiraEvent},
		{name: "by_source jira all", config: "version: \"1\"\nartifacts:\n  by_source:\n    jira: all\n", event: prepareJiraEvent},
		{name: "jira at metadata", config: "version: \"1\"\nartifacts:\n  by_source:\n    jira: metadata\n", event: prepareJiraEvent},
		{name: "github source", event: prepareGitHubEvent},
		{name: "private github repo", event: prepareJiraEvent, env: map[string]string{"GITHUB_ACTIONS": "true"}, ghaEvent: `{"repository":{"private":true}}`},
		{name: "public github repo", event: prepareJiraEvent, env: map[string]string{"GITHUB_ACTIONS": "true"}, ghaEvent: `{"repository":{"private":false}}`, wantWarn: true},
		{name: "github visibility unknown", event: prepareJiraEvent, env: map[string]string{"GITHUB_ACTIONS": "true"}, ghaEvent: `{}`, wantWarn: true},
		{name: "private gitlab project", event: prepareJiraEvent, env: map[string]string{"GITLAB_CI": "true", "CI_PROJECT_VISIBILITY": "private"}},
		{name: "internal gitlab project", event: prepareJiraEvent, env: map[string]string{"GITLAB_CI": "true", "CI_PROJECT_VISIBILITY": "internal"}, wantWarn: true},
		{name: "gitlab visibility unknown", event: prepareJiraEvent, env: map[string]string{"GITLAB_CI": "true"}, wantWarn: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fullsendDir, outputDir, artifactDir := prepareFixture(t, tc.config)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if tc.ghaEvent != "" {
				p := filepath.Join(t.TempDir(), "gha-event.json")
				require.NoError(t, os.WriteFile(p, []byte(tc.ghaEvent), 0o644))
				t.Setenv("GITHUB_EVENT_PATH", p)
			}
			eventFile := filepath.Join(t.TempDir(), "event.json")
			require.NoError(t, os.WriteFile(eventFile, []byte(tc.event), 0o644))
			level, stderr, err := runPrepareCmdStderr(t, "--output-dir", outputDir, "--artifact-dir", artifactDir,
				"--fullsend-dir", fullsendDir, "--event-file", eventFile)
			require.NoError(t, err)
			assert.NotContains(t, level, "Run started", "stdout holds only the level")
			if !tc.wantWarn {
				assert.NotContains(t, stderr, "Run started from")
				return
			}
			assert.Equal(t, "all", level)
			assert.Contains(t, stderr, prepareWarningText)
			assert.Contains(t, stderr, "set artifacts.by_source.jira to metadata or none in config.yaml; set it to all to silence this warning.")
			if tc.env["GITHUB_ACTIONS"] == "true" {
				assert.Contains(t, stderr, "::warning::"+prepareWarningText, "on GitHub Actions the warning is an annotation")
			} else {
				assert.NotContains(t, stderr, "::warning::")
			}
		})
	}
}

// The source comes from an event, so the warning sanitizes it before it
// reaches the CI log.
func TestPublicTranscriptWarning_SanitizesSource(t *testing.T) {
	t.Setenv("GITHUB_ACTIONS", "")
	t.Setenv("GITHUB_EVENT_NAME", "")
	t.Setenv("GITLAB_CI", "")
	msg := publicTranscriptWarning(artifactResolution{level: "all", source: "evil::error::x\n\x1b[31m"})
	require.NotEmpty(t, msg)
	assert.NotContains(t, msg, "::")
	assert.NotContains(t, msg, "\n")
	assert.NotContains(t, msg, "\x1b")
}

func newSnapshotTestDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp(t.TempDir(), "snapshot-")
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestPrepareArtifactsCmd_SnapshotPathFailure(t *testing.T) {
	for _, tc := range []struct {
		name     string
		artifact string
		snapshot string
		clear    bool
	}{
		{name: "snapshot overlaps output", artifact: "staging", snapshot: "output/snapshot", clear: true},
		{name: "snapshot overlaps staging through symlink", artifact: "staging", snapshot: "alias/snapshot"},
		{name: "staging also overlaps output", artifact: "output/staging", snapshot: "output/snapshot"},
		{name: "unresolvable snapshot", artifact: "staging", snapshot: "loop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			outputDir := filepath.Join(root, "output")
			artifactDir := filepath.Join(root, tc.artifact)
			snapshotDir := filepath.Join(root, tc.snapshot)
			require.NoError(t, os.MkdirAll(outputDir, 0o755))
			require.NoError(t, os.MkdirAll(artifactDir, 0o755))
			require.NoError(t, os.Symlink(artifactDir, filepath.Join(root, "alias")))
			require.NoError(t, os.Symlink("loop", filepath.Join(root, "loop")))
			protected := map[string]string{filepath.Join(outputDir, "raw"): "raw output"}
			if tc.snapshot != "loop" {
				require.NoError(t, os.MkdirAll(snapshotDir, 0o700))
				protected[filepath.Join(snapshotDir, "marker")] = "snapshot contents"
			}
			for path, content := range protected {
				require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
			}
			stale := filepath.Join(artifactDir, "previous")
			require.NoError(t, os.WriteFile(stale, []byte("stale artifact"), 0o600))

			level, err := runPrepareCmd(t, "--output-dir", outputDir, "--artifact-dir", artifactDir,
				"--scan-snapshot-dir", snapshotDir, "--fullsend-dir", root)
			require.Error(t, err)
			assert.Empty(t, level)
			if tc.clear {
				assert.EqualError(t, err, "preparing artifacts failed; nothing is prepared")
				entries, err := os.ReadDir(artifactDir)
				require.NoError(t, err)
				assert.Empty(t, entries)
			} else {
				assert.EqualError(t, err, "preparing artifacts failed; the staging directory could not be safely cleared and must not be uploaded")
				protected[stale] = "stale artifact"
			}
			for path, content := range protected {
				got, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Equal(t, content, string(got), path)
			}
		})
	}
}

func TestPrepareArtifactsCmd_ScanSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name, level, want   string
		cleared, identified bool
		emptyFlag           bool
	}{
		{name: "complete snapshot", level: "all", want: "all", cleared: true, identified: true},
		{name: "missing snapshot without a current run", level: "all"},
		{name: "explicitly empty snapshot flag", level: "all", identified: true, emptyFlag: true},
		// Preparation sees the run identity and snapshot, not why capture was skipped.
		{name: "identified run without captured snapshot", level: "all", want: "metadata", identified: true},
		{name: "metadata with complete snapshot", level: "metadata", want: "metadata", cleared: true, identified: true},
		{name: "metadata needs only run identity", level: "metadata", want: "metadata", identified: true},
		{name: "metadata without a current run", level: "metadata"},
		{name: "metadata with explicitly empty flag", level: "metadata", identified: true, emptyFlag: true},
		{name: "none needs no snapshot", level: "none", want: "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fullsendDir, out, dest := prepareFixture(t, "version: \"1\"\nartifacts:\n  content: "+tc.level+"\n")
			writeTestFiles(t, out, map[string]string{
				"fs-cod-def456/notes.txt":    "another run",
				"fs-cod-def456/metrics.json": `{"stale":true}`,
			})
			snapshot := newSnapshotTestDir(t)
			run := filepath.Join(out, prepareTestRunDir)
			if tc.identified {
				if err := artifacts.RecordSnapshotRun(snapshot, run); err != nil {
					t.Fatal(err)
				}
			}
			if tc.cleared {
				if err := artifacts.CaptureScanSnapshot(snapshot, run); err != nil {
					t.Fatal(err)
				}
			}
			writeTestFiles(t, dest, map[string]string{"stale.txt": "stale"})
			if tc.emptyFlag {
				snapshot = ""
			}
			level, log, err := runPrepareCmdStderr(t, "--output-dir", out, "--artifact-dir", dest, "--fullsend-dir", fullsendDir, "--scan-snapshot-dir="+snapshot)
			if tc.want == "" {
				if !errors.Is(err, artifacts.ErrMissingRunIdentity) {
					t.Fatalf("prepare error = %v, want %v", err, artifacts.ErrMissingRunIdentity)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if level != tc.want {
				t.Errorf("staging level = %q, want %q", level, tc.want)
			}
			if tc.want != "" {
				if got, want := strings.Contains(log, "No post-scan snapshot is available; staging metadata only"), tc.level != tc.want; got != want {
					t.Errorf("metadata fallback warning present = %t, want %t; log: %s", got, want, log)
				}
			}
			var wantFiles []string
			switch tc.want {
			case "all":
				wantFiles = preparedFiles(t, run)
				for i := range wantFiles {
					wantFiles[i] = prepareTestRunDir + "/" + wantFiles[i]
				}
			case "metadata":
				wantFiles = []string{prepareTestRunDir + "/metrics.json", prepareTestRunDir + "/run-telemetry.jsonl"}
			}
			if got := preparedFiles(t, dest); !slices.Equal(got, wantFiles) {
				t.Errorf("staged files = %v, want %v", got, wantFiles)
			}
		})
	}
}

func TestPrepareArtifactsCmd_UnsetCopiesEverything(t *testing.T) {
	fullsendDir, outputDir, artifactDir := prepareFixture(t, "")
	writeTestFiles(t, outputDir, map[string]string{"fs-cod-def456/notes.txt": "another run"})
	level, err := runPrepareCmd(t, "--output-dir", outputDir, "--artifact-dir", artifactDir, "--fullsend-dir", fullsendDir)
	require.NoError(t, err)
	assert.Equal(t, "all", level)
	assert.ElementsMatch(t, preparedFiles(t, outputDir), preparedFiles(t, artifactDir))
}

func TestPrepareArtifactsCmd_ContentMetadata(t *testing.T) {
	fullsendDir, outputDir, artifactDir := prepareFixture(t, "version: \"1\"\nartifacts:\n  content: metadata\n")
	writeTestFiles(t, outputDir, map[string]string{"fs-cod-def456/metrics.json": `{"stale":true}`})
	level, err := runPrepareCmd(t, "--output-dir", outputDir, "--artifact-dir", artifactDir, "--fullsend-dir", fullsendDir)
	require.NoError(t, err)
	assert.Equal(t, "metadata", level)
	assert.ElementsMatch(t, []string{
		"fs-cod-def456/metrics.json",
		prepareTestRunDir + "/metrics.json",
		prepareTestRunDir + "/run-telemetry.jsonl",
	}, preparedFiles(t, artifactDir))
}

func TestPrepareArtifactsCmd_BySourceFromEventFile(t *testing.T) {
	cfg := "version: \"1\"\nartifacts:\n  by_source:\n    jira: metadata\n"
	tests := []struct {
		name  string
		event string
		want  string
	}{
		{name: "jira run", event: prepareJiraEvent, want: "metadata"},
		{name: "github run", event: prepareGitHubEvent, want: "all"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fullsendDir, outputDir, artifactDir := prepareFixture(t, cfg)
			eventFile := filepath.Join(t.TempDir(), "event.json")
			require.NoError(t, os.WriteFile(eventFile, []byte(tc.event), 0o644))
			level, err := runPrepareCmd(t, "--output-dir", outputDir, "--artifact-dir", artifactDir,
				"--fullsend-dir", fullsendDir, "--event-file", eventFile)
			require.NoError(t, err)
			assert.Equal(t, tc.want, level)
		})
	}
}

func TestPrepareArtifactsCmd_StricterContentWinsForDispatchedJiraRun(t *testing.T) {
	fullsendDir, outputDir, artifactDir := prepareFixture(t,
		"version: \"1\"\nartifacts:\n  content: none\n  by_source:\n    jira: metadata\n")
	writeDispatchPayload(t, fullsendDir, `{"_normalized_event":`+prepareJiraEvent+`}`)
	level, err := runPrepareCmd(t, "--output-dir", outputDir, "--artifact-dir", artifactDir, "--fullsend-dir", fullsendDir)
	require.NoError(t, err)
	assert.Equal(t, "none", level)
	assert.Empty(t, preparedFiles(t, artifactDir))
}

func TestPrepareArtifactsCmd_DispatchedJiraRunUsesSourceLevel(t *testing.T) {
	fullsendDir, outputDir, artifactDir := prepareFixture(t, "version: \"1\"\nartifacts:\n  by_source:\n    jira: none\n")
	writeDispatchPayload(t, fullsendDir, `{"_normalized_event":`+prepareJiraEvent+`}`)
	level, err := runPrepareCmd(t, "--output-dir", outputDir, "--artifact-dir", artifactDir, "--fullsend-dir", fullsendDir)
	require.NoError(t, err)
	assert.Equal(t, "none", level)
}

func TestPrepareArtifactsCmd_FailsClosed(t *testing.T) {
	tests := []struct {
		name    string
		config  string
		setup   func(t *testing.T, fullsendDir string) []string
		wantErr string
	}{
		{
			name:    "invalid level",
			config:  "version: \"1\"\nartifacts:\n  content: secret\n",
			wantErr: "resolving artifact level",
		},
		{
			name:    "malformed config",
			config:  "artifacts: [\n",
			wantErr: "resolving artifact level",
		},
		{
			name:   "unreadable event file",
			config: "version: \"1\"\n",
			setup: func(t *testing.T, _ string) []string {
				return []string{"--event-file", filepath.Join(t.TempDir(), "missing.json")}
			},
			wantErr: "reading event file",
		},
		{
			name:   "invalid event file",
			config: "version: \"1\"\n",
			setup: func(t *testing.T, _ string) []string {
				p := filepath.Join(t.TempDir(), "event.json")
				require.NoError(t, os.WriteFile(p, []byte(`{"source":{"system":"jira"}}`), 0o644))
				return []string{"--event-file", p}
			},
			wantErr: "parsing event file",
		},
		{
			name:    "uppercase by_source key",
			config:  "version: \"1\"\nartifacts:\n  by_source:\n    Jira: none\n",
			wantErr: "resolving artifact level",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fullsendDir, outputDir, artifactDir := prepareFixture(t, tc.config)
			require.NoError(t, os.MkdirAll(artifactDir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(artifactDir, "stale.txt"), []byte("old"), 0o644))
			args := []string{"--output-dir", outputDir, "--artifact-dir", artifactDir, "--fullsend-dir", fullsendDir}
			if tc.setup != nil {
				args = append(args, tc.setup(t, fullsendDir)...)
			}
			level, err := runPrepareCmd(t, args...)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.Empty(t, level)
			assert.Empty(t, preparedFiles(t, artifactDir), "nothing from output/ is prepared")
		})
	}
}

func TestPrepareArtifactsCmd_RejectsOverlappingDirs(t *testing.T) {
	fullsendDir, outputDir, _ := prepareFixture(t, "")
	before := preparedFiles(t, outputDir)
	_, err := runPrepareCmd(t, "--output-dir", outputDir, "--artifact-dir", filepath.Join(outputDir, "artifact"),
		"--fullsend-dir", fullsendDir)
	require.Error(t, err)
	assert.Equal(t, before, preparedFiles(t, outputDir))
}

func TestPrepareArtifactsCmd_FailsClosedWithoutClearingSource(t *testing.T) {
	fullsendDir, outputDir, _ := prepareFixture(t, "artifacts: [\n")
	before := preparedFiles(t, outputDir)
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(outputDir, alias); err != nil {
		t.Fatal(err)
	}
	_, err := runPrepareCmd(t, "--output-dir", outputDir, "--artifact-dir", filepath.Join(alias, "artifact"),
		"--fullsend-dir", fullsendDir)
	var stagingErr *artifactStagingError
	if !errors.As(err, &stagingErr) {
		t.Fatalf("want staging error when cleanup is refused; got %v", err)
	}
	if after := preparedFiles(t, outputDir); !slices.Equal(after, before) {
		t.Errorf("output changed: before %v, after %v", before, after)
	}
}

// action.yml builds the copy CI uploads after eval-measure and uploads only
// that copy, skipping the upload for none or a preparation failure.
func TestActionYML_UploadsPreparedCopy(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "action.yml"))
	require.NoError(t, err)
	s := string(b)
	measureIdx := strings.Index(s, "name: Eval measurements")
	prepareIdx := strings.Index(s, "name: Prepare fullsend artifacts")
	uploadIdx := strings.Index(s, "name: Upload fullsend artifacts")
	require.Greater(t, measureIdx, 0)
	require.Greater(t, prepareIdx, measureIdx, "prepare runs after eval-measure")
	require.Greater(t, uploadIdx, prepareIdx, "upload runs after prepare")

	prepare := s[prepareIdx:uploadIdx]
	assert.Contains(t, prepare, "id: prepare-artifacts")
	assert.Contains(t, prepare, "if: always() && inputs.agent != '__install_only__'")
	assert.Contains(t, prepare, "fullsend prepare-artifacts")
	assert.Contains(t, prepare, `--output-dir "${GITHUB_WORKSPACE}/output"`)
	assert.Contains(t, prepare, `LEVEL="skipped"`)
	// Check that skip and failure paths warn without pinning the warning copy.
	assert.GreaterOrEqual(t, strings.Count(prepare, "::warning::"), 4)
	assert.Contains(t, prepare, `rm -rf -- "${ARTIFACT_DIR}"`)
	// The wrapper checks compatibility before attempting to stage anything.
	stageIdx := strings.Index(prepare, `--output-dir "${GITHUB_WORKSPACE}/output"`)
	missingIdx := strings.Index(prepare, "if ! command -v fullsend >/dev/null 2>&1; then")
	probeIdx := strings.Index(prepare, `elif [[ "${PREPARE_HELP}" != *--scan-snapshot-dir* ]]; then`)
	if missingIdx < 0 || probeIdx <= missingIdx || stageIdx <= probeIdx {
		t.Error("preparation must check for a missing binary, then probe snapshot support, then stage artifacts")
	}

	upload := s[uploadIdx:]
	if end := strings.Index(upload, "\n    - name:"); end > 0 {
		upload = upload[:end]
	}
	assert.Contains(t, upload, `contains(fromJSON('["all","metadata"]'), steps.prepare-artifacts.outputs.level)`)
	assert.Contains(t, upload, "path: ${{ steps.prepare-artifacts.outputs.dir }}")
	assert.NotContains(t, upload, "github.workspace }}/output", "the raw output/ is never uploaded")
}
