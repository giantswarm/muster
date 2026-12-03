package workflow

import (
	"fmt"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"

	"github.com/giantswarm/muster/v5/internal/api"
)

// A workflow's dryRun and its steps' dryRun answers, converted between the
// CRD, the API and the structured arguments of core_workflow_create.

// fieldDryRun names a workflow's dryRun and a tool step's dryRun answer.
const fieldDryRun = "dryRun"

// convertDryRun reads a structured workflow's dryRun.
func convertDryRun(args map[string]interface{}, wf *api.Workflow) error {
	raw, ok := args[fieldDryRun]
	if !ok {
		return nil
	}
	dry, ok := raw.(bool)
	if !ok {
		return fmt.Errorf("%s must be a boolean", fieldDryRun)
	}
	wf.DryRun = dry
	return nil
}

// getWorkflowDryRunAnswerSchema is the schema of a tool step's dryRun
// answer: any JSON.
func getWorkflowDryRunAnswerSchema() map[string]interface{} {
	return map[string]interface{}{
		api.SchemaKeyDescription: "What a dry run takes as this tool step's result when it holds the step's write (any JSON, templated like args); without it a dry run stops at the step",
	}
}

// optionalRawExtension converts a value to the CRD's JSON, nil for none.
func (a *Adapter) optionalRawExtension(value interface{}) *apiextensionsv1.JSON {
	if value == nil {
		return nil
	}
	return a.convertToRawExtension(value)
}
