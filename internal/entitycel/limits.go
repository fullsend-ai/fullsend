package entitycel

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
)

// Resource envelope of one entity-source predicate evaluation. Every input
// (entity, event, predicate) and every phase (binding, compilation and
// program construction, evaluation) is bounded, so a hostile or merely huge
// entity, event, or predicate costs at most a fixed amount of memory and
// time. The values sit far above what a realistic forge entity or harness
// trigger needs, and far below what would let one evaluation degrade a
// dispatcher or poller that evaluates many candidates.
//
// Exceeding a limit never produces a definite result:
//
//   - collections and strings over their bound are kept as unresolved data
//     (a partial list, or a CEL unknown), exactly as a producer page limit or
//     size bound leaves them (normalized-entity v1, "Partial collections" and
//     "Filtered text"), so they cannot read as empty, complete, or false;
//   - any other entity bound, an exhausted work or time budget, or
//     cancellation returns an error with [Unknown]; the entity and budget
//     limits wrap [ErrLimitExceeded];
//   - an invalid or oversized event returns an error wrapping
//     [ErrInvalidEvent];
//   - a predicate over its bounds fails to compile.
//
// The values are documented in the normalized-entity v1 specification
// ("CEL binding resource limits"); keep the two in sync.
const (
	// maxPredicateCodePoints bounds the predicate source. Harness triggers
	// are a few hundred characters; 16 Ki code points leaves room for long
	// generated predicates while keeping parsing cheap.
	maxPredicateCodePoints = 16 * 1024
	// maxPredicateDepth bounds parser recursion, so a deeply nested
	// predicate cannot exhaust the parser's or checker's stack. Realistic
	// predicates nest well under 20 levels.
	maxPredicateDepth = 100
	// maxPredicateNodes bounds the compiled AST, including nodes created by
	// macro expansion. cel-go's compilation cannot be interrupted and its
	// type checking grows faster than linearly with the number of
	// comprehensions, so this bound is what limits compilation time: an
	// adversarial predicate at the bound (nested comprehensions) compiles in
	// about two seconds, while realistic predicates have a few hundred nodes.
	maxPredicateNodes = 10_000

	// maxEntityDepth bounds the attribute-path depth of a bound value. The
	// normalized-entity model nests under 10 levels (entity, collection,
	// member, nested collection, member, extension value...).
	maxEntityDepth = 32
	// maxEntityValues bounds the number of values (maps, lists, scalars)
	// bound for one entity, about 50 MB of CEL values. Exceeding it is an
	// error: unlike a collection, an arbitrary map cannot be truncated
	// without changing its meaning.
	maxEntityValues = 500_000
	// maxCollectionMembers bounds the known members bound from one
	// collection. It covers every member a GitHub, GitLab, or Jira read
	// can return for one collection (GitHub caps a pull request's files at
	// 3000) and the default acquisition read budget. Members beyond it are
	// dropped and the collection binds as partial.
	maxCollectionMembers = 5000
	// maxEntityMembers bounds the known members bound across all of an
	// entity's collections, including nested ones (thread comment IDs, check
	// annotations and log lines). Members beyond it are dropped and their
	// collections bind as partial.
	maxEntityMembers = 20_000
	// maxStringBytes bounds one bound string. It is four times the largest
	// forge comment body (65 536 characters of up to four UTF-8 bytes). A
	// longer string binds as a CEL unknown at its path, as a text field
	// beyond its size bound does.
	maxStringBytes = 1 << 20
	// maxEntityStringBytes bounds the string bytes bound across the entity.
	// Strings beyond it bind as unknown. Map keys also count against it and,
	// because a key cannot be unknown, a key over either string bound is an
	// error.
	maxEntityStringBytes = 16 << 20

	// maxEventBytes bounds the JSON encoding of a Normalized Event v1 value.
	// An event carries one comment body or review plus fixed metadata and a
	// label list; 512 KiB is twice the largest comment body.
	maxEventBytes = 512 << 10

	// workCheckInterval is how many units of binding or operator work run
	// between checks of the evaluation context.
	workCheckInterval = 256
)

// maxOperatorWork bounds the work, in member comparisons and copies, that
// the unknown-preserving ==, !=, in, and + operators may do in one
// evaluation, inside or outside comprehensions. One unit costs well under a
// microsecond, so the bound is reached within a few seconds at most, and
// long before that for any realistic predicate. A variable so tests can
// shrink it.
var maxOperatorWork int64 = 10_000_000

// evalTimeout bounds the wall-clock time of one Evaluate call: binding,
// compilation, program construction, and evaluation. It is far above any
// realistic entity-source predicate. A variable so tests can shrink it.
//
// A cel.CostLimit is not used: cel-go's runtime cost tracker assumes every
// Sizer reports a concrete integer size, which a partial list (whose size is
// unknown) deliberately does not. [maxOperatorWork] and the timeout bound
// the work instead.
var evalTimeout = 5 * time.Second

// ErrLimitExceeded wraps an evaluation stopped by its resource envelope: an
// entity over its value-count, depth, or map-key bound, or an exhausted
// operator-work or time budget. It is never a predicate result: the
// predicate's value over the input is unresolved.
var ErrLimitExceeded = errors.New("entitycel: resource limit exceeded")

// ErrInvalidEvent wraps an event that is not a valid Normalized Event v1
// value or whose encoding exceeds the event size bound.
var ErrInvalidEvent = errors.New("entitycel: invalid event")

// work is the budget of one evaluation. It is shared by binding, the partial
// lists the binding creates, and the operator overrides, so none of them can
// run unbounded or past cancellation.
type work struct {
	ctx context.Context
	// ops is the remaining operator work.
	ops int64
	// sinceCheck counts work units since the context was last checked.
	sinceCheck int
	// values, members, and stringBytes count what the binding has bound.
	values      int
	members     int
	stringBytes int
	// err is set once the budget is exhausted or the context is done; every
	// later charge fails.
	err error
}

func newWork(ctx context.Context) *work {
	return &work{ctx: ctx, ops: maxOperatorWork}
}

// tick records n units of work and checks the context every
// [workCheckInterval] units. It reports false once w has stopped.
func (w *work) tick(n int) bool {
	if w.err != nil {
		return false
	}
	w.sinceCheck += n
	if w.sinceCheck >= workCheckInterval {
		w.sinceCheck = 0
		if err := w.ctx.Err(); err != nil {
			w.err = err
			return false
		}
	}
	return true
}

// charge records n units of operator work. It reports false once the
// operator budget is exhausted or the context is done.
func (w *work) charge(n int) bool {
	if !w.tick(n) {
		return false
	}
	w.ops -= int64(n)
	if w.ops < 0 {
		w.err = fmt.Errorf("%w: CEL operators exceeded %d units of work", ErrLimitExceeded, maxOperatorWork)
		return false
	}
	return true
}

// stopped returns the CEL error value for a stopped budget.
func (w *work) stopped() ref.Val {
	return types.WrapErr(w.err)
}

// stopErr returns why an evaluation running under parent must stop, or nil:
// the caller's cancellation, the evaluation time budget, or the budget error.
func (w *work) stopErr(parent context.Context) error {
	if err := parent.Err(); err != nil {
		return err
	}
	if w.ctx.Err() != nil {
		return fmt.Errorf("%w: evaluation exceeded its %s time budget", ErrLimitExceeded, evalTimeout)
	}
	return w.err
}
