package runs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"golang.org/x/sync/singleflight"
	"k8s.io/utils/lru"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/durable/call"
	"github.com/giantswarm/muster/v5/internal/durable/engine"
	"github.com/giantswarm/muster/v5/internal/durable/triggers"
)

// sourceReads shares on-demand reads within a leader term. Triggers and a
// run's shared sources use the same answer only when authenticated as the
// same principal.
type sourceReads struct {
	c       *Controller
	answers *lru.Cache
	flight  singleflight.Group
}
type sourceAnswer struct {
	reading triggers.Reading
	err     error
}

func principalContext(ctx context.Context, ns string) (context.Context, api.OrganizationPrincipal, error) {
	h := api.GetOrganizationPrincipals()
	if h == nil {
		return nil, api.OrganizationPrincipal{}, errors.New("organization principal is unavailable")
	}
	ctx, err := h.ActAs(ctx, ns)
	if err != nil {
		return nil, api.OrganizationPrincipal{}, err
	}
	p, ok := api.OrganizationPrincipalFromContext(ctx)
	if !ok || p.Namespace != ns {
		return nil, p, errors.New("source needs the namespace's organization principal")
	}
	return ctx, p, nil
}

func (s *sourceReads) Observe(ctx context.Context, src triggers.Source) (triggers.Reading, error) {
	ctx, p, err := principalContext(ctx, src.Namespace)
	if err != nil {
		return triggers.Reading{}, err
	}
	if src.Arguments == nil {
		src.Arguments = map[string]any{}
	}
	// The context's authority is part of the key. A change to its issuer,
	// client, namespace or toolset cannot reuse an earlier grant's reading.
	key, err := json.Marshal([]any{p, src.Tool, src.Server, src.Event, src.Cursor, src.Arguments})
	if err != nil {
		return triggers.Reading{}, err
	}
	v, err, _ := s.flight.Do(string(key), func() (any, error) {
		if old, ok := s.answers.Get(string(key)); ok {
			cached := old.(sourceAnswer)
			freshUntil := cached.reading.At.Add(src.Bounds(cached.reading.Interval))
			if s.c.now().Before(freshUntil) && !cached.reading.At.Before(src.NotBefore) {
				return cached, nil
			}
		}
		r, err := s.read(ctx, src)
		r.At = s.c.now()
		a := sourceAnswer{reading: r, err: err}
		s.answers.Add(string(key), a)
		return a, nil
	})
	if err != nil {
		return triggers.Reading{}, err
	}
	a := v.(sourceAnswer)
	return a.reading, a.err
}

func (s *sourceReads) read(ctx context.Context, src triggers.Source) (triggers.Reading, error) {
	if src.Event == "" {
		return s.c.readTool(ctx, src.Tool, src.Arguments)
	}
	var r triggers.Reading
	if err := s.c.cfg.Fence.Check(); err != nil {
		return r, err
	}
	p, ok := api.GetAggregator().(api.EventPoller)
	if !ok {
		return r, errors.New("events/poll is unavailable")
	}
	result, err := p.PollEvents(ctx, src.Server, src.Event, src.Arguments, src.Cursor)
	if err != nil {
		return r, err
	}
	r.Result = result
	r.More, _ = result["hasMore"].(bool)
	if ms, ok := number(result["nextPollMs"]); ok && ms > 0 {
		r.Interval = time.Duration(min(ms, float64((24*time.Hour).Milliseconds()))) * time.Millisecond
	}
	return r, nil
}

// read reads one of a run's sources. A shared source, a named observation
// or a wait's own observe, reads as the namespace's organization principal,
// through the answers it shares with triggers, when the namespace has one;
// past deadline, only an answer read at or after it will do. Otherwise, and
// always for the follow of a task or the answer to a question, which muster
// started, it reads as muster.
func (c *Controller) read(ctx context.Context, ns string, a engine.Action, deadline time.Time) (triggers.Reading, error) {
	if h := api.GetOrganizationPrincipals(); h != nil && a.Shared() {
		if _, ok := h.PrincipalOf(ns); ok {
			src := triggers.Source{Namespace: ns, Tool: a.Tool, Arguments: a.Args}
			if !c.now().Before(deadline) {
				src.NotBefore = deadline
			}
			r, err := c.sources.Observe(ctx, src)
			r.Interval = src.Bounds(r.Interval)
			return r, err
		}
	}
	return c.readTool(ctx, a.Tool, a.Args)
}

// readTool calls a served, read-only source tool once. A read that fails
// before the call is tried again after the default interval.
func (c *Controller) readTool(ctx context.Context, ref string, args map[string]any) (triggers.Reading, error) {
	r := triggers.Reading{At: c.now(), Interval: DefaultPollInterval}
	if err := c.cfg.Fence.Check(); err != nil {
		return r, err
	}
	tool, readOnly, ok := c.cfg.Tools.Resolve(splitTool(ref))
	if !ok {
		return r, fmt.Errorf("%s: source tool is unavailable", ref)
	}
	if !readOnly {
		return r, fmt.Errorf("%s: source requires readOnlyHint", ref)
	}
	res, err := trackedTools{c}.CallTool(ctx, tool, args)
	r.At, r.Interval = c.now(), pollInterval(res)
	switch {
	case err != nil:
		return r, fmt.Errorf("%s: %w", ref, err)
	case res == nil:
		return r, fmt.Errorf("%s: no answer", ref)
	case res.IsError:
		return r, fmt.Errorf("%s: %s", ref, textOf(res))
	}
	r.Result = answerOf(res)
	return r, nil
}

func (s *sourceReads) Notify(ctx context.Context, ns, ref string, args map[string]any, key string) error {
	ctx, _, err := principalContext(ctx, ns)
	if err != nil {
		return err
	}
	tool, _, ok := s.c.cfg.Tools.Resolve(splitTool(ref))
	if !ok {
		return fmt.Errorf("gap notification tool %s is unavailable", ref)
	}
	caller := call.Caller{Tool: s.c.cfg.Tools, Fence: s.c.cfg.Fence, Tries: 1}
	out, err := caller.Call(ctx, call.Request{Tool: tool, Args: args, Key: key})
	if err != nil {
		return err
	}
	if out.Class != call.OK || out.Answer == nil {
		return fmt.Errorf("%s: gap notification %s: %s", ref, out.Class, messageOf(out))
	}
	return nil
}
