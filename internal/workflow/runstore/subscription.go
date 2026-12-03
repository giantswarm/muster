package runstore

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"time"
)

// The conditions of a subscription.
const (
	// SubscriptionObserving: its last poll succeeded and nothing was
	// missed since.
	SubscriptionObserving = "observing"
	// SubscriptionUnobserved: its polls fail; Reason says why.
	SubscriptionUnobserved = "unobserved"
	// SubscriptionGap: a poll came back truncated, the server having lost
	// occurrences since the cursor; polling goes on from where it resumed.
	SubscriptionGap = "gap"
)

// Subscription is a subscription to an MCP event type that muster polls on
// behalf of the Workflows that start runs on it (their subscriptions) and of
// the runs that wait on it. One is shared by everyone who names the same event type with
// the same arguments in the same namespace, polling as the same principal
// (SubscriptionKey). A replica polls it while it holds its lease.
type Subscription struct {
	ID  string
	Key string
	// Namespace is the namespace of the Workflows and runs that use it.
	Namespace string
	// Event is the event type, as events/list names it for Starter.
	Event string
	// Arguments are the subscription's arguments (JSON object).
	Arguments json.RawMessage
	// Starter is who muster polls as: the namespace's organization
	// principal, or whoever started a run that waits on it.
	Starter Starter
	// Cursor is where the next poll goes on from; nil before the first
	// poll, which starts from now.
	Cursor *string
	// NextPoll is when the subscription is due to be polled.
	NextPoll time.Time
	// LastSuccess is when a poll last succeeded.
	LastSuccess *time.Time
	// Condition, Since and Reason say how well the subscription is
	// observed: SubscriptionObserving, SubscriptionUnobserved or
	// SubscriptionGap, since when, and why.
	Condition string
	Since     *time.Time
	Reason    string
	// Failures counts the polls that failed in a row, for the backoff.
	Failures int
	// UsedAt is when a Workflow or run last said it uses the subscription;
	// one no one used for a while, and that no open run waits on, is
	// dropped (DropSubscriptions).
	UsedAt     time.Time
	CreatedAt  time.Time
	LeaseOwner string
	LeaseUntil *time.Time
}

// Clone returns a copy of s that shares no mutable memory with it.
func (s *Subscription) Clone() *Subscription {
	c := *s
	c.Arguments = cloneRaw(s.Arguments)
	if s.Cursor != nil {
		cursor := *s.Cursor
		c.Cursor = &cursor
	}
	c.LastSuccess, c.Since, c.LeaseUntil = cloneTime(s.LastSuccess), cloneTime(s.Since), cloneTime(s.LeaseUntil)
	return &c
}

// SubscriptionKey is the key of a subscription: its namespace, who polls
// it, the event type and its arguments, as canonical JSON (encoding/json
// sorts the keys of maps), and whether it starts dry runs. A dry Workflow's
// subscriptions subscribe apart from a live one's, so a Workflow that goes
// live polls afresh, from a cursor of its own; a live key is what it was
// before dry runs.
func SubscriptionKey(namespace string, starter Starter, event string, arguments map[string]any, dryRun bool) (string, json.RawMessage, error) {
	if arguments == nil {
		arguments = map[string]any{}
	}
	args, err := json.Marshal(arguments)
	if err != nil {
		return "", nil, err
	}
	parts := []any{namespace, starter.Kind, starter.Subject, starter.Namespace, event, json.RawMessage(args)}
	if dryRun {
		parts = append(parts, "dryRun")
	}
	raw, err := json.Marshal(parts)
	if err != nil {
		return "", nil, err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), args, nil
}

// Delivery is one occurrence a poll of a subscription found, and the runs it
// starts.
type Delivery struct {
	// EventID is the occurrence's eventId: a subscription delivers each
	// once.
	EventID string
	// Data is the data of the delivered event the occurrence appends to
	// runs.
	Data json.RawMessage
	// Starts are the runs it starts. Each is created unless an open run of
	// its workflow in its namespace has its subject: that run gets the
	// delivered event instead. A run created gets it too.
	Starts []Start
}

// Start is a run an occurrence starts, queued (or failed, when its input
// does not validate), and the events it is created with.
type Start struct {
	Run    *Run
	Events []Event
}

// Settlement is how a poll of a subscription ended: what the subscription
// keeps of it, and the occurrences it found.
type Settlement struct {
	Cursor *string
	// NextPoll is when the subscription is due again.
	NextPoll time.Time
	// Success marks a poll that succeeded, at At.
	Success bool
	At      time.Time
	// Condition and Reason are the subscription's condition now; a
	// condition that changed starts at At.
	Condition string
	Reason    string
	// Deliveries are the occurrences found, in order.
	Deliveries []Delivery
}

// Delivered is what Deliver did.
type Delivered struct {
	// Occurrences counts the occurrences not delivered before.
	Occurrences int
	// Started are the runs it created.
	Started []*Run
	// Received counts the delivered events appended to runs that were
	// open already: the open run of a subject, the runs waiting on the
	// subscription.
	Received int
}

// subscribed reports whether run receives the occurrences of subscription
// id.
func subscribed(run *Run, id string) bool {
	return slices.Contains(run.Subscriptions, id)
}
