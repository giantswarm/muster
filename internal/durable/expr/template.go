package expr

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// Template is a compiled argument tree: any JSON value in which strings may
// hold ${ <CEL> }.
type Template struct {
	reads []string
	root  node
}

// Template parses value, decoded JSON (map[string]any, []any, string,
// float64, bool or nil), and compiles every ${ … } in it.
//
// A string that is exactly one ${ <expression> } is replaced by the
// expression's value, of any type. In a longer string each ${ … } is replaced
// by its value's text: a string as it is, null as nothing, anything else as
// JSON. $${ is a literal ${. Strings without ${ and object keys are kept as
// they are.
func (e *Env) Template(value any) (*Template, error) {
	root, err := e.parse(value, "")
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	collectReads(root, names)
	return &Template{root: root, reads: slices.Sorted(maps.Keys(names))}, nil
}

// Render evaluates every expression against activation, in which a variable
// without a value is null, and returns the rendered tree in fresh maps and
// slices. The error of an expression names it.
func (t *Template) Render(activation map[string]any) (any, error) {
	return t.root.render(activation)
}

// node is one value of a template.
type node interface {
	render(activation map[string]any) (any, error)
}

// literal is a value without expressions.
type literal struct{ value any }

// object is a JSON object; keys are sorted, so the first error is always
// the same.
type object struct {
	keys []string
	vals []node
}

// array is a JSON array.
type array []node

// whole is a string that is exactly one expression.
type whole struct{ x *expression }

// text is a string with expressions inside it.
type text []part

// part is a piece of text: a literal or, when x is set, an expression.
type part struct {
	lit string
	x   *expression
}

// expression is one compiled ${ … }.
type expression struct {
	src string
	// at is the path of the string in the tree, empty for the root.
	at string
	p  *program
}

func (e *Env) parse(value any, at string) (node, error) {
	switch v := value.(type) {
	case map[string]any:
		obj := object{keys: slices.Sorted(maps.Keys(v))}
		for _, k := range obj.keys {
			n, err := e.parse(v[k], join(at, k))
			if err != nil {
				return nil, err
			}
			obj.vals = append(obj.vals, n)
		}
		return obj, nil
	case []any:
		arr := make(array, 0, len(v))
		for i, elem := range v {
			n, err := e.parse(elem, at+"["+strconv.Itoa(i)+"]")
			if err != nil {
				return nil, err
			}
			arr = append(arr, n)
		}
		return arr, nil
	case string:
		return e.parseString(v, at)
	case nil, bool, float64, json.Number, int, int64:
		return literal{value: v}, nil
	default:
		return nil, fmt.Errorf("%s: a %T is not a JSON value", where(at), v)
	}
}

// parseString splits s into literal text and expressions.
func (e *Env) parseString(s, at string) (node, error) {
	var parts text
	var lit strings.Builder
	for i := 0; i < len(s); {
		switch {
		case strings.HasPrefix(s[i:], "$${"):
			lit.WriteString("${")
			i += 3
		case strings.HasPrefix(s[i:], "${"):
			end := exprEnd(s[i+2:])
			if end < 0 {
				return nil, fmt.Errorf("%s: string %q: unbalanced \"${\" at offset %d: it has no closing \"}\"", where(at), s, i)
			}
			src := s[i+2 : i+2+end]
			x, err := e.expression(src, at)
			if err != nil {
				return nil, err
			}
			if i == 0 && i+2+end+1 == len(s) {
				return whole{x: x}, nil
			}
			if lit.Len() > 0 {
				parts = append(parts, part{lit: lit.String()})
				lit.Reset()
			}
			parts = append(parts, part{x: x})
			i += 2 + end + 1
		default:
			lit.WriteByte(s[i])
			i++
		}
	}
	if len(parts) == 0 {
		return literal{value: lit.String()}, nil
	}
	if lit.Len() > 0 {
		parts = append(parts, part{lit: lit.String()})
	}
	return parts, nil
}

func (e *Env) expression(src, at string) (*expression, error) {
	trimmed := strings.TrimSpace(src)
	x := &expression{src: trimmed, at: at}
	if trimmed == "" {
		return nil, fmt.Errorf("%s: empty", x)
	}
	_, p, err := e.compile(trimmed)
	if err != nil {
		return nil, &PathError{Path: at, Err: fmt.Errorf("%s: %w", x, err)}
	}
	x.p = p
	return x, nil
}

// String names the expression and where it is.
func (x *expression) String() string {
	if x.at == "" {
		return fmt.Sprintf("expression %q", x.src)
	}
	return fmt.Sprintf("expression %q in %s", x.src, x.at)
}

func (x *expression) value(activation map[string]any) (any, error) {
	out, err := x.p.eval(activation)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", x, err)
	}
	v, err := toGo(out)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", x, err)
	}
	return v, nil
}

func (l literal) render(map[string]any) (any, error) { return l.value, nil }

func (o object) render(activation map[string]any) (any, error) {
	out := make(map[string]any, len(o.keys))
	for i, k := range o.keys {
		v, err := o.vals[i].render(activation)
		if err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, nil
}

func (a array) render(activation map[string]any) (any, error) {
	out := make([]any, 0, len(a))
	for _, n := range a {
		v, err := n.render(activation)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func (w whole) render(activation map[string]any) (any, error) {
	return w.x.value(activation)
}

func (t text) render(activation map[string]any) (any, error) {
	var b strings.Builder
	for _, p := range t {
		if p.x == nil {
			b.WriteString(p.lit)
			continue
		}
		v, err := p.x.value(activation)
		if err != nil {
			return nil, err
		}
		s, err := formatText(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p.x, err)
		}
		b.WriteString(s)
	}
	return b.String(), nil
}

// join appends key to the path at.
func join(at, key string) string {
	if at == "" {
		return key
	}
	return at + "." + key
}

// where names a path for an error.
func where(at string) string {
	if at == "" {
		return "template"
	}
	return "template " + at
}
