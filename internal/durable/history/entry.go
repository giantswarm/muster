package history

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Kind is what an entry records.
type Kind string

// The kinds of entries a run's history holds.
const (
	// KindEntered records that the run entered a state.
	KindEntered Kind = "entered"
	// KindCalled records a call to a tool and its answer: the tool, the
	// idempotency key, the principal it was made as and the outcome.
	KindCalled Kind = "called"
	// KindHeld records a call a dry run did not make: the tool, its
	// arguments and the answer the run continued with.
	KindHeld Kind = "held"
	// KindObserved records an observation that changed what the run sees.
	// An observation that changed nothing is not recorded.
	KindObserved Kind = "observed"
	// KindDecided records a decision: the rule that fired and its inputs.
	KindDecided Kind = "decided"
	// KindAnswered records a person's answer to a question the run asked.
	KindAnswered Kind = "answered"
	// KindSignalled records a signal delivered to the run: its name and
	// value.
	KindSignalled Kind = "signalled"
	// KindMigrated records that a new revision of the definition moved the
	// run from a state that revision dropped to the state it maps it to.
	KindMigrated Kind = "migrated"
	// KindEnded records that the run ended, with its outcome.
	KindEnded Kind = "ended"
	// KindWaitPassed records how long a wait whose deadline is estimated
	// from earlier runs took to hold: the estimates of later runs read it.
	KindWaitPassed Kind = "waitPassed"
)

// Entry is one event of a run.
type Entry struct {
	// RunUID is the UID of the run's custom resource. It identifies the
	// run's history and outlives the resource.
	RunUID string
	// Seq is the entry's position in its run's history, from 1. The run
	// assigns it and checkpoints it with the run's status before the entry
	// is appended, so the numbers have no gaps and an entry appended again
	// after a crash is the same entry.
	Seq int64
	// At is when the event happened, on muster's clock.
	At time.Time

	// Namespace, Run and Procedure name the run and its definition at the
	// time of the event; Revision is the definition's revision the run is
	// pinned to and Mode the mode it runs in (live or dryRun).
	Namespace string
	Run       string
	Procedure string
	Revision  string
	Mode      string

	Kind Kind
	// State is the state the event happened in; empty for none.
	State string
	// Step is the step of the state the event belongs to; empty for none.
	Step string
	// Attempt is the attempt of the state the event belongs to, from 1; zero
	// for none.
	Attempt int

	// Tool, Server, IdempotencyKey and Principal describe a call: the tool as
	// the definition names it, its MCPServer name, the key that makes a retry
	// of it a no-op and the subject it was made as.
	Tool           string
	Server         string
	Listed         *bool
	Destructive    *bool
	Idempotent     *bool
	IdempotencyKey string
	Principal      string
	// Outcome is the result in one word: ok, refusal, transient, not-read-only,
	// hint-not-trusted, not-listed, the end a run reached.
	Outcome string
	// Arguments holds the event's data as a JSON object: a call's evaluated
	// arguments, the values an observation changed to, a decision's rule and
	// inputs, an error. It must stay small; large values are not kept.
	Arguments json.RawMessage
	// ObservationVersions records the versions of the named observations read
	// when a dry run held a write, as a JSON object keyed by observation name.
	ObservationVersions json.RawMessage
}

// MaxArgumentsBytes bounds an entry's Arguments. A run keeps small values
// only; a larger one is summarised before it is recorded.
const MaxArgumentsBytes = 16 << 10

// BoundedArguments keeps the same size limit in the history and in the
// Queue ledger that holds a gate answer until its run can record it.
func BoundedArguments(raw json.RawMessage) json.RawMessage {
	if len(raw) <= MaxArgumentsBytes {
		return raw
	}
	return json.RawMessage(fmt.Sprintf(`{"tooLarge":true,"bytes":%d}`, len(raw)))
}

// ErrInvalidEntry is wrapped by the error Append returns for an entry that
// cannot be recorded as given.
var ErrInvalidEntry = errors.New("invalid history entry")

// Validate reports why e cannot be appended, or nil.
func (e Entry) Validate() error {
	switch {
	case e.RunUID == "":
		return fmt.Errorf("%w: no run UID", ErrInvalidEntry)
	case e.Seq < 1:
		return fmt.Errorf("%w: sequence number %d is not positive", ErrInvalidEntry, e.Seq)
	case e.Kind == "":
		return fmt.Errorf("%w: no kind", ErrInvalidEntry)
	case e.At.IsZero():
		return fmt.Errorf("%w: no time", ErrInvalidEntry)
	case e.Attempt < 0:
		return fmt.Errorf("%w: negative attempt %d", ErrInvalidEntry, e.Attempt)
	case len(e.Arguments) > MaxArgumentsBytes:
		return fmt.Errorf("%w: arguments of %d bytes exceed %d", ErrInvalidEntry, len(e.Arguments), MaxArgumentsBytes)
	case len(e.Arguments) > 0 && !json.Valid(e.Arguments):
		return fmt.Errorf("%w: arguments are not JSON", ErrInvalidEntry)
	case len(e.ObservationVersions) > MaxArgumentsBytes:
		return fmt.Errorf("%w: observation_versions of %d bytes exceed %d", ErrInvalidEntry, len(e.ObservationVersions), MaxArgumentsBytes)
	case len(e.ObservationVersions) > 0 && !json.Valid(e.ObservationVersions):
		return fmt.Errorf("%w: observation_versions are not JSON", ErrInvalidEntry)
	}
	return nil
}

// Store appends to and reads runs' histories.
type Store interface {
	// WaitDuration returns the nearest-rank quantile of the durations of the
	// waits that passed in the namespace's other runs of the Procedure, in
	// the state and step; zero when there are none.
	WaitDuration(ctx context.Context, namespace, procedureUID, state, step, excludeRun string, quantile float64) (time.Duration, error)
	// Append records entries, all or none. An entry whose run already has
	// an entry with its sequence number is skipped: it was appended before,
	// by the attempt that crashed after appending and before learning so.
	Append(ctx context.Context, entries ...Entry) error
	// List returns a run's entries in order.
	List(ctx context.Context, runUID string) ([]Entry, error)
}
