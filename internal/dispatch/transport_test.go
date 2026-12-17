package dispatch

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"strings"
	"testing"
)

// The bound helpers moved into this package from internal/poll, whose
// cross-package tests (dispatch_test.go, dispatch_normalized_test.go) still
// pin them from outside. Per-package Go coverage does not attribute
// cross-package test runs to this package's lines, so these in-package
// tests mirror the load-bearing arms here: the fitting and nil cases, the
// byte-cap cut, the kept==0 arm, the control-label keep with its dedupe,
// and LogBoundTransportLabels' warning.

func TestBoundTransportLabels_FittingAndNil(t *testing.T) {
	if got := BoundTransportLabels(nil); got != nil {
		t.Errorf("BoundTransportLabels(nil) = %v, want nil", got)
	}
	small := []string{"ready-to-code", "needs-triage"}
	if got := BoundTransportLabels(small); !slices.Equal(got, small) {
		t.Errorf("BoundTransportLabels(fitting) = %v, want it unchanged", got)
	}
}

func TestBoundTransportLabels_CutsAtJSONByteBound(t *testing.T) {
	// Twenty-four forty-character pad labels overflow the 1024-byte JSON
	// bound (2 + 24*42 + 23 = 1033 bytes with quotes and commas).
	pad := strings.Repeat("p", 40)
	labels := make([]string, 24)
	for i := range labels {
		labels[i] = pad
	}
	got := BoundTransportLabels(labels)
	if len(got) == 0 || len(got) == len(labels) {
		t.Fatalf("BoundTransportLabels(over-bound) kept %d of %d labels, want a strict prefix", len(got), len(labels))
	}
	if !slices.Equal(got, labels[:len(got)]) {
		t.Errorf("BoundTransportLabels(over-bound) = %v, want a prefix of the input", got)
	}
	enc, err := json.Marshal(got)
	if err != nil || len(enc) > TransportLabelsLimit {
		t.Errorf("bounded labels are %d JSON bytes (err %v), want at most %d", len(enc), err, TransportLabelsLimit)
	}
}

func TestBoundTransportLabels_SingleOverBoundLabelDropsAll(t *testing.T) {
	got := BoundTransportLabels([]string{strings.Repeat("x", 1500)})
	if got == nil || len(got) != 0 {
		t.Errorf("BoundTransportLabels(single over-bound label) = %v (len %d), want an empty non-nil slice", got, len(got))
	}
}

func TestBoundTransportLabels_KeepsControlLabelsPastBound(t *testing.T) {
	pad := strings.Repeat("p", 40)
	labels := make([]string, 0, 26)
	for i := 0; i < 24; i++ {
		labels = append(labels, pad)
	}
	labels = append(labels, "fullsend-fix", "fullsend-no-fix", SkipRetroLabel)

	bounded := BoundTransportLabels(labels)
	if !slices.Contains(bounded, SkipRetroLabel) {
		t.Fatalf("bounded labels lost %q past the byte cap", SkipRetroLabel)
	}
	if !slices.Contains(bounded, "fullsend-no-fix") || !slices.Contains(bounded, "fullsend-fix") {
		t.Fatalf("bounded labels = %v, want both control labels kept past the byte cap", bounded)
	}
	if enc, err := json.Marshal(bounded); err != nil || len(enc) > TransportLabelsLimit {
		t.Errorf("bounded labels with controls are %d JSON bytes (err %v), want at most %d", len(enc), err, TransportLabelsLimit)
	}
	// The original slice is untouched: the keep builds a new slice rather
	// than mutating the caller's backing array.
	if !slices.Equal(labels[len(labels)-3:], []string{"fullsend-fix", "fullsend-no-fix", SkipRetroLabel}) {
		t.Errorf("input labels mutated: %v", labels)
	}

	// A control label already inside the kept prefix is not appended
	// again when it also appears past the cut.
	mixed := append([]string{"fullsend-fix"}, labels...)
	bounded = BoundTransportLabels(mixed)
	var fixes int
	for _, label := range bounded {
		if label == "fullsend-fix" {
			fixes++
		}
	}
	if fixes != 1 {
		t.Errorf("bounded labels contain %d copies of fullsend-fix, want the single kept one", fixes)
	}
	if !slices.Contains(bounded, "fullsend-no-fix") {
		t.Errorf("bounded labels = %v, want fullsend-no-fix kept past the cut", bounded)
	}
}

func TestIsControlLabel_ExactFiniteSet(t *testing.T) {
	want := []string{"fullsend-no-fix", "fs:fix:no-fix", "fullsend-fix", "fs:fix:opt-in", "skip-triage", "fs:triage:skip", "fs:retro:skip"}
	got := ControlLabels()
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("ControlLabels() = %q, want %q", got, want)
	}
	for _, label := range want {
		if !IsControlLabel(label) {
			t.Errorf("IsControlLabel(%q) = false", label)
		}
	}
	for _, label := range []string{"", "FS:FIX:NO-FIX", "fs:fix:no-fix ", "fs:fix:no-fix/extra", "fs:other:stop", "fs:fix:budget/1", "fs:code:ready"} {
		if IsControlLabel(label) {
			t.Errorf("IsControlLabel(%q) = true, want exact closed-set membership", label)
		}
	}
}

func TestFixBudgetLabelValue(t *testing.T) {
	for _, prefix := range []string{"fullsend-fix-budget/", "fs:fix:budget/"} {
		for _, tc := range []struct {
			value string
			want  int
		}{
			{"1", 1}, {"3", 3}, {"123456789", 123456789}, {"999999999", 999999999},
			{"", 0}, {"0", 0}, {"01", 0}, {"1000000000", 0}, {"-1", 0}, {"+1", 0},
			{" 1", 0}, {"1 ", 0}, {"1\n", 0}, {"1/2", 0}, {"1a", 0}, {"١", 0},
		} {
			t.Run(prefix+tc.value, func(t *testing.T) {
				if got := fixBudgetLabelValue(prefix + tc.value); got != tc.want {
					t.Errorf("fixBudgetLabelValue(%q) = %d, want %d", prefix+tc.value, got, tc.want)
				}
			})
		}
	}
	for _, label := range []string{"", "FS:FIX:BUDGET/1", "fs:other:budget/1", "fullsend-fix-budget/1/extra"} {
		if got := fixBudgetLabelValue(label); got != 0 {
			t.Errorf("fixBudgetLabelValue(%q) = %d, want invalid", label, got)
		}
	}
}

func TestBoundTransportLabels_PreservesFittingListExactly(t *testing.T) {
	labels := []string{"fs:fix:budget/9", "fullsend-fix-budget/2", "fs:fix:budget/2", "FS:FIX:NO-FIX", "fs:fix:no-fix", "fs:fix:no-fix", "fs:unknown:value", ""}
	want := slices.Clone(labels)
	got := BoundTransportLabels(labels)
	if !slices.Equal(got, want) || &got[0] != &labels[0] {
		t.Errorf("fitting list changed: got %v, want original slice %v", got, want)
	}
	empty := []string{}
	if got := BoundTransportLabels(empty); got == nil || len(got) != 0 {
		t.Errorf("empty list = %v, want non-nil empty list", got)
	}
}

func TestBoundTransportLabels_ReservesControlsAndMinimumBudget(t *testing.T) {
	controls := []string{"fullsend-no-fix", "fs:fix:no-fix", "fullsend-fix", "fs:fix:opt-in", "skip-triage", "fs:triage:skip"}
	for _, minimum := range []string{"fullsend-fix-budget/1", "fs:fix:budget/1"} {
		t.Run(minimum, func(t *testing.T) {
			labels := []string{"fs:fix:budget/999999999", "fullsend-fix-budget/7", "fs:fix:budget/0", "fs:fix:budget/01"}
			for i := 0; i < 2000; i++ {
				labels = append(labels, fmt.Sprintf("fs:custom:label/%04d-%s", i, strings.Repeat("<&", 20)))
			}
			labels = append(labels, controls...)
			labels = append(labels, minimum)
			labels = append(labels, controls...)
			wantInput := slices.Clone(labels)
			got := BoundTransportLabels(labels)
			for _, control := range append(slices.Clone(controls), minimum) {
				count := 0
				for _, label := range got {
					if label == control {
						count++
					}
				}
				if count != 1 {
					t.Errorf("kept %d copies of required control %q, want one", count, control)
				}
			}
			enc, err := json.Marshal(got)
			if err != nil || len(enc) > TransportLabelsLimit {
				t.Fatalf("overflow representation is %d bytes, err %v, want <= %d", len(enc), err, TransportLabelsLimit)
			}
			if !slices.Equal(labels, wantInput) {
				t.Error("input labels mutated")
			}
			// Retained entries keep their exact spelling and relative order.
			cursor := 0
			for _, label := range got {
				index := slices.Index(labels[cursor:], label)
				if index < 0 {
					t.Fatalf("label %q was invented or reordered", label)
				}
				cursor += index + 1
			}
		})
	}
}

func TestBoundTransportLabels_RetainsOtherBudgetsWhenTheyFit(t *testing.T) {
	labels := []string{strings.Repeat("<", 1500), "fullsend-fix-budget/3", "fs:fix:budget/3", "fs:fix:budget/9", "fullsend-fix-budget/1", "fs:fix:budget/1"}
	got := BoundTransportLabels(labels)
	if !slices.Equal(got, labels[1:]) {
		t.Errorf("bounded labels = %v, want all fitting budgets %v", got, labels[1:])
	}
}

func TestBoundTransportLabels_ManyBudgetsRemainBounded(t *testing.T) {
	labels := []string{"fs:fix:no-fix", "fullsend-no-fix"}
	for i := 2; i <= 2000; i++ {
		labels = append(labels, fmt.Sprintf("fs:fix:budget/%d", i))
	}
	labels = append(labels, "fullsend-fix-budget/1")
	got := BoundTransportLabels(labels)
	for _, required := range []string{"fs:fix:no-fix", "fullsend-no-fix", "fullsend-fix-budget/1"} {
		if !slices.Contains(got, required) {
			t.Errorf("required control %q was lost", required)
		}
	}
	encoded, err := json.Marshal(got)
	if err != nil || len(encoded) > TransportLabelsLimit {
		t.Errorf("many budgets occupy %d bytes, err %v, want <= %d", len(encoded), err, TransportLabelsLimit)
	}
}

func TestLogBoundTransportLabels_WarnsOnDrop(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(nil) })

	fitting := []string{"ready-to-code"}
	if got := LogBoundTransportLabels("test fitting", fitting); !slices.Equal(got, fitting) {
		t.Errorf("LogBoundTransportLabels(fitting) = %v, want it unchanged", got)
	}
	if buf.Len() != 0 {
		t.Errorf("LogBoundTransportLabels(fitting) logged %q, want nothing", buf.String())
	}

	pad := strings.Repeat("p", 40)
	over := make([]string, 30)
	for i := range over {
		over[i] = pad
	}
	got := LogBoundTransportLabels("test over-bound", over)
	if len(got) >= len(over) {
		t.Fatalf("LogBoundTransportLabels(over-bound) kept %d of %d labels, want a cut", len(got), len(over))
	}
	if msg := buf.String(); !strings.Contains(msg, "WARNING: test over-bound") || !strings.Contains(msg, "labels cut to the transport bound") {
		t.Errorf("LogBoundTransportLabels(over-bound) logged %q, want the one-line cut warning", msg)
	}
}

// TestControlReservationFitsTransportLimit derives BoundTransportLabels'
// worst-case reservation from the actual control strings instead of trusting
// the 145-byte figure in its doc comment. The reservation is unconditional:
// the first selection loop adds every control label without a cap check, so
// if the control set ever grew past TransportLabelsLimit the bound would
// return a list over the cap, failing open exactly where it matters.
func TestControlReservationFitsTransportLimit(t *testing.T) {
	size := 1 // brackets minus the last comma, matching BoundTransportLabels
	for _, label := range ControlLabels() {
		enc, err := json.Marshal(label)
		if err != nil {
			t.Fatalf("marshal %q: %v", label, err)
		}
		size += len(enc) + 1
	}

	// The reservation also holds one budget label: the longest valid
	// spelling is the legacy prefix with the maximum nine digits.
	longestBudget := "fullsend-fix-budget/" + strings.Repeat("9", 9)
	if fixBudgetLabelValue(longestBudget) == 0 {
		t.Fatalf("%q should parse as a valid budget", longestBudget)
	}
	enc, err := json.Marshal(longestBudget)
	if err != nil {
		t.Fatalf("marshal %q: %v", longestBudget, err)
	}
	size += len(enc) + 1

	if size > TransportLabelsLimit {
		t.Fatalf("control reservation is %d bytes, over TransportLabelsLimit %d: "+
			"BoundTransportLabels would return a list past the cap", size, TransportLabelsLimit)
	}
	if size != 145 {
		t.Errorf("control reservation is %d bytes; BoundTransportLabels' doc comment says 145. "+
			"Update the comment (and check the bound still holds) when the control set changes.", size)
	}
}

// TestControlLabelsMatchesIsControlLabel keeps the enumerable set and the
// predicate in lockstep, so a control label added to one but not the other
// cannot escape the reservation sizing above.
func TestControlLabelsMatchesIsControlLabel(t *testing.T) {
	for _, label := range ControlLabels() {
		if !IsControlLabel(label) {
			t.Errorf("IsControlLabel(%q) = false, want true", label)
		}
	}
	for _, label := range []string{"", "fs:fix:budget/1", "fs:unknown:future", "ready-to-code", "FULLSEND-NO-FIX"} {
		if IsControlLabel(label) {
			t.Errorf("IsControlLabel(%q) = true, want false", label)
		}
	}
}
