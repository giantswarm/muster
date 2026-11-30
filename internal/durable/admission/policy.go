package admission

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/giantswarm/muster/v5/internal/durable/expr"
	api "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

const varEntry = "entry"

// Policy is the compiled policy of one queue generation.
type Policy struct {
	order       []*expr.Template
	limits      []limit
	gates       []gate
	bypass      []string
	ledgerOrder bool
}

type limit struct {
	api.QueueLimit
	key, distinct *expr.Template
	label         string
}

type gate struct {
	api.QueueGate
	args, reason *expr.Template
	pass         *expr.Condition
	age          time.Duration
}

// Source identifies exactly one read-only gate observation.
type Source struct {
	Tool      string
	Arguments string // canonical JSON object
}

type Reading struct {
	Principal string
	At        time.Time
	Result    map[string]any
}

func Compile(spec api.QueueSpec) (*Policy, error) {
	env, err := expr.NewEnv(expr.Vars{varEntry, "leases", "result"})
	if err != nil {
		return nil, err
	}
	value := func(src string) (*expr.Template, error) { return env.Template("${ " + src + " }") }
	p := &Policy{bypass: slices.Clone(spec.Bypass)}
	for _, src := range spec.Order {
		t, err := value(src)
		if err != nil {
			return nil, fmt.Errorf("order: %w", err)
		}
		p.order = append(p.order, t)
		p.ledgerOrder = p.ledgerOrder || slices.Contains(t.Reads(), "leases")
	}
	names := map[string]bool{}
	for _, d := range spec.Limits {
		if d.Name == "" || names[d.Name] || d.Key == "" || d.Max != nil && *d.Max < 0 || d.ReserveUntilEnded != "" && d.Distinct == "" {
			return nil, fmt.Errorf("invalid limit %q", d.Name)
		}
		names[d.Name] = true
		path := strings.Split(d.Key, ".")
		l := limit{QueueLimit: d, label: path[len(path)-1]}
		if l.key, err = value(d.Key); err != nil {
			return nil, fmt.Errorf("limit %s key: %w", d.Name, err)
		}
		if d.Distinct != "" {
			if l.distinct, err = value(d.Distinct); err != nil {
				return nil, fmt.Errorf("limit %s distinct: %w", d.Name, err)
			}
		}
		p.limits = append(p.limits, l)
	}
	for _, d := range spec.Gates {
		if d.Name == "" || names[d.Name] || (d.Tool == "") == (d.Decide == "") {
			return nil, fmt.Errorf("invalid gate %q", d.Name)
		}
		names[d.Name] = true
		g := gate{QueueGate: d}
		src := d.Rule
		if d.Tool != "" {
			src = d.Pass
			g.age, err = expr.ParseDuration(d.MaxAge)
			if err != nil {
				return nil, fmt.Errorf("gate %s maxAge: %w", d.Name, err)
			}
			args := map[string]any{}
			if d.Args != nil {
				if err = json.Unmarshal(d.Args.Raw, &args); err != nil {
					return nil, fmt.Errorf("gate %s args: %w", d.Name, err)
				}
			}
			g.args, err = env.Template(args)
			if err != nil {
				return nil, err
			}
		}
		if g.pass, err = env.Condition(src); err != nil {
			return nil, fmt.Errorf("gate %s condition: %w", d.Name, err)
		}
		if g.reason, err = value(d.Reason); err != nil {
			return nil, fmt.Errorf("gate %s reason: %w", d.Name, err)
		}
		p.gates = append(p.gates, g)
	}
	return p, nil
}

func (g gate) applies(class string) bool {
	return len(g.AppliesTo) == 0 || slices.Contains(g.AppliesTo, class)
}

func (g gate) source(vars map[string]any) (Source, error) {
	args, err := g.args.Render(vars)
	if err != nil {
		return Source{}, err
	}
	raw, err := json.Marshal(args)
	return Source{Tool: g.Tool, Arguments: string(raw)}, err
}

// Sources returns the observation keys used by waiting candidates.
func (p *Policy) Sources(entries []api.QueueEntry) map[Source]bool {
	keys := map[Source]bool{}
	for _, e := range entries {
		vars := map[string]any{varEntry: entryVars(e)}
		for _, g := range p.gates {
			if g.Tool != "" && g.applies(e.Class) {
				if key, err := g.source(vars); err == nil {
					keys[key] = true
				}
			}
		}
	}
	return keys
}

func entryVars(e api.QueueEntry) map[string]any {
	fields := map[string]any{}
	if e.Fields != nil {
		_ = json.Unmarshal(e.Fields.Raw, &fields)
	}
	return map[string]any{"run": e.Run, "class": e.Class, "fields": fields, "since": e.Since.Format(time.RFC3339)}
}
