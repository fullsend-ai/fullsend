//go:build behaviour || playback

package behaviourtest

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/changeselect"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/drivers/env"
)

// changeSelectionFile is the shadow selection's file name under
// BEHAVIOUR_ARTIFACT_DIR.
const changeSelectionFile = "change-selection.json"

// changeSelectionRecord is the shadow selection as saved with the run's
// artifacts, so it can be compared with the scenarios that failed.
type changeSelectionRecord struct {
	Mode         string   `json:"mode"`
	Environment  string   `json:"environment"`
	ChangedFiles int      `json:"changed_files"`
	All          bool     `json:"all"`
	Reason       string   `json:"reason,omitempty"`
	Paths        []string `json:"paths"`

	// Picked is true when no rule could narrow the change and the picks
	// made for it stand in for every scenario.
	Picked bool `json:"picked"`
}

// shadowChangeSelection reports which of the run's feature paths the
// change under test can affect, when CI names the changed files in
// changeselect.EnvVar. It is shadow mode: it logs the selection and
// saves it under BEHAVIOUR_ARTIFACT_DIR, and the run still executes
// every path. Nothing here fails the run; a change list or rules file
// that cannot be used is logged and skipped.
func shadowChangeSelection(t *testing.T, featurePaths []string) {
	t.Helper()
	listPath := strings.TrimSpace(os.Getenv(changeselect.EnvVar))
	if listPath == "" {
		return
	}
	changed, err := changeselect.ReadChanged(listPath)
	if errors.Is(err, fs.ErrNotExist) {
		return // CI lists the change only for some events
	}
	if err != nil {
		t.Logf("[change-select] skipped: %v", err)
		return
	}
	rulesFile, err := os.Open(changeselect.RulesFile)
	if err != nil {
		t.Logf("[change-select] skipped: %v", err)
		return
	}
	defer rulesFile.Close()
	rules, err := changeselect.ParseRules(rulesFile)
	if err != nil {
		t.Logf("[change-select] skipped: %s: %v", changeselect.RulesFile, err)
		return
	}

	run := changeselect.Run{Environment: env.LoadRunnerConfig().Environment}
	if picksPath := strings.TrimSpace(os.Getenv(changeselect.PicksEnvVar)); picksPath != "" {
		if picks, err := changeselect.ReadPicks(picksPath); err == nil {
			run.Picks = picks.Paths()
		} else {
			t.Logf("[change-select] no picks: %v", err)
		}
	}
	sel := rules.Select(os.DirFS("."), featurePaths, changed, run)
	record := changeSelectionRecord{
		Mode: "shadow", Environment: run.Environment, ChangedFiles: len(changed),
		All: sel.All, Reason: sel.Reason, Paths: sel.Paths, Picked: sel.Picked,
	}
	summary := "no scenario of this run"
	switch {
	case sel.All:
		summary = fmt.Sprintf("every scenario (%s)", sel.Reason)
	case len(sel.Paths) > 0:
		summary = "only " + strings.Join(sel.Paths, " ")
	}
	t.Logf("[change-select] shadow: %d changed file(s) select %s; every scenario still runs", len(changed), summary)

	dir := strings.TrimSpace(os.Getenv(artifactDirEnv))
	if dir == "" {
		return
	}
	data, err := json.MarshalIndent(record, "", "  ")
	if err == nil {
		err = writeReportFile(filepath.Join(dir, changeSelectionFile), string(data)+"\n")
	}
	if err != nil {
		t.Logf("[change-select] saving the selection: %v", err)
	}
}
