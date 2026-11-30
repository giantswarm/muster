package runs

import (
	"context"
	"errors"
	"sync"

	"github.com/giantswarm/muster/v5/internal/durable/history"
)

// fence is a leader.Fence that is open until closed.
type fence struct {
	mu  sync.Mutex
	err error
}

func (f *fence) Check() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

func (f *fence) set(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

// flakyHistory fails every append while failing is set.
type flakyHistory struct {
	history.Store
	mu      sync.Mutex
	failing bool
}

func (f *flakyHistory) Append(ctx context.Context, entries ...history.Entry) error {
	f.mu.Lock()
	failing := f.failing
	f.mu.Unlock()
	if failing {
		return errors.New("the database is away")
	}
	return f.Store.Append(ctx, entries...)
}

func (f *flakyHistory) fail(failing bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failing = failing
}
