package runs

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/giantswarm/muster/v5/internal/durable/engine"
	"github.com/giantswarm/muster/v5/internal/durable/history"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// RevisionStore keeps every accepted revision of a Procedure, so a run finds
// the revision it is pinned to whatever the Procedure says now.
type RevisionStore interface {
	// Put records r; it is idempotent per (ProcedureUID, Generation).
	Put(ctx context.Context, r StoredRevision) error
	// Get returns the revision, and whether it is recorded.
	Get(ctx context.Context, procedureUID string, generation int64) (StoredRevision, bool, error)
}

// StoredRevision is one accepted revision of a Procedure.
type StoredRevision struct {
	Namespace, Procedure, ProcedureUID string
	Generation                         int64
	Spec                               musterv1alpha1.ProcedureSpec
	// At is when muster accepted it, on muster's clock.
	At time.Time
}

// HistoryRevisions is the RevisionStore of a history store: the revisions
// live next to the history, in Postgres or in memory.
type HistoryRevisions struct {
	Store history.RevisionStore
}

// Put implements RevisionStore.
func (h HistoryRevisions) Put(ctx context.Context, r StoredRevision) error {
	spec, err := json.Marshal(r.Spec)
	if err != nil {
		return fmt.Errorf("failed to encode revision %d of %s/%s: %w", r.Generation, r.Namespace, r.Procedure, err)
	}
	return h.Store.PutRevision(ctx, history.Revision{
		ProcedureUID: r.ProcedureUID, Generation: r.Generation, Namespace: r.Namespace, Procedure: r.Procedure,
		Spec: spec, At: r.At,
	})
}

// Get implements RevisionStore.
func (h HistoryRevisions) Get(ctx context.Context, procedureUID string, generation int64) (StoredRevision, bool, error) {
	r, ok, err := h.Store.GetRevision(ctx, procedureUID, generation)
	if err != nil || !ok {
		return StoredRevision{}, ok, err
	}
	out := StoredRevision{
		Namespace: r.Namespace, Procedure: r.Procedure, ProcedureUID: r.ProcedureUID, Generation: r.Generation, At: r.At,
	}
	if err := json.Unmarshal(r.Spec, &out.Spec); err != nil {
		return StoredRevision{}, false, fmt.Errorf("failed to decode revision %d of procedure %s: %w", generation, procedureUID, err)
	}
	return out, true, nil
}

type revisionKey struct {
	uid        string
	generation int64
}

// revisionCache holds compiled revisions this process has stored or loaded:
// a revision never changes once accepted.
type revisionCache struct {
	mu   sync.Mutex
	revs map[revisionKey]*engine.Revision
}

func newRevisionCache() *revisionCache {
	return &revisionCache{revs: map[revisionKey]*engine.Revision{}}
}

func (r *revisionCache) get(uid string, generation int64) *engine.Revision {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.revs[revisionKey{uid, generation}]
}

func (r *revisionCache) add(rev *engine.Revision) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.revs[revisionKey{rev.ProcedureUID, rev.Generation}] = rev
}

func (r *revisionCache) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.revs = map[revisionKey]*engine.Revision{}
}

// errRevisionInvalid marks a stored revision that no longer compiles.
type errRevisionInvalid struct{ err error }

func (e errRevisionInvalid) Error() string { return e.err.Error() }
func (e errRevisionInvalid) Unwrap() error { return e.err }

// revision returns the compiled revision, and whether it is stored.
func (c *Controller) revision(ctx context.Context, uid string, generation int64) (*engine.Revision, bool, error) {
	if rev := c.revs.get(uid, generation); rev != nil {
		return rev, true, nil
	}
	stored, ok, err := c.cfg.Revisions.Get(ctx, uid, generation)
	if err != nil || !ok {
		return nil, false, err
	}
	rev, err := engine.Compile(stored.Procedure, uid, generation, stored.Spec)
	if err != nil {
		return nil, false, errRevisionInvalid{fmt.Errorf("revision %d of %s no longer compiles: %w", generation, stored.Procedure, err)}
	}
	c.revs.add(rev)
	return rev, true, nil
}
