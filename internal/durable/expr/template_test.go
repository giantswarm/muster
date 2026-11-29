package expr

import (
	"math"
	"testing"

	"github.com/google/cel-go/common/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seen is what a run has seen: its subject and the answer of check.
func seen() map[string]any {
	return map[string]any{
		"subject": map[string]any{
			"name":   "alpha",
			"region": "eu",
			"tags":   []any{"a", "b"},
			"html":   "<b>&</b>",
		},
		"check": map[string]any{"status": "done", "count": float64(2), "ratio": 1.5, "ready": true},
	}
}

func TestTemplate(t *testing.T) {
	tests := []struct {
		name  string
		value any
		want  any
	}{
		// A string that is one expression takes the expression's type.
		{name: "whole string", value: "${ subject.name }", want: "alpha"},
		{name: "whole without spaces", value: "${subject.name}", want: "alpha"},
		{name: "whole with newlines", value: "${\n  subject.name\n}", want: "alpha"},
		{name: "whole double", value: "${ check.count }", want: float64(2)},
		{name: "whole int", value: "${ 1 + 2 }", want: int64(3)},
		{name: "whole uint", value: "${ 7u }", want: uint64(7)},
		{name: "whole bool", value: "${ check.ready }", want: true},
		{name: "whole null", value: "${ null }", want: nil},
		{name: "whole unset var", value: "${ start }", want: nil},
		{name: "whole bytes", value: "${ b'ab' }", want: []byte("ab")},
		{name: "whole list", value: "${ [1, 'a', 2.5] }", want: []any{int64(1), "a", 2.5}},
		{name: "whole map", value: "${ {'a': 1, 'b': [true]} }", want: map[string]any{"a": int64(1), "b": []any{true}}},
		{name: "whole var map", value: "${ check }", want: map[string]any{"status": "done", "count": float64(2), "ratio": 1.5, "ready": true}},
		{name: "whole duration", value: "${ duration('1h') }", want: "3600s"},
		{name: "whole timestamp", value: "${ timestamp('2026-01-02T03:04:05Z') }", want: "2026-01-02T03:04:05Z"},
		{name: "whole optional none", value: "${ check.?missing }", want: nil},
		{name: "whole optional value", value: "${ check.?status }", want: "done"},
		{name: "whole type", value: "${ type(1) }", want: "int"},
		{name: "double arithmetic", value: "${ check.count + 1.0 }", want: float64(3)},
		{name: "int arithmetic", value: "${ int(check.count) + 1 }", want: int64(3)},
		{name: "spaces outside the braces are text", value: " ${ subject.name } ", want: " alpha "},

		// Inside longer text each expression is formatted.
		{name: "embedded", value: "cluster ${ subject.name } in ${ subject.region }", want: "cluster alpha in eu"},
		{name: "embedded at the start", value: "${ subject.name }-1", want: "alpha-1"},
		{name: "embedded adjacent", value: "${ subject.name }${ subject.region }", want: "alphaeu"},
		{name: "embedded int", value: "count=${ 1 + 1 }", want: "count=2"},
		{name: "embedded double that is whole", value: "count=${ check.count }", want: "count=2"},
		{name: "embedded double", value: "ratio=${ check.ratio }", want: "ratio=1.5"},
		{name: "embedded bool", value: "ready=${ check.ready }", want: "ready=true"},
		{name: "embedded null", value: "start=${ start }.", want: "start=."},
		{name: "embedded map as JSON", value: "check: ${ {'b': 'x', 'a': 1} }", want: `check: {"a":1,"b":"x"}`},
		{name: "embedded list as JSON", value: "tags: ${ subject.tags }", want: `tags: ["a","b"]`},
		{name: "embedded HTML not escaped", value: "html: ${ subject.html }", want: "html: <b>&</b>"},
		{name: "embedded map with HTML", value: "m: ${ {'h': subject.html} }", want: `m: {"h":"<b>&</b>"}`},

		// Braces and quotes inside an expression.
		{name: "map literal braces", value: "${ {'a': 'x'}.a }", want: "x"},
		{name: "brace in string", value: "${ 'x}y' }", want: "x}y"},
		{name: "brace in double quoted string", value: `${ "x}y" + '{' }`, want: "x}y{"},
		{name: "escaped quote", value: `${ 'it\'s}' }`, want: "it's}"},
		{name: "triple quoted", value: "${ '''a'}b''' }", want: "a'}b"},
		{name: "raw string", value: `${ r'a\' }`, want: `a\`},
		{name: "empty string literal", value: "${ '' + subject.name }", want: "alpha"},

		// Escapes and plain strings.
		{name: "escaped", value: "$${ not.an.expression }", want: "${ not.an.expression }"},
		{name: "escaped and expression", value: "$${x} is ${ subject.name }", want: "${x} is alpha"},
		{name: "plain", value: "plain $ text {}", want: "plain $ text {}"},
		{name: "empty", value: "", want: ""},

		// Other JSON values.
		{name: "number", value: 1.5, want: 1.5},
		{name: "bool", value: false, want: false},
		{name: "null", value: nil, want: nil},
		{name: "empty map", value: map[string]any{}, want: map[string]any{}},
		{name: "empty list", value: []any{}, want: []any{}},
		{
			name: "nested",
			value: map[string]any{
				"cluster": map[string]any{
					"name": "${ subject.name }",
					"tags": []any{"${ subject.tags[0] }", "fixed", 1.0, true, nil},
				},
				"ready": "${ check.ready }",
				"note":  "${ subject.name } is ${ check.status }",
				"keep":  "$${ escaped }",
			},
			want: map[string]any{
				"cluster": map[string]any{
					"name": "alpha",
					"tags": []any{"a", "fixed", 1.0, true, nil},
				},
				"ready": true,
				"note":  "alpha is done",
				"keep":  "${ escaped }",
			},
		},
	}
	env := newEnv(t)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpl, err := env.Template(tt.value)
			require.NoError(t, err)
			got, err := tmpl.Render(seen())
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestTemplateCompileErrors(t *testing.T) {
	tests := []struct {
		name    string
		value   any
		wantErr []string
	}{
		{name: "unbalanced", value: "${ subject.name", wantErr: []string{`template: string "${ subject.name": unbalanced "${" at offset 0`}},
		{name: "unbalanced after text", value: "name-${ subject.name", wantErr: []string{`unbalanced "${" at offset 5`}},
		{name: "unbalanced map literal", value: "${ {'a': 1 }", wantErr: []string{`unbalanced "${"`}},
		{name: "unclosed string", value: "${ 'a }", wantErr: []string{`unbalanced "${"`}},
		{name: "unbalanced in nested", value: map[string]any{"a": []any{"ok", "${ x"}}, wantErr: []string{`template a[1]: string "${ x": unbalanced`}},
		{name: "empty", value: "${ }", wantErr: []string{`expression "": empty`}},
		{name: "syntax", value: "${ subject. }", wantErr: []string{`expression "subject.": at column 9: Syntax error`}},
		{name: "unknown variable", value: map[string]any{"a": map[string]any{"b": "x ${ nope }"}}, wantErr: []string{`expression "nope" in a.b: at column 1: undeclared reference to 'nope'`}},
		{name: "not JSON", value: map[string]any{"a": map[string]string{}}, wantErr: []string{"template a: a map[string]string is not a JSON value"}},
	}
	env := newEnv(t)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpl, err := env.Template(tt.value)
			require.Error(t, err)
			assert.Nil(t, tmpl)
			for _, want := range tt.wantErr {
				assert.Contains(t, err.Error(), want)
			}
		})
	}
}

func TestTemplateRenderErrors(t *testing.T) {
	tests := []struct {
		name    string
		value   any
		wantErr []string
	}{
		{name: "no such key", value: map[string]any{"x": "${ subject.missing }"}, wantErr: []string{`expression "subject.missing" in x: no such key: missing`}},
		{name: "no such key in text", value: []any{"a ${ subject.missing } b"}, wantErr: []string{`expression "subject.missing" in [0]: no such key: missing`}},
		{name: "field of null", value: "${ start.answer }", wantErr: []string{`expression "start.answer": `}},
		{name: "map key not string", value: "${ {1: 'a'} }", wantErr: []string{`expression "{1: 'a'}": map key 1 is int, not string`}},
		{name: "nested map key", value: "${ {'a': {true: 'b'}} }", wantErr: []string{`key "a": map key true is bool, not string`}},
		{name: "list element", value: "${ [1, {2: 'b'}] }", wantErr: []string{"element 1: map key 2 is int, not string"}},
		{name: "NaN in text", value: "n=${ 0.0 / 0.0 }", wantErr: []string{`expression "0.0 / 0.0": format as JSON`}},
		// A number from JSON is a double, and CEL has no arithmetic between
		// a double and an int.
		{name: "double plus int", value: "${ check.count + 1 }", wantErr: []string{`expression "check.count + 1": no such overload`}},
	}
	env := newEnv(t)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpl, err := env.Template(tt.value)
			require.NoError(t, err)
			got, err := tmpl.Render(seen())
			require.Error(t, err)
			assert.Nil(t, got)
			for _, want := range tt.wantErr {
				assert.Contains(t, err.Error(), want)
			}
		})
	}
}

func TestTemplateRendersFreshValues(t *testing.T) {
	env := newEnv(t)
	tmpl, err := env.Template(map[string]any{
		"list":  []any{"x"},
		"check": "${ check }",
		"tags":  "${ subject.tags }",
	})
	require.NoError(t, err)
	act := seen()

	first, err := tmpl.Render(act)
	require.NoError(t, err)
	m := first.(map[string]any)
	m["list"].([]any)[0] = "changed"
	m["check"].(map[string]any)["status"] = "changed"
	m["tags"].([]any)[0] = "changed"
	m["added"] = true

	second, err := tmpl.Render(act)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"list":  []any{"x"},
		"check": map[string]any{"status": "done", "count": float64(2), "ratio": 1.5, "ready": true},
		"tags":  []any{"a", "b"},
	}, second)
	assert.Equal(t, "done", act["check"].(map[string]any)["status"], "the activation is not changed")
	assert.Equal(t, []any{"a", "b"}, act["subject"].(map[string]any)["tags"])
}

func TestFormatText(t *testing.T) {
	tests := []struct {
		name    string
		value   any
		want    string
		wantErr string
	}{
		{name: "nil", value: nil, want: ""},
		{name: "string", value: "a b", want: "a b"},
		{name: "int", value: int64(-3), want: "-3"},
		{name: "uint", value: uint64(3), want: "3"},
		{name: "double", value: 0.25, want: "0.25"},
		{name: "bool", value: false, want: "false"},
		{name: "bytes", value: []byte("ab"), want: `"YWI="`},
		{name: "map", value: map[string]any{"z": nil, "a": []any{}}, want: `{"a":[],"z":null}`},
		{name: "infinity", value: math.Inf(1), wantErr: "format as JSON"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := formatText(tt.value)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestToGoWithoutJSONForm(t *testing.T) {
	_, err := toGo(types.NewErr("unrepresentable"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "has no JSON form")
}

func TestToGoUnknown(t *testing.T) {
	_, err := toGo(types.NewUnknown(1, nil))
	require.ErrorIs(t, err, ErrUnknown)
}
