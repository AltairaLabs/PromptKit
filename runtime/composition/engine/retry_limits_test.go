package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
)

// retryComp is a one-step composition whose step carries retry, or no
// modifier at all when retry is nil.
func retryComp(retry *composition.RetryModifier) *composition.Composition {
	step := &composition.Step{ID: "flaky", Kind: composition.KindPrompt, PromptTask: "p",
		Input: &packspec.StepInput{String: "${input.x}"}}
	if retry != nil {
		step.Modifiers = &composition.StepModifiers{Retry: retry}
	}
	return &composition.Composition{Version: 1, Output: "flaky", Steps: []*composition.Step{step}}
}

// runFlaky runs retryComp(retry) on an engine with l, whose step fails its
// first fails attempts and then returns "ok". It returns the output, the
// error and the attempts the executor saw.
func runFlaky(t *testing.T, retry *composition.RetryModifier, l *limits.Limits, fails int) (string, int, error) {
	t.Helper()
	fe := newFakeExec(map[string]any{"flaky": "ok"})
	fe.errOn["flaky"] = fails
	eng := New(fe.exec)
	if l != nil {
		eng.SetLimits(*l)
	}
	out, err := eng.Execute(context.Background(), retryComp(retry), mustJSON(t, map[string]any{"x": 1}))
	return string(out), fe.attempt["flaky"], err
}

// RFC 0020: `retry: {}` gets the runtime's attempt count, 3 by default.
func TestRetryLimits_EmptyRetryGetsDefaultAttempts(t *testing.T) {
	out, attempts, err := runFlaky(t, &composition.RetryModifier{}, nil, 2)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if out != `"ok"` || attempts != 3 {
		t.Errorf("output = %s, attempts = %d; want \"ok\" from attempt 3", out, attempts)
	}
}

// A step without a retry modifier is attempted once.
func TestRetryLimits_NoModifierIsOneAttempt(t *testing.T) {
	_, attempts, err := runFlaky(t, nil, &limits.Limits{RetryAttempts: 5}, 1)
	if !errors.Is(err, errInjected) || attempts != 1 {
		t.Errorf("err = %v, attempts = %d; want errInjected after 1 attempt", err, attempts)
	}
}

// Modifiers without retry (eval only) are one attempt too.
func TestRetryLimits_EvalOnlyModifiersIsOneAttempt(t *testing.T) {
	fe := newFakeExec(map[string]any{"flaky": "ok"})
	fe.errOn["flaky"] = 1
	comp := retryComp(nil)
	comp.Steps[0].Modifiers = &composition.StepModifiers{Eval: []string{"quality"}}
	_, err := New(fe.exec).Execute(context.Background(), comp, mustJSON(t, map[string]any{"x": 1}))
	if !errors.Is(err, errInjected) || fe.attempt["flaky"] != 1 {
		t.Errorf("err = %v, attempts = %d; want errInjected after 1 attempt", err, fe.attempt["flaky"])
	}
}

// max_attempts is a deprecated pack cap: it limits nothing by default.
func TestRetryLimits_MaxAttemptsIgnoredByDefault(t *testing.T) {
	retry := &composition.RetryModifier{MaxAttempts: packspec.Ptr(1)}
	out, attempts, err := runFlaky(t, retry, nil, 2)
	if err != nil || out != `"ok"` || attempts != 3 {
		t.Errorf("out = %s, err = %v, attempts = %d; want \"ok\" from attempt 3", out, err, attempts)
	}
}

// Under UsePackLimits max_attempts narrows the runtime's count.
func TestRetryLimits_MaxAttemptsNarrowsUnderUsePackLimits(t *testing.T) {
	retry := &composition.RetryModifier{MaxAttempts: packspec.Ptr(1)}
	_, attempts, err := runFlaky(t, retry, &limits.Limits{UsePackLimits: true}, 2)
	if !errors.Is(err, errInjected) || attempts != 1 {
		t.Errorf("err = %v, attempts = %d; want errInjected after 1 attempt", err, attempts)
	}
}

// Under UsePackLimits a max_attempts above the runtime's count never raises it.
func TestRetryLimits_MaxAttemptsNeverRaises(t *testing.T) {
	retry := &composition.RetryModifier{MaxAttempts: packspec.Ptr(5)}
	_, attempts, err := runFlaky(t, retry, &limits.Limits{RetryAttempts: 2, UsePackLimits: true}, 4)
	if !errors.Is(err, errInjected) || attempts != 2 {
		t.Errorf("err = %v, attempts = %d; want errInjected after 2 attempts", err, attempts)
	}
}

// The operator's RetryAttempts sets the count.
func TestRetryLimits_RetryAttemptsSetsCount(t *testing.T) {
	_, attempts, err := runFlaky(t, &composition.RetryModifier{}, &limits.Limits{RetryAttempts: 2}, 2)
	if !errors.Is(err, errInjected) || attempts != 2 {
		t.Errorf("err = %v, attempts = %d; want errInjected after 2 attempts", err, attempts)
	}
}

// Spec rule 5: an attempt that failed as budget_exhausted is never retried.
func TestRetryLimits_BudgetExhaustedIsNotRetried(t *testing.T) {
	calls := 0
	exhausted := fmt.Errorf("tool loop: %w", limits.ErrBudgetExhausted)
	exec := func(context.Context, *composition.Step, json.RawMessage) (json.RawMessage, error) {
		calls++
		return nil, exhausted
	}
	rec := newFakeRecorder()
	eng := NewWithRecorder(exec, rec)
	_, err := eng.Execute(context.Background(), retryComp(&composition.RetryModifier{}), mustJSON(t, map[string]any{"x": 1}))
	if !errors.Is(err, limits.ErrBudgetExhausted) {
		t.Fatalf("err = %v, want ErrBudgetExhausted", err)
	}
	if calls != 1 || rec.completed["flaky"] != 1 {
		t.Errorf("calls = %d, recorded attempt = %d; want 1 and 1", calls, rec.completed["flaky"])
	}
}

// A step's failure names the step once.
func TestRetryLimits_StepErrorNamesStepOnce(t *testing.T) {
	_, _, err := runFlaky(t, nil, nil, 1)
	if err == nil || err.Error() != `step "flaky": `+errInjected.Error() {
		t.Errorf("err = %v, want %q", err, `step "flaky": `+errInjected.Error())
	}
}

// UsePackLimits with `retry: {}` and no max_attempts keeps the runtime's
// count: an absent max_attempts never lowers it.
func TestRetryLimits_UsePackLimitsWithoutMaxAttempts(t *testing.T) {
	out, attempts, err := runFlaky(t, &composition.RetryModifier{}, &limits.Limits{UsePackLimits: true}, 2)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if out != `"ok"` || attempts != 3 {
		t.Errorf("output = %s, attempts = %d; want \"ok\" from attempt 3", out, attempts)
	}
}

// heldErr is an error that reports itself NonRetryable.
type heldErr struct{ retryable bool }

func (heldErr) Error() string        { return "held" }
func (e heldErr) NonRetryable() bool { return !e.retryable }

// An attempt whose error is NonRetryable is not retried; one that reports
// false is.
func TestRetryLimits_NonRetryableIsNotRetried(t *testing.T) {
	for _, tc := range []struct {
		name      string
		retryable bool
		want      int
	}{{"non-retryable", false, 1}, {"retryable", true, 3}} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			exec := func(context.Context, *composition.Step, json.RawMessage) (json.RawMessage, error) {
				calls++
				return nil, fmt.Errorf("wrapped: %w", heldErr{retryable: tc.retryable})
			}
			_, err := New(exec).Execute(context.Background(), retryComp(&composition.RetryModifier{}),
				mustJSON(t, map[string]any{"x": 1}))
			if err == nil || err.Error() != `step "flaky": wrapped: held` {
				t.Errorf("err = %v, want %q", err, `step "flaky": wrapped: held`)
			}
			if calls != tc.want {
				t.Errorf("calls = %d, want %d", calls, tc.want)
			}
		})
	}
}

// Of errors joined, any one that must not be retried decides, whichever comes
// first.
func TestRetryLimits_JoinedNonRetryableIsNotRetried(t *testing.T) {
	retry, stop := heldErr{retryable: true}, fmt.Errorf("wrapped: %w", heldErr{})
	for name, tc := range map[string]struct {
		err  error
		want int
	}{
		"last":  {errors.Join(retry, stop), 1},
		"first": {errors.Join(stop, retry), 1},
		"none":  {errors.Join(retry, errors.New("other")), 3},
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			exec := func(context.Context, *composition.Step, json.RawMessage) (json.RawMessage, error) {
				calls++
				return nil, tc.err
			}
			_, err := New(exec).Execute(context.Background(), retryComp(&composition.RetryModifier{}),
				mustJSON(t, map[string]any{"x": 1}))
			if !errors.Is(err, retry) {
				t.Errorf("err = %v, want it to hold %v", err, retry)
			}
			if calls != tc.want {
				t.Errorf("calls = %d, want %d", calls, tc.want)
			}
		})
	}
}
