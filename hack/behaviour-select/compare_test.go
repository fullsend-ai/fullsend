package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/behaviourfail"
)

// a and b have the same title in the real thing; the plan proposes a:2 only.
// o.feature:5 is an outline with the rows 9 and 10.
func comparePlan() plan {
	return plan{
		Mode: "partial", Relevant: true, Proposed: []string{"a.feature:2"}, Made: 1000, Head: "c0ffee", Run: thisRun(),
		Rows: map[string]string{"a.feature:2": "a.feature:2", "b.feature:2": "b.feature:2", "o.feature:9": "o.feature:5", "o.feature:10": "o.feature:5", "s.feature:2": "s.feature:2"},
	}
}

func thisRun() map[string]string {
	return map[string]string{"repository": "o/r", "workflow": "E2E", "event_name": "merge_group", "run_id": "7", "run_attempt": "1", "sha": "c0ffee", "environment": "dev"}
}

// rowLines reads "[2/]row status [class]": attempt 1 unless it says 2. Every status but start
// and abort gets a start before it, and every attempt its first line.
func rowLines(specs ...string) []behaviourfail.Row {
	if len(specs) == 0 {
		return nil
	}
	out := []behaviourfail.Row{{Suite: "behaviour", Attempt: 1, Status: behaviourfail.RowRun, Run: thisRun()}}
	if slices.ContainsFunc(specs, func(s string) bool { return strings.HasPrefix(s, "2/") }) {
		out = append(out, behaviourfail.Row{Suite: "behaviour", Attempt: 2, Status: behaviourfail.RowRun, Run: thisRun()})
	}
	for i, spec := range specs {
		f := strings.Fields(spec)
		l := behaviourfail.Row{Suite: "behaviour", Attempt: 1, Row: f[0], Status: behaviourfail.RowStart, At: int64(2000 + i)}
		if row, ok := strings.CutPrefix(f[0], "2/"); ok {
			l.Row, l.Attempt = row, 2
		}
		out = append(out, l)
		if f[1] == "abort" {
			continue
		}
		l.Status = f[1]
		if len(f) > 2 {
			l.Class = behaviourfail.Class(f[2])
		}
		out = append(out, l)
	}
	return out
}

func TestCompare(t *testing.T) {
	green := []string{"a.feature:2 pass", "b.feature:2 pass", "o.feature:9 pass", "o.feature:10 pass", "s.feature:2 skip"}
	with := func(changes ...string) []string { // replaces the rows it names, adds attempt 2
		out := slices.Clone(green)
		for _, c := range changes {
			at := slices.IndexFunc(out, func(s string) bool { return strings.Fields(s)[0] == strings.Fields(c)[0] })
			if at < 0 {
				out = append(out, c)
			} else {
				out[at] = c
			}
		}
		return out
	}
	const b, o9, o10 = "b.feature:2", "o.feature:9", "o.feature:10"
	infra, product := behaviourfail.Infrastructure, behaviourfail.Scenario
	for name, tt := range map[string]struct {
		rows      []string
		job       string
		change    func(*plan)
		notScored string // all of it
		result    string
		omitted   int
		missed    []miss
	}{
		"all pass":                         {rows: green, result: "first-pass", omitted: 3},
		"a proposed row fails":             {rows: with("a.feature:2 fail scenario"), job: "failure", result: "failed", omitted: 3},
		"one example of an outline fails":  {rows: with(o10 + " fail scenario"), job: "failure", result: "failed", omitted: 3, missed: []miss{{o10, product, false}}},
		"its outline is proposed":          {rows: with(o10 + " fail scenario"), job: "failure", change: func(p *plan) { p.Proposed = append(p.Proposed, "o.feature:5") }, result: "failed", omitted: 1},
		"the retry passes":                 {rows: with(b+" fail infrastructure", "2/"+b+" pass"), result: "recovered", omitted: 3, missed: []miss{{b, infra, true}}},
		"the retry fails for real":         {rows: with(b+" fail infrastructure", "2/"+b+" fail scenario"), job: "failure", result: "failed", omitted: 3, missed: []miss{{b, product, false}}},
		"the retry dies":                   {rows: with(b+" fail infrastructure", "2/"+b+" abort"), job: "failure", notScored: "1 rows are aborted in the retry", result: "failed", omitted: 3, missed: []miss{{b, infra, false}}},
		"the retry never starts":           {rows: with(b + " fail infrastructure"), job: "failure", result: "failed", omitted: 3, missed: []miss{{b, infra, false}}},
		"mixed failures":                   {rows: with("a.feature:2 fail infrastructure", b+" fail infrastructure", o9+" fail scenario"), job: "failure", result: "failed", omitted: 3, missed: []miss{{b, infra, false}, {o9, product, false}}},
		"the retry fails another example":  {rows: with(o10+" fail infrastructure", "2/"+o10+" pass", "2/"+o9+" fail scenario"), job: "failure", result: "failed", omitted: 3, missed: []miss{{o10, infra, true}, {o9, product, false}}},
		"the retry's other example dies":   {rows: with(o10+" fail infrastructure", "2/"+o10+" pass", "2/"+o9+" abort"), job: "failure", notScored: "1 rows are aborted in the retry", result: "failed", omitted: 3, missed: []miss{{o10, infra, true}, {o9, "", false}}},
		"infrastructure in the retry only": {rows: with(o10+" fail infrastructure", "2/"+o10+" pass", "2/"+o9+" fail infrastructure"), job: "failure", result: "failed", omitted: 3, missed: []miss{{o10, infra, true}, {o9, infra, false}}},
		"the retry leaves a failed row":    {rows: with(b+" fail infrastructure", o9+" fail infrastructure", "2/"+o9+" pass"), job: "failure", notScored: "1 rows are missing in the retry", result: "failed", omitted: 3, missed: []miss{{b, infra, false}, {o9, infra, true}}},
		"the retry runs a row twice":       {rows: append(with(b+" fail infrastructure", "2/"+b+" fail infrastructure"), "2/"+b+" pass"), notScored: "1 rows are repeated in the retry", result: "recovered", omitted: 3, missed: []miss{{b, infra, true}}},
		"the retry skips itself":           {rows: with(b+" fail infrastructure", "2/"+b+" unfinished"), notScored: "1 rows are unfinished in the retry; the job's result is success and 1 rows failed", result: "failed", omitted: 3, missed: []miss{{b, infra, false}}},
		"an empty plan":                    {rows: with(b + " fail scenario"), job: "failure", change: func(p *plan) { p.Mode, p.Proposed = "empty", nil }, result: "failed", omitted: 4, missed: []miss{{b, product, false}}},
		"a full plan":                      {rows: green, change: func(p *plan) { p.Mode, p.Proposed = "full", []string{"a.feature:2", b, "o.feature:5", "s.feature:2"} }, result: "first-pass"},
		"a half of the suite is missing":   {rows: green[:2], notScored: "3 rows are missing", result: "first-pass", omitted: 1},
		"a row is aborted":                 {rows: with(b + " abort"), job: "failure", notScored: "1 rows are aborted; the job's result is failure and 0 rows failed", result: "failed", omitted: 2},
		"a row ran twice":                  {rows: append(slices.Clone(green), b+" pass"), notScored: "1 rows are repeated", result: "first-pass", omitted: 2},
		"a row failed and then ran again":  {rows: append(with(b+" fail scenario"), b+" pass"), notScored: "1 rows are repeated", result: "recovered", omitted: 3, missed: []miss{{b, product, true}}},
		"a row skips itself":               {rows: with(b + " unfinished"), notScored: "1 rows are unfinished", result: "first-pass", omitted: 2},
		"several things are wrong":         {rows: []string{"a.feature:2 pass", b + " abort", o9 + " pass", "z.feature:2 pass"}, job: "failure", notScored: "1 rows are aborted; 2 rows are missing; 1 rows are unknown; the job's result is failure and 0 rows failed", result: "failed", omitted: 1},
		"a row of other features":          {rows: with("z.feature:2 pass"), notScored: "1 rows are unknown", result: "first-pass", omitted: 3},
		"cancelled":                        {rows: green, job: "cancelled", notScored: "the run was cancelled", result: "failed", omitted: 3},
		"skipped by e2e.yml's filter":      {change: func(p *plan) { p.Relevant = false }, notScored: "the live suite was skipped already", result: "none"},
		"no rows from a run that happened": {notScored: "the run left no rows", result: "none"},
		"a plan made after the results":    {rows: green, change: func(p *plan) { p.Made = 9000 }, notScored: "the plan is newer than the first result", result: "first-pass", omitted: 3},
		"red without a failed row":         {rows: green, job: "failure", notScored: "the job's result is failure and 0 rows failed", result: "failed", omitted: 3},
		"green with a failed row":          {rows: with(b + " fail scenario"), notScored: "the job's result is success and 1 rows failed", result: "failed", omitted: 3, missed: []miss{{b, product, false}}},
	} {
		t.Run(name, func(t *testing.T) {
			p := comparePlan()
			if tt.change != nil {
				tt.change(&p)
			}
			if tt.job == "" {
				tt.job = "success"
			}
			c := compare(p, rowLines(tt.rows...), tt.job)
			if got := strings.Join(c.NotScored, "; "); got != tt.notScored {
				t.Errorf("not scored: %q, want %q", got, tt.notScored)
			}
			if c.Result != tt.result || len(c.Omitted) != tt.omitted || !slices.Equal(c.Missed, tt.missed) {
				t.Errorf("%s, %d omitted, missed %v; want %s, %d, %v", c.Result, len(c.Omitted), c.Missed, tt.result, tt.omitted, tt.missed)
			}
		})
	}
}

// A plan says something only about the attempt it was made for.
func TestCompareNeedsOneRun(t *testing.T) {
	green := []string{"a.feature:2 pass", "b.feature:2 fail scenario", "o.feature:9 pass", "o.feature:10 pass", "s.feature:2 skip"}
	set := func(key, value string) func(*plan, *[]behaviourfail.Row) {
		return func(p *plan, _ *[]behaviourfail.Row) { p.Run[key] = value }
	}
	for name, tt := range map[string]struct {
		change func(*plan, *[]behaviourfail.Row)
		want   string
	}{
		"the same attempt":          {func(*plan, *[]behaviourfail.Row) {}, ""},
		"the live job alone reran":  {func(_ *plan, l *[]behaviourfail.Row) { (*l)[0].Run["run_attempt"] = "2" }, "the plan and the rows differ in run_attempt"},
		"an older run's plan":       {set("run_id", "6"), "the plan and the rows differ in run_id"},
		"another repository":        {set("repository", "fork/r"), "the plan and the rows differ in repository"},
		"another workflow":          {set("workflow", "emulator"), "the plan and the rows differ in workflow"},
		"another event":             {set("event_name", "push"), "the plan and the rows differ in event_name"},
		"another environment":       {set("environment", "stage"), "the plan and the rows differ in environment"},
		"another commit's rows":     {func(_ *plan, l *[]behaviourfail.Row) { (*l)[0].Run["sha"] = "decaf" }, "the plan and the rows differ in sha"},
		"another commit's proposal": {func(p *plan, _ *[]behaviourfail.Row) { p.Head = "decaf" }, "the plan is for another commit than its run"},
		"neither says its run":      {func(p *plan, l *[]behaviourfail.Row) { delete(p.Run, "run_id"); delete((*l)[0].Run, "run_id") }, "the plan and the rows differ in run_id"},
		"rows without a first line": {func(_ *plan, l *[]behaviourfail.Row) { *l = (*l)[1:] }, "the rows are of 0 runs and 0 retries"},
		"two artifacts in one":      {func(_ *plan, l *[]behaviourfail.Row) { *l = append(*l, (*l)[0]) }, "the rows are of 2 runs and 0 retries"},
		"another run's retry": {func(_ *plan, l *[]behaviourfail.Row) {
			run := thisRun()
			run["run_id"] = "8"
			*l = append(*l, behaviourfail.Row{Suite: "behaviour", Attempt: 2, Status: behaviourfail.RowRun, Run: run})
		}, "the plan and the rows differ in run_id; 1 rows are missing in the retry"},
		"playback's rows": {func(_ *plan, l *[]behaviourfail.Row) { (*l)[1].Suite = "playback" }, "some rows are of another suite or attempt; 1 rows are missing"},
	} {
		t.Run(name, func(t *testing.T) {
			p, lines := comparePlan(), rowLines(green...)
			tt.change(&p, &lines)
			c := compare(p, lines, "failure")
			if got := strings.Join(c.NotScored, "; "); got != tt.want {
				t.Errorf("not scored: %q, want %q", got, tt.want)
			}
			// Not being evidence must not hide what the plan would have missed.
			if len(c.Missed) != 1 || !strings.Contains(c.markdown(), "`b.feature:2` (scenario) and stayed failed") {
				t.Errorf("missed %v in %s", c.Missed, c.markdown())
			}
		})
	}
}

func TestRunCompare(t *testing.T) {
	dir := t.TempDir()
	p := comparePlan()
	p.Version = planVersion
	p.Digest, _ = p.digest()
	planFile, rowsFile, out := filepath.Join(dir, "plan.json"), filepath.Join(dir, "observations.jsonl"), filepath.Join(dir, "comparison.json")
	if err := writeJSON(planFile, p); err != nil {
		t.Fatal(err)
	}
	var text []byte
	for _, l := range rowLines("a.feature:2 pass", "b.feature:2 fail scenario", "o.feature:9 pass", "o.feature:10 pass", "s.feature:2 skip") {
		data, _ := json.Marshal(l)
		text = append(append(text, data...), '\n')
	}
	read := func(rows string) comparison {
		t.Helper()
		if err := os.WriteFile(rowsFile, []byte(rows), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := runCompare(planFile, rowsFile, "failure", out); err != nil {
			t.Fatal(err)
		}
		var c comparison
		if data, err := os.ReadFile(out); err != nil || json.Unmarshal(data, &c) != nil {
			t.Fatal(err)
		}
		return c
	}
	if c := read(string(text)); len(c.NotScored) > 0 || c.Run["run_id"] != "7" || c.Head != "c0ffee" || len(c.Missed) != 1 || c.Plan != p.Digest || !strings.Contains(c.markdown(), "`b.feature:2` (scenario) and stayed failed") {
		t.Errorf("got %+v", c)
	}
	if err := runCompare(planFile, filepath.Join(dir, "none"), "failure", out); err != nil {
		t.Errorf("a run without rows must be reported: %v", err)
	}
	// A line cut off by a kill is not a row that ran.
	if err := os.WriteFile(rowsFile, text[:len(text)-5], 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runCompare(planFile, rowsFile, "failure", out); err == nil {
		t.Error("a torn line must not be ignored")
	}
}
