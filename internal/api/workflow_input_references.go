package api

import "regexp"

// inputReference finds the workflow inputs a templated step argument reads:
// {{.input.name}} and {{index .input "name"}}.
var inputReference = regexp.MustCompile(`\.` + FieldInput + `\.([A-Za-z_][A-Za-z0-9_]*)|index\s+\.` + FieldInput + `\s+"([^"]+)"`)

// CollectInputReferences adds the workflow inputs every template string in
// value reads to into. A workflow run record redacts the inputs a step
// passes into a sensitive argument with it, and the approval page hides
// them.
func CollectInputReferences(value any, into map[string]struct{}) {
	switch v := value.(type) {
	case string:
		for _, match := range inputReference.FindAllStringSubmatch(v, -1) {
			for _, name := range match[1:] {
				if name != "" {
					into[name] = struct{}{}
				}
			}
		}
	case map[string]any:
		for _, item := range v {
			CollectInputReferences(item, into)
		}
	case []any:
		for _, item := range v {
			CollectInputReferences(item, into)
		}
	}
}
