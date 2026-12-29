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

// comparison is what a run of every scenario says about its plan.
type comparison struct {
	Plan string `json:"plan"` // its digest
	Mode string `json:"mode"`

	// NotScored is why the run says nothing about the plan, empty when it does:
	// attempt 1 must have run every row once.
	NotScored string `json:"not_scored,omitempty"`

	Result  string `json:"result"` // first-pass, recovered, failed, or none when nothing ran
	Ran     int    `json:"ran"`    // rows of attempt 1
	Skipped int    `json:"skipped"`

	Omitted []string `json:"omitted"` // rows that ran and are not in the plan
	Missed  []miss   `json:"missed"`  // those of them that failed

	Missing  []string `json:"missing,omitempty"`  // rows without a start
	Aborted  []string `json:"aborted,omitempty"`  // without an end
	Repeated []string `json:"repeated,omitempty"` // with several
	Unknown  []string `json:"unknown,omitempty"`  // not in the plan's features
}

// miss is a row that failed and that the plan would not have run.
type miss struct {
	Row       string              `json:"row"`
	Class     behaviourfail.Class `json:"class"`     // empty when the retry was cut off
	Recovered bool                `json:"recovered"` // the retry passed
}

// compare checks a plan against the rows of the run it was made for. result is
// that job's: success, failure, cancelled or skipped.
func compare(p plan, lines []behaviourfail.Row, result string) comparison {
	c := comparison{Plan: p.Digest, Mode: p.Mode, Omitted: []string{}, Missed: []miss{}}
	starts, ends := map[string]int{}, map[string]int{} // of attempt 1
	first, final := map[string]behaviourfail.Row{}, map[string]behaviourfail.Row{}
	open := map[string]bool{} // of attempt 2
	var firstResult int64
	for _, l := range lines {
		if _, ok := p.Rows[l.Row]; !ok {
			c.Unknown = append(c.Unknown, l.Row)
			continue
		}
		if l.Status == behaviourfail.RowStart {
			if l.Attempt == 1 {
				starts[l.Row]++
			} else {
				open[l.Row] = true
			}
			continue
		}
		if l.Status != behaviourfail.RowSkip && (firstResult == 0 || l.At < firstResult) {
			firstResult = l.At
		}
		if l.Attempt == 1 {
			ends[l.Row]++
			first[l.Row] = l
		} else {
			delete(open, l.Row)
		}
		final[l.Row] = l
	}

	proposed := map[string]bool{}
	for _, s := range p.Proposed {
		proposed[s] = true
	}
	failed, unrecovered := 0, 0
	for _, row := range slices.Sorted(maps.Keys(p.Rows)) {
		switch {
		case starts[row] == 0:
			c.Missing = append(c.Missing, row)
			continue
		case starts[row] > 1 || ends[row] > 1:
			c.Repeated = append(c.Repeated, row)
			continue
		case ends[row] == 0:
			c.Aborted = append(c.Aborted, row)
			continue
		}
		status := first[row].Status
		if status == behaviourfail.RowSkip {
			c.Skipped++
			continue
		}
		c.Ran++
		bad, still := status == behaviourfail.RowFail, final[row].Status != behaviourfail.RowPass || open[row]
		if bad {
			failed++
		}
		if still {
			unrecovered++
		}
		if !proposed[p.Rows[row]] {
			c.Omitted = append(c.Omitted, row)
			if bad || still {
				class := first[row].Class
				if class == "" || final[row].Class == behaviourfail.Scenario {
					class = final[row].Class
				}
				c.Missed = append(c.Missed, miss{row, class, !still})
			}
		}
	}
	slices.Sort(c.Unknown)
	c.Unknown = slices.Compact(c.Unknown)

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
	incomplete := len(c.Missing) + len(c.Aborted) + len(c.Repeated) + len(c.Unknown)
	switch {
	case result == "skipped" || result == "success" && len(lines) == 0 && !p.Relevant:
		c.NotScored = "the live suite was skipped already"
	case result == "cancelled":
		c.NotScored = "the run was cancelled"
	case len(lines) == 0:
		c.NotScored = "the run left no rows"
	case incomplete > 0:
		c.NotScored = fmt.Sprintf("%d missing, %d aborted, %d repeated and %d unknown rows", len(c.Missing), len(c.Aborted), len(c.Repeated), len(c.Unknown))
	case c.Ran == 0:
		c.NotScored = "every row was skipped"
	case p.Made >= firstResult:
		c.NotScored = "the plan is newer than the first result"
	case (result == "success") != (unrecovered == 0):
		c.NotScored = fmt.Sprintf("the job's result is %s and %d rows failed", result, unrecovered)
	}
	return c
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
	if c.NotScored != "" {
		fmt.Fprintf(&b, "Not scored: %s.\n", c.NotScored)
		return b.String()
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
