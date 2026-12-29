package main

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const outline = `Feature: outline

  Background:
    Given a repo

  Scenario: a plain one
    Given a step

  Rule: some
    Scenario Outline: number <n>
      Given step <n>

      Examples:
        | n |
        | 1 |
        | 2 |
`

func TestPlan(t *testing.T) {
	r, rec := newRepo(t)
	base := r.commit(map[string]string{suiteDir + "features/outline.feature": outline, "hack/behaviour-select/main.go": "package main\n"})
	head := r.commit(map[string]string{suiteDir + "features/outline.feature": strings.Replace(outline, "a step", "one step", 1)})
	file := filepath.Join(t.TempDir(), "recording.json")
	if err := writeJSON(file, rec); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITHUB_RUN_ID", "7")
	t.Setenv("GITHUB_EVENT_NAME", "merge_group")
	out := filepath.Join(t.TempDir(), "plan.json")
	write := func(attempt string) plan {
		t.Helper()
		t.Setenv("GITHUB_RUN_ATTEMPT", attempt)
		if err := run(r.dir, base, head, file, "", out, true); err != nil {
			t.Fatal(err)
		}
		p, err := loadPlan(out)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}

	p := write("1")
	const f = "features/outline.feature"
	if p.Mode != "partial" || !slices.Equal(p.Proposed, []string{f + ":10", f + ":6"}) {
		t.Errorf("mode %s, proposed %v", p.Mode, p.Proposed)
	}
	if p.Relevant {
		t.Error("e2e.yml's filter skips a feature file in this repository")
	}
	rows := maps.Clone(p.Rows)
	maps.DeleteFunc(rows, func(row, _ string) bool { return !strings.HasPrefix(row, f) })
	if want := map[string]string{f + ":6": f + ":6", f + ":15": f + ":10", f + ":16": f + ":10"}; !maps.Equal(rows, want) || len(p.Rows) != 9 {
		t.Errorf("rows %v of %d", rows, len(p.Rows))
	}
	if p.Run["run_id"] != "7" || p.Made == 0 || p.Recording == "" || p.Selector == "" || p.Rules == "" || p.Features == "" {
		t.Errorf("incomplete: %+v", p)
	}
	if again := write("2"); again.Digest != p.Digest || again.Run["run_attempt"] != "2" {
		t.Error("a rerun must propose the same")
	}

	p.Proposed = p.Proposed[:1]
	if err := writeJSON(out, p); err != nil {
		t.Fatal(err)
	}
	if _, err := loadPlan(out); err == nil {
		t.Error("a changed plan must not match its digest")
	}
}

// The selection finds scenarios by their header line and godog by Gherkin. A
// plan that misses one would call a scenario that ran unknown.
func TestPlanRefusesAScenarioTheSelectionDoesNotSee(t *testing.T) {
	r, _ := newRepo(t)
	head := r.commit(map[string]string{suiteDir + "features/f.feature": "Feature: f\n  Scenario: f\n    Given a\n  Example: g\n    Given a\n"})
	if _, err := readRows(r.dir, head); err == nil || !strings.Contains(err.Error(), "f.feature:4") {
		t.Errorf("got %v", err)
	}
	head = r.commit(map[string]string{suiteDir + "features/f.feature": "Feature: f\n  Scenario: f\n    Given a\n      \"\"\"\n      Scenario: text\n      \"\"\"\n"})
	if _, err := readRows(r.dir, head); err == nil || !strings.Contains(err.Error(), "f.feature:5") {
		t.Errorf("got %v", err)
	}
}

func TestPlanOfThisRepository(t *testing.T) {
	head, err := git("../..", "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	head = strings.TrimSpace(head)
	rows, err := readRows("../..", head)
	if err != nil {
		t.Fatal(err)
	}
	scenarios, err := readScenarios("../..", head)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) < len(scenarios) {
		t.Errorf("%d rows for %d scenarios", len(rows), len(scenarios))
	}
}
