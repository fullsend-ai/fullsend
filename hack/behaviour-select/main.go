// Command behaviour-select says which behaviour scenarios a change needs.
//
//	go run ./hack/behaviour-select -base origin/main -recording recording.json -o selection.json
//
// The rules in e2e/behaviour/selection.txt answer first. For Go code they do
// not cover, the recording answers: which scenarios ran the changed lines when
// behaviour-recording.yml last ran each scenario alone with Go's coverage on.
// Whatever neither can answer for selects every scenario, and so does a
// missing recording. A scenario without a recording is always selected, such
// as one that only runs on real GitHub.
//
// With -record it makes the recording from one directory per scenario. With
// -failures it compares the selection with a run's failure-class.json.
package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"html"
	"os"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/behaviourfail"
)

const (
	suiteDir  = "e2e/behaviour/"
	suiteCode = "pkg/behaviourtest/"
)

// suiteUses is the suite's code and the product code it calls itself, in every
// scenario, to set up and check: having run it says nothing about what a
// scenario tests.
var suiteUses = regexp.MustCompile(`^(` + suiteCode + `|internal/(config|forge|security)/)`)

// Code that at least this share of the recorded scenarios runs is shared:
// setup, dispatch and the like. The scenarios a change needs only because of
// shared code are listed apart, to show what the shared code costs.
const sharedNum, sharedDen = 3, 4

func (rec recording) shared(by []int) bool {
	return len(by)*sharedDen >= len(rec.Scenarios)*sharedNum
}

// selection is the answer for one change.
type selection struct {
	Base     string `json:"base"`
	Head     string `json:"head"`
	Recorded string `json:"recorded"` // the recording's commit; empty without one

	// All is set when every scenario is needed, with the Reason.
	All    bool   `json:"all"`
	Reason string `json:"reason,omitempty"`

	Total     int    `json:"total"`
	Scenarios []pick `json:"scenarios"`

	// SharedOnly are the further scenarios that run code the change touches,
	// but only code that nearly every scenario runs.
	SharedOnly []pick `json:"shared_only"`

	// Features is the selection for BEHAVIOUR_FEATURES, with the shared ones:
	// nothing is skipped that runs changed code. Empty runs everything. A
	// change that needs no scenario still gets the basic ones.
	Features string `json:"features"`
}

type pick struct {
	Path string `json:"path"`
	Name string `json:"name"`
	Why  string `json:"why,omitempty"`
}

func main() {
	repo := flag.String("repo", ".", "repository `directory`, with the change checked out")
	base := flag.String("base", "origin/main", "commit the change starts from")
	head := flag.String("head", "HEAD", "commit with the change")
	from := flag.String("recording", "", "recording `file`; empty selects every scenario unless the rules answer")
	record := flag.String("record", "", "make a recording from this `directory` instead, one subdirectory per scenario")
	failures := flag.String("failures", "", "failure-class.json `file` of a full run: also say which of its failed scenarios the selection leaves out")
	out := flag.String("o", "", "`file` to write the selection or the recording to, as JSON")
	flag.Parse()

	if err := run(*repo, *base, *head, *from, *record, *failures, *out); err != nil {
		// Quoted: a file name in it can hold a line break, and a line of its own
		// could pass for a workflow command in a job's log.
		fmt.Fprintf(os.Stderr, "behaviour-select: %q\n", err)
		os.Exit(1)
	}
}

func run(repo, base, head, from, record, failures, out string) error {
	headSHA, err := git(repo, "rev-parse", "--verify", head+"^{commit}")
	if err != nil {
		return err
	}
	headSHA = strings.TrimSpace(headSHA)
	if record != "" {
		rec, err := readRecordings(record, headSHA)
		if err != nil {
			return err
		}
		fmt.Printf("Recorded %d scenarios over %d files at %s.\n", len(rec.Scenarios), len(rec.Files), headSHA)
		return writeJSON(out, rec)
	}
	// From the merge base, so what main gained since is not part of the change.
	baseSHA, err := git(repo, "merge-base", base, headSHA)
	if err != nil {
		return err
	}
	var rec recording
	if from != "" {
		if rec, err = loadRecording(from); err != nil {
			return err
		}
	}
	sel, err := selectScenarios(repo, strings.TrimSpace(baseSHA), headSHA, rec)
	if err != nil {
		return err
	}
	fmt.Print(sel.markdown())
	if failures != "" {
		text, err := sel.compare(repo, failures)
		if err != nil {
			return err
		}
		fmt.Print(text)
	}
	return writeJSON(out, sel)
}

// compare says which failed scenarios of a run the selection leaves out.
func (sel selection) compare(repo, file string) (string, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	var report behaviourfail.Report
	if err := json.Unmarshal(data, &report); err != nil {
		return "", fmt.Errorf("%s: %w", file, err)
	}
	scenarios, err := readScenarios(repo, sel.Head)
	if err != nil {
		return "", err
	}
	run := strings.Fields(sel.Features)
	failed, missed := 0, []string{}
	for _, f := range report.Failures {
		if f.Feature == "" {
			continue // the suite did not start
		}
		failed++
		in := len(run) == 0 || slices.ContainsFunc(scenarios, func(p pick) bool {
			return featureFile(p.Path) == f.Feature && sameScenario(p.Name, f.Scenario) && slices.Contains(run, p.Path)
		})
		if !in {
			missed = append(missed, fmt.Sprintf("- %s: %s (%s failure)\n", f.Feature, html.EscapeString(f.Scenario), f.Class))
		}
	}
	return fmt.Sprintf("\n### Failed scenarios the selection leaves out: %d of %d\n\n%s", len(missed), failed, strings.Join(missed, "")), nil
}

var placeholder = regexp.MustCompile(`<[^<>]+>`)

// sameScenario says whether a run's scenario name comes from this one in the
// feature file. An outline's examples replace its placeholders.
func sameScenario(inFile, inRun string) bool {
	parts := placeholder.Split(inFile, -1)
	for i, p := range parts {
		parts[i] = regexp.QuoteMeta(p)
	}
	return regexp.MustCompile("^" + strings.Join(parts, ".*") + "$").MatchString(inRun)
}

func writeJSON(file string, v any) error {
	if file == "" {
		return nil
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return os.WriteFile(file, append(data, '\n'), 0o644)
}

func selectScenarios(repo, base, head string, rec recording) (selection, error) {
	sel := selection{Base: base, Head: head, Recorded: rec.Commit, Scenarios: []pick{}, SharedOnly: []pick{}}
	scenarios, err := readScenarios(repo, head)
	if err != nil {
		return sel, err
	}
	sel.Total = len(scenarios)
	text, err := git(repo, "show", head+":"+suiteDir+"selection.txt")
	if err != nil {
		return sel, err
	}
	rules, err := parseRules(strings.NewReader(text))
	if err != nil {
		return sel, fmt.Errorf("selection.txt: %w", err)
	}
	lists, err := git(repo, "ls-tree", "-r", "--name-only", head, "--", suiteDir+"features")
	if err != nil {
		return sel, err
	}
	for _, file := range strings.Fields(lists) {
		if path.Base(file) != folderFile {
			continue
		}
		text, err := git(repo, "show", head+":"+file)
		if err != nil {
			return sel, err
		}
		if err := rules.parseFolder(strings.TrimPrefix(path.Dir(file), suiteDir), text); err != nil {
			return sel, err
		}
	}
	liveWorkflow, err := git(repo, "show", head+":"+liveWorkflowFile)
	if err != nil {
		return sel, err
	}
	live := liveFilter(liveWorkflow)
	// Both names of a renamed file count as changed.
	names, err := git(repo, "diff", "-z", "--name-only", "--no-renames", base, head)
	if err != nil {
		return sel, err
	}

	all := func(why string) (selection, error) {
		sel.All, sel.Reason, sel.Scenarios = true, why, scenarios
		return sel, nil
	}
	needed := map[string]string{} // path -> why
	need := func(path, why string) {
		if needed[path] == "" {
			needed[path] = why
		}
	}
	var uses []use
	asked := false // the recording answered for a file
	for _, file := range strings.FieldsFunc(names, func(r rune) bool { return r == 0 }) {
		if ru, ok := rules.match(file); ok {
			if ru.all {
				return all(fmt.Sprintf("%s matches the rule on line %d", file, ru.line))
			}
			for _, p := range ru.paths {
				found := false
				for _, s := range scenarios {
					if strings.HasPrefix(s.Path, p+":") {
						need(s.Path, "its feature file changed")
						found = true
					}
				}
				if !found {
					return all(p + " has no scenario")
				}
			}
			continue
		}
		owners := rules.owners(file)
		for _, folder := range owners {
			for _, s := range scenarios {
				if strings.HasPrefix(s.Path, folder+"/") {
					need(s.Path, "its folder lists "+file)
				}
			}
		}
		if !strings.HasSuffix(file, ".go") {
			if len(owners) > 0 {
				asked = true
				continue
			}
			if live != nil && !live.MatchString(file) || file == "Makefile" && sameCommands(repo, base, head) {
				continue
			}
			return all("no rule covers " + file + ", and only Go code is recorded")
		}
		if rec.Commit == "" {
			return all("there is no recording to look up " + file)
		}
		found, known, err := rec.lookUp(repo, base, head, file)
		if err != nil {
			return sel, err
		}
		if !known && len(owners) > 0 {
			// Code newer than the recording: whoever ran any of the file too.
			found, known = []use{{what: file, by: rec.ran(file)}}, true
		}
		if !known {
			return all("the recording has no answer for " + file)
		}
		// The suite has code only a live run needs, such as its repo pool.
		if len(owners) == 0 && strings.HasPrefix(file, suiteCode) && slices.ContainsFunc(found, func(u use) bool { return u.unrun }) {
			return all("no recorded scenario runs all the changed code in " + file)
		}
		uses, asked = append(uses, found...), true
	}

	var shared []use
	if asked {
		for _, name := range rules.basics {
			found := named(scenarios, name)
			if len(found) != 1 {
				return all(fmt.Sprintf("%d scenarios have the basic one's name %q", len(found), name))
			}
			need(found[0].Path, "always runs")
		}
		// Line numbers move, so a recorded scenario is found by its name.
		now, err := rec.scenariosNow(repo, scenarios)
		if err != nil {
			return sel, err
		}
		for i, own := range rec.ownCode() {
			if !own {
				now[i] = ""
			}
		}
		for _, s := range scenarios {
			if !slices.Contains(now, s.Path) {
				need(s.Path, "has no recording")
			}
		}
		for _, u := range uses {
			if rec.shared(u.by) {
				shared = append(shared, u)
				continue
			}
			for _, i := range u.by {
				need(now[i], "runs "+u.what)
			}
		}
		for _, u := range shared {
			for _, i := range u.by {
				at := slices.IndexFunc(scenarios, func(s pick) bool { return s.Path == now[i] })
				seen := slices.ContainsFunc(sel.SharedOnly, func(s pick) bool { return s.Path == now[i] })
				if at >= 0 && !seen && needed[now[i]] == "" {
					sel.SharedOnly = append(sel.SharedOnly, pick{scenarios[at].Path, scenarios[at].Name, "runs " + u.what})
				}
			}
		}
	}
	for _, s := range scenarios {
		if why := needed[s.Path]; why != "" {
			sel.Scenarios = append(sel.Scenarios, pick{s.Path, s.Name, why})
		}
	}
	var run []string
	for _, name := range rules.basics {
		for _, s := range named(scenarios, name) {
			run = append(run, s.Path)
		}
	}
	if picks := slices.Concat(sel.Scenarios, sel.SharedOnly); len(picks) > 0 {
		run = nil
		for _, p := range picks {
			run = append(run, p.Path)
		}
	}
	sel.Features = strings.Join(run, " ")
	return sel, nil
}

func named(scenarios []pick, name string) []pick {
	var out []pick
	for _, s := range scenarios {
		if s.Name == name {
			out = append(out, s)
		}
	}
	return out
}

// sameCommands says whether the make targets of a live run do the same at both
// commits: behaviour-test, and go-build, with which action.yml builds the CLI.
func sameCommands(repo, base, head string) bool {
	// make -n prints the commands. This adds the shell and the environment they
	// would get: a line with "+" runs even so.
	const printEnv = "\ngo-build behaviour-test: behaviour-select-env\n" +
		"behaviour-select-env:\n\t+@echo '$(SHELL) $(.SHELLFLAGS)'; env\n"
	var plans [2]string
	for i, ref := range []string{base, head} {
		makefile, err := git(repo, "show", ref+":Makefile")
		if err != nil {
			return false
		}
		// One at a time, since a target can have an environment of its own.
		for _, target := range []string{"go-build", "behaviour-test"} {
			plan := exec.Command("make", "-n", "-f", "-", target)
			plan.Dir, plan.Stdin = repo, strings.NewReader(makefile+printEnv)
			out, err := plan.Output()
			if err != nil {
				return false
			}
			plans[i] += string(out)
		}
	}
	return plans[0] == plans[1]
}

// lookUp asks the recording about one changed Go file.
func (rec recording) lookUp(repo, base, head, file string) ([]use, bool, error) {
	var texts [3]string
	for i, ref := range []string{rec.Commit, base, head} {
		names, err := git(repo, "ls-tree", "--name-only", ref, "--", file)
		if err != nil {
			return nil, false, err
		}
		if names == "" {
			continue
		}
		if texts[i], err = git(repo, "show", ref+":"+file); err != nil {
			return nil, false, err
		}
	}
	var hunks [2][]hunk
	for i, refs := range [][2]string{{rec.Commit, base}, {base, head}} {
		diff, err := git(repo, "diff", "-U0", "--no-renames", "--no-ext-diff", "--no-color", refs[0], refs[1], "--", file)
		if err != nil {
			return nil, false, err
		}
		hunks[i] = parseHunks(diff)
	}
	return rec.goFile(file, texts[0], texts[1], texts[2], hunks[0], hunks[1])
}

// ran returns the recorded scenarios that ran any code of file.
func (rec recording) ran(file string) []int {
	var by []int
	for _, b := range rec.Files[file] {
		by = append(by, b[2:]...)
	}
	slices.Sort(by)
	return slices.Compact(by)
}

// ownCode says of every recorded scenario whether it ran any code that is
// neither shared nor used by the suite itself. One that did not tests something the recording
// cannot see, so it counts as not recorded.
func (rec recording) ownCode() []bool {
	own := make([]bool, len(rec.Scenarios))
	for file, blocks := range rec.Files {
		if suiteUses.MatchString(file) {
			continue
		}
		for _, b := range blocks {
			for _, i := range b[2:] {
				own[i] = own[i] || !rec.shared(b[2:])
			}
		}
	}
	return own
}

// scenariosNow returns the present path of every recorded scenario, empty for
// one that is gone, renamed or shares its name with another.
func (rec recording) scenariosNow(repo string, scenarios []pick) ([]string, error) {
	then, err := readScenarios(repo, rec.Commit)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(rec.Scenarios))
	for i, recorded := range rec.Scenarios {
		at := slices.IndexFunc(then, func(s pick) bool { return s.Path == recorded })
		if at < 0 {
			return nil, fmt.Errorf("the recording names %s, which is no scenario at %s", recorded, rec.Commit)
		}
		var found []string
		for _, s := range scenarios {
			if featureFile(s.Path) == featureFile(recorded) && s.Name == then[at].Name {
				found = append(found, s.Path)
			}
		}
		if len(found) == 1 {
			out[i] = found[0]
		}
	}
	return out, nil
}

const liveWorkflowFile = ".github/workflows/e2e.yml"

var liveFilterLine = regexp.MustCompile(`grep -qE '(.*)'; then`)

// liveFilter returns the filter with which e2e.yml decides whether a change
// runs the live suite at all, nil if it is not there. A change that matches
// nothing in it skips the suite already.
func liveFilter(workflow string) *regexp.Regexp {
	m := liveFilterLine.FindStringSubmatch(workflow)
	if m == nil {
		return nil
	}
	filter, err := regexp.Compile(m[1])
	if err != nil {
		return nil
	}
	return filter
}

func featureFile(path string) string { return path[:strings.LastIndex(path, ":")] }

var scenarioHeader = regexp.MustCompile(`^\s*Scenario(?: Outline)?:\s*(.*?)\s*$`)

// readScenarios returns every scenario at ref.
func readScenarios(repo, ref string) ([]pick, error) {
	files, err := git(repo, "ls-tree", "-r", "--name-only", ref, "--", suiteDir+"features")
	if err != nil {
		return nil, err
	}
	var out []pick
	for _, file := range strings.Fields(files) {
		if !strings.HasSuffix(file, ".feature") {
			continue
		}
		text, err := git(repo, "show", ref+":"+file)
		if err != nil {
			return nil, err
		}
		for i, line := range strings.Split(text, "\n") {
			if m := scenarioHeader.FindStringSubmatch(line); m != nil {
				out = append(out, pick{Path: strings.TrimPrefix(file, suiteDir) + ":" + strconv.Itoa(i+1), Name: m[1]})
			}
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no scenarios at %s", ref)
	}
	return out, nil
}

func (sel selection) markdown() string {
	var b strings.Builder
	b.WriteString("### Behaviour scenarios this change needs\n\n")
	if sel.All {
		fmt.Fprintf(&b, "All %d: %s.\n", sel.Total, sel.Reason)
		return b.String()
	}
	fmt.Fprintf(&b, "%d of %d.\n", len(sel.Scenarios)+len(sel.SharedOnly), sel.Total)
	list := func(picks []pick) {
		b.WriteString("\n")
		for _, p := range picks {
			fmt.Fprintf(&b, "- `%s` %s (%s)\n", p.Path, html.EscapeString(p.Name), cmp.Or(p.Why, "needed"))
		}
	}
	if len(sel.Scenarios) > 0 {
		list(sel.Scenarios)
	}
	if n := len(sel.SharedOnly); n > 0 {
		fmt.Fprintf(&b, "\n<details><summary>%d of them only run changed code that nearly every scenario runs</summary>\n", n)
		list(sel.SharedOnly)
		b.WriteString("\n</details>\n")
	}
	return b.String()
}

func git(repo string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", repo, "-c", "core.quotePath=false"}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}
