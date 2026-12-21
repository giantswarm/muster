package toolset

import (
	"encoding/binary"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"regexp/syntax"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"
)

// anyMatchingName walks the combined states of the name tests in the
// toolsets. Names in the same state agree on every test and every possible
// continuation, so one name per state suffices. Accept still uses ordinary
// toolset matching, including exclusions and read-only annotations.
func anyMatchingName(prefix string, expressions map[string]struct{}, accept func(string) bool) bool {
	if accept(prefix) {
		return true
	}

	// Each alternative ends at a distinct capture instruction. Keeping
	// those instructions in the state distinguishes which tests match.
	var alternatives []*syntax.Regexp
	for expression := range maps.Keys(expressions) {
		re, err := syntax.Parse(expression, syntax.Perl)
		if err != nil {
			continue
		}
		end := &syntax.Regexp{Op: syntax.OpCapture, Cap: len(alternatives) + 1,
			Sub: []*syntax.Regexp{{Op: syntax.OpEmptyMatch}}}
		alternatives = append(alternatives, &syntax.Regexp{Op: syntax.OpConcat, Sub: []*syntax.Regexp{re, end}})
	}
	if len(alternatives) == 0 {
		return false
	}
	prog, err := syntax.Compile((&syntax.Regexp{Op: syntax.OpAlternate, Sub: alternatives}).Simplify())
	if err != nil {
		return false
	}

	start := nameState(prog, []int{prog.Start})
	for _, char := range prefix {
		start = advanceName(prog, start, char)
	}

	type candidate struct {
		name  string
		state []int
	}
	queue := []candidate{{name: prefix, state: start}}
	seen := map[string]bool{nameStateKey(start): true}
	// Infer only characters allowed by the MCP tool naming convention.
	// An explicit name can still be checked with the ordinary matcher.
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_.-"

	// A complex intersection can have exponentially many states. Bound
	// discovery and withhold the sign-in if no witness has been found.
	const maxStates = 8192
	for head := 0; head < len(queue); head++ {
		current := queue[head]
		for _, char := range alphabet {
			next := advanceName(prog, current.state, char)
			key := nameStateKey(next)
			if seen[key] {
				continue
			}
			name := current.name + string(char)
			if accept(name) {
				return true
			}
			if len(seen) == maxStates {
				return false
			}
			seen[key] = true
			queue = append(queue, candidate{name: name, state: next})
		}
	}
	return false
}

func advanceName(prog *syntax.Prog, state []int, char rune) []int {
	var next []int
	for _, pc := range state {
		inst := &prog.Inst[pc]
		switch inst.Op {
		case syntax.InstRune, syntax.InstRune1, syntax.InstRuneAny, syntax.InstRuneAnyNotNL:
			if inst.MatchRune(char) {
				next = append(next, int(inst.Out))
			}
		}
	}
	return nameState(prog, next)
}

// nameState follows transitions that consume no characters, retaining
// the capture at the end of each pattern to identify terminal matches.
func nameState(prog *syntax.Prog, pending []int) []int {
	var state []int
	seen := map[int]bool{}
	for len(pending) > 0 {
		pc := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if seen[pc] {
			continue
		}
		seen[pc] = true
		inst := &prog.Inst[pc]
		switch inst.Op {
		case syntax.InstAlt, syntax.InstAltMatch:
			pending = append(pending, int(inst.Out), int(inst.Arg))
		case syntax.InstNop:
			pending = append(pending, int(inst.Out))
		case syntax.InstFail, syntax.InstMatch:
		default:
			state = append(state, pc)
		}
	}
	slices.Sort(state)
	return state
}

func nameStateKey(state []int) string {
	key := make([]byte, 0, len(state))
	for _, pc := range state {
		key = binary.AppendVarint(key, int64(pc))
	}
	return string(key)
}

// globExpression translates the filepath patterns accepted by preset
// validation. Only '*' and '?' exclude the path separator.
func globExpression(glob string) string {
	var result strings.Builder
	nonSeparator := "[^" + regexp.QuoteMeta(string(filepath.Separator)) + "]"
	for len(glob) > 0 {
		char, size := utf8.DecodeRuneInString(glob)
		glob = glob[size:]
		switch {
		case char == '*':
			result.WriteString(nonSeparator + "*")
		case char == '?':
			result.WriteString(nonSeparator)
		case char == '[':
			glob = writeGlobClass(&result, glob)
		case char == '\\' && runtime.GOOS != "windows":
			char, size = utf8.DecodeRuneInString(glob)
			glob = glob[size:]
			result.WriteString(regexp.QuoteMeta(string(char)))
		default:
			result.WriteString(regexp.QuoteMeta(string(char)))
		}
	}
	return result.String()
}

func writeGlobClass(result *strings.Builder, glob string) string {
	result.WriteByte('[')
	if strings.HasPrefix(glob, "^") {
		result.WriteByte('^')
		glob = glob[1:]
	}
	for len(glob) > 0 {
		char, size := utf8.DecodeRuneInString(glob)
		glob = glob[size:]
		switch {
		case char == ']':
			result.WriteByte(']')
			return glob
		case char == '\\' && runtime.GOOS != "windows":
			char, size = utf8.DecodeRuneInString(glob)
			glob = glob[size:]
		case char == '-':
			result.WriteByte('-')
			continue
		}
		fmt.Fprintf(result, `\x{%x}`, char)
	}
	return glob
}
