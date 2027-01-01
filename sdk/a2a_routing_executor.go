package sdk

import (
	"context"
	"encoding/json"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// a2aRoutingExecutor is the "a2a" executor of a conversation that calls both
// pack agent members and remote agents: a call to a member tool runs on the
// local agent executor, any other on the bridge executor. The registry holds
// one executor per name, and both kinds of tool have Mode "a2a".
//
// A call reaches its target's call-taking and suspending entry points when
// the target has them, as it would if the target were registered directly.
type a2aRoutingExecutor struct {
	members map[string]bool
	local   tools.Executor
	bridge  tools.Executor
}

// newA2ARoutingExecutor routes the tools of members to local and every other
// tool to bridge.
func newA2ARoutingExecutor(
	members map[string][]*tools.ToolDescriptor, local, bridge tools.Executor,
) *a2aRoutingExecutor {
	names := map[string]bool{}
	for _, descs := range members {
		for _, d := range descs {
			names[d.Name] = true
		}
	}
	return &a2aRoutingExecutor{members: names, local: local, bridge: bridge}
}

// target returns the executor that runs a call to d.
func (e *a2aRoutingExecutor) target(d *tools.ToolDescriptor) tools.Executor {
	if d != nil && e.members[d.Name] {
		return e.local
	}
	return e.bridge
}

// Name implements tools.Executor.
func (e *a2aRoutingExecutor) Name() string { return nsA2A }

// Queue implements tools.QueuingExecutor: the target's, when it has one.
func (e *a2aRoutingExecutor) Queue(
	ctx context.Context, d *tools.ToolDescriptor, call tools.ToolCall,
) (func(), error) {
	if q, ok := e.target(d).(tools.QueuingExecutor); ok {
		return q.Queue(ctx, d, call)
	}
	return func() {}, nil
}

// Execute implements tools.Executor.
func (e *a2aRoutingExecutor) Execute(
	ctx context.Context, d *tools.ToolDescriptor, args json.RawMessage,
) (json.RawMessage, error) {
	return e.target(d).Execute(ctx, d, args)
}

// ExecuteCall implements tools.CallExecutor: the target's most specific
// synchronous entry point.
func (e *a2aRoutingExecutor) ExecuteCall(
	ctx context.Context, d *tools.ToolDescriptor, call tools.ToolCall,
) (json.RawMessage, []types.ContentPart, error) {
	target := e.target(d)
	if run := executorCallFunc(target); run != nil {
		return run(ctx, d, call)
	}
	out, err := target.Execute(ctx, d, call.Args)
	return out, nil, err
}

// ExecuteCallAsync implements tools.AsyncCallExecutor: the target's entry
// point that may suspend the call, or else its synchronous one, whose result
// is complete.
func (e *a2aRoutingExecutor) ExecuteCallAsync(
	ctx context.Context, d *tools.ToolDescriptor, call tools.ToolCall,
) (*tools.ToolExecutionResult, error) {
	if run := executorAsyncFunc(e.target(d)); run != nil {
		return run(ctx, d, call)
	}
	content, parts, err := e.ExecuteCall(ctx, d, call)
	if err != nil {
		return nil, err
	}
	return &tools.ToolExecutionResult{Status: tools.ToolStatusComplete, Content: content, Parts: parts}, nil
}
