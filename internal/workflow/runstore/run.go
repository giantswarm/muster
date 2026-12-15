package runstore

import (
	"encoding/json"
	"errors"
	"slices"
	"time"
)

// Status is where a run is in its life.
type Status string

// The statuses of a run. Queued, running and waiting runs are open; the
// others have ended.
const (
	// StatusQueued: no replica drives the run yet; the next one that claims
	// it starts or resumes it.
	StatusQueued Status = "queued"
	// StatusRunning: the replica holding the lease runs the run's steps.
	StatusRunning Status = "running"
	// StatusWaiting: the run waits for its wake time (WakeAt) and holds no
	// lease.
	StatusWaiting Status = "waiting"
	// StatusCompleted: every step ran; Result holds what the run returned.
	StatusCompleted Status = "completed"
	// StatusFailed: a step failed, or the run could not go on; Error says
	// why. A failed run can be retried.
	StatusFailed Status = "failed"
	// StatusCancelled: someone cancelled the run.
	StatusCancelled Status = "cancelled"
)

// Statuses are every status, in their order of life.
var Statuses = []Status{StatusQueued, StatusRunning, StatusWaiting, StatusCompleted, StatusFailed, StatusCancelled}

// Ended reports whether a run in status s has ended.
func (s Status) Ended() bool {
	return s == StatusCompleted || s == StatusFailed || s == StatusCancelled
}

// Valid reports whether s is one of Statuses.
func (s Status) Valid() bool {
	for _, v := range Statuses {
		if s == v {
			return true
		}
	}
	return false
}

// The kinds of starter.
const (
	// StarterPerson is a person signed in to muster.
	StarterPerson = "person"
	// StarterPrincipal is an organization principal.
	StarterPrincipal = "principal"
)

// Starter is who started a run, and what muster needs to act as them again
// when it resumes the run on another replica or after a restart. A run with
// no Kind was started by a caller muster knows nothing about (local mode
// without sign-in) and resumes the same way.
type Starter struct {
	// Kind is StarterPerson, StarterPrincipal or empty.
	Kind string `json:"kind,omitempty"`
	// Subject is the person's subject, or the principal's ("client:<id>").
	Subject string `json:"subject,omitempty"`
	// SessionID is the person's muster session (token family) the run acts
	// in: a resume rebuilds the person's identity from it.
	SessionID string `json:"sessionId,omitempty"`
	// Namespace is the organization principal's namespace: a resume acts as
	// that namespace's principal.
	Namespace string `json:"namespace,omitempty"`
}

// Run is one run of a Workflow.
type Run struct {
	ID        string
	Namespace string
	Workflow  string
	// Spec is the Workflow as it was when the run started (JSON).
	Spec json.RawMessage
	// Subject is what the run is about, such as an issue's URL; optional.
	Subject string
	// ParentID is the run that started this one; optional.
	ParentID string
	Status   Status
	// Input is the run's arguments (JSON), Result what it returned (JSON).
	Input  json.RawMessage
	Result json.RawMessage
	Error  string
	// Starter is who started the run; the run acts as them.
	Starter   Starter
	CreatedAt time.Time
	StartedAt *time.Time
	EndedAt   *time.Time
	// WakeAt is when a waiting run is due again; nil while it waits for
	// something else. A queued run with WakeAt is due then.
	WakeAt *time.Time
	// AwaitedChild is the child run a waiting run waits for. The child's
	// end makes the run due in the same write (Checkpoint), and a run that
	// starts to wait for a child that ended already is due at once.
	AwaitedChild string
	// LeaseOwner is the lease of the replica driving the run, until
	// LeaseUntil: a token of that replica's claim (or creation) of the run,
	// which every write of the run's driver must present.
	LeaseOwner      string
	LeaseUntil      *time.Time
	CancelRequested bool
	// State is the driver's execution state (JSON), opaque to the store.
	State json.RawMessage
	// Truncated is set when a payload of the run or of one of its steps was
	// cut to MaxPayloadBytes.
	Truncated bool
	// Limits are the concurrency limits the run counts against while it is
	// open and admitted; Held says which one holds a queued run back, empty
	// once it is admitted (Create).
	Limits []Limit
	Held   string
	// Subscriptions are the event subscriptions whose occurrences the run
	// receives as delivered events: those its event wait and its
	// cancelWhen use.
	Subscriptions []string
	// DryRun marks a run that holds every write it would make: it calls
	// only read-only tools and records the others as held steps.
	DryRun bool
}

// Clone returns a copy of r that shares no mutable memory with it.
func (r *Run) Clone() *Run {
	c := *r
	c.Spec = cloneRaw(r.Spec)
	c.Input = cloneRaw(r.Input)
	c.Result = cloneRaw(r.Result)
	c.State = cloneRaw(r.State)
	c.StartedAt = cloneTime(r.StartedAt)
	c.EndedAt = cloneTime(r.EndedAt)
	c.WakeAt = cloneTime(r.WakeAt)
	c.LeaseUntil = cloneTime(r.LeaseUntil)
	c.Limits = slices.Clone(r.Limits)
	c.Subscriptions = slices.Clone(r.Subscriptions)
	return &c
}

// Step is one step a run ran: a tool step, a sub-step of a forEach or
// parallel step, or an onFailure step. Steps are appended and never changed.
type Step struct {
	RunID string
	// Seq orders a run's steps from 1.
	Seq     int
	StepID  string
	Tool    string
	Status  string
	Attempt int
	// StartedAt and EndedAt are nil for a step that did not run (skipped).
	StartedAt *time.Time
	EndedAt   *time.Time
	// Input is the step's resolved arguments, Result what the tool returned
	// (JSON).
	Input  json.RawMessage
	Result json.RawMessage
	Error  string
	// StoredAs is the key the result is kept under for later steps.
	StoredAs  string
	Truncated bool
	// Held is what a dry run kept of a write it held instead of making
	// (JSON); nil for a step that was not held.
	Held json.RawMessage
}

// EventType is what happened to a run.
type EventType string

// The run event types.
const (
	EventStarted   EventType = "started"
	EventWaiting   EventType = "waiting"
	EventResumed   EventType = "resumed"
	EventCompleted EventType = "completed"
	EventFailed    EventType = "failed"
	EventCancelled EventType = "cancelled"
	// EventSignalled is a signal sent to the run; its data is
	// {"name": ..., "data": ...}. The run reads its signals from these
	// events, so a signal sent while a replica drives the run is never lost
	// to that replica's next checkpoint.
	EventSignalled EventType = "signalled"
	// EventDelivered is an occurrence of an MCP event the run received:
	// the one that started it, one for its subject while it was open, or
	// one of a subscription it waits on. Its data is {"subscription": ...,
	// "event": {eventId, name, timestamp, data}}.
	EventDelivered EventType = "delivered"
	// EventHeld is a queued run a concurrency limit holds back; its data
	// is {"reason": ...}.
	EventHeld EventType = "held"
)

// Event is a change of a run. Seq is assigned by the store, increasing
// across every run; Xid is the appending transaction's ID where the store
// keeps one (Postgres). Together they are the event's Position.
type Event struct {
	Seq       int64
	Xid       uint64
	RunID     string
	Namespace string
	Workflow  string
	Type      EventType
	At        time.Time
	// Data is a small JSON object with details, such as the error of a
	// failed run.
	Data json.RawMessage
	// Subject and ParentID are the run's, filled in by Events; appending
	// ignores them.
	Subject  string
	ParentID string
}

// ListOptions select and page runs, newest first. A run is listed when it
// is in one of Namespaces or was started by StartedBy; the other fields
// narrow that down.
type ListOptions struct {
	Namespaces []string
	StartedBy  string
	Workflow   string
	Status     Status
	Subject    string
	// ParentID selects the child runs of a run.
	ParentID string
	// DryRun selects the dry runs (true) or the live ones (false); nil
	// selects both.
	DryRun *bool
	// After is the cursor a previous page returned in Page.Next.
	After string
	// Limit bounds the page; DefaultListLimit when zero, at most
	// MaxListLimit.
	Limit int
}

// Page is one page of runs. Its runs carry no Spec, Input, Result or State:
// Get returns a run whole.
type Page struct {
	Runs []*Run
	// Next is the cursor of the next page, empty on the last one.
	Next string
}

// EventFilter selects run events in the order of their positions.
type EventFilter struct {
	// After is the position the events come after; zero reads from the
	// oldest event kept.
	After EventPosition
	// Upto is the last position read, a Head EventBounds returned; zero
	// reads up to the store's head. Events past the head are never read.
	Upto EventPosition
	// Namespaces and StartedBy select whose events are read, as ListOptions
	// select runs: the events of runs in one of Namespaces or started by
	// StartedBy. With neither, every run's events are read.
	Namespaces []string
	StartedBy  string
	// Namespace, Workflow and Subject narrow the runs down.
	Namespace string
	Workflow  string
	Subject   string
	// RunID narrows the events down to one run's, read in Seq order after
	// AfterSeq and up to its newest event; After and Upto do not apply.
	// Every event of a run is appended under the lock of its row, so they
	// commit in Seq order: a reader that goes on from the last Seq it read
	// misses none, and need not stop at the head.
	RunID    string
	AfterSeq int64
	Types    []EventType
	// Since selects the events that happened at or after it, when set.
	Since time.Time
	// Limit bounds the events returned; DefaultListLimit when zero, at most
	// MaxListLimit.
	Limit int
}

// OpenCount is how many open runs, dry or live, a workflow has in a status.
type OpenCount struct {
	Namespace string
	Workflow  string
	Status    Status
	DryRun    bool
	Count     int64
}

// Claimed is a run Claim handed to a replica, with the status it had.
type Claimed struct {
	Run *Run
	Was Status
}

// Page size bounds.
const (
	DefaultListLimit = 50
	MaxListLimit     = 1000
)

var (
	// ErrNotFound is returned for a run the store does not have.
	ErrNotFound = errors.New("workflow run not found")
	// ErrLeaseLost is returned by Checkpoint and Renew when the caller no
	// longer holds the run's lease: another replica claimed it.
	ErrLeaseLost = errors.New("the replica no longer holds the run's lease")
	// ErrInvalidCursor is returned for a cursor no page returned.
	ErrInvalidCursor = errors.New("invalid cursor")
)

func cloneRaw(b json.RawMessage) json.RawMessage {
	if b == nil {
		return nil
	}
	return append(json.RawMessage(nil), b...)
}

func cloneTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := *t
	return &v
}

// limitOf returns a usable page size for limit.
func limitOf(limit int) int {
	switch {
	case limit <= 0:
		return DefaultListLimit
	case limit > MaxListLimit:
		return MaxListLimit
	default:
		return limit
	}
}
