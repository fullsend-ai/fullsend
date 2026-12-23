package behaviour_test

import (
	"os"
	"reflect"
	"sort"
	"strings"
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

// listedFeaturePaths returns, sorted, the feature paths a shard list names:
// its fields that start with "features/", up to a "#" comment.
func listedFeaturePaths(t *testing.T, listFile string) []string {
	t.Helper()
	data, err := os.ReadFile(listFile)
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for _, line := range strings.Split(string(data), "\n") {
		for _, field := range strings.Fields(line) {
			if strings.HasPrefix(field, "#") {
				break
			}
			if strings.HasPrefix(field, "features/") {
				listed = append(listed, field)
			}
		}
	}
	sort.Strings(listed)
	return listed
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

// TestSelectionBaseline checks the baseline selection.txt gives the merge
// queue (dev) against the shard lists: three runs in a row cover every
// scenario in shards.txt exactly once, and each run has every scenario in
// not-sharded.txt. The other environments have no baseline.
func TestSelectionBaseline(t *testing.T) {
	rules := selectionRules(t)
	everything := []string{"internal/cli/run.go"}
	at := func(environment string, seed int) changeselect.Selection {
		return rules.Select(os.DirFS("."), []string{"features"}, everything, changeselect.Run{Environment: environment, RotationSeed: &seed})
	}

	sharded := listedFeaturePaths(t, shardsListFile)
	notSharded := listedFeaturePaths(t, notShardedListFile)

	var rotated []string
	for seed := 100; seed < 103; seed++ {
		sel := at("dev", seed)
		if !sel.All || !sel.HasBaseline {
			t.Fatalf("seed %d: all %v, baseline %v (%s)", seed, sel.All, sel.HasBaseline, sel.BaselineNote)
		}
		always := append([]string(nil), sel.Always...)
		sort.Strings(always)
		if !reflect.DeepEqual(always, notSharded) {
			t.Errorf("seed %d: always = %v, want the not-sharded.txt scenarios %v", seed, always, notSharded)
		}
		if got, third := len(sel.Rotation), len(sharded)/3; got < third || got > third+1 {
			t.Errorf("seed %d: %d rotating entries, want about a third of %d", seed, got, len(sharded))
		}
		rotated = append(rotated, sel.Rotation...)
	}
	sort.Strings(rotated)
	if !reflect.DeepEqual(rotated, sharded) {
		t.Errorf("three runs in a row rotate through %v, want every shards.txt scenario once: %v", rotated, sharded)
	}

	for _, environment := range []string{"stage", "github-emulator", "forgejo-dev"} {
		if sel := at(environment, 100); sel.HasBaseline || sel.BaselineNote != "" {
			t.Errorf("%s: baseline %v (%s), want none", environment, sel.HasBaseline, sel.BaselineNote)
		}
	}
}
