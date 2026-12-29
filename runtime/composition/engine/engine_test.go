package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
)

// errInjected is the canned failure fakeExec returns for simulated step errors.
var errInjected = errors.New("injected step failure")

// fakeExec returns canned output per step id and records the resolved input it saw.
// mu guards calls, seen, and attempt so fakeExec is safe to use from concurrent goroutines
// (e.g. parallel branch execution in TestExecute_ParallelBarrier).
type fakeExec struct {
	mu      sync.Mutex
	outputs map[string]any
	seen    map[string]json.RawMessage
	calls   []string
	errOn   map[string]int
	attempt map[string]int
}

func newFakeExec(outputs map[string]any) *fakeExec {
	return &fakeExec{
		outputs: outputs,
		seen:    map[string]json.RawMessage{},
		errOn:   map[string]int{},
		attempt: map[string]int{},
	}
}

func (f *fakeExec) exec(_ context.Context, step *composition.Step, input json.RawMessage) (json.RawMessage, error) {
	f.mu.Lock()
	f.calls = append(f.calls, step.ID)
	f.seen[step.ID] = input
	f.attempt[step.ID]++
	fails := f.errOn[step.ID]
	attempt := f.attempt[step.ID]
	out := f.outputs[step.ID]
	f.mu.Unlock()
	if attempt <= fails {
		return nil, errInjected
	}
	raw, _ := json.Marshal(out)
	return raw, nil
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestExecute_Sequential(t *testing.T) {
	comp := &composition.Composition{
		Version: 1,
		Output:  "second",
		Steps: []*composition.Step{
			{ID: "first", Kind: composition.KindPrompt, PromptTask: "p1", Input: &packspec.StepInput{String: "${input.text}"}},
			{ID: "second", Kind: composition.KindPrompt, PromptTask: "p2", Input: &packspec.StepInput{String: "${first.output.label}"}},
		},
	}
	fe := newFakeExec(map[string]any{
		"first":  map[string]any{"label": "greeting"},
		"second": map[string]any{"reply": "hi"},
	})
	eng := New(fe.exec)

	out, err := eng.Execute(context.Background(), comp, mustJSON(t, map[string]any{"text": "hello"}))
	if err != nil {
		t.Fatal(err)
	}

	if !reflectDeepEqual(fe.calls, []string{"first", "second"}) {
		t.Errorf("calls = %v", fe.calls)
	}
	if string(fe.seen["second"]) != `"greeting"` {
		t.Errorf("second input = %s", fe.seen["second"])
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if !reflectDeepEqual(got, map[string]any{"reply": "hi"}) {
		t.Errorf("output = %#v", got)
	}
}

func TestExecute_DefaultOutputIsLastStep(t *testing.T) {
	comp := &composition.Composition{
		Version: 1,
		Steps: []*composition.Step{
			{ID: "a", Kind: composition.KindTool, Tool: "t.a", Args: map[string]any{"x": "${input.v}"}},
			{ID: "b", Kind: composition.KindTool, Tool: "t.b"},
		},
	}
	fe := newFakeExec(map[string]any{"a": "ra", "b": "rb"})
	out, err := New(fe.exec).Execute(context.Background(), comp, mustJSON(t, map[string]any{"v": 1}))
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != `"rb"` {
		t.Errorf("default output = %s, want \"rb\"", out)
	}
	if string(fe.seen["a"]) != `{"x":1}` {
		t.Errorf("tool a args = %s", fe.seen["a"])
	}
}

func TestExecute_NilComposition(t *testing.T) {
	fe := newFakeExec(nil)
	_, err := New(fe.exec).Execute(context.Background(), nil, nil)
	if err == nil {
		t.Fatal("expected error for nil composition")
	}
}

func TestExecute_NilInput(t *testing.T) {
	comp := &composition.Composition{
		Version: 1,
		Steps:   []*composition.Step{{ID: "x", Kind: composition.KindTool, Tool: "t"}},
	}
	fe := newFakeExec(map[string]any{"x": "ok"})
	out, err := New(fe.exec).Execute(context.Background(), comp, nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != `"ok"` {
		t.Errorf("nil-input output = %s", out)
	}
}

func TestExecute_AgentKind(t *testing.T) {
	comp := &composition.Composition{
		Version: 1,
		Steps:   []*composition.Step{{ID: "ag", Kind: composition.KindAgent, Input: &packspec.StepInput{String: "${input.q}"}}},
	}
	fe := newFakeExec(map[string]any{"ag": "answer"})
	out, err := New(fe.exec).Execute(context.Background(), comp, mustJSON(t, map[string]any{"q": "hi"}))
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != `"answer"` {
		t.Errorf("agent output = %s", out)
	}
	if string(fe.seen["ag"]) != `"hi"` {
		t.Errorf("agent resolved input = %s", fe.seen["ag"])
	}
}

func TestExecute_BranchKind_NoOutput(t *testing.T) {
	// A branch step produces no scope output; Output must be set explicitly.
	comp := &composition.Composition{
		Version: 1,
		Output:  "before",
		Steps: []*composition.Step{
			{ID: "before", Kind: composition.KindPrompt, Input: &packspec.StepInput{String: "x"}},
			{ID: "br", Kind: composition.KindBranch,
				Predicate: &composition.Predicate{Path: "${input.v}", Op: "equals", Value: true}},
		},
	}
	fe := newFakeExec(map[string]any{"before": "done"})
	out, err := New(fe.exec).Execute(context.Background(), comp, mustJSON(t, map[string]any{"v": false}))
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != `"done"` {
		t.Errorf("branch no-output = %s", out)
	}
}

func TestExecute_ParallelMissingReducer(t *testing.T) {
	// A parallel step with no reducer (Reduce: nil) must return an error immediately.
	comp := &composition.Composition{
		Version: 1,
		Steps:   []*composition.Step{{ID: "p", Kind: composition.KindParallel, Reduce: nil}},
	}
	fe := newFakeExec(nil)
	_, err := New(fe.exec).Execute(context.Background(), comp, nil)
	if err == nil || err.Error() != `step "p": missing reducer` {
		t.Fatalf("err = %v, want %q", err, `step "p": missing reducer`)
	}
}

func TestExecute_UnknownKind(t *testing.T) {
	comp := &composition.Composition{
		Version: 1,
		Steps:   []*composition.Step{{ID: "x", Kind: "unknown"}},
	}
	fe := newFakeExec(nil)
	_, err := New(fe.exec).Execute(context.Background(), comp, nil)
	if err == nil {
		t.Fatal("expected error for unknown kind")
	}
}

func TestExecute_StepError(t *testing.T) {
	comp := &composition.Composition{
		Version: 1,
		Steps:   []*composition.Step{{ID: "fail", Kind: composition.KindTool, Tool: "t"}},
	}
	fe := newFakeExec(nil)
	fe.errOn["fail"] = 1 // fail on first attempt
	_, err := New(fe.exec).Execute(context.Background(), comp, nil)
	if err == nil {
		t.Fatal("expected error from failing step")
	}
}

func TestExecute_OutputStepNotCompleted(t *testing.T) {
	// Output points to a non-existent step id.
	comp := &composition.Composition{
		Version: 1,
		Output:  "missing",
		Steps:   []*composition.Step{{ID: "x", Kind: composition.KindTool, Tool: "t"}},
	}
	fe := newFakeExec(map[string]any{"x": "v"})
	_, err := New(fe.exec).Execute(context.Background(), comp, nil)
	if err == nil {
		t.Fatal("expected error when output step did not complete")
	}
}

func TestExecute_EmptySteps(t *testing.T) {
	comp := &composition.Composition{Version: 1}
	fe := newFakeExec(nil)
	_, err := New(fe.exec).Execute(context.Background(), comp, nil)
	if err == nil {
		t.Fatal("expected error — no steps means no output")
	}
}

func TestShouldSkip_AllDepsSkipped(t *testing.T) {
	status := map[string]stepStatus{
		"a": statusSkipped,
		"b": statusSkipped,
	}
	step := &composition.Step{ID: "c", DependsOn: []string{"a", "b"}}
	if !(&schedule{status: status}).passedOver(step) {
		t.Error("expected passedOver=true when all deps are skipped")
	}
}

func TestShouldSkip_OneDep_Completed(t *testing.T) {
	status := map[string]stepStatus{
		"a": statusSkipped,
		"b": statusCompleted,
	}
	step := &composition.Step{ID: "c", DependsOn: []string{"a", "b"}}
	if (&schedule{status: status}).passedOver(step) {
		t.Error("expected passedOver=false when one dep completed")
	}
}

func TestShouldSkip_NoDeps(t *testing.T) {
	step := &composition.Step{ID: "c"}
	if (&schedule{status: nil}).passedOver(step) {
		t.Error("expected passedOver=false for step with no deps")
	}
}

func TestExecute_BranchPredicateError(t *testing.T) {
	// An ordered comparison against a non-numeric value errors; runBranch must
	// wrap it with the branch step id and propagate it out of Execute.
	comp := &composition.Composition{
		Version: 1, Output: "after",
		Steps: []*composition.Step{
			{ID: "route", Kind: composition.KindBranch,
				Predicate: &composition.Predicate{Path: "${input.name}", Op: "less_than", Value: float64(3)},
				Then:      "after"},
			{ID: "after", Kind: composition.KindPrompt, PromptTask: "a", Input: &packspec.StepInput{String: "${input.name}"}},
		},
	}
	fe := newFakeExec(map[string]any{"after": "A"})
	_, err := New(fe.exec).Execute(context.Background(), comp, mustJSON(t, map[string]any{"name": "bob"}))
	if err == nil {
		t.Fatal("expected predicate error to propagate")
	}
	if !strings.Contains(err.Error(), "route") {
		t.Errorf("error should name the branch step, got %v", err)
	}
}

func TestExecute_BranchTakenOutputConsumedDownstream(t *testing.T) {
	// Proves the taken branch's output is available in scope for a downstream step.
	comp := &composition.Composition{
		Version: 1, Output: "join",
		Steps: []*composition.Step{
			{ID: "route", Kind: composition.KindBranch,
				Predicate: &composition.Predicate{Path: "${input.go}", Op: "equals", Value: true},
				Then:      "paper", Else: "general"},
			{ID: "paper", Kind: composition.KindPrompt, PromptTask: "pp", Input: &packspec.StepInput{String: "${input.x}"}},
			{ID: "general", Kind: composition.KindPrompt, PromptTask: "gg", Input: &packspec.StepInput{String: "${input.x}"}},
			{ID: "join", Kind: composition.KindPrompt, PromptTask: "j",
				DependsOn: []string{"paper", "general"}, Input: &packspec.StepInput{String: "${paper.output.label}"}},
		},
	}
	fe := newFakeExec(map[string]any{
		"paper":   map[string]any{"label": "PAPER"},
		"general": map[string]any{"label": "GENERAL"},
		"join":    "J",
	})
	if _, err := New(fe.exec).Execute(context.Background(), comp, mustJSON(t, map[string]any{"go": true, "x": 1})); err != nil {
		t.Fatal(err)
	}
	if string(fe.seen["join"]) != `"PAPER"` {
		t.Errorf("join should consume taken branch output, got %s", fe.seen["join"])
	}
}

func TestExecute_BranchThenEqualsElse(t *testing.T) {
	// Then and Else name the same step -> it must run regardless of predicate value.
	comp := &composition.Composition{
		Version: 1, Output: "merge",
		Steps: []*composition.Step{
			{ID: "route", Kind: composition.KindBranch,
				Predicate: &composition.Predicate{Path: "${input.go}", Op: "equals", Value: true},
				Then:      "merge", Else: "merge"},
			{ID: "merge", Kind: composition.KindPrompt, PromptTask: "m", Input: &packspec.StepInput{String: "${input.x}"}},
		},
	}
	fe := newFakeExec(map[string]any{"merge": "M"})
	out, err := New(fe.exec).Execute(context.Background(), comp, mustJSON(t, map[string]any{"go": false, "x": 1}))
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != `"M"` {
		t.Errorf("Then==Else target must run; calls=%v out=%s", fe.calls, out)
	}
}

func TestDecodeOutput_Empty(t *testing.T) {
	v, err := decodeOutput(nil)
	if err != nil || v != nil {
		t.Errorf("empty decodeOutput = (%v, %v), want (nil, nil)", v, err)
	}
}

// branchComp builds: classify -> route(branch) -> paper|general -> join(depends_on both).
func branchComp(predValue string) *composition.Composition {
	return &composition.Composition{
		Version: 1,
		Output:  "join",
		Steps: []*composition.Step{
			{ID: "classify", Kind: composition.KindPrompt, PromptTask: "c", Input: &packspec.StepInput{String: "${input.text}"}},
			{ID: "route", Kind: composition.KindBranch,
				Predicate: &composition.Predicate{Path: "${classify.output.type}", Op: "equals", Value: predValue},
				Then:      "paper", Else: "general"},
			{ID: "paper", Kind: composition.KindPrompt, PromptTask: "pp", Input: &packspec.StepInput{String: "${input.text}"}},
			{ID: "general", Kind: composition.KindPrompt, PromptTask: "gg", Input: &packspec.StepInput{String: "${input.text}"}},
			{ID: "join", Kind: composition.KindPrompt, PromptTask: "j",
				DependsOn: []string{"paper", "general"}, Input: &packspec.StepInput{String: "${input.text}"}},
		},
	}
}

func TestExecute_BranchThen(t *testing.T) {
	comp := branchComp("paper") // predicate true -> take 'then' (paper), skip 'general'
	fe := newFakeExec(map[string]any{
		"classify": map[string]any{"type": "paper"},
		"paper":    "P", "general": "G", "join": "J",
	})
	if _, err := New(fe.exec).Execute(context.Background(), comp, mustJSON(t, map[string]any{"text": "x"})); err != nil {
		t.Fatal(err)
	}
	if !reflectDeepEqual(fe.calls, []string{"classify", "paper", "join"}) {
		t.Errorf("calls = %v, want classify,paper,join", fe.calls)
	}
}

func TestExecute_BranchElse(t *testing.T) {
	comp := branchComp("memo") // predicate false -> take 'else' (general), skip 'paper'
	fe := newFakeExec(map[string]any{
		"classify": map[string]any{"type": "paper"},
		"paper":    "P", "general": "G", "join": "J",
	})
	if _, err := New(fe.exec).Execute(context.Background(), comp, mustJSON(t, map[string]any{"text": "x"})); err != nil {
		t.Fatal(err)
	}
	if !reflectDeepEqual(fe.calls, []string{"classify", "general", "join"}) {
		t.Errorf("calls = %v, want classify,general,join", fe.calls)
	}
}

func TestExecute_EmptyElseFallThrough(t *testing.T) {
	// predicate false, empty else -> skip 'then' target, fall through to next step.
	comp := &composition.Composition{
		Version: 1, Output: "after",
		Steps: []*composition.Step{
			{ID: "route", Kind: composition.KindBranch,
				Predicate: &composition.Predicate{Path: "${input.go}", Op: "equals", Value: true},
				Then:      "optional"},
			{ID: "optional", Kind: composition.KindPrompt, PromptTask: "o", Input: &packspec.StepInput{String: "${input.x}"}},
			{ID: "after", Kind: composition.KindPrompt, PromptTask: "a", Input: &packspec.StepInput{String: "${input.x}"}},
		},
	}
	fe := newFakeExec(map[string]any{"optional": "O", "after": "A"})
	if _, err := New(fe.exec).Execute(context.Background(), comp, mustJSON(t, map[string]any{"go": false, "x": 1})); err != nil {
		t.Fatal(err)
	}
	if !reflectDeepEqual(fe.calls, []string{"after"}) {
		t.Errorf("calls = %v, want after only (optional skipped)", fe.calls)
	}
}

func TestExecute_JoinSkippedWhenAllDepsSkipped(t *testing.T) {
	// A step depending only on a skipped target is itself skipped.
	comp := &composition.Composition{
		Version: 1, Output: "tail",
		Steps: []*composition.Step{
			{ID: "route", Kind: composition.KindBranch,
				Predicate: &composition.Predicate{Path: "${input.go}", Op: "equals", Value: true},
				Then:      "only"},
			{ID: "only", Kind: composition.KindPrompt, PromptTask: "o", Input: &packspec.StepInput{String: "${input.x}"}},
			{ID: "dependent", Kind: composition.KindPrompt, PromptTask: "d",
				DependsOn: []string{"only"}, Input: &packspec.StepInput{String: "${input.x}"}},
			{ID: "tail", Kind: composition.KindPrompt, PromptTask: "t", Input: &packspec.StepInput{String: "${input.x}"}},
		},
	}
	fe := newFakeExec(map[string]any{"only": "O", "dependent": "D", "tail": "T"})
	if _, err := New(fe.exec).Execute(context.Background(), comp, mustJSON(t, map[string]any{"go": false, "x": 1})); err != nil {
		t.Fatal(err)
	}
	if !reflectDeepEqual(fe.calls, []string{"tail"}) {
		t.Errorf("calls = %v, want tail only (only+dependent skipped)", fe.calls)
	}
}

func TestExecute_ParallelErrorPath(t *testing.T) {
	// Both branches fail; errors.Join must surface BOTH branch names.
	comp := &composition.Composition{
		Version: 1, Output: "meta",
		Steps: []*composition.Step{
			{ID: "meta", Kind: composition.KindParallel,
				Branches: []*composition.Step{
					{ID: "a", Kind: composition.KindTool, Tool: "t.a", Args: map[string]any{"c": "${input.x}"}},
					{ID: "b", Kind: composition.KindTool, Tool: "t.b", Args: map[string]any{"c": "${input.x}"}},
				},
				Reduce: &composition.Reducer{Strategy: composition.ReduceBarrier, Into: "m"}},
		},
	}
	fe := newFakeExec(map[string]any{"a": "A", "b": "B"})
	fe.errOn["a"] = 1 // always fails (no retry)
	fe.errOn["b"] = 1
	_, err := New(fe.exec).Execute(context.Background(), comp, mustJSON(t, map[string]any{"x": 1}))
	if err == nil {
		t.Fatal("expected error when branches fail")
	}
	msg := err.Error()
	if !strings.Contains(msg, `branch "a"`) || !strings.Contains(msg, `branch "b"`) {
		t.Errorf("joined error should name both failing branches, got %q", msg)
	}
}

func TestExecute_ParallelAppend(t *testing.T) {
	// append reducer must preserve branch order regardless of goroutine scheduling.
	comp := &composition.Composition{
		Version: 1, Output: "meta",
		Steps: []*composition.Step{
			{ID: "meta", Kind: composition.KindParallel,
				Branches: []*composition.Step{
					{ID: "first", Kind: composition.KindTool, Tool: "t.1", Args: map[string]any{"c": "${input.x}"}},
					{ID: "second", Kind: composition.KindTool, Tool: "t.2", Args: map[string]any{"c": "${input.x}"}},
					{ID: "third", Kind: composition.KindTool, Tool: "t.3", Args: map[string]any{"c": "${input.x}"}},
				},
				Reduce: &composition.Reducer{Strategy: composition.ReduceAppend, Into: "list"}},
		},
	}
	fe := newFakeExec(map[string]any{"first": "F", "second": "S", "third": "T"})
	out, err := New(fe.exec).Execute(context.Background(), comp, mustJSON(t, map[string]any{"x": 1}))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"list": []any{"F", "S", "T"}}
	if !reflectDeepEqual(got, want) {
		t.Errorf("append parallel = %#v, want %#v", got, want)
	}
}

func TestExecute_ParallelNestedBranchRejected(t *testing.T) {
	// A branch of kind=branch nested inside a parallel must be rejected at runtime.
	comp := &composition.Composition{
		Version: 1, Output: "meta",
		Steps: []*composition.Step{
			{ID: "meta", Kind: composition.KindParallel,
				Branches: []*composition.Step{
					{ID: "leaf", Kind: composition.KindTool, Tool: "t.l", Args: map[string]any{"c": "${input.x}"}},
					{ID: "nested", Kind: composition.KindBranch,
						Predicate: &composition.Predicate{Path: "${input.x}", Op: "equals", Value: float64(1)},
						Then:      "leaf"},
				},
				Reduce: &composition.Reducer{Strategy: composition.ReduceBarrier, Into: "m"}},
		},
	}
	fe := newFakeExec(map[string]any{"leaf": "L"})
	_, err := New(fe.exec).Execute(context.Background(), comp, mustJSON(t, map[string]any{"x": 1}))
	if err == nil {
		t.Fatal("expected error for nested branch inside parallel")
	}
	if !strings.Contains(err.Error(), "nested") {
		t.Errorf("error should mention nested, got %v", err)
	}
}

func TestExecute_ParallelBarrier(t *testing.T) {
	comp := &composition.Composition{
		Version: 1, Output: "consume",
		Steps: []*composition.Step{
			{ID: "meta", Kind: composition.KindParallel,
				Branches: []*composition.Step{
					{ID: "structure", Kind: composition.KindTool, Tool: "t.s", Args: map[string]any{"c": "${input.text}"}},
					{ID: "citations", Kind: composition.KindTool, Tool: "t.c", Args: map[string]any{"c": "${input.text}"}},
				},
				Reduce: &composition.Reducer{Strategy: composition.ReduceBarrier, Into: "metadata"}},
			{ID: "consume", Kind: composition.KindPrompt, PromptTask: "p",
				Input: &packspec.StepInput{String: "${meta.output.metadata}"}},
		},
	}
	fe := newFakeExec(map[string]any{
		"structure": map[string]any{"sections": float64(3)},
		"citations": map[string]any{"count": float64(12)},
		"consume":   "done",
	})
	out, err := New(fe.exec).Execute(context.Background(), comp, mustJSON(t, map[string]any{"text": "body"}))
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != `"done"` {
		t.Errorf("output = %s", out)
	}
	var consumeInput map[string]any
	if err := json.Unmarshal(fe.seen["consume"], &consumeInput); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"structure": map[string]any{"sections": float64(3)},
		"citations": map[string]any{"count": float64(12)},
	}
	if !reflectDeepEqual(consumeInput, want) {
		t.Errorf("consume input = %#v, want %#v", consumeInput, want)
	}
	ran := map[string]bool{}
	for _, id := range fe.calls {
		ran[id] = true
	}
	if !ran["structure"] || !ran["citations"] {
		t.Errorf("expected both branches to run, calls = %v", fe.calls)
	}
}

func TestExecute_RetrySucceedsAfterFailures(t *testing.T) {
	comp := &composition.Composition{
		Version: 1, Output: "flaky",
		Steps: []*composition.Step{
			{ID: "flaky", Kind: composition.KindPrompt, PromptTask: "p", Input: &packspec.StepInput{String: "${input.x}"},
				Modifiers: &composition.StepModifiers{Retry: &composition.RetryModifier{MaxAttempts: packspec.Ptr(3)}}},
		},
	}
	fe := newFakeExec(map[string]any{"flaky": "ok"})
	fe.errOn["flaky"] = 2 // first two attempts fail, third succeeds
	out, err := New(fe.exec).Execute(context.Background(), comp, mustJSON(t, map[string]any{"x": 1}))
	if err != nil {
		t.Fatalf("expected success after retries, got %v", err)
	}
	if string(out) != `"ok"` {
		t.Errorf("output = %s", out)
	}
	if fe.attempt["flaky"] != 3 {
		t.Errorf("attempts = %d, want 3", fe.attempt["flaky"])
	}
}

func TestExecute_RetryExhaustedPropagatesError(t *testing.T) {
	comp := &composition.Composition{
		Version: 1, Output: "flaky",
		Steps: []*composition.Step{
			{ID: "flaky", Kind: composition.KindPrompt, PromptTask: "p", Input: &packspec.StepInput{String: "${input.x}"},
				Modifiers: &composition.StepModifiers{Retry: &composition.RetryModifier{MaxAttempts: packspec.Ptr(2)}}},
		},
	}
	fe := newFakeExec(map[string]any{"flaky": "ok"})
	fe.errOn["flaky"] = 5 // always fails within the 2-attempt budget
	eng := New(fe.exec)
	eng.SetLimits(limits.Limits{UsePackLimits: true}) // max_attempts is a pack cap (RFC 0020)
	if _, err := eng.Execute(context.Background(), comp, mustJSON(t, map[string]any{"x": 1})); err == nil {
		t.Fatal("expected error after retries exhausted")
	}
	if fe.attempt["flaky"] != 2 {
		t.Errorf("attempts = %d, want 2", fe.attempt["flaky"])
	}
}

func TestExecute_NoRetryDefaultsToOneAttempt(t *testing.T) {
	comp := &composition.Composition{
		Version: 1, Output: "x",
		Steps: []*composition.Step{
			{ID: "x", Kind: composition.KindPrompt, PromptTask: "p", Input: &packspec.StepInput{String: "${input.v}"}},
		},
	}
	fe := newFakeExec(map[string]any{"x": "ok"})
	fe.errOn["x"] = 1 // single failure, no retry modifier -> propagates
	if _, err := New(fe.exec).Execute(context.Background(), comp, mustJSON(t, map[string]any{"v": 1})); err == nil {
		t.Fatal("expected error with no retry")
	}
	if fe.attempt["x"] != 1 {
		t.Errorf("attempts = %d, want 1", fe.attempt["x"])
	}
}

func TestExecute_ParallelBranchRetry(t *testing.T) {
	// A parallel branch with a retry modifier retries through runParallel -> runLeaf.
	comp := &composition.Composition{
		Version: 1, Output: "meta",
		Steps: []*composition.Step{
			{ID: "meta", Kind: composition.KindParallel,
				Branches: []*composition.Step{
					{ID: "a", Kind: composition.KindTool, Tool: "t.a", Args: map[string]any{"c": "${input.x}"},
						Modifiers: &composition.StepModifiers{Retry: &composition.RetryModifier{MaxAttempts: packspec.Ptr(2)}}},
					{ID: "b", Kind: composition.KindTool, Tool: "t.b", Args: map[string]any{"c": "${input.x}"}},
				},
				Reduce: &composition.Reducer{Strategy: composition.ReduceBarrier, Into: "m"}},
		},
	}
	fe := newFakeExec(map[string]any{
		"a": map[string]any{"ok": true},
		"b": map[string]any{"ok": true},
	})
	fe.errOn["a"] = 1 // first attempt of branch a fails, retry succeeds
	if _, err := New(fe.exec).Execute(context.Background(), comp, mustJSON(t, map[string]any{"x": 1})); err != nil {
		t.Fatalf("expected parallel branch retry to succeed, got %v", err)
	}
	if fe.attempt["a"] != 2 {
		t.Errorf("branch a attempts = %d, want 2", fe.attempt["a"])
	}
}

// fakeRecorder is a test-only Recorder that captures what the engine observes.
type fakeRecorder struct {
	mu        sync.Mutex
	started   map[string]string // stepID -> kind
	completed map[string]int    // stepID -> attempt
	branches  map[string]string
	parallel  map[string]bool
}

func newFakeRecorder() *fakeRecorder {
	return &fakeRecorder{
		started:   map[string]string{},
		completed: map[string]int{},
		branches:  map[string]string{},
		parallel:  map[string]bool{},
	}
}

func (r *fakeRecorder) RecordStepStarted(id, kind string, _ json.RawMessage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.started[id] = kind
}

func (r *fakeRecorder) RecordStepCompleted(id, kind string, _, _ json.RawMessage, attempt int, _ error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.completed[id] = attempt
}

func (r *fakeRecorder) RecordBranch(id, taken string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.branches[id] = taken
}

func (r *fakeRecorder) RecordParallel(id string, _ []NamedOutput) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.parallel[id] = true
}

func TestEngine_RecorderBranch(t *testing.T) {
	comp := branchComp("paper") // classify -> route(branch true->paper) -> paper|general -> join
	fe := newFakeExec(map[string]any{
		"classify": map[string]any{"type": "paper"},
		"paper":    "P",
		"general":  "G",
		"join":     "J",
	})
	rec := newFakeRecorder()
	if _, err := NewWithRecorder(fe.exec, rec).Execute(context.Background(), comp, mustJSON(t, map[string]any{"text": "x"})); err != nil {
		t.Fatal(err)
	}
	// branch step "route" should record that "paper" was taken
	if rec.branches["route"] != "paper" {
		t.Errorf("branch taken = %q, want paper", rec.branches["route"])
	}
	// taken step "paper": started with kind "prompt", completed with attempt 1
	if kind, ok := rec.started["paper"]; !ok || kind != string(composition.KindPrompt) {
		t.Errorf("paper started kind = %q (ok=%v), want %q", kind, ok, string(composition.KindPrompt))
	}
	if attempt, ok := rec.completed["paper"]; !ok || attempt != 1 {
		t.Errorf("paper completed attempt = %d (ok=%v), want 1", attempt, ok)
	}
	// skipped step "general" must NOT be recorded
	if _, ok := rec.started["general"]; ok {
		t.Error("skipped general should not be in started")
	}
	if _, ok := rec.completed["general"]; ok {
		t.Error("skipped general should not be in completed")
	}
	// "classify" and "join" also ran and should be started/completed
	if _, ok := rec.started["classify"]; !ok {
		t.Error("classify step not in started")
	}
	if _, ok := rec.completed["classify"]; !ok {
		t.Error("classify step not in completed")
	}
	if _, ok := rec.started["join"]; !ok {
		t.Error("join step not in started")
	}
	if _, ok := rec.completed["join"]; !ok {
		t.Error("join step not in completed")
	}
}

func TestEngine_RecorderParallel(t *testing.T) {
	// parallel step "meta" with two tool branches; assert rec.parallel["meta"]==true after Execute.
	// Branch steps "a" and "b" are leaf steps — they should appear in started/completed too.
	comp := &composition.Composition{
		Version: 1, Output: "meta",
		Steps: []*composition.Step{
			{ID: "meta", Kind: composition.KindParallel,
				Branches: []*composition.Step{
					{ID: "a", Kind: composition.KindTool, Tool: "t.a", Args: map[string]any{"c": "${input.x}"}},
					{ID: "b", Kind: composition.KindTool, Tool: "t.b", Args: map[string]any{"c": "${input.x}"}},
				},
				Reduce: &composition.Reducer{Strategy: composition.ReduceBarrier, Into: "m"}},
		},
	}
	fe := newFakeExec(map[string]any{"a": "A", "b": "B"})
	rec := newFakeRecorder()
	if _, err := NewWithRecorder(fe.exec, rec).Execute(context.Background(), comp, mustJSON(t, map[string]any{"x": 1})); err != nil {
		t.Fatal(err)
	}
	if !rec.parallel["meta"] {
		t.Error("parallel step meta not recorded")
	}
	// branch leaf steps should also appear in started/completed
	if _, ok := rec.started["a"]; !ok {
		t.Error("branch a not in started")
	}
	if _, ok := rec.completed["a"]; !ok {
		t.Error("branch a not in completed")
	}
	if _, ok := rec.started["b"]; !ok {
		t.Error("branch b not in started")
	}
	if _, ok := rec.completed["b"]; !ok {
		t.Error("branch b not in completed")
	}
}

func TestExecute_Integration_BranchParallelRetryJoin(t *testing.T) {
	// classify -> route(branch true) -> enrich(parallel, one branch retries) ; skip_path skipped
	// -> synth(agent, depends_on [enrich, skip_path]) consumes ${enrich.output.meta}, with retry.
	comp := &composition.Composition{
		Version: 1,
		Output:  "synth",
		Steps: []*composition.Step{
			{ID: "classify", Kind: composition.KindPrompt, PromptTask: "c", Input: &packspec.StepInput{String: "${input.text}"}},
			{ID: "route", Kind: composition.KindBranch,
				Predicate: &composition.Predicate{Path: "${classify.output.type}", Op: "equals", Value: "paper"},
				Then:      "enrich", Else: "skip_path"},
			{ID: "enrich", Kind: composition.KindParallel,
				Branches: []*composition.Step{
					{ID: "structure", Kind: composition.KindTool, Tool: "t.s", Args: map[string]any{"c": "${input.text}"},
						Modifiers: &composition.StepModifiers{Retry: &composition.RetryModifier{MaxAttempts: packspec.Ptr(3)}}},
					{ID: "citations", Kind: composition.KindTool, Tool: "t.c", Args: map[string]any{"c": "${input.text}"}},
				},
				Reduce: &composition.Reducer{Strategy: composition.ReduceBarrier, Into: "meta"}},
			{ID: "skip_path", Kind: composition.KindPrompt, PromptTask: "s", Input: &packspec.StepInput{String: "${input.text}"}},
			{ID: "synth", Kind: composition.KindAgent, PromptTask: "a",
				DependsOn: []string{"enrich", "skip_path"},
				Input:     &packspec.StepInput{String: "${enrich.output.meta}"},
				Modifiers: &composition.StepModifiers{Retry: &composition.RetryModifier{MaxAttempts: packspec.Ptr(2)}}},
		},
	}
	fe := newFakeExec(map[string]any{
		"classify":  map[string]any{"type": "paper"},
		"structure": map[string]any{"sections": float64(3)},
		"citations": map[string]any{"count": float64(12)},
		"synth":     map[string]any{"summary": "done"},
	})
	fe.errOn["structure"] = 1 // parallel branch retries once
	fe.errOn["synth"] = 1     // agent step retries once

	out, err := New(fe.exec).Execute(context.Background(), comp, mustJSON(t, map[string]any{"text": "body"}))
	if err != nil {
		t.Fatalf("integration execute failed: %v", err)
	}

	// skip_path was the not-taken branch target -> never executed.
	for _, id := range fe.calls {
		if id == "skip_path" {
			t.Errorf("skip_path should have been skipped, calls = %v", fe.calls)
		}
	}
	// the retrying parallel branch ran twice; the agent step ran twice.
	if fe.attempt["structure"] != 2 {
		t.Errorf("structure attempts = %d, want 2", fe.attempt["structure"])
	}
	if fe.attempt["synth"] != 2 {
		t.Errorf("synth attempts = %d, want 2", fe.attempt["synth"])
	}
	// synth consumed the barrier-merged parallel output keyed by branch id.
	var synthInput map[string]any
	if err := json.Unmarshal(fe.seen["synth"], &synthInput); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"structure": map[string]any{"sections": float64(3)},
		"citations": map[string]any{"count": float64(12)},
	}
	if !reflectDeepEqual(synthInput, want) {
		t.Errorf("synth input = %#v, want %#v", synthInput, want)
	}
	// final output is the agent step's output.
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if !reflectDeepEqual(got, map[string]any{"summary": "done"}) {
		t.Errorf("output = %#v", got)
	}
}
