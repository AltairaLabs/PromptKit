package tools

import (
	"context"
	"encoding/json"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// SelfInvoker is an executor that has an entry point for whole calls besides those of
// the interfaces it implements. The remote A2A executor (runtime/a2a.Executor) has one,
// to send an agent its call's keys. A type that embeds a SelfInvoker is one too, but
// InvokeSelf still returns the embedded executor: InvokeExecutor and AsyncInvoker use
// run only when self is the executor they were given, so an embedding type is run by
// its own methods.
type SelfInvoker interface {
	Executor
	// InvokeSelf returns the executor itself, and the entry point. run never leaves a
	// call pending.
	InvokeSelf() (self Executor, run InvokeFunc)
}

// InvokeFunc runs one call of tool.
type InvokeFunc func(ctx context.Context, tool *ToolDescriptor, call ToolCall) (*ToolExecutionResult, error)

// selfInvoke is executor's own entry point (SelfInvoker), or nil.
func selfInvoke(executor Executor) InvokeFunc {
	if e, ok := executor.(SelfInvoker); ok {
		if self, run := e.InvokeSelf(); self == executor {
			return run
		}
	}
	return nil
}

// InvokeExecutor runs call on executor through its synchronous entry point, as a
// [Registry] does: ExecuteCall when it is a CallExecutor, else ExecuteMultimodal when
// it is a MultimodalExecutor, else Execute. An executor that hands calls to another
// uses it to hand over the whole call.
//
// *HTTPExecutor, *MCPExecutor, *ExecExecutor and *ServerExecutor also send the tool
// the call's keys (CallOrigin.StepAttempt and CallOrigin.CallKey; RemoteKey has the
// form the first two send), and so does the A2A executor (runtime/a2a.Executor). A type that embeds
// one is run by its own methods, so it calls InvokeExecutor on the embedded executor
// to have them sent. call.Args must be checked against tool's input schema already.
func InvokeExecutor(
	ctx context.Context, executor Executor, tool *ToolDescriptor, call ToolCall,
) (json.RawMessage, []types.ContentPart, error) {
	if run := keyedEntryPoint(executor, false); run != nil {
		return run(ctx, tool, call)
	}
	if run := selfInvoke(executor); run != nil {
		result, err := run(ctx, tool, call)
		if err != nil {
			return nil, nil, err
		}
		return result.Content, result.Parts, nil
	}
	if callExec, ok := executor.(CallExecutor); ok {
		return callExec.ExecuteCall(ctx, tool, call)
	}
	if mmExec, ok := executor.(MultimodalExecutor); ok {
		return mmExec.ExecuteMultimodal(ctx, tool, call.Args)
	}
	result, err := executor.Execute(ctx, tool, call.Args)
	return result, nil, err
}

// AsyncInvoker is executor's entry point that may suspend a call
// (ToolStatusPending), as a [Registry] picks it: ExecuteCallAsync when it is an
// AsyncCallExecutor, else ExecuteAsync when it is an AsyncToolExecutor. It is nil for
// a synchronous executor. An *ExecExecutor's sends the tool the call's keys, as
// InvokeExecutor does.
func AsyncInvoker(executor Executor) InvokeFunc {
	if run := selfInvoke(executor); run != nil {
		return run
	}
	switch e := executor.(type) {
	case *ExecExecutor:
		return e.executeCallAsync
	case AsyncCallExecutor:
		return e.ExecuteCallAsync
	case AsyncToolExecutor:
		return func(ctx context.Context, tool *ToolDescriptor, call ToolCall) (*ToolExecutionResult, error) {
			return e.ExecuteAsync(ctx, tool, call.Args)
		}
	default:
		return nil
	}
}

// keyedEntryPoint is the entry point of a built-in executor that sends a call's keys
// to a tool outside the process, or nil for any other. It looks at the exact type, and
// the entry points are not methods of an interface: a type that embeds one of these and
// overrides Execute would otherwise have its override passed over. jsonOnly
// runs the call as Execute does, without content parts.
func keyedEntryPoint(executor Executor, jsonOnly bool) func(
	context.Context, *ToolDescriptor, ToolCall,
) (json.RawMessage, []types.ContentPart, error) {
	noParts := func(run func(context.Context, *ToolDescriptor, ToolCall) (json.RawMessage, error)) func(
		context.Context, *ToolDescriptor, ToolCall,
	) (json.RawMessage, []types.ContentPart, error) {
		return func(ctx context.Context, d *ToolDescriptor, call ToolCall) (json.RawMessage, []types.ContentPart, error) {
			result, err := run(ctx, d, call)
			return result, nil, err
		}
	}
	switch e := executor.(type) {
	case *HTTPExecutor:
		if !jsonOnly {
			return e.executeCallMultimodal
		}
		return noParts(e.executeCall)
	case *ExecExecutor:
		return noParts(e.executeCall)
	case *ServerExecutor:
		return noParts(e.executeCall)
	case *MCPExecutor:
		return func(ctx context.Context, d *ToolDescriptor, call ToolCall) (json.RawMessage, []types.ContentPart, error) {
			return e.execute(ctx, d, call, jsonOnly)
		}
	default:
		return nil
	}
}
