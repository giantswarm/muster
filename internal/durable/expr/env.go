package expr

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/cel-go/ext"
	"github.com/google/cel-go/interpreter"
)

const (
	// defaultCostLimit bounds the work of one evaluation, in CEL's cost
	// units: roughly one per operation, more for operations on long strings
	// and lists.
	defaultCostLimit = 1_000_000
	// defaultTimeout bounds the time of one evaluation.
	defaultTimeout = time.Second
	// interruptEvery is how many comprehension iterations run between two
	// checks of the evaluation's deadline.
	interruptEvery = 100
)

// identifier is the syntax of a CEL identifier.
var identifier = regexp.MustCompile(`^[_a-zA-Z][_a-zA-Z0-9]*$`)

// reserved are the words CEL keeps for itself: they can't name a variable.
var reserved = map[string]struct{}{
	"as": {}, "break": {}, "const": {}, "continue": {}, "else": {},
	"false": {}, "for": {}, "function": {}, "if": {}, "import": {},
	"in": {}, "let": {}, "loop": {}, "namespace": {}, "null": {},
	"package": {}, "return": {}, "true": {}, "var": {}, "void": {},
	"while": {},
}

// Vars are the names an expression may read: "subject", "run", and the id of
// every step of the procedure.
type Vars []string

// Env compiles and evaluates a procedure's expressions.
type Env struct {
	cel  *cel.Env
	vars map[string]struct{}
	// costLimit and timeout bound each evaluation of the expressions
	// compiled after they are set.
	costLimit uint64
	timeout   time.Duration
}

// NewEnv returns the environment in which expressions read vars, each of
// them dynamically typed.
func NewEnv(vars Vars) (*Env, error) {
	declared := make(map[string]struct{}, len(vars))
	opts := []cel.EnvOption{
		cel.CrossTypeNumericComparisons(true),
		cel.OptionalTypes(),
		ext.Strings(),
	}
	for _, name := range vars {
		if !identifier.MatchString(name) {
			return nil, fmt.Errorf("variable %q: not a CEL identifier: it must start with a letter or _ and hold only letters, digits and _", name)
		}
		if _, ok := reserved[name]; ok {
			return nil, fmt.Errorf("variable %q: a CEL reserved word", name)
		}
		if _, ok := declared[name]; ok {
			return nil, fmt.Errorf("variable %q: declared twice", name)
		}
		declared[name] = struct{}{}
		opts = append(opts, cel.Variable(name, cel.DynType))
	}
	env, err := cel.NewEnv(opts...)
	if err != nil {
		return nil, fmt.Errorf("create CEL environment: %w", err)
	}
	return &Env{cel: env, vars: declared, costLimit: defaultCostLimit, timeout: defaultTimeout}, nil
}

// program is one compiled expression.
type program struct {
	reads   []string
	vars    map[string]struct{}
	prg     cel.Program
	timeout time.Duration
}

// compile parses and type-checks src. The error names the CEL problems, not
// the expression: the caller does.
func (e *Env) compile(src string) (*cel.Ast, *program, error) {
	ast, issues := e.cel.Compile(src)
	if issues.Err() != nil {
		return nil, nil, errors.New(describeIssues(issues))
	}
	prg, err := e.cel.Program(ast,
		cel.CostLimit(e.costLimit),
		cel.EvalOptions(cel.OptPartialEval),
		cel.InterruptCheckFrequency(interruptEvery),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("plan: %w", err)
	}
	return ast, &program{vars: e.vars, prg: prg, timeout: e.timeout, reads: references(ast, e.vars)}, nil
}

// eval runs the program with values; a declared variable values has no
// entry for is null.
func (p *program) eval(values map[string]any) (ref.Val, error) {
	ctx, cancel := context.WithTimeout(context.Background(), p.timeout)
	defer cancel()
	out, _, err := p.prg.ContextEval(ctx, activation{vars: p.vars, values: values})
	if err != nil {
		return nil, err
	}
	if types.IsUnknown(out) {
		return nil, unknownError(out)
	}
	return out, nil
}

// describeIssues writes CEL's compile issues on one line each, with the
// position in the expression.
func describeIssues(issues *cel.Issues) string {
	errs := issues.Errors()
	msgs := make([]string, 0, len(errs))
	for _, e := range errs {
		msg := e.Message
		if loc := e.Location; loc != nil && loc.Line() > 0 {
			// CEL counts columns from 0.
			if loc.Line() == 1 {
				msg = fmt.Sprintf("at column %d: %s", loc.Column()+1, msg)
			} else {
				msg = fmt.Sprintf("at line %d, column %d: %s", loc.Line(), loc.Column()+1, msg)
			}
		}
		msgs = append(msgs, msg)
	}
	return strings.Join(msgs, "; ")
}

// activation resolves the variables of one evaluation: a declared variable
// without a value is null.
type activation struct {
	vars   map[string]struct{}
	values map[string]any
}

var _ interpreter.Activation = activation{}

func (a activation) ResolveName(name string) (any, bool) {
	if v, ok := a.values[name]; ok && v != nil {
		if signals, ok := v.(Signals); ok {
			return signals.celValue(), true
		}
		return v, true
	}
	if _, ok := a.vars[name]; ok {
		return types.NullValue, true
	}
	return nil, false
}

func (a activation) Parent() interpreter.Activation { return nil }
