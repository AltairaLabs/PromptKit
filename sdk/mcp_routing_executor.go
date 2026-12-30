package sdk

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/mcp"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// mcpRoutingExecutor is the "mcp" executor of a conversation that has MCP
// servers of its own over a host registry that has some too: a call to a tool
// one of the conversation's servers listed runs on the conversation's
// executor, any other on the host's.
type mcpRoutingExecutor struct {
	session *mcpSessionExecutor
	host    tools.Executor
	servers mcp.Registry
}

// Name implements tools.Executor.
func (e *mcpRoutingExecutor) Name() string { return e.session.Name() }

// Execute implements tools.Executor.
func (e *mcpRoutingExecutor) Execute(
	ctx context.Context, d *tools.ToolDescriptor, args json.RawMessage,
) (json.RawMessage, error) {
	if e.isSession(d) {
		return e.session.Execute(ctx, d, args)
	}
	return e.host.Execute(ctx, d, args)
}

// ExecuteMultimodal implements tools.MultimodalExecutor.
func (e *mcpRoutingExecutor) ExecuteMultimodal(
	ctx context.Context, d *tools.ToolDescriptor, args json.RawMessage,
) (json.RawMessage, []types.ContentPart, error) {
	if e.isSession(d) {
		return e.session.ExecuteMultimodal(ctx, d, args)
	}
	if mm, ok := e.host.(tools.MultimodalExecutor); ok {
		return mm.ExecuteMultimodal(ctx, d, args)
	}
	out, err := e.host.Execute(ctx, d, args)
	return out, nil, err
}

// ExecuteCall implements tools.CallExecutor.
func (e *mcpRoutingExecutor) ExecuteCall(
	ctx context.Context, d *tools.ToolDescriptor, call tools.ToolCall,
) (json.RawMessage, []types.ContentPart, error) {
	if e.isSession(d) {
		return e.session.ExecuteCall(ctx, d, call)
	}
	return tools.InvokeExecutor(ctx, e.host, d, call)
}

// isSession reports whether d is a tool of one of the conversation's own
// servers: its name is mcp__<server>__<tool> for a server they hold.
func (e *mcpRoutingExecutor) isSession(d *tools.ToolDescriptor) bool {
	rest, ok := strings.CutPrefix(d.Name, mcpNamespacePrefix)
	if !ok {
		return false
	}
	server, _, ok := strings.Cut(rest, tools.NamespaceSep)
	return ok && slices.Contains(e.servers.ListServers(), server)
}
