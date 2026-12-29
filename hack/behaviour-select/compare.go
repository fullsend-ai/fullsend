package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/behaviourfail"
)

// liveSuite is the suite a plan is for, as its rows name it.
const liveSuite = "behaviour"

// comparison is what a run of every scenario says about its plan.
type comparison struct {
	Plan      string            `json:"plan"` // its digest
	Mode      string            `json:"mode"`
	Base      string            `json:"base"`
	Head      string            `json:"head"`
	Recording string            `json:"recording"`
	Run       map[string]string `json:"run"` // of the rows

	// NotScored has every reason why the run says nothing about the plan. It is
	// empty when attempt 1 ran every row once, and a retry finished.
	NotScored []string `json:"not_scored,omitempty"`

	Result  string `json:"result"` // first-pass, recovered, failed, or none when nothing ran
	Ran     int    `json:"ran"`    // rows of attempt 1
	Skipped int    `json:"skipped"`

	Omitted []string `json:"omitted"` // rows that ran and are not in the plan
	Missed  []miss   `json:"missed"`  // those of them that failed, scored or not

	Rejected map[string][]string `json:"rejected,omitempty"` // rows by what is wrong with them
}

// miss is a row that failed and that the plan would not have run.
type miss struct {
	Row       string              `json:"row"`
	Class     behaviourfail.Class `json:"class"`     // empty when the retry was cut off
	Recovered bool                `json:"recovered"` // the retry passed
}

// observed is what one attempt says about a row.
type observed struct {
	starts, ends int
	last         string // its last status after start
	failed       bool
	class        behaviourfail.Class // of the failure; Scenario outweighs the rest
}

// problem is why an attempt does not say how a row that had to run ended.
func (o observed) problem() string {
	switch {
	case o.starts == 0:
		return "missing"
	case o.starts > 1 || o.ends > 1:
		return "repeated"
	case o.ends == 0:
		return "aborted"
	case o.last == behaviourfail.RowUnfinished:
		return "unfinished"
	}
	return ""
}

// compare checks a plan against the rows of the run it was made for. result is
// that job's: success, failure, cancelled or skipped.
func compare(p plan, lines []behaviourfail.Row, result string) comparison {
	c := comparison{
		Plan: p.Digest, Mode: p.Mode, Base: p.Base, Head: p.Head, Recording: p.Recording, Run: map[string]string{},
		Omitted: []string{}, Missed: []miss{}, Rejected: map[string][]string{},
	}
	reject := func(why, row string) {
		if !slices.Contains(c.Rejected[why], row) {
			c.Rejected[why] = append(c.Rejected[why], row)
		}
	}
	runs := map[int][]map[string]string{} // what each attempt says it is
	first, second := map[string]observed{}, map[string]observed{}
	var firstResult int64
	foreign := false
	for _, l := range lines {
		attempt := map[int]map[string]observed{1: first, 2: second}[l.Attempt]
		if attempt == nil || l.Suite != liveSuite {
			foreign = true
			continue
		}
		if l.Status == behaviourfail.RowRun {
			runs[l.Attempt] = append(runs[l.Attempt], l.Run)
			continue
		}
		if _, ok := p.Rows[l.Row]; !ok {
			reject("unknown", l.Row)
			continue
		}
		o := attempt[l.Row]
		if l.Status == behaviourfail.RowStart {
			o.starts++
		} else {
			o.ends++
			o.last = l.Status
			o.failed = o.failed || l.Status == behaviourfail.RowFail
			if o.class != behaviourfail.Scenario && l.Class != "" {
				o.class = l.Class
			}
			if l.Status != behaviourfail.RowSkip && (firstResult == 0 || l.At < firstResult) {
				firstResult = l.At
			}
		}
		attempt[l.Row] = o
	}
	if len(runs[1]) > 0 {
		c.Run = runs[1][0]
	}
	retried := len(runs[2]) > 0 || len(second) > 0

	proposed := map[string]bool{}
	for _, s := range p.Proposed {
		proposed[s] = true
	}
	failed, unrecovered := 0, 0
	for _, row := range slices.Sorted(maps.Keys(p.Rows)) {
		one, two := first[row], second[row]
		if why := one.problem(); why != "" {
			reject(why, row)
			if !one.failed && !two.failed {
				continue
			}
		} else if one.last == behaviourfail.RowSkip {
			c.Skipped++
			continue
		}
		c.Ran++
		last := one.last
		if retried && (one.failed || two.starts > 0) {
			why := two.problem()
			if why == "" && two.last == behaviourfail.RowSkip {
				why = "unfinished" // it ran in attempt 1
			}
			if why != "" {
				reject(why+" in the retry", row)
			}
			if two.ends > 0 {
				last = two.last
			}
		}
		bad, still := one.failed, last != behaviourfail.RowPass || two.starts > two.ends
		if bad {
			failed++
		}
		if still {
			unrecovered++
		}
		if !proposed[p.Rows[row]] {
			c.Omitted = append(c.Omitted, row)
			if bad || still {
				class := one.class
				if class == "" || two.class == behaviourfail.Scenario {
					class = two.class
				}
				c.Missed = append(c.Missed, miss{row, class, !still})
			}
		}
	}

	switch {
	case unrecovered > 0 || result != "success":
		c.Result = "failed"
	case failed > 0:
		c.Result = "recovered"
	case c.Ran == 0:
		c.Result = "none"
	default:
		c.Result = "first-pass"
	}

	not := func(why string, args ...any) { c.NotScored = append(c.NotScored, fmt.Sprintf(why, args...)) }
	switch {
	case result == "skipped" || result == "success" && len(lines) == 0 && !p.Relevant:
		not("the live suite was skipped already")
		return c
	case result == "cancelled":
		not("the run was cancelled")
	}
	if len(lines) == 0 {
		not("the run left no rows")
		return c
	}
	for _, why := range pairing(p, runs) {
		not("%s", why)
	}
	if foreign {
		not("some rows are of another suite or attempt")
	}
	for _, why := range slices.Sorted(maps.Keys(c.Rejected)) {
		slices.Sort(c.Rejected[why])
		not("%d rows are %s", len(c.Rejected[why]), why)
	}
	if c.Ran == 0 {
		not("no row ran")
	} else if p.Made >= firstResult {
		not("the plan is newer than the first result")
	}
	if result != "cancelled" && (result == "success") != (unrecovered == 0) {
		not("the job's result is %s and %d rows failed", result, unrecovered)
	}
	return c
}

// pairing is why the plan and the rows are not shown to be of one attempt of
// one run. A rerun of the live job alone would meet the plan of an earlier
// attempt: the same change again is no second piece of evidence.
func pairing(p plan, runs map[int][]map[string]string) []string {
	if len(runs[1]) != 1 || len(runs[2]) > 1 {
		return []string{fmt.Sprintf("the rows are of %d runs and %d retries", len(runs[1]), len(runs[2]))}
	}
	var out []string
	for _, run := range slices.Concat(runs[1], runs[2]) {
		for _, key := range []string{"repository", "workflow", "event_name", "run_id", "run_attempt", "sha", "environment"} {
			why := "the plan and the rows differ in " + key
			if (run[key] == "" || run[key] != p.Run[key]) && !slices.Contains(out, why) {
				out = append(out, why)
			}
		}
	}
	if p.Head != p.Run["sha"] {
		out = append(out, "the plan is for another commit than its run")
	}
	return out
}

func runCompare(planFile, rowsFile, result, out string) error {
	p, err := loadPlan(planFile)
	if err != nil {
		return err
	}
	var lines []behaviourfail.Row
	f, err := os.Open(rowsFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil {
		defer func() { _ = f.Close() }()
		for dec := json.NewDecoder(f); ; {
			var l behaviourfail.Row
			if err := dec.Decode(&l); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				return fmt.Errorf("%s: %w", rowsFile, err)
			}
			lines = append(lines, l)
		}
	}
	c := compare(p, lines, result)
	fmt.Print(c.markdown())
	return writeJSON(out, c)
}

// markdown has no text from outside the plan's own rows.
func (c comparison) markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "### Behaviour plan against this run\n\nPlan: %s. Result: %s, %d rows ran and %d were skipped.\n\n", c.Mode, c.Result, c.Ran, c.Skipped)
	if len(c.NotScored) > 0 {
		fmt.Fprintf(&b, "Not scored: %s.\n\n", strings.Join(c.NotScored, "; "))
	}
	fmt.Fprintf(&b, "The plan would have left out %d rows, of which %d failed.\n", len(c.Omitted), len(c.Missed))
	if len(c.Missed) > 0 {
		b.WriteString("\n")
	}
	for _, m := range c.Missed {
		after := "and stayed failed"
		if m.Recovered {
			after = "and passed when retried"
		}
		fmt.Fprintf(&b, "- `%s` (%s) %s\n", m.Row, cmp.Or(m.Class, "class unknown"), after)
	}
	return b.String()
}
