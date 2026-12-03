package session

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	mock "github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// callingStage is a host's own pipeline stage that does not run tools: it
// answers the first input with an assistant turn making calls, and records
// the tool responses and result messages the session sends back.
type callingStage struct {
	calls     []types.MessageToolCall
	mu        sync.Mutex
	responses []providers.ToolResponse
	results   []types.Message
}

func (*callingStage) Name() string          { return "calling" }
func (*callingStage) Type() stage.StageType { return stage.StageTypeTransform }

func (s *callingStage) Process(ctx context.Context, in <-chan stage.StreamElement, out chan<- stage.StreamElement) error {
	defer close(out)
	called := false
	for elem := range in {
		s.mu.Lock()
		s.responses = append(s.responses, elem.Meta.ToolResponses...)
		s.results = append(s.results, elem.Meta.ToolResultMessages...)
		s.mu.Unlock()
		if called {
			continue
		}
		called = true
		call := stage.NewMessageElement(&types.Message{Role: "assistant", ToolCalls: s.calls})
		call.EndOfStream = true
		select {
		case out <- call:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (s *callingStage) recorded() ([]providers.ToolResponse, []types.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]providers.ToolResponse(nil), s.responses...), append([]types.Message(nil), s.results...)
}

// runLegacyToolTurn runs one tool turn of a session the host built with a
// pipeline that does not run tools, so the session runs the calls itself,
// and returns what it sent back once every call is answered.
func runLegacyToolTurn(
	t *testing.T, reg *tools.Registry, checker AsyncToolChecker, calls []types.MessageToolCall,
) ([]providers.ToolResponse, []types.Message) {
	t.Helper()
	st := &callingStage{calls: calls}
	builder := func(context.Context, providers.Provider, providers.StreamInputSupport,
		*providers.StreamingInputConfig, string, statestore.Store) (*stage.StreamPipeline, error) {
		return stage.NewPipelineBuilder().Chain(st).Build()
	}
	sess, err := NewDuplexSession(context.Background(), &DuplexSessionConfig{
		Provider:         mock.NewProvider("mock", "mock-model", false),
		PipelineBuilder:  builder,
		ToolRegistry:     reg,
		AsyncToolChecker: checker,
	})
	require.NoError(t, err)
	defer sess.Close()
	require.NoError(t, sess.SendText(context.Background(), "go"))
	require.Eventually(t, func() bool {
		responses, _ := st.recorded()
		return len(responses) == len(calls)
	}, lifecycleWait, 5*time.Millisecond, "the calls' results never reached the pipeline")
	return st.recorded()
}

// A multimodal result the session runs itself is recorded with the note
// naming the outputs its call presented, as the model was given it: the
// history's parts end with the note the model's text ends with.
func TestDuplexSession_MultimodalResultRecordsTheNote(t *testing.T) {
	image := types.NewImagePartFromURL("https://example.com/chart.png", nil)
	reg := makeRegistry(&presentingTestExecutor{result: &tools.ToolExecutionResult{
		Status: tools.ToolStatusComplete, Content: json.RawMessage(`"plotted"`),
		Parts:   []types.ContentPart{types.NewTextPart("plotted"), image},
		Outputs: []types.PresentedOutput{legacyChart},
	}})
	registerTool(t, reg, "plot", "presenting")

	responses, results := runLegacyToolTurn(t, reg, nil, []types.MessageToolCall{
		{ID: "c1", Name: "plot", Args: json.RawMessage(`{}`)},
	})

	note := "Presented chart.png (image/png)"
	assert.Equal(t, "\"plotted\"\n\n"+note, responses[0].Result)
	require.Len(t, results, 1)
	tr := results[0].ToolResult
	require.NotNil(t, tr)
	assert.Equal(t, []types.ContentPart{types.NewTextPart("plotted"), image, types.NewTextPart("\n\n" + note)}, tr.Parts)
	assert.Equal(t, []types.PresentedOutput{legacyChart}, tr.Outputs)
}

// A call the host's AsyncToolChecker runs itself presents the files it
// declares in HandlerOutputs: the result message keeps them and the model is
// given the note naming them, whether the handler succeeded or failed.
func TestDuplexSession_CheckerHandledCallPresentsOutputs(t *testing.T) {
	report := types.PresentedOutput{ID: "out-2", Filename: "report.pdf", MIMEType: "application/pdf"}
	reg := makeRegistry(&presentingTestExecutor{})
	registerTool(t, reg, "plot", "presenting")
	registerTool(t, reg, "report", "presenting")
	checker := func(_ context.Context, _, name string, _ map[string]any) *AsyncToolCheckResult {
		if name == "plot" {
			return &AsyncToolCheckResult{
				Handled: true, HandlerResult: json.RawMessage(`"plotted"`),
				HandlerOutputs: []types.PresentedOutput{legacyChart},
			}
		}
		return &AsyncToolCheckResult{
			Handled: true, HandlerError: assert.AnError,
			HandlerOutputs: []types.PresentedOutput{report},
		}
	}

	responses, results := runLegacyToolTurn(t, reg, checker, []types.MessageToolCall{
		{ID: "c1", Name: "plot", Args: json.RawMessage(`{}`)},
		{ID: "c2", Name: "report", Args: json.RawMessage(`{}`)},
	})

	require.Len(t, responses, 2)
	require.Len(t, results, 2)
	assert.Equal(t, "\"plotted\"\n\nPresented chart.png (image/png)", responses[0].Result)
	assert.Equal(t, []types.PresentedOutput{legacyChart}, results[0].ToolResult.Outputs)
	assert.Equal(t, responses[0].Result, results[0].ToolResult.GetTextContent())

	failed := assert.AnError.Error() + "\n\nPresented report.pdf (application/pdf)"
	assert.Equal(t, failed, responses[1].Result)
	assert.True(t, responses[1].IsError)
	assert.Equal(t, []types.PresentedOutput{report}, results[1].ToolResult.Outputs)
	assert.Equal(t, failed, results[1].ToolResult.GetTextContent())
	assert.Equal(t, assert.AnError.Error(), results[1].ToolResult.Error)
}
