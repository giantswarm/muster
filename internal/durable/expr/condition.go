package expr

import (
	"fmt"

	"github.com/google/cel-go/common/types"
)

// Condition is a compiled bare CEL expression that must be bool: a step's
// waitUntil or a transition's when.
type Condition struct {
	src string
	p   *program
}

// Condition compiles src and checks that it can evaluate to a bool: its type
// is bool, or dyn, which is checked when it runs.
func (e *Env) Condition(src string) (*Condition, error) {
	ast, p, err := e.compile(src)
	if err != nil {
		return nil, fmt.Errorf("condition %q: %w", src, err)
	}
	if t := ast.OutputType(); t.Kind() != types.BoolKind && t.Kind() != types.DynKind {
		return nil, fmt.Errorf("condition %q: evaluates to %s, not bool", src, t)
	}
	return &Condition{src: src, p: p}, nil
}

// Holds evaluates the condition. Variables activation has no value for are
// null.
//
// An evaluation error, such as a field read on null or a key the value
// doesn't have, means the condition is unknown: Holds returns false and the
// error, and the caller treats it as not holding.
func (c *Condition) Holds(activation map[string]any) (bool, error) {
	out, err := c.p.eval(activation)
	if err != nil {
		return false, fmt.Errorf("condition %q: %w", c.src, err)
	}
	b, ok := out.(types.Bool)
	if !ok {
		return false, fmt.Errorf("condition %q: evaluated to %s, not bool", c.src, out.Type().TypeName())
	}
	return bool(b), nil
}

// String returns the condition's source.
func (c *Condition) String() string { return c.src }
