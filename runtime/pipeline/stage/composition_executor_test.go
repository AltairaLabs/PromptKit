package stage

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/engine"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// countingProviderHook is a minimal ProviderHook that counts AfterCall invocations.
type countingProviderHook struct {
	calls atomic.Int64
}

func (h *countingProviderHook) Name() string { return "counting-hook" }

func (h *countingProviderHook) BeforeCall(_ context.Context, _ *hooks.ProviderRequest) hooks.Decision {
	return hooks.Allow
}

func (h *countingProviderHook) AfterCall(_ context.Context, _ *hooks.ProviderRequest, _ *hooks.ProviderResponse) hooks.Decision {
	h.calls.Add(1)
	return hooks.Allow
}

func (h *countingProviderHook) count() int64 { return h.calls.Load() }

// registerSimplePrompt adds a trivial prompt template under taskID to reg.
// It uses the same mockRepository pattern already established in stages_core_test.go.
func registerSimplePrompt(t *testing.T, reg *prompt.Registry, taskID string) {
	t.Helper()
	cfg := &prompt.Config{
		Spec: prompt.Spec{
			TaskType:       taskID,
			SystemTemplate: "You are a helpful assistant.",
		},
	}
	if err := reg.RegisterConfig(taskID, cfg); err != nil {
		t.Fatalf("registerSimplePrompt: %v", err)
	}
}

// echoExecutor is a local tools.Executor that returns its args back as the result.
type echoExecutor struct{}

func (e *echoExecutor) Name() string { return "echo-exec" }

func (e *echoExecutor) Execute(_ context.Context, _ *tools.ToolDescriptor, args json.RawMessage) (json.RawMessage, error) {
	return args, nil
}

// failExecutor is a local tools.Executor whose result carries a non-empty Error string.
type failExecutor struct{ msg string }

func (f *failExecutor) Name() string { return "fail-exec" }

func (f *failExecutor) Execute(_ context.Context, _ *tools.ToolDescriptor, _ json.RawMessage) (json.RawMessage, error) {
	// Return valid JSON with an empty result; the caller must inspect ToolResult.Error.
	// Registry.Execute wraps executor errors as ToolResult.Error, but for a failure
	// we need the ToolResult.Error path, not the Go-error path.
	// Easiest: panic so we know if this is ever called wrong; but to get ToolResult.Error
	// we rely on the registry's error wrapping: return a Go error which the registry
	// turns into ToolResult{Error: <msg>}.
	return nil, &toolExecError{f.msg}
}

// toolExecError satisfies the error interface for failExecutor.
type toolExecError struct{ msg string }

func (e *toolExecError) Error() string { return e.msg }

// registerEchoTool registers a tool named toolName backed by echoExecutor.
func registerEchoTool(t *testing.T, reg *tools.Registry, toolName string) {
	t.Helper()
	exec := &echoExecutor{}
	reg.RegisterExecutor(exec)
	if err := reg.Register(&tools.ToolDescriptor{
		Name:        toolName,
		Description: "echo tool",
		Mode:        exec.Name(),
		InputSchema: []byte(`{"type":"object"}`),
	}); err != nil {
		t.Fatalf("registerEchoTool: %v", err)
	}
}

// registerFailingTool registers a tool named toolName whose execution returns an error,
// which the registry surfaces as ToolResult.Error.
func registerFailingTool(t *testing.T, reg *tools.Registry, toolName string) {
	t.Helper()
	exec := &failExecutor{msg: "kaboom"}
	reg.RegisterExecutor(exec)
	if err := reg.Register(&tools.ToolDescriptor{
		Name:        toolName,
		Description: "failing tool",
		Mode:        exec.Name(),
		InputSchema: []byte(`{"type":"object"}`),
	}); err != nil {
		t.Fatalf("registerFailingTool: %v", err)
	}
}

func TestCompositionExecutor_ToolStep(t *testing.T) {
	reg := tools.NewRegistry()
	registerEchoTool(t, reg, "echo")

	exec := NewCompositionStepExecutor(CompositionExecutorDeps{ToolRegistry: reg})

	step := &composition.Step{ID: "t", Kind: composition.KindTool, Tool: "echo"}
	out, err := exec(context.Background(), step, json.RawMessage(`{"x":1}`))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got["x"] != float64(1) {
		t.Errorf("echo tool output = %#v", got)
	}
}

func TestCompositionExecutor_ToolStepError(t *testing.T) {
	reg := tools.NewRegistry()
	registerFailingTool(t, reg, "boom")

	exec := NewCompositionStepExecutor(CompositionExecutorDeps{ToolRegistry: reg})
	step := &composition.Step{ID: "t", Kind: composition.KindTool, Tool: "boom"}
	if _, err := exec(context.Background(), step, json.RawMessage(`{}`)); err == nil {
		t.Fatal("expected error when tool reports an error")
	}
}

func TestCompositionExecutor_ToolStepNotFound(t *testing.T) {
	// Registry.Execute returns a Go error (not ToolResult.Error) when the tool
	// is not registered, exercising the err != nil branch in executeTool.
	exec := NewCompositionStepExecutor(CompositionExecutorDeps{ToolRegistry: tools.NewRegistry()})
	step := &composition.Step{ID: "t", Kind: composition.KindTool, Tool: "no-such-tool"}
	if _, err := exec(context.Background(), step, json.RawMessage(`{}`)); err == nil {
		t.Fatal("expected error for unregistered tool")
	}
}

func TestCompositionExecutor_ToolStepNilRegistry(t *testing.T) {
	exec := NewCompositionStepExecutor(CompositionExecutorDeps{}) // no ToolRegistry
	step := &composition.Step{ID: "t", Kind: composition.KindTool, Tool: "echo"}
	if _, err := exec(context.Background(), step, json.RawMessage(`{}`)); err == nil {
		t.Fatal("expected error when tool registry is nil")
	}
}

func TestCompositionExecutor_PromptStepNilProvider(t *testing.T) {
	// execLLM must return an error when provider or prompt registry is nil,
	// ensuring the switch routes prompt/agent steps into execLLM and that
	// execLLM guards against missing deps.
	exec := NewCompositionStepExecutor(CompositionExecutorDeps{}) // no provider, no registry
	for _, kind := range []composition.StepKind{composition.KindPrompt, composition.KindAgent} {
		step := &composition.Step{ID: "s", Kind: kind, PromptTask: "p"}
		_, err := exec(context.Background(), step, json.RawMessage(`{}`))
		if err == nil {
			t.Errorf("kind %q: expected error when provider/registry not configured", kind)
		}
	}
}

func TestCompositionExecutor_UnknownKind(t *testing.T) {
	exec := NewCompositionStepExecutor(CompositionExecutorDeps{})
	step := &composition.Step{ID: "s", Kind: "bogus"}
	if _, err := exec(context.Background(), step, json.RawMessage(`{}`)); err == nil {
		t.Fatal("expected error for unknown step kind")
	}
}

func TestCompositionExecutor_PromptStep(t *testing.T) {
	// mock.NewProvider returns a provider whose default response is "Mock response from test-id model test-model".
	prov := mock.NewProvider("test-id", "test-model", false)
	repo := newMockRepo()
	reg := prompt.NewRegistryWithRepository(repo)
	registerSimplePrompt(t, reg, "p")

	exec := NewCompositionStepExecutor(CompositionExecutorDeps{
		PromptRegistry: reg,
		Provider:       prov,
		ToolRegistry:   tools.NewRegistry(),
	})
	step := &composition.Step{ID: "s", Kind: composition.KindPrompt, PromptTask: "p"}
	out, err := exec(context.Background(), step, json.RawMessage(`"hello"`))
	if err != nil {
		t.Fatal(err)
	}
	if len(out) == 0 {
		t.Fatalf("expected non-empty output, got %s", out)
	}
	// Result must be valid JSON (responseToJSON ensures this).
	if !json.Valid(out) {
		t.Fatalf("output is not valid JSON: %s", out)
	}
}

// ResolveProvider picks each step's provider; Provider is only the fallback.
func TestCompositionExecutor_ResolveProviderPicksTheStepsProvider(t *testing.T) {
	fallback := mock.NewProvider("fallback", "fallback-model", false)
	chosen := mock.NewProvider("chosen", "chosen-model", false)
	reg := prompt.NewRegistryWithRepository(newMockRepo())
	registerSimplePrompt(t, reg, "p")

	var asked *composition.Step
	exec := NewCompositionStepExecutor(CompositionExecutorDeps{
		PromptRegistry: reg,
		Provider:       fallback,
		ToolRegistry:   tools.NewRegistry(),
		ResolveProvider: func(step *composition.Step) (providers.Provider, error) {
			asked = step
			return chosen, nil
		},
	})
	step := &composition.Step{ID: "s", Kind: composition.KindPrompt, PromptTask: "p", Provider: "drafter"}
	out, err := exec(context.Background(), step, json.RawMessage(`"hello"`))
	require.NoError(t, err)
	assert.Same(t, step, asked)
	assert.Contains(t, string(out), "chosen-model", "the step ran on the resolved provider")
	assert.NotContains(t, string(out), "fallback-model")
}

func TestCompositionExecutor_ResolveProviderError(t *testing.T) {
	reg := prompt.NewRegistryWithRepository(newMockRepo())
	registerSimplePrompt(t, reg, "p")
	exec := NewCompositionStepExecutor(CompositionExecutorDeps{
		PromptRegistry: reg,
		Provider:       mock.NewProvider("fallback", "m", false),
		ResolveProvider: func(*composition.Step) (providers.Provider, error) {
			return nil, fmt.Errorf("no provider bound to drafter")
		},
	})
	comp := &composition.Composition{Version: 1, Output: "s", Steps: []*composition.Step{
		{ID: "s", Kind: composition.KindPrompt, PromptTask: "p"},
	}}
	_, err := engine.New(exec).Execute(context.Background(), comp, json.RawMessage(`"x"`))
	require.Error(t, err)
	assert.Equal(t, `step "s": no provider bound to drafter`, err.Error())
}

func TestCompositionExecutor_AgentStepUsesTermination(t *testing.T) {
	prov := mock.NewProvider("test-id", "test-model", false)
	repo := newMockRepo()
	reg := prompt.NewRegistryWithRepository(repo)
	registerSimplePrompt(t, reg, "a")

	exec := NewCompositionStepExecutor(CompositionExecutorDeps{
		PromptRegistry: reg,
		Provider:       prov,
		ToolRegistry:   tools.NewRegistry(),
	})
	step := &composition.Step{
		ID:          "s",
		Kind:        composition.KindAgent,
		PromptTask:  "a",
		Tools:       []string{},
		Termination: &composition.Termination{MaxSteps: packspec.Ptr(5)},
	}
	out, err := exec(context.Background(), step, json.RawMessage(`"go"`))
	if err != nil {
		t.Fatal(err)
	}
	if len(out) == 0 {
		t.Fatalf("expected non-empty output, got %s", out)
	}
	if !json.Valid(out) {
		t.Fatalf("output is not valid JSON: %s", out)
	}
}

func TestCompositionExecutor_AgentStepTerminationToolCalled(t *testing.T) {
	// Covers the StopOnTool branch in execLLM when step.Termination.ToolCalled is set.
	prov := mock.NewProvider("test-id", "test-model", false)
	repo := newMockRepo()
	reg := prompt.NewRegistryWithRepository(repo)
	registerSimplePrompt(t, reg, "a")

	exec := NewCompositionStepExecutor(CompositionExecutorDeps{
		PromptRegistry: reg,
		Provider:       prov,
		ToolRegistry:   tools.NewRegistry(),
	})
	step := &composition.Step{
		ID:         "s",
		Kind:       composition.KindAgent,
		PromptTask: "a",
		Termination: &composition.Termination{
			MaxSteps:   packspec.Ptr(3),
			ToolCalled: "my_tool",
		},
	}
	out, err := exec(context.Background(), step, json.RawMessage(`"run"`))
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(out) {
		t.Fatalf("output is not valid JSON: %s", out)
	}
}

func TestCompositionExecutor_PromptStepNullInput(t *testing.T) {
	// Covers the stepInputToText null/empty paths.
	prov := mock.NewProvider("test-id", "test-model", false)
	repo := newMockRepo()
	reg := prompt.NewRegistryWithRepository(repo)
	registerSimplePrompt(t, reg, "p")

	exec := NewCompositionStepExecutor(CompositionExecutorDeps{
		PromptRegistry: reg,
		Provider:       prov,
		ToolRegistry:   tools.NewRegistry(),
	})
	step := &composition.Step{ID: "s", Kind: composition.KindPrompt, PromptTask: "p"}

	// null JSON input → empty message text
	out, err := exec(context.Background(), step, json.RawMessage(`null`))
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(out) {
		t.Fatalf("output is not valid JSON: %s", out)
	}
}

func TestCompositionExecutor_PromptStepObjectInput(t *testing.T) {
	// Covers the stepInputToText JSON-object (non-string) path.
	prov := mock.NewProvider("test-id", "test-model", false)
	repo := newMockRepo()
	reg := prompt.NewRegistryWithRepository(repo)
	registerSimplePrompt(t, reg, "p")

	exec := NewCompositionStepExecutor(CompositionExecutorDeps{
		PromptRegistry: reg,
		Provider:       prov,
		ToolRegistry:   tools.NewRegistry(),
	})
	step := &composition.Step{ID: "s", Kind: composition.KindPrompt, PromptTask: "p"}

	// object JSON input → passed through as compact JSON string
	out, err := exec(context.Background(), step, json.RawMessage(`{"key":"value"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(out) {
		t.Fatalf("output is not valid JSON: %s", out)
	}
}

func TestCompositionExecutor_ResponseFormatWithResolver(t *testing.T) {
	// Covers the responseFormat resolver path (SchemaResolver returns schema bytes).
	prov := mock.NewProvider("test-id", "test-model", false)
	repo := newMockRepo()
	reg := prompt.NewRegistryWithRepository(repo)
	registerSimplePrompt(t, reg, "p")

	resolver := func(path string) (json.RawMessage, error) {
		return json.RawMessage(`{"type":"object"}`), nil
	}
	exec := NewCompositionStepExecutor(CompositionExecutorDeps{
		PromptRegistry: reg,
		Provider:       prov,
		ToolRegistry:   tools.NewRegistry(),
		SchemaResolver: resolver,
	})
	step := &composition.Step{
		ID:           "s",
		Kind:         composition.KindPrompt,
		PromptTask:   "p",
		OutputSchema: "my_schema.json",
	}
	out, err := exec(context.Background(), step, json.RawMessage(`"hello"`))
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(out) {
		t.Fatalf("output is not valid JSON: %s", out)
	}
}

func TestCompositionExecutor_ResponseFormatResolverEmpty(t *testing.T) {
	// Covers the responseFormat resolver returning empty (nil ResponseFormat path).
	prov := mock.NewProvider("test-id", "test-model", false)
	repo := newMockRepo()
	reg := prompt.NewRegistryWithRepository(repo)
	registerSimplePrompt(t, reg, "p")

	resolver := func(path string) (json.RawMessage, error) {
		return nil, nil // declined
	}
	exec := NewCompositionStepExecutor(CompositionExecutorDeps{
		PromptRegistry: reg,
		Provider:       prov,
		ToolRegistry:   tools.NewRegistry(),
		SchemaResolver: resolver,
	})
	step := &composition.Step{
		ID:           "s",
		Kind:         composition.KindPrompt,
		PromptTask:   "p",
		OutputSchema: "my_schema.json",
	}
	out, err := exec(context.Background(), step, json.RawMessage(`"hello"`))
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(out) {
		t.Fatalf("output is not valid JSON: %s", out)
	}
}

func TestCompositionExecutor_ResponseFormatResolverError(t *testing.T) {
	// Covers the responseFormat resolver returning an error.
	exec := NewCompositionStepExecutor(CompositionExecutorDeps{
		PromptRegistry: prompt.NewRegistryWithRepository(newMockRepo()),
		Provider:       mock.NewProvider("test-id", "test-model", false),
		ToolRegistry:   tools.NewRegistry(),
		SchemaResolver: func(path string) (json.RawMessage, error) {
			return nil, fmt.Errorf("schema not found: %s", path)
		},
	})
	step := &composition.Step{
		ID:           "s",
		Kind:         composition.KindPrompt,
		PromptTask:   "p",
		OutputSchema: "bad_schema.json",
	}
	if _, err := exec(context.Background(), step, json.RawMessage(`"hello"`)); err == nil {
		t.Fatal("expected error when schema resolver returns an error")
	}
}

// A step whose context the caller cancels reports the cancellation, so the
// composition's caller can tell "I stopped it" from "the step failed". The
// sub-pipeline treats a caller cancel as silent and returns no response; the
// executor must not turn that into "produced no response".
func TestCompositionExecutor_CancelledContext(t *testing.T) {
	prov := mock.NewProvider("test-id", "test-model", false)
	repo := newMockRepo()
	reg := prompt.NewRegistryWithRepository(repo)
	registerSimplePrompt(t, reg, "p")

	exec := NewCompositionStepExecutor(CompositionExecutorDeps{
		PromptRegistry: reg,
		Provider:       prov,
		ToolRegistry:   tools.NewRegistry(),
	})
	step := &composition.Step{ID: "s", Kind: composition.KindPrompt, PromptTask: "p"}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out, err := exec(ctx, step, json.RawMessage(`"hello"`))
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, out)

	// The engine names the step.
	comp := &composition.Composition{Version: 1, Output: "s", Steps: []*composition.Step{step}}
	_, err = engine.New(exec).Execute(ctx, comp, json.RawMessage(`"hello"`))
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, `step "s": context canceled`, err.Error())
}

func TestCompositionExecutor_ResponseJSONPassthrough(t *testing.T) {
	// Covers the responseToJSON JSON-passthrough path: when the mock returns
	// content that is already valid JSON AND the step has an OutputSchema
	// (structured=true), responseToJSON returns it unchanged.
	repo := mock.NewInMemoryMockRepository(`{"answer":42}`)
	prov := mock.NewProviderWithRepository("test-id", "test-model", false, repo)
	mockRepo := newMockRepo()
	reg := prompt.NewRegistryWithRepository(mockRepo)
	registerSimplePrompt(t, reg, "p")

	exec := NewCompositionStepExecutor(CompositionExecutorDeps{
		PromptRegistry: reg,
		Provider:       prov,
		ToolRegistry:   tools.NewRegistry(),
	})
	// OutputSchema non-empty → structured=true → JSON passthrough applies.
	step := &composition.Step{ID: "s", Kind: composition.KindPrompt, PromptTask: "p", OutputSchema: "schemas/x.json"}
	out, err := exec(context.Background(), step, json.RawMessage(`"hello"`))
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(out) {
		t.Fatalf("output is not valid JSON: %s", out)
	}
	// The JSON object passthrough means the output IS the mock's JSON content.
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("expected JSON object passthrough, got: %s", out)
	}
}

func TestCompositionExecutor_TextStepNullLiteralEncodedAsString(t *testing.T) {
	// I2 regression test: a TEXT step (no OutputSchema) whose provider returns
	// the literal text "null" must produce the JSON string "\"null\"", NOT raw
	// JSON null. Without the fix, json.Valid("null") is true and the old code
	// would pass through null, making the output ambiguous/corrupt.
	repo := mock.NewInMemoryMockRepository("null")
	prov := mock.NewProviderWithRepository("test-id", "test-model", false, repo)
	mockRepo := newMockRepo()
	reg := prompt.NewRegistryWithRepository(mockRepo)
	registerSimplePrompt(t, reg, "p")

	exec := NewCompositionStepExecutor(CompositionExecutorDeps{
		PromptRegistry: reg,
		Provider:       prov,
		ToolRegistry:   tools.NewRegistry(),
	})
	// No OutputSchema → structured=false → plain text encoding required.
	step := &composition.Step{ID: "s", Kind: composition.KindPrompt, PromptTask: "p"}
	out, err := exec(context.Background(), step, json.RawMessage(`"hello"`))
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(out) {
		t.Fatalf("output is not valid JSON: %s", out)
	}
	// Must be a JSON string, not raw null.
	var s string
	if err := json.Unmarshal(out, &s); err != nil {
		t.Fatalf("expected JSON string encoding of text, got: %s (err: %v)", out, err)
	}
}

// runStageOverChannel drives a single stage through one StreamElement and drains
// the output channel. It is used by focused unit tests that need to observe
// side-effects on shared state (e.g. TurnState) after Process completes.
func runStageOverChannel(t *testing.T, s Stage) {
	t.Helper()
	in := make(chan StreamElement, 1)
	in <- NewMessageElement(&types.Message{Role: core.RoleUser, Content: "x"})
	close(in)
	out := make(chan StreamElement, 1)
	done := make(chan error, 1)
	go func() { done <- s.Process(context.Background(), in, out) }()
	for range out {
	}
	if err := <-done; err != nil {
		t.Fatalf("stage.Process: %v", err)
	}
}

func TestCompositionExecutor_HooksFirePerStep(t *testing.T) {
	// Regression guard: a ProviderHook registered on CompositionExecutorDeps.HookRegistry
	// must fire during the sub-pipeline executed for each composition step.
	prov := mock.NewProvider("test-id", "test-model", false)
	repo := newMockRepo()
	reg := prompt.NewRegistryWithRepository(repo)
	registerSimplePrompt(t, reg, "p")

	hk := &countingProviderHook{}
	hookReg := hooks.NewRegistry(hooks.WithProviderHook(hk))

	exec := NewCompositionStepExecutor(CompositionExecutorDeps{
		PromptRegistry: reg,
		Provider:       prov,
		ToolRegistry:   tools.NewRegistry(),
		HookRegistry:   hookReg,
	})
	step := &composition.Step{ID: "s", Kind: composition.KindPrompt, PromptTask: "p"}
	if _, err := exec(context.Background(), step, json.RawMessage(`"x"`)); err != nil {
		t.Fatal(err)
	}
	if hk.count() == 0 {
		t.Error("expected the provider hook to fire for the step's sub-pipeline, but AfterCall count is 0")
	}
}

// recordingProvider is a minimal providers.Provider stub that records the
// PredictionRequest.Metadata from the most recent Predict call. Used to verify
// that BaseMetadata is threaded through to the provider request.
type recordingProvider struct {
	lastMetadata map[string]interface{}
}

func (r *recordingProvider) ID() string                               { return "recording" }
func (r *recordingProvider) Name() string                             { return "recording" }
func (r *recordingProvider) Type() base.ProviderType                  { return base.ProviderTypeInference }
func (r *recordingProvider) Pricing() *base.PricingDescriptor         { return nil }
func (r *recordingProvider) Validate() error                          { return nil }
func (r *recordingProvider) Init(_ context.Context) error             { return nil }
func (r *recordingProvider) HealthCheck(_ context.Context) error      { return nil }
func (r *recordingProvider) Model() string                            { return "recording-model" }
func (r *recordingProvider) SupportsStreaming() bool                  { return false }
func (r *recordingProvider) ShouldIncludeRawOutput() bool             { return false }
func (r *recordingProvider) CalculateCost(_, _, _ int) types.CostInfo { return types.CostInfo{} }
func (r *recordingProvider) Close() error                             { return nil }

func (r *recordingProvider) Predict(_ context.Context, req providers.PredictionRequest) (providers.PredictionResponse, error) {
	r.lastMetadata = req.Metadata
	return providers.PredictionResponse{Content: "ok"}, nil
}

func (r *recordingProvider) PredictStream(_ context.Context, req providers.PredictionRequest) (<-chan providers.StreamChunk, error) {
	r.lastMetadata = req.Metadata
	ch := make(chan providers.StreamChunk, 1)
	ch <- providers.StreamChunk{Content: "ok", Delta: "ok", FinishReason: strPtr("stop"),
		FinalResult: &providers.PredictionResponse{Content: "ok"}}
	close(ch)
	return ch, nil
}

func strPtr(s string) *string { return &s }

// TestCompositionExecutor_BaseMetadataThreaded verifies that keys set in
// CompositionExecutorDeps.BaseMetadata are forwarded to the provider's
// PredictionRequest.Metadata alongside the composition_step_id.
// This covers the BaseMetadata merge added in the inline-fixes PR.
func TestCompositionExecutor_BaseMetadataThreaded(t *testing.T) {
	repo := newMockRepo()
	reg := prompt.NewRegistryWithRepository(repo)
	registerSimplePrompt(t, reg, "p")

	prov := &recordingProvider{}

	exec := NewCompositionStepExecutor(CompositionExecutorDeps{
		PromptRegistry: reg,
		Provider:       prov,
		ToolRegistry:   tools.NewRegistry(),
		BaseMetadata: map[string]interface{}{
			"mock_scenario_id": "sc1",
			"extra_key":        "extra_val",
		},
	})

	step := &composition.Step{ID: "my-step", Kind: composition.KindPrompt, PromptTask: "p"}
	if _, err := exec(context.Background(), step, json.RawMessage(`"hello"`)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	got := prov.lastMetadata
	if got == nil {
		t.Fatal("provider received nil metadata — BaseMetadata was not threaded")
	}

	// composition_step_id must be stamped
	if got["composition_step_id"] != "my-step" {
		t.Errorf("composition_step_id = %v, want %q", got["composition_step_id"], "my-step")
	}

	// base metadata keys must be merged in
	if got["mock_scenario_id"] != "sc1" {
		t.Errorf("mock_scenario_id = %v, want %q", got["mock_scenario_id"], "sc1")
	}
	if got["extra_key"] != "extra_val" {
		t.Errorf("extra_key = %v, want %q", got["extra_key"], "extra_val")
	}
}

// selectiveInputGuardrail enforces on any step input containing "blocked",
// and counts how many step inputs it was allowed to inspect.
type selectiveInputGuardrail struct {
	mu   sync.Mutex
	seen int
}

func (h *selectiveInputGuardrail) Name() string { return "selective_input" }

func (h *selectiveInputGuardrail) BeforeCall(
	_ context.Context, req *hooks.ProviderRequest,
) hooks.Decision {
	if req == nil || len(req.Messages) == 0 {
		return hooks.Allow
	}
	last := req.Messages[len(req.Messages)-1]
	if last.Role != "user" {
		return hooks.Allow
	}
	h.mu.Lock()
	h.seen++
	h.mu.Unlock()
	if strings.Contains(last.GetContent(), "blocked") {
		req.Replacement = "Step blocked by policy."
		return hooks.Enforced("input blocked", map[string]any{
			"validator_type": "test_input",
		})
	}
	return hooks.Allow
}

func (h *selectiveInputGuardrail) AfterCall(
	_ context.Context, _ *hooks.ProviderRequest, _ *hooks.ProviderResponse,
) hooks.Decision {
	return hooks.Allow
}

func (h *selectiveInputGuardrail) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.seen
}

// TestCompositionExecutor_GuardrailBlocksStepWithoutAbortingComposition proves
// enforcement is scoped to the firing step's ProviderStage: the blocked step
// yields the canned text as its output and returns no error, so the caller can
// run the next step. It also proves the input gate re-arms per step: the
// guardrail independently evaluates each step's input (count()==2), and step 2
// is not enforced even though its sub-pipeline's round numbering restarts at 1
// like step 1's did. A Round==1 gate would have fired on both steps (round
// numbering is per-ProviderStage, so it is 1 in every step, not just the
// first) and blocked step 2 too, which assert.NotContains below would catch.
func TestCompositionExecutor_GuardrailBlocksStepWithoutAbortingComposition(t *testing.T) {
	prov := mock.NewProvider("test-id", "test-model", false)
	repo := newMockRepo()
	reg := prompt.NewRegistryWithRepository(repo)
	registerSimplePrompt(t, reg, "p")

	guard := &selectiveInputGuardrail{}
	exec := NewCompositionStepExecutor(CompositionExecutorDeps{
		PromptRegistry: reg,
		Provider:       prov,
		ToolRegistry:   tools.NewRegistry(),
		HookRegistry:   hooks.NewRegistry(hooks.WithProviderHook(guard)),
	})

	// Step 1: input trips the guardrail.
	step1 := &composition.Step{ID: "s1", Kind: composition.KindPrompt, PromptTask: "p"}
	out1, err := exec(context.Background(), step1, json.RawMessage(`"this is blocked"`))
	require.NoError(t, err, "enforcement must not fail the step")
	require.True(t, json.Valid(out1), "blocked step must still produce valid JSON output")
	assert.Contains(t, string(out1), "Step blocked by policy.",
		"blocked step's output must be the canned text")

	// Step 2: clean input — proves the composition can carry on, and that the
	// guardrail evaluates this step's input too (round numbering restarted).
	step2 := &composition.Step{ID: "s2", Kind: composition.KindPrompt, PromptTask: "p"}
	out2, err := exec(context.Background(), step2, json.RawMessage(`"this is fine"`))
	require.NoError(t, err)
	require.True(t, json.Valid(out2))
	assert.NotContains(t, string(out2), "Step blocked by policy.",
		"clean step must get the provider's real response")

	assert.Equal(t, 2, guard.count(),
		"input guardrail must evaluate once per step, not once for the whole composition")
}

func TestCompositionExecutor_ToolScopeIsTheStepsOwn(t *testing.T) {
	// The step's own list decides: its prompt's neither narrows nor adds to it, and is
	// used only when the step has none.
	cases := []struct {
		name        string
		promptTools []string
		stepTools   []string
		want        []string
	}{
		{"overlap", []string{"a", "b", "c"}, []string{"b", "c", "d"}, []string{"b", "c", "d"}},
		{"no overlap", []string{"a"}, []string{"z"}, []string{"z"}},
		{"empty step tools", []string{"a", "b"}, []string{}, []string{}},
		{"no step tools: the prompt's", []string{"a", "mcp__crm__*"}, nil, []string{"a", "mcp__crm__*"}},
		{"empty prompt tools", nil, []string{"a"}, []string{"a"}},
		{"a pattern is no name", []string{"lookup"}, []string{"*", "mcp__crm__*", "a"}, []string{"a"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ts := &TurnState{AllowedTools: c.promptTools}
			st := &toolScopeStage{turnState: ts, step: &composition.Step{Kind: composition.KindAgent, Tools: c.stepTools}}
			runStageOverChannel(t, st)
			got := ts.AllowedTools
			// nil and []string{} are equal here: compare lengths, then elements.
			if len(got) != len(c.want) {
				t.Fatalf("got %v, want %v", got, c.want)
			}
			for i := range c.want {
				if got[i] != c.want[i] {
					t.Fatalf("got %v, want %v", got, c.want)
				}
			}
		})
	}
}

// A prompt step has no tools, whatever its prompt lists.
func TestCompositionExecutor_PromptStepHasNoTools(t *testing.T) {
	ts := &TurnState{AllowedTools: []string{"a"}}
	runStageOverChannel(t, &toolScopeStage{turnState: ts, step: &composition.Step{Kind: composition.KindPrompt}})
	assert.Equal(t, 0, len(ts.AllowedTools))
}

// A step runs with its prompt's parameters, and its model_overrides entry's
// for the step provider's model, as an opened prompt does (#2205).
func TestCompositionExecutor_StepCarriesPromptParameters(t *testing.T) {
	maxTokens, temp, overrideTemp := 300, 0.8, 0.4
	reg := prompt.NewRegistryWithRepository(newMockRepo())
	require.NoError(t, reg.RegisterConfig("p", &prompt.Config{Spec: prompt.Spec{
		TaskType: "p", SystemTemplate: "You are a helpful assistant.",
		Parameters: &prompt.ParametersPack{MaxTokens: &maxTokens, Temperature: &temp},
		ModelOverrides: map[string]prompt.ModelOverride{
			"step-model": {Parameters: &prompt.ParametersPack{Temperature: &overrideTemp}},
		},
	}}))

	prov := newCallRecordingProvider("step", false)
	prov.ToolProvider = mock.NewToolProvider("step", "step-model", false, nil)
	exec := NewCompositionStepExecutor(CompositionExecutorDeps{PromptRegistry: reg, Provider: prov})
	_, err := exec(context.Background(),
		&composition.Step{ID: "s", Kind: composition.KindPrompt, PromptTask: "p"}, json.RawMessage(`"hi"`))
	require.NoError(t, err)

	require.Len(t, prov.rounds, 1)
	assert.Equal(t, 300, prov.rounds[0].maxTokens)
	assert.InDelta(t, 0.4, prov.rounds[0].temperature, 1e-6)
}

// An agent step whose tool call the ApprovalChecker holds fails with
// ErrCompositionToolNeedsApproval, naming the tool, and the tool never runs:
// a step cannot wait for the approval (#2603).
func TestCompositionExecutor_ApprovalHeldToolFailsTheStep(t *testing.T) {
	reg := prompt.NewRegistryWithRepository(newMockRepo())
	require.NoError(t, reg.RegisterConfig("a", &prompt.Config{Spec: prompt.Spec{
		TaskType: "a", SystemTemplate: "You are a helpful assistant.", AllowedTools: []string{"search"},
	}}))
	toolReg := tools.NewRegistry()
	registerEchoTool(t, toolReg, "search")
	exec := NewCompositionStepExecutor(CompositionExecutorDeps{
		PromptRegistry: reg,
		Provider:       &toolCallingProvider{Provider: mock.NewProvider("p", "m", false)},
		ToolRegistry:   toolReg,
		ApprovalChecker: func(_ context.Context, _, _ string, _ map[string]any) *tools.PendingToolInfo {
			return &tools.PendingToolInfo{Reason: "requires_approval"}
		},
	})
	step := &composition.Step{
		ID: "s", Kind: composition.KindAgent, PromptTask: "a", Tools: []string{"search"},
		Termination: &composition.Termination{MaxSteps: packspec.Ptr(3)},
	}

	out, err := exec(context.Background(), step, json.RawMessage(`"look it up"`))

	require.ErrorIs(t, err, ErrCompositionToolNeedsApproval)
	assert.Contains(t, err.Error(), `tool "search"`)
	assert.Nil(t, out)
}

// executeStage runs cs's composition on input, and returns the calls it waits on.
func executeStage(cs *CompositionStage, input json.RawMessage) ([]*waitingCall, error) {
	run, err := newCompositionRun(cs.comp, input)
	if err != nil {
		return nil, err
	}
	_, waits, err := cs.execute(context.Background(), run)
	if waits == nil {
		return nil, err
	}
	return waits.calls, err
}

// A step held for approval waits. It is not retried, even with `retry: {}`:
// another attempt repeats the step's rounds and meets the same hold.
func TestCompositionStage_ApprovalHeldStepIsNotRetried(t *testing.T) {
	reg := prompt.NewRegistryWithRepository(newMockRepo())
	require.NoError(t, reg.RegisterConfig("a", &prompt.Config{Spec: prompt.Spec{
		TaskType: "a", SystemTemplate: "You are a helpful assistant.", AllowedTools: []string{"search"},
	}}))
	toolReg := tools.NewRegistry()
	registerEchoTool(t, toolReg, "search")
	prov := &toolCallingProvider{Provider: mock.NewProvider("p", "m", false)}
	deps := CompositionExecutorDeps{
		PromptRegistry: reg, Provider: prov, ToolRegistry: toolReg,
		ApprovalChecker: func(_ context.Context, _, _ string, _ map[string]any) *tools.PendingToolInfo {
			return &tools.PendingToolInfo{Reason: "requires_approval"}
		},
	}
	comp := &composition.Composition{Version: 1, Output: "s", Steps: []*composition.Step{{
		ID: "s", Kind: composition.KindAgent, PromptTask: "a", Tools: []string{"search"},
		Modifiers: &composition.StepModifiers{Retry: &composition.RetryModifier{}},
	}}}
	rec := NewCompositionRecorder()

	open, err := executeStage(NewCompositionStageWithRecorder("c", comp, deps, rec), json.RawMessage(`"look it up"`))

	require.NoError(t, err)
	require.Len(t, open, 1)
	assert.Equal(t, "search", open[0].Pending.ToolName)
	assert.Equal(t, 1, prov.callCount())
	assert.Nil(t, rec.Snapshot(), "a step that waits has not completed")
}
