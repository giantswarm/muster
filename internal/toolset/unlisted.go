package toolset

import (
	"path/filepath"
	"slices"
	"strings"
)

// Unlisted describes a server tool the session cannot list yet because it
// has not signed in to the server: what is known of it before sign-in is its
// name, its server and the server's labels, never its annotations.
type Unlisted struct {
	// Server is the MCPServer that would serve the tool.
	Server string
	// Family is the server's family name when its tools are grouped under
	// it, as the family's listed tools carry it in Entry.Server.
	Family string
	// Prefix is the exposed prefix every tool of the server carries.
	Prefix string
	// Name is the exposed tool name. Empty asks about any tool of the server.
	Name string
	// Owns reports whether an exposed name is one of the server's tools; it
	// answers tool selectors and rules when Name is empty.
	Owns func(exposedName string) bool
}

// MaySelect reports whether ts could select the unlisted tool (or, with an
// empty Name, some tool of the server) once the session signs in and the
// tool is listed. A readOnly rule may or may not match an annotation that is
// not known yet: it counts as a possible include and never as an exclude, so
// MaySelect is true whenever the resolution after sign-in could hold the
// tool, and false only when no listing can put it in the toolset.
func (r *Registry) MaySelect(ts Toolset, u Unlisted, labels ServerLabels) bool {
	return r.MaySelectAcross([]Toolset{ts}, u, labels)
}

// MaySelectAcross checks whether one unlisted tool can satisfy every layer.
// When a layer can only match named tools, test those names against the
// entire stack. For open-ended selectors, require a concrete name and
// annotation consistent with the server and every layer.
func (r *Registry) MaySelectAcross(layers []Toolset, u Unlisted, labels ServerLabels) bool {
	if len(layers) == 0 {
		return true
	}
	if u.Name != "" {
		return r.unlistedWitness(layers, u, u.Name, labels)
	}
	var candidates []string
	for _, layer := range layers {
		var names []string
		open := false
		for _, sel := range layer.Selectors {
			switch sel.Kind {
			case KindTool:
				if u.names(sel.Name) {
					names = append(names, sel.Name)
				}
			case KindServer:
				open = open || u.servedBy(sel.Name)
			case KindPreset:
				names, open = r.unlistedPresetIncludes(sel.Name, u, labels, names, open)
			}
		}
		if !open {
			for _, name := range names {
				if r.unlistedWitness(layers, u, name, labels) {
					return true
				}
			}
			return false
		}
		candidates = append(candidates, names...)
	}
	if !r.unlistedMatchesLayers(layers, u, labels) {
		return false
	}
	for _, suffix := range []string{"tool", "list", "read"} {
		candidates = append(candidates, u.Prefix+suffix)
	}
	return slices.ContainsFunc(candidates, func(name string) bool {
		return u.names(name) && r.unlistedWitness(layers, u, name, labels)
	})
}

// unlistedWitness checks both possible read-only annotations on one tool.
// The same annotation must satisfy the whole toolset stack.
func (r *Registry) unlistedWitness(layers []Toolset, u Unlisted, name string, labels ServerLabels) bool {
	entry := Entry{Kind: KindEntryTool, Name: name, Server: u.Server}
	if u.Family != "" {
		entry.Server, entry.Servers = u.Family, []string{u.Server}
	}
	for _, readOnly := range []bool{false, true} {
		entry.ReadOnly = readOnly
		if !slices.ContainsFunc(layers, func(layer Toolset) bool { return !r.selects(layer, entry, labels) }) {
			return true
		}
	}
	return false
}

func (r *Registry) unlistedPresetIncludes(preset string, u Unlisted, labels ServerLabels, names []string, open bool) ([]string, bool) {
	for _, rule := range r.presets[preset].Include {
		switch {
		case rule.Preset != "":
			names, open = r.unlistedPresetIncludes(rule.Preset, u, labels, names, open)
		case rule.Tool != "":
			if u.names(rule.Tool) {
				names = append(names, rule.Tool)
			}
		case rule.Pattern != "" && !strings.ContainsAny(rule.Pattern, `*?[\`):
			if u.names(rule.Pattern) {
				names = append(names, rule.Pattern)
			}
		default:
			may, _ := ruleMayMatch(rule, u, labels)
			open = open || may
			if may && rule.Pattern != "" {
				names = append(names, unlistedPatternExamples(rule.Pattern, u.Prefix)...)
			}
		}
	}
	return names, open
}

// unlistedPatternExamples derives candidates from an include glob. The
// caller checks each one with ordinary matching before offering sign-in.
func unlistedPatternExamples(pattern, prefix string) []string {
	head := pattern[:strings.IndexAny(pattern, `*?[\`)]
	var examples []string
	for i, fill := range []string{"", "tool", strings.TrimPrefix(prefix, head)} {
		sample := exampleGlobMatch(pattern, fill, i)
		examples = append(examples, sample)
		if strings.HasPrefix(prefix, head) {
			examples = append(examples, prefix+strings.TrimPrefix(sample, head))
		}
	}
	return examples
}

func exampleGlobMatch(pattern, fill string, variant int) string {
	var example strings.Builder
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '*':
			example.WriteString(fill)
		case '?':
			example.WriteByte("abc"[variant])
		case '\\':
			i++
			if i < len(pattern) {
				example.WriteByte(pattern[i])
			}
		case '[':
			class, sample := exampleGlobClass(pattern[i:], variant)
			if class == "" {
				return ""
			}
			example.WriteRune(sample)
			i += len(class) - 1
		default:
			example.WriteByte(pattern[i])
		}
	}
	return example.String()
}

func exampleGlobClass(pattern string, variant int) (string, rune) {
	for end := 1; end < len(pattern); end++ {
		if pattern[end] != ']' {
			continue
		}
		class := pattern[:end+1]
		if _, err := filepath.Match(class, "a"); err != nil {
			continue
		}
		samples := []rune(class + "abcxyzABCXYZ019_-")
		for i := range samples {
			sample := samples[(i+variant)%len(samples)]
			if matches, _ := filepath.Match(class, string(sample)); matches {
				return class, sample
			}
		}
		return "", 0
	}
	return "", 0
}

func (r *Registry) unlistedMatchesLayers(layers []Toolset, u Unlisted, labels ServerLabels) bool {
	for _, layer := range layers {
		if !r.maySelect(layer, u, labels) {
			return false
		}
	}
	return true
}

func (r *Registry) maySelect(ts Toolset, u Unlisted, labels ServerLabels) bool {
	for _, sel := range ts.Selectors {
		switch sel.Kind {
		case KindTool:
			if u.names(sel.Name) {
				return true
			}
		case KindServer:
			if u.servedBy(sel.Name) {
				return true
			}
		case KindPreset:
			if r.presetMaySelect(sel.Name, u, labels, map[string]bool{}) {
				return true
			}
		}
	}
	return false
}

// presetMaySelect is MaySelect for one preset: some include may match and no
// exclude certainly does.
func (r *Registry) presetMaySelect(name string, u Unlisted, labels ServerLabels, visiting map[string]bool) bool {
	p, ok := r.presets[name]
	if !ok || visiting[name] {
		return false
	}
	visiting[name] = true
	defer delete(visiting, name)

	included := false
	for _, rule := range p.Include {
		if rule.Preset != "" {
			included = r.presetMaySelect(rule.Preset, u, labels, visiting)
		} else {
			included, _ = ruleMayMatch(rule, u, labels)
		}
		if included {
			break
		}
	}
	if !included {
		return false
	}
	entry := Entry{Kind: KindEntryTool, Server: u.Server}
	for _, rule := range p.Exclude {
		if labelExclusionUnknown(rule, entry, labels) {
			return false
		}
		if _, certain := ruleMayMatch(rule, u, labels); certain {
			return false
		}
	}
	return true
}

// ruleMayMatch evaluates a preset rule against an unlisted tool: may when the
// rule could match it once listed, certain when it matches whatever the
// listing says (with an empty Name: every tool of the server).
func ruleMayMatch(rule Rule, u Unlisted, labels ServerLabels) (may, certain bool) {
	switch {
	case rule.Tool != "":
		matched := u.names(rule.Tool)
		return matched, matched && u.Name != ""
	case rule.Pattern != "":
		if u.Name != "" {
			matched, _ := filepath.Match(rule.Pattern, u.Name)
			return matched, matched
		}
		return patternMayCoverPrefix(rule.Pattern, u.Prefix)
	case rule.Server != "":
		matched := u.servedBy(rule.Server)
		return matched, matched
	case rule.ReadOnly != nil:
		return *rule.ReadOnly, false
	case rule.Label != "":
		matched := entryLabelled(Entry{Kind: KindEntryTool, Server: u.Server}, rule.Label, labels)
		return matched, matched
	}
	return false, false
}

// patternMayCoverPrefix tells, for a glob and a name prefix, whether the glob
// may match some name carrying the prefix and whether it matches all of them.
// The glob's literal head (up to its first meta character) decides the first:
// the head and the prefix must agree where both are defined. It matches all
// of them when the head is a prefix of the prefix and the rest is "*".
func patternMayCoverPrefix(pattern, prefix string) (may, all bool) {
	head := pattern
	if i := strings.IndexAny(pattern, `*?[\`); i >= 0 {
		head = pattern[:i]
	}
	if head == pattern {
		return strings.HasPrefix(pattern, prefix), false
	}
	if !strings.HasPrefix(prefix, head) && !strings.HasPrefix(head, prefix) {
		return false, false
	}
	return true, pattern == head+"*" && strings.HasPrefix(prefix, head)
}

// names reports whether an exact tool name designates the unlisted tool.
func (u Unlisted) names(name string) bool {
	if u.Name != "" {
		return name == u.Name
	}
	return u.Owns != nil && u.Owns(name)
}

// servedBy reports whether a server: selector or rule names the tool's
// server, or the family its tools are grouped under.
func (u Unlisted) servedBy(server string) bool {
	return server == u.Server || (u.Family != "" && server == u.Family)
}
