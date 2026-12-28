package sdk

import (
	"context"
	"encoding/base64"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	a2aserver "github.com/AltairaLabs/PromptKit/server/a2a/v2"
)

// responseAdapter wraps *Response to satisfy a2aserver.SendResult.
type responseAdapter struct{ r *Response }

// HasPendingTools implements a2aserver.SendResult.
// Returns true when HITL tools or client-side tools are pending.
func (a *responseAdapter) HasPendingTools() bool {
	return len(a.r.PendingTools()) > 0 || a.r.HasPendingClientTools() || len(a.r.PendingSteps()) > 0
}

// HasPendingClientTools implements a2aserver.SendResult.
func (a *responseAdapter) HasPendingClientTools() bool {
	return a.r.HasPendingClientTools()
}

// PendingClientTools implements a2aserver.SendResult.
func (a *responseAdapter) PendingClientTools() []a2aserver.PendingClientToolInfo {
	sdkTools := a.r.ClientTools()
	if len(sdkTools) == 0 {
		return nil
	}
	out := make([]a2aserver.PendingClientToolInfo, len(sdkTools))
	for i, t := range sdkTools {
		out[i] = a2aserver.PendingClientToolInfo{
			CallID:     t.CallID,
			ToolName:   t.ToolName,
			Args:       t.Args,
			ConsentMsg: t.ConsentMsg,
		}
	}
	return out
}

// Parts implements a2aserver.SendResult.
func (a *responseAdapter) Parts() []types.ContentPart { return a.r.Parts() }

// Text implements a2aserver.SendResult.
func (a *responseAdapter) Text() string { return a.r.Text() }

// Outputs implements a2aserver.OutputsResult: the files the turn's tools
// presented ([Response.Outputs]), which the server sends as artifacts.
func (a *responseAdapter) Outputs() []types.PresentedOutput { return a.r.Outputs() }

var _ a2aserver.OutputsResult = (*responseAdapter)(nil)

// conversationBackend is the subset of *Conversation that convAdapter needs.
// This enables unit testing without a fully initialized Conversation.
type conversationBackend interface {
	Send(ctx context.Context, message any, opts ...SendOption) (*Response, error)
	Close() error
	Complete() error
	SendToolResult(ctx context.Context, callID string, result any) error
	RejectClientTool(ctx context.Context, callID, reason string)
	Resume(ctx context.Context) (*Response, error)
	ResumeStream(ctx context.Context) <-chan StreamChunk
	Stream(ctx context.Context, message any, opts ...SendOption) <-chan StreamChunk
}

// convAdapter wraps a conversationBackend to satisfy a2aserver.Conversation.
// It also implements a2aserver.ResumableConversation for client tool support,
// and a2aserver.CompletableConversation so the server can end it.
type convAdapter struct{ c conversationBackend }

// stepWaiter is the part of *Conversation that tells a message for a new turn
// from one that asks after a turn whose steps the host has not finished.
type stepWaiter interface {
	waitsOnStepsOnly(ctx context.Context) bool
}

// goesOn reports whether a message is to go on with the paused composition rather
// than abandon it: it waits on the host's steps alone, so there is nothing a client
// could answer.
func (a *convAdapter) goesOn(ctx context.Context) bool {
	w, ok := a.c.(stepWaiter)
	return ok && w.waitsOnStepsOnly(ctx)
}

// Send implements a2aserver.Conversation. While a composition waits on steps its
// host has not finished, a message goes on with it ([Conversation.Resume]).
func (a *convAdapter) Send(ctx context.Context, message any) (a2aserver.SendResult, error) {
	if a.goesOn(ctx) {
		return a.Resume(ctx)
	}
	resp, err := a.c.Send(ctx, message)
	if err != nil {
		return nil, err
	}
	return &responseAdapter{r: resp}, nil
}

// Close implements a2aserver.Conversation.
func (a *convAdapter) Close() error { return a.c.Close() }

// Complete implements a2aserver.CompletableConversation: it ends the
// conversation, running its on_conversation_complete evals ([Conversation.Complete]).
func (a *convAdapter) Complete() error { return a.c.Complete() }

// SendToolResult implements a2aserver.ResumableConversation.
func (a *convAdapter) SendToolResult(callID string, result any) error {
	return a.c.SendToolResult(context.Background(), callID, result)
}

// admitter is the part of *Conversation that answers the server's
// admission questions (a2aserver.AdmittingConversation).
type admitter interface {
	admitMessage(msg *types.Message) error
	admitToolResult(callID string, result any) error
}

// AdmitMessage implements a2aserver.AdmittingConversation: it refuses a
// message Send would refuse for its size (WithMaxMessageSize), before the
// server stores it in the task's history.
func (a *convAdapter) AdmitMessage(msg *types.Message) error {
	if ad, ok := a.c.(admitter); ok {
		return ad.admitMessage(msg)
	}
	return nil
}

// AdmitToolResult implements a2aserver.AdmittingConversation: it refuses a
// client tool result SendToolResult would refuse for its size
// (WithMaxMessageSize), before the server stores the message carrying it.
func (a *convAdapter) AdmitToolResult(callID string, result any) error {
	if ad, ok := a.c.(admitter); ok {
		return ad.admitToolResult(callID, result)
	}
	return nil
}

var _ a2aserver.AdmittingConversation = (*convAdapter)(nil)

// RejectClientTool implements a2aserver.ResumableConversation.
func (a *convAdapter) RejectClientTool(callID, reason string) {
	a.c.RejectClientTool(context.Background(), callID, reason)
}

// Resume implements a2aserver.ResumableConversation.
func (a *convAdapter) Resume(ctx context.Context) (a2aserver.SendResult, error) {
	resp, err := a.c.Resume(ctx)
	if err != nil {
		return nil, err
	}
	return &responseAdapter{r: resp}, nil
}

// ResumeStream implements a2aserver.ResumableConversation.
func (a *convAdapter) ResumeStream(ctx context.Context) <-chan a2aserver.StreamEvent {
	chunks := a.c.ResumeStream(ctx)
	out := make(chan a2aserver.StreamEvent)
	go func() {
		defer close(out)
		forwardChunks(chunks, out)
	}()
	return out
}

// streamConvAdapter extends convAdapter with streaming support.
type streamConvAdapter struct{ convAdapter }

// Stream implements a2aserver.StreamingConversation. Like Send, it goes on with a
// composition that waits on its host's steps.
func (a *streamConvAdapter) Stream(ctx context.Context, message any) <-chan a2aserver.StreamEvent {
	if a.goesOn(ctx) {
		return a.ResumeStream(ctx)
	}
	chunks := a.c.Stream(ctx, message)
	out := make(chan a2aserver.StreamEvent, cap(chunks))
	go func() {
		defer close(out)
		forwardChunks(chunks, out)
	}()
	return out
}

// forwardChunks sends each chunk to out as a server StreamEvent. A turn that
// ends with calls held for approval (Response.PendingTools) is paused, not
// done: an EventPending goes before its EventDone, so the task becomes
// input-required, as it does on the SendMessage path.
//
// A round that ended the turn sends no ChunkOutputPresented, so the outputs
// the response lists past those already forwarded go out before the turn's
// end: every output reaches the caller once, as on the SendMessage path.
//
// So does the text of a reply that was not streamed, as a composition's is not.
func forwardChunks(chunks <-chan StreamChunk, out chan<- a2aserver.StreamEvent) {
	sent, streamed := 0, false
	for chunk := range chunks {
		if (chunk.Type == ChunkReasoning || chunk.Type == ChunkProviderCallEnd) && chunk.Error == nil {
			continue // reasoning and provider call ends are not part of an A2A agent's reply
		}
		if chunk.Type == ChunkOutputPresented && chunk.Output != nil {
			sent++
		}
		streamed = streamed || chunk.Type == ChunkText
		if chunk.Type == ChunkDone && chunk.Error == nil && chunk.Message != nil {
			sent = forwardUnstreamed(chunk.Message, sent, streamed, out)
		}
		out <- chunkToEvent(chunk)
	}
}

// forwardUnstreamed sends what a turn that ended with resp has not streamed: its
// text, unless some was, the outputs after the first sent, and that it is paused,
// when it is. It returns how many outputs are sent in all.
func forwardUnstreamed(resp *Response, sent int, streamed bool, out chan<- a2aserver.StreamEvent) int {
	if text := resp.Text(); text != "" && !streamed {
		out <- a2aserver.StreamEvent{Kind: a2aserver.EventText, Text: text}
	}
	sent = forwardUnstreamedOutputs(resp, sent, out)
	if len(resp.PendingTools()) > 0 || len(resp.PendingSteps()) > 0 {
		out <- a2aserver.StreamEvent{Kind: a2aserver.EventPending}
	}
	return sent
}

// forwardUnstreamedOutputs sends the outputs resp lists after the first sent,
// which the stream already forwarded, and returns how many are sent in all.
func forwardUnstreamedOutputs(resp *Response, sent int, out chan<- a2aserver.StreamEvent) int {
	outputs := resp.Outputs()
	for i := sent; i < len(outputs); i++ {
		output := outputs[i]
		out <- a2aserver.StreamEvent{Kind: a2aserver.EventOutput, Output: &output}
	}
	return max(sent, len(outputs))
}

// chunkToEvent converts an SDK StreamChunk to a server StreamEvent.
func chunkToEvent(c StreamChunk) a2aserver.StreamEvent {
	if c.Error != nil {
		return a2aserver.StreamEvent{Error: c.Error}
	}
	switch c.Type {
	case ChunkText:
		return a2aserver.StreamEvent{Kind: a2aserver.EventText, Text: c.Text, ReplacesText: c.ReplacesText}
	case ChunkMedia:
		if c.Media == nil {
			return a2aserver.StreamEvent{Kind: a2aserver.EventMedia}
		}
		b64 := base64.StdEncoding.EncodeToString(c.Media.Data)
		return a2aserver.StreamEvent{
			Kind: a2aserver.EventMedia,
			Media: &types.MediaContent{
				Data:     &b64,
				MIMEType: c.Media.MIMEType,
			},
		}
	case ChunkOutputPresented:
		if c.Output == nil {
			return a2aserver.StreamEvent{}
		}
		out := *c.Output
		return a2aserver.StreamEvent{Kind: a2aserver.EventOutput, Output: &out}
	case ChunkToolCall, ChunkToolResult:
		// Suppressed by the server (agent opacity), as a tool call is.
		return a2aserver.StreamEvent{Kind: a2aserver.EventToolCall}
	case ChunkClientTool:
		if c.ClientTool == nil {
			return a2aserver.StreamEvent{Kind: a2aserver.EventClientTool}
		}
		return a2aserver.StreamEvent{
			Kind: a2aserver.EventClientTool,
			ClientTool: &a2aserver.PendingClientToolInfo{
				CallID:     c.ClientTool.CallID,
				ToolName:   c.ClientTool.ToolName,
				Args:       c.ClientTool.Args,
				ConsentMsg: c.ClientTool.ConsentMsg,
			},
		}
	case ChunkDone:
		return a2aserver.StreamEvent{Kind: a2aserver.EventDone}
	case ChunkReasoning, ChunkProviderCallEnd:
		// Not part of the reply: forwardChunks drops it before it gets here.
		return a2aserver.StreamEvent{}
	default:
		return a2aserver.StreamEvent{}
	}
}
