package behaviour_test

import (
	"os"
	"reflect"
	"testing"

	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/changeselect"
)

// TestSelectionRules pins what selection.txt answers for one changed file
// of each kind it has a rule for, and that a file it has no rule for
// selects every scenario.
func TestSelectionRules(t *testing.T) {
	f, err := os.Open(changeselect.RulesFile)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rules, err := changeselect.ParseRules(f)
	if err != nil {
		t.Fatalf("%s: %v", changeselect.RulesFile, err)
	}

	const triage = "features/triage/triage.feature"
	tests := []struct {
		changed     string
		environment string
		wantAll     bool
		wantPaths   []string
	}{
		{changed: "internal/cli/run_test.go", environment: "dev"},
		{changed: "pkg/behaviourtest/changeselect/changeselect_test.go", environment: "stage"},
		{changed: "cmd/fullsend/main_test.go", environment: "github-emulator"},
		{changed: "docs/guides/dev/behaviour-testing.md", environment: "dev"},
		{changed: "e2e/behaviour/github-emulator/shards.txt", environment: "dev"},
		{changed: "e2e/behaviour/github-emulator/shards.txt", environment: "stage"},
		{changed: "e2e/behaviour/github-emulator/shards.txt", environment: "github-emulator", wantAll: true},
		{changed: ".github/workflows/behaviour-github-emulator.yml", environment: "dev"},
		{changed: ".github/workflows/behaviour-github-emulator.yml", environment: "github-emulator", wantAll: true},
		{changed: ".github/workflows/e2e.yml", environment: "dev", wantAll: true},
		{changed: "e2e/behaviour/" + triage, environment: "dev", wantPaths: []string{triage}},
		{changed: "e2e/behaviour/features/triage/removed.feature", environment: "dev", wantAll: true},
		{changed: "e2e/behaviour/suite_test.go", environment: "dev", wantAll: true},
		{changed: "e2e/behaviour/selection.txt", environment: "dev", wantAll: true},
		{changed: "pkg/behaviourtest/changeselect/changeselect.go", environment: "dev", wantAll: true},
		{changed: "internal/cli/run.go", environment: "dev", wantAll: true},
		{changed: "go.mod", environment: "dev", wantAll: true},
	}
	for _, tt := range tests {
		t.Run(tt.changed+" on "+tt.environment, func(t *testing.T) {
			got := changeselect.Select(os.DirFS("."), []string{"features"}, []string{tt.changed}, rules, tt.environment)
			if got.All != tt.wantAll || !reflect.DeepEqual(got.Paths, tt.wantPaths) {
				t.Errorf("Select = all %v (%s), paths %v; want all %v, paths %v", got.All, got.Reason, got.Paths, tt.wantAll, tt.wantPaths)
			}
		})
	}
}
