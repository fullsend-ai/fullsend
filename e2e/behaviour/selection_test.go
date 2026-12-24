package behaviour_test

import (
	"os"
	"reflect"
	"testing"

	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/changeselect"
)

func selectionRules(t *testing.T) changeselect.Rules {
	t.Helper()
	f, err := os.Open(changeselect.RulesFile)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rules, err := changeselect.ParseRules(f)
	if err != nil {
		t.Fatalf("%s: %v", changeselect.RulesFile, err)
	}
	return rules
}

// TestSelectionRules pins what selection.txt answers for one changed file
// of each kind it has a rule for, and that a file it has no rule for
// selects every scenario.
func TestSelectionRules(t *testing.T) {
	rules := selectionRules(t)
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
			got := rules.Select(os.DirFS("."), []string{"features"}, []string{tt.changed}, changeselect.Run{Environment: tt.environment})
			if got.All != tt.wantAll || !reflect.DeepEqual(got.Paths, tt.wantPaths) {
				t.Errorf("Select = all %v (%s), paths %v; want all %v, paths %v", got.All, got.Reason, got.Paths, tt.wantAll, tt.wantPaths)
			}
		})
	}
}

// TestSelectionBasics checks that the scenarios on selection.txt's basic
// line exist and join a run's picks, and that a change to the suite itself
// still selects every scenario.
func TestSelectionBasics(t *testing.T) {
	rules := selectionRules(t)
	if len(rules.Basics) == 0 {
		t.Fatal("selection.txt has no basic scenario")
	}
	run := changeselect.Run{Environment: "dev", Picks: rules.Basics[:1]}
	got := rules.Select(os.DirFS("."), []string{"features"}, []string{"internal/cli/run.go"}, run)
	if !got.Picked || !reflect.DeepEqual(got.Paths, rules.Basics) {
		t.Errorf("Select = picked %v (%s), paths %v; want the basics %v", got.Picked, got.Reason, got.Paths, rules.Basics)
	}
	if got := rules.Select(os.DirFS("."), []string{"features"}, []string{"pkg/behaviourtest/run.go"}, run); !got.All {
		t.Errorf("a change to the suite selects %v, want every scenario", got.Paths)
	}
}
