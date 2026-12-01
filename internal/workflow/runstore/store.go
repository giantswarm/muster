package runstore

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Store keeps runs, their steps and their events. Every method is safe for
// concurrent use.
type Store interface {
	// Create inserts run and appends events for it. A run created as
	// running holds the lease of run.LeaseOwner.
	Create(ctx context.Context, run *Run, events ...Event) error

	// Get returns the run whole, or ErrNotFound.
	Get(ctx context.Context, id string) (*Run, error)

	// List returns a page of runs, newest first.
	List(ctx context.Context, opts ListOptions) (Page, error)

	// Steps returns the run's steps in order.
	Steps(ctx context.Context, runID string) ([]Step, error)

	// Checkpoint writes what the driver owns of run -- status, result,
	// error, started, ended and wake times, lease, state and the truncated
	// flag -- and appends steps and events, in one transaction and only
	// while owner holds the run's lease (ErrLeaseLost otherwise). It reports
	// whether someone asked to cancel the run.
	Checkpoint(ctx context.Context, owner string, run *Run, steps []Step, events []Event) (cancelRequested bool, err error)

	// Renew extends owner's lease on the run to until, and reports whether
	// someone asked to cancel the run (ErrLeaseLost when owner holds no
	// lease on it any more).
	Renew(ctx context.Context, runID, owner string, until time.Time) (cancelRequested bool, err error)

	// Claim leases up to limit due runs to owner until now+lease and marks
	// them running: queued runs, waiting runs whose wake time is past, and
	// running runs whose lease expired. Two replicas never claim the same
	// run, and a replica never claims a run whose lease it holds itself: a
	// replica names itself anew whenever it starts, so such a run is one it
	// still drives, its lease only late to be renewed.
	Claim(ctx context.Context, owner string, now time.Time, lease time.Duration, limit int) ([]Claimed, error)

	// Update changes a run under its row lock, whoever holds its lease, and
	// appends the events change returns: cancel and retry. It writes what
	// Checkpoint writes, the cancel request and the starter. An error from
	// change leaves the run as it was and is returned.
	Update(ctx context.Context, id string, change func(*Run) ([]Event, error)) (*Run, error)

	// Events returns the run events filter selects after filter.After, in
	// the order of their positions, up to the head: a reader that goes on
	// from the position of the last event it read never misses one that
	// was still being appended.
	Events(ctx context.Context, filter EventFilter) ([]Event, error)

	// EventBounds returns the head of the run events and the position of
	// the newest one retention deleted.
	EventBounds(ctx context.Context) (EventBounds, error)

	// OpenCounts counts the open runs by namespace, workflow and status.
	OpenCounts(ctx context.Context) ([]OpenCount, error)

	// Prune deletes the runs that ended before cutoff, with their steps and
	// events, and returns how many runs it deleted. Open runs are never
	// deleted.
	Prune(ctx context.Context, cutoff time.Time) (int, error)

	// Close releases the store's resources.
	Close()
}

// MaxPayloadBytes caps every payload a run or step keeps.
const MaxPayloadBytes = 256 * 1024

// TruncationMarker replaces a payload larger than MaxPayloadBytes.
const TruncationMarker = "[truncated: payload exceeded the run store's size limit]"

// Cap encodes v as JSON, replaced by TruncationMarker when it is larger than
// MaxPayloadBytes (or cannot be encoded); truncated reports the replacement.
// A nil v is a nil payload.
func Cap(v interface{}) (payload json.RawMessage, truncated bool) {
	if v == nil {
		return nil, false
	}
	raw, err := json.Marshal(v)
	if err == nil && len(raw) <= MaxPayloadBytes {
		return raw, false
	}
	marker, _ := json.Marshal(TruncationMarker)
	return marker, true
}

// cursor is a position in the newest-first order of runs.
type cursor struct {
	createdAt time.Time
	id        string
}

// encode returns the cursor as an opaque string.
func (c cursor) encode() string {
	raw := strconv.FormatInt(c.createdAt.UnixNano(), 10) + "/" + c.id
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// before reports whether a run created at createdAt with id comes after the
// cursor in the newest-first order.
func (c cursor) before(createdAt time.Time, id string) bool {
	if createdAt.Equal(c.createdAt) {
		return id < c.id
	}
	return createdAt.Before(c.createdAt)
}

// decodeCursor parses a cursor encode returned.
func decodeCursor(s string) (cursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return cursor{}, fmt.Errorf("%w: %v", ErrInvalidCursor, err)
	}
	nanos, id, ok := strings.Cut(string(raw), "/")
	if !ok || id == "" {
		return cursor{}, ErrInvalidCursor
	}
	n, err := strconv.ParseInt(nanos, 10, 64)
	if err != nil {
		return cursor{}, fmt.Errorf("%w: %v", ErrInvalidCursor, err)
	}
	return cursor{createdAt: time.Unix(0, n).UTC(), id: id}, nil
}
