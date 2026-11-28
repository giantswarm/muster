package history

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// Revision is one accepted revision of a Procedure, kept as long as the
// database: a run pinned to it finds its definition after a restart, a new
// leader or an upgrade, whatever the Procedure says now.
type Revision struct {
	ProcedureUID string
	Generation   int64
	Namespace    string
	Procedure    string
	// Spec is the Procedure's spec at that generation, as JSON.
	Spec json.RawMessage
	// At is when muster accepted it, on muster's clock.
	At time.Time
}

// RevisionStore keeps accepted revisions.
type RevisionStore interface {
	// PutRevision records r unless its (ProcedureUID, Generation) is already
	// recorded; a revision never changes once accepted.
	PutRevision(ctx context.Context, r Revision) error
	// GetRevision returns the revision, and whether it is recorded.
	GetRevision(ctx context.Context, procedureUID string, generation int64) (Revision, bool, error)
}

func (r Revision) validate() error {
	switch {
	case r.ProcedureUID == "":
		return errors.New("a revision needs its Procedure's UID")
	case r.Generation < 1:
		return fmt.Errorf("revision generation %d is not positive", r.Generation)
	case !json.Valid(r.Spec):
		return errors.New("a revision's spec is not JSON")
	case r.At.IsZero():
		return errors.New("a revision needs its time")
	}
	return nil
}

// PutRevision implements RevisionStore.
func (p *Postgres) PutRevision(ctx context.Context, r Revision) error {
	if err := r.validate(); err != nil {
		return err
	}
	_, err := p.pool.Exec(ctx, `INSERT INTO `+RevisionsTableName+` (procedure_uid, generation, namespace, procedure, spec, at)
		VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT (procedure_uid, generation) DO NOTHING`,
		r.ProcedureUID, r.Generation, r.Namespace, r.Procedure, string(r.Spec), r.At)
	if err != nil {
		return fmt.Errorf("failed to record revision %d of %s/%s: %w", r.Generation, r.Namespace, r.Procedure, err)
	}
	return nil
}

// GetRevision implements RevisionStore.
func (p *Postgres) GetRevision(ctx context.Context, procedureUID string, generation int64) (Revision, bool, error) {
	var (
		r    Revision
		spec string
	)
	err := p.pool.QueryRow(ctx, `SELECT procedure_uid, generation, namespace, procedure, spec, at FROM `+RevisionsTableName+`
		WHERE procedure_uid = $1 AND generation = $2`, procedureUID, generation).
		Scan(&r.ProcedureUID, &r.Generation, &r.Namespace, &r.Procedure, &spec, &r.At)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Revision{}, false, nil
	case err != nil:
		return Revision{}, false, fmt.Errorf("failed to read revision %d of procedure %s: %w", generation, procedureUID, err)
	}
	r.Spec, r.At = json.RawMessage(spec), r.At.UTC()
	return r, true, nil
}

type revisionKey struct {
	uid        string
	generation int64
}

// memoryRevisions is the in-memory half of Memory: revisions are lost with
// the process.
type memoryRevisions struct {
	mu        sync.Mutex
	revisions map[revisionKey]Revision
}

// PutRevision implements RevisionStore.
func (m *Memory) PutRevision(_ context.Context, r Revision) error {
	if err := r.validate(); err != nil {
		return err
	}
	m.revs.mu.Lock()
	defer m.revs.mu.Unlock()
	if m.revs.revisions == nil {
		m.revs.revisions = map[revisionKey]Revision{}
	}
	k := revisionKey{r.ProcedureUID, r.Generation}
	if _, ok := m.revs.revisions[k]; !ok {
		r.Spec = slices.Clone(r.Spec)
		m.revs.revisions[k] = r
	}
	return nil
}

// GetRevision implements RevisionStore.
func (m *Memory) GetRevision(_ context.Context, procedureUID string, generation int64) (Revision, bool, error) {
	m.revs.mu.Lock()
	defer m.revs.mu.Unlock()
	r, ok := m.revs.revisions[revisionKey{procedureUID, generation}]
	r.Spec = slices.Clone(r.Spec)
	return r, ok, nil
}
