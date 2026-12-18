package artifacts

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	agentruntime "github.com/fullsend-ai/fullsend/internal/runtime"
)

func TestPrepare_AllOversized(t *testing.T) {
	root := t.TempDir()
	src, dst := filepath.Join(root, "output"), filepath.Join(root, "staging")
	writeTree(t, src, map[string]string{"a-result.json": "data"})
	if err := prepare(src, dst, "all", 4); err != nil {
		t.Fatalf("prepare at limit: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dst, "a-result.json")); string(got) != "data" || err != nil {
		t.Fatalf("staged at limit: got %q, %v", got, err)
	}
	writeTree(t, src, map[string]string{"z-oversized.json": "large"})
	if err := prepare(src, dst, "all", 4); !errors.Is(err, ErrOutputFileTooLarge) {
		t.Fatalf("oversized staging: got %v", err)
	}
	if entries, err := os.ReadDir(dst); len(entries) != 0 || err != nil {
		t.Fatalf("failed staging must be empty: got %v, %v", entries, err)
	}
}

func TestPrepare_MetadataOversized(t *testing.T) {
	for _, name := range []string{MetricsFile, "eval-measurements.jsonl"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			src, dst := filepath.Join(root, "output"), filepath.Join(root, "staging")
			path := filepath.Join(testRunDir, name)
			const content = `{"label":"test","value":1}` + "\n"
			writeTree(t, src, map[string]string{path: content})
			if err := prepare(src, dst, "metadata", int64(len(content))); err != nil {
				t.Fatalf("prepare at limit: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dst, path)); err != nil {
				t.Fatalf("file at limit was not staged: %v", err)
			}
			writeTree(t, src, map[string]string{path: content + " "})
			if err := prepare(src, dst, "metadata", int64(len(content))); !errors.Is(err, ErrOutputFileTooLarge) {
				t.Fatalf("oversized metadata: got %v, want %v", err, ErrOutputFileTooLarge)
			}
			if entries, err := os.ReadDir(dst); err != nil || len(entries) != 0 {
				t.Fatalf("failed staging must be empty: %v, %v", entries, err)
			}
		})
	}
}

func TestPrepare_AllNonDirectoryRoot(t *testing.T) {
	root := t.TempDir()
	src, dst := filepath.Join(root, "output"), filepath.Join(root, "staging")
	writeTree(t, root, map[string]string{"output": "not a directory", "staging/stale": "old"})
	if err := Prepare(src, dst, "all"); err == nil || err.Error() != "output root is not a directory" {
		t.Fatalf("prepare with non-directory output root: %v", err)
	}
	if entries, err := os.ReadDir(dst); err != nil || len(entries) != 0 {
		t.Fatalf("failed staging must be empty: %v, %v", entries, err)
	}
}

func TestBoundedCopy(t *testing.T) {
	var dst strings.Builder
	if err := CopyOutputBounded(&dst, strings.NewReader("data"), 4, 4); err != nil || dst.String() != "data" {
		t.Fatalf("exact limit: got %q, %v", dst.String(), err)
	}
	dst.Reset()
	if err := CopyOutputBounded(&dst, iotest.ErrReader(os.ErrPermission), 5, 4); !errors.Is(err, ErrOutputFileTooLarge) || dst.Len() != 0 {
		t.Fatalf("expected size precheck before I/O: got %q, %v", dst.String(), err)
	}
	src := strings.NewReader("too long")
	if err := CopyOutputBounded(&dst, src, 4, 4); !errors.Is(err, ErrOutputFileTooLarge) || src.Len() != len("too long")-5 {
		t.Fatalf("expected bounded rejection: got %v, %d bytes left", err, src.Len())
	}
	if err := CopyOutputBounded(&dst, iotest.ErrReader(os.ErrPermission), 0, 4); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("expected read error: got %v", err)
	}
}

const testRunDir = "fs-cod-0a1b2c"

// contentTelemetry is one OTLP JSON record carrying content-capture
// attributes next to metadata attributes.
const contentTelemetry = `{"resourceSpans":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"fullsend"}}]},"scopeSpans":[{"scope":{"name":"fullsend"},"spans":[{"traceId":"01","spanId":"02","name":"invoke_agent","kind":1,"startTimeUnixNano":"1","endTimeUnixNano":"2","attributes":[{"key":"gen_ai.usage.input_tokens","value":{"intValue":"9007199254740993"}},{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"private jira text\"}]}]"}},{"key":"gen_ai.output.messages","value":{"stringValue":"private answer"}},{"key":"fullsend.content.truncated","value":{"boolValue":true}}]}]}]}]}
`

// writeTree creates files (relative path → content) under root.
func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		p := filepath.Join(root, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	}
}

// listTree returns every regular file and symlink under root, relative
// and slash-separated, sorted.
func listTree(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	require.NoError(t, err)
	sort.Strings(out)
	return out
}

func fullRun() map[string]string {
	return map[string]string{
		testRunDir + "/metrics.json":                         `{"iterations":1}`,
		testRunDir + "/eval-measurements.jsonl":              testMeasurements,
		testRunDir + "/run-telemetry.jsonl":                  contentTelemetry,
		testRunDir + "/security/findings.jsonl":              `{"detail":"quoted tool output"}` + "\n",
		testRunDir + "/iteration-1/output.jsonl":             `{"type":"assistant"}` + "\n",
		testRunDir + "/iteration-1/transcripts/t.jsonl":      "transcript\n",
		testRunDir + "/iteration-1/output/agent-result.json": `{}`,
		testRunDir + "/iteration-1/metrics.json":             `{"nested":true}`,
		testRunDir + "/notes.txt":                            "other file",
		".fullsend-measure-code.yaml":                        "manifest",
		"run-telemetry.jsonl":                                contentTelemetry,
		"not-a-run-dir/metrics.json":                         `{}`,
	}
}

func TestPrepare_All(t *testing.T) {
	out := t.TempDir()
	artifactDir := filepath.Join(t.TempDir(), "artifact")
	writeTree(t, out, fullRun())
	require.NoError(t, os.Symlink("metrics.json", filepath.Join(out, testRunDir, "link.json")))
	before := listTree(t, out)

	require.NoError(t, Prepare(out, artifactDir, "all"))
	if got, want := listTree(t, artifactDir), listTreeWithoutLink(before); !slices.Equal(got, want) {
		t.Errorf("staged files = %v, want only regular files %v", got, want)
	}
	got, err := os.ReadFile(filepath.Join(artifactDir, testRunDir, "run-telemetry.jsonl"))
	require.NoError(t, err)
	assert.Equal(t, contentTelemetry, string(got), "all leaves telemetry as written")
	assert.Equal(t, before, listTree(t, out), "output is untouched")
}

func listTreeWithoutLink(tree []string) []string {
	return slices.DeleteFunc(slices.Clone(tree), func(path string) bool { return path == testRunDir+"/link.json" })
}

// captureStagingStderr must only be used in nonparallel tests: it temporarily
// replaces the process's stderr while staging runs synchronously.
func captureStagingStderr(t *testing.T, stage func() error) string {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	previous := os.Stderr
	os.Stderr = f
	defer func() { os.Stderr = previous }()
	if err := stage(); err != nil {
		t.Fatalf("staging failed: %v", err)
	}
	got, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(got)
}

func TestPrepare_AllWarnsOnceForSkippedSymlinks(t *testing.T) {
	out, dest, snapshot := t.TempDir(), t.TempDir(), newSnapshotTestDir(t)
	run := filepath.Join(out, testRunDir)
	writeTree(t, run, map[string]string{"notes.txt": "fixture"})
	require.NoError(t, os.Symlink("missing-target", filepath.Join(run, "latest")))
	other := t.TempDir()
	writeTree(t, other, map[string]string{"not-for-staging.txt": "fixture"})
	require.NoError(t, os.Symlink(other, filepath.Join(run, "linked-dir")))
	const warning = "fullsend: skipping symlinks when staging artifacts\n"
	wantFiles := []string{testRunDir + "/notes.txt"}
	assert.Equal(t, warning, captureStagingStderr(t, func() error { return Prepare(out, dest, "all") }))
	assert.Equal(t, wantFiles, listTree(t, dest))

	require.NoError(t, RecordSnapshotRun(snapshot, run))
	assert.Equal(t, warning, captureStagingStderr(t, func() error { return CaptureScanSnapshot(snapshot, run) }))
	assert.Empty(t, captureStagingStderr(t, func() error { return PrepareScanSnapshot(out, dest, snapshot) }))
	assert.Equal(t, wantFiles, listTree(t, dest))
}

// The working files a download uses before its file is final are left out
// of the "all" copy at any depth, whether a file or a directory; other dot
// entries are copied as before.
func TestPrepare_AllSkipsDownloadWorkingFiles(t *testing.T) {
	out := t.TempDir()
	artifactDir := filepath.Join(t.TempDir(), "artifact")
	transcripts := testRunDir + "/iteration-1/transcripts/"
	writeTree(t, out, map[string]string{
		testRunDir + "/" + MetricsFile:                           "{}\n",
		testRunDir + "/.fullsend-download-123/agent-debug.log":   "working\n",
		transcripts + "triage-a.jsonl":                           "transcript\n",
		transcripts + ".triage-b.jsonl.fullsend-staging":         "working\n",
		transcripts + ".fullsend-download-456/b.jsonl":           "working\n",
		transcripts + ".triage-a.jsonl.redact-789":               "working\n",
		transcripts + ".hidden":                                  "kept\n",
		transcripts + ".config/settings.json":                    "kept\n",
		transcripts + "triage-c.jsonl.fullsend-staging":          "not dot-prefixed\n",
		testRunDir + "/output/.fullsend-download-1/nested/x.log": "working\n",
	})

	require.NoError(t, Prepare(out, artifactDir, "all"))
	assert.Equal(t, []string{
		transcripts + ".config/settings.json",
		transcripts + ".hidden",
		transcripts + "triage-a.jsonl",
		transcripts + "triage-c.jsonl.fullsend-staging",
		testRunDir + "/" + MetricsFile,
	}, listTree(t, artifactDir))
	for _, name := range []string{".fullsend-download-123", "output/.fullsend-download-1"} {
		assert.NoDirExists(t, filepath.Join(artifactDir, testRunDir, name))
	}
}

func TestPrepare_Metadata(t *testing.T) {
	out := t.TempDir()
	artifactDir := filepath.Join(t.TempDir(), "artifact")
	writeTree(t, out, fullRun())
	before := listTree(t, out)

	require.NoError(t, Prepare(out, artifactDir, "metadata"))
	assert.Equal(t, []string{
		testRunDir + "/eval-measurements.jsonl",
		testRunDir + "/metrics.json",
		testRunDir + "/run-telemetry.jsonl",
	}, listTree(t, artifactDir))

	tel, err := os.ReadFile(filepath.Join(artifactDir, testRunDir, "run-telemetry.jsonl"))
	require.NoError(t, err)
	s := string(tel)
	assert.NotContains(t, s, "private")
	assert.NotContains(t, s, "gen_ai.input.messages")
	assert.NotContains(t, s, "gen_ai.output.messages")
	assert.NotContains(t, s, "fullsend.content.")
	assert.Contains(t, s, `"gen_ai.usage.input_tokens"`)
	assert.Contains(t, s, `"9007199254740993"`)
	assert.Equal(t, before, listTree(t, out), "output is untouched")
	raw, err := os.ReadFile(filepath.Join(out, testRunDir, "run-telemetry.jsonl"))
	require.NoError(t, err)
	assert.Equal(t, contentTelemetry, string(raw))
}

// testMeasurements holds a pass row and a pre-script skip row whose
// explanation quotes the pre-script's output.
const testMeasurements = `{"name":"trace_fitness","label":"pass","explanation":"all spans present","trace_id":"01","span_id":"02","agent":"code","version":"em-001@1","value":1}` + "\n" +
	`{"name":"health","label":"skip","explanation":"pre-script skipped run; excluded from run_health: PROJ-1 private summary","trace_id":"01","span_id":"02","agent":"code","version":"em-002@1","value":0}` + "\n"

// Under metadata the uploaded measurements keep every row but no skip
// explanation, so the pre-script's text never leaves the runner.
func TestPrepare_MetadataReplacesSkipExplanations(t *testing.T) {
	out := t.TempDir()
	artifactDir := filepath.Join(t.TempDir(), "artifact")
	writeTree(t, out, fullRun())
	require.NoError(t, Prepare(out, artifactDir, "metadata"))

	got, err := os.ReadFile(filepath.Join(artifactDir, testRunDir, "eval-measurements.jsonl"))
	require.NoError(t, err)
	s := string(got)
	assert.NotContains(t, s, "private summary")
	assert.Contains(t, s, `"explanation":"`+RemovedSkipExplanation+`"`)
	assert.Contains(t, s, `"explanation":"all spans present"`, "non-skip rows are kept as written")
	assert.Equal(t, 2, strings.Count(s, "\n"))
	raw, err := os.ReadFile(filepath.Join(out, testRunDir, "eval-measurements.jsonl"))
	require.NoError(t, err)
	assert.Equal(t, testMeasurements, string(raw), "output is untouched")
}

func TestPrepare_MetadataDropsUnparseableMeasurements(t *testing.T) {
	for name, content := range map[string]string{
		"not json": testMeasurements + "{not json\n",
		"no label": `{"name":"x","explanation":"private"}` + "\n",
		"array":    `[1]` + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			out := t.TempDir()
			artifactDir := filepath.Join(t.TempDir(), "artifact")
			writeTree(t, out, map[string]string{
				testRunDir + "/metrics.json":            `{}`,
				testRunDir + "/eval-measurements.jsonl": content,
			})
			require.NoError(t, Prepare(out, artifactDir, "metadata"))
			assert.Equal(t, []string{testRunDir + "/metrics.json"}, listTree(t, artifactDir))
		})
	}
}

func TestPrepare_MetadataDropsUnparseableTelemetry(t *testing.T) {
	out := t.TempDir()
	artifactDir := filepath.Join(t.TempDir(), "artifact")
	writeTree(t, out, map[string]string{
		testRunDir + "/metrics.json":        `{}`,
		testRunDir + "/run-telemetry.jsonl": contentTelemetry + "{not json\n",
	})
	require.NoError(t, Prepare(out, artifactDir, "metadata"))
	assert.Equal(t, []string{testRunDir + "/metrics.json"}, listTree(t, artifactDir))
}

func TestPrepare_MetadataSkipsSymlinks(t *testing.T) {
	out := t.TempDir()
	artifactDir := filepath.Join(t.TempDir(), "artifact")
	secret := filepath.Join(t.TempDir(), "secret.json")
	require.NoError(t, os.WriteFile(secret, []byte("secret"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(out, testRunDir), 0o755))
	require.NoError(t, os.Symlink(secret, filepath.Join(out, testRunDir, "metrics.json")))
	linkedRun := t.TempDir()
	writeTree(t, linkedRun, map[string]string{"metrics.json": "linked"})
	require.NoError(t, os.Symlink(linkedRun, filepath.Join(out, "agent-code-1-2")))

	require.NoError(t, Prepare(out, artifactDir, "metadata"))
	assert.Empty(t, listTree(t, artifactDir))
}

func TestPrepare_None(t *testing.T) {
	out := t.TempDir()
	artifactDir := filepath.Join(t.TempDir(), "artifact")
	writeTree(t, out, fullRun())
	writeTree(t, artifactDir, map[string]string{"stale.txt": "previous job"})

	require.NoError(t, Prepare(out, artifactDir, "none"))
	assert.Empty(t, listTree(t, artifactDir))
}

func TestPrepare_UnknownLevelLeavesArtifactDirEmpty(t *testing.T) {
	out := t.TempDir()
	artifactDir := filepath.Join(t.TempDir(), "artifact")
	writeTree(t, out, fullRun())
	err := Prepare(out, artifactDir, "everything")
	require.Error(t, err)
	assert.Empty(t, listTree(t, artifactDir))
}

func TestPrepare_MissingOutputDir(t *testing.T) {
	artifactDir := filepath.Join(t.TempDir(), "artifact")
	missing := filepath.Join(t.TempDir(), "absent")
	for _, level := range []string{"all", "metadata", "none"} {
		require.NoError(t, Prepare(missing, artifactDir, level), level)
		assert.Empty(t, listTree(t, artifactDir), level)
	}
}

func TestResetArtifactDir_RejectsOverlap(t *testing.T) {
	out := t.TempDir()
	writeTree(t, out, map[string]string{"keep.txt": "raw"})
	for _, artifactDir := range []string{out, filepath.Join(out, "artifact"), filepath.Dir(out)} {
		err := ResetArtifactDir(out, artifactDir)
		require.Error(t, err, artifactDir)
		assert.True(t, strings.Contains(err.Error(), "overlap"), err.Error())
	}
	assert.Error(t, ResetArtifactDir(out, ""))
	assert.Equal(t, []string{"keep.txt"}, listTree(t, out), "the raw output survives a rejected prepare")
}

// An artifact path reached through a symlinked parent resolves into the
// output directory and is rejected before RemoveAll can touch it, both
// when the artifact directory exists and when it does not exist yet.
func TestResetArtifactDir_RejectsOverlapThroughSymlink(t *testing.T) {
	out := t.TempDir()
	writeTree(t, out, map[string]string{"keep.txt": "raw", "sub/inner.txt": "raw"})
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(out, link))

	for _, artifactDir := range []string{
		filepath.Join(link, "sub"),
		filepath.Join(link, "missing", "artifact"),
		link,
	} {
		err := ResetArtifactDir(out, artifactDir)
		require.Error(t, err, artifactDir)
		assert.Contains(t, err.Error(), "overlap")
	}
	// The output directory itself reached through the link is rejected too.
	artifactDir := filepath.Join(t.TempDir(), "artifact")
	require.Error(t, ResetArtifactDir(link, filepath.Join(out, "x")))
	require.NoError(t, ResetArtifactDir(link, artifactDir), "disjoint paths still pass")
	assert.Equal(t, []string{"keep.txt", "sub/inner.txt"}, listTree(t, out), "the raw output survives")
}

func TestMetadataFiles(t *testing.T) {
	assert.Equal(t, []string{"metrics.json", "eval-measurements.jsonl", "run-telemetry.jsonl"}, MetadataFiles())
}

// The agent CLI's stderr file the runner writes at the quiet progress
// level (ADR 0163) sits beside output.jsonl, so every artifact level
// treats it as it treats the transcripts: never more public.
func TestPrepare_AgentStderrFollowsTranscripts(t *testing.T) {
	stderrRel := testRunDir + "/iteration-1/" + agentruntime.AgentStderrFile
	transcriptRel := testRunDir + "/iteration-1/transcripts/t.jsonl"
	for _, level := range []string{"all", "metadata", "none"} {
		t.Run(level, func(t *testing.T) {
			out := t.TempDir()
			artifactDir := filepath.Join(t.TempDir(), "artifact")
			files := fullRun()
			files[stderrRel] = "warn: private text\n"
			writeTree(t, out, files)

			require.NoError(t, Prepare(out, artifactDir, level))
			got := listTree(t, artifactDir)
			assert.Equal(t, slices.Contains(got, transcriptRel), slices.Contains(got, stderrRel),
				"the stderr file is uploaded exactly when the transcripts are")
		})
	}
}
