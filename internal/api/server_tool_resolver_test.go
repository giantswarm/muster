package api

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

type staticServerTools map[string]ServerTool

func (s staticServerTools) ResolveServerTool(namespace, server, tool string) (ServerTool, bool) {
	key := server + "." + tool
	if namespace != "" {
		key = namespace + "/" + key
	}
	t, ok := s[key]
	return t, ok
}

func TestServerToolResolverRegistration(t *testing.T) {
	previous := GetServerToolResolver()
	t.Cleanup(func() { RegisterServerToolResolver(previous) })

	RegisterServerToolResolver(nil)
	assert.Nil(t, GetServerToolResolver())

	RegisterServerToolResolver(staticServerTools{
		"fixture.check":       {Exposed: "x_fixture_check", ReadOnly: true},
		"org-a/notes.add":     {Exposed: "x_org-a_notes_add", ReadOnly: false},
		"org-a/signin.action": {Exposed: "x_org-a_signin_action", SessionAuth: true},
	})
	got, ok := GetServerToolResolver().ResolveServerTool("", "fixture", "check")
	assert.True(t, ok)
	assert.Equal(t, ServerTool{Exposed: "x_fixture_check", ReadOnly: true}, got)
	got, ok = GetServerToolResolver().ResolveServerTool("org-a", "notes", "add")
	assert.True(t, ok)
	assert.Equal(t, ServerTool{Exposed: "x_org-a_notes_add", ReadOnly: false}, got)
	_, ok = GetServerToolResolver().ResolveServerTool("", "fixture", "missing")
	assert.False(t, ok)
	_, ok = GetServerToolResolver().ResolveServerTool("org-b", "notes", "add")
	assert.False(t, ok)
}

func TestServerToolHintDefaults(t *testing.T) {
	yes, no := true, false
	assert.True(t, (ServerTool{}).IsDestructive(), "unannotated tool defaults to destructive per MCP")
	assert.False(t, (ServerTool{}).IsIdempotent(), "unannotated tool defaults to non-idempotent per MCP")
	assert.False(t, (ServerTool{DestructiveHint: &no}).IsDestructive())
	assert.True(t, (ServerTool{DestructiveHint: &yes}).IsDestructive())
	assert.True(t, (ServerTool{IdempotentHint: &yes}).IsIdempotent())
	assert.False(t, (ServerTool{IdempotentHint: &no}).IsIdempotent())
}
