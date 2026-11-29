package api

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

type staticServerTools map[string]ServerTool

func (s staticServerTools) ResolveServerTool(server, tool string) (ServerTool, bool) {
	t, ok := s[server+"."+tool]
	return t, ok
}

func TestServerToolResolverRegistration(t *testing.T) {
	previous := GetServerToolResolver()
	t.Cleanup(func() { RegisterServerToolResolver(previous) })

	RegisterServerToolResolver(nil)
	assert.Nil(t, GetServerToolResolver())

	RegisterServerToolResolver(staticServerTools{"fixture.check": {Exposed: "x_fixture_check", ReadOnly: true}})
	got, ok := GetServerToolResolver().ResolveServerTool("fixture", "check")
	assert.True(t, ok)
	assert.Equal(t, ServerTool{Exposed: "x_fixture_check", ReadOnly: true}, got)
	_, ok = GetServerToolResolver().ResolveServerTool("fixture", "missing")
	assert.False(t, ok)
}
