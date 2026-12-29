package behaviourfail

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMarkWrapsError(t *testing.T) {
	t.Parallel()

	cause := errors.New("repo acme/widget not visible after 30 attempts")
	marked := Mark(cause, "setup: repo never visible")
	require.Error(t, marked)

	var infra *InfraError
	require.True(t, errors.As(marked, &infra))
	assert.Equal(t, "setup: repo never visible", infra.Reason)
	assert.ErrorIs(t, marked, cause)
	assert.Equal(t, cause, errors.Unwrap(marked))

	msg := marked.Error()
	assert.Contains(t, msg, "infrastructure failure")
	assert.Contains(t, msg, "setup: repo never visible")
	assert.Contains(t, msg, "repo acme/widget not visible after 30 attempts")
}

func TestIsThroughWrapChains(t *testing.T) {
	t.Parallel()

	marked := Mark(errors.New("iam 429"), "setup: gcp wif quota")

	assert.True(t, Is(fmt.Errorf("provision: %w", marked)))
	double := fmt.Errorf("outer: %w", fmt.Errorf("inner: %w", marked))
	assert.True(t, Is(double))

	var infra *InfraError
	require.True(t, errors.As(double, &infra))
	assert.Equal(t, "setup: gcp wif quota", infra.Reason)
}

func TestIsNegative(t *testing.T) {
	t.Parallel()

	assert.False(t, Is(nil))
	assert.False(t, Is(errors.New("issue 42 missing label")))
	assert.False(t, Is(fmt.Errorf("wrapped: %w", errors.New("boom"))))
	assert.NoError(t, Mark(nil, "setup: nothing to mark"))
}

func TestInfraErrorWithoutCause(t *testing.T) {
	t.Parallel()

	e := &InfraError{Reason: "setup: gcp wif quota"}
	assert.Equal(t, "infrastructure failure (setup: gcp wif quota)", e.Error())
	assert.NoError(t, e.Unwrap())
}

func TestRecorderNilReceiverSafe(t *testing.T) {
	t.Parallel()

	var r *Recorder
	assert.NotPanics(t, func() {
		r.RecordFailure("scenario", "adding label", Scenario, "boom")
	})
	assert.Nil(t, r.Snapshot())

	infrastructure, scenario := r.Counts()
	assert.Zero(t, infrastructure)
	assert.Zero(t, scenario)

	report := r.Report(Scenario)
	assert.Equal(t, Scenario, report.Class)
	assert.Zero(t, report.InfrastructureFailures)
	assert.Zero(t, report.ScenarioFailures)
	assert.Empty(t, report.Failures)
	assert.NotNil(t, report.Failures)
}

func TestRecordFailureSnapshotAndCounts(t *testing.T) {
	t.Parallel()

	r := &Recorder{}
	r.RecordFailure("scenario", "adding label", Scenario, "issue 42 missing label")
	r.RecordFailure("bootstrap", "", Infrastructure, "mint download timeout")
	r.RecordFailure("scenario", "dispatch", Infrastructure, "workflow not visible")

	infrastructure, scenario := r.Counts()
	assert.Equal(t, 2, infrastructure)
	assert.Equal(t, 1, scenario)

	snap := r.Snapshot()
	require.Len(t, snap, 3)
	assert.Equal(t, FailureRecord{
		Source:   "scenario",
		Scenario: "adding label",
		Class:    Scenario,
		Message:  "issue 42 missing label",
	}, snap[0])
	assert.Equal(t, FailureRecord{
		Source:   "bootstrap",
		Scenario: "",
		Class:    Infrastructure,
		Message:  "mint download timeout",
	}, snap[1])

	snap[0].Message = "tampered"
	assert.Equal(t, "issue 42 missing label", r.Snapshot()[0].Message)
}

func TestReportJSONRoundTrip(t *testing.T) {
	t.Parallel()

	r := &Recorder{}
	r.RecordFailure("scenario", "adding label", Scenario, "issue 42 missing label")
	r.RecordFailure("bootstrap", "", Infrastructure, "mint download timeout")
	report := r.Report(Infrastructure)

	data, err := json.Marshal(report)
	require.NoError(t, err)

	var shape map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &shape))
	assert.Len(t, shape, 4)
	for _, key := range []string{"class", "infrastructure_failures", "scenario_failures", "failures"} {
		assert.Contains(t, shape, key)
	}
	assert.Equal(t, `"infrastructure"`, string(shape["class"]))

	var failures []map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(shape["failures"], &failures))
	require.Len(t, failures, 2)
	assert.Len(t, failures[0], 4)
	for _, key := range []string{"source", "scenario", "class", "message"} {
		assert.Contains(t, failures[0], key)
	}

	var back Report
	require.NoError(t, json.Unmarshal(data, &back))
	assert.Equal(t, report, back)
}

func TestReportCleanRecorderMarshalsEmptyFailures(t *testing.T) {
	t.Parallel()

	report := new(Recorder).Report(Scenario)
	data, err := json.Marshal(report)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"failures":[]`)

	var back Report
	require.NoError(t, json.Unmarshal(data, &back))
	assert.Equal(t, report, back)
}

func TestReportSuccessRunClass(t *testing.T) {
	t.Parallel()

	assert.Equal(t, Class("success"), Success)

	report := new(Recorder).Report(Success)
	assert.Equal(t, Success, report.Class)
	assert.Zero(t, report.InfrastructureFailures)
	assert.Zero(t, report.ScenarioFailures)
	assert.Empty(t, report.Failures)
	assert.NotNil(t, report.Failures)

	data, err := json.Marshal(report)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"class":"success"`)

	var back Report
	require.NoError(t, json.Unmarshal(data, &back))
	assert.Equal(t, report, back)
}

func TestRecordScenarioFailureCarriesFeature(t *testing.T) {
	t.Parallel()

	r := &Recorder{}
	r.RecordScenarioFailure("features/triage/labels.feature", "adding label", Infrastructure, "rate limited")

	snap := r.Snapshot()
	require.Len(t, snap, 1)
	assert.Equal(t, FailureRecord{
		Source:   "scenario",
		Scenario: "adding label",
		Feature:  "features/triage/labels.feature",
		Class:    Infrastructure,
		Message:  "rate limited",
	}, snap[0])

	data, err := json.Marshal(r.Report(Infrastructure))
	require.NoError(t, err)
	assert.Contains(t, string(data), `"feature":"features/triage/labels.feature"`)

	var nilRecorder *Recorder
	assert.NotPanics(t, func() {
		nilRecorder.RecordScenarioFailure("features/a.feature", "x", Scenario, "boom")
	})
}

func TestRunIdentity(t *testing.T) {
	want := map[string]string{"repository": "o/r", "workflow": "w", "event_name": "push", "run_id": "7", "run_attempt": "2", "sha": "c0ffee"}
	for key, value := range want {
		t.Setenv("GITHUB_"+strings.ToUpper(key), value)
	}
	t.Setenv("ENVIRONMENT", "")
	assert.Equal(t, want, RunIdentity(), "what is not set must be absent")
	t.Setenv("ENVIRONMENT", "stage")
	assert.Equal(t, "stage", RunIdentity()["environment"])
}

func TestRecordRow(t *testing.T) {
	t.Parallel()

	var none *Recorder
	none.RecordRow("features/a.feature:2", RowStart, "")
	r := &Recorder{}
	r.RecordRow("features/a.feature:2", RowStart, "") // nobody observes yet

	var out bytes.Buffer
	r.ObserveRows(&out, "behaviour", 2)
	r.RecordRow("features/a.feature:2", RowStart, "")
	r.RecordRow("features/a.feature:2", RowFail, Infrastructure)

	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	require.Len(t, lines, 3)
	assert.Contains(t, lines[0], `"status":"run"`)
	assert.NotContains(t, lines[1], "class")
	var row Row
	require.NoError(t, json.Unmarshal([]byte(lines[2]), &row))
	assert.Positive(t, row.At)
	row.At = 0
	assert.Equal(t, Row{Suite: "behaviour", Attempt: 2, Row: "features/a.feature:2", Status: RowFail, Class: Infrastructure}, row)
}
