package suite

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"testing"

	"github.com/cucumber/godog"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/behaviourfail"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/world"
)

const rowsFeature = `Feature: rows
  Background:
    Given rows: ok

  Scenario: passes
    Given rows: ok

  Scenario Outline: one of <what>
    Given rows: <what>

    Examples:
      | what  |
      | ok    |
      | fail  |
      | infra |

  @playback
  Scenario: skipped by its tag
    Given rows: ok

  Scenario: skips itself
    Given rows: skip

  Scenario: skips itself before its last step
    Given rows: skip
    Then rows: ok

  Scenario: a step nobody defined
    Given rows of another kind
    Then rows: ok

  @requires:capability:
  Scenario: a malformed tag
    Given rows: ok

  @requires:capability:not-declared
  Scenario: needs a capability the run does not have
    Given rows: ok
`

// runRows runs text through godog and the suite's own hooks and returns the
// lines they wrote.
func runRows(t *testing.T, text string) []behaviourfail.Row {
	t.Helper()
	var out bytes.Buffer
	rec := &behaviourfail.Recorder{}
	rec.ObserveRows(&out, "behaviour", 1)
	template := &world.World{Failures: rec}
	godog.TestSuite{
		ScenarioInitializer: func(sc *godog.ScenarioContext) {
			InitScenario(sc, template)
			sc.Step(`^rows: (\w+)$`, func(what string) error {
				switch what {
				case "fail":
					return errors.New("not as expected")
				case "infra":
					return behaviourfail.Mark(errors.New("no quota"), "test")
				case "skip":
					return godog.ErrSkip
				}
				return nil
			})
		},
		Options: &godog.Options{
			Format: "progress", Output: io.Discard, Concurrency: 4,
			FeatureContents: []godog.Feature{{Name: "features/rows.feature", Contents: []byte(text)}},
		},
	}.Run()
	var rows []behaviourfail.Row
	for dec := json.NewDecoder(&out); ; {
		var row behaviourfail.Row
		if err := dec.Decode(&row); errors.Is(err, io.EOF) {
			return rows
		} else if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
}

func TestEveryRowIsObserved(t *testing.T) {
	const f = "features/rows.feature:"
	want := map[string]string{
		f + "5": "pass", f + "13": "pass", f + "14": "fail scenario", f + "15": "fail infrastructure",
		f + "18": "skip", f + "21": "unfinished", f + "24": "unfinished", f + "28": "unfinished", f + "33": "fail scenario", f + "37": "skip",
	}
	got, started := map[string]string{}, map[string]bool{}
	rows := runRows(t, rowsFeature)
	require.Equal(t, behaviourfail.RowRun, rows[0].Status)
	for _, row := range rows[1:] {
		require.Equal(t, "behaviour", row.Suite)
		require.Equal(t, 1, row.Attempt)
		require.NotZero(t, row.At)
		if row.Status == behaviourfail.RowStart {
			require.False(t, started[row.Row], "%s started twice", row.Row)
			started[row.Row] = true
			continue
		}
		require.True(t, started[row.Row], "%s ended without a start", row.Row)
		require.NotContains(t, got, row.Row)
		got[row.Row] = row.Status
		if row.Class != "" {
			got[row.Row] += " " + string(row.Class)
		}
	}
	require.Equal(t, want, got)
	require.Len(t, started, len(want))
}
