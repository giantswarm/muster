package runstore

import (
	"context"
	"time"
)

// Observed returns store with observe called with the events each write
// appended, once the write succeeded: followers of the run events on this
// replica learn of them without polling. observe runs on the writer's
// goroutine and must not block.
func Observed(store Store, observe func([]Event)) Store {
	return &observed{Store: store, observe: observe}
}

// observed is the Store Observed returns.
type observed struct {
	Store
	observe func([]Event)
}

// Create implements Store.
func (o *observed) Create(ctx context.Context, run *Run, events ...Event) error {
	if err := o.Store.Create(ctx, run, events...); err != nil {
		return err
	}
	o.appended(events)
	return nil
}

// ClaimRun implements Store.
func (o *observed) ClaimRun(ctx context.Context, id, owner string, now time.Time, lease time.Duration, events ...Event) (*Run, bool, error) {
	run, ok, err := o.Store.ClaimRun(ctx, id, owner, now, lease, events...)
	if ok {
		o.appended(events)
	}
	return run, ok, err
}

// Checkpoint implements Store.
func (o *observed) Checkpoint(ctx context.Context, owner string, run *Run, steps []Step, events []Event) (bool, error) {
	cancelRequested, err := o.Store.Checkpoint(ctx, owner, run, steps, events)
	if err == nil {
		o.appended(events)
	}
	return cancelRequested, err
}

// Update implements Store.
func (o *observed) Update(ctx context.Context, id string, change func(*Run) ([]Event, error)) (*Run, error) {
	var events []Event
	run, err := o.Store.Update(ctx, id, func(r *Run) ([]Event, error) {
		var err error
		events, err = change(r)
		return events, err
	})
	if err == nil {
		o.appended(events)
	}
	return run, err
}

func (o *observed) appended(events []Event) {
	if len(events) > 0 {
		o.observe(events)
	}
}
