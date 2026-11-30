package admission

import (
	"fmt"
	"slices"

	api "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

func (l limit) dimensions(entry map[string]any) ([]string, string, error) {
	vars := map[string]any{varEntry: entry}
	k, err := l.key.Render(vars)
	if err != nil {
		return nil, "", err
	}
	var keys []string
	values, ok := k.([]any)
	if !ok {
		values = []any{k}
	}
	for _, v := range values {
		s, err := dimension(v)
		if err != nil {
			return nil, "", err
		}
		if !slices.Contains(keys, s) {
			keys = append(keys, s)
		}
	}
	if l.distinct == nil {
		return keys, "", nil
	}
	v, err := l.distinct.Render(vars)
	if err != nil {
		return nil, "", err
	}
	d, err := dimension(v)
	return keys, d, err
}

func dimension(v any) (string, error) {
	switch v.(type) {
	case nil:
		return "", nil
	case string, float64, int64, uint64, bool:
		return fmt.Sprint(v), nil
	}
	return "", fmt.Errorf("expected a scalar dimension, got %T", v)
}

// Limit counts are indexed once per snapshot. A grant updates the same
// counts before the next candidate is considered.
type limitCounts struct {
	limit
	keys map[string]*bucket
	err  error
}

type bucket struct {
	leases   int
	distinct map[string]bool
	reserved map[string]bool
}

func (p *Policy) countLeases(leases []map[string]any, rs []api.QueueReservation) []limitCounts {
	var all []limitCounts
	for _, l := range p.limits {
		if l.Max == nil {
			continue
		}
		c := limitCounts{limit: l, keys: map[string]*bucket{}}
		for _, lease := range leases {
			c.add(lease)
		}
		for _, r := range rs {
			if r.Limit == l.Name && r.Procedure == l.ReserveUntilEnded {
				c.reserve(r)
			}
		}
		all = append(all, c)
	}
	return all
}

func (c *limitCounts) bucket(key string) *bucket {
	b := c.keys[key]
	if b == nil {
		b = &bucket{distinct: map[string]bool{}, reserved: map[string]bool{}}
		c.keys[key] = b
	}
	return b
}

func (c *limitCounts) reserve(r api.QueueReservation) {
	b := c.bucket(r.Key)
	b.distinct[r.Value] = true
	b.reserved[r.Value] = true
}

func (c *limitCounts) add(entry map[string]any) {
	keys, value, err := c.dimensions(entry)
	if err != nil {
		c.err = err
		return
	}
	for _, k := range keys {
		b := c.bucket(k)
		b.leases++
		if value != "" {
			b.distinct[value] = true
		}
	}
}

func (c limitCounts) check(entry map[string]any, bypass bool) (*api.QueueHold, []api.QueueReservation, error) {
	if bypass && c.ReserveUntilEnded == "" {
		return nil, nil, nil
	}
	keys, value, err := c.dimensions(entry)
	if err != nil && bypass {
		return nil, nil, nil
	}
	if err != nil || c.distinct != nil && value == "" {
		return nil, nil, err
	}
	if c.err != nil && !bypass {
		return nil, nil, c.err
	}
	var created []api.QueueReservation
	for _, key := range keys {
		b := c.bucket(key)
		count := b.leases
		if c.distinct != nil {
			count = len(b.distinct)
		}
		if !bypass && !b.distinct[value] && count >= *c.Max {
			return &api.QueueHold{Limit: c.Name, Reason: fmt.Sprintf("limit %s %s=%s %d/%d", c.Name, c.label, key, count, *c.Max)}, nil, nil
		}
		if c.ReserveUntilEnded != "" && !b.reserved[value] {
			created = append(created, api.QueueReservation{Limit: c.Name, Key: key, Value: value, Procedure: c.ReserveUntilEnded})
		}
	}
	return nil, created, nil
}
