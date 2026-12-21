package evals

import (
	"context"
	"fmt"
	"math"
	"testing"
)

// runSampledTurns runs defs as turn evals over turns turns of one session and
// returns how many times each def ran.
func runSampledTurns(runner *EvalRunner, defs []EvalDef, turns int) map[string]int {
	ran := map[string]int{}
	for turn := 0; turn < turns; turn++ {
		evalCtx := &EvalContext{SessionID: "sess-default-sample", TurnIndex: turn}
		for _, r := range runner.RunTurnEvals(context.Background(), defs, evalCtx) {
			ran[r.EvalID]++
		}
	}
	return ran
}

// A runner's default sample rate applies to a sampled eval with no
// sample_percentage of its own; an eval's own rate still wins.
func TestEvalRunner_DefaultSamplePercentage(t *testing.T) {
	reg := newTestRegistry(&stubHandler{typeName: "test"})
	defs := []EvalDef{
		{ID: "unset", Type: "test", Trigger: TriggerSampleTurns},
		{ID: "own-zero", Type: "test", Trigger: TriggerSampleTurns, SamplePercentage: float64Ptr(0)},
	}
	const turns = 40

	tests := []struct {
		name string
		opts []RunnerOption
		want map[string]int
	}{
		{"every turn at 100", []RunnerOption{WithDefaultSamplePercentage(100)}, map[string]int{"unset": turns}},
		{"no turn at 0", []RunnerOption{WithDefaultSamplePercentage(0)}, map[string]int{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := runSampledTurns(NewEvalRunner(reg, tt.opts...), defs, turns)
			if fmt.Sprint(got) != fmt.Sprint(tt.want) {
				t.Errorf("runs = %v, want %v", got, tt.want)
			}
		})
	}

	// Without the option the package default (5%) applies: far from every turn.
	if got := runSampledTurns(NewEvalRunner(reg), defs, turns)["unset"]; got >= turns/2 {
		t.Errorf("default runner ran the unset eval %d of %d turns, want the 5%% default", got, turns)
	}
}

// An eval's own sample_percentage wins over the runner's default.
func TestEvalRunner_DefaultSamplePercentage_OwnRateWins(t *testing.T) {
	reg := newTestRegistry(&stubHandler{typeName: "test"})
	defs := []EvalDef{
		{ID: "own-full", Type: "test", Trigger: TriggerSampleTurns, SamplePercentage: float64Ptr(100)},
	}
	got := runSampledTurns(NewEvalRunner(reg, WithDefaultSamplePercentage(0)), defs, 3)
	if got["own-full"] != 3 {
		t.Errorf("own-full ran %d of 3 turns, want 3", got["own-full"])
	}
}

// A clone keeps the default sample rate.
func TestEvalRunner_CloneKeepsDefaultSamplePercentage(t *testing.T) {
	reg := newTestRegistry(&stubHandler{typeName: "test"})
	defs := []EvalDef{{ID: "unset", Type: "test", Trigger: TriggerSampleTurns}}
	clone := NewEvalRunner(reg, WithDefaultSamplePercentage(100)).Clone()
	if got := runSampledTurns(clone, defs, 10)["unset"]; got != 10 {
		t.Errorf("clone ran the unset eval %d of 10 turns, want 10", got)
	}
}

// SetDefaultSamplePercentage sets the default on a built runner, as the
// option does.
func TestEvalRunner_SetDefaultSamplePercentage(t *testing.T) {
	reg := newTestRegistry(&stubHandler{typeName: "test"})
	defs := []EvalDef{{ID: "unset", Type: "test", Trigger: TriggerSampleTurns}}
	runner := NewEvalRunner(reg)
	runner.SetDefaultSamplePercentage(100)
	if got := runSampledTurns(runner, defs, 10)["unset"]; got != 10 {
		t.Errorf("ran the unset eval %d of 10 turns, want 10", got)
	}
}

// A default rate outside 0–100, or NaN, is ignored: the runner keeps its
// default (100 here), so sampling never depends on converting a bad value.
func TestEvalRunner_DefaultSamplePercentage_InvalidIsIgnored(t *testing.T) {
	reg := newTestRegistry(&stubHandler{typeName: "test"})
	defs := []EvalDef{{ID: "unset", Type: "test", Trigger: TriggerSampleTurns}}
	for _, bad := range []float64{-5, 100.5, math.NaN()} {
		runner := NewEvalRunner(reg, WithDefaultSamplePercentage(100), WithDefaultSamplePercentage(bad))
		if got := runSampledTurns(runner, defs, 10)["unset"]; got != 10 {
			t.Errorf("after %v: ran the unset eval %d of 10 turns, want 10", bad, got)
		}
	}
}
