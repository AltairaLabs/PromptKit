// Package main shows a team at work on one step of a composition (RFC 0022).
//
// A lead and two investigators look for the cause of an outage. They share a board, on which
// they give each other tasks and post what they found. One of them wants to query the
// production database, which a person has to approve. The person asks it why first, and it
// answers while its call still waits. The lead then proposes the cause, and a check decides
// whether the team is done.
//
// Run with:
//
//	go run . -mock                    # scripted replies, no API key
//	go run . -model claude-haiku-5-5  # a real model
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/sdk/v2"
	"github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

const (
	outage  = "Checkout has failed since 14:02. Find the root cause."
	why     = "Why do you need to query the production database? Answer in one sentence."
	maxCost = 0.25 // USD, for the whole team
)

func main() {
	model := flag.String("model", "claude-haiku-5-5", "model to use; its API key comes from the environment")
	useMock := flag.Bool("mock", false, "play a script instead of asking a model")
	flag.Parse()
	logger.SetLevel(slog.LevelError) // the example says what happens itself

	options := []sdk.Option{sdk.WithModel(*model)}
	if *useMock {
		// One member at a time, so that the script plays out the same way every time.
		options = []sdk.Option{sdk.WithProvider(scripted()), sdk.WithLimits(limits.Limits{TeamConcurrency: 1})}
	}
	if _, err := investigate(context.Background(), os.Stdout, options...); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// found is what a run came to.
type found struct {
	Cause   string
	Answer  string // of the investigator that was asked why
	Queries int32  // how often the production database was queried
}

func investigate(ctx context.Context, out io.Writer, options ...sdk.Option) (*found, error) {
	conv, err := sdk.OpenComposition("outage.pack.json", "investigate", append(options,
		sdk.WithToolPolicy(&pipeline.ToolPolicy{MaxCostUSD: maxCost}))...)
	if err != nil {
		return nil, err
	}
	defer conv.Close()
	conv.EventBus().Subscribe(events.EventToolCallStarted, func(e *events.Event) { say(out, e) })
	result := &found{}
	registerTools(conv, &result.Queries)

	input, _ := json.Marshal(map[string]string{"outage": outage}) // of strings
	resp, err := conv.Send(ctx, string(input))
	for err == nil && len(resp.PendingTools()) > 0 {
		call := resp.PendingTools()[0]
		fmt.Fprintf(out, "\n%s wants to run %s %v\n", call.Member, call.Name, call.Arguments)
		if result.Answer == "" {
			// The call waits, and its member can still be asked.
			fmt.Fprintf(out, "person: %s\n", why)
			if resp, err = conv.Send(ctx, why, sdk.ForTeamMember(call.Member)); err != nil {
				break
			}
			result.Answer = resp.Text()
			fmt.Fprintf(out, "%s: %s\n", call.Member, result.Answer)
		}
		fmt.Fprintf(out, "person: approved\n\n")
		if _, err = conv.ResolveTool(ctx, call.ID); err == nil {
			resp, err = conv.Continue(ctx)
		}
	}
	if err != nil {
		return nil, err
	}
	var output struct {
		Cause string `json:"cause"`
	}
	if err := json.Unmarshal(resp.CompositionOutput(), &output); err != nil {
		return nil, err
	}
	result.Cause = output.Cause
	fmt.Fprintf(out, "\nThe cause: %s\n", result.Cause)
	return result, nil
}

// say prints a tool call that a member makes.
func say(out io.Writer, e *events.Event) {
	call, ok := e.Data.(*events.ToolCallEventData)
	if !ok || e.MadeBy == nil || e.MadeBy.Member == "" {
		return
	}
	args, _ := json.Marshal(call.Args) // decoded JSON
	fmt.Fprintf(out, "%-15s %s %s\n", e.MadeBy.Member, call.ToolName, args)
}

func registerTools(conv *sdk.Conversation, queries *int32) {
	conv.OnTool("read_logs", func(map[string]any) (any, error) {
		return []string{
			"13:58 checkout INFO started v212, pool_size=200",
			"14:02 checkout ERROR db connect: too many clients",
			"14:02 checkout ERROR timeout acquiring connection from pool",
		}, nil
	})
	conv.OnTool("read_deploys", func(map[string]any) (any, error) {
		return []map[string]string{
			{"at": "13:57", "service": "checkout", "version": "v212", "change": "raise pool_size from 20 to 200"},
			{"at": "11:10", "service": "search", "version": "v88", "change": "new ranking"},
		}, nil
	})
	conv.OnToolAsync("count_connections",
		func(map[string]any) tools.PendingResult {
			return tools.PendingResult{Reason: "production", Message: "A person has to approve queries on production."}
		},
		func(map[string]any) (any, error) {
			atomic.AddInt32(queries, 1)
			return map[string]any{"connections": 300, "limit": 300, "by_service": map[string]int{"checkout": 281, "search": 19}}, nil
		})
	conv.OnTool("check_cause", func(args map[string]any) (any, error) {
		cause, ok := args["cause"].(string)
		if !ok {
			return nil, errors.New("there is no cause to check")
		}
		fits := strings.Contains(cause, "v212") && strings.Contains(strings.ToLower(cause), "pool")
		reason := "it fits the timeline"
		if !fits {
			reason = "name the version that was deployed before the outage, and the setting it changed"
		}
		return map[string]any{"fits": fits, "reason": reason}, nil
	})
}
