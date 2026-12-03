package sdk

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// resolveMemberName extracts the bare member name from a potentially qualified
// tool descriptor name. For example, "a2a__worker" → "worker".
func resolveMemberName(descriptorName string) string {
	_, local := tools.ParseToolName(descriptorName)
	return local
}

// defaultAgentSendTimeout is the default timeout applied to member agent Send
// calls when the caller's context has no deadline.
const defaultAgentSendTimeout = 5 * time.Minute

// Execute routes a tool call to the corresponding member conversation.
// It parses {"query":"..."} from args, calls member.Send(), and returns {"response":"..."}.
// The files the member's tools presented are not returned: the tool registry
// calls ExecuteAsync, which keeps them.
func (e *LocalAgentExecutor) Execute(
	ctx context.Context,
	descriptor *tools.ToolDescriptor,
	args json.RawMessage,
) (json.RawMessage, error) {
	result, _, err := e.send(ctx, descriptor, args)
	return result, err
}

// ExecuteAsync is Execute with the files the member's tools presented while
// it answered ([Response.Outputs]) as the outputs of the call: the calling
// conversation's Response lists them, and its tool result keeps them as
// metadata. It implements tools.AsyncToolExecutor, the entry point the tool
// registry prefers, and never suspends a call: a failure is returned as an
// error, as Execute returns it.
func (e *LocalAgentExecutor) ExecuteAsync(
	ctx context.Context,
	descriptor *tools.ToolDescriptor,
	args json.RawMessage,
) (*tools.ToolExecutionResult, error) {
	result, outputs, err := e.send(ctx, descriptor, args)
	if err != nil {
		return nil, err
	}
	return &tools.ToolExecutionResult{Status: tools.ToolStatusComplete, Content: result, Outputs: outputs}, nil
}

// send sends the call's query to its member and returns the member's reply as
// {"response":"..."} with the outputs its turn presented.
func (e *LocalAgentExecutor) send(
	ctx context.Context,
	descriptor *tools.ToolDescriptor,
	args json.RawMessage,
) (json.RawMessage, []types.PresentedOutput, error) {
	// Parse query from args
	var input struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal(args, &input); err != nil {
		return nil, nil, fmt.Errorf("failed to parse agent tool args: %w", err)
	}

	// Find the member conversation by bare agent name.
	// Tool descriptors use qualified names (e.g. "a2a__worker"), but the
	// members map is keyed by bare name (e.g. "worker").
	memberName := resolveMemberName(descriptor.Name)
	conv, ok := e.members[memberName]
	if !ok {
		return nil, nil, fmt.Errorf("unknown agent member: %s (resolved from %s)", memberName, descriptor.Name)
	}

	// If the caller's context has no deadline, wrap with a default timeout
	// to prevent member agent calls from hanging indefinitely.
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultAgentSendTimeout)
		defer cancel()
	}

	// Send the query to the member conversation.
	resp, err := conv.Send(ctx, input.Query)
	if err != nil {
		return nil, nil, fmt.Errorf("agent %s failed: %w", memberName, err)
	}

	// Return the response
	result, err := json.Marshal(map[string]string{agentToolResultResponse: resp.Text()})
	if err != nil {
		return nil, nil, err
	}
	return result, resp.Outputs(), nil
}
