package sdk

import "github.com/AltairaLabs/PromptKit/runtime/v2/tools"

// This file holds the SDK's only executor registrations (#2956; allowlisted
// for RegisterExecutor and AdoptExecutors alone in .golangci.yml and
// config_only_guard_test.go).
// They put the conversation's own executors on the conversation's own
// registry: a Child of a host's registry keeps its executors to itself, so
// none reaches the host. An executor decides no offer: the session toolset
// runs a tool only when it offers it, and the registry runs calls by name for
// the paths that have no toolset entry (composition tool steps, a host's own
// ToolRegistry().ExecuteCall).

// registerHandlerExecutors registers the executors that run the
// conversation's tool handlers: local (OnTool, OnToolCtx, OnToolExecutor) and
// client (OnClientTool).
func (c *Conversation) registerHandlerExecutors(local *localExecutor, client *clientExecutor) {
	c.toolRegistry.RegisterExecutor(local)
	c.toolRegistry.RegisterExecutor(client)
}

// registerMCPExecutor registers the executor the conversation's MCP tools run
// on (mcpExecutor).
func (c *Conversation) registerMCPExecutor() {
	c.toolRegistry.RegisterExecutor(c.mcpExecutor())
}

// adoptParentExecutors gives a fork's registry the executors visible from its
// parent's, under each name the fork registered none for: the host's
// executors, for tools whose Mode names one. A fork calls it after its build,
// so its own executors keep their place.
func (c *Conversation) adoptParentExecutors(parent *tools.Registry) {
	c.toolRegistry.AdoptExecutors(parent)
}
