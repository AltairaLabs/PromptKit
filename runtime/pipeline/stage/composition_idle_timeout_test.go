package stage

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A composition whose steps are working is not idle (#3047): the enclosing
// pipeline's idle timer does not cut off a step slower than its window, while
// a step that has stalled is still cut off by its own bound.

// compIdleWindow is the enclosing pipeline's idle window in these tests; every
// slow step below takes several of them.
const compIdleWindow = 200 * time.Millisecond

// slowToolExecutor answers after delay, or with the context's error when the
// call ends first.
type slowToolExecutor struct{ delay time.Duration }

func (slowToolExecutor) Name() string { return "slow-tool" }

func (e slowToolExecutor) Execute(ctx context.Context, _ *tools.ToolDescriptor, _ json.RawMessage) (json.RawMessage, error) {
	select {
	case <-time.After(e.delay):
		return json.RawMessage(`{"done":true}`), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// trickleProvider streams its reply one piece per gap, pieces times; with
// pieces 0 it streams nothing and holds the stream open until the call ends.
type trickleProvider struct {
	*mock.Provider
	pieces int
	gap    time.Duration
}

func (p *trickleProvider) SupportsStreaming() bool { return true }

func (p *trickleProvider) PredictStream(ctx context.Context, _ providers.PredictionRequest) (<-chan providers.StreamChunk, error) {
	ch := make(chan providers.StreamChunk)
	go func() {
		defer close(ch)
		var text strings.Builder
		for range p.pieces {
			select {
			case <-time.After(p.gap):
			case <-ctx.Done():
				return
			}
			text.WriteString("x")
			select {
			case ch <- providers.StreamChunk{Delta: "x", Content: text.String()}:
			case <-ctx.Done():
				return
			}
		}
		if p.pieces == 0 {
			<-ctx.Done()
			return
		}
		stop := "stop"
		final := providers.StreamChunk{Content: text.String(), FinishReason: &stop,
			FinalResult: &providers.PredictionResponse{Content: text.String()}}
		select {
		case ch <- final:
		case <-ctx.Done():
		}
	}()
	return ch, nil
}

// runIdleComposition runs comp under a pipeline whose idle window is
// compIdleWindow and returns the turn's reply and error. The caller's context
// gives up after three seconds, so a step the idle bounds miss fails the test
// quickly instead of hanging.
func runIdleComposition(t *testing.T, comp *composition.Composition, deps CompositionExecutorDeps) (string, error) {
	t.Helper()
	cfg := DefaultPipelineConfig().WithIdleTimeout(compIdleWindow)
	pipe, err := NewPipelineBuilderWithConfig(cfg).Chain(NewCompositionStage("comp", comp, deps)).Build()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	msg := types.Message{Role: "user", Content: `{}`}
	res, err := pipe.ExecuteSync(ctx, NewMessageElement(&msg))
	if err != nil || res == nil || res.Response == nil {
		return "", err
	}
	return res.Response.Content, nil
}

// slowToolDeps is a registry whose tool "slow" answers after delay, under
// timeoutMs.
func slowToolDeps(t *testing.T, delay time.Duration, timeoutMs int) CompositionExecutorDeps {
	t.Helper()
	reg := tools.NewRegistry()
	reg.RegisterExecutor(slowToolExecutor{delay: delay})
	require.NoError(t, reg.Register(&tools.ToolDescriptor{
		Name: "slow", Description: "slow", Mode: "slow-tool", TimeoutMs: timeoutMs,
		InputSchema: json.RawMessage(`{"type":"object"}`),
	}))
	return CompositionExecutorDeps{ToolRegistry: reg}
}

var slowToolComposition = &composition.Composition{Version: 1, Output: "s", Steps: []*composition.Step{
	{ID: "s", Kind: composition.KindTool, Tool: "slow", Args: map[string]any{}},
}}

// promptStepDeps runs prompt task "p" on prov.
func promptStepDeps(t *testing.T, prov providers.Provider) CompositionExecutorDeps {
	t.Helper()
	reg := prompt.NewRegistryWithRepository(newMockRepo())
	registerSimplePrompt(t, reg, "p")
	return CompositionExecutorDeps{PromptRegistry: reg, Provider: prov, ToolRegistry: tools.NewRegistry()}
}

var promptStepComposition = &composition.Composition{Version: 1, Output: "d", Steps: []*composition.Step{
	{ID: "d", Kind: composition.KindPrompt, PromptTask: "p"},
}}

// A tool step that works for three idle windows completes.
func TestCompositionIdle_SlowToolStepCompletes(t *testing.T) {
	reply, err := runIdleComposition(t, slowToolComposition, slowToolDeps(t, 3*compIdleWindow, 5000))

	require.NoError(t, err)
	assert.JSONEq(t, `{"done":true}`, reply)
}

// A prompt step whose reply streams for over three idle windows completes.
func TestCompositionIdle_StreamingPromptStepCompletes(t *testing.T) {
	prov := &trickleProvider{Provider: mock.NewProvider("p", "m", false), pieces: 8, gap: compIdleWindow * 2 / 5}
	deps := promptStepDeps(t, prov)
	window := compIdleWindow
	deps.IdleTimeout = &window

	reply, err := runIdleComposition(t, promptStepComposition, deps)

	require.NoError(t, err)
	assert.Equal(t, `"xxxxxxxx"`, reply)
}

// A tool step that never answers is still cut off, by its own TimeoutMs.
func TestCompositionIdle_HungToolStepHitsItsTimeout(t *testing.T) {
	_, err := runIdleComposition(t, slowToolComposition, slowToolDeps(t, time.Hour, 400))

	require.Error(t, err)
	assert.ErrorIs(t, err, errToolFailed)
	assert.Contains(t, err.Error(), `tool "slow": tool reported failure: `+tools.ErrToolTimeout.Error()+": slow exceeded 400ms timeout")
	assert.False(t, errors.Is(err, ErrIdleTimeout), "got %v", err)
}

// A prompt step whose stream goes silent is cut off by its sub-pipeline's idle
// timer, which runs to the window deps.IdleTimeout gives it.
func TestCompositionIdle_StalledPromptStepHitsTheStepIdleTimeout(t *testing.T) {
	prov := &trickleProvider{Provider: mock.NewProvider("p", "m", false)}
	deps := promptStepDeps(t, prov)
	window := compIdleWindow
	deps.IdleTimeout = &window

	_, err := runIdleComposition(t, promptStepComposition, deps)

	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrIdleTimeout), "got %v", err)
	assert.Contains(t, err.Error(), `composition "comp"`)
}
