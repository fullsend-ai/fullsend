package main

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const appGo = `package app

import "fmt"

// limit is a setting.
const limit = 3

func Shared() {
	fmt.Println("shared")
}

func One() {
	fmt.Println("one")
}

func Never() {
	fmt.Println("never")
}
`

const partGo = "package part\n\nconst limit = 1\n\nfunc F() {}\n"

const testRules = `
^docs/ none
^e2e/behaviour/(features/.+\.feature)$ $1
^e2e/behaviour/ all
basic a
`

type testRepo struct {
	t   *testing.T
	dir string
}

func (r testRepo) git(args ...string) string {
	r.t.Helper()
	out, err := git(r.dir, append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
	if err != nil {
		r.t.Fatal(err)
	}
	return strings.TrimSpace(out)
}

// commit writes files (an empty text removes one) and returns the commit.
func (r testRepo) commit(files map[string]string) string {
	r.t.Helper()
	for name, text := range files {
		file := filepath.Join(r.dir, name)
		if text == "" {
			if err := os.Remove(file); err != nil {
				r.t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			r.t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
			r.t.Fatal(err)
		}
	}
	r.git("add", "-A")
	r.git("commit", "-q", "--no-verify", "-m", "change")
	return r.git("rev-parse", "HEAD")
}

// newRepo has five recorded scenarios, a to e. All run Shared, only b runs
// One, only c runs the package part, and none runs Never or idle. The scenario "live" has no recording.
func newRepo(t *testing.T) (testRepo, recording) {
	t.Helper()
	r := testRepo{t, t.TempDir()}
	r.git("init", "-q")
	files := map[string]string{
		"internal/app/app.go":              appGo,
		"internal/app/run.sh":              "true\n",
		"LICENSE":                          "a\n",
		liveWorkflowFile:                   "if echo \"$FILES\" | grep -qE '\\.go$|^internal/app/'; then\n",
		"docs/a.md":                        "a\n",
		suiteDir + "selection.txt":         testRules,
		suiteDir + "features/live.feature": "Feature: live\n  Scenario: live\n",
		"internal/other/other.go":          "package other\n\nfunc F() {}\n",
		"internal/app/late.go":             "package app\n",
		"internal/part/part.go":            partGo,
		"internal/idle/idle.go":            partGo,
		suiteCode + "run.go":               "package behaviourtest\n\nimport \"os/user\"\n",
		// What the recorded programs link besides app.go's own imports.
		"internal/app/own.go": "package app\n\nimport (\n\t\"fmt\"\n\t\"os\"\n\t\"example.org/fmt\"\n\t_ \"example.org/fmt.v2\"\n\t\"" + modulePrefix + "internal/app\"\n)\n",
	}
	names := []string{"a", "b", "c", "d", "e"}
	records := t.TempDir()
	for i, n := range names {
		files[suiteDir+"features/"+n+".feature"] = "Feature: " + n + "\n  Scenario: " + n + "\n"
		one, part := "0", "0"
		switch n {
		case "b":
			one = "1"
		case "c":
			part = "1"
		}
		dir := filepath.Join(records, n)
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		profile := modulePrefix + "internal/app/app.go:8.15,10.2 1 1\n" +
			modulePrefix + "internal/app/app.go:12.12,14.2 1 " + one + "\n" +
			modulePrefix + "internal/app/app.go:16.14,18.2 1 0\n" +
			modulePrefix + "internal/part/part.go:5.10,5.12 1 " + part + "\n" +
			modulePrefix + "internal/idle/idle.go:5.10,5.12 1 0\n" +
			modulePrefix + suiteCode + "run.go:3.1,3.9 1 1\n" +
			modulePrefix + "internal/app/own.go:" + strconv.Itoa(i+1) + ".1," + strconv.Itoa(i+1) + ".9 1 1\n"
		for name, text := range map[string]string{"scenario": "features/" + n + ".feature:2\n", "profile.txt": profile} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	commit := r.commit(files)
	rec, err := readRecordings(records, commit)
	if err != nil {
		t.Fatal(err)
	}
	return r, rec
}

func letters(picks []pick) string {
	var out []string
	for _, p := range picks {
		out = append(out, p.Name)
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

func TestSelectScenarios(t *testing.T) {
	edit := func(old, new string) map[string]string {
		return map[string]string{"internal/app/app.go": strings.Replace(appGo, old, new, 1)}
	}
	tests := []struct {
		name    string
		since   map[string]string // merged after the recording
		change  map[string]string
		wantAll string
		want    string
	}{
		{name: "code one scenario runs", change: edit(`"one"`, `"1"`), want: "a b live"},
		{name: "code no scenario runs", change: edit(`"never"`, `"0"`), wantAll: "no recorded scenario runs Never in internal/app/app.go"},
		{name: "code every scenario runs", change: edit(`"shared"`, `"s"`), wantAll: "nearly every scenario runs Shared in internal/app/app.go"},
		{name: "a line added to a function", change: edit("\tfmt.Println(\"one\")\n", "\tfmt.Println(\"one\")\n\tfmt.Println(\"two\")\n"), want: "a b live"},
		{name: "a removed function", change: edit("func One() {\n\tfmt.Println(\"one\")\n}\n", ""), want: "a b live"},
		{name: "a new function nothing calls yet", change: edit("func One", "func Two() {\n\tfmt.Println(2)\n}\n\nfunc One"), want: "a live"},
		{name: "a new method can change behaviour by itself", change: edit("func One", "type T int\n\nfunc (T) String() string { return \"\" }\n\nfunc One"), wantAll: "nearly every scenario runs a declaration in internal/app/app.go"},
		{name: "a constant", change: edit("limit = 3", "limit = 4"), wantAll: "nearly every scenario runs a declaration in internal/app/app.go"},
		{name: "a constant of a package one scenario runs", change: map[string]string{"internal/part/part.go": strings.Replace(partGo, "1", "2", 1)}, want: "a c live"},
		{name: "a constant of a package no scenario runs", change: map[string]string{"internal/idle/idle.go": strings.Replace(partGo, "1", "2", 1)}, wantAll: "no recorded scenario runs a declaration in internal/idle/idle.go"},
		{name: "a comment", change: edit("is a setting", "is a limit"), want: "a live"},
		{name: "a block comment's first and last line", since: edit("// limit is a setting.", "/* limit is\na setting. */"),
			change: map[string]string{"internal/app/app.go": strings.Replace(appGo, "// limit is a setting.", "/* limit\nis a setting. */", 1)}, want: "a live"},
		{name: "code beside a block comment", change: edit("const limit = 3", "/* x */ const limit = 4"), wantAll: "nearly every scenario runs a declaration in internal/app/app.go"},
		{name: "a name imported from elsewhere", change: edit(`import "fmt"`, `import fmt "example.org/fmt"`), wantAll: "nearly every scenario runs a declaration in internal/app/app.go"},
		{name: "an import replaced by one whose name is unknown", change: edit(`import "fmt"`, `import "example.org/fmt.v2"`), wantAll: "nearly every scenario runs a declaration in internal/app/app.go"},
		{name: "an import replaced by one with another name", change: edit(`import "fmt"`, `import "os"`), want: "a live"},
		{name: "an import of a package new to the binary", change: edit(`import "fmt"`, "import \"fmt\"\nimport \""+modulePrefix+"internal/other\""), wantAll: "no answer for internal/app/app.go"},
		{name: "an import of a package already in the binary", change: edit(`import "fmt"`, "import \"fmt\"\nimport \""+modulePrefix+"internal/app\""), want: "a live"},
		{name: "one more import", change: edit(`import "fmt"`, "import \"fmt\"\nimport \"os\""), want: "a live"},
		{name: "a library new to the binary", change: edit(`import "fmt"`, "import \"fmt\"\nimport \"net/http/pprof\""), wantAll: "no answer for internal/app/app.go"},
		{name: "a library only code outside the binary imports", since: map[string]string{"internal/other/other.go": "package other\n\nimport \"net/http/pprof\"\n"},
			change: edit(`import "fmt"`, "import \"fmt\"\nimport _ \"net/http/pprof\""), wantAll: "no answer for internal/app/app.go"},
		{name: "a library only the suite imports", change: edit(`import "fmt"`, "import \"fmt\"\nimport _ \"os/user\""), wantAll: "no answer for internal/app/app.go"},
		{name: "the last import of a library outside the suite", since: edit(`import "fmt"`, "import \"fmt\"\nimport _ \"os/user\""),
			change: map[string]string{"internal/app/app.go": appGo}, wantAll: "no answer for internal/app/app.go"},
		{name: "the last import of a library", since: edit(`import "fmt"`, "import \"fmt\"\nimport \"net/http/pprof\""),
			change: map[string]string{"internal/app/app.go": appGo}, wantAll: "no answer for internal/app/app.go"},
		{name: "lines moved since the recording", since: edit("// limit", "// More.\n// Lines.\n// limit"),
			change: map[string]string{"internal/app/app.go": strings.Replace(strings.Replace(appGo, "// limit", "// More.\n// Lines.\n// limit", 1), `"one"`, `"1"`, 1)}, want: "a b live"},
		{name: "a function newer than the recording", since: edit("func One", "func Two() {\n\tfmt.Println(2)\n}\n\nfunc One"),
			change:  map[string]string{"internal/app/app.go": strings.Replace(appGo, "func One", "func Two() {\n\tfmt.Println(3)\n}\n\nfunc One", 1)},
			wantAll: "no answer for internal/app/app.go"},
		{name: "a scenario that moved since the recording", since: map[string]string{suiteDir + "features/b.feature": "Feature: b\n\n\n  Scenario: b\n"},
			change: edit(`"one"`, `"1"`), want: "a b live"},
		{name: "a package outside the binary", change: map[string]string{"internal/other/other.go": "package other\n\nfunc F() { _ = 1 }\n"}, wantAll: "no answer for internal/other/other.go"},
		{name: "a file that is not Go", change: map[string]string{"internal/app/run.sh": "false\n"}, wantAll: "no rule covers internal/app/run.sh"},
		{name: "a file for which the live suite does not run", change: map[string]string{"LICENSE": "b\n"}, want: ""},
		{name: "no live filter to ask", since: map[string]string{liveWorkflowFile: "jobs:\n"}, change: map[string]string{"LICENSE": "b\n"}, wantAll: "no rule covers LICENSE"},
		{name: "documentation", change: map[string]string{"docs/a.md": "b\n"}, want: ""},
		{name: "a feature file", change: map[string]string{suiteDir + "features/c.feature": "Feature: c\n  Scenario: c\n    Given x\n"}, want: "c"},
		{name: "a removed feature file", change: map[string]string{suiteDir + "features/c.feature": ""}, wantAll: "has no scenario"},
		{name: "the suite", change: map[string]string{suiteDir + "suite_test.go": "package x\n"}, wantAll: "matches the rule on line 4"},
		{name: "a basic scenario that moved", change: map[string]string{
			suiteDir + "features/a.feature": "Feature: a\n\n  Scenario: a\n", "internal/app/app.go": strings.Replace(appGo, `"one"`, `"1"`, 1)}, want: "a b live"},
		{name: "a basic scenario with a new name", change: map[string]string{
			suiteDir + "features/a.feature": "Feature: a\n  Scenario: x\n", "internal/app/app.go": strings.Replace(appGo, `"one"`, `"1"`, 1)}, wantAll: `0 scenarios have the basic one's name "a"`},
		{name: "a file name git quotes", change: map[string]string{"internal/app/a\tb.txt": "x\n"}, wantAll: "no rule covers internal/app/a\tb.txt"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r, rec := newRepo(t)
			base := rec.Commit
			if tt.since != nil {
				base = r.commit(tt.since)
			}
			sel, err := selectScenarios(r.dir, base, r.commit(tt.change), rec)
			if err != nil {
				t.Fatal(err)
			}
			if tt.wantAll != "" {
				if !sel.All || !strings.Contains(sel.Reason, tt.wantAll) || len(sel.Scenarios) != sel.Total {
					t.Fatalf("all %v (%s), %d of %d; want all: %s", sel.All, sel.Reason, len(sel.Scenarios), sel.Total, tt.wantAll)
				}
				return
			}
			if got := letters(sel.Scenarios); sel.All || got != tt.want {
				t.Errorf("all %v (%s), scenarios %q; want %q", sel.All, sel.Reason, got, tt.want)
			}
		})
	}
}

// One blocker must not hide the others: removing it alone would narrow nothing.
func TestEveryBlockerIsReported(t *testing.T) {
	r, rec := newRepo(t)
	base := r.commit(map[string]string{"internal/app/late.go": "package app\n\nfunc Late() {\n\t_ = 1\n}\n"})
	head := r.commit(map[string]string{
		"docs/a.md":                     "b\n",
		suiteDir + "suite_test.go":      "package x\n",
		"internal/app/app.go":           strings.NewReplacer(`"shared"`, `"s"`, `"one"`, `"1"`, `fmt.Println("never")`, "_ = 1\n\tfmt.Println(\"never\")\n\t_ = 2").Replace(appGo), // Never changes in two places
		suiteDir + "features/a.feature": "Feature: a\n  Scenario: renamed\n",
		"internal/app/late.go":          "package app\n\nfunc Late() {\n\t_ = 2\n}\n",
		"internal/app/own.go":           "",
		"internal/app/run.sh":           "false\n",
		"internal/other/other.go":       "package other\n\nfunc F() { _ = 1 }\n",
	})
	want := []blocker{
		{byRule, suiteDir + "suite_test.go", ""},
		{sharedCode, "Shared in internal/app/app.go", ""},
		{neverRun, "Never in internal/app/app.go", ""},
		{newer, "internal/app/late.go", ""},
		{newImports, "internal/app/own.go", ""},
		{notGo, "internal/app/run.sh", ""},
		{notCompiled, "internal/other/other.go", ""},
		{noBasic, "a", ""},
	}
	sel, err := selectScenarios(r.dir, base, head, rec)
	if err != nil {
		t.Fatal(err)
	}
	if !sel.All || len(sel.Scenarios) != sel.Total || len(sel.Blockers) == 0 || sel.Reason != sel.Blockers[0].Reason {
		t.Fatalf("all %v (%s), %d of %d", sel.All, sel.Reason, len(sel.Scenarios), sel.Total)
	}
	for i := range sel.Blockers {
		if sel.Blockers[i].Reason == "" {
			t.Errorf("%s has no reason", sel.Blockers[i].What)
		}
		sel.Blockers[i].Reason = ""
	}
	if !slices.Equal(sel.Blockers, want) {
		t.Errorf("blockers\n%v\nwant\n%v", sel.Blockers, want)
	}
	if sel, err = selectScenarios(r.dir, base, head, recording{}); err != nil || len(sel.Blockers) != 6 || sel.Blockers[1].Code != noRecording {
		t.Errorf("without a recording: %v, %v", sel.Blockers, err)
	}
}

// A scenario whose recording holds only shared code tests something the
// recording cannot see.
func TestScenarioWithoutCodeOfItsOwnIsAlwaysSelected(t *testing.T) {
	r, rec := newRepo(t)
	d := slices.Index(rec.Scenarios, "features/d.feature:2")
	rec.Files["internal/app/own.go"] = slices.DeleteFunc(rec.Files["internal/app/own.go"], func(b []int) bool { return b[2] == d })
	rec.Files["internal/forge/own.go"] = [][]int{{1, 1, d}} // the suite's client
	head := r.commit(map[string]string{"internal/app/app.go": strings.Replace(appGo, `"one"`, `"1"`, 1)})
	sel, err := selectScenarios(r.dir, rec.Commit, head, rec)
	if err != nil {
		t.Fatal(err)
	}
	if got := letters(sel.Scenarios); got != "a b d live" {
		t.Errorf("selected %q, want %q", got, "a b d live")
	}
}

// Code of the suite that no recorded scenario runs may be for live runs only.
func TestUnrunSuiteCodeSelectsEveryScenario(t *testing.T) {
	r, rec := newRepo(t)
	file := suiteCode + "pool.go"
	base := r.commit(map[string]string{file: "package x\n\nfunc F() {\n\t_ = 1\n}\n"})
	rec.Commit = base
	head := r.commit(map[string]string{file: "package x\n\nfunc F() {\n\t_ = 2\n}\n"})
	for by, wantAll := range map[int]bool{-1: true, 1: false} {
		block := []int{3, 5}
		if by >= 0 {
			block = append(block, by)
		}
		rec.Files[file] = [][]int{block, {7, 9, 1}} // others run the rest of the file
		sel, err := selectScenarios(r.dir, base, head, rec)
		if err != nil || sel.All != wantAll {
			t.Errorf("run by %d: all %v (%s, %v), want %v", by, sel.All, sel.Reason, err, wantAll)
		}
	}
}

// Two scenarios with one name cannot be told apart after lines have moved.
func TestScenariosWithOneNameAreAlwaysSelected(t *testing.T) {
	r, rec := newRepo(t)
	r.commit(map[string]string{suiteDir + "features/b.feature": "Feature: b\n  Scenario: b\n\n  Scenario: b\n"})
	base := r.commit(map[string]string{"README.md": "x\n"})
	sel, err := selectScenarios(r.dir, base, r.commit(map[string]string{"internal/app/app.go": strings.Replace(appGo, `"one"`, `"1"`, 1)}), rec)
	if err != nil {
		t.Fatal(err)
	}
	if got := letters(sel.Scenarios); got != "a b b live" {
		t.Errorf("selected %q, want %q", got, "a b b live")
	}
}

func TestRunWithoutRecordingSelectsEveryScenario(t *testing.T) {
	r, rec := newRepo(t)
	head := r.commit(map[string]string{"internal/app/app.go": strings.Replace(appGo, `"one"`, `"1"`, 1)})
	out := filepath.Join(t.TempDir(), "selection.json")
	if err := run(r.dir, rec.Commit, head, "", "", out, false); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil || !strings.Contains(string(data), `"all":true`) {
		t.Errorf("selection %s, %v; want every scenario", data, err)
	}
}

func TestLoadRecordingRefusesWhatIsNone(t *testing.T) {
	for _, text := range []string{"", "{}", `{"commit":"c","scenarios":["s"],"files":{"f.go":[[1,2,1]]}}`} {
		file := filepath.Join(t.TempDir(), "recording.json")
		if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := loadRecording(file); err == nil {
			t.Errorf("%q passes for a recording", text)
		}
	}
}

func TestReadRecordingsRefusesAnEmptyOne(t *testing.T) {
	dir := t.TempDir()
	if _, err := readRecordings(dir, "c"); err == nil {
		t.Error("no scenario passes for a recording")
	}
	one := filepath.Join(dir, "0")
	if err := os.Mkdir(one, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"scenario": "features/a.feature:2", "profile.txt": modulePrefix + "a.go:1.1,2.2 1 0\n"} {
		if err := os.WriteFile(filepath.Join(one, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := readRecordings(dir, "c"); err == nil {
		t.Error("a scenario that ran no code passes for recorded")
	}
}

func TestOldLines(t *testing.T) {
	// Lines 3-4 became 3; line 7 was deleted; two lines were added after 9.
	hunks := parseHunks("@@ -3,2 +3 @@ f\n@@ -7 +5,0 @@\n@@ -9,0 +8,2 @@\n")
	want := map[int][2]int{1: {1, 1}, 3: {3, 4}, 4: {5, 5}, 5: {6, 6}, 6: {8, 8}, 7: {9, 9}, 8: {9, 10}, 9: {9, 10}, 10: {10, 10}}
	for line, w := range want {
		if first, last := oldLines(hunks, line); [2]int{first, last} != w {
			t.Errorf("line %d was %d-%d, want %v", line, first, last, w)
		}
	}
}

func TestParseRulesErrors(t *testing.T) {
	for _, text := range []string{"^a$", "( none", "^a$ none features/a.feature", "basic"} {
		if _, err := parseRules(strings.NewReader(text)); err == nil {
			t.Errorf("%q parses", text)
		}
	}
}

func TestLiveFilterIsInTheWorkflow(t *testing.T) {
	text, err := os.ReadFile("../../" + liveWorkflowFile)
	if err != nil {
		t.Fatal(err)
	}
	filter := liveFilter(string(text))
	if filter == nil {
		t.Fatal("e2e.yml has no filter to read: update liveFilterLine")
	}
	for file, want := range map[string]bool{"COMMITS.md": false, "action.yml": true, "internal/scaffold/fullsend-repo/x.yaml": true} {
		if filter.MatchString(file) != want {
			t.Errorf("%s: relevant %v, want %v", file, !want, want)
		}
	}
}

// TestSelectionRules pins what the suite's own selection.txt answers, and
// that its basic scenarios exist.
func TestSelectionRules(t *testing.T) {
	f, err := os.Open("../../" + suiteDir + "selection.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	rules, err := parseRules(f)
	if err != nil {
		t.Fatal(err)
	}
	const triage = "features/triage/triage.feature"
	for file, want := range map[string]*rule{
		"internal/cli/run_test.go":                   {},
		"docs/guides/dev/behaviour-testing.md":       {},
		suiteDir + triage:                            {paths: []string{triage}},
		suiteDir + "suite_test.go":                   {all: true},
		suiteDir + "selection.txt":                   {all: true},
		suiteDir + "github-emulator/shards.txt":      {all: true},
		suiteDir + "github-emulator/run-job.sh":      {},
		"internal/cli/testdata/a/b.json":             {},
		".github/scripts/retry-with-backoff-test.sh": {},
		".github/scripts/retry-with-backoff.sh":      nil,
		"hack/lint-links":                            {},
		"hack/behaviour-select/main.go":              {all: true},
		"pkg/behaviourtest/suite/suite.go":           nil,
		".github/workflows/e2e.yml":                  {all: true},
		"go.mod":                                     {all: true},
		"internal/mintcore/go.sum":                   {all: true},
		"internal/dispatch/cf/provisioner.go":        {all: true},
		"internal/cli/mint.go":                       {all: true},
		"internal/cli/mint_delete.go":                {all: true},
		"internal/cli/minttoken.go":                  nil,
		".github/actions/mint-token/action.yml":      {all: true},
		"internal/cli/run.go":                        nil,
		".github/workflows/reusable-dispatch.yml":    nil,
	} {
		got, ok := rules.match(file)
		if ok != (want != nil) || ok && (got.all != want.all || !reflect.DeepEqual(got.paths, want.paths)) {
			t.Errorf("%s: matched %v, all %v, paths %v; want %+v", file, ok, got.all, got.paths, want)
		}
	}
	scenarios, err := readScenarios("../..", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range rules.basics {
		if n := len(named(scenarios, name)); n != 1 {
			t.Errorf("%d scenarios have the basic one's name %q: update selection.txt", n, name)
		}
	}
	if len(rules.basics) == 0 {
		t.Error("selection.txt has no basic scenario")
	}
}
