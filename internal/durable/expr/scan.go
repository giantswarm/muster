package expr

import "strings"

// exprEnd returns the index of the "}" that closes the expression s starts
// with, or -1 if there is none. Braces of map literals and braces inside
// string literals don't close it.
func exprEnd(s string) int {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '{':
			depth++
		case '}':
			if depth == 0 {
				return i
			}
			depth--
		case '\'', '"':
			end := stringEnd(s, i)
			if end < 0 {
				return -1
			}
			i = end
		}
	}
	return -1
}

// stringEnd returns the index of the last quote of the CEL string literal
// whose first quote is at s[start], or -1 if it isn't closed. A literal is
// single or triple quoted; a raw one (r'…') has no escapes.
func stringEnd(s string, start int) int {
	quote := s[start : start+1]
	if strings.HasPrefix(s[start:], strings.Repeat(quote, 3)) {
		quote = strings.Repeat(quote, 3)
	}
	raw := start > 0 && (s[start-1] == 'r' || s[start-1] == 'R')
	for i := start + len(quote); i < len(s); i++ {
		if s[i] == '\\' && !raw {
			i++
			continue
		}
		if strings.HasPrefix(s[i:], quote) {
			return i + len(quote) - 1
		}
	}
	return -1
}
