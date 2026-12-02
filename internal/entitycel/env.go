package entitycel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common"
	"github.com/google/cel-go/common/ast"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/cel-go/parser"

	"github.com/fullsend-ai/fullsend/internal/normentity"
	"github.com/fullsend-ai/fullsend/internal/normevent"
)

// interruptCheckFrequency is how many comprehension iterations run between
// checks of the evaluation context for cancellation.
const interruptCheckFrequency = 100

// Result is the three-valued result of an entity-source predicate. The zero
// value is Unknown so an unset result never reads as a definite answer.
type Result int

// Predicate results.
const (
	// Unknown: the evidence does not settle the predicate.
	Unknown Result = iota
	// False: every completion of the evidence makes the predicate false.
	False
	// True: every completion of the evidence makes the predicate true.
	True
)

func (r Result) String() string {
	switch r {
	case True:
		return "true"
	case False:
		return "false"
	}
	return "unknown"
}

// ErrMalformedEntity wraps a failure to bind the entity, such as an invalid
// coverage status. It is a data problem, distinct from a predicate that
// fails to compile or evaluate.
var ErrMalformedEntity = errors.New("entitycel: malformed entity")

// Internal functions introduced by the comprehension macros. Their names are
// not valid CEL identifiers, so predicates cannot call them directly.
const (
	fnKnown = "@entitycel_known"
	fnMerge = "@entitycel_merge"
)

// NewEnv creates the CEL environment for entity-source predicates: root
// variables entity (required) and event (null when no event prompted the
// evaluation), both dyn.
//
// Its comprehension macros (all, exists, exists_one, existsOne, map, filter)
// evaluate the comprehension twice when the range is a partial list: over
// the known members only, and over the known members followed by the unknown
// remainder. The result is kept only when both agree; otherwise it is
// unknown. A remainder may hold no members or several, so neither pass alone
// may decide the result.
//
// The environment bounds the predicate's source size, parser nesting depth,
// and compiled AST size (including macro expansion), so a predicate over
// those bounds fails to compile.
func NewEnv() (*cel.Env, error) {
	t := cel.TypeParamType("T")
	return cel.NewEnv(
		cel.Variable(RootEntity, cel.DynType),
		cel.Variable(RootEvent, cel.DynType),
		cel.ParserExpressionSizeLimit(maxPredicateCodePoints),
		cel.ParserRecursionLimit(maxPredicateDepth),
		cel.ExpressionNodeLimit(maxPredicateNodes),
		cel.ClearMacros(),
		cel.Macros(
			parser.HasMacro,
			soundMacro(parser.AllMacro, parser.MakeAll),
			soundMacro(parser.ExistsMacro, parser.MakeExists),
			soundMacro(parser.ExistsOneMacro, parser.MakeExistsOne),
			soundMacro(parser.ExistsOneMacroNew, parser.MakeExistsOne),
			soundMacro(parser.MapMacro, parser.MakeMap),
			soundMacro(parser.MapFilterMacro, parser.MakeMap),
			soundMacro(parser.FilterMacro, parser.MakeFilter),
		),
		cel.Function(fnKnown,
			cel.Overload("entitycel_known_T", []*cel.Type{t}, t,
				cel.UnaryBinding(knownMembers))),
		cel.Function(fnMerge,
			cel.Overload("entitycel_merge_dyn_T_T", []*cel.Type{cel.DynType, t, t}, t,
				cel.FunctionBinding(mergeFold))),
	)
}

// maxMacroOperandNodes bounds the combined size, in AST nodes, of a
// comprehension macro's range and arguments. The expansion below copies the
// range into three places and the arguments into two, so chained or nested
// comprehensions would otherwise grow exponentially with nesting depth. The
// bound caps each expansion at a small constant multiple of this size, and
// therefore the compiled AST at a size linear in the number of macros.
const maxMacroOperandNodes = 5000

// exprSize returns the number of nodes in the expressions.
func exprSize(exprs ...ast.Expr) int {
	n := 0
	v := ast.NewExprVisitor(func(ast.Expr) { n++ })
	for _, e := range exprs {
		ast.PreOrderVisit(e, v)
	}
	return n
}

// soundMacro wraps a receiver comprehension macro so that
// range.m(args) expands to
// @entitycel_merge(range, m(@entitycel_known(range), args), m(range, args)).
// It rejects an expansion whose range and arguments together exceed
// [maxMacroOperandNodes].
func soundMacro(std parser.Macro, expand parser.MacroExpander) cel.Macro {
	return parser.NewReceiverMacro(std.Function(), std.ArgCount(),
		func(eh parser.ExprHelper, target ast.Expr, args []ast.Expr) (ast.Expr, *common.Error) {
			if exprSize(append([]ast.Expr{target}, args...)...) > maxMacroOperandNodes {
				return nil, eh.NewError(target.ID(), fmt.Sprintf(
					"%s() operands exceed %d expression nodes; simplify the predicate",
					std.Function(), maxMacroOperandNodes))
			}
			knownFold, err := expand(eh, eh.NewCall(fnKnown, eh.Copy(target)), copyExprs(eh, args))
			if err != nil {
				return nil, err
			}
			fullFold, err := expand(eh, eh.Copy(target), copyExprs(eh, args))
			if err != nil {
				return nil, err
			}
			return eh.NewCall(fnMerge, target, knownFold, fullFold), nil
		})
}

func copyExprs(eh parser.ExprHelper, exprs []ast.Expr) []ast.Expr {
	out := make([]ast.Expr, len(exprs))
	for i, e := range exprs {
		out[i] = eh.Copy(e)
	}
	return out
}

// knownMembers returns a partial list's known members as an ordinary list,
// and any other value unchanged.
func knownMembers(v ref.Val) ref.Val {
	if p, ok := v.(*partialList); ok {
		return p.knownList()
	}
	return v
}

// mergeFold keeps a comprehension result over a partial list only when the
// known-only and remainder passes agree. Unknown and error arguments never
// reach it: CEL returns them before calling a strict function. The
// comparison is charged to the partial list's evaluation budget.
func mergeFold(args ...ref.Val) ref.Val {
	if len(args) != 3 {
		return types.NewErr("no such overload")
	}
	p, ok := args[0].(*partialList)
	if !ok {
		return args[2]
	}
	switch eq := p.work.equal(args[1], args[2]); {
	case eq == types.True:
		return args[2]
	case p.work.err != nil:
		return p.work.stopped()
	}
	return p.remainder
}

// compile compiles a predicate and checks that it is a boolean.
func compile(env *cel.Env, expr string) (*cel.Ast, error) {
	if strings.TrimSpace(expr) == "" {
		return nil, fmt.Errorf("entity-source predicate is empty")
	}
	checked, issues := env.Compile(expr)
	if issues != nil && issues.Err() != nil {
		return nil, issues.Err()
	}
	if !checked.OutputType().IsExactType(types.BoolType) {
		return nil, fmt.Errorf("entity-source predicate must evaluate to bool, got %v", checked.OutputType())
	}
	return checked, nil
}

// Validate compiles an entity-source predicate and checks that it is a
// boolean. Unlike an event-only trigger, an empty predicate is invalid: an
// entity-source harness has no other routing rule.
func Validate(expr string) error {
	env, err := NewEnv()
	if err != nil {
		return fmt.Errorf("creating CEL env: %w", err)
	}
	_, err = compile(env, expr)
	return err
}

// CheckEvent validates a prompting event at the evaluator boundary: a nil
// event is valid (eventless evaluation); any other must be a valid
// Normalized Event v1 value whose JSON encoding fits the event size bound.
// The error wraps [ErrInvalidEvent].
func CheckEvent(event *normevent.Event) error {
	_, err := eventValue(event)
	return err
}

// eventValue returns the CEL value bound to the `event` root variable: CEL
// null for a nil event, otherwise the validated event in map form.
func eventValue(event *normevent.Event) (any, error) {
	if event == nil {
		return types.NullValue, nil
	}
	if err := event.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidEvent, err)
	}
	data, err := json.Marshal(event)
	if err != nil {
		return nil, fmt.Errorf("%w: encoding: %w", ErrInvalidEvent, err)
	}
	if len(data) > maxEventBytes {
		return nil, fmt.Errorf("%w: encoded event is %d bytes, over the %d-byte bound", ErrInvalidEvent, len(data), maxEventBytes)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("%w: decoding: %w", ErrInvalidEvent, err)
	}
	return m, nil
}

// Evaluate evaluates an entity-source predicate over the bound entity and an
// optional Normalized Event v1 event. A nil event binds `event` to CEL null,
// as for an eventless (scheduled or bound-run) evaluation.
//
// It returns True or False only when the known data settles the predicate,
// and Unknown when the result depends on unresolved fields or on members a
// partial collection may hold, including members dropped by the collection
// bounds.
//
// The whole call — binding, compilation, program construction, and
// evaluation — runs within the resource envelope documented in limits.go and
// under an internal wall-clock timeout, and stops when ctx is cancelled.
// The context and budgets are checked between phases, during binding, while
// comprehensions iterate, inside the unknown-preserving operators, and once
// more after evaluation, so a result computed after cancellation or budget
// exhaustion is discarded.
//
// An error is returned with Unknown and must never be read as false: a
// predicate that does not compile (including one over the predicate
// bounds), an invalid or oversized event (wrapping [ErrInvalidEvent]), a
// malformed entity (wrapping [ErrMalformedEntity]), an entity over its
// bounds or an exhausted work or time budget (wrapping [ErrLimitExceeded]),
// the caller's context error, or an evaluation error such as reading a field
// of a null event.
func Evaluate(ctx context.Context, expr string, entity *normentity.Entity, event *normevent.Event) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Unknown, err
	}
	evalCtx, cancel := context.WithTimeout(ctx, evalTimeout)
	defer cancel()
	w := newWork(evalCtx)

	ev, err := eventValue(event)
	if err != nil {
		return Unknown, err
	}
	bound, err := bind(w, entity)
	if stop := w.stopErr(ctx); stop != nil {
		return Unknown, stop
	}
	if err != nil {
		if errors.Is(err, ErrLimitExceeded) {
			return Unknown, err
		}
		return Unknown, fmt.Errorf("%w: %w", ErrMalformedEntity, err)
	}
	env, err := NewEnv()
	if err != nil {
		return Unknown, fmt.Errorf("creating CEL env: %w", err)
	}
	checked, err := compile(env, expr)
	if err != nil {
		return Unknown, err
	}
	if stop := w.stopErr(ctx); stop != nil {
		return Unknown, stop
	}
	prg, err := env.Program(checked,
		cel.CustomDecoratorV2(w.decorate),
		cel.InterruptCheckFrequency(interruptCheckFrequency))
	if err != nil {
		return Unknown, err
	}
	if stop := w.stopErr(ctx); stop != nil {
		return Unknown, stop
	}
	out, _, err := prg.ContextEval(evalCtx, map[string]any{RootEntity: bound, RootEvent: ev})
	// A stopped budget or context outranks the result: CEL's logical
	// operators can absorb an operator's error value into a definite answer.
	if stop := w.stopErr(ctx); stop != nil {
		return Unknown, stop
	}
	if err != nil {
		return Unknown, err
	}
	switch v := out.(type) {
	case types.Bool:
		if v {
			return True, nil
		}
		return False, nil
	case *types.Unknown:
		return Unknown, nil
	}
	return Unknown, fmt.Errorf("entity-source predicate result is not bool: %v", out.Type())
}
