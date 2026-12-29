package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

const timeoutsPack = `{
	"id": "timeouts", "name": "timeouts", "version": "v1.0.0",
	"template_engine": {"version": "v1", "syntax": "{{variable}}"},
	"prompts": {
		"worker": {"id": "worker", "name": "worker", "version": "v1.0.0", "system_template": "Do."},
		"payer": {"id": "payer", "name": "payer", "version": "v1.0.0", "system_template": "Pay.", "tools": ["pay", "look"]}},
	"tools": {
		"pay": {"name": "pay", "description": "p", "parameters": {"type": "object", "properties": {"to": {"type": "string"}}}},
		"look": {"name": "look", "description": "l", "parameters": {"type": "object", "properties": {"at": {"type": "string"}}}}},
	"compositions": {
		"fallback": {"version": 1, "steps": [
			{"id": "fetch", "kind": "prompt", "prompt_task": "worker", "input": "fetch",
			 "modifiers": {"timeout": {"seconds": 60, "on_timeout": "cached"}}},
			{"id": "cached", "kind": "prompt", "prompt_task": "worker", "input": "cached"},
			{"id": "audit", "kind": "prompt", "prompt_task": "worker", "depends_on": ["fetch"], "input": "${fetch.output}"},
			{"id": "join", "kind": "prompt", "prompt_task": "worker", "depends_on": ["fetch", "cached"], "input": "join"}]},
		"escalation": {"version": 1, "steps": [
			{"id": "approval", "kind": "await_event", "event": "approved", "payload_schema": "approval.json",
			 "modifiers": {"timeout": {"seconds": 60, "on_timeout": "escalate"}}},
			{"id": "escalate", "kind": "prompt", "prompt_task": "worker", "input": "escalate"},
			{"id": "merge", "kind": "prompt", "prompt_task": "worker", "depends_on": ["approval", "escalate"], "input": "merge"}]},
		"tool": {"version": 1, "steps": [
			{"id": "pay", "kind": "tool", "tool": "pay", "args": {"to": "ann"},
			 "modifiers": {"timeout": {"seconds": 60, "on_timeout": "notify"}}},
			{"id": "notify", "kind": "prompt", "prompt_task": "worker", "input": "notify"}]},
		"agent": {"version": 1, "steps": [
			{"id": "pay", "kind": "agent", "prompt_task": "payer", "input": "ann", "tools": ["pay", "look"],
			 "modifiers": {"timeout": {"seconds": 60, "on_timeout": "notify"}}},
			{"id": "notify", "kind": "tool", "tool": "look", "args": {"at": "notify"}}]}}
}`

// fastClock is a step executor that runs every step in process, and starts the clock
// of a step so that it has left to go.
type fastClock struct {
	*journalExecutor
	left   time.Duration
	mu     sync.Mutex
	clocks map[string]time.Time
}

func newFastClock(left time.Duration) *fastClock {
	return &fastClock{left: left, clocks: map[string]time.Time{},
		journalExecutor: newJournal().executor(func(*steps.Request) bool { return true })}
}

func (c *fastClock) StepClock(_ context.Context, run, step string, now time.Time) (time.Time, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := run + "/" + step
	if c.clocks[key].IsZero() {
		c.clocks[key] = now.Add(c.left - time.Minute)
	}
	return c.clocks[key], nil
}

func openTimeouts(t *testing.T, name string, p providers.Provider, opts ...Option) *Conversation {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "approval.json"), []byte(approvalSchema), 0o600))
	path := filepath.Join(dir, "timeouts.pack.json")
	require.NoError(t, os.WriteFile(path, []byte(timeoutsPack), 0o600))
	return openEvents(t, path, name, p, opts...)
}

// A step whose model is too slow is given up, and its on_timeout runs. One that is not
// passes that over.
func TestTimeout_SlowStep(t *testing.T) {
	ctx := boundedContext(t)
	for name, tt := range map[string]struct {
		left time.Duration
		want []string
	}{
		"expired": {30 * time.Millisecond, []string{"fetch", "cached", "join"}},
		"met":     {time.Minute, []string{"fetch", "FETCH", "join"}},
	} {
		t.Run(name, func(t *testing.T) {
			p := newWorkingProvider()
			p.during = func(input string) {
				if input == "fetch" && name == "expired" {
					time.Sleep(60 * time.Millisecond) // whatever its context says
				}
			}
			resp, err := openTimeouts(t, "fallback", p, WithStepExecutor(newFastClock(tt.left))).Send(ctx, "go")
			require.NoError(t, err)
			assert.Equal(t, `"JOIN"`, resp.Text())
			assert.Equal(t, tt.want, p.inputs)
			assert.True(t, resp.Deadline().IsZero())
		})
	}
	// Without an executor the step has its minute.
	p := newWorkingProvider()
	_, err := openTimeouts(t, "fallback", p).Send(ctx, "go")
	require.NoError(t, err)
	assert.Equal(t, []string{"fetch", "FETCH", "join"}, p.inputs)
}

func waitUntil(deadline time.Time) { time.Sleep(time.Until(deadline)) }

// A wait for an event ends at the deadline, which the response has. An event that came
// before it counts, however late the run is resumed.
func TestTimeout_WaitingForAnEvent(t *testing.T) {
	ctx := boundedContext(t)
	for name, inTime := range map[string]bool{"late": false, "in time": true} {
		t.Run(name, func(t *testing.T) {
			p, clock := newWorkingProvider(), newFastClock(100*time.Millisecond)
			conv := openTimeouts(t, "escalation", p, WithStepExecutor(clock))
			resp, err := conv.Send(ctx, "go")
			require.NoError(t, err)
			require.Len(t, resp.PendingSteps(), 1)
			deadline := clock.clocks[resp.PendingSteps()[0].Run+"/approval"].Add(time.Minute)
			assert.True(t, deadline.Equal(resp.Deadline()), "%v, want %v", resp.Deadline(), deadline)
			if inTime {
				require.NoError(t, conv.DeliverEvent(ctx, approvedBy("d1", "sam", "")))
			}
			waitUntil(deadline)
			var late error
			p.during = func(input string) {
				if input == "escalate" {
					late = conv.DeliverEvent(ctx, approvedBy("d2", "sam", ""))
				}
			}
			if !inTime {
				require.ErrorIs(t, conv.DeliverEvent(ctx, approvedBy("d1", "sam", "")), ErrEventRejected)
			}
			resp, err = conv.Resume(ctx)
			require.NoError(t, err)
			assert.Equal(t, `"MERGE"`, resp.Text())
			if inTime {
				assert.Equal(t, []string{"merge"}, p.inputs)
				return
			}
			assert.Equal(t, []string{"escalate", "merge"}, p.inputs)
			require.ErrorIs(t, late, ErrEventRejected)
		})
	}
}

// A call held for approval is given up at the deadline: approving it then runs nothing.
// One approved in time counts for a tool step, which it is the outcome of.
func TestTimeout_HeldCall(t *testing.T) {
	ctx := boundedContext(t)
	for name, tt := range map[string]struct {
		comp     string
		approved bool
		want     string
		paid     int
	}{
		"tool step":               {"tool", false, `"NOTIFY"`, 0},
		"tool step, approved":     {"tool", true, `"paid"`, 1},
		"agent step":              {"agent", false, `"looked"`, 0},
		"agent step, not resumed": {"agent", true, `"looked"`, 1},
	} {
		t.Run(name, func(t *testing.T) {
			pending := sdktools.NewMemoryPendingStore()
			var p providers.Provider = newWorkingProvider()
			if tt.comp == "agent" {
				p = &payingProvider{ToolProvider: mock.NewToolProvider("m", "m", false, nil)}
			}
			conv := openTimeouts(t, tt.comp, p, WithPendingStore(pending), WithStepExecutor(newFastClock(100*time.Millisecond)))
			paid := 0
			conv.OnToolAsync("pay", func(map[string]any) sdktools.PendingResult {
				return sdktools.PendingResult{Reason: "money"}
			}, func(map[string]any) (any, error) { paid++; return "paid", nil })
			conv.OnTool("look", func(map[string]any) (any, error) { return "looked", nil })
			resp, err := conv.Send(ctx, "go")
			require.NoError(t, err)
			require.Len(t, resp.PendingTools(), 1)
			require.False(t, resp.Deadline().IsZero())
			id := resp.PendingTools()[0].ID
			if tt.approved {
				_, err = conv.ResolveTool(ctx, id)
				require.NoError(t, err)
			}
			waitUntil(resp.Deadline())
			if tt.approved {
				resp, err = conv.Continue(ctx)
			} else {
				_, lateErr := conv.ResolveTool(ctx, id)
				require.ErrorIs(t, lateErr, ErrStepTimedOut)
				resp, err = conv.Resume(ctx)
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, resp.Text())
			assert.Equal(t, tt.paid, paid)
			held, err := conv.PendingTools(ctx)
			require.NoError(t, err)
			assert.Empty(t, held)
			unanswered := map[string]bool{}
			for _, m := range conv.Messages(ctx) {
				for _, call := range m.ToolCalls {
					unanswered[call.ID] = true
				}
				if m.ToolResult != nil {
					delete(unanswered, m.ToolResult.ID)
				}
			}
			assert.Empty(t, unanswered, "every call in the history has a result")
		})
	}
}

// A host that runs the steps elsewhere says when one ended. What ended in time counts,
// and what did not has timed out.
func TestTimeout_StepsElsewhere(t *testing.T) {
	ctx := boundedContext(t)
	for name, tt := range map[string]struct {
		result *steps.Result
		want   []string
	}{
		"nothing": {nil, []string{"fetch#1", "cached#1", "join#1"}},
		"in time": {&steps.Result{Status: steps.StatusComplete, Output: json.RawMessage(`"x"`)}, []string{"fetch#1", "audit#1", "join#1"}},
		"late": {&steps.Result{Status: steps.StatusComplete, Output: json.RawMessage(`"x"`), EndedAt: time.Now().Add(time.Hour)},
			[]string{"fetch#1", "cached#1", "join#1"}},
		"lost": {&steps.Result{Status: steps.StatusInterrupted}, []string{"fetch#1", "cached#1", "join#1"}},
	} {
		t.Run(name, func(t *testing.T) {
			clock := newFastClock(50 * time.Millisecond)
			clock.inProcess = func(req *steps.Request) bool { return req.StepID != "fetch" }
			store := statestore.NewMemoryStore()
			conv := openTimeouts(t, "fallback", newWorkingProvider(), WithStepExecutor(clock), WithStateStore(store))
			resp, err := conv.Send(ctx, "go")
			require.NoError(t, err)
			require.Len(t, resp.PendingSteps(), 1)
			key := resp.PendingSteps()[0].Key
			assert.True(t, clock.started[key].Deadline.Equal(resp.Deadline()))
			waitUntil(resp.Deadline())
			if tt.result != nil {
				clock.finish(t, key, tt.result)
			}
			resp, err = conv.Resume(ctx)
			require.NoError(t, err)
			assert.Equal(t, `"JOIN"`, resp.Text())
			var ran []string
			for _, step := range []string{"fetch#1", "cached#1", "audit#1", "join#1"} {
				for k := range clock.started {
					if strings.HasSuffix(k, "/"+step) {
						ran = append(ran, step)
					}
				}
			}
			assert.Equal(t, tt.want, ran)
		})
	}
}

type brokenClock struct {
	*fastClock
	err error
}

func (c *brokenClock) StepClock(ctx context.Context, run, step string, now time.Time) (time.Time, error) {
	if c.err != nil {
		return time.Time{}, c.err
	}
	return c.fastClock.StepClock(ctx, run, step, now)
}

// A host that cannot say when a clock started ends the Send, not the run.
func TestTimeout_ClockError(t *testing.T) {
	ctx := boundedContext(t)
	clock := &brokenClock{newFastClock(time.Minute), errors.New("clock store down")}
	conv := openTimeouts(t, "fallback", newWorkingProvider(), WithStepExecutor(clock))
	_, err := conv.Send(ctx, "go")
	require.ErrorIs(t, err, clock.err)
	clock.err = nil
	resp, err := conv.Resume(ctx)
	require.NoError(t, err)
	assert.Equal(t, `"JOIN"`, resp.Text())
}

// strictClock starts nothing after a Deadline, as steps.Request asks.
type strictClock struct{ inner *fastClock }

func (c strictClock) StepStarted(ctx context.Context, key string) (bool, error) {
	return c.inner.StepStarted(ctx, key)
}

func (c strictClock) StepClock(ctx context.Context, run, step string, now time.Time) (time.Time, error) {
	return c.inner.StepClock(ctx, run, step, now)
}

func (c strictClock) ExecuteStep(
	ctx context.Context, req *steps.Request, inProcess func(context.Context) (*steps.Result, error),
) (*steps.Result, error) {
	c.inner.journalExecutor.mu.Lock()
	ended := c.inner.results[req.Key] != nil
	c.inner.journalExecutor.mu.Unlock()
	if !ended && !req.Deadline.IsZero() && !time.Now().Before(req.Deadline) {
		return &steps.Result{Status: steps.StatusPending}, nil
	}
	return c.inner.ExecuteStep(ctx, req, inProcess)
}

// An event that came in time counts with an executor that starts nothing late. So does
// a result in its journal, when the run is sent again after a crash.
func TestTimeout_ExecutorThatStartsNothingLate(t *testing.T) {
	ctx := boundedContext(t)
	p, clock := newWorkingProvider(), newFastClock(60*time.Millisecond)
	conv := openTimeouts(t, "escalation", p, WithStepExecutor(strictClock{clock}))
	resp, err := conv.Send(ctx, "go")
	require.NoError(t, err)
	require.NoError(t, conv.DeliverEvent(ctx, approvedBy("d1", "sam", "")))
	waitUntil(resp.Deadline())
	resp, err = conv.Resume(ctx)
	require.NoError(t, err)
	assert.Equal(t, `"MERGE"`, resp.Text())
	assert.Equal(t, []string{"merge"}, p.inputs)

	p, clock = newWorkingProvider(), newFastClock(60*time.Millisecond)
	for range 2 {
		conv = openTimeouts(t, "fallback", p, WithStepExecutor(strictClock{clock}))
		_, err = conv.Send(ctx, "go", WithCompositionRunID("r"))
		require.NoError(t, err)
		waitUntil(clock.clocks["r/fetch"].Add(time.Minute))
	}
	assert.Equal(t, []string{"fetch", "FETCH", "join"}, p.inputs, "the second run found it all in the journal")
}

// While the host's journal is down, a step whose time is up has not timed out: its
// result may have come in time.
func TestTimeout_JournalDown(t *testing.T) {
	ctx := boundedContext(t)
	clock := newFastClock(50 * time.Millisecond)
	clock.inProcess = func(req *steps.Request) bool { return req.StepID != "fetch" }
	down := false
	conv := openTimeouts(t, "fallback", newWorkingProvider(), WithStepExecutor(clockedFunc{clock,
		func(ctx context.Context, req *steps.Request, in func(context.Context) (*steps.Result, error)) (*steps.Result, error) {
			if down {
				return nil, errJournalDown
			}
			return clock.ExecuteStep(ctx, req, in)
		}}))
	resp, err := conv.Send(ctx, "go")
	require.NoError(t, err)
	clock.finish(t, resp.PendingSteps()[0].Key, &steps.Result{Status: steps.StatusComplete, Output: json.RawMessage(`"x"`)})
	waitUntil(resp.Deadline())
	down = true
	_, err = conv.Resume(ctx)
	require.ErrorIs(t, err, errJournalDown)
	down = false
	_, err = conv.Resume(ctx)
	require.NoError(t, err)
	for key := range clock.started {
		assert.NotContains(t, key, "cached")
	}
}

type clockedFunc struct {
	*fastClock
	do stepFunc
}

func (c clockedFunc) ExecuteStep(
	ctx context.Context, req *steps.Request, inProcess func(context.Context) (*steps.Result, error),
) (*steps.Result, error) {
	return c.do(ctx, req, inProcess)
}

// A turn that is cancelled while a step that timed out winds down keeps its run.
func TestTimeout_CancelledWhileWindingDown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := newWorkingProvider()
	p.during = func(input string) {
		if input == "fetch" {
			time.Sleep(40 * time.Millisecond)
			cancel()
			p.fail = context.Canceled
		}
	}
	conv := openTimeouts(t, "fallback", p, WithStepExecutor(newFastClock(20*time.Millisecond)))
	_, err := conv.Send(ctx, "go")
	require.ErrorIs(t, err, context.Canceled)
	p.fail = nil
	resp, err := conv.Resume(context.Background())
	require.NoError(t, err)
	assert.Equal(t, `"JOIN"`, resp.Text())
	assert.Equal(t, []string{"fetch", "cached", "join"}, p.inputs)
}

// An answer given late is not used, whichever way it came: the tool ran past the
// deadline, or the call was declined after it.
func TestTimeout_LateAnswers(t *testing.T) {
	ctx := boundedContext(t)
	for name, answer := range map[string]func(*Conversation, *Response) error{
		"slow tool": func(c *Conversation, r *Response) error {
			_, err := c.ResolveTool(ctx, r.PendingTools()[0].ID)
			return err
		},
		"declined": func(c *Conversation, r *Response) error {
			waitUntil(r.Deadline())
			c.RejectClientTool(ctx, r.PendingTools()[0].ID, "no")
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			conv := openTimeouts(t, "tool", newWorkingProvider(), WithStepExecutor(newFastClock(60*time.Millisecond)))
			conv.OnToolAsync("pay", func(map[string]any) sdktools.PendingResult {
				return sdktools.PendingResult{Reason: "money"}
			}, func(map[string]any) (any, error) { time.Sleep(80 * time.Millisecond); return "paid", nil })
			resp, err := conv.Send(ctx, "go")
			require.NoError(t, err)
			require.NoError(t, answer(conv, resp))
			assert.True(t, conv.waitsOnStepsOnly(ctx), "an A2A message goes on with the run")
			resp, err = conv.Continue(ctx)
			require.NoError(t, err)
			assert.Equal(t, `"NOTIFY"`, resp.Text())
		})
	}
}

// What a step spent before it timed out is on the reply.
func TestTimeout_CostCounts(t *testing.T) {
	ctx := boundedContext(t)
	conv := openTimeouts(t, "agent", &payingProvider{ToolProvider: mock.NewToolProvider("m", "m", false, nil)},
		WithStepExecutor(newFastClock(60*time.Millisecond)))
	conv.OnTool("pay", func(map[string]any) (any, error) { time.Sleep(80 * time.Millisecond); return "paid", nil })
	conv.OnTool("look", func(map[string]any) (any, error) { return "looked", nil })
	resp, err := conv.Send(ctx, "go")
	require.NoError(t, err)
	assert.Equal(t, `"looked"`, resp.Text())
	assert.InDelta(t, 1, resp.Cost(), 1e-9)
}

// An event that came in time counts even when the run is resumed just before the
// deadline, and the host takes until after it to record the step, whatever it says then.
func TestTimeout_SlowToRecordAnEvent(t *testing.T) {
	for name, says := range map[string]func(*steps.Result, error) (*steps.Result, error){
		"complete": func(r *steps.Result, err error) (*steps.Result, error) { return r, err },
		"when it recorded it": func(r *steps.Result, err error) (*steps.Result, error) {
			r.EndedAt = time.Now()
			return r, err
		},
		"pending": func(*steps.Result, error) (*steps.Result, error) {
			return &steps.Result{Status: steps.StatusPending}, nil
		},
		"interrupted": func(*steps.Result, error) (*steps.Result, error) {
			return &steps.Result{Status: steps.StatusInterrupted}, nil
		},
		"cut off": func(*steps.Result, error) (*steps.Result, error) { return nil, context.DeadlineExceeded },
	} {
		t.Run(name, func(t *testing.T) {
			ctx := boundedContext(t)
			p, clock := newWorkingProvider(), newFastClock(60*time.Millisecond)
			var deadline time.Time
			conv := openTimeouts(t, "escalation", p, WithStepExecutor(clockedFunc{clock,
				func(ctx context.Context, req *steps.Request, in func(context.Context) (*steps.Result, error)) (*steps.Result, error) {
					result, err := clock.ExecuteStep(ctx, req, in)
					if req.StepID == "approval" && err == nil && result.Status == steps.StatusComplete {
						waitUntil(deadline)
						return says(result, err)
					}
					return result, err
				}}))
			resp, err := conv.Send(ctx, "go")
			require.NoError(t, err)
			deadline = resp.Deadline()
			require.NoError(t, conv.DeliverEvent(ctx, approvedBy("d1", "sam", "")))
			resp, err = conv.Resume(ctx)
			require.NoError(t, err)
			assert.Equal(t, `"MERGE"`, resp.Text())
			assert.Equal(t, []string{"merge"}, p.inputs)
		})
	}
}

// A client's answer counts from when it is given, however long preparing it takes.
func TestTimeout_SlowToPrepareAnAnswer(t *testing.T) {
	ctx := boundedContext(t)
	conv := openTimeouts(t, "tool", newWorkingProvider(), WithStepExecutor(newFastClock(80*time.Millisecond)),
		WithToolHook(slowRewriter{}))
	conv.OnToolAsync("pay", func(map[string]any) sdktools.PendingResult {
		return sdktools.PendingResult{Reason: "money"}
	}, func(map[string]any) (any, error) { return "paid", nil })
	resp, err := conv.Send(ctx, "go")
	require.NoError(t, err)
	res := &sdktools.ToolResolution{ID: resp.PendingTools()[0].ID, ResultJSON: json.RawMessage(`"paid"`)}
	_, taken, err := conv.settle(ctx, res)
	require.NoError(t, err)
	require.True(t, taken)
	waitUntil(resp.Deadline())
	assert.True(t, res.AnsweredAt.Before(resp.Deadline()))
	resp, err = conv.Resume(ctx)
	require.NoError(t, err)
	assert.Equal(t, `"paid"`, resp.Text())
}

// slowRewriter takes until after the deadline to rewrite a result, as it is.
type slowRewriter struct{}

func (slowRewriter) Name() string { return "slow" }
func (slowRewriter) BeforeExecution(context.Context, hooks.ToolRequest) hooks.Decision {
	return hooks.Allow
}
func (slowRewriter) AfterExecution(context.Context, hooks.ToolRequest, hooks.ToolResponse) hooks.Decision {
	return hooks.Allow
}
func (slowRewriter) RewriteResult(_ context.Context, _ hooks.ToolRequest, content string) (string, error) {
	time.Sleep(100 * time.Millisecond)
	return content, nil
}
