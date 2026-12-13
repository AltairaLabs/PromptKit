package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Only a call the platform rejects counts toward excluding a tool from the
// rest of a tool loop: a policy or validation refusal, or a call naming no
// tool. A call that ran and returned an error is feedback the model can act
// on, so it never counts (#3044).

// missingStringExec is a local executor whose every run fails the way a
// sandbox Edit fails on an old_string the file does not contain.
type missingStringExec struct{ runs atomic.Int32 }

func (e *missingStringExec) Name() string { return "local" }

func (e *missingStringExec) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	e.runs.Add(1)
	return nil, errors.New("old_string not found in /workspace/mock-responses.yaml")
}

// exclusionRun is what a tool loop did over its rounds: the tool.excluded
// events it published, whether it ended with the tool excluded, and the text
// of each round's result for the tool's call.
type exclusionRun struct {
	published []events.ToolExcludedData
	excluded  bool
	texts     []string
	types     []types.ToolErrorType
}

// runRoundsCalling runs rounds rounds of a tool loop over registry, each
// round making one call to name with arguments distinct from every other
// round's (so the repeated-call breaker never answers them).
func runRoundsCalling(t *testing.T, registry *tools.Registry, name string, rounds int) exclusionRun {
	t.Helper()
	bus := events.NewEventBus()
	t.Cleanup(bus.Close)
	got := make(chan events.ToolExcludedData, rounds)
	bus.Subscribe(events.EventToolExcluded, func(e *events.Event) {
		if d, ok := e.Data.(*events.ToolExcludedData); ok {
			got <- *d
		}
	})
	stage := NewProviderStageWithHooks(mock.NewToolProvider("test", "model", false, nil), registry, nil,
		&ProviderConfig{}, events.NewEmitter(bus, "run", "sess", "conv"), nil)
	loop, err := stage.newToolLoop(&providerInput{
		allowedTools: []string{name},
		messages:     []types.Message{{Role: "user", Content: "fix the file"}},
	})
	require.NoError(t, err)
	loop.MaxRounds = 10

	var run exclusionRun
	for round := 1; round <= rounds; round++ {
		resp := types.Message{Role: "assistant", ToolCalls: []types.MessageToolCall{{
			ID: fmt.Sprintf("c%d", round), Name: name, Args: json.RawMessage(fmt.Sprintf(`{"n":%d}`, round)),
		}}}
		_, _, _ = loop.afterRound(context.Background(), []string{name}, &resp, true, RoundRef{Round: round})
		last := loop.messages[len(loop.messages)-1]
		require.NotNil(t, last.ToolResult, "round %d answers its call", round)
		run.texts = append(run.texts, last.ToolResult.GetTextContent())
		run.types = append(run.types, last.ToolResult.ErrorType)
	}
	bus.Close() // delivers every event published so far
	for len(got) > 0 {
		run.published = append(run.published, <-got)
	}
	run.excluded = loop.Excluded[name]
	return run
}

func TestToolLoop_ExecutionErrorsNeverExcludeTheTool(t *testing.T) {
	t.Parallel()
	exec := &missingStringExec{}
	registry := tools.NewRegistry()
	require.NoError(t, registry.Register(&tools.ToolDescriptor{
		Name: "Edit", Description: "edit a file", InputSchema: json.RawMessage(`{"type":"object"}`), Mode: "local",
	}))
	registry.RegisterExecutor(exec)

	run := runRoundsCalling(t, registry, "Edit", 3)

	assert.Nil(t, run.published, "a tool that ran and failed is not excluded")
	assert.False(t, run.excluded)
	assert.EqualValues(t, 3, exec.runs.Load(), "the third call still runs")
	failed := "Tool execution failed: old_string not found in /workspace/mock-responses.yaml"
	assert.Equal(t, []string{failed, failed, failed}, run.texts)
	ran := types.ToolErrorExecution
	assert.Equal(t, []types.ToolErrorType{ran, ran, ran}, run.types, "each failure is classified as one that ran")
}

func TestToolLoop_ValidationErrorsExcludeTheToolOnTheSecond(t *testing.T) {
	t.Parallel()
	exec := &missingStringExec{}
	registry := tools.NewRegistry()
	require.NoError(t, registry.Register(&tools.ToolDescriptor{
		Name: "Edit", Description: "edit a file", Mode: "local",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`),
	}))
	registry.RegisterExecutor(exec)

	run := runRoundsCalling(t, registry, "Edit", 3)

	assert.Equal(t, []events.ToolExcludedData{{
		ToolName: "Edit", Reason: "rejected twice in one tool loop", Rejections: 2, Round: 2,
	}}, run.published)
	assert.True(t, run.excluded)
	assert.Zero(t, exec.runs.Load(), "no call with invalid arguments runs")
}

func TestToolLoop_UnknownToolCallsExcludeTheNameOnTheSecond(t *testing.T) {
	t.Parallel()
	run := runRoundsCalling(t, tools.NewRegistry(), "no_such_tool", 3)

	assert.Equal(t, []events.ToolExcludedData{{
		ToolName: "no_such_tool", Reason: "rejected twice in one tool loop", Rejections: 2, Round: 2,
	}}, run.published)
	assert.True(t, run.excluded)
}

// cancelingExec runs "echo" by ending the turn's context, as a turn's
// ExecutionTimeout firing during a tool call does.
type cancelingExec struct{ cancel context.CancelFunc }

func (e *cancelingExec) Name() string { return "local" }

func (e *cancelingExec) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	e.cancel()
	return json.RawMessage(`"ok"`), nil
}

// A tool loop whose context ends during a round does not call the provider
// again, even a provider that does not notice the context: it stops with the
// context's error rather than looping to the round limit. Exclusion used to
// end such a loop when every call failed; a tool that only fails no longer
// leaves it (#3044).
func TestToolLoop_StopsCallingTheProviderOnceTheContextEnds(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	registry := tools.NewRegistry()
	require.NoError(t, registry.Register(&tools.ToolDescriptor{
		Name: "echo", Description: "echo", InputSchema: json.RawMessage(`{"type":"object"}`), Mode: "local",
	}))
	registry.RegisterExecutor(&cancelingExec{cancel: cancel})
	provider := &loopingToolProvider{ToolProvider: mock.NewToolProvider("loop", "model", false, nil)}
	ts := core.NewTurnState()
	ts.AllowedTools = []string{"echo"}
	stage := NewProviderStageWithTurnState(provider, registry, nil, &ProviderConfig{}, nil, nil, ts)

	elems, err := runProviderStageWithCtx(t, ctx, stage, "go")

	for _, e := range elems {
		if err == nil && e.Error != nil {
			err = e.Error
		}
	}
	require.ErrorIs(t, err, context.Canceled)
	assert.EqualValues(t, 1, provider.rounds.Load(), "the provider is not called after the context ended")
}
