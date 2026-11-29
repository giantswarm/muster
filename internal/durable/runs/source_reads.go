package runs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/durable/call"
	"github.com/giantswarm/muster/v5/internal/durable/engine"
	"github.com/giantswarm/muster/v5/internal/durable/triggers"
)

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
	principalCtx, p, err := principalContext(ctx, src.Namespace)
	if err == nil {
		ctx = principalCtx
	} else if h := api.GetOrganizationPrincipals(); h != nil {
		p, _ = h.PrincipalOf(src.Namespace)
	}
	r, err := s.observe(ctx, src, p, err)
	if src.Reader != "" {
		s.retain(item{kindTrigger, types.NamespacedName{Namespace: src.Namespace, Name: src.Reader}}, map[types.NamespacedName]bool{{Namespace: src.Namespace, Name: r.Ref}: true})
	}
	return r, err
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
	hint := result[MetaNextPollMs]
	if meta, ok := result["_meta"].(map[string]any); ok && meta[MetaNextPollMs] != nil {
		hint = meta[MetaNextPollMs]
	}
	r.Interval = hintedInterval(hint, defaultEventPollInterval)
	return r, nil
}

// read reads one of a run's sources. A shared source, a named observation
// or a wait's own observe, reads as the namespace's organization principal,
// through the answers it shares with triggers, when the namespace has one;
// past deadline, only an answer read at or after it will do. Otherwise, and
// always for the follow of a task or the answer to a question, which muster
// started, it reads as muster.
func (c *Controller) read(ctx context.Context, ns string, a engine.Action, deadline time.Time) (triggers.Reading, error) {
	if a.Shared() {
		src := triggers.Source{Namespace: ns, Tool: a.Tool, Arguments: a.Args, NotBefore: deadline}
		if h := api.GetOrganizationPrincipals(); h != nil {
			if _, ok := h.PrincipalOf(ns); ok {
				return c.sources.Observe(ctx, src)
			}
		}
		return c.sources.observe(ctx, src, api.OrganizationPrincipal{}, nil)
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
	if ref == "muster.list_runs" && tool == "core_"+api.ProcedureRunList {
		ctx = context.WithValue(ctx, localRunReader{}, c.cfg.Namespace)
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
