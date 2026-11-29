package api

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProcedureRunToolRegistration(t *testing.T) {
	old := GetProcedureRunTools()
	t.Cleanup(func() { RegisterProcedureRunTools(old) })
	p := struct{ ToolProvider }{}
	RegisterProcedureRunTools(p)
	require.Equal(t, p, GetProcedureRunTools())
	RegisterProcedureRunTools(nil)
	require.Nil(t, GetProcedureRunTools())
}
