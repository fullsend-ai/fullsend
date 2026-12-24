package behaviour_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cucumber/godog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// slowFirst are features with a long scenario that the alphabetical order
// starts near the end of the run, where it then runs on alone or is cut by
// the suite deadline. Starting them first lets shorter scenarios fill in
// around them. It affects only the start order: a stale entry costs time,
// never coverage.
var slowFirst = []string{
	"features/runtime/opencode.feature",
	"features/runtime/agent-settings.feature",
	"features/review/review-re-run-minimize.feature",
	"features/triage/triage-re-run-append.feature",
}

// featurePaths is every feature, or the space-separated godog paths in
// BEHAVIOUR_FEATURES (relative to this directory, e.g.
// "features/triage/triage.feature" or "features/dispatch"), so one feature
// can run without a tag on it. The slowFirst features in a folder it names
// come first.
func featurePaths() []string {
	asked := strings.Fields(os.Getenv("BEHAVIOUR_FEATURES"))
	if len(asked) == 0 {
		asked = []string{"features"}
	}
	var paths []string
	for _, p := range slowFirst {
		inAsked := slices.ContainsFunc(asked, func(dir string) bool {
			return strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
		})
		if _, err := os.Stat(p); err == nil && inAsked { // godog fails the suite on a missing path
			paths = append(paths, p)
		}
	}
	// godog skips a feature file it has already loaded, so none runs twice.
	return append(paths, asked...)
}

// loadFeatures returns the feature files godog loads from paths, in order,
// and how many scenarios they hold.
func loadFeatures(t *testing.T, paths []string) (files []string, scenarios int) {
	t.Helper()
	suite := godog.TestSuite{Options: &godog.Options{Paths: paths}}
	features, err := suite.RetrieveFeatures()
	require.NoError(t, err)
	for _, f := range features {
		files = append(files, f.Uri)
		scenarios += len(f.Pickles)
	}
	return files, scenarios
}

func TestFeaturePathsRunEveryScenarioOnce(t *testing.T) {
	t.Setenv("BEHAVIOUR_FEATURES", "")
	allFiles, all := loadFeatures(t, []string{"features"})
	files, ordered := loadFeatures(t, featurePaths())
	assert.ElementsMatch(t, allFiles, files)
	assert.Equal(t, all, ordered)
	assert.Equal(t, slowFirst, files[:len(slowFirst)], "update slowFirst when a feature is renamed")

	t.Setenv("BEHAVIOUR_FEATURES", "features/triage/triage.feature")
	assert.Equal(t, []string{"features/triage/triage.feature"}, featurePaths())
}

// TestHalvesRunEveryScenarioOnce runs `make behaviour-test-halves` with a
// stand-in for go that records what each half was asked to run and fails, so
// it also covers that the second half runs after a failed first one.
func TestHalvesRunEveryScenarioOnce(t *testing.T) {
	bin, artifacts := t.TempDir(), t.TempDir()
	log := filepath.Join(bin, "log")
	stub := "#!/bin/sh\necho \"$BEHAVIOUR_FEATURES|$BEHAVIOUR_ARTIFACT_DIR\" >> '" + log + "'\nexit 1\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "go"), []byte(stub), 0o755))
	cmd := exec.Command("make", "-C", "../..", "behaviour-test-halves")
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "BEHAVIOUR_ARTIFACT_DIR="+artifacts)
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "a failed half must fail the target:\n%s", out)

	data, err := os.ReadFile(log)
	require.NoError(t, err, "%s", out)
	halves := strings.Split(strings.TrimSpace(string(data)), "\n")
	require.Len(t, halves, 2, "%s", out)
	var files []string
	for i, half := range halves {
		features, dir, _ := strings.Cut(half, "|")
		assert.Equal(t, filepath.Join(artifacts, fmt.Sprintf("half-%d", i+1)), dir)
		t.Setenv("BEHAVIOUR_FEATURES", features)
		loaded, _ := loadFeatures(t, featurePaths())
		files = append(files, loaded...)
	}
	allFiles, _ := loadFeatures(t, []string{"features"})
	assert.ElementsMatch(t, allFiles, files)
}
