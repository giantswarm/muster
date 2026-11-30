// Package expr compiles and evaluates the expressions of a Procedure, the
// definition of a durable run.
//
// The expressions are CEL (https://cel.dev). A Procedure holds them in two
// forms:
//
//   - Conditions are bare CEL expressions that evaluate to a bool: the
//     waitUntil of a step, which a run waits for, and the when of a
//     transition, which decides where a run goes once a state's steps are
//     done.
//   - Templates are the args of a call or of a waitUntil step's observe: any
//     JSON value in which a string may hold ${ <CEL> }. A string that is
//     exactly one ${ … } becomes the expression's value, of whatever type; a
//     ${ … } inside longer text is replaced by the value's text. $${ writes
//     a literal ${. Object keys are kept as they are.
//
// # Names
//
// An expression reads "subject", what the run is about, "run", the run
// itself, and the id of every step of the procedure, which holds that step's
// answer. Each is dynamically typed: its fields are checked when the
// expression runs, not when it is compiled. A name the run has no value for
// yet, such as a step that hasn't run, is null; reading a field of it is an
// error, so has(), the optional field syntax (step.?field.orValue(…)) or a
// comparison with null guard reads that may come before the value does.
//
// Values come from JSON, so every number is a double. Comparisons between
// numbers of different types work (count == 2, count < 3.5), arithmetic
// doesn't: CEL adds and multiplies only numbers of one type, so count + 1 is
// an error where count + 1.0 and int(count) + 1 are not. A template value is
// returned as plain Go: nil, bool, int64, uint64, float64, string, []any and
// map[string]any.
//
// # Limits
//
// Besides the CEL standard library an expression may use the string
// extensions and optional types. Each evaluation has a cost limit and a time
// limit, so a large comprehension fails instead of stalling the run.
//
// # Durations
//
// ParseDuration reads a step's deadline: a Go duration that may also use d
// for days, such as 30m, 1h or 1d12h.
package expr
