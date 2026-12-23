// Command behaviour-select picks the behaviour scenarios a change needs, by
// comparing the change with the text of every scenario: the closest ones by
// shared words, plus those a model adds. It saves them as a picks file, which
// the suite reads through BEHAVIOUR_PICKS (pkg/behaviourtest/changeselect).
//
//	go run ./hack/behaviour-select -base origin/main -head HEAD -title "fix: ..." -o picks.json
//
// The model can only add scenarios. If it fails or gives no usable answer the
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
	"os"
	"os/exec"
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
	defaultModel = "claude-haiku-5-5"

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

	jsonObject = regexp.MustCompile(`(?s)\{.*\}`)
)

func main() {
	repo := flag.String("repo", ".", "repository `directory`")
	base := flag.String("base", "origin/main", "commit the change starts from")
	head := flag.String("head", "HEAD", "commit with the change")
	title := flag.String("title", "", "title of the pull request")
	model := flag.String("model", defaultModel, "model name, passed to the command as $MODEL")
	command := flag.String("model-command", defaultCommand, "shell command that reads the prompt on stdin and prints the answer; $SYSTEM_PROMPT holds the instructions")
	out := flag.String("o", "behaviour-picks.json", "picks `file` to write")
	flag.Parse()

	picks, err := selectPicks(*repo, *base, *head, *title, *model, *command)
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
	fmt.Printf("%d scenarios picked: %d by words, %d by the model\n", len(picks.Paths()), len(picks.Words), len(picks.Model))
}

func selectPicks(repo, base, head, title, model, command string) (changeselect.Picks, error) {
	var picks changeselect.Picks
	headSHA, err := git(repo, "rev-parse", "--verify", head+"^{commit}")
	if err != nil {
		return picks, err
	}
	// From the merge base, so what main gained since is not part of the change.
	baseSHA, err := git(repo, "merge-base", base, head)
	if err != nil {
		return picks, err
	}
	picks.Base, picks.Head, picks.ModelName = strings.TrimSpace(baseSHA), strings.TrimSpace(headSHA), model

	scenarios, catalogue, err := readScenarios(repo, picks.Head)
	if err != nil {
		return picks, err
	}
	change, err := describeChange(repo, picks.Base, picks.Head, title)
	if err != nil {
		return picks, err
	}
	picks.Words = changeselect.MatchWords(scenarios, change, wordPicks)

	prompt := change + "\n<scenarios>" + catalogue + "\n</scenarios>\n"
	answer, err := askModel(command, model, prompt)
	if err != nil {
		return picks, err
	}
	picks.Model, err = parseAnswer(answer, scenarios)
	return picks, err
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

// describeChange is the change as the word matching and the model see it.
func describeChange(repo, base, head, title string) (string, error) {
	changed, err := git(repo, "diff", "--name-only", base, head)
	if err != nil {
		return "", err
	}
	var names, shown []string
	for _, name := range strings.Split(strings.TrimSpace(changed), "\n") {
		switch {
		case name == "" || ownFiles.MatchString(name):
		case nameOnly.MatchString(name):
			names = append(names, name)
		default:
			shown = append(shown, ":(literal)"+name)
		}
	}
	diff := ""
	if len(shown) > 0 {
		if diff, err = git(repo, append([]string{"diff", "-U4", base, head, "--"}, shown...)...); err != nil {
			return "", err
		}
	}
	if len(diff) > maxDiffBytes {
		diff = strings.ToValidUTF8(diff[:maxDiffBytes], "") + "\n[diff cut here]"
	}
	return fmt.Sprintf("<pull_request>\nTitle: %s\n\nAlso changed (tests and docs, names only):\n%s\n\nDiff:\n%s\n</pull_request>\n",
		title, strings.Join(names, "\n"), diff), nil
}

func askModel(command, model, prompt string) (string, error) {
	// An empty directory, so the command finds no project files to load.
	dir, err := os.MkdirTemp("", "behaviour-select")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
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
