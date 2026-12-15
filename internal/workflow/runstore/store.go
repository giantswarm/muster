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
	// running holds the lease run.LeaseOwner names. A queued run with Limits
	// is admitted when each of its limits has room; else Create sets its
	// Held and appends a held event: no replica claims it until it is
	// admitted, when an admitted run of its workflow that shares a key
	// ends.
	Create(ctx context.Context, run *Run, events ...Event) error

	// ClaimRun leases the queued, admitted run id to owner (a lease token
	// of the caller's) until now+lease, marks it running and appends
	// events: the run a caller created queued to drive it inline. It
	// reports false, and changes nothing, when the run is not queued, is
	// held, or does not exist.
	ClaimRun(ctx context.Context, id, owner string, now time.Time, lease time.Duration, events ...Event) (*Run, bool, error)

	// Get returns the run whole, or ErrNotFound.
	Get(ctx context.Context, id string) (*Run, error)

	// List returns a page of runs, newest first.
	List(ctx context.Context, opts ListOptions) (Page, error)

	// Steps returns the run's steps in order.
	Steps(ctx context.Context, runID string) ([]Step, error)

	// Checkpoint writes what the driver owns of run -- status, result,
	// error, started, ended and wake times, the child it awaits, lease,
	// state, subscriptions and the truncated flag -- and appends steps and
	// events, in one transaction and only while owner is the run's lease
	// (ErrLeaseLost otherwise): a driver whose lease expired and was taken,
	// by another replica or by its own, writes nothing more. It reports
	// whether someone asked to cancel the run. A run with Limits that ends
	// admits the held runs its end makes room for. A run that ends makes
	// its waiting parent due, and a run that waits for an AwaitedChild that
	// ended is due at once: no child's end is lost between the two runs'
	// writes.
	Checkpoint(ctx context.Context, owner string, run *Run, steps []Step, events []Event) (cancelRequested bool, err error)

	// Renew extends the lease owner on the run to until, and reports
	// whether someone asked to cancel the run (ErrLeaseLost when owner is
	// not its lease any more).
	Renew(ctx context.Context, runID, owner string, until time.Time) (cancelRequested bool, err error)

	// Claim leases up to limit due runs to owner, a lease token new to this
	// claim, until now+lease and marks them running: queued runs, waiting
	// runs whose wake time is past, and running runs whose lease expired.
	// Two replicas never claim the same run. It never claims a run skip
	// names: the caller still drives those, their leases only late to be
	// renewed. A run whose lease the caller held but no longer drives -- a
	// write of it failed -- is claimed again once that lease expired.
	Claim(ctx context.Context, owner string, now time.Time, lease time.Duration, limit int, skip []string) ([]Claimed, error)

	// Update changes a run under its row lock, whoever holds its lease, and
	// appends the events change returns: cancel and retry. It writes what
	// Checkpoint writes, the cancel request and the starter. An error from
	// change leaves the run as it was and is returned. A run with Limits
	// that ends admits held runs as Checkpoint does; one that change opens
	// again (retry) is admitted or held as Create does. A run change ends
	// makes its waiting parent due, as Checkpoint does.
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
	// events, and the deliveries recorded before cutoff, and returns how
	// many runs it deleted. Open runs are never deleted.
	Prune(ctx context.Context, cutoff time.Time) (int, error)

	// Subscribe creates the subscriptions whose keys do not exist yet, due
	// at once, marks every one as used at now, and fills each in as the
	// store keeps it.
	Subscribe(ctx context.Context, subs []*Subscription, now time.Time) error

	// ClaimSubscriptions leases up to limit due subscriptions to owner
	// until now+lease, oldest due first; a leased one is due again when its
	// lease expires.
	ClaimSubscriptions(ctx context.Context, owner string, now time.Time, lease time.Duration, limit int) ([]*Subscription, error)

	// Deliver settles a poll of subscription id, in one transaction and
	// only while owner holds its lease (ErrLeaseLost otherwise): each
	// occurrence not delivered before starts its runs (Delivery) and is
	// appended as a delivered event to the open runs subscribed to it,
	// waking those that wait; then the subscription keeps the
	// settlement's cursor and condition and gives up its lease.
	Deliver(ctx context.Context, owner, id string, s Settlement) (Delivered, error)

	// Subscriptions returns every subscription.
	Subscriptions(ctx context.Context) ([]*Subscription, error)

	// DropSubscriptions deletes, with their deliveries, the subscriptions
	// no one used since unusedSince that no open run is subscribed to, and
	// returns how many it deleted.
	DropSubscriptions(ctx context.Context, unusedSince time.Time) (int, error)

	// Now is the store's current time. Replicas that share a store time
	// their runs by it, so a replica whose own clock is off neither takes
	// leases that have not expired nor keeps ones that have.
	Now(ctx context.Context) (time.Time, error)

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
