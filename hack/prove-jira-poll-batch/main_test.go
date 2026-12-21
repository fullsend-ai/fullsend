package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/normevent"
)

// sizeLimit is the driver's limit on the matrix output of one cycle on the
// GitHub target: three quarters of GitHub's 1 MB limit on a job's outputs.
const sizeLimit = 768 * 1024

// matrix returns the poll job's matrix output for the dispatch file at path,
// as the managed workflow builds it with jq -c '{include: .}', and its records.
func matrix(t *testing.T, path string) (string, []json.RawMessage) {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var records []json.RawMessage
	require.NoError(t, json.Unmarshal(data, &records))
	out, err := json.Marshal(map[string][]json.RawMessage{"include": records})
	require.NoError(t, err)
	return string(out), records
}

// counted is the size GitHub counts for a job output: two bytes for each
// byte of its UTF-8 text.
func counted(s string) int {
	return 2 * len(s)
}

// Every case reaches a real poller's batch boundary using valid Jira labels.
func TestRun_FillsABatchToTheLimits(t *testing.T) {
	for _, name := range []string{"records", "size", "wide"} {
		t.Run(name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "dispatches.json")
			var stdout, stderr strings.Builder
			require.Zero(t, run([]string{"-case", name, "-out", out}, &stdout, &stderr), stderr.String())

			m, records := matrix(t, out)
			require.NotEmpty(t, records)
			n := len(records)
			assert.Contains(t, stdout.String(), fmt.Sprintf("case %s: %d records in ", name, n))
			assert.LessOrEqual(t, counted(m), sizeLimit)
			if name == "records" {
				assert.Equal(t, config.MaxJiraPollMaxDispatchesPerCycle, n)
			} else {
				assert.Less(t, n, config.MaxJiraPollMaxDispatchesPerCycle)
				// Include the comma before another equivalent record.
				assert.Greater(t, counted(m)+2+counted(string(records[n-1])), sizeLimit)
			}

			seen := make(map[string]bool, n)
			for _, raw := range records {
				var record struct {
					EventPayload struct {
						Event normevent.Event `json:"_normalized_event"`
					} `json:"event_payload"`
				}
				require.NoError(t, json.Unmarshal(raw, &record))
				event := record.EventPayload.Event
				require.NotEmpty(t, event.Entity.Key)
				require.False(t, seen[event.Entity.Key], "duplicate dispatch for %s", event.Entity.Key)
				seen[event.Entity.Key] = true
				require.NotNil(t, event.Transition.Label)
				require.LessOrEqual(t, utf8.RuneCountInString(event.Transition.Label.Name), 255)
				require.Equal(t, "fs-triage", event.Transition.Label.Name)
				require.Equal(t, "added", event.Transition.Label.Action)
				require.Greater(t, len(event.State.Labels), 1)
				for _, label := range event.State.Labels {
					require.NotEmpty(t, label)
					require.LessOrEqual(t, utf8.RuneCountInString(label), 255)
				}
			}
		})
	}
}

func TestRun_RejectsAnUnknownCaseOrFlag(t *testing.T) {
	out := filepath.Join(t.TempDir(), "dispatches.json")

	var stderr strings.Builder
	assert.Equal(t, 1, run([]string{"-case", "huge", "-out", out}, io.Discard, &stderr))
	assert.Contains(t, stderr.String(), `unknown case "huge": want one of records, size, wide`)
	assert.NoFileExists(t, out)

	stderr.Reset()
	assert.Equal(t, 2, run([]string{"-cases", "size"}, io.Discard, &stderr))
	assert.Contains(t, stderr.String(), "flag provided but not defined: -cases")
}
