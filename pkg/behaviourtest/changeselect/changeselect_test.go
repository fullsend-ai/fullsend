package changeselect

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
)

const testRules = `
# comment
^internal/.*_test\.go$              none
^e2e/behaviour/github-emulator/     @dev,stage none
^e2e/behaviour/(features/.+\.feature)$  $1
^internal/jirapoll/                 features/dispatch/jira.feature features/triage
^internal/forge/                    all
`

var testFS = fstest.MapFS{
	"features/dispatch/jira.feature":   {},
	"features/dispatch/fork.feature":   {},
	"features/triage/triage.feature":   {},
	"features/runtime/runtime.feature": {},
}

func mustRules(t *testing.T) Rules {
	t.Helper()
	rules, err := ParseRules(strings.NewReader(testRules))
	if err != nil {
		t.Fatal(err)
	}
	return rules
}

func TestSelectByChange(t *testing.T) {
	rules := mustRules(t)
	whole := []string{"features"}
	tests := []struct {
		name        string
		run         []string
		changed     []string
		environment string
		wantAll     bool
		wantReason  string
		wantPaths   []string
	}{
		{name: "empty change list selects everything", run: whole, wantAll: true, wantReason: "change list is empty"},
		{name: "file with no rule selects everything", run: whole, changed: []string{"internal/cli/run.go"}, wantAll: true, wantReason: "no rule matches internal/cli/run.go"},
		{name: "all rule selects everything", run: whole, changed: []string{"internal/forge/client.go"}, wantAll: true, wantReason: "line 7"},
		{name: "one unknown file among known ones selects everything", run: whole, changed: []string{"internal/a_test.go", "Makefile"}, wantAll: true, wantReason: "Makefile"},
		{name: "unit test files select nothing", run: whole, changed: []string{"internal/cli/run_test.go", "internal/forge/x_test.go"}},
		{name: "environment-limited rule applies in its environment", run: whole, changed: []string{"e2e/behaviour/github-emulator/shards.txt"}, environment: "stage"},
		{name: "environment-limited rule is skipped elsewhere", run: whole, changed: []string{"e2e/behaviour/github-emulator/shards.txt"}, environment: "github-emulator", wantAll: true, wantReason: "no rule matches"},
		{name: "feature file selects itself through the capture group", run: whole, changed: []string{"e2e/behaviour/features/dispatch/fork.feature"}, wantPaths: []string{"features/dispatch/fork.feature"}},
		{name: "deleted feature file selects everything", run: whole, changed: []string{"e2e/behaviour/features/dispatch/gone.feature"}, wantAll: true, wantReason: "cannot be read"},
		{name: "rule lists a file and a directory", run: whole, changed: []string{"internal/jirapoll/poll.go"}, wantPaths: []string{"features/dispatch/jira.feature", "features/triage"}},
		{name: "selections of several files are joined without duplicates", run: whole,
			changed:   []string{"internal/jirapoll/a.go", "internal/jirapoll/b.go", "e2e/behaviour/features/dispatch/fork.feature", "internal/x_test.go"},
			wantPaths: []string{"features/dispatch/jira.feature", "features/triage", "features/dispatch/fork.feature"}},
		{name: "a run's line entries are kept and others dropped",
			run:       []string{"features/dispatch/jira.feature:7", "features/dispatch/fork.feature:3", "features/triage/triage.feature:6", "features/runtime/runtime.feature"},
			changed:   []string{"internal/jirapoll/poll.go"},
			wantPaths: []string{"features/dispatch/jira.feature:7", "features/triage/triage.feature:6"}},
		{name: "a run without the selected feature gets nothing", run: []string{"features/runtime/runtime.feature:9"}, changed: []string{"e2e/behaviour/features/dispatch/fork.feature"}},
		{name: "a run directory narrows to the selected file", run: []string{"features/dispatch"}, changed: []string{"internal/jirapoll/poll.go"}, wantPaths: []string{"features/dispatch/jira.feature"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			environment := tt.environment
			if environment == "" {
				environment = "dev"
			}
			got := rules.Select(testFS, tt.run, tt.changed, Run{Environment: environment})
			if got.All != tt.wantAll {
				t.Fatalf("All = %v (reason %q), want %v", got.All, got.Reason, tt.wantAll)
			}
			if !strings.Contains(got.Reason, tt.wantReason) {
				t.Errorf("Reason = %q, want it to contain %q", got.Reason, tt.wantReason)
			}
			if !reflect.DeepEqual(got.Paths, tt.wantPaths) {
				t.Errorf("Paths = %v, want %v", got.Paths, tt.wantPaths)
			}
		})
	}
}

func TestParseRulesErrors(t *testing.T) {
	tests := []struct {
		name, rules, want string
	}{
		{"bad regexp", "^(internal none\n", "line 1"},
		{"no effect", "# ok\n^internal/\n", "line 2: want <path regexp>"},
		{"environment without effect", "^internal/ @dev\n", "line 1: want <path regexp>"},
		{"none with feature paths", "^internal/ none features/a.feature\n", `"none" cannot be combined`},
		{"all with feature paths", "^internal/ features/a.feature all\n", `"all" cannot be combined`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseRules(strings.NewReader(tt.rules))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.want)
			}
		})
	}
}

func TestReadChanged(t *testing.T) {
	list := filepath.Join(t.TempDir(), "changed.txt")
	if err := os.WriteFile(list, []byte("a/b.go\n\n  c.md  \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadChanged(list)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a/b.go", "c.md"}; !reflect.DeepEqual(got, want) {
		t.Errorf("ReadChanged = %v, want %v", got, want)
	}
	if _, err := ReadChanged(list + ".missing"); !os.IsNotExist(err) {
		t.Errorf("missing list: err = %v, want not-exist", err)
	}
}
