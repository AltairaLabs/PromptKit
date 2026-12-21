package sdk

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/inference"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/metrics"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/sdk/v2/internal/pack"

	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
)

// captureLogs redirects the global logger to a buffer for the duration
// of a test. Not goroutine-safe across parallel tests.
// captureLogs points the GLOBAL logger at a buffer for the duration of one
// test, and restores it afterwards.
//
// Both halves matter, and neither was here before. The logger is process-wide,
// so a pipeline goroutine started by any other test writes into whatever buffer
// is installed — concurrently with the capturing test reading it, which the race
// detector caught (CI, 2026-09-18: a StreamPipeline stage writing while
// TestAgentToolResolver_WarnsOnlyForUnknownQualifiedAgent read). An
// unsynchronized bytes.Buffer cannot take that. Not restoring the logger left
// every later test writing into a dead test's buffer.
func captureLogs(t *testing.T) *safeBuffer {
	t.Helper()
	buf := &safeBuffer{}
	h := slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})
	previous := logger.GetLogger()
	logger.SetLogger(slog.New(h))
	t.Cleanup(func() { logger.SetLogger(previous) })
	return buf
}

// safeBuffer is a bytes.Buffer that tolerates the concurrent writes a global
// logger inevitably receives.
type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *safeBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func TestFilterInvalidEvalDefs_UnknownType(t *testing.T) {
	logs := captureLogs(t)

	reg := evals.NewEvalTypeRegistry()
	defs := []evals.EvalDef{
		{ID: "good", Type: "max_length", Trigger: evals.TriggerEveryTurn, Params: map[string]any{"max": 100}},
		{ID: "bad", Type: "nonexistent_type", Trigger: evals.TriggerEveryTurn},
	}

	filtered := filterInvalidEvalDefs(defs, reg)
	require.Len(t, filtered, 1)
	assert.Equal(t, "good", filtered[0].ID)

	logOut := logs.String()
	assert.Contains(t, logOut, "Skipping unusable pack eval")
	assert.Contains(t, logOut, "bad")
}

func TestFilterInvalidEvalDefs_MissingRequiredParam(t *testing.T) {
	logs := captureLogs(t)

	reg := evals.NewEvalTypeRegistry()
	defs := []evals.EvalDef{
		{ID: "good", Type: "max_length", Trigger: evals.TriggerEveryTurn, Params: map[string]any{"max_characters": 100}},
		{ID: "bad", Type: "max_length", Trigger: evals.TriggerEveryTurn, Params: map[string]any{}},
	}

	filtered := filterInvalidEvalDefs(defs, reg)
	require.Len(t, filtered, 1)
	assert.Equal(t, "good", filtered[0].ID)
	assert.Contains(t, logs.String(), "Skipping unusable pack eval")
}

func TestFilterInvalidEvalDefs_AllValid(t *testing.T) {
	_ = captureLogs(t)

	reg := evals.NewEvalTypeRegistry()
	defs := []evals.EvalDef{
		{ID: "a", Type: "max_length", Trigger: evals.TriggerEveryTurn, Params: map[string]any{"max": 100}},
		{ID: "b", Type: "min_length", Trigger: evals.TriggerEveryTurn, Params: map[string]any{"min": 1}},
	}
	filtered := filterInvalidEvalDefs(defs, reg)
	assert.Len(t, filtered, 2)
}

func TestNewEvalMiddleware_DisabledReturnsNil(t *testing.T) {
	conv := &Conversation{
		config: &config{evalsDisabled: true},
		pack:   &pack.Pack{},
		prompt: &pack.Prompt{},
	}

	mw := newEvalMiddleware(conv)
	if mw != nil {
		t.Error("expected nil middleware when evals disabled")
	}
}

func TestNewEvalMiddleware_NoDefsReturnsNil(t *testing.T) {
	conv := &Conversation{
		config: &config{},
		pack:   &pack.Pack{}, // No evals
		prompt: &pack.Prompt{},
	}

	mw := newEvalMiddleware(conv)
	if mw != nil {
		t.Error("expected nil middleware when no eval defs")
	}
}

func TestNewEvalMiddleware_WithDefs(t *testing.T) {
	conv := &Conversation{
		config: &config{},
		pack: &pack.Pack{Pack: packspec.Pack{
			Evals: []*evals.EvalDef{
				{ID: "e1", Type: "contains", Trigger: evals.TriggerEveryTurn},
			},
		}},
		prompt: &pack.Prompt{},
	}

	mw := newEvalMiddleware(conv)
	if mw == nil {
		t.Fatal("expected non-nil middleware when defs exist")
	}
	if len(mw.defs) != 1 {
		t.Errorf("expected 1 def, got %d", len(mw.defs))
	}
}

func TestNewEvalMiddleware_WithExplicitRunner(t *testing.T) {
	registry := evals.NewEvalTypeRegistry()
	runner := evals.NewEvalRunner(registry)

	conv := &Conversation{
		config: &config{evalRunner: runner},
		pack: &pack.Pack{Pack: packspec.Pack{
			Evals: []*evals.EvalDef{
				{ID: "e1", Type: "contains", Trigger: evals.TriggerEveryTurn,
					Params: map[string]any{"patterns": []any{"hi"}}},
			},
		}},
		prompt: &pack.Prompt{},
	}

	mw := newEvalMiddleware(conv)
	if mw == nil {
		t.Fatal("expected non-nil middleware")
	}
	// The middleware clones the user-supplied runner so per-conversation
	// wiring (emitter, hooks) never mutates shared state. Registry
	// equivalence is covered by TestEvalRunner_Clone in the runtime
	// package; here we only assert that the middleware runner is not
	// the exact same instance as the user-supplied source.
	if mw.runner == runner {
		t.Error("middleware should clone the user-supplied runner, not reuse it")
	}
}

// countingEvalHook records how many results it observed.
type countingEvalHook struct {
	mu    sync.Mutex
	count int
	names []string
}

func (c *countingEvalHook) Name() string { return "counting" }

func (c *countingEvalHook) OnEvalResult(
	_ context.Context, def *evals.EvalDef, _ *evals.EvalContext, _ *evals.EvalResult,
) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.count++
	c.names = append(c.names, def.ID)
}

func TestWithEvalHook_NilRejected(t *testing.T) {
	var cfg config
	err := WithEvalHook(nil)(&cfg)
	if err == nil {
		t.Fatal("expected error when registering nil hook")
	}
}

func TestWithEvalHook_AccumulatesMultipleHooks(t *testing.T) {
	var cfg config
	h1 := &countingEvalHook{}
	h2 := &countingEvalHook{}
	if err := WithEvalHook(h1)(&cfg); err != nil {
		t.Fatalf("WithEvalHook h1: %v", err)
	}
	if err := WithEvalHook(h2)(&cfg); err != nil {
		t.Fatalf("WithEvalHook h2: %v", err)
	}
	if len(cfg.evalHooks) != 2 {
		t.Errorf("expected 2 hooks, got %d", len(cfg.evalHooks))
	}
}

func TestEvalMiddleware_DoesNotMutateSharedRunner(t *testing.T) {
	// Regression: a user-supplied runner passed via WithEvalRunner must not
	// accumulate hooks across multiple Open() calls. Two conversations built
	// from the same runner + WithEvalHook should each see exactly one hook
	// invocation per eval, not two.
	registry := evals.NewEvalTypeRegistry()
	sharedRunner := evals.NewEvalRunner(registry)
	hook := &countingEvalHook{}

	makeConv := func() *Conversation {
		return &Conversation{
			config: &config{
				evalRunner: sharedRunner,
				evalHooks:  []evals.EvalHook{hook},
			},
			pack: &pack.Pack{Pack: packspec.Pack{
				Evals: []*evals.EvalDef{
					{ID: "e1", Type: "contains", Trigger: evals.TriggerEveryTurn,
						Params: map[string]any{"patterns": []any{"hi"}}},
				},
			}},
			prompt: &pack.Prompt{},
		}
	}

	mw1 := newEvalMiddleware(makeConv())
	mw2 := newEvalMiddleware(makeConv())
	if mw1 == nil || mw2 == nil {
		t.Fatal("middleware should not be nil")
	}

	evalCtx := &evals.EvalContext{CurrentOutput: "hi", SessionID: "s"}
	_ = mw1.runner.RunTurnEvals(context.Background(), mw1.defs, evalCtx)

	if hook.count != 1 {
		t.Errorf("first conversation: expected 1 hook invocation, got %d", hook.count)
	}

	// Running evals through the second conversation should also produce
	// exactly one invocation — not one plus whatever the shared runner
	// accumulated.
	hook.count = 0
	_ = mw2.runner.RunTurnEvals(context.Background(), mw2.defs, evalCtx)
	if hook.count != 1 {
		t.Errorf("second conversation: expected 1 hook invocation, got %d "+
			"(shared runner was mutated across Open() calls)", hook.count)
	}
}

func TestEvalMiddleware_AttachesEvalHooksToRunner(t *testing.T) {
	registry := evals.NewEvalTypeRegistry()
	runner := evals.NewEvalRunner(registry)
	hook := &countingEvalHook{}

	conv := &Conversation{
		config: &config{
			evalRunner: runner,
			evalHooks:  []evals.EvalHook{hook},
		},
		pack: &pack.Pack{Pack: packspec.Pack{
			Evals: []*evals.EvalDef{
				{ID: "e1", Type: "contains", Trigger: evals.TriggerEveryTurn,
					Params: map[string]any{"patterns": []any{"hi"}}},
			},
		}},
		prompt: &pack.Prompt{},
	}

	mw := newEvalMiddleware(conv)
	if mw == nil {
		t.Fatal("expected non-nil middleware")
	}

	// Drive the runner directly with a synthetic context to prove the
	// hook is invoked through the middleware's runner wiring.
	evalCtx := &evals.EvalContext{
		CurrentOutput: "hi there",
		SessionID:     "s1",
	}
	_ = mw.runner.RunTurnEvals(context.Background(), mw.defs, evalCtx)

	if hook.count != 1 {
		t.Errorf("expected hook to observe 1 result, got %d", hook.count)
	}
}

func TestEvalMiddleware_NilMiddlewareSafeNoOp(t *testing.T) {
	// Should not panic
	var mw *evalMiddleware
	mw.dispatchTurnEvals(context.Background())
	mw.dispatchSessionEvals(context.Background())
	mw.wait()
	mw.close()
}

func TestEvalMiddleware_ResolvesPackAndPromptEvals(t *testing.T) {
	conv := &Conversation{
		config: &config{},
		pack: &pack.Pack{Pack: packspec.Pack{
			Evals: []*evals.EvalDef{
				{ID: "a", Type: "contains", Trigger: evals.TriggerEveryTurn},
				{ID: "b", Type: "regex", Trigger: evals.TriggerEveryTurn},
			},
		}},
		prompt: &pack.Prompt{
			Evals: []*evals.EvalDef{
				{ID: "b", Type: "json_valid", Trigger: evals.TriggerEveryTurn}, // Override
				{ID: "c", Type: "contains", Trigger: evals.TriggerOnSessionComplete},
			},
		},
	}

	mw := newEvalMiddleware(conv)
	if mw == nil {
		t.Fatal("expected non-nil middleware")
	}

	// Should be: a (from pack), b_override (from prompt), c (from prompt)
	if len(mw.defs) != 3 {
		t.Fatalf("expected 3 resolved defs, got %d", len(mw.defs))
	}
	if mw.defs[0].ID != "a" {
		t.Errorf("expected first def ID 'a', got %q", mw.defs[0].ID)
	}
	if mw.defs[1].Type != "json_valid" {
		t.Errorf("expected second def type 'json_valid', got %q", mw.defs[1].Type)
	}
	if mw.defs[2].ID != "c" {
		t.Errorf("expected third def ID 'c', got %q", mw.defs[2].ID)
	}
}

func TestEvalMiddleware_EmitterFromEventBus(t *testing.T) {
	bus := events.NewEventBus()

	conv := &Conversation{
		config: &config{eventBus: bus},
		pack: &pack.Pack{Pack: packspec.Pack{
			Evals: []*evals.EvalDef{
				{ID: "e1", Type: "contains", Trigger: evals.TriggerEveryTurn},
			},
		}},
		prompt: &pack.Prompt{},
	}

	mw := newEvalMiddleware(conv)
	if mw == nil {
		t.Fatal("expected non-nil middleware")
	}
	if mw.emitter == nil {
		t.Error("expected non-nil emitter when event bus is configured")
	}
}

func TestEvalMiddleware_NoEventBusNilEmitter(t *testing.T) {
	conv := &Conversation{
		config: &config{},
		pack: &pack.Pack{Pack: packspec.Pack{
			Evals: []*evals.EvalDef{
				{ID: "e1", Type: "contains", Trigger: evals.TriggerEveryTurn},
			},
		}},
		prompt: &pack.Prompt{},
	}

	mw := newEvalMiddleware(conv)
	if mw == nil {
		t.Fatal("expected non-nil middleware")
	}
	if mw.emitter != nil {
		t.Error("expected nil emitter when no event bus")
	}
}

func TestEvalMiddleware_NilConfig(t *testing.T) {
	conv := &Conversation{
		config: nil,
	}

	mw := newEvalMiddleware(conv)
	if mw != nil {
		t.Error("expected nil middleware when config is nil")
	}
}

func TestEvalMiddleware_NilPack(t *testing.T) {
	conv := &Conversation{
		config: &config{},
		pack:   nil,
		prompt: nil,
	}

	mw := newEvalMiddleware(conv)
	if mw != nil {
		t.Error("expected nil middleware when pack and prompt are nil")
	}
}

func TestEvalMiddleware_BuildEvalContext_NoSession(t *testing.T) {
	conv := &Conversation{
		config: &config{},
		pack: &pack.Pack{Pack: packspec.Pack{
			Evals: []*evals.EvalDef{
				{ID: "e1", Type: "contains", Trigger: evals.TriggerEveryTurn},
			},
		}},
		prompt:     &pack.Prompt{},
		promptName: "my-prompt",
	}

	mw := newEvalMiddleware(conv)
	if mw == nil {
		t.Fatal("expected non-nil middleware")
	}

	mw.turnIndex.Store(3)
	ctx := mw.buildEvalContext(context.Background())

	if ctx.TurnIndex != 2 {
		t.Errorf("expected TurnIndex 2 (third dispatch, 0-based), got %d", ctx.TurnIndex)
	}
	if ctx.PromptID != "my-prompt" {
		t.Errorf("expected PromptID 'my-prompt', got %q", ctx.PromptID)
	}
	if ctx.SessionID != "" {
		t.Errorf("expected empty SessionID, got %q", ctx.SessionID)
	}
	if len(ctx.Messages) != 0 {
		t.Errorf("expected no messages, got %d", len(ctx.Messages))
	}
}

func TestEvalMiddleware_DispatchTurnEvalsDoesNotPanic(t *testing.T) {
	conv := &Conversation{
		config: &config{},
		pack: &pack.Pack{Pack: packspec.Pack{
			Evals: []*evals.EvalDef{
				{ID: "e1", Type: "contains", Trigger: evals.TriggerEveryTurn},
			},
		}},
		prompt: &pack.Prompt{},
	}

	mw := newEvalMiddleware(conv)
	if mw == nil {
		t.Fatal("expected non-nil middleware")
	}

	// Should not panic — runs async, handler may not be found but that's ok
	mw.dispatchTurnEvals(context.Background())
	mw.wait() // ensure goroutine completes before test exits
}

func TestEvalMiddleware_DispatchSessionEvalsDoesNotPanic(t *testing.T) {
	conv := &Conversation{
		config: &config{},
		pack: &pack.Pack{Pack: packspec.Pack{
			Evals: []*evals.EvalDef{
				{ID: "e1", Type: "contains", Trigger: evals.TriggerEveryTurn},
			},
		}},
		prompt: &pack.Prompt{},
	}

	mw := newEvalMiddleware(conv)
	if mw == nil {
		t.Fatal("expected non-nil middleware")
	}

	// Should not panic — runs synchronously
	mw.dispatchSessionEvals(context.Background())
}

func TestEvalMiddleware_EmitResults_NilEmitter(t *testing.T) {
	conv := &Conversation{
		config: &config{},
		pack: &pack.Pack{Pack: packspec.Pack{
			Evals: []*evals.EvalDef{
				{ID: "e1", Type: "contains", Trigger: evals.TriggerEveryTurn},
			},
		}},
		prompt: &pack.Prompt{},
	}

	mw := newEvalMiddleware(conv)
	if mw == nil {
		t.Fatal("expected non-nil middleware")
	}

	// Should not panic with nil emitter
	mw.recordMetrics([]evals.EvalResult{{EvalID: "e1"}})
}

func TestEvalMiddleware_WaitBlocksUntilGoroutinesComplete(t *testing.T) {
	registry := evals.NewEmptyEvalTypeRegistry()
	started := make(chan struct{})
	registry.Register(&blockingEvalHandler{
		typeName: "blocking",
		started:  started,
		result:   &evals.EvalResult{},
	})
	runner := evals.NewEvalRunner(registry)

	conv := &Conversation{
		config: &config{evalRunner: runner},
		pack: &pack.Pack{Pack: packspec.Pack{
			Evals: []*evals.EvalDef{
				{ID: "e1", Type: "blocking", Trigger: evals.TriggerEveryTurn},
			},
		}},
		prompt: &pack.Prompt{},
	}

	mw := newEvalMiddleware(conv)
	if mw == nil {
		t.Fatal("expected non-nil middleware")
	}

	mw.dispatchTurnEvals(context.Background())

	// Wait for the goroutine to start
	<-started

	// wait() should block until the goroutine completes
	done := make(chan struct{})
	go func() {
		mw.wait()
		close(done)
	}()

	select {
	case <-done:
		// wait() returned — goroutine completed
	case <-time.After(2 * time.Second):
		t.Fatal("wait() did not return in time")
	}
}

func TestEvalMiddleware_CloseStopsInFlightEvals(t *testing.T) {
	registry := evals.NewEmptyEvalTypeRegistry()
	started := make(chan struct{})
	registry.Register(&cancellableEvalHandler{
		typeName: "cancellable",
		started:  started,
	})
	runner := evals.NewEvalRunner(registry)

	conv := &Conversation{
		config: &config{evalRunner: runner},
		pack: &pack.Pack{Pack: packspec.Pack{
			Evals: []*evals.EvalDef{
				{ID: "e1", Type: "cancellable", Trigger: evals.TriggerEveryTurn},
			},
		}},
		prompt: &pack.Prompt{},
	}

	mw := newEvalMiddleware(conv)
	if mw == nil {
		t.Fatal("expected non-nil middleware")
	}

	mw.dispatchTurnEvals(context.Background())

	// Wait for the goroutine to start
	<-started

	// close() cancels context and waits for goroutines
	done := make(chan struct{})
	go func() {
		mw.close()
		close(done)
	}()

	select {
	case <-done:
		// close() returned — goroutine was cancelled and completed
	case <-time.After(2 * time.Second):
		t.Fatal("close() did not return in time")
	}
}

func TestEvalMiddleware_MultipleDispatchesAllTracked(t *testing.T) {
	registry := evals.NewEmptyEvalTypeRegistry()
	var count int32
	var mu sync.Mutex
	registry.Register(&countingEvalHandler{
		typeName: "counting",
		count:    &count,
		mu:       &mu,
	})
	runner := evals.NewEvalRunner(registry)

	conv := &Conversation{
		config: &config{evalRunner: runner},
		pack: &pack.Pack{Pack: packspec.Pack{
			Evals: []*evals.EvalDef{
				{ID: "e1", Type: "counting", Trigger: evals.TriggerEveryTurn},
			},
		}},
		prompt: &pack.Prompt{},
	}

	mw := newEvalMiddleware(conv)
	if mw == nil {
		t.Fatal("expected non-nil middleware")
	}

	// Dispatch 5 turns
	for range 5 {
		mw.dispatchTurnEvals(context.Background())
	}

	// wait() should ensure all 5 goroutines complete
	mw.wait()

	mu.Lock()
	defer mu.Unlock()
	if count != 5 {
		t.Errorf("expected 5 eval runs, got %d", count)
	}
}

// blockingEvalHandler signals when started and completes quickly.
type blockingEvalHandler struct {
	typeName string
	started  chan struct{}
	result   *evals.EvalResult
}

func (h *blockingEvalHandler) Type() string { return h.typeName }

func (h *blockingEvalHandler) Eval(
	_ context.Context, _ *evals.EvalContext, _ map[string]any,
) (*evals.EvalResult, error) {
	close(h.started)
	return h.result, nil
}

// cancellableEvalHandler blocks until the context is cancelled.
type cancellableEvalHandler struct {
	typeName string
	started  chan struct{}
}

func (h *cancellableEvalHandler) Type() string { return h.typeName }

func (h *cancellableEvalHandler) Eval(
	ctx context.Context, _ *evals.EvalContext, _ map[string]any,
) (*evals.EvalResult, error) {
	close(h.started)
	<-ctx.Done()
	return &evals.EvalResult{Error: "cancelled"}, nil
}

// countingEvalHandler increments a counter on each eval call.
type countingEvalHandler struct {
	typeName string
	count    *int32
	mu       *sync.Mutex
}

func (h *countingEvalHandler) Type() string { return h.typeName }

func (h *countingEvalHandler) Eval(
	_ context.Context, _ *evals.EvalContext, _ map[string]any,
) (*evals.EvalResult, error) {
	h.mu.Lock()
	*h.count++
	h.mu.Unlock()
	return &evals.EvalResult{}, nil
}

func TestEvalMiddleware_SemaphoreSkipsWhenAtCapacity(t *testing.T) {
	registry := evals.NewEmptyEvalTypeRegistry()
	started := make(chan struct{}, 5)
	unblock := make(chan struct{})
	registry.Register(&gatedEvalHandler{
		typeName: "gated",
		started:  started,
		unblock:  unblock,
	})
	runner := evals.NewEvalRunner(registry)

	conv := &Conversation{
		config: &config{
			evalRunner:         runner,
			maxConcurrentEvals: 2, // Only allow 2 concurrent evals
		},
		pack: &pack.Pack{Pack: packspec.Pack{
			Evals: []*evals.EvalDef{
				{ID: "e1", Type: "gated", Trigger: evals.TriggerEveryTurn},
			},
		}},
		prompt: &pack.Prompt{},
	}

	mw := newEvalMiddleware(conv)
	if mw == nil {
		t.Fatal("expected non-nil middleware")
	}
	if cap(mw.sem) != 2 {
		t.Fatalf("expected semaphore capacity 2, got %d", cap(mw.sem))
	}

	// Dispatch 2 evals — both should be accepted (fill the semaphore)
	mw.dispatchTurnEvals(context.Background())
	mw.dispatchTurnEvals(context.Background())

	// Wait for both goroutines to start running
	<-started
	<-started

	// Dispatch a 3rd — should be skipped because semaphore is full
	turnBefore := mw.turnIndex.Load()
	mw.dispatchTurnEvals(context.Background())
	// turnIndex still increments, but no goroutine was launched
	if mw.turnIndex.Load() != turnBefore+1 {
		t.Errorf("expected turnIndex to increment, got %d", mw.turnIndex.Load())
	}

	// Unblock all goroutines and wait
	close(unblock)
	mw.wait()

	// Verify only 2 evals actually ran (the 3rd was skipped)
	if len(started) != 0 {
		t.Errorf("expected started channel to be drained, got %d remaining", len(started))
	}
}

func TestEvalMiddleware_SemaphoreDefaultCapacity(t *testing.T) {
	conv := &Conversation{
		config: &config{},
		pack: &pack.Pack{Pack: packspec.Pack{
			Evals: []*evals.EvalDef{
				{ID: "e1", Type: "contains", Trigger: evals.TriggerEveryTurn},
			},
		}},
		prompt: &pack.Prompt{},
	}

	mw := newEvalMiddleware(conv)
	if mw == nil {
		t.Fatal("expected non-nil middleware")
	}
	if cap(mw.sem) != DefaultMaxConcurrentEvals {
		t.Errorf("expected default semaphore capacity %d, got %d",
			DefaultMaxConcurrentEvals, cap(mw.sem))
	}
}

func TestEvalMiddleware_SemaphoreReleasedAfterCompletion(t *testing.T) {
	registry := evals.NewEmptyEvalTypeRegistry()
	var count int32
	var mu sync.Mutex
	registry.Register(&countingEvalHandler{
		typeName: "counting",
		count:    &count,
		mu:       &mu,
	})
	runner := evals.NewEvalRunner(registry)

	conv := &Conversation{
		config: &config{
			evalRunner:         runner,
			maxConcurrentEvals: 1, // Only 1 at a time
		},
		pack: &pack.Pack{Pack: packspec.Pack{
			Evals: []*evals.EvalDef{
				{ID: "e1", Type: "counting", Trigger: evals.TriggerEveryTurn},
			},
		}},
		prompt: &pack.Prompt{},
	}

	mw := newEvalMiddleware(conv)
	if mw == nil {
		t.Fatal("expected non-nil middleware")
	}

	// Dispatch 3 evals sequentially, waiting between each so the semaphore is released
	for range 3 {
		mw.dispatchTurnEvals(context.Background())
		mw.wait()
	}

	mu.Lock()
	defer mu.Unlock()
	if count != 3 {
		t.Errorf("expected 3 eval runs (semaphore released after each), got %d", count)
	}
}

func TestEvalMiddleware_CustomMaxConcurrentEvals(t *testing.T) {
	conv := &Conversation{
		config: &config{maxConcurrentEvals: 5},
		pack: &pack.Pack{Pack: packspec.Pack{
			Evals: []*evals.EvalDef{
				{ID: "e1", Type: "contains", Trigger: evals.TriggerEveryTurn},
			},
		}},
		prompt: &pack.Prompt{},
	}

	mw := newEvalMiddleware(conv)
	if mw == nil {
		t.Fatal("expected non-nil middleware")
	}
	if cap(mw.sem) != 5 {
		t.Errorf("expected semaphore capacity 5, got %d", cap(mw.sem))
	}
}

func TestEvalMiddleware_BuildEvalContext_CachesMessages(t *testing.T) {
	conv := &Conversation{
		config: &config{},
		pack: &pack.Pack{Pack: packspec.Pack{
			Evals: []*evals.EvalDef{
				{ID: "e1", Type: "contains", Trigger: evals.TriggerEveryTurn},
			},
		}},
		prompt:     &pack.Prompt{},
		promptName: "test-prompt",
	}

	mw := newEvalMiddleware(conv)
	if mw == nil {
		t.Fatal("expected non-nil middleware")
	}

	// First call at turn 0 — cache should be populated (no session so messages are nil)
	ctx1 := mw.buildEvalContext(context.Background())
	if ctx1.TurnIndex != 0 {
		t.Errorf("expected TurnIndex 0, got %d", ctx1.TurnIndex)
	}

	// Same turn index — should return cached result
	ctx2 := mw.buildEvalContext(context.Background())
	if ctx2.TurnIndex != 0 {
		t.Errorf("expected cached TurnIndex 0, got %d", ctx2.TurnIndex)
	}

	// Increment turn — cache should be invalidated
	mw.turnIndex.Store(1)
	ctx3 := mw.buildEvalContext(context.Background())
	if ctx3.TurnIndex != 0 {
		t.Errorf("expected TurnIndex 0 (first dispatch), got %d", ctx3.TurnIndex)
	}
}

func TestEvalMiddleware_TurnIndexAtomic(t *testing.T) {
	conv := &Conversation{
		config: &config{},
		pack: &pack.Pack{Pack: packspec.Pack{
			Evals: []*evals.EvalDef{
				{ID: "e1", Type: "contains", Trigger: evals.TriggerEveryTurn},
			},
		}},
		prompt: &pack.Prompt{},
	}

	mw := newEvalMiddleware(conv)
	if mw == nil {
		t.Fatal("expected non-nil middleware")
	}

	// Verify atomic operations on turnIndex
	if mw.turnIndex.Load() != 0 {
		t.Errorf("expected initial turnIndex 0, got %d", mw.turnIndex.Load())
	}

	mw.turnIndex.Add(1)
	if mw.turnIndex.Load() != 1 {
		t.Errorf("expected turnIndex 1 after Add, got %d", mw.turnIndex.Load())
	}

	mw.turnIndex.Store(5)
	if mw.turnIndex.Load() != 5 {
		t.Errorf("expected turnIndex 5 after Store, got %d", mw.turnIndex.Load())
	}
}

// gatedEvalHandler signals when started and blocks until unblock is closed.
type gatedEvalHandler struct {
	typeName string
	started  chan struct{}
	unblock  chan struct{}
}

func (h *gatedEvalHandler) Type() string { return h.typeName }

func (h *gatedEvalHandler) Eval(
	_ context.Context, _ *evals.EvalContext, _ map[string]any,
) (*evals.EvalResult, error) {
	h.started <- struct{}{}
	<-h.unblock
	return &evals.EvalResult{}, nil
}

func TestEvalMiddleware_EmitResults_WithBus(t *testing.T) {
	// Eval events are now emitted by the EvalRunner (not the middleware).
	// This test verifies that the runner's emitter is wired to the event bus
	// when the middleware is created with an event bus.
	bus := events.NewEventBus(events.WithWorkerPoolSize(1))
	defer bus.Close()

	received := make(chan *events.Event, 10)
	bus.Subscribe(events.EventEvalCompleted, func(e *events.Event) {
		received <- e
	})

	conv := &Conversation{
		config: &config{eventBus: bus},
		pack: &pack.Pack{Pack: packspec.Pack{
			Evals: []*evals.EvalDef{
				{ID: "e1", Type: "contains", Trigger: evals.TriggerEveryTurn,
					Params: map[string]any{"patterns": []any{"hello"}}},
			},
		}},
		prompt: &pack.Prompt{},
	}

	mw := newEvalMiddleware(conv)
	if mw == nil {
		t.Fatal("expected non-nil middleware")
	}

	// Run evals through the runner (which emits events)
	evalCtx := &evals.EvalContext{
		CurrentOutput: "hello world",
		SessionID:     "test-session",
	}
	results := mw.runner.RunTurnEvals(context.Background(), mw.defs, evalCtx)
	if len(results) == 0 {
		t.Fatal("expected eval results")
	}

	select {
	case e := <-received:
		if e.Type != events.EventEvalCompleted {
			t.Errorf("expected eval.completed, got %s", e.Type)
		}
		data, ok := e.Data.(*events.EvalCompletedData)
		if !ok {
			t.Fatal("expected *EvalCompletedData")
		}
		if data.EvalID != "e1" {
			t.Errorf("expected eval ID e1, got %q", data.EvalID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for eval event")
	}
}

func TestNewEvalMiddleware_WithEvalGroups(t *testing.T) {
	conv := &Conversation{
		config: &config{evalGroups: []string{"safety"}},
		pack: &pack.Pack{Pack: packspec.Pack{
			Evals: []*evals.EvalDef{
				{ID: "a", Type: "contains", Trigger: evals.TriggerEveryTurn, Groups: []string{"safety"}},
				{ID: "b", Type: "contains", Trigger: evals.TriggerEveryTurn, Groups: []string{"quality"}},
				{ID: "c", Type: "contains", Trigger: evals.TriggerEveryTurn, Groups: []string{"safety", "quality"}},
			},
		}},
		prompt: &pack.Prompt{},
	}

	mw := newEvalMiddleware(conv)
	if mw == nil {
		t.Fatal("expected non-nil middleware")
	}
	if len(mw.defs) != 2 {
		t.Fatalf("expected 2 defs (a,c), got %d", len(mw.defs))
	}
	if mw.defs[0].ID != "a" || mw.defs[1].ID != "c" {
		t.Errorf("expected defs [a,c], got [%s,%s]", mw.defs[0].ID, mw.defs[1].ID)
	}
}

func TestNewEvalMiddleware_WithEvalGroupsNoMatch(t *testing.T) {
	conv := &Conversation{
		config: &config{evalGroups: []string{"latency"}},
		pack: &pack.Pack{Pack: packspec.Pack{
			Evals: []*evals.EvalDef{
				{ID: "a", Type: "contains", Trigger: evals.TriggerEveryTurn, Groups: []string{"safety"}},
			},
		}},
		prompt: &pack.Prompt{},
	}

	mw := newEvalMiddleware(conv)
	if mw != nil {
		t.Error("expected nil middleware when no defs match group filter")
	}
}

func TestNewEvalMiddleware_WithEvalGroupsDefaultGroup(t *testing.T) {
	conv := &Conversation{
		config: &config{evalGroups: []string{evals.DefaultEvalGroup}},
		pack: &pack.Pack{Pack: packspec.Pack{
			Evals: []*evals.EvalDef{
				{ID: "a", Type: "contains", Trigger: evals.TriggerEveryTurn},                             // no groups → default
				{ID: "b", Type: "contains", Trigger: evals.TriggerEveryTurn, Groups: []string{"safety"}}, // explicit
			},
		}},
		prompt: &pack.Prompt{},
	}

	mw := newEvalMiddleware(conv)
	if mw == nil {
		t.Fatal("expected non-nil middleware")
	}
	if len(mw.defs) != 1 || mw.defs[0].ID != "a" {
		t.Errorf("expected only def 'a' (default group), got %v", mw.defs)
	}
}

func TestNewEvalMiddleware_NilEvalGroupsRunsAll(t *testing.T) {
	conv := &Conversation{
		config: &config{},
		pack: &pack.Pack{Pack: packspec.Pack{
			Evals: []*evals.EvalDef{
				{ID: "a", Type: "contains", Trigger: evals.TriggerEveryTurn},
				{ID: "b", Type: "contains", Trigger: evals.TriggerEveryTurn, Groups: []string{"safety"}},
			},
		}},
		prompt: &pack.Prompt{},
	}

	mw := newEvalMiddleware(conv)
	if mw == nil {
		t.Fatal("expected non-nil middleware")
	}
	if len(mw.defs) != 2 {
		t.Errorf("expected all 2 defs when evalGroups is nil, got %d", len(mw.defs))
	}
}

func TestEvalMiddleware_WithMetricRecorder(t *testing.T) {
	reg := prometheus.NewRegistry()
	collector := metrics.NewCollector(metrics.CollectorOpts{
		Registerer:             reg,
		Namespace:              "test",
		DisablePipelineMetrics: true,
	})
	metricCtx := collector.Bind(nil)

	conv := &Conversation{
		config: &config{metricContext: metricCtx},
		pack: &pack.Pack{Pack: packspec.Pack{
			Evals: []*evals.EvalDef{
				{
					ID:      "e1",
					Type:    "contains",
					Trigger: evals.TriggerEveryTurn,
					Metric: &evals.MetricDef{
						Name: "greeting",
						Type: evals.MetricBoolean,
					},
				},
			},
		}},
		prompt: &pack.Prompt{},
	}

	mw := newEvalMiddleware(conv)
	if mw == nil {
		t.Fatal("expected non-nil middleware")
	}
	if mw.metricWriter == nil {
		t.Fatal("expected non-nil metricWriter when MetricContext is configured")
	}

	// A real contains eval always sets Score — an empty EvalResult is not a
	// shape the system produces, and since ExtractValue began reporting absence
	// instead of substituting 0, an empty one correctly records nothing.
	score := 1.0
	mw.recordMetrics([]evals.EvalResult{
		{EvalID: "e1", Type: "contains", Score: &score},
	})

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather failed: %v", err)
	}
	var found bool
	for _, fam := range families {
		if fam.GetName() == "test_eval_greeting" {
			found = true
			break
		}
	}
	if !found {
		t.Error("expected metric 'test_eval_greeting' in registry")
	}
}

// TestEvalMiddleware_NoMetricForResultWithoutValue is the complement: an eval
// that produced no scalar writes no series at all, rather than a zero that
// looks like a measurement.
func TestEvalMiddleware_NoMetricForResultWithoutValue(t *testing.T) {
	reg := prometheus.NewRegistry()
	collector := metrics.NewCollector(metrics.CollectorOpts{
		Registerer:             reg,
		Namespace:              "test",
		DisablePipelineMetrics: true,
	})

	conv := &Conversation{
		config: &config{metricContext: collector.Bind(nil)},
		pack: &pack.Pack{Pack: packspec.Pack{
			Evals: []*evals.EvalDef{{
				ID:      "e2",
				Type:    "llm_judge",
				Trigger: evals.TriggerEveryTurn,
				Metric:  &evals.MetricDef{Name: "payload", Type: evals.MetricGauge},
			}},
		}},
		prompt: &pack.Prompt{},
	}

	mw := newEvalMiddleware(conv)
	if mw == nil || mw.metricWriter == nil {
		t.Fatal("test premise: middleware and metric writer must be wired")
	}
	mw.recordMetrics([]evals.EvalResult{{
		EvalID: "e2",
		Type:   "llm_judge",
		Value:  map[string]any{"findings": []any{"a"}},
	}})

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather failed: %v", err)
	}
	for _, fam := range families {
		if fam.GetName() == "test_eval_payload" {
			t.Error("an eval with no scalar must produce no series")
		}
	}
}

func TestEvalMiddleware_WithoutMetricRecorder(t *testing.T) {
	conv := &Conversation{
		config: &config{},
		pack: &pack.Pack{Pack: packspec.Pack{
			Evals: []*evals.EvalDef{
				{
					ID:      "e1",
					Type:    "contains",
					Trigger: evals.TriggerEveryTurn,
					Metric: &evals.MetricDef{
						Name: "greeting",
						Type: evals.MetricBoolean,
					},
				},
			},
		}},
		prompt: &pack.Prompt{},
	}

	mw := newEvalMiddleware(conv)
	if mw == nil {
		t.Fatal("expected non-nil middleware")
	}
	if mw.metricWriter != nil {
		t.Error("expected nil metricWriter when no MetricRecorder configured")
	}

	// Should not panic with nil metricWriter
	mw.recordMetrics([]evals.EvalResult{
		{EvalID: "e1", Type: "contains"},
	})
}

func TestEvalMiddleware_EmitResults_IncludesSessionID(t *testing.T) {
	// Eval events are now emitted by the EvalRunner. This test verifies
	// that the emitter's SessionID is set correctly via the middleware.
	bus := events.NewEventBus(events.WithWorkerPoolSize(1))
	defer bus.Close()

	received := make(chan *events.Event, 10)
	bus.Subscribe(events.EventEvalCompleted, func(e *events.Event) {
		received <- e
	})

	conv := newTestConversation()
	conv.config.eventBus = bus
	conv.pack.Evals = []*evals.EvalDef{
		{ID: "e1", Type: "contains", Trigger: evals.TriggerEveryTurn,
			Params: map[string]any{"patterns": []any{"hello"}}},
	}

	mw := newEvalMiddleware(conv)
	if mw == nil {
		t.Fatal("expected non-nil middleware")
	}

	// Run evals through the runner
	evalCtx := &evals.EvalContext{
		CurrentOutput: "hello world",
		SessionID:     conv.ID(),
	}
	mw.runner.RunTurnEvals(context.Background(), mw.defs, evalCtx)

	select {
	case e := <-received:
		expectedID := conv.ID()
		if e.SessionID != expectedID {
			t.Errorf("expected SessionID %q on eval event, got %q", expectedID, e.SessionID)
		}
		if e.SessionID == "" {
			t.Error("eval event SessionID must not be empty when session is available")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for eval event")
	}
}

// classifyProbeEval is a custom eval handler that records the classify
// registry visible in its Eval context. It lets a test assert that
// inference-backed evals can resolve their provider via inference.FromContext
// when run through the eval middleware.
type classifyProbeEval struct {
	mu   sync.Mutex
	ran  bool
	seen *inference.Registry
}

func (*classifyProbeEval) Type() string { return "classify_probe" }

func (e *classifyProbeEval) Eval(
	ctx context.Context, _ *evals.EvalContext, _ map[string]any,
) (*evals.EvalResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ran = true
	e.seen = inference.FromContext(ctx)
	return &evals.EvalResult{Type: "classify_probe"}, nil
}

// TestEvalMiddleware_AttachesInferenceRegistry is the regression test for the
// SDK wiring gap the ONNX example surfaced: the eval middleware runs turn
// evals on a background-derived context that never passed through the
// pipeline's inference.WithRegistry attach, so classify-backed evals
// (audio_emotion, text_toxicity, …) skipped with "no classify registry
// configured". The middleware must attach conv.config.inferenceRegistry itself.
func TestEvalMiddleware_AttachesInferenceRegistry(t *testing.T) {
	probe := &classifyProbeEval{}
	registry := evals.NewEmptyEvalTypeRegistry()
	registry.Register(probe)
	runner := evals.NewEvalRunner(registry)

	cfg := &config{evalRunner: runner}
	require.NoError(t, WithClassifier("stub", stubText{})(cfg))

	conv := &Conversation{
		config: cfg,
		pack: &pack.Pack{Pack: packspec.Pack{
			Evals: []*evals.EvalDef{
				{ID: "probe", Type: "classify_probe", Trigger: evals.TriggerEveryTurn},
			},
		}},
		prompt: &pack.Prompt{},
	}

	mw := newEvalMiddleware(conv)
	require.NotNil(t, mw, "middleware should be created when a valid eval def exists")

	mw.dispatchTurnEvals(context.Background())
	mw.wait()

	probe.mu.Lock()
	defer probe.mu.Unlock()
	require.True(t, probe.ran, "eval handler should have run")
	require.NotNil(t, probe.seen, "the inference registry must be visible via inference.FromContext in the eval context")
	_, err := probe.seen.Get("stub")
	require.NoError(t, err, "the backend registered via WithClassifier should resolve")
}

// TestEvalMiddleware_NoRegistryLeavesContextClean asserts the attach is a
// no-op when no inference provider was configured — evals still run, and
// FromContext stays nil rather than panicking or attaching a zero registry.
func TestEvalMiddleware_NoRegistryLeavesContextClean(t *testing.T) {
	probe := &classifyProbeEval{}
	registry := evals.NewEmptyEvalTypeRegistry()
	registry.Register(probe)
	runner := evals.NewEvalRunner(registry)

	conv := &Conversation{
		config: &config{evalRunner: runner},
		pack: &pack.Pack{Pack: packspec.Pack{
			Evals: []*evals.EvalDef{
				{ID: "probe", Type: "classify_probe", Trigger: evals.TriggerEveryTurn},
			},
		}},
		prompt: &pack.Prompt{},
	}

	mw := newEvalMiddleware(conv)
	require.NotNil(t, mw)

	mw.dispatchTurnEvals(context.Background())
	mw.wait()

	probe.mu.Lock()
	defer probe.mu.Unlock()
	require.True(t, probe.ran)
	require.Nil(t, probe.seen, "no registry configured → FromContext should stay nil")
}

// A default eval sample rate outside 0–100 fails Open.
func TestWithDefaultEvalSamplePercentage_OutOfRangeFailsOpen(t *testing.T) {
	for _, pct := range []float64{-1, 100.5, math.NaN()} {
		_, err := Open(writeWorkflowTestPack(t, noWorkflowPackJSON), "chat",
			WithProvider(mock.NewProvider("m", "m", false)), WithSkipSchemaValidation(),
			WithDefaultEvalSamplePercentage(pct))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "WithDefaultEvalSamplePercentage: "+fmt.Sprint(pct)+" is outside 0–100")
	}
}
