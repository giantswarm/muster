package api

import "sync"

// The run tools are registered in Kubernetes mode when Procedures are enabled.
var runTools struct {
	sync.RWMutex
	provider ToolProvider
}

const (
	ProcedureRunStart  = "procedure_run_start"
	ProcedureRunCancel = "procedure_run_cancel"
	ProcedureRunSignal = "procedure_run_signal"
	ProcedureRunGet    = "procedure_run_get"
	ProcedureRunList   = "procedure_run_list"
)

func RegisterProcedureRunTools(p ToolProvider) {
	runTools.Lock()
	defer runTools.Unlock()
	runTools.provider = p
}

func GetProcedureRunTools() ToolProvider {
	runTools.RLock()
	defer runTools.RUnlock()
	return runTools.provider
}
