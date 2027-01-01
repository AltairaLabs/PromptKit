package main

import (
	"context"
	"fmt"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
)

// script is what each member's model says, reply by reply. Its keys are the step and the
// member.
type script map[string][]mock.Turn

type args = map[string]any

func calls(made ...mock.ToolCall) mock.Turn { return mock.Turn{Type: "tool_calls", ToolCalls: made} }

func call(name string, with args) mock.ToolCall { return mock.ToolCall{Name: name, Arguments: with} }

func says(text string) mock.Turn { return mock.Turn{Type: "text", Content: text} }

// fact is a fact that a call shows, about a task: whoever created the task is told.
func fact(body, from, task string) mock.ToolCall {
	return call("team__post", args{"type": "fact", "body": body, "cites": []any{
		args{"kind": "call", "id": from}, args{"kind": "post", "id": task},
	}})
}

// scripted is a provider that plays an investigation.
func scripted() providers.Provider {
	wait := calls(call("team__wait", args{}))
	return mock.NewToolProviderWithRepository("mock", "mock", false, script{
		"find_cause/lead-1": {
			calls(
				call("team__assign", args{"member": "investigator-1", "task": "Read the logs of checkout and today's deploys."}),
				call("team__assign", args{"member": "investigator-2", "task": "Count the connections to the database."}),
			),
			wait,
			calls(call("team__close", args{"task_id": "lead-1/post-1", "outcome": "done"})), wait,
			calls(call("team__close", args{"task_id": "lead-1/post-2", "outcome": "done"})),
			calls(call("team__finish", args{"output": args{
				"cause": "Checkout v212 raised its connection pool from 20 to 200, which used up the database's 300 connections.",
			}})),
		},
		"find_cause/investigator-1": {
			calls(call("read_logs", args{"service": "checkout"}), call("read_deploys", args{})),
			calls(
				fact("Since 14:02 checkout gets no database connections: too many clients.", "investigator-1/call-1", "lead-1/post-1"),
				fact("Checkout v212, deployed at 13:57, raised pool_size from 20 to 200.", "investigator-1/call-2", "lead-1/post-1"),
			),
			wait,
		},
		"find_cause/investigator-2": {
			calls(call("count_connections", args{})),
			says("Only the database knows which service holds its connections, and counting them changes nothing."),
			calls(
				fact("The database is at its limit of 300 connections, and checkout holds 281.", "investigator-2/call-1", "lead-1/post-2"),
			),
			wait,
		},
	})
}

// GetTurn implements mock.ResponseRepository.
func (s script) GetTurn(_ context.Context, asked mock.ResponseParams) (*mock.Turn, error) {
	turns := s[asked.StepID]
	if len(turns) == 0 {
		return nil, fmt.Errorf("the script has no replies for %s", asked.StepID)
	}
	return &turns[min(max(asked.Round, 1), len(turns))-1], nil // the last one from then on: it waits
}

// GetResponse implements mock.ResponseRepository.
func (s script) GetResponse(ctx context.Context, asked mock.ResponseParams) (string, error) {
	turn, err := s.GetTurn(ctx, asked)
	if err != nil {
		return "", err
	}
	return turn.Content, nil
}
