package runstore

import (
	"fmt"
	"strconv"
	"strings"
)

// EventPosition is a run event's place in the order Events reads events in:
// by the transaction that appended the event (Xid), then by its Seq.
//
// Seq alone cannot be followed. Postgres hands out sequence numbers as
// transactions append events, but the transactions commit in any order: a
// reader that has seen seq 12 can later find seq 11, and a cursor at 12 would
// pass it. A transaction older than the oldest one still open has ended, so
// every event it appended is final; read in transaction order and only up to
// that point, events are never found behind a cursor that passed them.
// Memory appends under one lock: its events carry no transaction (Xid 0) and
// are read in Seq order.
type EventPosition struct {
	// Xid is the appending transaction's ID, 0 when the store keeps none.
	Xid uint64
	Seq int64
}

// Position is the event's place in the order Events reads events in.
func (e Event) Position() EventPosition {
	return EventPosition{Xid: e.Xid, Seq: e.Seq}
}

// Before reports whether p comes before q.
func (p EventPosition) Before(q EventPosition) bool {
	if p.Xid != q.Xid {
		return p.Xid < q.Xid
	}
	return p.Seq < q.Seq
}

// IsZero reports whether p is the position before every event.
func (p EventPosition) IsZero() bool {
	return p == EventPosition{}
}

// String encodes p as ParseEventPosition reads it: the Seq alone for a
// position without a transaction, else "<xid>.<seq>".
func (p EventPosition) String() string {
	if p.Xid == 0 {
		return strconv.FormatInt(p.Seq, 10)
	}
	return strconv.FormatUint(p.Xid, 10) + "." + strconv.FormatInt(p.Seq, 10)
}

// ParseEventPosition reads a position String returned.
func ParseEventPosition(s string) (EventPosition, error) {
	xid, seq, withXid := strings.Cut(s, ".")
	if !withXid {
		xid, seq = "0", s
	}
	x, err := strconv.ParseUint(xid, 10, 64)
	if err != nil {
		return EventPosition{}, fmt.Errorf("%w: %q is no event position", ErrInvalidCursor, s)
	}
	n, err := strconv.ParseInt(seq, 10, 64)
	if err != nil || n < 0 {
		return EventPosition{}, fmt.Errorf("%w: %q is no event position", ErrInvalidCursor, s)
	}
	return EventPosition{Xid: x, Seq: n}, nil
}

// EventBounds is where a reader of Events stands.
type EventBounds struct {
	// Head is the newest position whose events are final: every event at or
	// before it has been appended, and an event appended from now on comes
	// after it. Events reads up to it.
	Head EventPosition
	// Pruned is the position of the newest event retention deleted, zero
	// while none was: a reader whose position is before it may have missed
	// events.
	Pruned EventPosition
}
