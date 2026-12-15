package workflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/clock"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// Polling a subscription: the replica that holds its lease polls the event
// type as the subscription's principal through api.MCPEventPoller, which
// answers as muster answers its clients' events/poll: muster's own sources
// and the servers' events, as events/list names them for that principal.
// What the poll found is delivered in one transaction with the cursor
// (runstore.Store.Deliver). Push (events/stream) is not used: the server
// paces the polls with nextPollMs.

const (
	// maxPolls bounds the polls one replica runs at once.
	maxPolls = 8
	// pollLease is how long a replica holds a subscription it polls.
	pollLease = time.Minute
	// pollMaxEvents bounds the occurrences one poll asks for; a poll that
	// has more polls again at once.
	pollMaxEvents = 100
	// The interval between polls: the server's nextPollMs within
	// [minPollInterval, maxPollInterval], defaultPollInterval without one,
	// give or take a tenth.
	minPollInterval     = time.Second
	maxPollInterval     = 10 * time.Minute
	defaultPollInterval = 30 * time.Second
	// pollBackoff is the wait after a poll failed, doubled with each failure
	// in a row up to maxPollInterval.
	pollBackoff = 5 * time.Second
	// minResync bounds how often new subscriptions make a replica read the
	// Workflows again.
	minResync = 5 * time.Second
)

// poll claims as many due subscriptions as this replica has room for and
// polls each in its own goroutine. Nothing is polled before the Workflows
// were read: their subscriptions would start nothing.
func (s *subscriptions) poll(ctx context.Context) {
	room := cap(s.slots) - len(s.slots)
	if room == 0 || !s.d.cfg.ready() || s.syncedAt().IsZero() {
		return
	}
	claimed, err := s.d.cfg.store.ClaimSubscriptions(ctx, s.d.newLease(), s.d.now(), pollLease, room)
	if err != nil {
		logging.Warn("WorkflowRuns", "Failed to claim due event subscriptions: %v", err)
		return
	}
	for _, sub := range claimed {
		s.slots <- struct{}{}
		s.polls.Add(1)
		done := clock.Track("event-subscription")
		go func(sub *runstore.Subscription) {
			defer func() {
				<-s.slots
				s.polls.Done()
				done()
			}()
			s.pollOne(ctx, sub)
		}(sub)
	}
}

// pollOne polls a subscription this replica claimed and delivers what it
// found. A subscription polled for the first time that was made after this
// replica last read the Workflows -- by another replica, for a Workflow
// this one does not know yet -- has it read them first, at most every
// minResync. A subscription whose Workflows this replica does not know is
// held: neither polled nor moved past an occurrence, which would then
// start none of their runs.
func (s *subscriptions) pollOne(ctx context.Context, sub *runstore.Subscription) {
	if synced := s.syncedAt(); sub.Cursor == nil && sub.CreatedAt.After(synced) && !s.d.now().Before(synced.Add(minResync)) {
		s.sync(ctx)
	}
	now := s.d.now()
	if why := s.unknownTriggers(sub); why != "" {
		s.hold(ctx, sub, now, why)
		return
	}
	settlement := runstore.Settlement{At: now, Cursor: sub.Cursor}
	result, err := s.pollEvents(ctx, sub, now)
	if err != nil {
		settlement.Condition, settlement.Reason = runstore.SubscriptionUnobserved, err.Error()
		settlement.NextPoll = now.Add(backoff(sub.Failures + 1))
		logging.Debug("WorkflowRuns", "Polling %s of subscription %s failed: %v", sub.Event, sub.ID, err)
	} else {
		settlement.Success, settlement.Cursor = true, result.Cursor
		settlement.Condition = runstore.SubscriptionObserving
		if result.Truncated {
			settlement.Condition, settlement.Reason = runstore.SubscriptionGap, "the server lost occurrences since the subscription's cursor"
			logging.Warn("WorkflowRuns", "Subscription %s to %s has a gap: the server lost occurrences since its cursor", sub.ID, sub.Event)
		}
		settlement.NextPoll = now.Add(pollInterval(result.NextPollMs))
		if result.HasMore {
			settlement.NextPoll = now
		}
		settlement.Deliveries = s.deliveries(ctx, sub, result.Events)
	}
	out, err := s.d.cfg.store.Deliver(context.WithoutCancel(ctx), sub.LeaseOwner, sub.ID, settlement)
	switch {
	case errors.Is(err, runstore.ErrLeaseLost):
		logging.Debug("WorkflowRuns", "Subscription %s moved to another replica while this one polled it", sub.ID)
		return
	case err != nil:
		logging.Warn("WorkflowRuns", "Failed to deliver the occurrences of subscription %s to %s: %v", sub.ID, sub.Event, err)
		return
	}
	s.d.cfg.metrics.recordDelivered(ctx, sub.Event, out, settlement.Condition == runstore.SubscriptionGap)
	if len(out.Started) > 0 || out.Received > 0 {
		s.d.wakeWorker()
	}
}

// hold gives a subscription back unpolled, its cursor where it was, due
// again once the Workflows may have been read again: why says what this
// replica does not know of them. One whose Workflows could not be read says
// so in its condition.
func (s *subscriptions) hold(ctx context.Context, sub *runstore.Subscription, now time.Time, why string) {
	settlement := runstore.Settlement{At: now, Cursor: sub.Cursor, NextPoll: now.Add(minResync),
		Condition: sub.Condition, Reason: sub.Reason}
	s.mu.Lock()
	_, unread := s.unread[sub.Namespace]
	s.mu.Unlock()
	if unread {
		settlement.Condition, settlement.Reason = runstore.SubscriptionUnobserved, why
	}
	logging.Debug("WorkflowRuns", "Subscription %s to %s is not polled yet: %s", sub.ID, sub.Event, why)
	if _, err := s.d.cfg.store.Deliver(context.WithoutCancel(ctx), sub.LeaseOwner, sub.ID, settlement); err != nil && !errors.Is(err, runstore.ErrLeaseLost) {
		logging.Warn("WorkflowRuns", "Failed to give back subscription %s to %s: %v", sub.ID, sub.Event, err)
	}
}

// pollEvents polls a subscription as its principal. A subscription not
// polled before asks for the occurrences since it was made.
func (s *subscriptions) pollEvents(ctx context.Context, sub *runstore.Subscription, now time.Time) (*api.MCPEventPollResult, error) {
	poller := api.GetMCPEventPoller()
	if poller == nil {
		return nil, errors.New("muster serves no MCP events: the aggregator does not run")
	}
	asStarter, err := actAs(ctx, sub.Starter)
	if err != nil {
		return nil, err
	}
	var args map[string]any
	if err := json.Unmarshal(sub.Arguments, &args); err != nil {
		return nil, fmt.Errorf("the subscription's arguments are unreadable: %w", err)
	}
	maxEvents := pollMaxEvents
	req := api.MCPEventPollRequest{Name: sub.Event, Arguments: args, Cursor: sub.Cursor, MaxEvents: &maxEvents}
	if sub.Cursor == nil && sub.LastSuccess == nil {
		age := max(now.Sub(sub.CreatedAt), 0).Milliseconds() + 1
		req.MaxAgeMs = &age
	}
	return poller.PollMCPEvents(asStarter, req)
}

// deliveries are the occurrences a poll found, each with the runs it starts:
// one per Workflow subscription of sub whose when holds for it.
func (s *subscriptions) deliveries(ctx context.Context, sub *runstore.Subscription, occurrences []api.MCPEventOccurrence) []runstore.Delivery {
	triggers := s.triggersOf(sub.Key)
	out := make([]runstore.Delivery, 0, len(occurrences))
	for _, occ := range occurrences {
		event := eventView(occ)
		data, _ := runstore.Cap(map[string]interface{}{"subscription": sub.ID, "event": event})
		d := runstore.Delivery{EventID: eventID(occ), Data: data}
		for _, t := range triggers {
			start, ok := s.start(ctx, sub, t, event)
			if ok {
				d.Starts = append(d.Starts, start)
			}
		}
		out = append(out, d)
	}
	return out
}

// start is the run a Workflow's subscription starts for an occurrence, and
// false when its when does not hold or a template does not render (logged).
func (s *subscriptions) start(ctx context.Context, sub *runstore.Subscription, t trigger, event map[string]interface{}) (runstore.Start, bool) {
	we := s.d.cfg.executor
	execCtx := &executionContext{input: map[string]interface{}{}, variables: map[string]interface{}{}, results: map[string]interface{}{}, event: event}
	fail := func(what string, err error) (runstore.Start, bool) {
		logging.Warn("WorkflowRuns", "An occurrence of %s starts no run of %s/%s: %s: %v", sub.Event, t.workflow.Namespace, t.workflow.Name, what, err)
		return runstore.Start{}, false
	}
	if t.sub.When != "" {
		holds, err := we.holdsFor(t.sub.When, event, execCtx)
		if err != nil {
			return fail("when", err)
		}
		if !holds {
			return runstore.Start{}, false
		}
	}
	subject := ""
	if t.sub.Subject != "" {
		rendered, err := we.template.RenderGoTemplate(t.sub.Subject, we.templateContext(execCtx))
		if err != nil {
			return fail("subject", err)
		}
		subject = fmt.Sprint(rendered)
	}
	args, err := we.resolveArguments(t.sub.Args, execCtx)
	if err != nil {
		return fail("args", err)
	}
	start, err := s.d.queuedRun(ctx, enqueueRequest{Workflow: t.workflow, Input: args, Subject: subject, Starter: sub.Starter, Namespace: t.workflow.Namespace})
	if err != nil {
		return fail("run", err)
	}
	return start, true
}

// eventView is an occurrence as templates see it: .event.eventId, .name,
// .timestamp and .data.
func eventView(occ api.MCPEventOccurrence) map[string]interface{} {
	var data interface{}
	if len(occ.Data) > 0 {
		if err := json.Unmarshal(occ.Data, &data); err != nil {
			data = string(occ.Data)
		}
	}
	return map[string]interface{}{"eventId": occ.EventID, "name": occ.Name, "timestamp": occ.Timestamp, "data": data}
}

// eventID is an occurrence's eventId; one a server left out is named by
// what it carries.
func eventID(occ api.MCPEventOccurrence) string {
	if occ.EventID != "" {
		return occ.EventID
	}
	sum := sha256.Sum256([]byte(occ.Name + "\x00" + occ.Timestamp + "\x00" + string(occ.Data)))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// pollInterval is the wait before the next poll: the server's nextPollMs
// within bounds, give or take a tenth so subscriptions do not poll in step.
func pollInterval(nextPollMs *int64) time.Duration {
	d := defaultPollInterval
	if nextPollMs != nil {
		d = min(max(time.Duration(*nextPollMs)*time.Millisecond, minPollInterval), maxPollInterval)
	}
	return time.Duration(float64(d) * (0.9 + 0.2*rand.Float64())) //nolint:gosec // spreading polls needs no secure randomness
}

// backoff is the wait after the failures-th failed poll in a row.
func backoff(failures int) time.Duration {
	d := pollBackoff
	for i := 1; i < failures && d < maxPollInterval; i++ {
		d *= 2
	}
	return min(d, maxPollInterval)
}

// stopPolls waits a while for the polls this replica runs.
func (s *subscriptions) stopPolls() {
	finished := make(chan struct{})
	go func() {
		s.polls.Wait()
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(stopGrace):
	}
}
