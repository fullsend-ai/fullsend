//go:build behaviour || playback

package behaviourtest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/changeselect"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/retryselect"
)

// shadowSuiteDir makes a suite directory with a rules file, two feature
// files and two list files the working directory, and returns the artifact
// directory the selection is saved in. The t.Setenv calls make these tests
// serial.
func shadowSuiteDir(t *testing.T, rules string) string {
	t.Helper()
	suite := t.TempDir()
	for name, content := range map[string]string{
		changeselect.RulesFile:   rules,
		"features/a/one.feature": "Feature: one\n",
		"features/b/two.feature": "Feature: two\n",
		"lists/live-only.txt":    "features/a/one.feature:3 # needs a real model\n",
		"lists/emulated.txt":     "x 2 4 features/b/two.feature:5 features/b/two.feature:9\n",
	} {
		p := filepath.Join(suite, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
	}
	t.Chdir(suite)
	artifacts := t.TempDir()
	t.Setenv(artifactDirEnv, artifacts)
	t.Setenv("ENVIRONMENT", "stage")
	t.Setenv(retryselect.EnvVar, "")
	t.Setenv(changeselect.SeedEnvVar, "")
	t.Setenv(changeselect.PicksEnvVar, "")
	return artifacts
}

func writeChangeList(t *testing.T, lines string) {
	t.Helper()
	list := filepath.Join(t.TempDir(), "changed.txt")
	require.NoError(t, os.WriteFile(list, []byte(lines), 0o600))
	t.Setenv(changeselect.EnvVar, list)
}

func readChangeSelection(t *testing.T, artifacts string) changeSelectionRecord {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(artifacts, changeSelectionFile))
	require.NoError(t, err)
	var record changeSelectionRecord
	require.NoError(t, json.Unmarshal(data, &record))
	return record
}

const shadowRules = "^e2e/behaviour/(features/.+\\.feature)$ $1\n^docs/ @stage none\n" +
	"always @stage lists/live-only.txt\nrotate @stage 2 lists/emulated.txt\n"

func TestShadowChangeSelectionRecordsANarrowedSelectionAndRunsEverything(t *testing.T) {
	artifacts := shadowSuiteDir(t, shadowRules)
	writeChangeList(t, "e2e/behaviour/features/b/two.feature\ndocs/a.md\n")

	got := suiteFeaturePaths(t, "behaviour", []string{"features"})

	assert.Equal(t, []string{"features"}, got, "shadow mode must not narrow the run")
	assert.Equal(t, changeSelectionRecord{
		Mode: "shadow", Environment: "stage", ChangedFiles: 2, Paths: []string{"features/b/two.feature"},
	}, readChangeSelection(t, artifacts))
}

func TestShadowChangeSelectionUsesPicks(t *testing.T) {
	artifacts := shadowSuiteDir(t, shadowRules+"basic features/a/one.feature:2\n")
	require.NoError(t, os.WriteFile("features/a/one.feature", []byte("Feature: one\n  Scenario: x\n"), 0o600))
	require.NoError(t, os.WriteFile("features/b/two.feature", []byte("Feature: two\n  Scenario: y\n"), 0o600))
	picks := filepath.Join(t.TempDir(), "picks.json")
	t.Setenv(changeselect.PicksEnvVar, picks)
	writeChangeList(t, "internal/cli/run.go\n")

	require.NoError(t, os.WriteFile(picks, []byte(`{"words": ["features/b/two.feature:2"]}`), 0o600))
	assert.Equal(t, []string{"features"}, suiteFeaturePaths(t, "behaviour", []string{"features"}), "shadow mode must not narrow the run")
	assert.Equal(t, changeSelectionRecord{
		Mode: "shadow", Environment: "stage", ChangedFiles: 1, Picked: true,
		Paths: []string{"features/b/two.feature:2", "features/a/one.feature:2"},
	}, readChangeSelection(t, artifacts))

	require.NoError(t, os.WriteFile(picks, []byte("not JSON"), 0o600))
	suiteFeaturePaths(t, "behaviour", []string{"features"})
	assert.True(t, readChangeSelection(t, artifacts).All, "an unreadable picks file must select everything")
}

func TestShadowChangeSelectionRecordsTheBaselineForAnUnknownFile(t *testing.T) {
	artifacts := shadowSuiteDir(t, shadowRules)
	writeChangeList(t, "internal/cli/run.go\n")
	t.Setenv(changeselect.SeedEnvVar, "7")

	got := suiteFeaturePaths(t, "behaviour", []string{"features"})

	assert.Equal(t, []string{"features"}, got)
	record := readChangeSelection(t, artifacts)
	assert.True(t, record.All)
	assert.Contains(t, record.Reason, "internal/cli/run.go")
	assert.Equal(t, &changeSelectionBaseline{
		Always:   []string{"features/a/one.feature:3"},
		Rotation: []string{"features/b/two.feature:9"},
	}, record.Baseline)
	assert.Empty(t, record.BaselineNote)
}

func TestShadowChangeSelectionRecordsWhyThereIsNoBaseline(t *testing.T) {
	for name, seed := range map[string]string{"no seed": "", "a seed that is not a number": "tuesday"} {
		t.Run(name, func(t *testing.T) {
			artifacts := shadowSuiteDir(t, shadowRules)
			writeChangeList(t, "internal/cli/run.go\n")
			t.Setenv(changeselect.SeedEnvVar, seed)

			assert.Equal(t, []string{"features"}, suiteFeaturePaths(t, "behaviour", []string{"features"}))

			record := readChangeSelection(t, artifacts)
			assert.True(t, record.All)
			assert.Nil(t, record.Baseline)
			assert.Contains(t, record.BaselineNote, "no rotation seed")
		})
	}
}

func TestShadowChangeSelectionSkipsWithoutAUsableListOrRules(t *testing.T) {
	tests := []struct {
		name  string
		rules string
		setup func(t *testing.T)
	}{
		{"no change list named", shadowRules, func(t *testing.T) { t.Setenv(changeselect.EnvVar, "") }},
		{"change list missing", shadowRules, func(t *testing.T) { t.Setenv(changeselect.EnvVar, filepath.Join(t.TempDir(), "none.txt")) }},
		{"change list unreadable", shadowRules, func(t *testing.T) { t.Setenv(changeselect.EnvVar, t.TempDir()) }},
		{"rules file malformed", "^docs/\n", func(t *testing.T) { writeChangeList(t, "docs/a.md\n") }},
		{"rules file missing", shadowRules, func(t *testing.T) {
			writeChangeList(t, "docs/a.md\n")
			require.NoError(t, os.Remove(changeselect.RulesFile))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			artifacts := shadowSuiteDir(t, tt.rules)
			tt.setup(t)

			got := suiteFeaturePaths(t, "behaviour", []string{"features"})

			assert.Equal(t, []string{"features"}, got)
			assert.NoFileExists(t, filepath.Join(artifacts, changeSelectionFile))
		})
	}
}

func TestShadowChangeSelectionLogsWithoutAnArtifactDir(t *testing.T) {
	shadowSuiteDir(t, shadowRules)
	t.Setenv(artifactDirEnv, "")
	writeChangeList(t, "docs/a.md\n")

	assert.Equal(t, []string{"features"}, suiteFeaturePaths(t, "behaviour", []string{"features"}))
}
