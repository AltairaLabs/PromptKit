// Package a2aserver provides a standalone A2A-protocol HTTP server that can be
// backed by any conversation implementation satisfying the interfaces defined
// here. It imports only runtime/ and has no dependency on sdk/.
//
// The server speaks A2A 1.0 and 0.3 over one JSON-RPC endpoint, POST /a2a, and
// answers each request in the protocol version it asked for. It also serves the
// agent card at /.well-known/agent-card.json (and the legacy
// /.well-known/agent.json) and the liveness and readiness probes /healthz and
// /readyz.
//
// There are two ways to supply the agent. NewServer takes a ConversationOpener
// and owns the conversations: it opens one per context ID, caches it, and
// expires it when idle. NewServerFor does the same with an opener that is
// given the request opening the context, so the conversation can act for
// the caller the host's authentication identified. NewStatelessServer takes a MessageHandler and keeps no
// conversations, so the embedder decides what a conversation is. In both modes
// the server runs the task state machine, stores tasks in a TaskStore, and
// streams updates over SSE. The server does not support push notifications.
package a2aserver

import (
	"context"
	"net/http"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// SendResult is what the server needs from a completed conversation turn.
type SendResult interface {
	// HasPendingTools reports whether there are tools awaiting approval
	// (HITL or client-side). When true the task transitions to input_required.
	HasPendingTools() bool

	// HasPendingClientTools reports whether there are client-side tools
	// awaiting fulfillment by the caller.
	HasPendingClientTools() bool

	// PendingClientTools returns metadata for each pending client tool.
	PendingClientTools() []PendingClientToolInfo

	// Parts returns the content parts of the response.
	Parts() []types.ContentPart

	// Text returns the text content of the response as a fallback
	// when Parts() is empty.
	Text() string
}

// OutputsResult is a SendResult that also reports the files the turn's tools
// presented to the person (types.MessageToolResult.Outputs), in the order they
// were presented. The server sends each as a task artifact of its own, after
// the reply's artifacts (see WithOutputURIResolver). A SendResult that does not
// implement it presents nothing.
type OutputsResult interface {
	SendResult
	// Outputs returns the files presented during the turn, in order.
	Outputs() []types.PresentedOutput
}

// PendingClientToolInfo describes a client-side tool call awaiting fulfillment.
type PendingClientToolInfo struct {
	CallID     string         `json:"call_id"`
	ToolName   string         `json:"tool_name"`
	Args       map[string]any `json:"args,omitempty"`
	ConsentMsg string         `json:"consent_message,omitempty"`
}

// EventKind discriminates the payload of a StreamEvent.
type EventKind int

const (
	// EventText indicates the event contains text content.
	EventText EventKind = iota

	// EventToolCall indicates a tool call (suppressed by the server).
	EventToolCall

	// EventMedia indicates the event contains media content.
	EventMedia

	// EventDone indicates the stream is complete.
	EventDone

	// EventClientTool indicates a client tool request awaiting fulfillment.
	EventClientTool

	// EventPending indicates the turn is paused on something the server cannot
	// see, most often a human approving a tool call. Text carries the reason.
	// The task moves to input-required instead of completed. A handler that
	// never pauses never emits it.
	EventPending

	// EventOutput indicates a tool presented a file to the person (Output),
	// such as a chart or report produced in a sandbox. The server sends it to
	// the caller as an artifact of its own (see WithOutputURIResolver).
	EventOutput

	// EventAuthRequired ends the turn waiting for the caller to supply
	// credentials, such as after signing the user in. AuthRequired carries the
	// status message. The task moves to auth-required instead of completed.
	// What the turn sent before it is kept in the task's history as an agent
	// message, not stored as the task's result (a TaskStore that is not a
	// TaskHistoryStore keeps no history, so there it is dropped). The caller resumes with a
	// message on the same task, which reaches the handler as any other.
	//
	// EventClientTool ends a turn too, so of the two the one sent first
	// decides the task's state. After an EventPending, EventAuthRequired
	// decides it.
	EventAuthRequired
)

// AuthRequiredInfo is the status message of a task waiting for credentials
// (EventAuthRequired).
type AuthRequiredInfo struct {
	// Text is the reason, for a person to read. It is sent as a text part.
	Text string
	// Data is what the client needs to obtain the credentials, such as the
	// scheme, issuer and scopes. It is sent as a data part.
	Data map[string]any
}

// StreamEvent is a single event on a streaming channel.
type StreamEvent struct {
	// Kind says which of the other fields applies.
	Kind EventKind
	// Text is the content of an EventText event, or the reason of an
	// EventPending event.
	Text string
	// ReplacesText marks an EventText whose Text replaces all the text the
	// turn streamed before it (an output guardrail cut the reply). The server
	// restarts the text artifact with it: the update goes out with append
	// false, so a client replaces the artifact's text, and the task keeps
	// only Text.
	ReplacesText bool
	// Media is the content of an EventMedia event.
	Media *types.MediaContent
	// ClientTool describes the request of an EventClientTool event.
	ClientTool *PendingClientToolInfo
	// Output is the file of an EventOutput event: a reference the host
	// resolves, never the file's bytes.
	Output *types.PresentedOutput
	// AuthRequired is the status message of an EventAuthRequired event. Nil
	// sends the state with no message.
	AuthRequired *AuthRequiredInfo
	// Error, when non-nil, ends the turn and fails the task.
	Error error
}

// Conversation is the non-streaming conversation interface the server uses.
type Conversation interface {
	// Send delivers a message and returns the completed turn. The message is the
	// result of a2a.MessageToMessage, a *types.Message.
	Send(ctx context.Context, message any) (SendResult, error)
	// Close releases the conversation. The server calls it on eviction and on
	// Shutdown.
	Close() error
}

// CompletableConversation is a Conversation the server can end rather than
// release. With WithCompleteOnEviction, the server calls Complete instead
// of Close when it evicts an idle conversation that implements it. An SDK
// conversation's Complete runs its on_conversation_complete evals.
type CompletableConversation interface {
	Conversation
	// Complete ends the conversation and releases it, as Close does.
	Complete() error
}

// StreamingConversation extends Conversation with streaming support. A
// conversation that does not implement it is streamed from its Send result.
type StreamingConversation interface {
	Conversation
	// Stream delivers a message and returns the events of the turn. The channel
	// is closed when the turn ends.
	Stream(ctx context.Context, message any) <-chan StreamEvent
}

// ResumableConversation extends Conversation with the ability to submit
// client-side tool results and resume pipeline execution.
type ResumableConversation interface {
	Conversation
	// SendToolResult supplies the result of the client tool call callID.
	SendToolResult(callID string, result any) error
	// RejectClientTool records that the caller declined the client tool call
	// callID, with the caller's reason.
	RejectClientTool(callID string, reason string)
	// Resume continues the turn once the pending tool calls are resolved and
	// returns the completed turn.
	Resume(ctx context.Context) (SendResult, error)
	// ResumeStream is Resume for a streamed turn.
	ResumeStream(ctx context.Context) <-chan StreamEvent
}

// PausedConversation is a ResumableConversation whose turn can pause on something
// no caller can supply, such as work its host has queued. When a message without
// tool results continues the task that waits (it carries the task's ID), the server
// asks whether to go on with the paused turn. A message that starts a new task
// always starts a new turn.
type PausedConversation interface {
	ResumableConversation
	// ResumesOnMessage reports whether such a message is to Resume the paused
	// turn. The message's own content is then only kept in the task's history.
	ResumesOnMessage(ctx context.Context) bool
}

// pausedTurn returns conv when a message for target is to go on with its paused
// turn, and nil when it starts a turn.
func pausedTurn(ctx context.Context, conv Conversation, target *turnTarget) ResumableConversation {
	if paused, ok := conv.(PausedConversation); ok && target.existing && paused.ResumesOnMessage(ctx) {
		return paused
	}
	return nil
}

// AdmittingConversation is a Conversation that can refuse a caller's message
// or client tool result before a turn starts: one over its size limit, say
// (the SDK's WithMaxMessageSize). The server asks it before the task records
// the message, so a refused message is not stored in the task's history and
// none of its tool results is submitted; the task fails with the refusal's
// text, as it fails a turn that returns an error.
type AdmittingConversation interface {
	Conversation
	// AdmitMessage returns an error when the conversation would refuse msg,
	// the caller's message as a2a.MessageToMessage converts it.
	AdmitMessage(msg *types.Message) error
	// AdmitToolResult returns an error when the conversation would refuse
	// result as the result of the client tool call callID. For a call the
	// caller declined, result is the reason it gave, which the model is
	// given in the result's place.
	AdmitToolResult(callID string, result any) error
}

// ConversationOpener creates or retrieves a conversation for a given context ID.
// NewServer calls it once per context ID and caches the result.
type ConversationOpener func(contextID string) (Conversation, error)

// RequestConversationOpener is ConversationOpener given the HTTP request that
// opens the context. The A2A protocol carries no caller identity of its own:
// the host's authentication puts it on the request (its context or headers),
// so this is where a host reads who the conversation acts for. NewServerFor
// calls it once per context ID, with the request whose message first names
// that context, and caches the result.
type RequestConversationOpener func(r *http.Request, contextID string) (Conversation, error)
