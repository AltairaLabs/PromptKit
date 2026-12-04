package sdk

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// a2aRouteSyncExec is a synchronous executor that records, by entry point,
// the calls it ran.
type a2aRouteSyncExec struct {
	reply string
	mu    sync.Mutex
	seen  []string
}

func (e *a2aRouteSyncExec) Name() string { return "recorder" }

func (e *a2aRouteSyncExec) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return nil, assert.AnError // a call must arrive through ExecuteCall
}

func (e *a2aRouteSyncExec) ExecuteCall(
	_ context.Context, d *tools.ToolDescriptor, call tools.ToolCall,
) (json.RawMessage, []types.ContentPart, error) {
	e.mu.Lock()
	e.seen = append(e.seen, d.Name+" for "+call.Caller.ID)
	e.mu.Unlock()
	return json.RawMessage(e.reply), nil, nil
}

func (e *a2aRouteSyncExec) calls() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.seen...)
}

// a2aRoutePendingExec suspends every call it is given.
type a2aRoutePendingExec struct{ a2aRouteSyncExec }

func (e *a2aRoutePendingExec) ExecuteCallAsync(
	ctx context.Context, d *tools.ToolDescriptor, call tools.ToolCall,
) (*tools.ToolExecutionResult, error) {
	_, _, _ = e.ExecuteCall(ctx, d, call)
	return &tools.ToolExecutionResult{Status: tools.ToolStatusPending}, nil
}

// a2aRouteRegistry is a registry holding a member tool and a bridge tool,
// both Mode "a2a", on a routing executor over member and bridge.
func a2aRouteRegistry(t *testing.T, member, bridge tools.Executor) *tools.Registry {
	t.Helper()
	schema := json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}}}`)
	memberTool := &tools.ToolDescriptor{Name: "a2a__helper", Description: "member", Mode: nsA2A, InputSchema: schema}
	bridgeTool := &tools.ToolDescriptor{
		Name: "a2a__remote__assist", Description: "bridge", Mode: nsA2A, InputSchema: schema}
	reg := tools.NewRegistry()
	require.NoError(t, reg.Register(memberTool))
	require.NoError(t, reg.Register(bridgeTool))
	reg.RegisterExecutor(newA2ARoutingExecutor(
		map[string][]*tools.ToolDescriptor{"helper": {memberTool}}, member, bridge))
	return reg
}

// A member tool runs on the local executor and a bridge tool on the bridge
// executor, each through its call-taking entry point, so each sees the
// caller.
func TestA2ARoutingExecutor_RoutesMemberAndBridgeTools(t *testing.T) {
	member := &a2aRouteSyncExec{reply: `{"response":"member"}`}
	bridge := &a2aRouteSyncExec{reply: `{"response":"bridge"}`}
	reg := a2aRouteRegistry(t, member, bridge)
	caller := types.Caller{ID: "ada"}

	for _, name := range []string{"a2a__helper", "a2a__remote__assist"} {
		res, err := reg.ExecuteCallAsyncAdmitted(context.Background(),
			tools.ToolCall{Name: name, Args: json.RawMessage(`{"query":"q"}`), Caller: caller}, nil)
		require.NoError(t, err)
		assert.Equal(t, tools.ToolStatusComplete, res.Status, name)
	}
	res, err := reg.ExecuteCall(context.Background(),
		tools.ToolCall{Name: "a2a__remote__assist", Args: json.RawMessage(`{"query":"q"}`), Caller: caller})
	require.NoError(t, err)
	assert.JSONEq(t, `{"response":"bridge"}`, string(res.Result))

	assert.Equal(t, []string{"a2a__helper for ada"}, member.calls())
	assert.Equal(t, []string{"a2a__remote__assist for ada", "a2a__remote__assist for ada"}, bridge.calls())
}

// A bridge executor that suspends calls keeps doing so behind the router.
func TestA2ARoutingExecutor_KeepsTheTargetsSuspendingEntryPoint(t *testing.T) {
	member := &a2aRouteSyncExec{reply: `{"response":"member"}`}
	bridge := &a2aRoutePendingExec{a2aRouteSyncExec{reply: `{}`}}
	reg := a2aRouteRegistry(t, member, bridge)

	res, err := reg.ExecuteCallAsyncAdmitted(context.Background(),
		tools.ToolCall{Name: "a2a__remote__assist", Args: json.RawMessage(`{"query":"q"}`)}, nil)
	require.NoError(t, err)
	assert.Equal(t, tools.ToolStatusPending, res.Status)

	res, err = reg.ExecuteCallAsyncAdmitted(context.Background(),
		tools.ToolCall{Name: "a2a__helper", Args: json.RawMessage(`{"query":"q"}`)}, nil)
	require.NoError(t, err)
	assert.Equal(t, tools.ToolStatusComplete, res.Status)
	assert.JSONEq(t, `{"response":"member"}`, string(res.Content))
	assert.Equal(t, []string{"a2a__remote__assist for "}, bridge.calls())
}
