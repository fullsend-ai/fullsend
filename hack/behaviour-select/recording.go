package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const modulePrefix = "github.com/fullsend-ai/fullsend/"

// recording says which scenario ran which lines of the fullsend binary and
// of the suite, at one commit. behaviour-recording.yml makes one from Go's coverage data.
type recording struct {
	Commit    string   `json:"commit"`
	Scenarios []string `json:"scenarios"` // "features/a.feature:12", as at Commit
	Planned   int      `json:"planned"`   // how many there should be: one per recording job

	// Files holds every block of every compiled file, run or not:
	// {first line, last line, index into Scenarios...}.
	Files map[string][][]int `json:"files"`
}

var profileLine = regexp.MustCompile(`^(.+):(\d+)\.\d+,(\d+)\.\d+ \d+ (\d+)$`)

// readRecordings joins the directories below dir, one per scenario, each with
// the scenario's feature path in "scenario" and its cover profile in
// "profile.txt".
func readRecordings(dir, commit string) (recording, error) {
	rec := recording{Commit: commit, Files: map[string][][]int{}}
	found, err := filepath.Glob(filepath.Join(dir, "*", "scenario"))
	if err != nil {
		return rec, err
	}
	type block struct {
		file        string
		first, last int
	}
	ran := map[block][]int{}
	for _, file := range found {
		name, err := os.ReadFile(file)
		if err != nil {
			return rec, err
		}
		profile, err := os.ReadFile(filepath.Join(filepath.Dir(file), "profile.txt"))
		if err != nil {
			return rec, err
		}
		index, any := len(rec.Scenarios), false
		for _, line := range strings.Split(strings.TrimSpace(string(profile)), "\n") {
			m := profileLine.FindStringSubmatch(line)
			if m == nil {
				return rec, fmt.Errorf("%s: unexpected profile line %q", file, line)
			}
			first, _ := strconv.Atoi(m[2])
			last, _ := strconv.Atoi(m[3])
			b := block{strings.TrimPrefix(m[1], modulePrefix), first, last}
			by := ran[b]
			// Two binaries, or two blocks on the same lines, can name it twice.
			if m[4] != "0" && (len(by) == 0 || by[len(by)-1] != index) {
				by, any = append(by, index), true
			}
			ran[b] = by
		}
		if !any {
			return rec, fmt.Errorf("%s: the scenario ran no code", file)
		}
		rec.Scenarios = append(rec.Scenarios, strings.TrimSpace(string(name)))
	}
	if len(rec.Scenarios) == 0 {
		return rec, fmt.Errorf("no recorded scenario in %s", dir)
	}
	for b, by := range ran {
		rec.Files[b.file] = append(rec.Files[b.file], append([]int{b.first, b.last}, by...))
	}
	for _, blocks := range rec.Files {
		slices.SortFunc(blocks, slices.Compare[[]int])
	}
	return rec, nil
}

func loadRecording(file string) (recording, error) {
	var rec recording
	data, err := os.ReadFile(file)
	if err != nil {
		return rec, err
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		return rec, fmt.Errorf("%s: %w", file, err)
	}
	if rec.Commit == "" || len(rec.Scenarios) == 0 || len(rec.Files) == 0 {
		return rec, fmt.Errorf("%s is not a recording", file)
	}
	for name, blocks := range rec.Files {
		for _, b := range blocks {
			if len(b) < 2 || slices.ContainsFunc(b[2:], func(i int) bool { return i < 0 || i >= len(rec.Scenarios) }) {
				return rec, fmt.Errorf("%s: bad block in %s", file, name)
			}
		}
	}
	return rec, nil
}
