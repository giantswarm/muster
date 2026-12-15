package workflow

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// The subscriptions of the Workflows of organizations' namespaces. Each
// replica reads the Workflows (at start, whenever one changes, and every
// subscriptionSync), keeps which of their entries use which run-store
// subscription, and makes those in the run store, which shares one per key.
// A replica that holds a subscription's lease polls it
// (subscriptions_poll.go).

const (
	// subscriptionSync is how often a replica reads the Workflows'
	// subscriptions again, besides whenever one changes.
	subscriptionSync = 30 * time.Second
	// subscriptionRefresh is how often a replica marks the subscriptions
	// of the Workflows it read as used, which keeps them from being
	// dropped; one it did not know before it makes at once.
	subscriptionRefresh = 10 * time.Minute
	// subscriptionGrace is how long a subscription that no Workflow and no
	// open run uses is kept.
	subscriptionGrace = time.Hour
)

// trigger is an entry of a Workflow's subscriptions: an occurrence of its
// run-store subscription starts a run of the Workflow.
type trigger struct {
	workflow *api.Workflow
	sub      api.WorkflowSubscription
}

// subscriptions keeps this replica's view of the Workflows' subscriptions
// and polls the run-store subscriptions due on it.
type subscriptions struct {
	d *driver

	mu sync.Mutex
	// triggers are the Workflows' subscriptions by subscription key.
	triggers map[string][]trigger
	// unread are the namespaces whose Workflows the last read could not
	// list, and why: which runs their occurrences start is not known, so
	// their subscriptions deliver nothing until they are read.
	unread map[string]error
	// synced is when the Workflows were last read, refreshed when the
	// subscriptions were last all marked used.
	synced, refreshed time.Time
	// stale is set when a Workflow changed since the last read.
	stale bool

	slots chan struct{}
	polls sync.WaitGroup
}

// newSubscriptions returns the subscriptions of d's Workflows.
func newSubscriptions(d *driver) *subscriptions {
	return &subscriptions{d: d, stale: true, slots: make(chan struct{}, maxPolls)}
}

// changed notes that a Workflow changed: the next tick reads them again.
func (s *subscriptions) changed() {
	s.mu.Lock()
	s.stale = true
	s.mu.Unlock()
}

// tick reads the Workflows when they are due and polls the due
// subscriptions.
func (s *subscriptions) tick(ctx context.Context) {
	s.mu.Lock()
	due := s.stale || !s.d.now().Before(s.synced.Add(subscriptionSync))
	s.mu.Unlock()
	if due {
		s.sync(ctx)
	}
	s.poll(ctx)
}

// sync reads the Workflows of the organizations' namespaces and makes the
// run-store subscriptions their subscriptions need. A Workflow that does not
// validate, or whose namespace has no principal, subscribes to nothing. A
// namespace whose Workflows could not be listed keeps the subscriptions it
// had, and is unread until a read lists it.
func (s *subscriptions) sync(ctx context.Context) {
	var workflows []api.Workflow
	var unread map[string]error
	if s.d.cfg.workflows != nil {
		workflows, unread = s.d.cfg.workflows(ctx)
	}
	now := s.d.now()
	s.mu.Lock()
	known, refresh := s.triggers, !now.Before(s.refreshed.Add(subscriptionRefresh))
	s.stale = false
	s.mu.Unlock()

	triggers := map[string][]trigger{}
	for key, ts := range known {
		for _, t := range ts {
			if _, failed := unread[t.workflow.Namespace]; failed {
				triggers[key] = append(triggers[key], t)
			}
		}
	}
	var subs []*runstore.Subscription
	for _, wf := range workflows {
		if len(wf.Subscriptions) == 0 {
			continue
		}
		if err := validateLongSteps(&wf); err != nil {
			logging.Warn("WorkflowRuns", "Workflow %s/%s subscribes to nothing: %v", wf.Namespace, wf.Name, err)
			continue
		}
		starter, err := principalStarter(wf.Namespace)
		if err != nil {
			logging.Warn("WorkflowRuns", "Workflow %s/%s subscribes to nothing: %v", wf.Namespace, wf.Name, err)
			continue
		}
		for _, sub := range wf.Subscriptions {
			key, args, err := runstore.SubscriptionKey(wf.Namespace, starter, sub.Event, sub.Arguments, wf.DryRun)
			if err != nil {
				logging.Warn("WorkflowRuns", "Workflow %s/%s does not subscribe to %s: %v", wf.Namespace, wf.Name, sub.Event, err)
				continue
			}
			if _, made := triggers[key]; !made && (refresh || known[key] == nil) {
				subs = append(subs, &runstore.Subscription{Key: key, Namespace: wf.Namespace, Event: sub.Event, Arguments: args, Starter: starter})
			}
			workflow := wf
			triggers[key] = append(triggers[key], trigger{workflow: &workflow, sub: sub})
		}
	}
	if err := s.d.cfg.store.Subscribe(ctx, subs, now); err != nil {
		logging.Warn("WorkflowRuns", "Failed to subscribe to the Workflows' events: %v", err)
		s.changed()
		return
	}
	s.mu.Lock()
	s.triggers, s.unread, s.synced = triggers, unread, now
	if refresh {
		s.refreshed = now
	}
	s.mu.Unlock()
}

// unknownTriggers says why this replica does not know which runs an
// occurrence of sub starts, "" when it does: the Workflows of sub's
// namespace could not be read, or sub was made after this replica last read
// them -- by another replica, perhaps for a Workflow this one has not read.
// A subscription only a person's runs wait on is no Workflow's.
func (s *subscriptions) unknownTriggers(sub *runstore.Subscription) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err, ok := s.unread[sub.Namespace]; ok {
		return fmt.Sprintf("the Workflows of namespace %s could not be read, so which runs its occurrences start is not known: %v", sub.Namespace, err)
	}
	if sub.Starter.Kind == runstore.StarterPrincipal && sub.Cursor == nil && sub.CreatedAt.After(s.synced) {
		return "made after this replica last read the Workflows"
	}
	return ""
}

// triggersOf returns the Workflows' subscriptions that use subscription key.
func (s *subscriptions) triggersOf(key string) []trigger {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.triggers[key]
}

// syncedAt is when this replica last read the Workflows.
func (s *subscriptions) syncedAt() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.synced
}

// principalStarter is the organization principal of namespace, as the
// runs its Workflows' subscriptions start keep their starter.
func principalStarter(namespace string) (runstore.Starter, error) {
	principals := api.GetOrganizationPrincipals()
	if principals == nil {
		return runstore.Starter{}, errNoPrincipal(namespace)
	}
	p, ok := principals.PrincipalOf(namespace)
	if !ok {
		return runstore.Starter{}, errNoPrincipal(namespace)
	}
	return runstore.Starter{Kind: runstore.StarterPrincipal, Subject: p.Subject(), Namespace: namespace}, nil
}

// errNoPrincipal is the refusal of subscriptions in a namespace without a
// principal.
func errNoPrincipal(namespace string) error {
	return &noPrincipalError{namespace: namespace}
}

type noPrincipalError struct{ namespace string }

func (e *noPrincipalError) Error() string {
	return api.ErrSubscriptionsNeedOrganization + "; namespace " + e.namespace + " has none"
}
