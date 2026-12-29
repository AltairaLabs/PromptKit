package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// unsureHost is a fastClock that may not be able to say what was started.
type unsureHost struct {
	*fastClock
	started func(ctx context.Context) error
}

func (h *unsureHost) StepStarted(ctx context.Context, key string) (bool, error) {
	if h.started != nil {
		if err := h.started(ctx); err != nil {
			return false, err
		}
	}
	return h.fastClock.StepStarted(ctx, key)
}

func openUnsure(t *testing.T, host steps.Executor, compositionSteps string, opts ...Option) *Conversation {
	t.Helper()
	path := filepath.Join(t.TempDir(), "unsure.pack.json")
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(path), "any.json"), []byte(`{}`), 0o600))
	require.NoError(t, os.WriteFile(path, []byte(`{
		"id": "u", "name": "u", "version": "v1.0.0", "template_engine": {"version": "v1", "syntax": "{{variable}}"},
		"prompts": {"p": {"id": "p", "name": "p", "version": "v1.0.0", "system_template": "Work."}},
		"tools": {"pay": {"name": "pay", "description": "p", "parameters": {"type": "object", "properties": {}}}},
		"compositions": {"flow": {"version": 1, "steps": [`+compositionSteps+`]}}}`), 0o600))
	conv, err := OpenComposition(path, "flow",
		append(opts, WithProvider(mock.NewProvider("m", "m", false)), WithStepExecutor(host))...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	return conv
}

// A journal that is down when a run goes on leaves it as it was: the approvals it waits
// for can still be given.
func TestStepStarted_JournalDown(t *testing.T) {
	ctx, down := boundedContext(t), errors.New("journal down")
	host := &unsureHost{fastClock: newFastClock(time.Minute)}
	conv := openUnsure(t, host, `
		{"id": "each", "kind": "foreach", "items": "${input.l}", "as": "x", "key": "${x}",
		 "step": {"kind": "tool", "tool": "pay", "args": {"to": "${x}"}},
		 "reduce": {"strategy": "append", "into": "o"}}`)
	var paid []string // never by two steps at once: a and b are paid by ResolveTool
	conv.OnToolAsync("pay",
		func(args map[string]any) sdktools.PendingResult {
			if args["to"] == "c" {
				return sdktools.PendingResult{}
			}
			return sdktools.PendingResult{Reason: "r"}
		},
		func(args map[string]any) (any, error) { paid = append(paid, args["to"].(string)); return "ok", nil })
	// approvals are the IDs of the calls the paused run waits for, by whom they pay.
	approvals := func() map[string]string {
		run, err := conv.PausedRun(ctx)
		require.NoError(t, err)
		ids := map[string]string{}
		for _, call := range run.Calls {
			var args struct{ To string }
			require.NoError(t, json.Unmarshal(call.Args, &args))
			ids[args.To] = call.ID
		}
		return ids
	}

	resp, err := conv.Send(ctx, `{"l": ["a", "b", "c"]}`)
	require.NoError(t, err)
	require.Len(t, resp.PendingTools(), 2)
	held := approvals()
	_, err = conv.ResolveTool(ctx, held["a"])
	require.NoError(t, err)
	host.started = func(context.Context) error { return down }
	_, err = conv.Continue(ctx)
	require.ErrorIs(t, err, down)
	assert.Equal(t, held["b"], approvals()["b"], "b still waits for its approval")
	host.started = nil

	_, err = conv.ResolveTool(ctx, held["b"])
	require.NoError(t, err)
	resp, err = conv.Continue(ctx)
	require.NoError(t, err)
	assert.Empty(t, resp.PendingTools())
	assert.JSONEq(t, `{"o": ["ok", "ok", "ok"]}`, string(resp.CompositionOutput()))
	assert.Equal(t, []string{"c", "a", "b"}, paid)
}

// A step whose time runs out while the host looks up what was started has timed out.
func TestStepStarted_TimesOut(t *testing.T) {
	host := &unsureHost{fastClock: newFastClock(50 * time.Millisecond)}
	host.started = func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
			return nil
		}
	}
	conv := openUnsure(t, host, `
		{"id": "slow", "kind": "tool", "tool": "pay", "args": {},
		 "modifiers": {"timeout": {"seconds": 60, "on_timeout": "late"}}},
		{"id": "late", "kind": "prompt", "prompt_task": "p", "input": "late"}`)
	conv.OnTool("pay", func(map[string]any) (any, error) { t.Error("it was begun late"); return "ok", nil })
	resp, err := conv.Send(boundedContext(t), "go")
	require.NoError(t, err)
	assert.Equal(t, `"Mock response from m model m"`, string(resp.CompositionOutput()), "on_timeout ran")
}

// A step with a timeout that a journal which is down keeps from beginning has its
// deadline, and the run goes on once the journal is back.
func TestStepStarted_JournalDownKeepsTheDeadline(t *testing.T) {
	ctx, down := boundedContext(t), errors.New("journal down")
	host := &unsureHost{fastClock: newFastClock(time.Minute), started: func(context.Context) error { return down }}
	conv := openUnsure(t, host, `
		{"id": "each", "kind": "foreach", "items": "${input.l}", "as": "x",
		 "step": {"kind": "prompt", "prompt_task": "p", "input": "${x}"},
		 "reduce": {"strategy": "append", "into": "o"},
		 "modifiers": {"timeout": {"seconds": 60, "on_timeout": "late"}}},
		{"id": "late", "kind": "prompt", "prompt_task": "p", "input": "late"}`)
	_, err := conv.Send(ctx, `{"l": ["a", "b"]}`)
	require.ErrorIs(t, err, down)
	assert.Empty(t, host.worked, "no step was begun")
	run, err := conv.PausedRun(ctx)
	require.NoError(t, err)
	assert.True(t, run.Deadline.Equal(host.clocks[run.Steps[0].Run+"/each"].Add(time.Minute)), "%v", run.Deadline)

	host.started = nil
	resp, err := conv.Resume(ctx)
	require.NoError(t, err)
	assert.JSONEq(t, `{"o": ["Mock response from m model m", "Mock response from m model m"]}`,
		string(resp.CompositionOutput()))
}

const timedForeach = `
	{"id": "each", "kind": "foreach", "items": "${input.l}", "as": "x", "key": "${x}",
	 "step": {"kind": "prompt", "prompt_task": "p", "input": "${x}"},
	 "reduce": {"strategy": "append", "into": "o"},
	 "modifiers": {"timeout": {"seconds": 60, "on_timeout": "late"}}},
	{"id": "late", "kind": "prompt", "prompt_task": "p", "input": "late"}`

// known puts a result in the host's journal, as of a process that was lost.
func (h *unsureHost) known(key, result string) {
	h.fastClock.started[key] = steps.Request{}
	h.results[key] = []byte(result)
}

// An item that a journal which was down kept from beginning has not begun: once the
// journal is back, one that had failed before still keeps it from it.
func TestStepStarted_JournalDownBeginsNothing(t *testing.T) {
	ctx, down := boundedContext(t), errors.New("journal down")
	host := &unsureHost{fastClock: newFastClock(time.Minute), started: func(context.Context) error { return down }}
	host.known("r/each[bad]#1", `{"status": "failed", "error": "boom"}`)
	conv := openUnsure(t, host, timedForeach, WithLimits(limits.Limits{ForeachConcurrency: 1}))
	_, err := conv.Send(ctx, `{"l": ["new", "bad"]}`, WithCompositionRunID("r"))
	require.ErrorIs(t, err, down)
	host.started = nil
	_, err = conv.Resume(ctx)
	require.ErrorContains(t, err, "boom")
	assert.NotContains(t, host.fastClock.started, "r/each[new]#1")
}

// What had ended in time counts, however long the journal takes to say so.
func TestStepStarted_SlowJournal(t *testing.T) {
	down := errors.New("journal down")
	const pay = `{"id": "pay", "kind": "tool", "tool": "pay", "args": {},
		"modifiers": {"timeout": {"seconds": 60, "on_timeout": "late"}}},
		{"id": "late", "kind": "prompt", "prompt_task": "p", "input": "late"}`
	for name, tt := range map[string]struct {
		steps, want string
		done        []string
		late        bool // its time ran out before the process was lost
		err         error
	}{
		"foreach":                       {timedForeach, `{"o": ["in time", "in time"]}`, []string{"each[a]", "each[b]"}, false, nil},
		"foreach, then an error":        {timedForeach, `{"o": ["in time", "in time"]}`, []string{"each[a]", "each[b]"}, false, down},
		"tool step":                     {pay, `"in time"`, []string{"pay"}, false, nil},
		"tool step, then an error":      {pay, `"in time"`, []string{"pay"}, false, down},
		"late tool step, then an error": {pay, `"in time"`, []string{"pay"}, true, down},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := boundedContext(t)
			host := &unsureHost{fastClock: newFastClock(50 * time.Millisecond)}
			host.started = func(context.Context) error {
				time.Sleep(60 * time.Millisecond)
				return tt.err
			}
			for _, id := range tt.done {
				host.known("r/"+id+"#1", `{"status": "complete", "output": "in time"}`)
			}
			if tt.late {
				host.clocks["r/pay"] = time.Now().Add(-time.Hour)
			}
			conv := openUnsure(t, host, tt.steps)
			resp, err := conv.Send(ctx, `{"l": ["a", "b"]}`, WithCompositionRunID("r"))
			if tt.err != nil {
				require.ErrorIs(t, err, tt.err)
				host.started = nil
				resp, err = conv.Resume(ctx)
			}
			require.NoError(t, err)
			if len(resp.PendingSteps()) > 0 { // its deadline has passed: go on
				resp, err = conv.Resume(ctx)
				require.NoError(t, err)
			}
			assert.JSONEq(t, tt.want, string(resp.CompositionOutput()))
			assert.NotContains(t, host.fastClock.started, "r/late#1", "on_timeout did not run")
		})
	}
}

// What is told of an item just before it is handed over counts as what is told of all of
// them first: one the host was not given has not begun.
func TestStepStarted_JournalGoesDownAtAnItem(t *testing.T) {
	ctx, down := boundedContext(t), errors.New("journal down")
	host := &unsureHost{fastClock: newFastClock(time.Minute)}
	host.fastClock.started["r/each[bad]#1"] = steps.Request{} // a worker of a lost process has it
	host.inProcess = func(req *steps.Request) bool { return req.StepID != "each[bad]" }
	conv := openUnsure(t, host, `
		{"id": "each", "kind": "foreach", "items": "${input.l}", "as": "x", "key": "${x}",
		 "step": {"kind": "tool", "tool": "pay", "args": {"to": "${x}"}},
		 "reduce": {"strategy": "append", "into": "o"},
		 "modifiers": {"timeout": {"seconds": 60, "on_timeout": "late"}}},
		{"id": "late", "kind": "prompt", "prompt_task": "p", "input": "late"}`,
		WithLimits(limits.Limits{ForeachConcurrency: 1}))
	conv.OnTool("pay", func(map[string]any) (any, error) { return "ok", nil })
	lookups := 0
	host.started = func(context.Context) error {
		if lookups++; lookups > 3 { // new and bad for the foreach, bad to hand it over
			return down
		}
		return nil
	}
	_, err := conv.Send(ctx, `{"l": ["new", "bad"]}`, WithCompositionRunID("r"))
	require.ErrorIs(t, err, down)
	host.started = nil
	host.finish(t, "r/each[bad]#1", &steps.Result{Status: steps.StatusFailed, Error: "boom"})
	_, err = conv.Resume(ctx)
	require.ErrorContains(t, err, "boom")
	assert.NotContains(t, host.fastClock.started, "r/each[new]#1")
}

// A step that waits for its event has begun, though another one stopped the run while it
// was asked for. An event that came in time counts, however late the run goes on.
func TestStepExecutor_StopBesideAWait(t *testing.T) {
	ctx, down := boundedContext(t), errors.New("journal down")
	asked, stopped := make(chan struct{}), make(chan struct{}) // a, and by b
	host := stepFunc(func( // it cannot say what it was asked for
		ctx context.Context, req *steps.Request, inProcess func(context.Context) (*steps.Result, error),
	) (*steps.Result, error) {
		if req.StepID == "b" {
			select {
			case <-stopped:
				return &steps.Result{Status: steps.StatusComplete, Output: []byte(`"b"`)}, nil
			default:
				<-asked
				defer close(stopped)
				return nil, down
			}
		}
		select {
		case <-stopped:
		default:
			close(asked)
			<-stopped
			time.Sleep(5 * time.Millisecond) // for the run to take note
		}
		return inProcess(ctx)
	})
	conv := openUnsure(t, host, `
		{"id": "both", "kind": "parallel", "reduce": {"strategy": "barrier", "into": "o"},
		 "branches": [{"id": "a", "kind": "await_event", "event": "e", "payload_schema": "any.json"},
			{"id": "b", "kind": "prompt", "prompt_task": "p", "input": "b"}],
		 "modifiers": {"timeout": {"seconds": 1, "on_timeout": "late"}}},
		{"id": "late", "kind": "prompt", "prompt_task": "p", "input": "late"}`)
	_, err := conv.Send(ctx, "go")
	require.ErrorIs(t, err, down)
	run, err := conv.PausedRun(ctx)
	require.NoError(t, err)
	require.NoError(t, conv.DeliverEvent(ctx, EventDelivery{ID: "d", Event: "e", Payload: map[string]any{"ok": true}}))
	waitUntil(run.Deadline)
	resp, err := conv.Resume(ctx)
	require.NoError(t, err)
	assert.JSONEq(t, `{"o": {"a": {"ok": true}, "b": "b"}}`, string(resp.CompositionOutput()))
}
