package home

import _ "embed"

//go:embed guide.md
var embeddedGuide string

// Guide returns the usage guide for AI assistants helping the owner. It is
// the MCP server's instructions, the `guide` tool's result and the output
// of `nightshift guide`.
func Guide() string { return embeddedGuide }
