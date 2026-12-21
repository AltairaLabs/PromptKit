package provider

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// stallFirstProvider's first call blocks until its context ends; later calls
// reply at once.
type stallFirstProvider struct {
	multiTurnRecordingProvider
	calls int
}

func (p *stallFirstProvider) Predict(
	ctx context.Context, req providers.PredictionRequest,
) (providers.PredictionResponse, error) {
	p.calls++
	if p.calls == 1 {
		<-ctx.Done()
		return providers.PredictionResponse{}, ctx.Err()
	}
	return p.multiTurnRecordingProvider.Predict(ctx, req)
}

// A streaming (cascaded/VAD) turn that runs past TurnTimeout fails with the
// execution-timeout error, and the session goes on: the next turn replies.
func TestProviderStage_Streaming_TurnTimeoutEndsOnlyThatTurn(t *testing.T) {
	prov := &stallFirstProvider{}
	stage := NewProviderStageWithTurnState(prov, nil, nil,
		&ProviderConfig{Streaming: true, TurnTimeout: 30 * time.Millisecond}, nil, nil, core.NewTurnState())

	input := make(chan core.StreamElement, 8)
	input <- core.NewMessageElement(&types.Message{Role: "user", Content: "slow one"})
	input <- core.NewEndOfTurnElement()
	input <- core.NewMessageElement(&types.Message{Role: "user", Content: "quick one"})
	input <- core.NewEndOfTurnElement()
	close(input)

	// The outer bound only keeps a broken TurnTimeout from hanging the test.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	output := make(chan core.StreamElement, 64)
	require.NoError(t, stage.Process(ctx, input, output))

	var turnErrs []error
	var replies []string
	for e := range output {
		if e.Error != nil {
			turnErrs = append(turnErrs, e.Error)
		}
		if e.Message != nil && e.Message.Role == core.RoleAssistant {
			replies = append(replies, e.Message.Content)
		}
	}

	require.Len(t, turnErrs, 1, "the stalled turn fails")
	assert.ErrorIs(t, turnErrs[0], core.ErrExecutionTimeout)
	assert.EqualError(t, turnErrs[0], "pipeline execution timeout: provider call failed: context deadline exceeded")
	assert.ErrorIs(t, turnErrs[0], limits.ErrBudgetExhausted)
	assert.Equal(t, limits.LimitMaxExecutionTime, limits.ExhaustedLimit(turnErrs[0]))
	assert.Equal(t, []string{"reply-1"}, replies, "the next turn still replies")
}

// Without TurnTimeout a turn has no ceiling: one that finishes after what
// would have been the limit is not cut.
func TestProviderStage_Streaming_NoTurnTimeoutByDefault(t *testing.T) {
	prov := &slowReplyProvider{delay: 40 * time.Millisecond}
	stage := NewProviderStageWithTurnState(prov, nil, nil,
		&ProviderConfig{Streaming: true}, nil, nil, core.NewTurnState())

	input := make(chan core.StreamElement, 4)
	input <- core.NewMessageElement(&types.Message{Role: "user", Content: "take your time"})
	input <- core.NewEndOfTurnElement()
	close(input)

	output := make(chan core.StreamElement, 32)
	require.NoError(t, stage.Process(context.Background(), input, output))

	var replies []string
	for e := range output {
		require.NoError(t, e.Error)
		if e.Message != nil && e.Message.Role == core.RoleAssistant {
			replies = append(replies, e.Message.Content)
		}
	}
	assert.Equal(t, []string{"reply-1"}, replies)
}

// slowReplyProvider replies after delay unless its context ends first.
type slowReplyProvider struct {
	multiTurnRecordingProvider
	delay time.Duration
}

func (p *slowReplyProvider) Predict(
	ctx context.Context, req providers.PredictionRequest,
) (providers.PredictionResponse, error) {
	select {
	case <-time.After(p.delay):
	case <-ctx.Done():
		return providers.PredictionResponse{}, errors.Join(ctx.Err(), context.Cause(ctx))
	}
	return p.multiTurnRecordingProvider.Predict(ctx, req)
}

// failingProvider fails every call with its own error.
type failingProvider struct {
	multiTurnRecordingProvider
}

func (p *failingProvider) Predict(context.Context, providers.PredictionRequest) (providers.PredictionResponse, error) {
	return providers.PredictionResponse{}, errors.New("model unavailable")
}

// A turn that fails for another reason under a TurnTimeout is not reported
// as a timeout.
func TestProviderStage_Streaming_TurnTimeoutLeavesOtherFailuresAlone(t *testing.T) {
	stage := NewProviderStageWithTurnState(&failingProvider{}, nil, nil,
		&ProviderConfig{Streaming: true, TurnTimeout: time.Minute}, nil, nil, core.NewTurnState())

	input := make(chan core.StreamElement, 4)
	input <- core.NewMessageElement(&types.Message{Role: "user", Content: "hi"})
	input <- core.NewEndOfTurnElement()
	close(input)

	output := make(chan core.StreamElement, 32)
	require.NoError(t, stage.Process(context.Background(), input, output))

	var turnErrs []error
	for e := range output {
		if e.Error != nil {
			turnErrs = append(turnErrs, e.Error)
		}
	}
	require.Len(t, turnErrs, 1)
	assert.NotErrorIs(t, turnErrs[0], core.ErrExecutionTimeout)
	assert.Contains(t, turnErrs[0].Error(), "model unavailable")
}

// A turn cut by its timeout keeps what happened, as a barge-in does: the
// tool round that completed is handed on, and the next turn's request carries
// the user's words and the call and result as a pair.
func TestProviderStage_Streaming_TurnTimeoutKeepsTheCompletedRounds(t *testing.T) {
	prov := &toolThenSilentProvider{answering: make(chan struct{})}
	reg := registryWithTools(t, "probe")
	reg.RegisterExecutor(staticExecutor{})
	turnState := core.NewTurnState()
	turnState.AllowedTools = []string{"probe"}
	st := NewProviderStageWithTurnState(prov, reg, nil,
		&ProviderConfig{Streaming: true, TurnTimeout: 50 * time.Millisecond}, nil, nil, turnState)

	input := make(chan core.StreamElement, 8)
	input <- core.NewMessageElement(&types.Message{Role: core.RoleUser, Content: "look it up"})
	input <- core.NewEndOfTurnElement()
	input <- core.NewMessageElement(&types.Message{Role: core.RoleUser, Content: "well?"})
	input <- core.NewEndOfTurnElement()
	close(input)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	output := make(chan core.StreamElement, 64)
	require.NoError(t, st.Process(ctx, input, output))

	var emitted []string
	for e := range output {
		switch {
		case e.Error != nil:
			emitted = append(emitted, "error")
		case e.Message != nil && len(e.Message.ToolCalls) > 0:
			emitted = append(emitted, "call:"+e.Message.Content)
		case e.Message != nil && e.Message.ToolResult != nil:
			emitted = append(emitted, "result:"+e.Message.ToolResult.ID)
		}
	}
	assert.Equal(t, []string{"call:Let me look.", "result:c1", "error"}, emitted)

	prov.mu.Lock()
	defer prov.mu.Unlock()
	require.Len(t, prov.requests, 3)
	var next []string
	for _, m := range prov.requests[2] {
		entry := m.Role + ":" + m.Content
		if m.ToolResult != nil {
			entry = m.Role + ":"
		}
		if len(m.ToolCalls) > 0 {
			entry += "+call:" + m.ToolCalls[0].ID
		}
		if m.ToolResult != nil {
			entry += "=" + m.ToolResult.ID
		}
		next = append(next, entry)
	}
	assert.Equal(t, []string{"user:look it up", "assistant:Let me look.+call:c1", "tool:=c1", "user:well?"}, next)
}

// A turn that times out before any round completed keeps what the user said.
func TestProviderStage_Streaming_TurnTimeoutKeepsTheUsersWords(t *testing.T) {
	prov := &stallFirstProvider{}
	st := NewProviderStageWithTurnState(prov, nil, nil,
		&ProviderConfig{Streaming: true, TurnTimeout: 30 * time.Millisecond}, nil, nil, core.NewTurnState())

	input := make(chan core.StreamElement, 8)
	input <- core.NewMessageElement(&types.Message{Role: "user", Content: "slow one"})
	input <- core.NewEndOfTurnElement()
	input <- core.NewMessageElement(&types.Message{Role: "user", Content: "quick one"})
	input <- core.NewEndOfTurnElement()
	close(input)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	output := make(chan core.StreamElement, 64)
	require.NoError(t, st.Process(ctx, input, output))
	for range output { //nolint:revive // drain
	}

	require.Len(t, prov.requests, 1)
	var contents []string
	for _, m := range prov.requests[0] {
		contents = append(contents, m.Role+":"+m.Content)
	}
	assert.Equal(t, []string{"user:slow one", "user:quick one"}, contents)
}

// lateFailureProvider fails with an error of its own once its call's
// deadline has passed: a provider outage that lands at the limit.
type lateFailureProvider struct {
	multiTurnRecordingProvider
}

func (p *lateFailureProvider) Predict(ctx context.Context, _ providers.PredictionRequest) (providers.PredictionResponse, error) {
	<-ctx.Done()
	return providers.PredictionResponse{}, errors.New("model unavailable")
}

// An error of the provider's own that lands after the turn's deadline is
// reported as that error, not as the timeout.
func TestProviderStage_Streaming_TurnTimeoutDoesNotRelabelALateFailure(t *testing.T) {
	st := NewProviderStageWithTurnState(&lateFailureProvider{}, nil, nil,
		&ProviderConfig{Streaming: true, TurnTimeout: 20 * time.Millisecond}, nil, nil, core.NewTurnState())

	input := make(chan core.StreamElement, 4)
	input <- core.NewMessageElement(&types.Message{Role: "user", Content: "hi"})
	input <- core.NewEndOfTurnElement()
	close(input)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	output := make(chan core.StreamElement, 32)
	require.NoError(t, st.Process(ctx, input, output))

	var turnErrs []error
	for e := range output {
		if e.Error != nil {
			turnErrs = append(turnErrs, e.Error)
		}
	}
	require.Len(t, turnErrs, 1)
	assert.NotErrorIs(t, turnErrs[0], core.ErrExecutionTimeout)
	assert.Contains(t, turnErrs[0].Error(), "model unavailable")
}
