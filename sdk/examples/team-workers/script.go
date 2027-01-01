package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// scripted stands in for a model. It decides by what it is sent and nothing else, as a model
// does: the process that had a member before is often gone.
type scripted struct {
	*mock.ToolProvider
	shops int
	takes time.Duration // for a call
}

func newScripted(shops int, takes time.Duration) *scripted {
	return &scripted{ToolProvider: mock.NewToolProvider("scripted", "scripted", false, nil), shops: shops, takes: takes}
}

// SupportsStreaming implements providers.Provider.
func (*scripted) SupportsStreaming() bool { return false }

// PredictWithTools implements providers.ToolSupport.
func (s *scripted) PredictWithTools(
	ctx context.Context, req providers.PredictionRequest, _ providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	select {
	case <-ctx.Done():
		return providers.PredictionResponse{}, nil, ctx.Err()
	case <-time.After(s.takes):
	}
	known := read(req.Messages)
	calls := s.counter(known)
	if strings.Contains(req.System, "You lead") {
		calls = s.lead(known)
	}
	resp := providers.PredictionResponse{ToolCalls: calls, CostInfo: &types.CostInfo{InputTokens: 1, TotalCost: perCall}}
	if len(calls) == 0 {
		resp.Content = "Done."
	}
	return resp, calls, nil
}

const perCall = 0.0001 // USD

func (s *scripted) lead(k *knows) []types.MessageToolCall {
	switch {
	case !k.ran["team__add"]:
		tasks := make([]string, s.shops)
		for i := range tasks {
			tasks[i] = fmt.Sprintf("Count shop %d.", i+1)
		}
		return []types.MessageToolCall{asks("team__add", map[string]any{"role": "counter", "tasks": tasks})}
	case len(k.reported) > 0:
		var closing []types.MessageToolCall
		for task := range k.reported {
			closing = append(closing, asks("team__close", map[string]any{"task_id": task, "outcome": "done"}))
		}
		return closing
	case len(k.closed) < s.shops:
		return []types.MessageToolCall{asks("team__wait", map[string]any{})}
	}
	return []types.MessageToolCall{asks("team__finish", map[string]any{"output": map[string]any{"shops": len(k.closed)}})}
}

func (*scripted) counter(k *knows) []types.MessageToolCall {
	switch {
	case k.task == "":
		return []types.MessageToolCall{asks("team__wait", map[string]any{})}
	case k.posted: // the lead closes the task
		return nil
	case k.count == "":
		return []types.MessageToolCall{asks("count_stock", map[string]any{"shop": k.shop})}
	}
	return []types.MessageToolCall{asks("team__post", map[string]any{
		"type": "fact", "body": fmt.Sprintf("Shop %d has %s.", k.shop, k.count),
		"cites": []any{map[string]any{"kind": "call", "id": k.call}, map[string]any{"kind": "post", "id": k.task}},
	})}
}

func asks(name string, args map[string]any) types.MessageToolCall {
	raw, _ := json.Marshal(args) // of plain values
	return types.MessageToolCall{ID: types.NewMessageID(), Name: name, Args: raw}
}

// knows is what a member's conversation says.
type knows struct {
	ran      map[string]bool // the tools that returned
	reported map[string]bool // the lead's tasks that a fact cites, and that it has to close
	closed   map[string]bool // those it has closed
	task     string          // the counter's
	shop     int
	count    string // what count_stock said
	call     string // the ID to cite it by
	posted   bool
}

func read(messages []types.Message) *knows {
	k := &knows{ran: map[string]bool{}, reported: map[string]bool{}, closed: map[string]bool{}}
	for i := range messages {
		for _, call := range messages[i].ToolCalls {
			var args struct {
				TaskID string `json:"task_id"`
			}
			if call.Name == "team__close" && json.Unmarshal(call.Args, &args) == nil {
				k.closed[args.TaskID] = true
			}
		}
		if r := messages[i].ToolResult; r != nil {
			k.result(r)
			continue
		}
		var news struct {
			Posts []struct {
				ID, Type, Body, Status string
				Cites                  []struct{ Kind, ID string }
			}
		}
		if json.Unmarshal([]byte(messages[i].GetContent()), &news) != nil {
			continue // it is a person's, such as the goal
		}
		for _, p := range news.Posts {
			if n, _ := fmt.Sscanf(p.Body, "Count shop %d.", &k.shop); n == 1 && p.Type == "task" {
				k.task = p.ID
			}
			if p.Status == "done" { // by a start whose conversation was lost
				k.closed[p.ID] = true
			}
			k.posted = k.posted || p.Type == "fact"
			for _, c := range p.Cites {
				k.reported[c.ID] = c.Kind == "post"
			}
		}
	}
	maps.DeleteFunc(k.reported, func(id string, isTask bool) bool { return !isTask || k.closed[id] })
	return k
}

func (k *knows) result(r *types.MessageToolResult) {
	if r.Error != "" {
		return
	}
	k.ran[r.Name] = true
	k.posted = k.posted || r.Name == "team__post"
	if r.Name != "count_stock" {
		return
	}
	// The runtime puts the ID of the call in front of its result.
	dec := json.NewDecoder(strings.NewReader(r.GetTextContent()))
	var id struct {
		CallID string `json:"call_id"`
	}
	var said struct{ Stock int }
	if dec.Decode(&id) == nil && dec.Decode(&said) == nil {
		k.call, k.count = id.CallID, fmt.Sprintf("%d items", said.Stock)
	}
}
