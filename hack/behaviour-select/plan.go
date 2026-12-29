package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	gherkin "github.com/cucumber/gherkin/go/v42"
	messages "github.com/cucumber/messages/go/v34"
)

// planVersion goes up when a reader of the old plans would misread a new one.
const planVersion = 1

// plan is what the selector proposes for one run of the live suite, written
// down before that run has results.
type plan struct {
	Version int    `json:"version"`
	Base    string `json:"base"`
	Head    string `json:"head"`

	// What the answer came from: Git's object IDs at Head, and the recording.
	Selector  string `json:"selector"`
	Rules     string `json:"rules"`
	Features  string `json:"features"`
	Recorded  string `json:"recorded"`
	Recording string `json:"recording"` // SHA-256 of the file; empty without one

	Relevant bool      `json:"relevant"` // e2e.yml runs the live suite for this change
	Mode     string    `json:"mode"`     // full, partial or empty
	Blockers []blocker `json:"blockers"`

	// Rows has every row the suite can load, as "features/a.feature:12", with
	// its scenario. They differ in an outline, where each example is a row.
	Rows     map[string]string `json:"rows"`
	Proposed []string          `json:"proposed"` // the scenarios

	Digest string `json:"digest"` // SHA-256 of all of the above

	// The run it was made for. Not in Digest: a rerun proposes the same.
	Run  map[string]string `json:"run"`
	Made int64             `json:"made"` // Unix milliseconds
}

func makePlan(repo string, sel selection, recordingFile string) (plan, error) {
	p := plan{
		Version: planVersion, Base: sel.Base, Head: sel.Head, Recorded: sel.Recorded,
		Relevant: sel.relevant || os.Getenv("GITHUB_EVENT_NAME") == "push", // on.push.paths let it run
		Mode:     "partial", Blockers: sel.Blockers, Proposed: []string{},
		Run: map[string]string{}, Made: time.Now().UnixMilli(),
	}
	for dir, id := range map[string]*string{"hack/behaviour-select": &p.Selector, suiteDir + "selection.txt": &p.Rules, suiteDir + "features": &p.Features} {
		out, err := git(repo, "rev-parse", "--verify", sel.Head+":"+dir)
		if err != nil {
			return p, err
		}
		*id = strings.TrimSpace(out)
	}
	if recordingFile != "" {
		data, err := os.ReadFile(recordingFile)
		if err != nil {
			return p, err
		}
		p.Recording = sum(data)
	}
	switch len(sel.Scenarios) {
	case sel.Total:
		p.Mode = "full"
	case 0:
		p.Mode = "empty"
	}
	for _, s := range sel.Scenarios {
		p.Proposed = append(p.Proposed, s.Path)
	}
	slices.Sort(p.Proposed)

	var err error
	if p.Rows, err = readRows(repo, sel.Head); err != nil {
		return p, err
	}
	if p.Digest, err = p.digest(); err != nil {
		return p, err
	}
	for _, name := range []string{"GITHUB_REPOSITORY", "GITHUB_WORKFLOW", "GITHUB_EVENT_NAME", "GITHUB_RUN_ID", "GITHUB_RUN_ATTEMPT"} {
		if v := os.Getenv(name); v != "" {
			p.Run[strings.ToLower(strings.TrimPrefix(name, "GITHUB_"))] = v
		}
	}
	return p, nil
}

func (p plan) digest() (string, error) {
	p.Digest, p.Run, p.Made = "", nil, 0
	data, err := json.Marshal(p) // maps are written in key order
	return sum(data), err
}

func sum(data []byte) string {
	s := sha256.Sum256(data)
	return hex.EncodeToString(s[:])
}

func loadPlan(file string) (plan, error) {
	var p plan
	data, err := os.ReadFile(file)
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(data, &p); err != nil {
		return p, fmt.Errorf("%s: %w", file, err)
	}
	if p.Version != planVersion {
		return p, fmt.Errorf("%s has version %d, want %d", file, p.Version, planVersion)
	}
	if want, err := p.digest(); err != nil || p.Digest != want {
		return p, fmt.Errorf("%s does not match its digest", file)
	}
	return p, nil
}

// readRows compiles the feature files at ref the way godog does and returns
// each row with its scenario. It fails when it does not find exactly the
// scenarios readScenarios finds, since a plan names those.
func readRows(repo, ref string) (map[string]string, error) {
	scenarios, err := readScenarios(repo, ref)
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	files := map[string]bool{}
	for _, s := range scenarios {
		known[s.Path] = true
		files[featureFile(s.Path)] = true
	}
	rows := map[string]string{}
	for file := range files {
		text, err := git(repo, "show", ref+":"+suiteDir+file)
		if err != nil {
			return nil, err
		}
		newID := (&messages.Incrementing{}).NewId
		doc, err := gherkin.ParseGherkinDocument(strings.NewReader(text), newID)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		at := func(l *messages.Location) string { return file + ":" + strconv.FormatInt(l.Line, 10) }
		header := map[string]string{}
		add := func(s *messages.Scenario) {
			if s != nil {
				header[s.Id] = at(s.Location)
			}
		}
		for _, child := range doc.Feature.Children {
			add(child.Scenario)
			if child.Rule != nil {
				for _, c := range child.Rule.Children {
					add(c.Scenario)
				}
			}
		}
		for _, path := range header {
			if !known[path] {
				return nil, fmt.Errorf("%s is a scenario the selection does not see", path)
			}
			delete(known, path)
		}
		for _, row := range gherkin.Pickles(*doc, file, newID) {
			rows[at(row.Location)] = header[row.AstNodeIds[0]]
		}
	}
	for path := range known {
		return nil, fmt.Errorf("%s is no scenario to godog", path)
	}
	return rows, nil
}
