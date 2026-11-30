package expr

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// vars are the names of a procedure with the steps check and start.
var vars = Vars{"subject", "run", "check", "start"}

func newEnv(t *testing.T) *Env {
	t.Helper()
	env, err := NewEnv(vars)
	require.NoError(t, err)
	return env
}

func TestNewEnv(t *testing.T) {
	tests := []struct {
		name    string
		vars    Vars
		wantErr string
	}{
		{name: "none", vars: nil},
		{name: "identifiers", vars: Vars{"subject", "run", "_step", "step_2", "Check"}},
		{name: "leading digit", vars: Vars{"2nd"}, wantErr: `variable "2nd": not a CEL identifier`},
		{name: "dash", vars: Vars{"wait-ready"}, wantErr: `variable "wait-ready": not a CEL identifier`},
		{name: "dot", vars: Vars{"a.b"}, wantErr: `variable "a.b": not a CEL identifier`},
		{name: "empty", vars: Vars{""}, wantErr: `variable "": not a CEL identifier`},
		{name: "keyword", vars: Vars{"in"}, wantErr: `variable "in": a CEL reserved word`},
		{name: "literal", vars: Vars{"null"}, wantErr: `variable "null": a CEL reserved word`},
		{name: "reserved", vars: Vars{"while"}, wantErr: `variable "while": a CEL reserved word`},
		{name: "duplicate", vars: Vars{"run", "check", "run"}, wantErr: `variable "run": declared twice`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, err := NewEnv(tt.vars)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Nil(t, env)
				return
			}
			require.NoError(t, err)
			assert.NotNil(t, env)
		})
	}
}

func TestCondition(t *testing.T) {
	done := map[string]any{"check": map[string]any{"status": "done", "count": float64(2)}}
	tests := []struct {
		name       string
		src        string
		activation map[string]any
		want       bool
		wantErr    string
	}{
		{name: "string equal", src: "check.status == 'done'", activation: done, want: true},
		{name: "string not equal", src: "check.status == 'failed'", activation: done, want: false},
		{name: "double equals int", src: "check.count == 2", activation: done, want: true},
		{name: "double not equal int", src: "check.count == 3", activation: done, want: false},
		{name: "double less than int", src: "check.count < 3", activation: done, want: true},
		{name: "double at least double", src: "check.count >= 2.5", activation: done, want: false},
		{name: "dyn int equals double", src: "dyn(1) == 1.0", want: true},
		{name: "int literal less than double literal", src: "1 < 1.5", want: true},
		{name: "uint less than double", src: "check.count > 1u", activation: done, want: true},
		{name: "unset var is null", src: "check == null", activation: map[string]any{}, want: true},
		{name: "nil activation", src: "run == null && subject == null", activation: nil, want: true},
		{name: "nil value is null", src: "check == null", activation: map[string]any{"check": nil}, want: true},
		{name: "set var is not null", src: "check != null", activation: done, want: true},
		{name: "has on missing field", src: "has(check.missing)", activation: done, want: false},
		{name: "has on present field", src: "has(check.status)", activation: done, want: true},
		{name: "optional field", src: "check.?missing.orValue('none') == 'none'", activation: done, want: true},
		{name: "null guard", src: "check != null && check.status == 'done'", activation: map[string]any{}, want: false},
		{name: "string extension", src: "'a,b'.split(',').size() == 2", want: true},
		{name: "list", src: "'b' in subject.tags", activation: map[string]any{"subject": map[string]any{"tags": []any{"a", "b"}}}, want: true},
		{name: "extra activation entries", src: "true", activation: map[string]any{"other": 1}, want: true},
		{
			name:       "field of null",
			src:        "check.status == 'done'",
			activation: map[string]any{},
			wantErr:    `condition "check.status == 'done'": `,
		},
		{
			name:       "no such key",
			src:        "check.missing == 'x'",
			activation: done,
			wantErr:    `condition "check.missing == 'x'": no such key: missing`,
		},
		{
			name:       "dyn that isn't bool",
			src:        "check.status",
			activation: done,
			wantErr:    `condition "check.status": evaluated to string, not bool`,
		},
	}
	env := newEnv(t)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := env.Condition(tt.src)
			require.NoError(t, err)
			assert.Equal(t, tt.src, c.String())
			got, err := c.Holds(tt.activation)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.False(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestConditionCompileErrors(t *testing.T) {
	tests := []struct {
		name    string
		src     string
		wantErr []string
	}{
		{name: "syntax", src: "check.status ==", wantErr: []string{`condition "check.status ==": at column 16: Syntax error`}},
		{name: "int", src: "1 + 2", wantErr: []string{`condition "1 + 2": evaluates to int, not bool`}},
		// Equality between statically typed literals of different types is a
		// type error; values read from variables are dyn and compare.
		{name: "int literal equals double literal", src: "1 == 1.0", wantErr: []string{"found no matching overload for '_==_' applied to '(int, double)'"}},
		{name: "string", src: "'done'", wantErr: []string{`condition "'done'": evaluates to string, not bool`}},
		{name: "unknown variable", src: "unknown.status == 'done'", wantErr: []string{`condition "unknown.status == 'done'": at column 1: undeclared reference to 'unknown'`}},
		{name: "second line", src: "true &&\n  nope", wantErr: []string{"at line 2, column 3: undeclared reference to 'nope'"}},
		{name: "two problems", src: "nope || never", wantErr: []string{"undeclared reference to 'nope'", "; ", "undeclared reference to 'never'"}},
		{name: "empty", src: "", wantErr: []string{`condition "": `}},
	}
	env := newEnv(t)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := env.Condition(tt.src)
			require.Error(t, err)
			assert.Nil(t, c)
			for _, want := range tt.wantErr {
				assert.Contains(t, err.Error(), want)
			}
			assert.NotContains(t, err.Error(), "\n", "a compile error is one line")
		})
	}
}

// numbers returns a list of n numbers as JSON decodes them.
func numbers(n int) []any {
	l := make([]any, n)
	for i := range l {
		l[i] = float64(i)
	}
	return l
}

func TestLimits(t *testing.T) {
	const nested = "subject.all(a, subject.all(b, a + b >= 0))"

	t.Run("defaults", func(t *testing.T) {
		env := newEnv(t)
		assert.Equal(t, uint64(defaultCostLimit), env.costLimit)
		assert.Equal(t, defaultTimeout, env.timeout)
		c, err := env.Condition(nested)
		require.NoError(t, err)
		ok, err := c.Holds(map[string]any{"subject": numbers(10)})
		require.NoError(t, err)
		assert.True(t, ok)
	})

	t.Run("cost", func(t *testing.T) {
		env := newEnv(t)
		env.costLimit = 1_000
		c, err := env.Condition(nested)
		require.NoError(t, err)
		ok, err := c.Holds(map[string]any{"subject": numbers(10)})
		require.NoError(t, err, "100 iterations stay below the limit")
		assert.True(t, ok)

		ok, err = c.Holds(map[string]any{"subject": numbers(100)})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cost limit exceeded")
		assert.False(t, ok)

		tmpl, err := env.Template(map[string]any{"sum": "${ subject.map(a, subject.map(b, a + b)) }"})
		require.NoError(t, err)
		_, err = tmpl.Render(map[string]any{"subject": numbers(100)})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cost limit exceeded")
	})

	t.Run("time", func(t *testing.T) {
		env := newEnv(t)
		// A deadline that has passed when the evaluation starts: the first
		// interrupt check stops it.
		env.timeout = 0
		c, err := env.Condition(nested)
		require.NoError(t, err)
		ok, err := c.Holds(map[string]any{"subject": numbers(2 * interruptEvery)})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "operation interrupted")
		assert.False(t, ok)
	})
}

func TestUnknownNamesPropagation(t *testing.T) {
	env := newEnv(t)
	c, err := env.Condition("check.status == 'done' && start.ok")
	require.NoError(t, err)

	_, err = c.Holds(map[string]any{"check": Unknown("check"), "start": Unknown("start")})
	require.ErrorIs(t, err, ErrUnknown)
	assert.Equal(t, []string{"check", "start"}, UnknownNames(err))

	_, err = c.Holds(map[string]any{"check": map[string]any{"status": "done"}, "start": Unknown("start")})
	require.ErrorIs(t, err, ErrUnknown)
	assert.Equal(t, []string{"start"}, UnknownNames(err))

	ok, err := c.Holds(map[string]any{"check": map[string]any{"status": "open"}, "start": Unknown("start")})
	require.NoError(t, err, "false short-circuits unknown on the right")
	assert.False(t, ok)

	tmpl, err := env.Template(map[string]any{"v": "${ check.status }"})
	require.NoError(t, err)
	_, err = tmpl.Render(map[string]any{"check": Unknown("check", "upstream")})
	require.ErrorIs(t, err, ErrUnknown)
	assert.Equal(t, []string{"check", "upstream"}, UnknownNames(err))
	assert.Nil(t, UnknownNames(nil))
	assert.Nil(t, UnknownNames(ErrUnknown))
}
