package behaviour_test

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/cucumber/godog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// slowFirst are features with a long scenario that the alphabetical order
// starts near the end of the run, where it then runs on alone or is cut by
// the suite deadline. Starting them first lets shorter scenarios fill in
// around them. It affects only the start order. TestFeaturePathsRunEveryScenarioOnce
// fails when a feature here is renamed or removed; a run skips the missing entry
// and still runs every scenario.
var slowFirst = []string{
	"features/runtime/opencode.feature",
	"features/runtime/agent-settings.feature",
	"features/review/review-re-run-minimize.feature",
	"features/triage/triage-re-run-append.feature",
}

// featurePaths is every feature, slowFirst ones first, or the
// space-separated godog paths in BEHAVIOUR_FEATURES (relative to this
// directory, e.g. "features/triage/triage.feature" or "features/dispatch"),
// so one feature can run without a tag on it.
func featurePaths() []string {
	if paths := strings.Fields(os.Getenv("BEHAVIOUR_FEATURES")); len(paths) > 0 {
		return paths
	}
	var paths []string
	for _, p := range slowFirst {
		if _, err := os.Stat(p); err == nil { // godog fails the suite on a missing path
			paths = append(paths, p)
		}
	}
	// godog skips a feature file it has already loaded, so none runs twice.
	return append(paths, "features")
}

func TestFeaturePathsRunEveryScenarioOnce(t *testing.T) {
	t.Setenv("BEHAVIOUR_FEATURES", "")
	load := func(paths []string) (files, scenarios []string) {
		suite := godog.TestSuite{Options: &godog.Options{Paths: paths}}
		features, err := suite.RetrieveFeatures()
		require.NoError(t, err)
		for _, f := range features {
			files = append(files, f.Uri)
			for _, p := range f.Pickles {
				// The node IDs change on every parse, the lines do not. An
				// outline's second ID is its Examples row.
				line := f.FindScenario(p.AstNodeIds[0]).Location.Line
				if len(p.AstNodeIds) > 1 {
					_, row := f.FindExample(p.AstNodeIds[1])
					line = row.Location.Line
				}
				scenarios = append(scenarios, fmt.Sprintf("%s:%d %s", f.Uri, line, p.Name))
			}
		}
		return files, scenarios
	}
	allFiles, all := load([]string{"features"})
	files, ordered := load(featurePaths())
	assert.ElementsMatch(t, allFiles, files)
	assert.ElementsMatch(t, all, ordered)
	assert.Equal(t, slowFirst, files[:len(slowFirst)], "update slowFirst when a feature is renamed")
}
