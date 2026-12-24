// Command behaviour-select picks the behaviour scenarios a change needs, by
// comparing the change with the text of every scenario: the closest ones by
// shared words, plus those a model adds when -model names one. It saves them
// as a picks file, which the suite reads through BEHAVIOUR_PICKS
// (pkg/behaviourtest/changeselect), and prints what the change selects once
// the suite's rules are applied, as Markdown.
//
//	go run ./hack/behaviour-select -base origin/main -title "fix: ..." -o picks.json
//
// The rules are read from the checkout, so check out the change first. The
// model can only add scenarios. If it fails or gives no usable answer the
// command fails and writes no file, and a run without picks selects every
// scenario.
package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"html"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/changeselect"
)

const (
	suiteDir     = "e2e/behaviour/"
	wordPicks    = 5
	maxDiffBytes = 160_000
	modelTimeout = 5 * time.Minute

	// The report is for the environment every pull request runs in.
	reportEnvironment = "github-emulator"

	// The model gets no tools and no settings: the change is untrusted text.
	defaultCommand = `claude -p --model "$MODEL" --system-prompt "$SYSTEM_PROMPT" --tools "" --setting-sources "" --strict-mcp-config --disable-slash-commands --no-session-persistence`
)

//go:embed instructions.txt
var instructions string

var (
	// The suite's own files are left out: selection.txt answers for them.
	ownFiles = regexp.MustCompile(`^e2e/behaviour/|^docs/guides/dev/behaviour`)

	// Files shown by name only.
	nameOnly = regexp.MustCompile(`_test\.go$|_test\.(sh|py)$|-test\.sh$|^docs/|\.md$|testdata/|go\.sum$|\.lock$|^web/`)

	// What git adds around the changed lines. It says nothing about the
	// change, but words such as "new", "file" and "index" are in scenarios.
	diffMarkup = regexp.MustCompile(`(?m)^(diff --git |index |(new|deleted) file mode |(old|new) mode |(dis)?similarity index |(rename|copy) (from|to) |Binary files |--- (a/|/dev/null)|\+\+\+ (b/|/dev/null)|\\ No newline).*$|^@@ [^@]*@@`)

	jsonObject = regexp.MustCompile(`(?s)\{.*\}`)
)

func main() {
	repo := flag.String("repo", ".", "repository `directory`")
	base := flag.String("base", "origin/main", "commit the change starts from")
	head := flag.String("head", "HEAD", "commit with the change")
	title := flag.String("title", "", "title of the pull request")
	model := flag.String("model", "", "model to ask as well, passed to the command as $MODEL; empty matches words only")
	command := flag.String("model-command", defaultCommand, "shell command that reads the prompt on stdin and prints the answer; $SYSTEM_PROMPT holds the instructions")
	out := flag.String("o", "behaviour-picks.json", "picks `file` to write")
	flag.Parse()

	picks, scenarios, err := selectPicks(*repo, *base, *head, *title, *model, *command)
	var summary string
	if err == nil {
		summary, err = report(*repo, picks, scenarios)
	}
	if err == nil {
		var data []byte
		if data, err = json.MarshalIndent(picks, "", "  "); err == nil {
			err = os.WriteFile(*out, append(data, '\n'), 0o644)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "behaviour-select:", err)
		os.Exit(1)
	}
	fmt.Print(summary)
}

func selectPicks(repo, base, head, title, model, command string) (changeselect.Picks, []changeselect.Scenario, error) {
	var picks changeselect.Picks
	headSHA, err := git(repo, "rev-parse", "--verify", head+"^{commit}")
	if err != nil {
		return picks, nil, err
	}
	// From the merge base, so what main gained since is not part of the change.
	baseSHA, err := git(repo, "merge-base", base, head)
	if err != nil {
		return picks, nil, err
	}
	picks.Base, picks.Head, picks.ModelName = strings.TrimSpace(baseSHA), strings.TrimSpace(headSHA), model

	scenarios, catalogue, err := readScenarios(repo, picks.Head)
	if err != nil {
		return picks, nil, err
	}
	change, words, err := describeChange(repo, picks.Base, picks.Head, title)
	if err != nil {
		return picks, nil, err
	}
	picks.Words = changeselect.MatchWords(scenarios, words, wordPicks)

	if model == "" {
		return picks, scenarios, nil
	}
	prompt := change + "\n<scenarios>" + catalogue + "\n</scenarios>\n"
	answer, err := askModel(command, model, prompt)
	if err != nil {
		return picks, nil, err
	}
	picks.Model, err = parseAnswer(answer, scenarios)
	return picks, scenarios, err
}

// report says, as Markdown, which scenarios the change selects: the suite's
// rules decide first, and the picks answer for the files no rule matches.
func report(repo string, picks changeselect.Picks, scenarios []changeselect.Scenario) (string, error) {
	suite := os.DirFS(filepath.Join(repo, suiteDir))
	rulesText, err := fs.ReadFile(suite, changeselect.RulesFile)
	if err != nil {
		return "", err
	}
	rules, err := changeselect.ParseRules(bytes.NewReader(rulesText))
	if err != nil {
		return "", fmt.Errorf("%s: %w", changeselect.RulesFile, err)
	}
	// Both names of a renamed file count as changed.
	names, err := git(repo, "diff", "--name-only", "--no-renames", picks.Base, picks.Head)
	if err != nil {
		return "", err
	}
	changed := strings.FieldsFunc(names, func(r rune) bool { return r == '\n' })
	sel := rules.Select(suite, []string{"features"}, changed, changeselect.Run{Environment: reportEnvironment, Picks: picks.Paths()})

	const heading = "### Behaviour scenarios this change needs\n\n"
	const shadow = " This is only a report: every scenario still runs.\n"
	if sel.All {
		return fmt.Sprintf("%sAll %d: %s.%s", heading, len(scenarios), sel.Reason, shadow), nil
	}
	why := map[string]string{}
	for _, p := range rules.Basics {
		why[p] = "always runs"
	}
	for _, m := range picks.Model {
		why[m.Path] = "picked by the model"
	}
	for _, p := range picks.Words {
		why[p] = "wording is close to the change"
	}
	var rows strings.Builder
	n := 0
	for _, s := range scenarios {
		if !covers(sel.Paths, s.Path) {
			continue
		}
		n++
		reason := why[s.Path]
		if reason == "" || !sel.Picked {
			reason = "its feature file changed"
		}
		_, name, _ := strings.Cut(firstLine(s.Text), ":")
		fmt.Fprintf(&rows, "- `%s` %s (%s)\n", s.Path, html.EscapeString(strings.TrimSpace(name)), reason)
	}
	return fmt.Sprintf("%s%d of %d.%s\n%s", heading, n, len(scenarios), shadow, rows.String()), nil
}

// covers reports whether one of paths is scenario, its file or a directory
// above it.
func covers(paths []string, scenario string) bool {
	for _, p := range paths {
		if scenario == p || strings.HasPrefix(scenario, p+":") || strings.HasPrefix(scenario, p+"/") {
			return true
		}
	}
	return false
}

// scenarioID is how the prompt names scenario i, and how the model answers.
func scenarioID(i int) string { return fmt.Sprintf("S%03d", i+1) }

// readScenarios returns every scenario at ref, and the feature files' text
// with each scenario's id in front of its header.
func readScenarios(repo, ref string) ([]changeselect.Scenario, string, error) {
	files, err := git(repo, "ls-tree", "-r", "--name-only", ref, suiteDir+"features")
	if err != nil {
		return nil, "", err
	}
	var all []changeselect.Scenario
	var catalogue strings.Builder
	for _, file := range strings.Fields(files) {
		if !strings.HasSuffix(file, ".feature") {
			continue
		}
		text, err := git(repo, "show", ref+":"+file)
		if err != nil {
			return nil, "", err
		}
		found := changeselect.ParseScenarios(strings.TrimPrefix(file, suiteDir), text)
		fmt.Fprintf(&catalogue, "\n===== %s\n", file)
		before := text
		if len(found) > 0 {
			before = strings.TrimSuffix(text, joinTexts(found))
		}
		catalogue.WriteString(before)
		for i, s := range found {
			if i > 0 {
				catalogue.WriteString("\n")
			}
			fmt.Fprintf(&catalogue, "[%s] %s", scenarioID(len(all)+i), strings.TrimSpace(firstLine(s.Text))+strings.TrimPrefix(s.Text, firstLine(s.Text)))
		}
		all = append(all, found...)
	}
	if len(all) == 0 {
		return nil, "", fmt.Errorf("no scenarios at %s", ref)
	}
	return all, catalogue.String(), nil
}

func joinTexts(scenarios []changeselect.Scenario) string {
	texts := make([]string, len(scenarios))
	for i, s := range scenarios {
		texts[i] = s.Text
	}
	return strings.Join(texts, "\n")
}

func firstLine(text string) string {
	line, _, _ := strings.Cut(text, "\n")
	return line
}

// describeChange returns the change as the model sees it, and the text the
// word matching compares: the title, the file names and the diff's lines.
func describeChange(repo, base, head, title string) (prompt, words string, err error) {
	changed, err := git(repo, "diff", "--name-only", base, head)
	if err != nil {
		return "", "", err
	}
	var names, shown, all []string
	for _, name := range strings.Split(strings.TrimSpace(changed), "\n") {
		switch {
		case name == "" || ownFiles.MatchString(name):
		case nameOnly.MatchString(name):
			names, all = append(names, name), append(all, name)
		default:
			all = append(all, name)
			shown = append(shown, ":(literal)"+name)
		}
	}
	diff := ""
	if len(shown) > 0 {
		if diff, err = git(repo, append([]string{"diff", "-U4", base, head, "--"}, shown...)...); err != nil {
			return "", "", err
		}
	}
	cut := ""
	if len(diff) > maxDiffBytes {
		diff, cut = strings.ToValidUTF8(diff[:maxDiffBytes], ""), "\n[diff cut here]"
	}
	words = title + "\n" + strings.Join(all, "\n") + "\n" + diffMarkup.ReplaceAllString(diff, "")
	return fmt.Sprintf("<pull_request>\nTitle: %s\n\nAlso changed (tests and docs, names only):\n%s\n\nDiff:\n%s\n</pull_request>\n",
		title, strings.Join(names, "\n"), diff+cut), words, nil
}

func askModel(command, model, prompt string) (string, error) {
	// An empty directory, so the command finds no project files to load.
	dir, err := os.MkdirTemp("", "behaviour-select")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	ctx, cancel := context.WithTimeout(context.Background(), modelTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "MODEL="+model, "SYSTEM_PROMPT="+instructions)
	cmd.Stdin = strings.NewReader(prompt)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	answer, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("model command: %w: %s", err, strings.TrimSpace(stderr.String()+" "+string(answer)))
	}
	return string(answer), nil
}

// parseAnswer reads the model's JSON answer. An id that names no scenario is
// an error: the answer cannot be trusted to mean what it says.
func parseAnswer(answer string, scenarios []changeselect.Scenario) ([]changeselect.ModelPick, error) {
	var parsed struct {
		Scenarios *[]struct {
			ID  string `json:"id"`
			Why string `json:"why"`
		} `json:"scenarios"`
	}
	if err := json.Unmarshal([]byte(jsonObject.FindString(answer)), &parsed); err != nil {
		return nil, fmt.Errorf("model answer is not the JSON asked for: %w", err)
	}
	if parsed.Scenarios == nil {
		return nil, fmt.Errorf("model answer has no scenarios list")
	}
	paths := map[string]string{}
	for i, s := range scenarios {
		paths[scenarioID(i)] = s.Path
	}
	picks := []changeselect.ModelPick{}
	for _, s := range *parsed.Scenarios {
		path, ok := paths[s.ID]
		if !ok {
			return nil, fmt.Errorf("model picked %q, which is no scenario", s.ID)
		}
		picks = append(picks, changeselect.ModelPick{Path: path, Why: s.Why})
	}
	return picks, nil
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
