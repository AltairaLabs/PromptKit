// Package openai provides OpenAI Realtime API streaming support.
package openai

import (
	"context"
	"errors"
	"fmt"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// Ensure RealtimeSession implements ToolResponseSupport and StreamToolUpdater.
var (
	_ providers.ToolResponseSupport  = (*RealtimeSession)(nil)
	_ providers.StreamToolUpdater    = (*RealtimeSession)(nil)
	_ providers.StreamSessionUpdater = (*RealtimeSession)(nil)
)

// sessionToolsUpdate is a session.update that changes only the session's
// tools and tool_choice. Neither is omitted: an empty tools array clears
// them, and tool_choice is always set because the server merges the update.
type sessionToolsUpdate struct {
	ClientEvent
	Session sessionToolsConfig `json:"session"`
}

// sessionToolsConfig is the session part of sessionToolsUpdate.
type sessionToolsConfig struct {
	Type       string            `json:"type"`
	Tools      []RealtimeToolDef `json:"tools"`
	ToolChoice interface{}       `json:"tool_choice,omitempty"`
	// Instructions, when set, replace the session's instructions in the same
	// update (UpdateSession).
	Instructions string `json:"instructions,omitempty"`
}

// UpdateTools replaces the live session's tools with a session.update, keeping
// the session's tool_choice where it still applies (see realtimeToolChoice)
// and resetting it to "auto" where it does not.
// A nil error means the update was sent: the server reports a rejection
// later, as an error on the response stream. A done ctx sends nothing.
// Implements providers.StreamToolUpdater.
func (s *RealtimeSession) UpdateTools(ctx context.Context, tools []providers.StreamingToolDefinition) error {
	return s.updateSessionTools(ctx, tools, "")
}

// UpdateSession replaces the live session's tools and instructions with one
// session.update, so the model's next reply has both. Tool choice is kept or
// reset as UpdateTools keeps it. An empty Instructions leaves the session's.
// Implements providers.StreamSessionUpdater.
func (s *RealtimeSession) UpdateSession(ctx context.Context, update providers.StreamSessionUpdate) error {
	return s.updateSessionTools(ctx, update.Tools, update.Instructions)
}

// updateSessionTools sends the session.update UpdateTools and UpdateSession
// send: tools, tool_choice, and instructions when set.
func (s *RealtimeSession) updateSessionTools(
	ctx context.Context, tools []providers.StreamingToolDefinition, instructions string,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New(errSessionClosed)
	}
	choice := s.config.ToolChoice
	s.mu.Unlock()

	defs := realtimeToolDefs(tools)
	toolChoice := realtimeToolChoice(choice, defs)
	if toolChoice == nil {
		// The server merges a partial session.update, so an omitted tool_choice
		// would keep the session's current one — a "required" or a function
		// the new tools no longer satisfy. Reset it to the default instead.
		toolChoice = toolChoiceAuto
	}
	event := sessionToolsUpdate{
		ClientEvent: ClientEvent{EventID: s.nextEventID(), Type: realtimeEventSessionUpdate},
		Session: sessionToolsConfig{
			Type:         sessionTypeRealtime,
			Tools:        defs,
			ToolChoice:   toolChoice,
			Instructions: instructions,
		},
	}
	if err := s.ws.Send(event); err != nil {
		return fmt.Errorf("failed to update session tools: %w", err)
	}
	// The session's config follows what it was sent, so Config() rebuilds
	// the session as it is now.
	s.mu.Lock()
	s.config.Tools = realtimeToolDefinitions(tools)
	if instructions != "" {
		s.config.Instructions = instructions
	}
	s.mu.Unlock()
	return nil
}

// realtimeToolDefinitions converts tools to the session config's form.
func realtimeToolDefinitions(tools []providers.StreamingToolDefinition) []RealtimeToolDefinition {
	if len(tools) == 0 {
		return nil
	}
	out := make([]RealtimeToolDefinition, len(tools))
	for i, tool := range tools {
		out[i] = RealtimeToolDefinition{
			Type: typeFunction, Name: tool.Name, Description: tool.Description, Parameters: tool.Parameters,
		}
	}
	return out
}

// SendToolResponse sends the result of a tool execution back to the model.
func (s *RealtimeSession) SendToolResponse(ctx context.Context, toolCallID, result string) error {
	return s.SendToolResponses(ctx, []providers.ToolResponse{{ToolCallID: toolCallID, Result: result}})
}

// SendToolResponses sends a round of tool results (one, or several for
// parallel tool calls): a function_call_output per result, then a user
// message carrying each result's media (realtime_tool_media.go), then one
// response.create to continue the conversation.
func (s *RealtimeSession) SendToolResponses(ctx context.Context, responses []providers.ToolResponse) error {
	if err := s.addToolRound(ctx, responses); err != nil {
		return err
	}
	// The reply to the results is a new turn once it is requested: no pending
	// cancel applies to it.
	return s.requestResponse(ResponseCreateEvent{
		ClientEvent: ClientEvent{EventID: s.nextEventID(), Type: realtimeEventResponseCreate},
	})
}

// SendToolResponsesWithoutReply adds a round of tool results to the
// conversation as SendToolResponses does, with no response.create: the model
// replies next to the caller's next input (providers.SilentToolResponder).
func (s *RealtimeSession) SendToolResponsesWithoutReply(ctx context.Context, responses []providers.ToolResponse) error {
	return s.addToolRound(ctx, responses)
}

// addToolRound sends a round's function_call_output items, then its media.
func (s *RealtimeSession) addToolRound(ctx context.Context, responses []providers.ToolResponse) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New(errSessionClosed)
	}
	s.mu.Unlock()

	round := s.buildToolRound(ctx, responses)
	for i := range round.outputs {
		if err := s.createItem(round.outputs[i]); err != nil {
			return fmt.Errorf("failed to send tool response for %s: %w", round.outputs[i].CallID, err)
		}
	}
	for i := range round.media {
		if err := s.createItem(round.media[i]); err != nil {
			return fmt.Errorf("failed to send tool result media: %w", err)
		}
	}
	return nil
}

var _ providers.SilentToolResponder = (*RealtimeSession)(nil)

// createItem sends a conversation.item.create for item.
func (s *RealtimeSession) createItem(item ConversationItem) error {
	return s.ws.Send(ConversationItemCreateEvent{
		ClientEvent: ClientEvent{EventID: s.nextEventID(), Type: realtimeEventItemCreate},
		Item:        item,
	})
}
