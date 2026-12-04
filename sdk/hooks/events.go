package hooks

import (
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
)

// EventSource is an interface for objects that provide an EventBus.
// This is typically a [sdk.Conversation].
type EventSource interface {
	EventBus() events.Bus
}

// SubscriptionOwner is an [EventSource] that removes subscriptions when it
// closes. [sdk.Conversation] implements it, so a handler registered through
// this package stops with the conversation, including on a bus supplied with
// sdk.WithEventBus that outlives it.
type SubscriptionOwner interface {
	OwnSubscription(unsubscribe func())
}

// EventOwner is an [EventSource] that tells its own events from those of
// other sources on the same bus. [sdk.Conversation] implements it: its events
// are its own and its forks'. A handler registered on an EventOwner receives
// only the events it owns, even on a bus shared with other conversations
// (sdk.WithEventBus). On a conversation's own bus it owns every event.
type EventOwner interface {
	OwnsEvent(e *events.Event) bool
}

// subscribe registers handler on the source's bus through register and, when
// the source can own the subscription, hands it the unsubscribe so the handler
// doesn't outlive it. When the source is an EventOwner the handler receives
// only the source's events.
func subscribe(
	source EventSource, handler func(*events.Event),
	register func(events.Bus, func(*events.Event)) func(),
) {
	bus := source.EventBus()
	if bus == nil {
		return
	}
	if owner, ok := source.(EventOwner); ok {
		next := handler
		handler = func(e *events.Event) {
			if owner.OwnsEvent(e) {
				next(e)
			}
		}
	}
	unsubscribe := register(bus, handler)
	if owner, ok := source.(SubscriptionOwner); ok {
		owner.OwnSubscription(unsubscribe)
	}
}

// OnEvent subscribes to all events from the source: on a bus shared with other
// conversations, the source's own (see [EventOwner]).
//
// This is useful for logging, debugging, or building custom dashboards:
//
//	hooks.OnEvent(conv, func(e *events.Event) {
//	    log.Printf("[%s] %s: %+v", e.Type, e.Timestamp, e.Data)
//	})
func OnEvent(source EventSource, handler func(*events.Event)) {
	subscribe(source, handler, func(bus events.Bus, h func(*events.Event)) func() { return bus.SubscribeAll(h) })
}

// On subscribes to a specific event type from the source.
//
// Use this for targeted event handling:
//
//	hooks.On(conv, events.EventToolCallStarted, func(e *events.Event) {
//	    data := e.Data.(*events.ToolCallStartedData)
//	    log.Printf("Tool: %s", data.ToolName)
//	})
func On(source EventSource, eventType events.EventType, handler func(*events.Event)) {
	subscribe(source, handler, func(bus events.Bus, h func(*events.Event)) func() {
		return bus.Subscribe(eventType, h)
	})
}

// ToolCallHandler is called when a tool is invoked.
type ToolCallHandler func(name string, args map[string]any)

// OnToolCall subscribes to tool call events.
//
// This provides a simplified interface for monitoring tool execution:
//
//	hooks.OnToolCall(conv, func(name string, args map[string]any) {
//	    log.Printf("Tool %s called with %v", name, args)
//	})
func OnToolCall(source EventSource, handler ToolCallHandler) {
	On(source, events.EventToolCallStarted, func(e *events.Event) {
		if data, ok := e.Data.(*events.ToolCallStartedData); ok {
			handler(data.ToolName, data.Args)
		}
	})
}

// ValidationHandler is called when validation fails.
type ValidationHandler func(validatorName string, err error)

// OnValidationFailed subscribes to validation failure events.
//
// Use this to monitor and log validation issues:
//
//	hooks.OnValidationFailed(conv, func(validator string, err error) {
//	    log.Printf("Validation %s failed: %v", validator, err)
//	})
func OnValidationFailed(source EventSource, handler ValidationHandler) {
	On(source, events.EventValidationFailed, func(e *events.Event) {
		if data, ok := e.Data.(*events.ValidationFailedData); ok {
			handler(data.ValidatorName, data.Error)
		}
	})
}

// ProviderCallHandler is called when a provider (LLM) call completes.
type ProviderCallHandler func(model string, inputTokens, outputTokens int, cost float64)

// OnProviderCall subscribes to provider call completion events. It runs once
// per provider call. Some providers report part of a call's usage after the
// call completed (Gemini 3 Live reports a tool-call turn's usage after its
// tool calls); OnProviderUsage delivers that, and a call's total is the cost
// given here plus its OnProviderUsage callbacks.
//
// Use this to track costs and token usage:
//
//	hooks.OnProviderCall(conv, func(model string, in, out int, cost float64) {
//	    log.Printf("Model %s: %d in, %d out, $%.4f", model, in, out, cost)
//	})
func OnProviderCall(source EventSource, handler ProviderCallHandler) {
	On(source, events.EventProviderCallCompleted, func(e *events.Event) {
		if data, ok := e.Data.(*events.ProviderCallCompletedData); ok {
			handler(data.Model, data.InputTokens, data.OutputTokens, data.Cost)
		}
	})
}

// ProviderUsage is usage a provider reported for a call after the call
// completed: CallID names the call (as on provider.call.completed).
type ProviderUsage struct {
	CallID       string
	Model        string
	InputTokens  int
	OutputTokens int
	CachedTokens int
	Cost         float64
}

// ProviderUsageHandler is called with usage reported for a provider call
// after it completed.
type ProviderUsageHandler func(usage ProviderUsage)

// OnProviderUsage subscribes to provider.call.usage events: usage a provider
// reported for a call after the call completed. A call's total cost is the
// cost OnProviderCall reported for it plus these callbacks for its CallID.
//
//	hooks.OnProviderUsage(conv, func(u hooks.ProviderUsage) {
//	    log.Printf("call %s: %d in, %d out, $%.4f more", u.CallID, u.InputTokens, u.OutputTokens, u.Cost)
//	})
func OnProviderUsage(source EventSource, handler ProviderUsageHandler) {
	On(source, events.EventProviderCallUsage, func(e *events.Event) {
		if d, ok := e.Data.(*events.ProviderCallUsageData); ok {
			handler(ProviderUsage{CallID: d.CallID, Model: d.Model, InputTokens: d.InputTokens,
				OutputTokens: d.OutputTokens, CachedTokens: d.CachedTokens, Cost: d.Cost})
		}
	})
}

// PipelineHandler is called when a pipeline completes.
type PipelineHandler func(totalCost float64, inputTokens, outputTokens int)

// OnPipelineComplete subscribes to pipeline completion events.
//
// Use this for aggregate metrics:
//
//	hooks.OnPipelineComplete(conv, func(cost float64, in, out int) {
//	    metrics.RecordCost(cost)
//	    metrics.RecordTokens(in + out)
//	})
func OnPipelineComplete(source EventSource, handler PipelineHandler) {
	On(source, events.EventPipelineCompleted, func(e *events.Event) {
		if data, ok := e.Data.(*events.PipelineCompletedData); ok {
			handler(data.TotalCost, data.InputTokens, data.OutputTokens)
		}
	})
}
