package engine

import (
	"encoding/json"
	"fmt"

	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"

	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

func decodeList(raw *ext.JSON) []any {
	var values []any
	if raw != nil {
		_ = json.Unmarshal(raw.Raw, &values)
	}
	return values
}

// Ordered steps snapshot their list before calling the first element. An
// ensure or run subscription evaluates the current elements on every wake.
func (r *runner) items(s *step, values map[string]any, ordered bool) ([]any, int, error) {
	if !ordered {
		items, err := s.elements(values)
		return items, 0, err
	}
	st := &r.run.Status
	if st.Iteration == nil {
		items, err := s.elements(values)
		if err != nil {
			return nil, 0, err
		}
		raw := encodeJSON(items)
		if raw == nil || len(raw.Raw) > maxResultBytes {
			return nil, 0, fmt.Errorf("%s.forEach input exceeds the result size limit", s.name)
		}
		st.Iteration = &v1.ProcedureIteration{Items: raw}
		r.record(v1.ProcedureRunHistoryEntry{Kind: "iterating", State: st.State, Step: s.name})
	}
	items := decodeList(st.Iteration.Items)
	index := st.Iteration.Index
	if index < 0 || index > len(items) {
		return nil, 0, fmt.Errorf("%s.forEach index %d out of bounds", s.name, index)
	}
	if index == len(items) {
		return nil, index, nil
	}
	return items[index : index+1], index, nil
}

func (r *runner) finishElement(s *step, answer any) {
	st := &r.run.Status
	if st.Iteration != nil {
		it := st.Iteration
		answers := append(decodeList(it.Answers), answer)
		it.Answers = encodeJSON(answers)
		if it.Answers == nil || len(it.Answers.Raw) > maxResultBytes {
			r.bug("ExpressionError", "forEach answers exceed the result size limit")
			return
		}
		it.Index++
		if it.Index < len(decodeList(it.Items)) {
			r.keepResult(s.id, nil)
			r.forgetAnswer(s)
			return
		}
		st.Iteration = nil
		answer = answers
	}
	r.keepResult(s.id, answer)
	r.forgetAnswer(s)
	st.Step++
}
