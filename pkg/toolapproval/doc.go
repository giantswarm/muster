// Package toolapproval holds the values of an MCPServer's spec.approval and
// the presets that expand into them. It is exported so that every writer of
// approval settings (muster's connector write tools, connector-manager)
// expands a preset the same way, from one copy of the code.
//
// The package is a leaf: it imports only muster's API types and mcp-go.
package toolapproval
