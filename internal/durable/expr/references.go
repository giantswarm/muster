package expr

import (
	"errors"
	"maps"
	"slices"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/ast"
	"github.com/google/cel-go/common/types"
)

// ErrUnknown means a source has yet to answer.
var ErrUnknown = errors.New("an observation has not answered")

// Unknown marks a declared observation that has never answered.
func Unknown(name string) any { return types.NewUnknown(1, types.NewAttributeTrail(name)) }

// DeferredError lets CEL propagate a let binding's error only if it is read.
func DeferredError(err error) any { return types.NewErr("%s", err) }

// PathError identifies the JSON field whose expression failed to compile.
type PathError struct {
	Path string
	Err  error
}

func (e *PathError) Error() string { return e.Err.Error() }
func (e *PathError) Unwrap() error { return e.Err }

// Reads lists the free variables in this template's checked expressions.
func (t *Template) Reads() []string { return slices.Clone(t.reads) }

// Value compiles bare CEL with an arbitrary JSON result.
func (e *Env) Value(src string) (*Template, error) {
	x, err := e.expression(src, "")
	if err != nil {
		return nil, err
	}
	return &Template{root: whole{x}, reads: x.p.reads}, nil
}

// With returns a new environment including local bindings.
func (e *Env) With(names ...string) (*Env, error) {
	return NewEnv(append(slices.Sorted(maps.Keys(e.vars)), names...))
}

func collectReads(n node, names map[string]bool) {
	switch v := n.(type) {
	case object:
		for _, child := range v.vals {
			collectReads(child, names)
		}
	case array:
		for _, child := range v {
			collectReads(child, names)
		}
	case whole:
		for _, name := range v.x.p.reads {
			names[name] = true
		}
	case text:
		for _, p := range v {
			if p.x != nil {
				collectReads(whole{p.x}, names)
			}
		}
	}
}

func references(checked *cel.Ast, globals map[string]struct{}) []string {
	tree := checked.NativeRep()
	names := map[string]bool{}
	var visit func(ast.NavigableExpr, []string)
	visit = func(e ast.NavigableExpr, bound []string) {
		switch e.Kind() {
		case ast.IdentKind:
			name := e.AsIdent()
			if _, ok := globals[name]; ok && !slices.Contains(bound, name) {
				names[name] = true
			}
		case ast.ComprehensionKind:
			c := e.AsComprehension()
			visit(ast.NavigateExpr(tree, c.IterRange()), bound)
			visit(ast.NavigateExpr(tree, c.AccuInit()), bound)
			inner := append(slices.Clone(bound), c.AccuVar())
			visit(ast.NavigateExpr(tree, c.Result()), inner)
			inner = append(inner, c.IterVar(), c.IterVar2())
			visit(ast.NavigateExpr(tree, c.LoopCondition()), inner)
			visit(ast.NavigateExpr(tree, c.LoopStep()), inner)
		default:
			for _, child := range e.Children() {
				visit(child, bound)
			}
		}
	}
	visit(ast.NavigateAST(tree), nil)
	return slices.Sorted(maps.Keys(names))
}
