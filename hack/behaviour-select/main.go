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
// -plan it writes the answer down for one run of the live suite, with all it
// came from, and with -compare it checks such a plan against what that run did.
package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	suiteDir  = "e2e/behaviour/"
	suiteCode = "pkg/behaviourtest/"
)

// suiteUses is the suite's code and the product code it calls itself, in every
// scenario, to set up and check: having run it says nothing about what a
// scenario tests.
var suiteUses = regexp.MustCompile(`^(` + suiteCode + `|internal/(config|forge|security)/)`)

// suiteOnly is the code the suite links and fullsend does not.
// ponytail: a list by hand; the recording could name each file's programs.
var suiteOnly = regexp.MustCompile(`^(` + suiteDir + `|` + suiteCode + `|internal/(behaviourfail|e2etest)/)`)

// Code that at least this share of the recorded scenarios runs is shared:
// setup, dispatch and the like. A change to it selects every scenario.
const sharedNum, sharedDen = 3, 4

func (rec recording) shared(by []int) bool {
	return len(by)*sharedDen >= len(rec.Scenarios)*sharedNum
}

// selection is the answer for one change.
type selection struct {
	Base     string `json:"base"`
	Head     string `json:"head"`
	Recorded string `json:"recorded"` // the recording's commit; empty without one

	// All is set when every scenario is needed, with the Reason: that of the
	// first of the Blockers. They are the causes found, each once. Without an
	// answer from the recording for any file, the basic scenarios are not checked.
	All      bool      `json:"all"`
	Reason   string    `json:"reason,omitempty"`
	Blockers []blocker `json:"blockers,omitempty"`

	Total     int    `json:"total"`
	Scenarios []pick `json:"scenarios"`

	relevant bool // e2e.yml's filter lets the live suite run
}

// blocker is one cause for selecting every scenario. While a change has
// several, removing one of them narrows nothing.
type blocker struct {
	Code   string `json:"code"`
	What   string `json:"what"` // the file, or the code in it
	Reason string `json:"reason"`
}

// The blocker codes. The reasons are for people and may change.
const (
	byRule      = "rule"         // a rule in selection.txt says so
	noScenario  = "no-scenario"  // a feature file that has none left
	notGo       = "not-go"       // no rule, and only Go code is recorded
	noRecording = "no-recording" // nothing to look up in
	newImports  = "imports"      // it changes which packages the programs contain
	notCompiled = "not-compiled" // its package is in neither recorded program
	newer       = "newer"        // code the recording is too old to know
	neverRun    = "never-run"    // compiled, but no recorded scenario runs it
	sharedCode  = "shared"       // nearly every recorded scenario runs it
	noBasic     = "no-basic"     // a basic scenario is not found
	failed      = "error"        // looking it up failed
)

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
	asPlan := flag.Bool("plan", false, "write a plan for one run instead of the selection")
	against := flag.String("compare", "", "compare this plan `file` with a run of every scenario instead")
	rows := flag.String("rows", "", "with -compare, the run's observations.jsonl `file`")
	result := flag.String("result", "", "with -compare, the `result` of the job: success, failure, cancelled or skipped")
	out := flag.String("o", "", "`file` to write the answer to, as JSON")
	flag.Parse()

	var err error
	if *against != "" {
		err = runCompare(*against, *rows, *result, *out)
	} else {
		err = run(*repo, *base, *head, *from, *record, *out, *asPlan)
	}
	if err != nil {
		// Quoted: a file name in it can hold a line break, and a line of its own
		// could pass for a workflow command in a job's log.
		fmt.Fprintf(os.Stderr, "behaviour-select: %q\n", err)
		os.Exit(1)
	}
}

func run(repo, base, head, from, record, out string, asPlan bool) error {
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
	if asPlan {
		p, err := makePlan(repo, sel, from)
		if err != nil {
			return err
		}
		return writeJSON(out, p)
	}
	return writeJSON(out, sel)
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
	sel := selection{Base: base, Head: head, Recorded: rec.Commit, Scenarios: []pick{}}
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
	liveWorkflow, err := git(repo, "show", head+":"+liveWorkflowFile)
	if err != nil {
		return sel, err
	}
	live := liveFilter(liveWorkflow)
	sel.relevant = live == nil
	// Both names of a renamed file count as changed.
	names, err := git(repo, "diff", "-z", "--name-only", "--no-renames", base, head)
	if err != nil {
		return sel, err
	}

	block := func(code, what, why string) {
		if b := (blocker{code, what, why}); !slices.Contains(sel.Blockers, b) {
			sel.Blockers = append(sel.Blockers, b)
		}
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
		sel.relevant = sel.relevant || live.MatchString(file)
		if ru, ok := rules.match(file); ok {
			if ru.all {
				block(byRule, file, fmt.Sprintf("%s matches the rule on line %d", file, ru.line))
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
					block(noScenario, file, p+" has no scenario")
				}
			}
			continue
		}
		if !strings.HasSuffix(file, ".go") {
			if live != nil && !live.MatchString(file) {
				continue
			}
			block(notGo, file, "no rule covers "+file+", and only Go code is recorded")
			continue
		}
		if rec.Commit == "" {
			block(noRecording, file, "there is no recording to look up "+file)
			continue
		}
		found, unknown, err := rec.lookUp(repo, base, head, file)
		if err != nil {
			if len(sel.Blockers) == 0 {
				return sel, err
			}
			unknown = failed
		}
		if unknown != "" {
			block(unknown, file, "the recording has no answer for "+file)
			continue
		}
		for _, u := range found {
			if len(u.by) == 0 { // a live run may still need it
				block(neverRun, u.what, "no recorded scenario runs "+u.what)
			} else if rec.shared(u.by) {
				block(sharedCode, u.what, "nearly every scenario runs "+u.what)
			}
		}
		uses, asked = append(uses, found...), true
	}

	if asked {
		for _, name := range rules.basics {
			found := named(scenarios, name)
			if len(found) != 1 {
				block(noBasic, name, fmt.Sprintf("%d scenarios have the basic one's name %q", len(found), name))
				continue
			}
			need(found[0].Path, "always runs")
		}
	}
	if len(sel.Blockers) > 0 {
		sel.All, sel.Reason, sel.Scenarios = true, sel.Blockers[0].Reason, scenarios
		return sel, nil
	}
	if asked {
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
			for _, i := range u.by {
				need(now[i], "runs "+u.what)
			}
		}
	}
	for _, s := range scenarios {
		if why := needed[s.Path]; why != "" {
			sel.Scenarios = append(sel.Scenarios, pick{s.Path, s.Name, why})
		}
	}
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

// lookUp asks the recording about one changed Go file. unknown is the code of
// the blocker when it has no answer.
func (rec recording) lookUp(repo, base, head, file string) (uses []use, unknown string, err error) {
	var texts [3]string
	for i, ref := range []string{rec.Commit, base, head} {
		names, err := git(repo, "ls-tree", "--name-only", ref, "--", file)
		if err != nil {
			return nil, "", err
		}
		if names == "" {
			continue
		}
		if texts[i], err = git(repo, "show", ref+":"+file); err != nil {
			return nil, "", err
		}
	}
	var hunks [2][]hunk
	for i, refs := range [][2]string{{rec.Commit, base}, {base, head}} {
		diff, err := git(repo, "diff", "-U0", "--no-renames", "--no-ext-diff", "--no-color", refs[0], refs[1], "--", file)
		if err != nil {
			return nil, "", err
		}
		hunks[i] = parseHunks(diff)
	}
	if pkgChanged, err := rec.changesPackages(repo, base, head, file, texts[1], texts[2]); err != nil || pkgChanged {
		return nil, newImports, err
	}
	return rec.goFile(file, texts[0], texts[1], texts[2], hunks[0], hunks[1])
}

// changesPackages says whether a change to a file adds a package to the
// recorded programs or takes one away. A package can change a program just by
// being in it, when it is initialized, whichever scenario runs the file. What
// the suite imports does not count: it says nothing about fullsend.
func (rec recording) changesPackages(repo, base, head, file, before, after string) (bool, error) {
	old, err := parseSource(before)
	if err != nil {
		return false, fmt.Errorf("%s: %w", file, err)
	}
	cur, err := parseSource(after)
	if err != nil {
		return false, fmt.Errorf("%s: %w", file, err)
	}
	for _, side := range []struct {
		has, had map[string]string
		ref      string // where no recorded file imports a package that comes or goes
	}{{cur.imports, old.imports, base}, {old.imports, cur.imports, head}} {
		for from := range side.has {
			if _, both := side.had[from]; both {
				continue
			}
			files, err := git(repo, "grep", "-lE", `^[[:space:]]*(import )?([[:alnum:]_.]+ )?"`+regexp.QuoteMeta(from)+`"`, side.ref, "--", "*.go")
			if exit := (*exec.ExitError)(nil); errors.As(err, &exit) && exit.ExitCode() == 1 {
				return true, nil // no file at all
			}
			if err != nil {
				return false, err
			}
			if !slices.ContainsFunc(strings.Fields(files), func(f string) bool {
				name := strings.TrimPrefix(f, side.ref+":")
				_, compiled := rec.Files[name]
				return compiled && !suiteOnly.MatchString(name)
			}) {
				return true, nil
			}
		}
	}
	return false, nil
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
	const shadow = "This is only a report: every scenario still runs."
	var b strings.Builder
	b.WriteString("### Behaviour scenarios this change needs\n\n")
	if sel.All {
		fmt.Fprintf(&b, "All %d: %s. %s\n", sel.Total, sel.Reason, shadow)
		return b.String()
	}
	fmt.Fprintf(&b, "%d of %d. %s\n", len(sel.Scenarios), sel.Total, shadow)
	if len(sel.Scenarios) > 0 {
		b.WriteString("\n")
	}
	for _, p := range sel.Scenarios {
		fmt.Fprintf(&b, "- `%s` %s (%s)\n", p.Path, html.EscapeString(p.Name), cmp.Or(p.Why, "needed"))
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
