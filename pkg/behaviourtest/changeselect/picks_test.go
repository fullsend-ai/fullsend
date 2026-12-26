package changeselect

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
)

const forkFeature = `Feature: forks
  Background:
    Given the repository

  Scenario: Fork is reviewed
    When the outsider opens a fork

  Scenario Outline: Label <x> starts triage
    When the label is added
`

func TestParseScenarios(t *testing.T) {
	got := ParseScenarios("features/fork.feature", forkFeature)
	want := []Scenario{
		{Path: "features/fork.feature:5", Text: "  Scenario: Fork is reviewed\n    When the outsider opens a fork\n"},
		{Path: "features/fork.feature:8", Text: "  Scenario Outline: Label <x> starts triage\n    When the label is added\n"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ParseScenarios = %q, want %q", got, want)
	}
}

func TestMatchWords(t *testing.T) {
	scenarios := []Scenario{
		{Path: "a", Text: "the agent labels an issue"},
		{Path: "b", Text: "the agent reviews a fork"},
		{Path: "c", Text: "the agent reviews a branch"},
	}
	// "reviews" is in two scenarios and "fork" in one; "agent" is in all of
	// them and says nothing.
	if got, want := MatchWords(scenarios, "func reviewsFork(agent)", 5), []string{"b", "c"}; !reflect.DeepEqual(got, want) {
		t.Errorf("MatchWords = %v, want %v", got, want)
	}
	if got, want := MatchWords(scenarios, "reviewsFork", 1), []string{"b"}; !reflect.DeepEqual(got, want) {
		t.Errorf("MatchWords top 1 = %v, want %v", got, want)
	}
	if got := MatchWords(scenarios, "agent", 5); len(got) != 0 {
		t.Errorf("MatchWords on a word every scenario has = %v, want none", got)
	}
}

func TestReadPicks(t *testing.T) {
	file := filepath.Join(t.TempDir(), "picks.json")
	write := func(text string) {
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"words": ["a:1", "b:2"], "model": [{"path": "b:2"}, {"path": "c:3"}]}`)
	picks, err := ReadPicks(file)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := picks.Paths(), []string{"a:1", "b:2", "c:3"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Paths = %v, want %v", got, want)
	}
	for _, bad := range []string{`{"words": [], "model": []}`, `{"words": `} {
		write(bad)
		if _, err := ReadPicks(file); err == nil {
			t.Errorf("ReadPicks(%s): no error", bad)
		}
	}
	if _, err := ReadPicks(file + ".missing"); err == nil {
		t.Error("ReadPicks of a missing file: no error")
	}
}

func TestSelectWithPicks(t *testing.T) {
	const fork, label, basic = "features/fork.feature:5", "features/fork.feature:8", "features/basic.feature:2"
	fsys := fstest.MapFS{
		"features/fork.feature":  {Data: []byte(forkFeature)},
		"features/basic.feature": {Data: []byte("Feature: b\n  Scenario: b\n")},
	}
	rules, err := ParseRules(strings.NewReader("^docs/ none\n^suite/ all\n^e2e/(features/.+)$ $1\nbasic " + basic + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name       string
		changed    []string
		picks      []string
		wantPicked bool
		wantAll    string // part of the reason, when everything is selected
		wantPaths  []string
	}{
		{name: "picks and basics answer for an unknown file", changed: []string{"x.go"}, picks: []string{label}, wantPicked: true, wantPaths: []string{label, basic}},
		{name: "a rule's scenarios are added to the picks", changed: []string{"e2e/features/basic.feature", "x.go"}, picks: []string{fork}, wantPicked: true, wantPaths: []string{"features/basic.feature", fork}},
		{name: "no picks", changed: []string{"x.go"}, wantAll: "no rule matches x.go"},
		{name: "an all rule wins over picks, whatever the order", changed: []string{"x.go", "suite/a"}, picks: []string{label}, wantAll: "line 2"},
		{name: "known files alone need no picks", changed: []string{"docs/a.md"}, picks: []string{label}},
		{name: "a pick that is no scenario", changed: []string{"x.go"}, picks: []string{"features/fork.feature:6"}, wantAll: "is not a scenario"},
		{name: "a pick in a missing file", changed: []string{"x.go"}, picks: []string{"features/gone.feature:1"}, wantAll: "cannot be used"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := rules.Select(fsys, []string{"features"}, tt.changed, Run{Picks: tt.picks})
			if got.All != (tt.wantAll != "") || !strings.Contains(got.Reason, tt.wantAll) || got.Picked != tt.wantPicked {
				t.Fatalf("Select = all %v (%s), picked %v", got.All, got.Reason, got.Picked)
			}
			if !reflect.DeepEqual(got.Paths, tt.wantPaths) {
				t.Errorf("Paths = %v, want %v", got.Paths, tt.wantPaths)
			}
		})
	}
}

func TestParseRulesRejectsBadBasics(t *testing.T) {
	for _, line := range []string{"basic", "basic @dev features/a.feature:1"} {
		if _, err := ParseRules(strings.NewReader(line)); err == nil {
			t.Errorf("ParseRules(%q): no error", line)
		}
	}
}
