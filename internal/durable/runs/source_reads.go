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

// checkSource refuses a source tool of namespace ns that is served but not
// annotated read-only, and, when requireTrusted is set (a dry run's source),
// one whose server is not trusted to declare readOnlyHint. An unserved tool
// passes: its read fails as unavailable.
func (c *Controller) checkSource(ns, ref string, requireTrusted bool) error {
	if ref == "" {
		return nil
	}
	server, tool := splitTool(ref)
	info, listed := c.cfg.Tools.Resolve(ns, server, tool)
	if !listed {
		return nil
	}
	if !info.ReadOnly {
		return &triggers.SourceRefusedError{
			Reason:  triggers.ReasonNotReadOnly,
			Tool:    ref,
			Message: fmt.Sprintf("%s: readOnlyHint is false", ref),
		}
	}
	if requireTrusted && !c.isTrustedServer(server) {
		return &triggers.SourceRefusedError{
			Reason:  triggers.ReasonHintNotTrusted,
			Tool:    ref,
			Message: fmt.Sprintf("%s: server %s is not in procedures.dryRun.trustedServers", ref, server),
		}
	}
	return nil
}

// Observe reads a shared source as the namespace's organization principal.
// A failed ActAs still keys the reading by the configured principal, so the
// failure shows on the same Observation its successful reads use.
func (s *sourceReads) Observe(ctx context.Context, src triggers.Source) (triggers.Reading, error) {
	if err := s.c.checkSource(src.Namespace, src.Tool, src.RequireTrusted); err != nil {
		return triggers.Reading{At: s.c.now(), Interval: DefaultPollInterval}, err
	}
	asPrincipal, p, err := s.c.cfg.Tools.ActAs(ctx, src.Namespace)
	if err == nil {
		ctx = asPrincipal
	}
	r, err := s.observe(ctx, src, p, err)
	if src.Reader != "" {
		s.retain(item{kindTrigger, types.NamespacedName{Namespace: src.Namespace, Name: src.Reader}}, map[types.NamespacedName]bool{{Namespace: src.Namespace, Name: r.Ref}: true})
	}
	return r, err
}

func (s *sourceReads) read(ctx context.Context, src triggers.Source) (triggers.Reading, error) {
	if src.Event == "" {
		return s.c.readTool(ctx, src.Namespace, src.Tool, src.Arguments)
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
func (c *Controller) read(ctx context.Context, ns string, a engine.Action, deadline time.Time, requireTrusted bool) (triggers.Reading, error) {
	if err := c.checkSource(ns, a.Tool, requireTrusted); err != nil {
		return triggers.Reading{At: c.now(), Interval: DefaultPollInterval}, err
	}
	if a.Shared() {
		src := triggers.Source{Namespace: ns, Tool: a.Tool, Arguments: a.Args, NotBefore: deadline, RequireTrusted: requireTrusted}
		if _, ok := c.cfg.Tools.Principal(ns); ok {
			return c.sources.Observe(ctx, src)
		}
		return c.sources.observe(ctx, src, api.OrganizationPrincipal{}, nil)
	}
	return c.readTool(ctx, ns, a.Tool, a.Args)
}

// readTool calls a served, read-only source tool once. A read that fails
// before the call is tried again after the default interval.
func (c *Controller) readTool(ctx context.Context, ns, ref string, args map[string]any) (triggers.Reading, error) {
	r := triggers.Reading{At: c.now(), Interval: DefaultPollInterval}
	if err := c.cfg.Fence.Check(); err != nil {
		return r, err
	}
	server, toolName := splitTool(ref)
	tool, ok := c.cfg.Tools.Resolve(ns, server, toolName)
	if !ok {
		return r, fmt.Errorf("%s: source tool is unavailable", ref)
	}
	if !tool.ReadOnly {
		return r, &triggers.SourceRefusedError{
			Reason:  triggers.ReasonNotReadOnly,
			Tool:    ref,
			Message: fmt.Sprintf("%s: readOnlyHint is false", ref),
		}
	}
	res, err := (&trackedTools{c: c}).CallTool(ctx, tool.Exposed, args)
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
	ctx, _, err := s.c.cfg.Tools.ActAs(ctx, ns)
	if err != nil {
		return err
	}
	server, toolName := splitTool(ref)
	tool, ok := s.c.cfg.Tools.Resolve(ns, server, toolName)
	if !ok {
		return fmt.Errorf("gap notification tool %s is unavailable", ref)
	}
	caller := call.Caller{Tool: s.c.cfg.Tools, Fence: s.c.cfg.Fence, Tries: 1}
	out, err := caller.Call(ctx, call.Request{Tool: tool.Exposed, Args: args, Key: key})
	if err != nil {
		return err
	}
	if out.Class != call.OK || out.Answer == nil {
		return fmt.Errorf("%s: gap notification %s: %s", ref, out.Class, messageOf(out))
	}
	return nil
}
