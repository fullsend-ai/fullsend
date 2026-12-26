package changeselect

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// PicksEnvVar names a picks file for the change under test.
const PicksEnvVar = "BEHAVIOUR_PICKS"

// Picks are the scenarios chosen for one change by comparing it with the
// scenario texts. They are worked out once per commit and saved
// (hack/behaviour-select), so every environment selects from the same list.
type Picks struct {
	// Base and Head are the commits the change was read from.
	Base string `json:"base"`
	Head string `json:"head"`

	// Words are the scenarios that share the most telling words with the
	// change, best first.
	Words []string `json:"words"`

	// Model are the scenarios a model added.
	Model []ModelPick `json:"model"`

	// ModelName is the model that was asked.
	ModelName string `json:"model_name"`
}

// ModelPick is one scenario a model chose.
type ModelPick struct {
	Path string `json:"path"`
	Why  string `json:"why,omitempty"`
}

// Paths returns every picked feature path once.
func (p Picks) Paths() []string {
	var out []string
	seen := map[string]bool{}
	add := func(featurePath string) {
		if !seen[featurePath] {
			seen[featurePath] = true
			out = append(out, featurePath)
		}
	}
	for _, w := range p.Words {
		add(w)
	}
	for _, m := range p.Model {
		add(m.Path)
	}
	return out
}

// ReadPicks reads a picks file. One without a picked path is an error: it
// must not pass for "this change needs nothing".
func ReadPicks(file string) (Picks, error) {
	var p Picks
	data, err := os.ReadFile(file)
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(data, &p); err != nil {
		return p, fmt.Errorf("%s: %w", file, err)
	}
	if len(p.Paths()) == 0 {
		return p, fmt.Errorf("%s names no scenario", file)
	}
	return p, nil
}

// Scenario is one scenario of a feature file.
type Scenario struct {
	// Path is the scenario's feature path, "features/a.feature:12".
	Path string

	// Text is the scenario from its header to the next one.
	Text string
}

var scenarioHeader = regexp.MustCompile(`^\s*Scenario( Outline)?:`)

// ParseScenarios splits a feature file's text into its scenarios.
func ParseScenarios(featurePath, text string) []Scenario {
	lines := strings.Split(text, "\n")
	var starts []int
	for i, line := range lines {
		if scenarioHeader.MatchString(line) {
			starts = append(starts, i)
		}
	}
	var out []Scenario
	for k, start := range starts {
		end := len(lines)
		if k+1 < len(starts) {
			end = starts[k+1]
		}
		out = append(out, Scenario{
			Path: featurePath + ":" + strconv.Itoa(start+1),
			Text: strings.Join(lines[start:end], "\n"),
		})
	}
	return out
}

// checkScenario reports an error unless featurePath is a scenario's
// "file:line". A line that moved since the picks were made must not
// quietly select nothing.
func checkScenario(fsys fs.FS, featurePath string) error {
	file, line := cutLine(featurePath)
	data, err := fs.ReadFile(fsys, file)
	if err != nil {
		return err
	}
	n, _ := strconv.Atoi(line)
	lines := strings.Split(string(data), "\n")
	if n < 1 || n > len(lines) || !scenarioHeader.MatchString(lines[n-1]) {
		return fmt.Errorf("%s is not a scenario", featurePath)
	}
	return nil
}

var (
	camelCase = regexp.MustCompile(`([a-z])([A-Z])`)
	word      = regexp.MustCompile(`[a-z]{3,}`)
)

func countWords(text string) map[string]int {
	counts := map[string]int{}
	for _, w := range word.FindAllString(strings.ToLower(camelCase.ReplaceAllString(text, "$1 $2")), -1) {
		counts[w]++
	}
	return counts
}

// MatchWords returns the paths of up to n scenarios whose text is closest
// to the change's, best first. A word counts for more the fewer scenarios
// use it, so "fork" says more than "repository" (TF-IDF).
func MatchWords(scenarios []Scenario, change string, n int) []string {
	docs := make([]map[string]int, len(scenarios))
	usedBy := map[string]int{}
	for i, s := range scenarios {
		docs[i] = countWords(s.Text)
		for w := range docs[i] {
			usedBy[w]++
		}
	}
	changed := countWords(change)
	weight := func(count int) float64 { return 1 + math.Log(float64(count)) }

	type scored struct {
		path  string
		score float64
	}
	var ranked []scored
	for i, doc := range docs {
		words := make([]string, 0, len(doc))
		for w := range doc {
			words = append(words, w)
		}
		sort.Strings(words) // a fixed order of additions gives a fixed score
		var dot, length float64
		for _, w := range words {
			rarity := math.Log(float64(len(scenarios)) / float64(usedBy[w]))
			inDoc := weight(doc[w]) * rarity
			length += inDoc * inDoc
			if c := changed[w]; c > 0 {
				dot += inDoc * weight(c) * rarity
			}
		}
		if dot > 0 {
			ranked = append(ranked, scored{scenarios[i].Path, dot / math.Sqrt(length)})
		}
	}
	sort.SliceStable(ranked, func(a, b int) bool { return ranked[a].score > ranked[b].score })
	var out []string
	for _, r := range ranked[:min(n, len(ranked))] {
		out = append(out, r.path)
	}
	return out
}
