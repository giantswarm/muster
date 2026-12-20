package config

import (
	"errors"
	"strings"
)

// CoreToolsConfig changes muster's own core_* tools, by category.
type CoreToolsConfig struct {
	// MCPServer is the category of the core_mcpserver_* tools.
	MCPServer CoreToolCategoryConfig `yaml:"mcpserver,omitempty"`
}

// CoreToolCategoryConfig changes one category of core tools.
type CoreToolCategoryConfig struct {
	// ReadOnly hides the category's tools that write, and refuses a call to
	// one with Message. The tools that only read stay.
	ReadOnly bool `yaml:"readOnly,omitempty"`
	// Message is the answer of a refused call: where the objects are written
	// instead.
	Message string `yaml:"message,omitempty"`
}

// Validate refuses a read-only category outside Kubernetes mode, where
// nothing else can write muster's objects, and a read-only category without a
// message, or a message without readOnly.
func (c CoreToolsConfig) Validate(kubernetes bool) error {
	return c.MCPServer.validate("coreTools.mcpserver", kubernetes)
}

func (c CoreToolCategoryConfig) validate(key string, kubernetes bool) error {
	message := strings.TrimSpace(c.Message)
	switch {
	case !c.ReadOnly && message != "":
		return errors.New(key + ".message is set without " + key + ".readOnly")
	case !c.ReadOnly:
		return nil
	case !kubernetes:
		return errors.New(key + ".readOnly needs Kubernetes mode (kubernetes: true)")
	case message == "":
		return errors.New(key + ".readOnly needs " + key + ".message: the answer a refused call gets")
	}
	return nil
}
