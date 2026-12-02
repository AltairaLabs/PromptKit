package stage

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/toolset"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/PromptKit/runtime/v2/workflow"
)

// countingRecorder sums the counts it is told of.
type countingRecorder struct {
	mu    sync.Mutex
	total int
}

func (r *countingRecorder) RecordToolCalls(n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.total += n
}

// searchTwiceProvider calls search_kb twice in its first round, then answers.
type searchTwiceProvider struct {
	*stepToolsProvider
	rounds int
}

func (p *searchTwiceProvider) PredictWithTools(
	ctx context.Context, req providers.PredictionRequest, offered providers.ProviderTools, choice string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	p.record(offered)
	p.rounds++
	if p.rounds == 1 {
		calls := []types.MessageToolCall{
			{ID: "a", Name: "search_kb", Args: json.RawMessage(`{}`)},
			{ID: "b", Name: "search_kb", Args: json.RawMessage(`{}`)},
		}
		return providers.PredictionResponse{ToolCalls: calls}, calls, nil
	}
	return providers.PredictionResponse{Content: "done"}, nil, nil
}

// localRefund runs refund, the step's tool on the registry.
type localRefund struct{ runs int }

func (e *localRefund) Name() string { return "local" }
func (e *localRefund) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	e.runs++
	return json.RawMessage(`{"ok":true}`), nil
}

// Every tool call a composition's steps run is told to ToolCallRecorder: an
// agent step's, counted by its provider stage, and a tool step's (#1785).
func TestCompositionExecutor_StepCallsReachTheToolCallRecorder(t *testing.T) {
	deps, base := stepToolsetDeps(t, true)
	prov := &searchTwiceProvider{stepToolsProvider: base}
	deps.Provider = prov
	rec := &countingRecorder{}
	deps.ToolCallRecorder = rec
	refund := &localRefund{}
	deps.ToolRegistry.RegisterExecutor(refund)
	// A tool only the registry holds: a tool step runs a catalog tool on the
	// catalog's definition, which routes "refund" to the mock executor.
	require.NoError(t, deps.ToolRegistry.Register(&tools.ToolDescriptor{Name: "refund_local", Mode: "local",
		InputSchema: json.RawMessage(`{"type":"object"}`)}))
	exec := NewCompositionStepExecutor(deps)

	_, err := exec(context.Background(), &composition.Step{
		ID: "ag", Kind: composition.KindAgent, PromptTask: "p", Tools: []string{"search_kb"},
	}, json.RawMessage(`"go"`))
	require.NoError(t, err)
	_, err = exec(context.Background(), &composition.Step{ID: "t", Kind: composition.KindTool, Tool: "refund_local"},
		json.RawMessage(`{}`))
	require.NoError(t, err)

	assert.Equal(t, 1, refund.runs)
	assert.Equal(t, 3, rec.total, "two agent-step calls and one tool-step call")
}

// Without a recorder, the steps run and count nothing anywhere.
func TestCompositionExecutor_StepCallsWithoutARecorder(t *testing.T) {
	deps, base := stepToolsetDeps(t, true)
	prov := &searchTwiceProvider{stepToolsProvider: base}
	deps.Provider = prov
	exec := NewCompositionStepExecutor(deps)

	out, err := exec(context.Background(), &composition.Step{
		ID: "ag", Kind: composition.KindAgent, PromptTask: "p", Tools: []string{"search_kb"},
	}, json.RawMessage(`"go"`))
	require.NoError(t, err)
	assert.Equal(t, `"done"`, string(out))
	assert.Equal(t, 2, prov.rounds)
}

// A step computes its tools from ToolCatalogSource's catalog when it returns
// one, and from ToolCatalog when it returns nil.
func TestCompositionExecutor_StepUsesTheCurrentCatalog(t *testing.T) {
	deps, prov := stepToolsetDeps(t, true)
	current := deps.ToolCatalog.WithHostTools([]*tools.ToolDescriptor{
		{Name: "late", Mode: "mock", InputSchema: json.RawMessage(`{"type":"object"}`)},
	}, nil)
	var source *toolset.Catalog
	deps.ToolCatalogSource = func() *toolset.Catalog { return source }
	step := &composition.Step{ID: "ag", Kind: composition.KindAgent, PromptTask: "p", Tools: []string{"search_kb", "late"}}
	require.NoError(t, deps.PromptRegistry.RegisterConfig("p", &prompt.Config{Spec: prompt.Spec{
		TaskType: "p", SystemTemplate: "You help.", AllowedTools: []string{"search_kb", "late"},
	}}))
	exec := NewCompositionStepExecutor(deps)

	_, err := exec(context.Background(), step, json.RawMessage(`"go"`))
	require.NoError(t, err)
	source = current
	_, err = exec(context.Background(), step, json.RawMessage(`"go"`))
	require.NoError(t, err)

	require.Len(t, prov.sent, 2)
	assert.Equal(t, []string{"search_kb"}, prov.sent[0], "nil from the source: the build-time catalog")
	assert.Equal(t, []string{"late", "search_kb"}, prov.sent[1], "the source's current catalog")
}

// limitingRecorder is countingRecorder that also stops a call once max are
// counted (ToolCallLimiter), as a host's workflow resolver does.
type limitingRecorder struct {
	countingRecorder
	max int
}

var errLimitReached = errors.New("tool-call limit reached")

func (r *limitingRecorder) CheckToolCall(admitted int) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.total+admitted >= r.max {
		return errLimitReached
	}
	return nil
}

// A recorder that is also a ToolCallLimiter stops a composition's steps at
// its limit: the agent step's second call and a tool step past it do not run.
func TestCompositionExecutor_StepCallsStopAtTheLimiter(t *testing.T) {
	deps, base := stepToolsetDeps(t, true)
	deps.Provider = &searchTwiceProvider{stepToolsProvider: base}
	rec := &limitingRecorder{max: 1}
	deps.ToolCallRecorder = rec
	refund := &localRefund{}
	deps.ToolRegistry.RegisterExecutor(refund)
	require.NoError(t, deps.ToolRegistry.Register(&tools.ToolDescriptor{Name: "refund_local", Mode: "local",
		InputSchema: json.RawMessage(`{"type":"object"}`)}))
	exec := NewCompositionStepExecutor(deps)

	_, err := exec(context.Background(), &composition.Step{
		ID: "ag", Kind: composition.KindAgent, PromptTask: "p", Tools: []string{"search_kb"},
	}, json.RawMessage(`"go"`))
	require.ErrorIs(t, err, errLimitReached, "the agent step's second call is stopped")
	assert.Equal(t, 1, rec.total)

	_, err = exec(context.Background(), &composition.Step{ID: "t", Kind: composition.KindTool, Tool: "refund_local"},
		json.RawMessage(`{}`))
	require.ErrorIs(t, err, errLimitReached)
	assert.Equal(t, `tool "refund_local": tool-call limit reached`, err.Error())
	assert.Equal(t, 0, refund.runs, "the tool step does not run")
	assert.Equal(t, 1, rec.total)
}

// machineRecorder is a host's recorder over a workflow machine that reserves
// each call (ToolCallReserver).
type machineRecorder struct {
	machine *workflow.StateMachine
}

func (r machineRecorder) RecordToolCalls(n int) { r.machine.IncrementToolCalls(n) }
func (r machineRecorder) ReserveToolCall() (ToolCallReservation, error) {
	res, err := r.machine.ReserveToolCall()
	if err != nil {
		return nil, err
	}
	return res, nil
}

// panicOnceRefund panics the first time it runs, then runs refund.
type panicOnceRefund struct{ localRefund }

func (e *panicOnceRefund) Execute(ctx context.Context, d *tools.ToolDescriptor, args json.RawMessage) (json.RawMessage, error) {
	e.runs++
	if e.runs == 1 {
		panic("executor bug")
	}
	return json.RawMessage(`{"ok":true}`), nil
}

// A tool step whose executor panics gives its slot back: the host recovers,
// and the next tool step still gets the full limit.
func TestCompositionExecutor_PanickingToolStepReleasesItsSlot(t *testing.T) {
	deps, _ := stepToolsetDeps(t, true)
	machine := workflow.NewStateMachine(&workflow.Spec{Version: 2, Entry: "s",
		States: map[string]*workflow.State{"s": {PromptTask: "p"}}})
	machine.SetLimits(limits.Limits{WorkflowMaxToolCalls: 1})
	deps.ToolCallRecorder = machineRecorder{machine: machine}
	refund := &panicOnceRefund{}
	deps.ToolRegistry.RegisterExecutor(refund)
	require.NoError(t, deps.ToolRegistry.Register(&tools.ToolDescriptor{Name: "refund_local", Mode: "local",
		InputSchema: json.RawMessage(`{"type":"object"}`)}))
	exec := NewCompositionStepExecutor(deps)
	step := &composition.Step{ID: "t", Kind: composition.KindTool, Tool: "refund_local"}

	func() {
		defer func() { assert.NotNil(t, recover(), "the executor panicked") }()
		_, _ = exec(context.Background(), step, json.RawMessage(`{}`))
	}()
	assert.Equal(t, 0, machine.Context().TotalToolCalls)

	_, err := exec(context.Background(), step, json.RawMessage(`{}`))

	require.NoError(t, err, "the panicked step's slot is free for this one")
	assert.Equal(t, 2, refund.runs)
	assert.Equal(t, 1, machine.Context().TotalToolCalls)
}
