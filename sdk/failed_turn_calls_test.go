package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// lookedUp is the call newChargingLoopProvider makes each round.
func lookedUp(result string) types.NestedToolCall {
	return types.NestedToolCall{Name: "lookup_order", Args: json.RawMessage(`{"id":"1"}`), Ran: true, Result: result}
}

// historyCalls are the calls conv's messages say its steps made.
func historyCalls(t *testing.T, conv *Conversation) []types.NestedToolCall {
	t.Helper()
	var calls []types.NestedToolCall
	for _, msg := range conv.Messages(boundedContext(t)) {
		calls = append(calls, msg.NestedToolCalls()...)
	}
	return calls
}

// The error of a composition that failed has the calls its steps made, sent or streamed:
// no message has them.
func TestFailedTurnCalls(t *testing.T) {
	pack := writeWorkflowTestPack(t, limitsCompositionPack)
	for how, send := range map[string]func(*Conversation) error{
		"send": func(c *Conversation) error {
			_, err := c.Send(boundedContext(t), "where is my order?")
			return err
		},
		"stream": func(c *Conversation) error {
			var err error
			for chunk := range c.Stream(boundedContext(t), "where is my order?") {
				err = errors.Join(err, chunk.Error)
			}
			return err
		},
	} {
		t.Run(how, func(t *testing.T) {
			conv, err := OpenComposition(pack, "agent_flow", WithProvider(newChargingLoopProvider()),
				WithSkipSchemaValidation(), WithProviderHook(&denySecondReply{}))
			require.NoError(t, err)
			t.Cleanup(func() { _ = conv.Close() })
			conv.OnTool("lookup_order", func(map[string]any) (any, error) { return "shipped", nil })

			err = send(conv)
			require.Error(t, err)
			want := lookedUp("shipped")
			want.MadeBy = &types.CallMaker{Step: "ag"}
			assert.Equal(t, []types.NestedToolCall{want}, FailedTurnCalls(err))
			assert.InDelta(t, 1.0, FailedTurnCost(err).TotalCost, 1e-9, "and what it cost")
			assert.Empty(t, historyCalls(t, conv))
		})
	}
}

// The calls of a composition that was cut off are told of once: on the error, or on the
// message that keeps the run when there is one to resume.
func TestFailedTurnCalls_CanceledComposition(t *testing.T) {
	pack := writeWorkflowTestPack(t, limitsCompositionPack)
	inProcess := stepFunc(func(
		ctx context.Context, _ *steps.Request, in func(context.Context) (*steps.Result, error),
	) (*steps.Result, error) {
		return in(ctx)
	})
	made := []string{"lookup_order"}
	for name, tc := range map[string]struct {
		options            []Option
		onError, onMessage []string
	}{
		"nothing to resume": {onError: made},
		"kept to resume":    {options: []Option{WithStepExecutor(inProcess)}, onMessage: made},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(boundedContext(t))
			defer cancel()
			conv, err := OpenComposition(pack, "agent_flow", append(tc.options,
				WithProvider(newChargingLoopProvider()), WithSkipSchemaValidation())...)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conv.Close() })
			conv.OnTool("lookup_order", func(map[string]any) (any, error) { cancel(); return "ok", nil })

			_, err = conv.Send(ctx, "where is my order?")
			require.ErrorIs(t, err, context.Canceled)
			names := func(calls []types.NestedToolCall) (names []string) {
				for i := range calls {
					names = append(names, calls[i].Name)
				}
				return names
			}
			assert.Equal(t, tc.onError, names(FailedTurnCalls(err)))
			assert.Equal(t, tc.onMessage, names(historyCalls(t, conv)))
		})
	}
}

// What a step did is told of once, with what it cost, however the host's executor then
// lets the step down.
func TestStepRecord_ExecutorLetsTheStepDown(t *testing.T) {
	pack := writeWorkflowTestPack(t, limitsCompositionPack)
	journalDown := errors.New("journal down")
	for name, tc := range map[string]struct {
		flow string
		// after is what the executor returns for what the step came to here.
		after func(execution int, came *steps.Result) (*steps.Result, error)
		once  bool // it runs the step in its first execution only
		ran   int
	}{
		"cut off by the executor, and pending": {"agent_flow", func(int, *steps.Result) (*steps.Result, error) {
			return &steps.Result{Status: steps.StatusPending}, nil
		}, false, 3},
		"ended, and pending": {"tool_flow", func(int, *steps.Result) (*steps.Result, error) {
			return &steps.Result{Status: steps.StatusPending}, nil
		}, false, 3},
		"ended, and the journal is down": {"tool_flow", func(int, *steps.Result) (*steps.Result, error) {
			return nil, journalDown
		}, false, 3},
		"ended, and the journal is down once": {"tool_flow", func(n int, came *steps.Result) (*steps.Result, error) {
			if n == 1 {
				return nil, journalDown
			}
			return came, nil
		}, false, 2},
		"ended, and the journal has it later": {"tool_flow", func(n int, came *steps.Result) (*steps.Result, error) {
			if n == 1 {
				return nil, journalDown
			}
			return came, nil
		}, true, 1},
	} {
		t.Run(name, func(t *testing.T) {
			executions, ran, cut := 0, 0, func() {}
			var came *steps.Result
			executor := stepFunc(func(
				ctx context.Context, _ *steps.Request, in func(context.Context) (*steps.Result, error),
			) (*steps.Result, error) {
				if executions++; executions == 1 || !tc.once {
					var lease context.Context
					lease, cut = context.WithCancel(ctx)
					defer cut()
					came, _ = in(lease)
				}
				return tc.after(executions, came)
			})
			conv, err := OpenComposition(pack, tc.flow, WithProvider(newChargingLoopProvider()),
				WithSkipSchemaValidation(), WithStepExecutor(executor))
			require.NoError(t, err)
			t.Cleanup(func() { _ = conv.Close() })
			conv.OnTool("lookup_order", func(map[string]any) (any, error) {
				ran++
				if tc.flow == "agent_flow" {
					cut()
				}
				return "ok", nil
			})

			_, err = conv.Send(boundedContext(t), "1")
			calls, cost := 0, 0.0
			tally := func() {
				calls += len(FailedTurnCalls(err))
				if spent := FailedTurnCost(err); spent != nil {
					cost += spent.TotalCost
				}
				assert.Equal(t, ran, calls+len(historyCalls(t, conv)), "calls after execution %d", executions)
			}
			tally()
			for range 2 {
				_, err = conv.Resume(boundedContext(t))
				tally()
			}
			assert.Equal(t, tc.ran, ran)
			if tc.flow == "agent_flow" {
				assert.InDelta(t, 0.5*float64(ran), cost+historyCost(t, conv), 1e-9)
			}
		})
	}
}
