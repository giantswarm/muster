package runs

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/giantswarm/muster/v5/internal/durable/admission"
	"github.com/giantswarm/muster/v5/internal/durable/engine"
)

// Gate observations are shared by the Queues of one namespace, never across
// namespaces. Only source reads have a clock wake, on the injected clock; a
// successful read wakes admission.
type gateObservations struct {
	mu      sync.Mutex
	sources map[gateKey]*gateSource
}

// gateKey isolates gate readings by namespace, so organizations never share
// a gate's answer.
type gateKey struct {
	ns string
	admission.Source
}

type gateSource struct {
	readers map[item]bool
	dryOnly map[item]bool
	reading admission.Reading
	// trusted is whether a dry run believes the readOnlyHint of the tool
	// that gave reading; a dry reader sees only a trusted reading.
	trusted bool
}

func (c *Controller) removeGateReader(key item) {
	g := &c.gateReads
	g.mu.Lock()
	defer g.mu.Unlock()
	for src, s := range g.sources {
		if !s.readers[key] {
			continue
		}
		delete(s.readers, key)
		delete(s.dryOnly, key)
		if len(s.readers) == 0 {
			c.sources.retain(sourceItem(src.ns, src.Source), nil)
		}
	}
}

func (g *gateObservations) reset() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sources = nil
}

func sourceItem(ns string, src admission.Source) item {
	return item{kindGate, types.NamespacedName{Namespace: ns, Name: src.Tool + "\n" + src.Arguments}}
}

func (c *Controller) gateReadings(key item, want map[admission.Source]bool, dryOnly bool) map[admission.Source]admission.Reading {
	g := &c.gateReads
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.sources == nil {
		g.sources = map[gateKey]*gateSource{}
	}
	for src, s := range g.sources {
		if s.readers[key] && !want[src.Source] {
			delete(s.readers, key)
			delete(s.dryOnly, key)
			if len(s.readers) == 0 {
				c.sources.retain(sourceItem(src.ns, src.Source), nil)
			}
		}
	}
	out := map[admission.Source]admission.Reading{}
	for src := range want {
		k := gateKey{key.key.Namespace, src}
		s := g.sources[k]
		if s == nil {
			s = &gateSource{readers: map[item]bool{}, dryOnly: map[item]bool{}}
			g.sources[k] = s
		}
		if len(s.readers) == 0 || s.dryOnly[key] != dryOnly {
			c.enqueue(sourceItem(key.key.Namespace, src))
		}
		s.readers[key] = true
		s.dryOnly[key] = dryOnly
		if !s.reading.At.IsZero() && (!dryOnly || s.trusted) {
			out[src] = s.reading
		}
	}
	// Retain a bounded number of last answers across a gap between waiters.
	// A returning waiter can explain a stale reading even when its poll fails.
	const idleLimit = 256
	if len(g.sources) > idleLimit {
		var idle []gateKey
		for src, s := range g.sources {
			if len(s.readers) == 0 {
				idle = append(idle, src)
			}
		}
		slices.SortFunc(idle, func(a, b gateKey) int { return g.sources[a].reading.At.Compare(g.sources[b].reading.At) })
		for _, src := range idle[:max(0, len(idle)-idleLimit)] {
			delete(g.sources, src)
		}
	}
	return out
}

func (c *Controller) pollGate(ctx context.Context, it item) {
	tool, args, _ := strings.Cut(it.key.Name, "\n")
	src := gateKey{it.key.Namespace, admission.Source{Tool: tool, Arguments: args}}
	g := &c.gateReads
	g.mu.Lock()
	s := g.sources[src]
	active := s != nil && len(s.readers) > 0
	requireTrusted := active
	if s != nil {
		for reader := range s.readers {
			if !s.dryOnly[reader] {
				requireTrusted = false
				break
			}
		}
	}
	g.mu.Unlock()
	if !active || c.cfg.Fence.Check() != nil {
		return
	}
	var arguments map[string]any
	_ = json.Unmarshal([]byte(args), &arguments)
	// A gate reads through the same path as a run's named observations: as
	// the namespace's organization principal, sharing its answers, when the
	// namespace has one, and as muster otherwise.
	ctx, reader := readingFor(ctx, it)
	r, err := c.read(ctx, it.key.Namespace, engine.Action{Tool: tool, Args: arguments}, time.Time{}, requireTrusted)
	var reading admission.Reading
	if err == nil && r.Result != nil {
		// A shared answer is as old as its read, not as this poll.
		reading = admission.Reading{At: r.At, Result: r.Result, Principal: r.Principal}
	}
	trusted := c.trustsRef(ctx, it.key.Namespace, tool)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.sources[src] != s || len(s.readers) == 0 || ctx.Err() != nil {
		c.sources.retain(it, nil)
		return
	}
	if !reading.At.IsZero() {
		// Every reader is a Queue; a fresh reading re-evaluates its holds.
		s.reading, s.trusted = reading, trusted
		for reader := range s.readers {
			c.enqueue(reader)
		}
	}
	c.sources.retain(it, reader.seen)
}
