package admission

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	api "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

var now = time.Date(2026, 11, 23, 9, 10, 0, 0, time.UTC)

func entry(name string, fields map[string]any) api.QueueEntry {
	b, err := json.Marshal(fields)
	if err != nil {
		panic(err)
	}
	return api.QueueEntry{Run: name, UID: name, Class: "starting", Since: metav1.NewTime(now.Add(-time.Minute)), Fields: &apiextensionsv1.JSON{Raw: b}}
}

func TestLimits(t *testing.T) {
	person := api.QueueLimit{Name: "items per person", Key: "entry.fields.owner", Max: ptr.To(1)}
	epic := api.QueueLimit{Name: "epics per person", Key: person.Key, Distinct: "entry.fields.epic", Max: ptr.To(1)}
	repo := api.QueueLimit{Name: "open Changes per repo", Key: "entry.fields.repos", Max: ptr.To(2)}
	e := func(name, group string, repos ...string) api.QueueEntry {
		if repos == nil {
			repos = []string{}
		}
		return entry(name, map[string]any{"owner": "alice", "epic": group, "repos": repos})
	}
	a := e("a", "one", "alpha", "alpha")
	b := e("b", "one", "alpha")
	other := e("candidate", "two", "beta", "alpha")
	repair := a
	repair.Class = "repair"
	reserved := epic
	reserved.ReserveUntilEnded = "group"
	rs := []api.QueueReservation{{Limit: epic.Name, Key: "alice", Value: "one", Procedure: "group", Since: metav1.NewTime(now.Add(-time.Hour))}}
	const full = "limit epics per person owner=alice 1/1"
	for _, tc := range []struct {
		name         string
		limits       []api.QueueLimit
		leases       []api.QueueEntry
		candidate    api.QueueEntry
		reservations []api.QueueReservation
		reason       string
		reserve      string
	}{
		{"disabled", []api.QueueLimit{{Name: person.Name, Key: person.Key}}, []api.QueueEntry{a, b}, other, nil, "", ""},
		{"zero", []api.QueueLimit{{Name: person.Name, Key: person.Key, Max: ptr.To(0)}}, nil, other, nil, "limit items per person owner=alice 0/0", ""},
		{"first limit and bypass lease counts", []api.QueueLimit{person, repo}, []api.QueueEntry{repair, b}, other, nil, "limit items per person owner=alice 2/1", ""},
		{"distinct sibling", []api.QueueLimit{epic}, []api.QueueEntry{a}, b, nil, "", ""},
		{"duplicate distinct values", []api.QueueLimit{epic}, []api.QueueEntry{a, b}, other, nil, full, ""},
		{"empty distinct value", []api.QueueLimit{epic}, []api.QueueEntry{a}, e("candidate", ""), nil, "", ""},
		{"list first full element", []api.QueueLimit{repo}, []api.QueueEntry{a, b}, other, nil, "limit open Changes per repo repos=alpha 2/2", ""},
		{"repeated key counted only once", []api.QueueLimit{repo}, []api.QueueEntry{a}, e("candidate", "", "alpha", "alpha"), nil, "", ""},
		{"empty list", []api.QueueLimit{repo}, []api.QueueEntry{a, b}, e("candidate", ""), nil, "", ""},
		{"first of two full keys", []api.QueueLimit{repo}, []api.QueueEntry{a, b, e("c", "", "beta"), e("d", "", "beta")}, other, nil, "limit open Changes per repo repos=beta 2/2", ""},
		{"reservation between leases", []api.QueueLimit{reserved}, nil, other, rs, full, "one"},
		{"admit into reservation", []api.QueueLimit{reserved}, nil, b, rs, "", "one"},
		{"create next reservation", []api.QueueLimit{reserved}, nil, other, nil, "", "two"},
		{"bypass limits", []api.QueueLimit{person, repo}, []api.QueueEntry{a, b}, repair, nil, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := Compile(api.QueueSpec{Limits: tc.limits, Bypass: []string{"repair"}})
			require.NoError(t, err)
			var leases []api.QueueLease
			for _, e := range tc.leases {
				leases = append(leases, api.QueueLease{QueueEntry: e})
			}
			st := p.Admit(Snapshot{Queued: []api.QueueEntry{tc.candidate}, Leases: leases, Reservations: tc.reservations, Now: now})
			if tc.reason == "" {
				require.Equal(t, len(tc.leases)+1, st.Leased)
				require.Empty(t, st.Holds)
			} else {
				require.Equal(t, len(tc.leases), st.Leased)
				require.Equal(t, tc.reason, st.Holds[tc.candidate.UID].Reason)
			}
			if tc.reserve != "" {
				require.Len(t, st.Reservations, 1)
				require.Equal(t, tc.reserve, st.Reservations[0].Value)
			}
		})
	}
}

func TestOrderAndBatch(t *testing.T) {
	makeEntry := func(name, class, group string, priority, minute int) api.QueueEntry {
		e := entry(name, map[string]any{"team": "one", "epic": group, "priority": priority})
		e.Class = class
		e.Since = metav1.NewTime(now.Add(time.Duration(minute) * time.Minute))
		return e
	}
	a := makeEntry("a", "starting", "E1", 1, 0)
	b := makeEntry("b", "starting", "E2", 2, 0)
	c := makeEntry("c", "starting", "E1", 3, 0)
	x := a
	x.Run, x.UID = "x", "x"
	older := x
	older.Since = metav1.NewTime(now.Add(-time.Minute))
	incident := c
	incident.Class = "incident"
	repair := b
	repair.Class = "repair"
	for _, tc := range []struct {
		name              string
		q                 []api.QueueEntry
		max               int
		dynamic           bool
		admitted, waiting []string
	}{
		{"class", []api.QueueEntry{a, repair, incident}, 1, false, []string{"c"}, []string{"b", "a"}},
		{"priority batch", []api.QueueEntry{c, b, a}, 2, false, []string{"a", "b"}, []string{"c"}},
		{"age", []api.QueueEntry{a, older}, 1, false, []string{"x"}, []string{"a"}},
		{"name", []api.QueueEntry{x, a}, 1, false, []string{"a"}, []string{"x"}},
		{"rerank after each grant", []api.QueueEntry{c, b, a}, 2, true, []string{"a", "c"}, []string{"b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			order := []string{"{'incident':0,'repair':1,'starting':2}[entry.class]"}
			if tc.dynamic {
				order = append(order, "leases.exists(l, l.fields.epic == entry.fields.epic) ? 0 : 1")
			}
			order = append(order, "entry.fields.priority")
			p, err := Compile(api.QueueSpec{Order: order, Limits: []api.QueueLimit{{Name: "runs", Key: "entry.fields.team", Max: &tc.max}}})
			require.NoError(t, err)
			s := Snapshot{Queued: tc.q, Now: now}
			got := p.Admit(s)
			var names []string
			for _, e := range got.Leases {
				names = append(names, e.Run)
			}
			require.Equal(t, tc.admitted, names)
			require.Equal(t, tc.waiting, got.Waiting)
			require.Equal(t, got, p.Admit(s))
		})
	}
}

func TestToolGate(t *testing.T) {
	g := api.QueueGate{Name: "capacity", Tool: "fixture.capacity", Args: &apiextensionsv1.JSON{Raw: []byte(`{"focus":"${ entry.fields.team }"}`)}, MaxAge: "2m", Pass: "result.available", Reason: "result.reason", AppliesTo: []string{"starting"}}
	const closed = "gate capacity: no runner free"
	a := entry("a", map[string]any{"team": "red"})
	b := entry("b", map[string]any{"team": "blue"})
	repair := a
	repair.Class = "repair"
	red := Source{Tool: g.Tool, Arguments: `{"focus":"red"}`}
	blue := Source{Tool: g.Tool, Arguments: `{"focus":"blue"}`}
	read := func(open bool, age time.Duration) Reading {
		return Reading{At: now.Add(-age), Result: map[string]any{"available": open, "reason": "no runner free"}}
	}
	for _, tc := range []struct {
		name       string
		q          []api.QueueEntry
		readings   map[Source]Reading
		all, limit bool
		reason     string
		leases     int
	}{
		{"closed", []api.QueueEntry{a}, map[Source]Reading{red: read(false, 0)}, false, false, closed, 0},
		{"exact age", []api.QueueEntry{a}, map[Source]Reading{red: read(true, 2*time.Minute)}, false, false, "", 1},
		{"stale", []api.QueueEntry{a}, map[Source]Reading{red: read(true, 2*time.Minute+time.Nanosecond)}, false, false, "gate capacity: last reading at 2026-11-23T09:07:59.999999999Z is older than 2m", 0},
		{"no reading", []api.QueueEntry{a}, nil, false, false, "gate capacity: no reading yet", 0},
		{"other arguments", []api.QueueEntry{a}, map[Source]Reading{blue: read(true, 0)}, false, false, "gate capacity: no reading yet", 0},
		{"independent candidate behind head", []api.QueueEntry{a, b}, map[Source]Reading{red: read(false, 0), blue: read(true, 0)}, false, false, closed, 1},
		{"limit before gate", []api.QueueEntry{a}, nil, false, true, "limit team team=red 0/0", 0},
		{"repair skips limit and inapplicable gate", []api.QueueEntry{repair}, nil, false, true, "", 1},
		{"all-class gate holds repair", []api.QueueEntry{repair}, map[Source]Reading{red: read(false, 0)}, true, true, closed, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate := g
			if tc.all {
				gate.AppliesTo = nil
			}
			spec := api.QueueSpec{Gates: []api.QueueGate{gate}, Bypass: []string{"repair"}}
			if tc.limit {
				spec.Limits = []api.QueueLimit{{Name: "team", Key: "entry.fields.team", Max: ptr.To(0)}}
			}
			p, err := Compile(spec)
			require.NoError(t, err)
			got := p.Admit(Snapshot{Queued: tc.q, Readings: tc.readings, Now: now})
			require.Equal(t, tc.leases, got.Leased)
			require.Equal(t, tc.reason, got.Holds["a"].Reason)
			if tc.reason == closed {
				require.Equal(t, now.Format(time.RFC3339), got.Holds["a"].Inputs.Gates["capacity"])
			}
		})
	}
}

func TestDecisionGate(t *testing.T) {
	const rule = `leases.filter(l,l.fields.repos.exists(r,r in entry.fields.repos)).all(l,
 size(l.fields.footprint)>0 && size(entry.fields.footprint)>0 &&
 !l.fields.footprint.exists(p,entry.fields.footprint.exists(q,
 p=='' || q=='' || p=='.' || q=='.' || p==q ||
 p.startsWith(q.endsWith('/')?q:q+'/') || q.startsWith(p.endsWith('/')?p:p+'/'))))`
	g := api.QueueGate{Name: "parallel-safe", Decide: "parallel-safe?", Rule: rule, Reason: "'overlap in '+entry.fields.repos.join(', ')"}
	p, err := Compile(api.QueueSpec{Gates: []api.QueueGate{g}})
	require.NoError(t, err)
	for _, tc := range []struct {
		name             string
		lease, candidate []string
		repo             string
		pass             bool
	}{
		{"file", []string{"p/file"}, []string{"p/file"}, "a", false},
		{"directory", []string{"p"}, []string{"p"}, "a", false},
		{"ancestor", []string{"p"}, []string{"p/sub"}, "a", false},
		{"descendant", []string{"p/sub"}, []string{"p"}, "a", false},
		{"trailing slash", []string{"p/"}, []string{"p/sub"}, "a", false},
		{"lexical sibling", []string{"p"}, []string{"p2"}, "a", true},
		{"other repo", []string{"p"}, []string{"p"}, "b", true},
		{"missing lease footprint", []string{}, []string{"cmd"}, "a", false},
		{"missing candidate footprint", []string{"cmd"}, []string{}, "a", false},
		{"empty repo", []string{"cmd"}, []string{}, "b", true},
		{"root", []string{"."}, []string{"cmd"}, "a", false},
		{"one overlapping pair", []string{"cmd", "docs"}, []string{"api", "docs/guide"}, "a", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := entry("l", map[string]any{"repos": []string{tc.repo}, "footprint": tc.lease})
			c := entry("c", map[string]any{"repos": []string{"a"}, "footprint": tc.candidate})
			st := p.Admit(Snapshot{Queued: []api.QueueEntry{c}, Leases: []api.QueueLease{{QueueEntry: l}}, Now: now})
			if tc.pass {
				require.Empty(t, st.Holds)
			} else {
				require.Equal(t, "gate parallel-safe: overlap in a", st.Holds["c"].Reason)
			}
		})
	}
}
