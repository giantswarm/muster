package toolset

import (
	"regexp"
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
	// ListedNames and LongerPrefixes describe names already owned by a
	// listed tool or by a pending server with a more specific prefix.
	ListedNames    []string
	LongerPrefixes []string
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
	if u.Prefix == "" {
		return false
	}
	expressions := map[string]struct{}{}
	exactNames := map[string]struct{}{}
	visited := map[string]bool{}
	for _, layer := range layers {
		for _, sel := range layer.Selectors {
			switch sel.Kind {
			case KindTool:
				exactNames[sel.Name] = struct{}{}
			case KindPreset:
				r.addUnlistedExpressions(sel.Name, expressions, exactNames, visited)
			}
		}
	}
	accept := func(name string) bool {
		return u.owns(name) && r.unlistedWitness(layers, u, name, labels)
	}
	for name := range exactNames {
		if accept(name) {
			return true
		}
		expressions[regexp.QuoteMeta(name)] = struct{}{}
	}
	for _, name := range u.ListedNames {
		expressions[regexp.QuoteMeta(name)] = struct{}{}
	}
	for _, prefix := range u.LongerPrefixes {
		expressions[regexp.QuoteMeta(prefix)+"(?s:.*)"] = struct{}{}
	}
	return anyMatchingName(u.Prefix, expressions, accept)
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

// The name tests in a preset partition the space of possible tool names.
// Server, label and annotation tests do not depend on the name.
func (r *Registry) addUnlistedExpressions(preset string, expressions, exactNames map[string]struct{}, visited map[string]bool) {
	if visited[preset] {
		return
	}
	visited[preset] = true
	p := r.presets[preset]
	for _, rules := range [][]Rule{p.Include, p.Exclude} {
		for _, rule := range rules {
			switch {
			case rule.Preset != "":
				r.addUnlistedExpressions(rule.Preset, expressions, exactNames, visited)
			case rule.Tool != "":
				exactNames[rule.Tool] = struct{}{}
			case rule.Pattern != "" && !strings.ContainsAny(rule.Pattern, `*?[\`):
				exactNames[rule.Pattern] = struct{}{}
			case rule.Pattern != "":
				expressions[globExpression(rule.Pattern)] = struct{}{}
			}
		}
	}
}

func (u Unlisted) owns(name string) bool {
	return strings.HasPrefix(name, u.Prefix) && !slices.Contains(u.ListedNames, name) &&
		!slices.ContainsFunc(u.LongerPrefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) })
}
