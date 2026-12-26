package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/changeselect"
)

const (
	kill = "features/dispatch/kill.feature:4"
	jira = "features/dispatch/kill.feature:7"
)

// testRepo is a repository whose second commit changes the kill switch.
func testRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(name, "test@example.com")
	}
	write := func(name, text string) {
		t.Helper()
		file := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) {
		t.Helper()
		if _, err := git(dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	write(suiteDir+"features/dispatch/kill.feature", "Feature: dispatch\n\n  @tag\n  Scenario: Kill switch blocks a fork\n    Given a fork\n\n  Scenario: Jira poll\n    Given a ticket\n")
	write("internal/kill.go", "package internal\n")
	write(suiteDir+"selection.txt", "^docs/ none\n^go[.]mod$ all\n^e2e/behaviour/(features/.+)$ $1\nbasic "+jira+"\n")
	run("init", "-q")
	run("add", ".")
	run("commit", "-q", "--no-gpg-sign", "-m", "one")
	write("internal/kill.go", "package internal\n\n// killSwitch stops a fork.\n")
	write("internal/kill_test.go", "package internal // ticket\n")
	run("add", ".")
	run("commit", "-q", "--no-gpg-sign", "-m", "two")
	return dir
}

func TestSelectPicks(t *testing.T) {
	repo := testRepo(t)
	seen := filepath.Join(t.TempDir(), "prompt")
	answer := `Sure: {"scenarios": [{"id": "S002", "why": "polls"}]}`

	picks, _, err := selectPicks(repo, "HEAD^", "HEAD", "fix: kill switch", "m", "cat > '"+seen+"'; echo '"+answer+"'")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{kill}; !reflect.DeepEqual(picks.Words, want) {
		t.Errorf("Words = %v, want %v", picks.Words, want)
	}
	if want := []changeselect.ModelPick{{Path: jira, Why: "polls"}}; !reflect.DeepEqual(picks.Model, want) {
		t.Errorf("Model = %v, want %v", picks.Model, want)
	}
	prompt, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Title: fix: kill switch\n",
		"names only):\ninternal/kill_test.go\n",
		"+// killSwitch stops a fork.",
		"  @tag\n[S001] Scenario: Kill switch blocks a fork\n    Given a fork\n\n[S002] Scenario: Jira poll\n",
	} {
		if !strings.Contains(string(prompt), want) {
			t.Errorf("prompt lacks %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(string(prompt), "// ticket") {
		t.Error("prompt shows a unit test's content")
	}
}

func TestSelectPicksFailsWithoutAUsableAnswer(t *testing.T) {
	repo := testRepo(t)
	for name, command := range map[string]string{
		"command fails":    `echo '{"scenarios": []}'; exit 1`,
		"no JSON":          `echo sorry`,
		"no list":          `echo '{"behaviour": "x"}'`,
		"unknown scenario": `echo '{"scenarios": [{"id": "S003"}]}'`,
	} {
		if _, _, err := selectPicks(repo, "HEAD^", "HEAD", "", "m", command); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if picks, _, err := selectPicks(repo, "HEAD^", "HEAD", "", "m", `echo '{"scenarios": []}'`); err != nil || len(picks.Words) == 0 {
		t.Errorf("empty list: picks %v, error %v; want the word matches", picks, err)
	}
}

func TestReportWithoutAModel(t *testing.T) {
	repo := testRepo(t)
	commit := func(name, text string) {
		t.Helper()
		file := filepath.Join(repo, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"add", "."}, {"commit", "-q", "--no-gpg-sign", "-m", name}} {
			if _, err := git(repo, args...); err != nil {
				t.Fatal(err)
			}
		}
	}
	check := func(what string, want ...string) {
		t.Helper()
		// A command that fails: without a model name it must not run.
		picks, scenarios, err := selectPicks(repo, "HEAD^", "HEAD", "", "", "exit 1")
		if err != nil {
			t.Fatal(err)
		}
		got, err := report(repo, picks, scenarios)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range append(want, "every scenario still runs") {
			if !strings.Contains(got, w) {
				t.Errorf("%s: report lacks %q:\n%s", what, w, got)
			}
		}
	}
	check("product code", "2 of 2.",
		"- `"+kill+"` Kill switch blocks a fork (wording is close to the change)\n",
		"- `"+jira+"` Jira poll (always runs)\n")
	commit("docs/fork.md", "fork\n")
	check("docs", "0 of 2.")
	commit("go.mod", "module fork\n")
	check("go.mod", "All 2: go.mod matches the rule on line 2.")
	commit("internal/other.go", "package zzz\n")
	check("no shared word", "All 2: no rule matches internal/other.go.")
	commit(suiteDir+"features/new.feature", "Feature: new\n\n  Scenario: Fork <n>\n    Given a fork\n")
	check("feature file", "1 of 3.", "- `features/new.feature:3` Fork &lt;n&gt; (its feature file changed)\n")
}

// The words the prompt and git put around a change must not match a scenario.
func TestDescribeChangeWordsHoldOnlyTheChange(t *testing.T) {
	repo := testRepo(t)
	_, words, err := describeChange(repo, "HEAD^", "HEAD", "fix: kill switch")
	if err != nil {
		t.Fatal(err)
	}
	want := "fix: kill switch\ninternal/kill.go\ninternal/kill_test.go\n" +
		"\n\n\n\n\n package internal\n+\n+// killSwitch stops a fork.\n"
	if words != want {
		t.Errorf("words = %q, want %q", words, want)
	}
}
