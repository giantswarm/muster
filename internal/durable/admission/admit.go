package admission

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/muster/v5/internal/durable/history"
	api "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// Snapshot holds active leases, live reservations and unadmitted requests
// from one namespace and Queue. Ended or released runs are excluded.
type Snapshot struct {
	Queued       []api.QueueEntry
	Leases       []api.QueueLease
	Reservations []api.QueueReservation
	Readings     map[Source]Reading
	Now          time.Time
}

type candidate struct {
	entry   api.QueueEntry
	vars    map[string]any
	rank    []any
	rankErr error
}

// Admit computes a complete new ledger. Only the first failed check is
// reported. A held candidate leaves room for independent work behind it.
func (p *Policy) Admit(s Snapshot) api.QueueStatus {
	out := api.QueueStatus{Leases: slices.Clone(s.Leases), Reservations: slices.Clone(s.Reservations)}
	leases := make([]map[string]any, 0, len(s.Leases))
	for _, e := range s.Leases {
		leases = append(leases, entryVars(e.QueueEntry))
	}
	counts := p.countLeases(leases, s.Reservations)
	queue := make([]candidate, 0, len(s.Queued))
	for _, e := range s.Queued {
		queue = append(queue, candidate{entry: e, vars: entryVars(e)})
	}
	rerank := true
	now := metav1.NewTime(s.Now.UTC().Truncate(time.Second))
	for len(queue) > 0 {
		if rerank {
			p.sort(queue, leases)
			rerank = false
		}
		c := queue[0]
		queue = queue[1:]
		vars := map[string]any{varEntry: c.vars, "leases": leases}
		grant := api.QueueLease{QueueEntry: c.entry, Inputs: &api.QueueInputs{Entry: c.entry.Version}}
		hold, rs := p.check(c, vars, counts, s.Readings, s.Now, &grant)
		if hold != nil {
			if out.Holds == nil {
				out.Holds = map[string]api.QueueHold{}
			}
			hold.Since = now
			hold.Inputs.Entry = c.entry.Version
			out.Holds[c.entry.UID] = *hold
			out.Waiting = append(out.Waiting, c.entry.Run)
			continue
		}
		grant.Since = now
		out.Leases = append(out.Leases, grant)
		leases = append(leases, entryVars(grant.QueueEntry))
		for i := range counts {
			counts[i].add(c.vars)
		}
		for _, r := range rs {
			r.Since = now
			out.Reservations = append(out.Reservations, r)
			for i := range counts {
				if counts[i].Name == r.Limit {
					counts[i].reserve(r)
				}
			}
		}
		rerank = p.ledgerOrder
	}
	out.Leased = len(out.Leases)
	out.Held = len(out.Waiting)
	return out
}

func (p *Policy) sort(q []candidate, leases []map[string]any) {
	for i := range q {
		c := &q[i]
		c.rank = nil
		c.rankErr = nil
		for _, e := range p.order {
			v, err := e.Render(map[string]any{varEntry: c.vars, "leases": leases})
			if err != nil {
				c.rankErr = err
				break
			}
			switch n := v.(type) {
			case int64:
				v = float64(n)
			case uint64:
				v = float64(n)
			case float64, string:
			default:
				c.rankErr = fmt.Errorf("order expression returned %T", v)
			}
			c.rank = append(c.rank, v)
		}
	}
	slices.SortFunc(q, func(a, b candidate) int {
		if n := slices.CompareFunc(a.rank, b.rank, rankCompare); n != 0 {
			return n
		}
		if n := a.entry.Since.Compare(b.entry.Since.Time); n != 0 {
			return n
		}
		return strings.Compare(a.entry.Run, b.entry.Run)
	})
}

func rankCompare(a, b any) int {
	x, xnum := a.(float64)
	y, ynum := b.(float64)
	switch {
	case xnum && ynum:
		return cmp.Compare(x, y)
	case xnum:
		return -1
	case ynum:
		return 1
	}
	return strings.Compare(fmt.Sprint(a), fmt.Sprint(b))
}

func (p *Policy) check(c candidate, vars map[string]any, counts []limitCounts, readings map[Source]Reading, now time.Time, grant *api.QueueLease) (*api.QueueHold, []api.QueueReservation) {
	if c.entry.InputError != "" {
		return &api.QueueHold{Reason: c.entry.InputError}, nil
	}
	if c.rankErr != nil {
		return &api.QueueHold{Reason: "order: " + c.rankErr.Error()}, nil
	}
	var created []api.QueueReservation
	for _, l := range counts {
		h, newRS, err := l.check(c.vars, slices.Contains(p.bypass, c.entry.Class))
		if err != nil {
			return &api.QueueHold{Limit: l.Name, Reason: fmt.Sprintf("limit %s: %s", l.Name, err)}, nil
		}
		if h != nil {
			return h, nil
		}
		created = append(created, newRS...)
	}
	for _, g := range p.gates {
		if !g.applies(c.entry.Class) {
			continue
		}
		reason := g.closed(vars, readings, grant, now)
		if reason != "" {
			return &api.QueueHold{Gate: g.Name, Reason: "gate " + g.Name + ": " + reason, Inputs: *grant.Inputs}, nil
		}
	}
	return nil, created
}

func (g gate) closed(vars map[string]any, readings map[Source]Reading, grant *api.QueueLease, now time.Time) string {
	if g.Tool != "" {
		key, err := g.source(vars)
		if err != nil {
			return err.Error()
		}
		r, ok := readings[key]
		if !ok {
			return "no reading yet"
		}
		at := r.At.UTC().Format(time.RFC3339Nano)
		if grant.Inputs.Gates == nil {
			grant.Inputs.Gates = map[string]string{}
		}
		grant.Inputs.Gates[g.Name] = at
		if now.Sub(r.At) > g.age {
			return fmt.Sprintf("last reading at %s is older than %s", at, g.MaxAge)
		}
		raw, err := json.Marshal(r.Result)
		if err != nil {
			return err.Error()
		}
		grant.Readings = append(grant.Readings, api.QueueGateReading{
			Gate: g.Name, Tool: g.Tool, Principal: r.Principal,
			Answer: &ext.JSON{Raw: history.BoundedArguments(raw)},
		})
		vars = maps.Clone(vars)
		vars["result"] = r.Result
	}
	pass, err := g.pass.Holds(vars)
	if err != nil {
		return err.Error()
	}
	if pass {
		return ""
	}
	v, err := g.reason.Render(vars)
	if err != nil {
		return err.Error()
	}
	if v == nil || v == "" {
		return "condition is false"
	}
	return fmt.Sprint(v)
}
