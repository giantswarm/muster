package runs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"
	"time"

	"go.opentelemetry.io/otel/metric"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/clock"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/durable/triggers"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// One registry per leader term. Its mutex protects membership and schedules,
// never a network call. Each key serializes only its own upstream reads.
type sourceReads struct {
	c             *Controller
	mu            sync.Mutex
	entries       map[types.NamespacedName]*observation
	readers       map[item]map[types.NamespacedName]bool
	previous      map[types.NamespacedName]v1.ObservationStatus
	dirtyTriggers map[item]bool
	polls         metric.Int64Counter
}

type demand struct {
	min, max time.Duration
	deadline time.Time
}

type observation struct {
	poll                sync.Mutex
	spec                v1.ObservationSpec
	status              v1.ObservationStatus
	started             time.Time
	reading             triggers.Reading
	err                 error
	authorizationFailed bool
	readers             map[item]demand
	timer               clock.Timer
	due                 time.Time
	// pace is the interval of the last successful answer: a failing source
	// is polled at that pace, without a backoff.
	pace time.Duration
}

type readership struct {
	owner     item
	seen      map[types.NamespacedName]bool
	deadlines map[types.NamespacedName]time.Time
}
type readerContextKey struct{}

// One pass of the run's existing state machine declares its complete demand.
func readingFor(ctx context.Context, owner item) (context.Context, *readership) {
	r := &readership{owner: owner, seen: map[types.NamespacedName]bool{}, deadlines: map[types.NamespacedName]time.Time{}}
	return context.WithValue(ctx, readerContextKey{}, r), r
}

func (s *sourceReads) retain(reader item, keep map[types.NamespacedName]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key := range s.readers[reader] {
		if keep[key] {
			continue
		}
		e := s.entries[key]
		delete(s.readers[reader], key)
		delete(e.readers, reader)
		if e.timer != nil {
			e.timer.Stop()
			e.timer = nil
		}
		e.due = time.Time{}
		if len(e.readers) == 0 {
			delete(s.entries, key)
		} else {
			s.schedule(key, e)
		}
		s.c.enqueue(item{kindObservation, key})
	}
	if len(s.readers[reader]) == 0 {
		delete(s.readers, reader)
	}
}

func (s *sourceReads) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.entries {
		if e.timer != nil {
			e.timer.Stop()
		}
	}
	clear(s.previous)
	clear(s.dirtyTriggers)
	clear(s.entries)
	clear(s.readers)
}

func (s *sourceReads) schedule(key types.NamespacedName, e *observation) {
	if e.reading.At.IsZero() {
		return
	}
	var next time.Time
	for _, d := range e.readers {
		at := e.reading.At.Add(max(d.min, min(d.max, e.reading.Interval)))
		if d.deadline.After(e.started) && d.deadline.Before(at) {
			at = d.deadline
		}
		if next.IsZero() || at.Before(next) {
			next = at
		}
	}
	if next.Equal(e.due) {
		return
	}
	if e.timer != nil {
		e.timer.Stop()
	}
	e.due = next
	e.timer = s.c.wake(item{kindObservation, key}, next)
}

// observationKey scopes identical inputs to a namespace and the authority
// that may see the answer. An unavailable trigger principal cannot use the
// service identity's answer.
func observationKey(src triggers.Source, p api.OrganizationPrincipal) (types.NamespacedName, v1.ObservationSpec, error) {
	args, err := json.Marshal(src.Arguments)
	if err != nil {
		return types.NamespacedName{}, v1.ObservationSpec{}, err
	}
	server, tool := src.Server, ""
	if src.Tool != "" {
		server, tool = splitTool(src.Tool)
	}
	spec := v1.ObservationSpec{Server: server, Tool: tool, Event: src.Event, Cursor: src.Cursor, Arguments: &ext.JSON{Raw: args}}
	identity, err := json.Marshal(struct {
		Principal        api.OrganizationPrincipal
		MissingPrincipal bool
		Source           v1.ObservationSpec
	}{Principal: p, MissingPrincipal: src.Reader != "" && p.Namespace == "", Source: spec})
	if err != nil {
		return types.NamespacedName{}, v1.ObservationSpec{}, err
	}
	sum := sha256.Sum256(identity)
	key := types.NamespacedName{Namespace: src.Namespace, Name: "obs-" + hex.EncodeToString(sum[:16])}
	return key, spec, nil
}

func (s *sourceReads) subscribe(ctx context.Context, src triggers.Source, key types.NamespacedName, spec v1.ObservationSpec) (*observation, item) {
	scope, _ := ctx.Value(readerContextKey{}).(*readership)
	owner := item{kindTrigger, types.NamespacedName{Namespace: src.Namespace, Name: src.Reader}}
	if scope != nil {
		owner = scope.owner
		scope.seen[key] = true
		prior := scope.deadlines[key]
		if !prior.IsZero() && (src.NotBefore.IsZero() || prior.Before(src.NotBefore)) {
			src.NotBefore = prior
		}
		scope.deadlines[key] = src.NotBefore
	}
	d := demand{min: s.c.cfg.MinPollInterval, max: s.c.cfg.MaxPollInterval, deadline: src.NotBefore}
	if src.MinInterval > 0 {
		d.min = min(d.max, max(d.min, src.MinInterval))
	}
	if src.MaxInterval > 0 {
		d.max = max(d.min, min(d.max, src.MaxInterval))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[key]
	if e == nil {
		e = &observation{spec: spec, readers: map[item]demand{}}
		if status, ok := s.previous[key]; ok {
			e.status = status
			delete(s.previous, key)
		}
		s.entries[key] = e
	}
	if _, exists := e.readers[owner]; !exists {
		if s.readers[owner] == nil {
			s.readers[owner] = map[types.NamespacedName]bool{}
		}
		s.readers[owner][key] = true
		s.c.enqueue(item{kindObservation, key})
	}
	previous := e.readers[owner]
	e.readers[owner] = d
	if previous != d {
		s.schedule(key, e)
	}
	return e, owner
}

func (s *sourceReads) observe(ctx context.Context, src triggers.Source, p api.OrganizationPrincipal, authErr error) (triggers.Reading, error) {
	if src.Arguments == nil {
		src.Arguments = map[string]any{}
	}
	key, spec, err := observationKey(src, p)
	if err != nil {
		return triggers.Reading{}, err
	}
	e, owner := s.subscribe(ctx, src, key, spec)
	e.poll.Lock()
	defer e.poll.Unlock()
	s.mu.Lock()
	now := s.c.now()
	if (authErr != nil) == e.authorizationFailed && now.Before(e.due) && !e.reading.At.IsZero() {
		r, err := e.reading, e.err
		s.mu.Unlock()
		return r, err
	}
	s.mu.Unlock()
	var r triggers.Reading
	err = authErr
	if err == nil {
		s.polls.Add(ctx, 1, sourceLabels(key.Namespace, spec))
		r, err = s.read(ctx, src)
		if p.ClientID != "" {
			r.Principal = p.Subject()
		}
		if err != nil {
			s.c.failed(kindObservation, key, errPoll, err)
		}
	}
	r.At = s.c.now()
	if r.Interval <= 0 {
		r.Interval = DefaultPollInterval
		if src.Event != "" {
			r.Interval = defaultEventPollInterval
		}
	}
	r.Interval = max(s.c.cfg.MinPollInterval, min(s.c.cfg.MaxPollInterval, r.Interval))
	r.Ref = key.Name
	r.Started = now
	s.mu.Lock()
	defer s.mu.Unlock()
	if e != s.entries[key] {
		return r, err
	}
	if err == nil {
		e.pace = r.Interval
	} else if e.pace > 0 {
		r.Interval = e.pace
	}
	old := e.status.Condition
	kind, reason := "Observing", ""
	at := *readingTime(r.At)
	e.status.LastAttemptAt = readingTime(now)
	if err == nil {
		e.status.LastAnswerAt = &at
	} else {
		kind, reason = "Unobserved", err.Error()
	}
	if old == nil || old.Type != kind {
		since := at
		if err != nil {
			since = *e.status.LastAttemptAt
			if e.status.LastAnswerAt != nil {
				since = *e.status.LastAnswerAt
			}
		}
		e.status.Condition = &v1.TriggerCondition{Type: kind, Since: since}
	}
	e.status.Condition.Reason = reason
	if e.status.LastAnswerAt != nil {
		r.LastAnswer = e.status.LastAnswerAt.Time
	}
	if err != nil {
		r.UnobservedSince = e.status.Condition.Since.Time
	}
	e.started = now
	e.reading, e.err = r, err
	e.authorizationFailed = authErr != nil
	s.schedule(key, e)
	s.c.enqueue(item{kindObservation, key})
	// A deadline or a faster reader can discover a change before the others'
	// timers. Every subscriber consumes this answer at the same clock instant.
	for reader := range e.readers {
		if reader != owner && reader.key.Name != "" {
			s.wakeReader(reader)
		}
	}
	return r, err
}

// Called with the registry lock held; the workqueue serializes all wakes for a Trigger.
func (s *sourceReads) wakeReader(reader item) {
	if reader.kind == kindTrigger {
		s.dirtyTriggers[reader] = true
	}
	s.c.enqueue(reader)
}

func (s *sourceReads) consumeWake(reader item) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	fresh := s.dirtyTriggers[reader] || len(s.readers[reader]) == 0
	delete(s.dirtyTriggers, reader)
	return fresh
}

func (s *sourceReads) Release(namespace, name string) {
	s.retain(item{kindTrigger, types.NamespacedName{Namespace: namespace, Name: name}}, nil)
}

func (s *sourceReads) subscribed(reader item) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.readers[reader]) > 0
}
