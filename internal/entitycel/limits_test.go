package entitycel

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/cel-go/common/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	ne "github.com/fullsend-ai/fullsend/internal/normentity"
	"github.com/fullsend-ai/fullsend/internal/normevent"
)

// labelsN returns n distinct labels l0..l(n-1).
func labelsN(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("l%d", i)
	}
	return out
}

// withLabels sets complete labels l0..l(n-1).
func withLabels(n int) func(*ne.Entity) {
	return func(e *ne.Entity) {
		e.Labels = ne.List[string]{Known: labelsN(n), Coverage: complete()}
	}
}

// withProperties adds n extension properties with string values.
func withProperties(n int) func(*ne.Entity) {
	return func(e *ne.Entity) {
		props := make(map[string]ne.ExtensionEntry, n)
		for i := range n {
			s := "v"
			props[fmt.Sprintf("p%d", i)] = ne.ExtensionEntry{
				SourceKey: "k",
				Value:     ne.Known(ne.ExtensionValue{Atom: &ne.ExtensionAtom{String: &s}}),
			}
		}
		e.Extensions = &ne.Extensions{Properties: props}
	}
}

// evalMutated evaluates expr over a mutated work item. The evaluation time
// budget is relaxed so that large inputs hit the bound under test, not the
// timeout, even under the race detector on a loaded machine.
func evalMutated(t *testing.T, mutate func(*ne.Entity), expr string) (Result, error) {
	t.Helper()
	old := evalTimeout
	evalTimeout = time.Minute
	defer func() { evalTimeout = old }()
	e := workItem(t)
	if mutate != nil {
		mutate(e)
	}
	return Evaluate(context.Background(), expr, e, nil)
}

func TestCollectionOverMemberBoundStaysUnknown(t *testing.T) {
	over := withLabels(maxCollectionMembers + 1)
	tests := []struct {
		name   string
		mutate func(*ne.Entity)
		expr   string
		want   Result
	}{
		{name: "at the bound, complete absence is provable", mutate: withLabels(maxCollectionMembers), expr: `!("missing" in entity.labels)`, want: True},
		{name: "at the bound, size is known", mutate: withLabels(maxCollectionMembers), expr: fmt.Sprintf(`size(entity.labels) == %d`, maxCollectionMembers), want: True},
		{name: "over the bound, absence is unknown", mutate: over, expr: `!("missing" in entity.labels)`, want: Unknown},
		{name: "over the bound, membership of a missing member is unknown", mutate: over, expr: `"missing" in entity.labels`, want: Unknown},
		{name: "over the bound, size is unknown", mutate: over, expr: `size(entity.labels) > 0`, want: Unknown},
		{name: "over the bound, not equal to empty", mutate: over, expr: `entity.labels == []`, want: False},
		{name: "over the bound, kept member is a witness", mutate: over, expr: `"l0" in entity.labels`, want: True},
		{name: "over the bound, dropped member is unknown", mutate: over, expr: fmt.Sprintf(`"l%d" in entity.labels`, maxCollectionMembers), want: Unknown},
		{name: "over the bound, all is unknown", mutate: over, expr: `entity.labels.all(l, l.startsWith("l"))`, want: Unknown},
		{name: "over the bound, exists over kept members", mutate: over, expr: `entity.labels.exists(l, l == "l1")`, want: True},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := evalMutated(t, tt.mutate, tt.expr)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestEntityMemberBoundTruncatesLaterCollections(t *testing.T) {
	// Five threads of maxCollectionMembers comment IDs exceed the aggregate
	// member bound; the fourth is truncated and the fifth keeps no member.
	mutate := func(e *ne.Entity) {
		threads := make([]ne.Thread, 5)
		for i := range threads {
			threads[i] = ne.Thread{
				ID:         fmt.Sprintf("t%d", i),
				CreatedAt:  "2026-01-02T03:04:05.000000000Z",
				CommentIDs: ne.List[string]{Known: labelsN(maxCollectionMembers), Coverage: complete()},
			}
		}
		e.Threads = ne.List[ne.Thread]{Known: threads, Coverage: complete()}
	}
	require.Greater(t, 5*maxCollectionMembers, maxEntityMembers)

	full := fmt.Sprintf(`size(t.comment_ids) == %d`, maxCollectionMembers)
	for expr, want := range map[string]Result{
		`entity.threads.exists(t, ` + full + `)`:     True,
		`entity.threads.all(t, ` + full + `)`:        Unknown,
		`!("l0" in entity.threads[4].comment_ids)`:   Unknown,
		`"missing" in entity.threads[0].comment_ids`: False,
		`"missing" in entity.threads[3].comment_ids`: Unknown,
		`size(entity.threads) == 5`:                  True,
	} {
		t.Run(expr, func(t *testing.T) {
			got, err := evalMutated(t, mutate, expr)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

func TestStringOverBoundIsUnknown(t *testing.T) {
	big := strings.Repeat("a", maxStringBytes+1)
	got, err := evalMutated(t, func(e *ne.Entity) { e.Title = ne.Known(big) }, `entity.title == "x"`)
	require.NoError(t, err)
	assert.Equal(t, Unknown, got, "an oversized string is unresolved, not unequal")

	got, err = evalMutated(t, func(e *ne.Entity) { e.Title = ne.Known(big) }, `has(entity.title) && entity.state == "open"`)
	require.NoError(t, err)
	assert.Equal(t, Unknown, got, "presence of an oversized field is not decided either")

	atBound := strings.Repeat("a", maxStringBytes)
	got, err = evalMutated(t, func(e *ne.Entity) { e.Title = ne.Known(atBound) }, `size(entity.title) == 1048576`)
	require.NoError(t, err)
	assert.Equal(t, True, got)
}

func TestEntityStringBytesBound(t *testing.T) {
	s := strings.Repeat("a", maxStringBytes)
	n := maxEntityStringBytes/maxStringBytes + 1
	labels := make([]string, n)
	for i := range labels {
		labels[i] = s
	}
	mutate := func(e *ne.Entity) { e.Labels = ne.List[string]{Known: labels, Coverage: complete()} }

	got, err := evalMutated(t, mutate, `size(entity.labels[0]) == 1048576`)
	require.NoError(t, err)
	assert.Equal(t, True, got, "strings within the aggregate bound stay concrete")

	got, err = evalMutated(t, mutate, fmt.Sprintf(`entity.labels[%d] == ""`, n-1))
	require.NoError(t, err)
	assert.Equal(t, Unknown, got, "a string past the aggregate bound is unresolved")

	got, err = evalMutated(t, mutate, `!("" in entity.labels)`)
	require.NoError(t, err)
	assert.Equal(t, Unknown, got, "absence cannot be proven over an unresolved member")
}

func TestEntityOverValueBoundIsError(t *testing.T) {
	got, err := evalMutated(t, withProperties(maxEntityValues/3), `entity.state == "open"`)
	require.ErrorIs(t, err, ErrLimitExceeded)
	assert.NotErrorIs(t, err, ErrMalformedEntity)
	assert.Contains(t, err.Error(), "values")
	assert.Equal(t, Unknown, got)

	got, err = evalMutated(t, withProperties(10), `entity.state == "open"`)
	require.NoError(t, err)
	assert.Equal(t, True, got)
}

func TestEntityOverlongMapKeyIsError(t *testing.T) {
	key := strings.Repeat("k", maxStringBytes+1)
	got, err := evalMutated(t, func(e *ne.Entity) {
		e.Extensions = &ne.Extensions{Properties: map[string]ne.ExtensionEntry{key: {SourceKey: "k"}}}
	}, `entity.state == "open"`)
	require.ErrorIs(t, err, ErrLimitExceeded)
	assert.Equal(t, Unknown, got)
}

func TestEntityDepthBound(t *testing.T) {
	w := newWork(context.Background())
	path := make([]any, maxEntityDepth+1)
	for i := range path {
		path[i] = "x"
	}
	err := w.admitValue(path)
	require.ErrorIs(t, err, ErrLimitExceeded)
	assert.Contains(t, err.Error(), "nesting")
	require.NoError(t, w.admitValue(path[:maxEntityDepth]))
}

func TestEventBoundary(t *testing.T) {
	require.NoError(t, CheckEvent(nil), "an eventless evaluation is valid")
	require.NoError(t, CheckEvent(newCommentEvent()))

	invalid := newCommentEvent()
	invalid.State.Labels = nil
	require.ErrorIs(t, CheckEvent(invalid), ErrInvalidEvent)

	oversized := newCommentEvent()
	oversized.Transition.Comment.Body = strings.Repeat("a", maxEventBytes)
	err := CheckEvent(oversized)
	require.ErrorIs(t, err, ErrInvalidEvent)
	assert.Contains(t, err.Error(), "bytes")

	manyLabels := newCommentEvent()
	manyLabels.State.Labels = labelsN(maxEventBytes / 4)
	require.ErrorIs(t, CheckEvent(manyLabels), ErrInvalidEvent)

	for name, ev := range map[string]*normevent.Event{"invalid": invalid, "oversized": oversized} {
		t.Run(name, func(t *testing.T) {
			got, err := Evaluate(context.Background(), `event == null || true`, workItem(t), ev)
			require.ErrorIs(t, err, ErrInvalidEvent)
			assert.Equal(t, Unknown, got, "a rejected event never yields a definite result")
		})
	}
}

func TestPredicateBounds(t *testing.T) {
	long := `entity.title == "` + strings.Repeat("a", maxPredicateCodePoints) + `"`
	require.Error(t, Validate(long), "source over the code point bound")

	deep := strings.Repeat("(", maxPredicateDepth+1) + "true" + strings.Repeat(")", maxPredicateDepth+1)
	require.Error(t, Validate(deep), "nesting over the parser depth bound")

	// Each nested comprehension stays within maxMacroOperandNodes, but
	// together their expansions exceed the compiled AST bound.
	one := nestedMaps(6)
	require.NoError(t, Validate(one+" && "+one), "a few nested comprehensions stay valid")
	many := strings.Repeat(one+" && ", 15) + one
	require.Less(t, len(many), maxPredicateCodePoints)
	err := Validate(many)
	require.Error(t, err, "compiled AST over the node bound")
	assert.Contains(t, err.Error(), fmt.Sprintf("limit of %d", maxPredicateNodes))

	got, err := Evaluate(context.Background(), many, workItem(t), nil)
	require.Error(t, err)
	assert.Equal(t, Unknown, got)
}

// shrinkWork lowers the operator work budget for one test.
func shrinkWork(t *testing.T, n int64) {
	t.Helper()
	old := maxOperatorWork
	maxOperatorWork = n
	t.Cleanup(func() { maxOperatorWork = old })
}

func TestOperatorWorkBudgetOutsideComprehensions(t *testing.T) {
	shrinkWork(t, 1000)
	for _, expr := range []string{
		`entity.labels == entity.labels`,
		`entity.labels != entity.labels`,
		`"missing" in entity.labels`,
		`size(entity.labels + entity.labels) > 0`,
		`size(["x"] + entity.labels) > 0`,
		// CEL's || absorbs an error operand into true; the exhausted budget
		// must still win.
		`entity.labels == entity.labels || true`,
		`"missing" in entity.labels || entity.state == "open"`,
		`!(entity.labels != entity.labels) && false`,
	} {
		t.Run(expr, func(t *testing.T) {
			got, err := evalMutated(t, withLabels(2000), expr)
			require.ErrorIs(t, err, ErrLimitExceeded)
			assert.Equal(t, Unknown, got)
		})
	}

	got, err := evalMutated(t, withLabels(10), `"l1" in entity.labels`)
	require.NoError(t, err, "small work fits the budget")
	assert.Equal(t, True, got)
}

func TestOperatorWorkBudgetOverPartialData(t *testing.T) {
	shrinkWork(t, 1000)
	partialBig := func(e *ne.Entity) {
		e.Labels = ne.List[string]{Known: labelsN(2000), Coverage: partial()}
	}
	for _, expr := range []string{
		`"missing" in entity.labels`,
		`size(entity.labels + entity.labels) > 0`,
		`entity.labels + ["x"] == ["x"]`,
		`[entity.labels] == [["x"] + entity.labels]`,
		`entity.labels.exists(l, l == "missing")`,
	} {
		t.Run(expr, func(t *testing.T) {
			got, err := evalMutated(t, partialBig, expr)
			require.ErrorIs(t, err, ErrLimitExceeded)
			assert.Equal(t, Unknown, got)
		})
	}
}

func TestOperatorWorkBudgetInsideComprehensions(t *testing.T) {
	shrinkWork(t, 100_000)
	got, err := evalMutated(t, withLabels(1000), `entity.labels.all(a, a in entity.labels)`)
	require.ErrorIs(t, err, ErrLimitExceeded, "quadratic membership exceeds the operator budget")
	assert.Equal(t, Unknown, got)
}

func TestPartialListMethodsAreCharged(t *testing.T) {
	shrinkWork(t, 10)
	w := newWork(context.Background())
	p := w.newPartialList([]any{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l"}, unknownAt([]any{"labels"}))
	assert.True(t, types.IsError(p.Contains(types.String("missing"))))
	require.ErrorIs(t, w.err, ErrLimitExceeded)
	assert.True(t, types.IsError(p.Equal(p)), "a stopped budget stops every later operation")
	assert.True(t, types.IsError(mergeFold(p, types.True, types.False)))
}

func TestOperatorsStopOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	w := newWork(ctx)
	l := types.NewStringList(types.DefaultTypeAdapter, labelsN(2*workCheckInterval))
	require.Equal(t, types.True, w.equal(l, l))
	cancel()
	assert.True(t, types.IsError(w.equal(l, l)))
	require.ErrorIs(t, w.err, context.Canceled)
	assert.True(t, types.IsError(w.in(types.String("x"), l)))
	assert.True(t, types.IsError(w.add(l, l)))
}

func TestBindStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e := workItem(t)
	withLabels(2 * workCheckInterval)(e)
	_, err := bind(newWork(ctx), e)
	require.ErrorIs(t, err, context.Canceled)
}

// cancelAfterEntry is a context whose Err reports nil only for the first
// call, so Evaluate's entry check passes and cancellation arrives later.
type cancelAfterEntry struct {
	context.Context
	calls atomic.Int32
	done  chan struct{}
}

func newCancelAfterEntry() *cancelAfterEntry {
	c := &cancelAfterEntry{Context: context.Background(), done: make(chan struct{})}
	close(c.done)
	return c
}

func (c *cancelAfterEntry) Done() <-chan struct{} { return c.done }

func (c *cancelAfterEntry) Err() error {
	if c.calls.Add(1) == 1 {
		return nil
	}
	return context.Canceled
}

func TestEvaluateCancelledDuringBinding(t *testing.T) {
	e := workItem(t)
	withLabels(2 * workCheckInterval)(e)
	// The predicate has no comprehension and absorbs errors; only the
	// binding and phase checks can stop it.
	got, err := Evaluate(newCancelAfterEntry(), `true`, e, nil)
	require.ErrorIs(t, err, context.Canceled)
	assert.NotErrorIs(t, err, ErrMalformedEntity)
	assert.Equal(t, Unknown, got)
}

// cancelAfterCalls is a context that is never Done but whose Err reports
// cancellation after n calls, as for a cancellation that arrives after the
// last in-evaluation check.
type cancelAfterCalls struct {
	context.Context
	calls atomic.Int32
	n     int32
}

func (c *cancelAfterCalls) Err() error {
	if c.calls.Add(1) > c.n {
		return context.Canceled
	}
	return nil
}

func TestEvaluateDiscardsResultAfterCancellation(t *testing.T) {
	// Evaluate checks the caller's context on entry, after binding, after
	// compilation, after program construction, and after evaluation. A
	// cancellation first observed at any of the later checks, including the
	// last one after a comprehension-free predicate ran to completion, must
	// discard the result.
	for n := int32(1); n <= 4; n++ {
		ctx := &cancelAfterCalls{Context: context.Background(), n: n}
		got, err := Evaluate(ctx, `entity.state == "open"`, workItem(t), nil)
		require.ErrorIs(t, err, context.Canceled, "n=%d", n)
		assert.Equal(t, Unknown, got, "n=%d: a result computed after cancellation is discarded", n)
	}
}

func TestEvaluateTimeoutIsLimitExceeded(t *testing.T) {
	l := intList(100)
	expr := fmt.Sprintf(`%[1]s.all(a, %[1]s.all(b, %[1]s.all(c, a + b + c >= 0)))`, l)
	old := evalTimeout
	evalTimeout = 1
	t.Cleanup(func() { evalTimeout = old })
	got, err := Evaluate(context.Background(), expr, workItem(t), nil)
	require.ErrorIs(t, err, ErrLimitExceeded)
	assert.NotErrorIs(t, err, context.DeadlineExceeded, "the time budget is not the caller's deadline")
	assert.Equal(t, Unknown, got)
}
