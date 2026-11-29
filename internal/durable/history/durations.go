package history

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"time"
)

// WaitDuration returns the nearest-rank quantile of the waits that passed in
// the namespace's other runs of the Procedure, in the state and step.
func (p *Postgres) WaitDuration(ctx context.Context, namespace, procedureUID, state, step, excludeRun string, q float64) (time.Duration, error) {
	var ms int64
	err := p.pool.QueryRow(ctx, `SELECT COALESCE(percentile_disc($1) WITHIN GROUP
		(ORDER BY (arguments->>'durationMs')::bigint),0) FROM `+TableName+`
		WHERE namespace=$2 AND arguments->>'procedureUID'=$3 AND state=$4 AND step=$5
		AND run_uid<>$6 AND kind=$7`, q, namespace, procedureUID, state, step, excludeRun, string(KindWaitPassed)).Scan(&ms)
	if err != nil {
		return 0, fmt.Errorf("query wait durations: %w", err)
	}
	return time.Duration(ms) * time.Millisecond, nil
}

// WaitDuration returns the nearest-rank quantile of the waits that passed in
// the namespace's other runs of the Procedure, in the state and step.
func (m *Memory) WaitDuration(_ context.Context, namespace, procedureUID, state, step, excludeRun string, q float64) (time.Duration, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var samples []int64
	for uid, rows := range m.runs {
		if uid == excludeRun {
			continue
		}
		for _, e := range rows {
			if e.Namespace != namespace || e.Kind != KindWaitPassed || e.State != state || e.Step != step {
				continue
			}
			var v struct {
				ProcedureUID string
				DurationMs   int64
			}
			if err := json.Unmarshal(e.Arguments, &v); err != nil {
				return 0, err
			}
			if v.ProcedureUID == procedureUID {
				samples = append(samples, v.DurationMs)
			}
		}
	}
	if len(samples) == 0 {
		return 0, nil
	}
	slices.Sort(samples)
	i := int(math.Ceil(q*float64(len(samples)))) - 1
	return time.Duration(samples[max(0, min(i, len(samples)-1))]) * time.Millisecond, nil
}
