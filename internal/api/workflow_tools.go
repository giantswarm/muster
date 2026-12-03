package api

// WorkflowStepTools returns, in discovery order and deduplicated, every tool
// name a workflow's steps reference (VisitToolSteps): the tools of its steps
// and sub-steps wherever they are, their conditions' tools, and the
// workflow_<name> tool of every child workflow it starts.
// Nested workflow_<name> steps are returned as such; callers that need
// transitive resolution descend into them.
func WorkflowStepTools(wf *Workflow) []string {
	var tools []string
	seen := map[string]struct{}{}
	add := func(name string) {
		if name == "" {
			return
		}
		if _, dup := seen[name]; dup {
			return
		}
		seen[name] = struct{}{}
		tools = append(tools, name)
	}
	_ = VisitToolSteps(wf, func(s WorkflowToolStep) error {
		if s.Condition != nil {
			add(s.Condition.Tool)
		}
		add(s.Tool)
		return nil
	})
	return tools
}
