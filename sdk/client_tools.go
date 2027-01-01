package sdk

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

const errSerializeClientToolResult = "failed to serialize client tool result: %w"

// ClientToolRequest contains information about a client-side tool invocation.
// It is passed to handlers registered via [Conversation.OnClientTool].
type ClientToolRequest struct {
	// ToolName is the tool's name as defined in the pack.
	ToolName string

	// CallID is the provider-assigned ID for this particular invocation.
	CallID string

	// Args contains the parsed arguments from the LLM.
	Args map[string]any

	// ConsentMsg is the human-readable consent message from the tool
	// descriptor's ClientConfig.Consent.Message. Empty when no consent is configured.
	ConsentMsg string

	// Categories are the semantic consent categories (e.g., ["location"]).
	Categories []string

	// Descriptor provides the full tool descriptor for advanced use cases.
	Descriptor *tools.ToolDescriptor

	// Caller is who the conversation acts for ([WithCaller]); the zero Caller
	// when none was set.
	Caller types.Caller
}

// ClientToolHandler is a function that fulfills a client-side tool call.
// It receives a context (carrying the tool timeout from ClientConfig.TimeoutMs)
// and a [ClientToolRequest] with the invocation details.
//
// The return value should be JSON-serializable and will be sent back to the
// LLM as the tool result. A handler presents files to the person by returning
// a [PresentedResult].
type ClientToolHandler func(ctx context.Context, req ClientToolRequest) (any, error)

// OnClientTool binds name as a client tool served by handler.
//
// Client tools are tools that must be fulfilled on the caller's device — for
// example GPS, camera, or biometric sensors. A pack does not say how a tool
// executes; this binding is what makes name a client tool in this
// conversation, in Send, Stream and their Resume calls alike. Other
// conversations over the same pack, or the same host tool registry, are
// unaffected. A client binding takes precedence over an [Conversation.OnTool]
// handler for the same name.
//
// The handler is invoked synchronously when the LLM calls the tool. A nil
// handler defers the call to the caller instead; see
// [Conversation.DeferClientTool].
//
// Example:
//
//	conv.OnClientTool("get_location", func(ctx context.Context, req sdk.ClientToolRequest) (any, error) {
//	    coords, err := deviceGPS(ctx, req.Args["accuracy"].(string))
//	    if err != nil {
//	        return nil, err
//	    }
//	    return map[string]any{"lat": coords.Lat, "lng": coords.Lng}, nil
//	})
func (c *Conversation) OnClientTool(name string, handler ClientToolHandler) {
	c.clientHandlersMu.Lock()
	defer c.clientHandlersMu.Unlock()
	if c.clientHandlers == nil {
		c.clientHandlers = make(map[string]ClientToolHandler)
	}
	c.clientHandlers[name] = handler
}

// OnClientTools binds several client tools at once, as [Conversation.OnClientTool]
// does for one.
//
//	conv.OnClientTools(map[string]sdk.ClientToolHandler{
//	    "get_location": locationHandler,
//	    "read_contacts": contactsHandler,
//	})
func (c *Conversation) OnClientTools(handlers map[string]ClientToolHandler) {
	c.clientHandlersMu.Lock()
	defer c.clientHandlersMu.Unlock()
	if c.clientHandlers == nil {
		c.clientHandlers = make(map[string]ClientToolHandler)
	}
	for name, handler := range handlers {
		c.clientHandlers[name] = handler
	}
}

// DeferClientTool makes name a client tool that the caller fulfills after the
// turn suspends, rather than through a handler.
//
// When the LLM calls the tool, Send returns a [Response] whose
// [Response.ClientTools] lists the call (Stream emits a [ChunkClientTool]
// chunk). Answer it with [Conversation.SendToolResult],
// [Conversation.RejectClientTool] or [Conversation.FailClientTool], then call
// [Conversation.Resume] (or [Conversation.ResumeStream]).
//
//	conv.DeferClientTool("get_location")
//	resp, _ := conv.Send(ctx, "Where am I?")
//	for _, call := range resp.ClientTools() {
//	    conv.SendToolResult(ctx, call.CallID, coordsFromDevice())
//	}
//	resp, _ = conv.Resume(ctx)
//
// It is the same binding as OnClientTool(name, nil).
func (c *Conversation) DeferClientTool(name string) {
	c.OnClientTool(name, nil)
}

// clientExecutor dispatches client-mode tool calls to registered
// ClientToolHandler functions. It implements tools.Executor.
type clientExecutor struct {
	handlers   map[string]ClientToolHandler
	handlersMu *clientHandlersMuAccessor
}

// clientHandlersMuAccessor provides read access to the conversation's
// client handlers under its mutex. This avoids exposing the full
// Conversation to the executor.
type clientHandlersMuAccessor struct {
	conv *Conversation
}

// getHandler returns the binding for name: ok reports whether name is bound
// as a client tool at all, and a nil handler is a deferred binding.
func (a *clientHandlersMuAccessor) getHandler(name string) (ClientToolHandler, bool) {
	a.conv.clientHandlersMu.RLock()
	defer a.conv.clientHandlersMu.RUnlock()
	h, ok := a.conv.clientHandlers[name]
	return h, ok
}

// binding resolves the client binding for name: the conversation's live
// bindings first, then the build-time snapshot. Live comes first so a binding
// made after the pipeline was built (OnClientTool after Open) is seen, and a
// later re-binding of the same name wins over the snapshot. bound reports
// whether name is a client tool; a nil handler means it is deferred.
func (e *clientExecutor) binding(name string) (handler ClientToolHandler, bound bool) {
	if e.handlersMu != nil {
		if h, ok := e.handlersMu.getHandler(name); ok {
			return h, true
		}
	}
	h, ok := e.handlers[name]
	return h, ok
}

// isBound reports whether the host bound name as a client tool, with or
// without a handler.
func (e *clientExecutor) isBound(name string) bool {
	_, bound := e.binding(name)
	return bound
}

// lookupClientHandler resolves the handler that fulfills name synchronously.
// It reports false for an unbound name and for a deferred binding.
func (e *clientExecutor) lookupClientHandler(name string) (ClientToolHandler, bool) {
	h, _ := e.binding(name)
	return h, h != nil
}

// asClientTool returns a copy of d routed as a client tool. A pack tool's
// descriptor says "local" (its mode is a hosting concern, not a pack field);
// the conversation's client binding is what makes it a client tool, so the
// handler sees it as one. The registry's descriptor, which other
// conversations may share, is left untouched.
func asClientTool(d *tools.ToolDescriptor) *tools.ToolDescriptor {
	if d == nil || d.Mode == toolModeClient {
		return d
	}
	cp := *d
	cp.Mode = toolModeClient
	return &cp
}

// toolModeClient is the execution mode of a client tool.
const toolModeClient = "client"

// Name returns "client" to match mode: "client" tools.
func (e *clientExecutor) Name() string {
	return "client"
}

// Execute dispatches to the registered ClientToolHandler for the tool.
// Returns an error if no handler is registered (sync fallback path).
func (e *clientExecutor) Execute(
	ctx context.Context, descriptor *tools.ToolDescriptor, args json.RawMessage,
) (json.RawMessage, error) {
	result, _, err := e.ExecuteCall(ctx, descriptor, tools.ToolCall{Name: descriptor.Name, Args: args})
	return result, err
}

// ExecuteCall is Execute for the whole call: the handler's request carries the
// call's ID and caller.
func (e *clientExecutor) ExecuteCall(
	ctx context.Context, descriptor *tools.ToolDescriptor, call tools.ToolCall,
) (json.RawMessage, []types.ContentPart, error) {
	argsMap, err := parseClientToolArgs(call.Args)
	if err != nil {
		return nil, nil, err
	}

	// Snapshot first, then live via the mutex accessor.
	handler, ok := e.lookupClientHandler(descriptor.Name)
	if !ok {
		return nil, nil, markSentinel(
			fmt.Errorf("no client handler registered for tool: %s", descriptor.Name), ErrToolNotRegistered)
	}

	result, err := e.executeHandler(ctx, handler, newClientToolRequest(ctx, descriptor, call, argsMap))
	return result, nil, err
}

// ExecuteAsync checks for a registered handler. If one exists it executes
// synchronously and returns ToolStatusComplete. If no handler is registered
// the tool is deferred: a ToolStatusPending result is returned so the
// pipeline suspends and the caller can fulfill the tool via SendToolResult.
func (e *clientExecutor) ExecuteAsync(
	ctx context.Context, descriptor *tools.ToolDescriptor, args json.RawMessage,
) (*tools.ToolExecutionResult, error) {
	return e.ExecuteCallAsync(ctx, descriptor, tools.ToolCall{Name: descriptor.Name, Args: args})
}

// Defer defers a call to tool when the executor has no handler for it
// (tools.DeferringExecutor): it returns the pending result, decided by the
// same lookup ExecuteCallAsync makes, so a handler bound after Defer passed
// is the registry's to run and count normally.
func (e *clientExecutor) Defer(tool *tools.ToolDescriptor, call tools.ToolCall) (*tools.ToolExecutionResult, bool) {
	if _, ok := e.lookupClientHandler(tool.Name); ok {
		return nil, false
	}
	return deferredClientTool(tool, call.Args), true
}

// ExecuteCallAsync is ExecuteAsync for the whole call: a handler's request
// carries the call's ID and caller.
func (e *clientExecutor) ExecuteCallAsync(
	ctx context.Context, descriptor *tools.ToolDescriptor, call tools.ToolCall,
) (*tools.ToolExecutionResult, error) {
	argsMap, err := parseClientToolArgs(call.Args)
	if err != nil {
		return nil, err
	}

	handler, ok := e.lookupClientHandler(descriptor.Name)

	// No handler → deferred mode: return Pending
	if !ok {
		return deferredClientTool(descriptor, call.Args), nil
	}

	// Handler present → execute synchronously (with multimodal support)
	return e.executeHandlerAsync(ctx, handler, newClientToolRequest(ctx, descriptor, call, argsMap))
}

// parseClientToolArgs parses a client tool call's JSON arguments.
func parseClientToolArgs(args json.RawMessage) (map[string]any, error) {
	var argsMap map[string]any
	if err := json.Unmarshal(args, &argsMap); err != nil {
		return nil, fmt.Errorf("failed to parse client tool arguments: %w", err)
	}
	return argsMap, nil
}

// deferredClientTool is the pending result of a client tool with no handler:
// the caller fulfills it after the turn suspends.
func deferredClientTool(descriptor *tools.ToolDescriptor, args json.RawMessage) *tools.ToolExecutionResult {
	info := &tools.PendingToolInfo{
		Reason:   "client_tool_deferred",
		Message:  fmt.Sprintf("Client tool %q awaiting caller fulfillment", descriptor.Name),
		ToolName: descriptor.Name,
		Args:     args,
	}
	if descriptor.ClientConfig != nil {
		if descriptor.ClientConfig.Consent != nil {
			info.Message = descriptor.ClientConfig.Consent.Message
		}
		info.Metadata = map[string]any{
			"categories": descriptor.ClientConfig.Categories,
		}
	}
	return &tools.ToolExecutionResult{
		Status:      tools.ToolStatusPending,
		PendingInfo: info,
	}
}

// SendToolResult provides the result for a deferred client tool.
//
// callID must match one of the [PendingClientTool.CallID] values returned in
// the [Response]. result should be JSON-serializable. A client that presented
// files to the person passes a [PresentedResult]: its Result is the result,
// and its Outputs are listed by the resumed turn's [Response.Outputs]. The
// model is given the Result alone: the Outputs are metadata.
//
// After all pending tools have been resolved (via SendToolResult or
// RejectClientTool), call [Conversation.Resume] to continue the pipeline.
func (c *Conversation) SendToolResult(ctx context.Context, callID string, result any) error {
	c.mu.RLock()
	closed := c.closed
	c.mu.RUnlock()
	if closed {
		return ErrConversationClosed
	}
	if awaitErr := c.checkAwaited(ctx, callID); awaitErr != nil {
		return awaitErr
	}
	res, err := c.sizedClientAnswer(callID, result, nil, nil)
	if err != nil {
		return err
	}
	c.addResolution(res)
	return nil
}

// SendToolResultMultimodal provides a multimodal result for a deferred client tool.
//
// callID must match one of the [PendingClientTool.CallID] values returned in
// the [Response]. parts should contain one or more [types.ContentPart] values
// (text, images, audio, etc.) that will be sent directly to the LLM.
//
// After all pending tools have been resolved (via SendToolResult,
// SendToolResultMultimodal, or RejectClientTool), call [Conversation.Resume]
// to continue the pipeline.
func (c *Conversation) SendToolResultMultimodal(ctx context.Context, callID string, parts []types.ContentPart) error {
	c.mu.RLock()
	closed := c.closed
	c.mu.RUnlock()
	if closed {
		return ErrConversationClosed
	}
	if awaitErr := c.checkAwaited(ctx, callID); awaitErr != nil {
		return awaitErr
	}
	if len(parts) == 0 {
		return fmt.Errorf("parts must not be empty")
	}
	res, err := c.sizedClientAnswer(callID, nil, parts, nil)
	if err != nil {
		return err
	}
	c.addResolution(res)
	return nil
}

// RejectClientTool rejects a deferred client tool with a human-readable reason.
//
// callID must match one of the [PendingClientTool.CallID] values returned in
// the [Response]. The rejection reason is sent to the LLM as the tool result.
// Invalid UTF-8 in the reason is replaced with U+FFFD. WithMaxMessageSize
// holds the reason as it holds a result SendToolResult is given, by its JSON
// encoding; since RejectClientTool cannot refuse one, a
// reason over the limit is cut, at a character boundary, to the longest
// prefix that fits.
func (c *Conversation) RejectClientTool(_ context.Context, callID, reason string) {
	c.mu.RLock()
	closed := c.closed
	c.mu.RUnlock()
	if closed {
		return
	}
	c.addResolution(&sdktools.ToolResolution{
		ID:              callID,
		Rejected:        true,
		RejectionReason: c.fitRejectionReason(validReason(reason)),
	})
}

// recordClientToolRejection records a rejection as RejectClientTool does,
// but refuses a reason over WithMaxMessageSize with ErrMessageTooLarge, as
// SendToolResult refuses a result, and a closed conversation with
// ErrConversationClosed. Nothing is recorded then.
func (c *Conversation) recordClientToolRejection(_ context.Context, callID, reason string) error {
	c.mu.RLock()
	closed := c.closed
	c.mu.RUnlock()
	if closed {
		return ErrConversationClosed
	}
	reason = validReason(reason)
	if err := c.admitRejection(callID, reason); err != nil {
		return err
	}
	c.addResolution(&sdktools.ToolResolution{ID: callID, Rejected: true, RejectionReason: reason})
	return nil
}

// fitRejectionReason cuts reason, at a character boundary, to the longest
// prefix admitRejection takes: one whose JSON encoding fits the
// conversation's message size limit. A reason that fits is returned as is.
// The encoding of a prefix cut at a character boundary grows with the cut,
// so the cut is found by binary search.
func (c *Conversation) fitRejectionReason(reason string) string {
	limit := c.maxMessageSize()
	if rejectionSize(reason) <= limit {
		return reason
	}
	// The first cut that does not fit, less one, is the last that does.
	over := sort.Search(len(reason), func(n int) bool {
		return rejectionSize(reason[:runeBoundary(reason, n)]) > limit
	})
	if over == 0 {
		return "" // not even the empty reason's quotes fit
	}
	return reason[:runeBoundary(reason, over-1)]
}

// runeBoundary moves n, an index into reason, back to the start of the
// character reason[n] is in, so reason[:n] does not end in part of one.
func runeBoundary(reason string, n int) int {
	for n > 0 && !utf8.RuneStart(reason[n]) {
		n--
	}
	return n
}

// validReason replaces each run of invalid UTF-8 in reason with U+FFFD, so
// the reason the model is given, and the size it is measured by, do not
// depend on how the Go release encodes invalid UTF-8 as JSON (Go 1.26
// writes \ufffd for each invalid byte, Go 1.27 the character itself).
func validReason(reason string) string {
	return strings.ToValidUTF8(reason, "\uFFFD")
}

// Resume continues pipeline execution after all deferred client tools have
// been resolved via [Conversation.SendToolResult] or [Conversation.RejectClientTool].
//
// The resolved tool results are injected as tool-result messages and a new
// LLM round is triggered. The returned Response contains the assistant's reply.
// A result for a call the history already answers, or a second result for the
// same call, is dropped: each call is answered once. So is a result for a
// call the suspended turn did not make. Results stored for a suspended turn
// are discarded when Send or Stream starts a new turn instead of resuming it.
//
// A composition paused on steps of its host's executor ([Response.PendingSteps])
// is resumed without any results: the executor is asked what has become of them.
//
// A client's result reaches the model as the JSON the client sent, unformatted
// and not truncated: the stored result is also what an AG-UI consumer is shown
// as TOOL_CALL_RESULT when the history is replayed. It is passed through the
// conversation's hooks.ToolResultRewriter hooks (a failed tool's partial
// output too), so what is stored, and replayed, is the rewritten text. This differs from [Conversation.Continue] and
// [Conversation.ContinueDuplex], which give the model an approved or answered
// result as a tool the pipeline ran would, formatted, rewritten and capped.
func (c *Conversation) Resume(ctx context.Context) (*Response, error) {
	startTime := time.Now()

	release, gateErr := c.turn.acquire(ctx, c)
	if gateErr != nil {
		return nil, gateErr
	}
	defer release()
	ctx = c.turn.mark(ctx, c)

	if err := c.validateSendState(); err != nil {
		return nil, err
	}
	history, err := c.heldHistory(ctx)
	if err != nil {
		return nil, err
	}
	waits, agentErr := c.continueAgents(ctx, history, startTime, canResumeAsIs(history))
	if waits != nil || agentErr != nil {
		return waits, agentErr
	}
	// The held turn's skills selection, for a conversation reopened on it.
	c.selectHeldTurnSkills(ctx, history)
	// The resumed round's tools: any host tool registered since Open, or
	// since the round was held (#3013).
	c.refreshTools()
	c.renderAgain()

	given, err := c.buildToolResultMessagesFrom(ctx, history)
	if err != nil {
		return nil, err
	}

	// Inject tool results into session history and re-execute
	c.startingExecution()
	result, err := c.unarySession.ResumeWithToolResults(c.withConversationState(ctx), given.messages)
	if err != nil {
		c.giveBack(given)
		return nil, fmt.Errorf("resume failed: %w", c.wrapTurnError(err))
	}

	resp := c.buildResponse(ctx, result, startTime)

	c.endTurnUnlessHeld(ctx, resp)
	return resp, nil
}

// ResumeStream is the streaming equivalent of [Conversation.Resume].
//
// It continues pipeline execution after deferred client tools have been resolved,
// returning a channel of [StreamChunk] values. The final chunk (Type == ChunkDone)
// contains the complete Response.
//
// Example:
//
//	conv.SendToolResult(ctx, "call-1", locationData)
//	for chunk := range conv.ResumeStream(ctx) {
//	    if chunk.Error != nil { break }
//	    fmt.Print(chunk.Text)
//	}
//
// As with [Conversation.Stream], drain the channel or cancel ctx: the stream
// holds the conversation's turn until it ends.
func (c *Conversation) ResumeStream(ctx context.Context) <-chan StreamChunk {
	ch := make(chan StreamChunk, streamChannelBufferSize)

	c.startOTelSession(ctx)

	go func() {
		defer close(ch)
		startTime := time.Now()

		// Every failure ends the stream through sendFinalErrorChunk, which
		// gives up on a caller that stopped reading instead of leaking this
		// goroutine, and carries a failed stream's partial reply as Stream's
		// error chunk does.
		release, gateErr := c.turn.acquire(ctx, c)
		if gateErr != nil {
			sendFinalErrorChunk(ctx, ch, StreamChunk{Error: gateErr})
			return
		}
		defer release()
		ctx = c.turn.mark(ctx, c)

		if err := c.validateSendState(); err != nil {
			sendFinalErrorChunk(ctx, ch, StreamChunk{Error: err})
			return
		}
		history, err := c.heldHistory(ctx)
		if err != nil {
			sendFinalErrorChunk(ctx, ch, StreamChunk{Error: err})
			return
		}
		given, ended := c.resumedMessages(ctx, history, startTime, ch)
		if ended {
			return
		}

		c.startingExecution()
		streamCh, err := c.unarySession.ResumeStreamWithToolResults(c.withConversationState(ctx), given.messages)
		if err != nil {
			c.giveBack(given)
			sendFinalErrorChunk(ctx, ch, StreamChunk{Error: fmt.Errorf("resume stream failed: %w", c.wrapTurnError(err))})
			return
		}

		// The resumed turn's provider calls count on from those it made
		// before it suspended.
		state := &streamState{round: turnProviderCalls(history)}
		if err := c.processAndFinalizeStreamWithState(ctx, streamCh, ch, startTime, state); err != nil {
			c.giveBack(given)
			sendFinalErrorChunk(ctx, ch, errorChunk(err))
			return
		}

		// Skip lifecycle hooks while the turn is held on a client tool or an
		// approval: Resume or Continue runs them when it completes the turn.
		if !state.waits() {
			c.endTurn(ctx)
		}
	}()

	return ch
}

// resumedMessages are the results ResumeStream goes on with. ended reports that the stream is
// over: an agent waits still, or there is nothing to go on with.
func (c *Conversation) resumedMessages(
	ctx context.Context, history []types.Message, startTime time.Time, ch chan<- StreamChunk,
) (given givenAnswers, ended bool) {
	if c.streamAgents(ctx, history, startTime, ch) {
		return given, true
	}
	c.selectHeldTurnSkills(ctx, history)
	c.refreshTools()
	c.renderAgain()
	given, err := c.buildToolResultMessagesFrom(ctx, history)
	if err != nil {
		sendFinalErrorChunk(ctx, ch, StreamChunk{Error: err})
	}
	return given, err != nil
}

// buildToolResultMessagesFrom pops all resolved tool results and builds
// tool-result messages for the conversation history it has read. Shared by
// Resume() and ResumeStream(). It also emits tool.client.resolved events for
// each resolution.
func (c *Conversation) buildToolResultMessagesFrom(
	ctx context.Context, history []types.Message,
) (given givenAnswers, err error) {
	resolutions := c.takeSettlement(history)
	if len(resolutions) == 0 {
		if canResumeAsIs(history) {
			return given, nil
		}
		return given, fmt.Errorf("no resolved tool results to resume with")
	}
	defer c.releaseTaken(resolutions)
	calls := callsIn(history)
	callNames := callNamesOf(calls)
	c.validateDeferredResults(resolutions, callNames)
	c.admitDeferredResults(resolutions, callNames)

	toolMsgs := make([]types.Message, 0, len(resolutions))
	for _, res := range resolutions {
		toolMsgs = append(toolMsgs, answerMessage(history, res, c.resumeResult(ctx, calls, res)))
	}
	first := c.givenFirst(resolutions)
	c.settled(resolutions)

	c.emitClientToolResolvedEvents(first)

	return givenAnswers{resolutions, toolMsgs}, nil
}

// givenFirst are those of resolutions that no earlier attempt was to give the model.
func (c *Conversation) givenFirst(resolutions []*sdktools.ToolResolution) []*sdktools.ToolResolution {
	c.settledMu.Lock()
	defer c.settledMu.Unlock()
	return slices.DeleteFunc(slices.Clone(resolutions), func(res *sdktools.ToolResolution) bool {
		return c.prepared[res].again
	})
}

// canResumeAsIs reports whether the turn that history ends in can go on without an answer to a
// call. It was cut short with every call answered, or it is a paused composition that waits for
// steps, whose events or host are asked again, or a step of which has timed out.
func canResumeAsIs(history []types.Message) bool {
	return cutShort(history) || pausedOnComposition(history) &&
		(len(waitingSteps(history)) > 0 || !unansweredCalls(history) || stepTimedOut(history))
}

// stepTimedOut reports whether the time of a step that the paused composition in
// history waits for has run out, so that the run goes on whatever has been answered.
func stepTimedOut(history []types.Message) bool {
	deadline := firstDeadline(history)
	return !deadline.IsZero() && !time.Now().Before(deadline)
}

// turnProviderCalls counts the provider calls the last turn in history has
// made: its assistant messages, one per call, after its user message.
func turnProviderCalls(history []types.Message) int {
	calls := 0
	for i := len(history) - 1; i >= 0 && history[i].Role != roleUser; i-- {
		if history[i].Role == roleAssistant {
			calls++
		}
	}
	return calls
}

// callNamesOf maps each call calls returns to the name of the tool it called,
// on first use only.
func callNamesOf(calls func() map[string]types.MessageToolCall) func() map[string]string {
	var names map[string]string
	return func() map[string]string {
		if names == nil {
			byID := calls()
			names = make(map[string]string, len(byID))
			for id := range byID {
				names[id] = byID[id].Name
			}
		}
		return names
	}
}

// rejectionText is what the model is told about a rejected client tool call.
// When the tool's consent config declares a decline strategy, it is the
// strategy's text (tools.ConsentDeclinedMessage, as PromptArena words it)
// followed by the caller's reason; otherwise it is "Tool rejected: <reason>".
func (c *Conversation) rejectionText(toolName, reason string) string {
	strategy := c.declineStrategy(toolName)
	if strategy == "" {
		return fmt.Sprintf("Tool rejected: %s", reason)
	}
	msg := tools.ConsentDeclinedMessage(toolName, strategy)
	if reason == "" {
		return msg
	}
	return strings.TrimSuffix(msg, ".") + ". Reason: " + reason
}

// declineStrategy is the decline strategy toolName's descriptor declares, or
// "" when it declares none or the tool is unknown.
func (c *Conversation) declineStrategy(toolName string) string {
	if toolName == "" {
		return ""
	}
	desc := c.toolDefinition(toolName)
	if desc == nil || desc.ClientConfig == nil || desc.ClientConfig.Consent == nil {
		return ""
	}
	return desc.ClientConfig.Consent.DeclineStrategy
}

// clientResultValidator checks caller-supplied client tool results. It is
// safe for concurrent use and caches compiled schemas.
var clientResultValidator = tools.NewSchemaValidator()

// validateDeferredResults checks each caller-supplied JSON result against its
// tool's output schema when the tool's client config sets validate_output. A
// result that does not match becomes a failure, so the model is told the call
// failed and why, as it is when a handler registered with OnClientTool
// returns an invalid result.
func (c *Conversation) validateDeferredResults(
	resolutions []*sdktools.ToolResolution, callNames func() map[string]string,
) {
	if c.toolRegistry == nil || c.getBaseSession() == nil {
		return
	}
	for _, res := range resolutions {
		// An approval's result was checked when it ran (checkApprovedResult):
		// only sdktools.ResolveApproved sets Arguments. One settleClientTool
		// prepared was checked then.
		if res.Rejected || res.Error != nil || len(res.Parts) > 0 || res.Arguments != nil || c.isPrepared(res) {
			continue
		}
		desc := c.toolDefinition(callNames()[res.ID])
		if desc == nil || desc.ClientConfig == nil || !desc.ClientConfig.ValidateOutput {
			continue
		}
		validated, _, err := clientResultValidator.CoerceResult(desc, res.ResultJSON)
		if err != nil {
			res.ResultJSON = nil
			res.Error = fmt.Errorf("result validation failed: %w", err)
			continue
		}
		res.ResultJSON = validated
	}
}

// admitDeferredResults admits, under the workflow's tool-call and wall-time
// limits, ToolPolicy.MaxCallsPerMinute and the tool registry's own rate
// limit, each deferred call (a client tool, or any
// call its executor left pending) whose result or failure is being used. A result over the limit is refused: the
// limit error replaces it, and the model is told the call was not executed.
// A rejection is never counted. An approval is skipped, because
// ResolveToolWithArgs admitted it (only sdktools.ResolveApproved sets
// Arguments), and so is an answer settleClientTool admitted.
func (c *Conversation) admitDeferredResults(
	resolutions []*sdktools.ToolResolution, callNames func() map[string]string,
) {
	limit := c.callRateLimit()
	for _, res := range resolutions {
		if res.Rejected || res.Arguments != nil || c.isPrepared(res) {
			continue
		}
		name := callNames()[res.ID]
		if name == "" {
			continue
		}
		if err := c.admitWorkflowAndSettled(name, limit); err != nil {
			res.Result, res.ResultJSON, res.Parts, res.Outputs, res.Error = nil, nil, nil, nil, err
		}
	}
}

// admitWorkflowAndSettled admits a deferred call's answer under the
// workflow's tool-call and wall-time limits, then as admitSettledRelease does, and
// counts it toward the workflow's tool-call limit when both admit it.
func (c *Conversation) admitWorkflowAndSettled(name string, limit int) error {
	slot, err := c.admitWorkflowAndSettledSlot(name, limit)
	if err != nil {
		return err
	}
	slot.confirm()
	return nil
}

// settledSlot is a deferred answer's admission: confirm counts it toward the
// workflow's tool-call limit; release takes back what it holds, the
// workflow's slot and the rate limits' admissions, for an answer discarded
// unused.
type settledSlot struct {
	workflow    stage.ToolCallReservation
	rateRelease func()
}

func (s settledSlot) confirm() { s.workflow.Confirm() }

func (s settledSlot) release() {
	s.workflow.Release()
	if s.rateRelease != nil {
		s.rateRelease()
	}
}

// admitWorkflowAndSettledSlot reserves a deferred call's answer a slot under
// the workflow's limits, then admits it as admitSettledRelease does. The slot is
// neither confirmed nor released: the caller settles it.
func (c *Conversation) admitWorkflowAndSettledSlot(name string, limit int) (settledSlot, error) {
	slot, err := c.reserveWorkflowToolCall()
	if err != nil {
		return settledSlot{}, err
	}
	rateRelease, err := c.admitSettledRelease(name, limit)
	if err != nil {
		slot.Release()
		return settledSlot{}, err
	}
	return settledSlot{workflow: slot, rateRelease: rateRelease}, nil
}

// admitSettledRelease admits the deferred call to tool name whose result is
// being used: under the tool registry's own rate limit
// (tools.Registry.AdmitSettled, which counts a deferred call only now) and
// under ToolPolicy.MaxCallsPerMinute (limit, when set). Neither counts a call
// the other refuses. release takes back what both limits counted, for an
// answer then discarded unused.
func (c *Conversation) admitSettledRelease(name string, limit int) (release func(), err error) {
	var windowRelease func()
	var admit func() error
	if c.callRate != nil && limit > 0 {
		admit = func() error {
			r, admitErr := c.callRate.AdmitRelease(c.ID(), name, limit)
			windowRelease = r
			return admitErr
		}
	}
	var registryRelease func()
	switch {
	case c.toolRegistry != nil:
		registryRelease, err = c.toolRegistry.AdmitSettledRelease(name, admit)
	case admit != nil:
		err = admit()
	}
	if err != nil {
		return nil, err
	}
	return func() {
		if registryRelease != nil {
			registryRelease()
		}
		if windowRelease != nil {
			windowRelease()
		}
	}, nil
}

// callsMadeByLastAssistant maps each call the last assistant message in
// history made, by call ID, to the call.
func callsMadeByLastAssistant(history []types.Message) map[string]types.MessageToolCall {
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role != roleAssistant {
			continue
		}
		calls := make(map[string]types.MessageToolCall, len(history[i].ToolCalls))
		for _, tc := range history[i].ToolCalls {
			calls[tc.ID] = tc
		}
		return calls
	}
	return map[string]types.MessageToolCall{}
}

// emitClientToolResolvedEvents emits a tool.client.resolved event for each
// resolution so that observers see the full request → resolved lifecycle.
func (c *Conversation) emitClientToolResolvedEvents(resolutions []*sdktools.ToolResolution) {
	if c.config.eventBus == nil {
		return
	}
	// Attributed to the conversation like its other events, so a store keeps
	// them (it skips events with no session) and, on a shared bus, only this
	// conversation's listeners receive them.
	emitter := events.NewEmitter(c.config.eventBus, "", c.ID(), c.ID()).WithUserID(c.config.userID)
	for _, res := range resolutions {
		status := "fulfilled"
		reason := ""
		if res.Rejected {
			status = "rejected"
			reason = res.RejectionReason
		} else if res.Error != nil {
			status = clientToolStatusError
		}
		emitter.ClientToolResolved(&events.ClientToolResolvedData{
			CallID:          res.ID,
			Status:          status,
			RejectionReason: reason,
		})
	}
}

// newClientToolRequest is the request a ClientToolHandler receives for call.
// A call without an ID takes the one on ctx (tools.WithCallID).
func newClientToolRequest(
	ctx context.Context, descriptor *tools.ToolDescriptor, call tools.ToolCall, argsMap map[string]any,
) ClientToolRequest {
	callID := call.ID
	if callID == "" {
		callID = tools.CallIDFromContext(ctx)
	}
	req := ClientToolRequest{
		ToolName:   descriptor.Name,
		CallID:     callID,
		Args:       argsMap,
		Descriptor: descriptor,
		Caller:     call.Caller,
	}
	if descriptor.ClientConfig != nil {
		if descriptor.ClientConfig.Consent != nil {
			req.ConsentMsg = descriptor.ClientConfig.Consent.Message
		}
		req.Categories = descriptor.ClientConfig.Categories
	}
	return req
}

// executeHandler runs a ClientToolHandler and returns serialized JSON.
func (e *clientExecutor) executeHandler(
	ctx context.Context, handler ClientToolHandler, req ClientToolRequest,
) (json.RawMessage, error) {
	result, err := handler(ctx, req)
	if err != nil {
		return nil, err
	}

	resultJSON, err := json.Marshal(result)
	if err != nil {
		return nil, fmt.Errorf(errSerializeClientToolResult, err)
	}

	return resultJSON, nil
}

// executeHandlerAsync runs a ClientToolHandler and returns a ToolExecutionResult.
// If the handler returns []types.ContentPart, the parts are stored directly
// instead of being JSON-serialized. Other return types are JSON-serialized as usual.
// A PresentedResult's Result is taken the same way, and its Outputs are the
// call's.
func (e *clientExecutor) executeHandlerAsync(
	ctx context.Context, handler ClientToolHandler, req ClientToolRequest,
) (*tools.ToolExecutionResult, error) {
	returned, err := handler(ctx, req)
	if err != nil {
		return nil, err
	}
	result, outputs := presentedResultOf(returned)

	// Check for multimodal content parts
	if parts, ok := result.([]types.ContentPart); ok {
		return &tools.ToolExecutionResult{
			Status:  tools.ToolStatusComplete,
			Parts:   parts,
			Outputs: outputs,
		}, nil
	}

	// Default: JSON-serialize result
	resultJSON, err := json.Marshal(result)
	if err != nil {
		return nil, fmt.Errorf(errSerializeClientToolResult, err)
	}

	return &tools.ToolExecutionResult{
		Status:  tools.ToolStatusComplete,
		Content: resultJSON,
		Outputs: outputs,
	}, nil
}

// unansweredResolutions drops the resolutions that would answer a call twice:
// one for a call the suspended round already holds a result for (a server-side
// tool that ran in the same round as the client call), and any second
// resolution for the same call, keeping the first. A provider rejects a
// history in which one call is answered twice.
//
// Only results after the last assistant message count: that message made the
// calls the turn is suspended on. Call ids are unique only within a response
// (Gemini numbers them call_0, call_1, ...), so an earlier turn's result for
// the same id answers a different call.
func unansweredResolutions(
	history []types.Message, resolutions []*sdktools.ToolResolution,
) []*sdktools.ToolResolution {
	answered := map[string]bool{}
	for _, id := range answeredSinceLastAssistant(history) {
		answered[id] = true
	}
	made := callsOfLastAssistant(history)
	var deadlines map[string]time.Time
	if last := lastReply(history); last != nil {
		deadlines = last.CallDeadlines()
	}
	out := make([]*sdktools.ToolResolution, 0, len(resolutions))
	for _, res := range resolutions {
		if answered[res.ID] {
			logger.Debug("dropping a second answer for a tool call", "call_id", res.ID)
			continue
		}
		if made != nil && !made[res.ID] {
			logger.Warn("dropping an answer for a call the suspended turn did not make", "call_id", res.ID)
			continue
		}
		if deadline := deadlines[res.ID]; !deadline.IsZero() && !res.AnsweredAt.Before(deadline) {
			logger.Debug("dropping an answer that came after its step's timeout", "call_id", res.ID)
			continue
		}
		answered[res.ID] = true
		out = append(out, res)
	}
	return out
}

// checkAwaited returns ErrToolCallNotAwaited, naming callID, when the
// suspended turn did not make that call (it belongs to a turn that was
// continued, abandoned or cleared), and nil when it did or the conversation
// cannot tell. An answer for a call the turn made but already answered is not
// refused here: it is a duplicate, and Continue and Resume drop it.
func (c *Conversation) checkAwaited(ctx context.Context, callID string) error {
	if c.mode != UnaryMode || c.unarySession == nil {
		return nil
	}
	return c.checkAwaitedIn(c.Messages(ctx), callID)
}

// checkAwaitedIn is checkAwaited against history, read by the caller. A
// history with no assistant message cannot tell, unless the conversation
// emptied it (awaitsNoCall).
func (c *Conversation) checkAwaitedIn(history []types.Message, callID string) error {
	if c.mode != UnaryMode || c.unarySession == nil {
		return nil
	}
	if c.awaitsNoCall(history) {
		return fmt.Errorf("%w: %s", ErrToolCallNotAwaited, callID)
	}
	made := callsOfLastAssistant(history)
	if made[callID] {
		if deadline := lastReply(history).CallDeadlines()[callID]; !deadline.IsZero() && !time.Now().Before(deadline) {
			return fmt.Errorf("%w: %s", ErrStepTimedOut, callID)
		}
	}
	if made == nil || made[callID] {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrToolCallNotAwaited, callID)
}

// awaitsNoCall reports whether history is known to await no call: it holds
// no assistant message, and the conversation cleared or replaced it (Clear,
// ReplaceHistory), taking a held turn's calls away with it.
func (c *Conversation) awaitsNoCall(history []types.Message) bool {
	return c.historyCleared.Load() && callsOfLastAssistant(history) == nil
}

// takeSettlement pops the stored answers for the suspended turn, dropping
// the ones that would answer a call twice or answer a call the turn did not
// make, and all of them when the turn was cleared (awaitsNoCall).
func (c *Conversation) takeSettlement(history []types.Message) []*sdktools.ToolResolution {
	popped := c.resolvedStore.PopAll()
	kept := unansweredResolutions(history, popped)
	if c.awaitsNoCall(history) {
		// The held turn was cleared: its answers would reach the model as
		// results for calls the request does not carry.
		kept = nil
	}
	if len(kept) < len(popped) {
		c.dropPrepared(popped, kept)
	}
	c.takePrepared(kept)
	return kept
}

// dropPrepared forgets the results settleClientTool prepared for the
// resolutions in popped that kept does not hold, answers not used, and takes
// back their admissions.
func (c *Conversation) dropPrepared(popped, kept []*sdktools.ToolResolution) {
	used := make(map[*sdktools.ToolResolution]bool, len(kept))
	for _, res := range kept {
		used[res] = true
	}
	var releases []func()
	c.settledMu.Lock()
	for _, res := range popped {
		if p, ok := c.prepared[res]; ok && !used[res] {
			releases = append(releases, p.release)
			delete(c.prepared, res)
		}
	}
	c.settledMu.Unlock()
	runReleases(releases)
}

// settlementHistory reads the conversation's history once for a batch of
// settled results: what the batch is checked against and the calls it
// answers. A store that cannot be read fails the batch, rather than reading
// as an empty history.
func (c *Conversation) settlementHistory(ctx context.Context) ([]types.Message, error) {
	s := c.getBaseSession()
	if s == nil {
		return nil, nil
	}
	history, err := s.Messages(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to read the conversation history: %w", err)
	}
	return history, nil
}

// heldHistory is settlementHistory for a Continue or Resume, without the partial reply of an
// earlier attempt that was cut short: the model is not shown it, and is asked again.
func (c *Conversation) heldHistory(ctx context.Context) ([]types.Message, error) {
	history, err := c.settlementHistory(ctx)
	for n := len(history); n > 0 && history[n-1].Role == roleAssistant && history[n-1].IsInterrupted(); n-- {
		history = history[:n-1]
	}
	return history, err
}

// callsIn returns a function that maps each call the last assistant message in
// history made, by call ID, to the call itself.
func callsIn(history []types.Message) func() map[string]types.MessageToolCall {
	calls := callsMadeByLastAssistant(history)
	return func() map[string]types.MessageToolCall { return calls }
}

// callsOfLastAssistant returns the ids of the calls the last assistant message
// in history made: the calls a suspended turn is waiting on.
func callsOfLastAssistant(history []types.Message) map[string]bool {
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role != roleAssistant {
			continue
		}
		made := make(map[string]bool, len(history[i].ToolCalls))
		for _, tc := range history[i].ToolCalls {
			made[tc.ID] = true
		}
		return made
	}
	return nil
}

// tellsWaitingTeam reports whether msg is for a team that waits ([ForTeamMember]). It gives nothing
// up: the team still waits for its decisions.
func (c *Conversation) tellsWaitingTeam(ctx context.Context, msg *types.Message) bool {
	return c.config != nil && c.config.activeComposition != nil &&
		stage.TellsPausedTeam(c.config.activeComposition, lastReply(c.Messages(ctx)), msg)
}

// discardAbandonedResolutions drops answers stored for a suspended turn when
// a new turn starts instead of resuming it. They answer calls of the turn the
// user moved on from; resumed later, they would reach the model as results
// for calls the current turn never made, or, where a provider reuses call ids
// (call_0, call_1, ...), in place of the real answer.
func (c *Conversation) discardAbandonedResolutions() {
	c.discardAgentHolds()
	if c.resolvedStore == nil {
		return
	}
	if dropped := c.resolvedStore.PopAll(); len(dropped) > 0 {
		logger.Debug("discarding tool answers for an abandoned suspended turn", "count", len(dropped))
	}
	c.forgetSettled()
}

// answeredSinceLastAssistant lists the calls answered by tool results after the
// last assistant message in history.
func answeredSinceLastAssistant(history []types.Message) []string {
	var ids []string
	for i := len(history) - 1; i >= 0 && history[i].Role != roleAssistant; i-- {
		if history[i].ToolResult != nil {
			ids = append(ids, history[i].ToolResult.ID)
		}
	}
	return ids
}

// FailClientTool reports that a deferred client tool failed.
//
// callID must match one of the [PendingClientTool.CallID] values returned in
// the [Response]. partial, when not nil, is the output the tool produced
// before failing and must be JSON-serializable; a [PresentedResult] also
// keeps the files the tool presented before it failed. The model is told about the
// failure, the stored tool result carries err as its Error, and the
// tool.client.resolved event reports the call as an error. Call
// [Conversation.Resume] once every pending tool is resolved.
func (c *Conversation) FailClientTool(ctx context.Context, callID string, partial any, err error) error {
	c.mu.RLock()
	closed := c.closed
	c.mu.RUnlock()
	if closed {
		return ErrConversationClosed
	}
	if awaitErr := c.checkAwaited(ctx, callID); awaitErr != nil {
		return awaitErr
	}
	if err == nil {
		return fmt.Errorf("FailClientTool needs an error")
	}
	res, resErr := c.sizedClientAnswer(callID, partial, nil, err)
	if resErr != nil {
		return resErr
	}
	c.addResolution(res)
	return nil
}

// addResolution records res, an answer to a held or deferred call, for
// Continue or Resume to use, under settleMu. An answer to a call a
// settleClientTool is settling is a second answer and is dropped.
func (c *Conversation) addResolution(res *sdktools.ToolResolution) {
	c.settleMu.Lock()
	defer c.settleMu.Unlock()
	if c.settling[res.ID] {
		// A settle is preparing this call's answer: this is a second answer.
		logger.Debug("dropping a second answer for a tool call being settled", "call_id", res.ID)
		return
	}
	if res.AnsweredAt.IsZero() {
		res.AnsweredAt = time.Now()
	}
	c.resolvedStore.Add(res)
}

// clientToolStatusError is the resolved-event status for a client tool that
// failed.
const clientToolStatusError = "error"
