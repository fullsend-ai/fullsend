package runtime

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestFoldPiSubagentUsage covers the usage file the Agent extension appends
// one line per sub-agent to: the per-model breakdown includes the parent's
// own iteration so it reconciles with the run totals, and the totals grow
// by what the children spent.
func TestFoldPiSubagentUsage(t *testing.T) {
	t.Parallel()
	const parent = "anthropic-vertex/claude-opus-4-6"
	const child = "anthropic-vertex/claude-sonnet-4-6"
	lines := `{"seq":1,"model":"` + child + `","provider":"anthropic-vertex","description":"security pass","durationMs":1000,"usage":{"input":100,"output":20,"cacheRead":5,"cacheWrite":3,"cost":0.25},"stopReason":"stop","isError":false}
not json
{"seq":2,"model":"` + child + `","usage":{"input":10,"output":2,"cost":0.05},"stopReason":"error","isError":true}
{"seq":3,"model":"","usage":{"input":7,"output":1,"cost":0.01}}
`
	m := &RunMetrics{TotalCostUSD: 1.5, InputTokens: 1000, OutputTokens: 200, CacheReadInputTokens: 50, CacheCreationInputTokens: 30}
	n, skipped := foldPiSubagentUsage([]byte(lines), parent, m)

	assert.Equal(t, 3, n, "every well-formed record counts, including the failed one and the one with no model")
	assert.Equal(t, 1, skipped, "the line that is not JSON is reported, so its cost is not silently lost")
	assert.InDelta(t, 1.5+0.25+0.05+0.01, m.TotalCostUSD, 1e-9, "child cost lands in the run total")
	assert.Equal(t, 1000+100+10+7, m.InputTokens)
	assert.Equal(t, 200+20+2+1, m.OutputTokens)
	assert.Equal(t, 50+5, m.CacheReadInputTokens)
	assert.Equal(t, 30+3, m.CacheCreationInputTokens)

	require := assert.New(t)
	require.Equal(ModelUsage{Requests: 1, InputTokens: 1000, OutputTokens: 200, CacheReadInputTokens: 50, CacheCreationInputTokens: 30, CostUSD: 1.5},
		m.PerModelUsage[parent], "the parent's own iteration is one entry, keyed by its model spec")
	// A cost above 0 is reported even on a record without the flag.
	require.Equal(ModelUsage{Requests: 2, InputTokens: 110, OutputTokens: 22, CacheReadInputTokens: 5, CacheCreationInputTokens: 3, CostUSD: 0.30, CostReported: true},
		m.PerModelUsage[child])
	require.Equal(ModelUsage{Requests: 1, InputTokens: 7, OutputTokens: 1, CostUSD: 0.01, CostReported: true},
		m.PerModelUsage[piSubagentUnknownModel], "a record without a model spec is still accounted for")
}

// TestFoldPiSubagentUsage_CostReportedPerRecord: each per-model entry says
// whether its own records reported a cost, since a sub-agent's cost comes
// from its own process, not the parent's (#10006). A child whose messages
// carried no cost, or a cost of 0 for tokens it used (a model with no price),
// is not reported even though the parent's was. A child that started no
// request reported a real $0, so it leaves the parent's entry reported.
func TestFoldPiSubagentUsage_CostReportedPerRecord(t *testing.T) {
	t.Parallel()
	const parent = "anthropic-vertex/claude-opus-4-6"
	const priced, unpriced, silent = "xai-vertex/xai/grok-4.6", "gateway/custom-model", "google-vertex/gemini-3.8-flash"
	lines := `{"seq":1,"model":"` + priced + `","usage":{"input":10,"output":2,"cost":0.02,"costReported":true}}
{"seq":2,"model":"` + unpriced + `","usage":{"input":10,"output":2,"cost":0,"costReported":true}}
{"seq":3,"model":"` + silent + `","usage":{"input":10,"output":2,"cost":0}}
{"seq":4,"model":"` + parent + `","usage":{"input":0,"output":0,"cost":0,"costReported":true}}
`
	m := &RunMetrics{InputTokens: 100, TotalCostUSD: 1.5, CostReported: true}
	n, skipped := foldPiSubagentUsage([]byte(lines), parent, m)
	assert.Equal(t, 4, n)
	assert.Zero(t, skipped)

	assert.True(t, m.PerModelUsage[priced].CostReported, "a child that reported a cost")
	assert.False(t, m.PerModelUsage[unpriced].CostReported, "a child whose model has no price: 0 for tokens it used")
	assert.False(t, m.PerModelUsage[silent].CostReported, "a child whose messages carried no cost")
	assert.True(t, m.PerModelUsage[parent].CostReported, "a same-model child that used nothing leaves the parent's entry reported")
	assert.False(t, m.PerModelUsage[parent].CostMissing)
	assert.True(t, m.CostReported)
	assert.True(t, m.CostMissing, "the unpriced and silent children leave the iteration partial")
	assert.InDelta(t, 1.52, m.TotalCostUSD, 1e-9)
}

// TestFoldPiSubagentUsage_IterationCostReported: the iteration's cost is
// reported when the parent's or any child's was, so an iteration that is not
// reported always has a total of 0 (#10006). A child that used no tokens,
// such as one whose first request failed, does not make an unpriced parent
// reported, on its own model or the parent's.
func TestFoldPiSubagentUsage_IterationCostReported(t *testing.T) {
	t.Parallel()
	const parent = "anthropic-vertex/claude-opus-4-6"
	const child = "xai-vertex/xai/grok-4.6"
	rec := func(model, usage string) string {
		return `{"seq":1,"model":"` + model + `","usage":` + usage + `}` + "\n"
	}
	priced := rec(child, `{"input":10,"output":2,"cost":0.02,"costReported":true}`)
	unpriced := rec(child, `{"input":10,"output":2,"cost":0,"costReported":true}`)
	const empty = `{"input":0,"output":0,"cost":0,"costReported":true}`
	// partial: reported for some usage that used tokens, but not all.
	for _, tc := range []struct {
		name           string
		parentReported bool
		lines          string
		want           bool
		partial        bool
	}{
		{"the parent alone, reported", true, "", true, false},
		{"the parent alone, not reported", false, "", false, false},
		{"a reported parent, with a child that did", true, priced, true, false},
		{"a parent that reported none, with a child that did", false, priced, true, true},
		{"a reported parent, with a child that reported none", true, unpriced, true, true},
		{"neither reported", false, unpriced, false, false},
		{"an unpriced parent, with a child that used nothing on another model", false, rec(child, empty), false, false},
		{"an unpriced parent, with a child that used nothing on the parent's model", false, rec(parent, empty), false, false},
		{"a parent that reported none, with a child whose cost has no flag", false,
			rec(child, `{"input":10,"output":2,"cost":0.02}`), true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m := &RunMetrics{InputTokens: 100, CostReported: tc.parentReported}
			if tc.parentReported {
				m.TotalCostUSD = 1.5
			}
			foldPiSubagentUsage([]byte(tc.lines), parent, m)
			assert.Equal(t, tc.want, m.CostReported)
			assert.Equal(t, tc.partial, m.CostMissing, "partial")
			if !m.CostReported {
				assert.Zero(t, m.TotalCostUSD, "an iteration that is not reported has a total of 0")
				assert.False(t, m.PerModelUsage[parent].CostReported, "the parent's entry")
			}
		})
	}
}

// TestModelUsageAdd_CostReported: an entry's cost is reported when a record
// added to it that used tokens or cost was; one that was not adds a cost of
// 0. A record that used nothing counts only while no record has used any. A
// reported entry with a record that used tokens and reported no cost is
// partial.
func TestModelUsageAdd_CostReported(t *testing.T) {
	t.Parallel()
	reported := ModelUsage{Requests: 1, InputTokens: 10, CostUSD: 0.5, CostReported: true}
	unreported := ModelUsage{Requests: 1, InputTokens: 10}
	partial := ModelUsage{Requests: 1, InputTokens: 20, CostUSD: 0.5, CostReported: true, CostMissing: true}
	emptyReported := ModelUsage{Requests: 1, CostReported: true}
	emptyUnreported := ModelUsage{Requests: 1}
	for _, tc := range []struct {
		name    string
		records []ModelUsage
		want    bool
		partial bool
	}{
		{"one reported record", []ModelUsage{reported}, true, false},
		{"one unreported record", []ModelUsage{unreported}, false, false},
		{"all reported", []ModelUsage{reported, reported}, true, false},
		{"an unreported record first", []ModelUsage{unreported, reported}, true, true},
		{"an unreported record last", []ModelUsage{reported, unreported}, true, true},
		{"none reported", []ModelUsage{unreported, unreported}, false, false},
		{"an empty reported record first, then an unreported one", []ModelUsage{emptyReported, unreported}, false, false},
		{"an unreported record, then an empty reported one", []ModelUsage{unreported, emptyReported}, false, false},
		{"an empty reported record, then a reported one", []ModelUsage{emptyReported, reported}, true, false},
		{"a reported record, then an empty unreported one", []ModelUsage{reported, emptyUnreported}, true, false},
		{"only an empty reported record", []ModelUsage{emptyReported}, true, false},
		{"empty records, one reported", []ModelUsage{emptyUnreported, emptyReported}, true, false},
		{"only an empty unreported record", []ModelUsage{emptyUnreported}, false, false},
		{"a partial record stays partial", []ModelUsage{partial}, true, true},
		{"a reported record, then a partial one", []ModelUsage{reported, partial}, true, true},
		{"a partial record, then a reported one", []ModelUsage{partial, reported}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var u ModelUsage
			for _, r := range tc.records {
				u.Add(r)
			}
			assert.Equal(t, tc.want, u.CostReported)
			assert.Equal(t, tc.partial, u.CostMissing, "partial")
			assert.Equal(t, len(tc.records), u.Requests)
			if !u.CostReported {
				assert.Zero(t, u.CostUSD, "an entry that is not reported has a cost of 0")
			}
		})
	}
}

// TestModelUsageUsed pins what counts as usage: any token counter, reasoning
// included, or a cost above 0.
func TestModelUsageUsed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		u    ModelUsage
		want bool
	}{
		{"nothing", ModelUsage{}, false},
		{"requests only", ModelUsage{Requests: 1}, false},
		{"input", ModelUsage{InputTokens: 1}, true},
		{"output", ModelUsage{OutputTokens: 1}, true},
		{"cache creation", ModelUsage{CacheCreationInputTokens: 1}, true},
		{"cache read", ModelUsage{CacheReadInputTokens: 1}, true},
		{"reasoning only", ModelUsage{ReasoningTokens: 1}, true},
		{"cost only", ModelUsage{CostUSD: 0.01}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, tc.u.used())
		})
	}
}

// TestPriceListCostReported: a cost of 0 for tokens used is a missing price;
// a cost above 0 is reported even when no cost object was seen.
func TestPriceListCostReported(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		sawCost bool
		cost    float64
		tokens  int
		want    bool
	}{
		{"a cost above 0", true, 0.5, 10, true},
		{"a cost above 0 with no cost object", false, 0.5, 10, true},
		{"a cost of 0 for tokens: an unpriced or a free model", true, 0, 10, false},
		{"a cost of 0 for no tokens", true, 0, 0, true},
		{"no cost object, no tokens", false, 0, 0, false},
		{"no cost object, tokens", false, 0, 10, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, priceListCostReported(tc.sawCost, tc.cost, tc.tokens))
		})
	}
}

// An empty or absent usage file is the common case (no sub-agent was
// dispatched). The totals must be untouched, but the parent's own entry
// still has to appear: iterations are summed, so an iteration missing from
// the breakdown makes the run's per_model_usage stop matching its totals.
func TestFoldPiSubagentUsage_NoChildren(t *testing.T) {
	t.Parallel()
	const parent = "anthropic-vertex/claude-opus-4-6"
	for _, data := range []string{"", "  \n\n"} {
		m := &RunMetrics{TotalCostUSD: 2, InputTokens: 5}
		n, skipped := foldPiSubagentUsage([]byte(data), parent, m)
		assert.Zero(t, n, data)
		assert.Zero(t, skipped, data)
		assert.Equal(t, ModelUsage{Requests: 1, InputTokens: 5, CostUSD: 2}, m.PerModelUsage[parent], data)
		assert.Len(t, m.PerModelUsage, 1, data)
		assert.Equal(t, 2.0, m.TotalCostUSD, "the parent's own numbers are not double-counted into the totals")
		assert.Equal(t, 5, m.InputTokens)
	}

	// A `{}` line carries neither a seq nor a usage object, so it is not a
	// sub-agent that ran — but it is not a record either, and saying so is
	// how a truncated read surfaces.
	m := &RunMetrics{TotalCostUSD: 2, InputTokens: 5}
	n, skipped := foldPiSubagentUsage([]byte("{}\n"), parent, m)
	assert.Zero(t, n)
	assert.Equal(t, 1, skipped)

	// Half a record is not a record. A line with a seq but no usage object
	// (a child killed between the two, or a hand-written entry) would fold
	// as a zero-cost sub-agent and hide the missing spend; a usage object
	// with no seq is not something the extension ever writes.
	for _, line := range []string{
		`{"seq":4,"model":"m"}`,
		`{"usage":{"input":10,"output":2,"cost":0.05},"model":"m"}`,
	} {
		m := &RunMetrics{TotalCostUSD: 2, InputTokens: 5}
		n, skipped := foldPiSubagentUsage([]byte(line+"\n"), parent, m)
		assert.Zero(t, n, line)
		assert.Equal(t, 1, skipped, line)
		assert.Equal(t, 2.0, m.TotalCostUSD, line)
		assert.Len(t, m.PerModelUsage, 1, line)
	}
}

// TestFoldPiSubagentUsage_ClampsNegativeAndNonFinite covers the numbers in
// the usage file, which is written inside the sandbox: a negative, NaN or
// infinite figure must not be able to subtract from (or poison) the run
// totals that metrics.json reports.
func TestFoldPiSubagentUsage_ClampsNegativeAndNonFinite(t *testing.T) {
	t.Parallel()
	const parent = "anthropic-vertex/claude-opus-4-6"
	const child = "anthropic-vertex/claude-sonnet-4-6"
	lines := `{"seq":1,"model":"` + child + `","usage":{"input":-1000,"output":-5,"cacheRead":-7,"cacheWrite":-9,"cost":-100}}
{"seq":2,"model":"` + child + `","usage":{"input":10,"output":2,"cacheRead":1,"cacheWrite":1,"cost":0.05}}
`
	m := &RunMetrics{TotalCostUSD: 2, InputTokens: 100, OutputTokens: 20, CacheReadInputTokens: 3, CacheCreationInputTokens: 4}
	n, skipped := foldPiSubagentUsage([]byte(lines), parent, m)
	assert.Equal(t, 2, n)
	assert.Zero(t, skipped)
	assert.InDelta(t, 2+0.05, m.TotalCostUSD, 1e-9, "a negative cost cannot reduce the run total")
	assert.Equal(t, 110, m.InputTokens)
	assert.Equal(t, 22, m.OutputTokens)
	assert.Equal(t, 4, m.CacheReadInputTokens)
	assert.Equal(t, 5, m.CacheCreationInputTokens)
	assert.Equal(t, ModelUsage{Requests: 2, InputTokens: 10, OutputTokens: 2, CacheReadInputTokens: 1, CacheCreationInputTokens: 1, CostUSD: 0.05, CostReported: true},
		m.PerModelUsage[child], "the clamped record still counts as a request, with zeroed figures")

	// JSON has no NaN or Infinity literal and the decoder rejects a number
	// that overflows float64, so no single record reaches the fold
	// non-finite today; the clamp is what keeps one out of the totals
	// whatever produced it.
	assert.Zero(t, nonNegativeCost(math.NaN()))
	assert.Zero(t, nonNegativeCost(math.Inf(1)), "+Inf would poison total_cost_usd for the rest of the run")
	assert.Zero(t, nonNegativeCost(math.Inf(-1)))
	assert.Zero(t, nonNegativeCost(-0.0))
	assert.Equal(t, 1.5, nonNegativeCost(1.5))
	assert.Equal(t, math.MaxFloat64, nonNegativeCost(math.MaxFloat64), "a finite figure, however large, is still folded")
	assert.Zero(t, nonNegative(-1))
	assert.Equal(t, 7, nonNegative(7))
}

// A truncated tail — the read hit piSubagentUsageMaxBytes, or a child was
// killed mid-append — must cost the run one skipped line, not its metrics.
func TestFoldPiSubagentUsage_TruncatedTail(t *testing.T) {
	t.Parallel()
	const parent = "anthropic-vertex/claude-opus-4-6"
	const child = "anthropic-vertex/claude-sonnet-4-6"
	data := `{"seq":1,"model":"` + child + `","usage":{"input":10,"output":2,"cost":0.05}}
{"seq":2,"model":"` + child + `","usage":{"input":10,"outp`
	m := &RunMetrics{TotalCostUSD: 1, InputTokens: 100}
	n, skipped := foldPiSubagentUsage([]byte(data), parent, m)
	assert.Equal(t, 1, n)
	assert.Equal(t, 1, skipped)
	assert.InDelta(t, 1.05, m.TotalCostUSD, 1e-9)
}

func TestPiSubagentUsageReadCommand(t *testing.T) {
	t.Parallel()
	const usage = "/sandbox/pi-config/subagents/usage.jsonl"
	cmd := piSubagentUsageReadCommand(usage)
	assert.Contains(t, cmd, "mv -f '"+usage+"' '"+usage+piSubagentUsageReadSuffix+"'",
		"the file is consumed as it is read, so a failed ClearIterationArtifacts cannot double-count it")
	assert.Contains(t, cmd, "head -c 1048576 '"+usage+piSubagentUsageReadSuffix+"'",
		"the read is bounded: the file is agent-reachable inside the sandbox")
	assert.NotContains(t, cmd, "cat ", "an unbounded read is an unbounded allocation in the runner")
	assert.Contains(t, cmd, "|| true", "a missing file is the no-children case, not a failure")
}
