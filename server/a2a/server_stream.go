package a2aserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/a2a"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// streamWriter writes events to one SSE caller, in that caller's protocol
// version and under its JSON-RPC id. Once the caller has gone (detach), writes
// are dropped: the turn behind the stream runs on without it.
type streamWriter struct {
	w       http.ResponseWriter
	flusher http.Flusher
	id      any
	v       a2a.ProtocolVersion
	log     func() *slog.Logger

	mu       sync.Mutex
	started  bool
	detached bool
}

// detach stops all further writes. After it returns, the response writer is
// never touched again, so the HTTP handler may return.
func (sw *streamWriter) detach() {
	sw.mu.Lock()
	sw.detached = true
	sw.mu.Unlock()
}

// newStreamWriter prepares an SSE response for call, answering with an error
// itself and returning nil when the connection cannot stream.
func newStreamWriter(call *rpcCall) *streamWriter {
	flusher, ok := call.w.(http.Flusher)
	if !ok {
		call.fail(a2a.ErrCodeUnsupportedOperation, "Streaming is not supported on this connection")
		return nil
	}
	// A stream stays open for as long as its turn runs, so a server write
	// timeout (WithWriteTimeout, or the embedder's own http.Server) would cut
	// it off. Lift the deadline for this response only.
	if err := http.NewResponseController(call.w).SetWriteDeadline(time.Time{}); err != nil &&
		!errors.Is(err, http.ErrNotSupported) {
		call.logger().WarnContext(call.ctx(), "a2a: stream: failed to clear the write deadline", "error", err)
	}
	return &streamWriter{w: call.w, flusher: flusher, id: call.req.ID, v: call.v, log: call.logger}
}

// write sends one event: a *Task, *Message, *TaskStatusUpdateEvent or
// *TaskArtifactUpdateEvent.
func (sw *streamWriter) write(event any) {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	if sw.detached {
		return
	}
	if !sw.started {
		h := sw.w.Header()
		h.Set("Content-Type", "text/event-stream")
		h.Set("Cache-Control", "no-cache")
		h.Set("Connection", "keep-alive")
		sw.started = true
	}
	payload, err := sw.v.WireStreamEvent(event)
	if err != nil {
		sw.log().Error("a2a: stream: failed to encode event", "error", err)
		return
	}
	result, err := json.Marshal(payload)
	if err != nil {
		sw.log().Error("a2a: stream: failed to marshal event", "error", err)
		return
	}
	data, err := json.Marshal(a2a.JSONRPCResponse{JSONRPC: jsonRPCVersion, ID: sw.id, Result: result})
	if err != nil {
		sw.log().Error("a2a: stream: failed to marshal response", "error", err)
		return
	}
	_, _ = fmt.Fprintf(sw.w, "data: %s\n\n", data)
	sw.flusher.Flush()
}

// streamTurn runs one streamed turn: it turns the conversation's events into
// A2A events for the caller and the task's subscribers, and records the
// result on the task.
type streamTurn struct {
	srv       *Server
	out       *streamWriter
	taskID    string
	contextID string

	// text is the text run being streamed, if any. Contiguous text chunks are
	// one artifact: the first chunk opens it, later ones extend it with
	// append, and the last carries lastChunk. A chunk is held back until the
	// next arrives, because only then is it known not to be the last.
	text *textRun
	// nextArtifact numbers artifacts within the task.
	nextArtifact int
	// artifacts accumulates what was streamed, so the finished task carries
	// its result and not just the events that already went out (#2032).
	artifacts []a2a.Artifact
	// pending records an EventPending: the turn ends waiting on something the
	// server cannot see, which is input-required, not completed.
	pending bool
	// batchClientTools is set for a turn whose events come from a finished
	// Send (sendAsStream): its client tools all arrive before EventDone, and
	// are reported together in one input-required status, as SendMessage
	// reports them. A live stream ends at its first client tool.
	batchClientTools bool
	clientTools      []PendingClientToolInfo
}

// textRun is one text artifact being streamed.
type textRun struct {
	id      string
	started bool
	held    *string
	all     strings.Builder
}

// emit sends an event to the caller and to the task's subscribers.
func (st *streamTurn) emit(evt TaskEvent) {
	st.out.write(evt.payload())
	st.srv.publish(st.taskID, evt)
}

func (st *streamTurn) newArtifactID() string {
	st.nextArtifact++
	return fmt.Sprintf("artifact-%d", st.nextArtifact)
}

// addText streams a text chunk as part of the current text artifact.
func (st *streamTurn) addText(text string) {
	if text == "" {
		return
	}
	if st.text == nil {
		st.text = &textRun{id: st.newArtifactID()}
	}
	if st.text.held != nil {
		st.emitTextChunk(*st.text.held, false)
	}
	st.text.held = &text
	st.text.all.WriteString(text)
}

// replaceText discards the current text artifact's text, so the next chunk
// restarts it: that chunk goes out without append (A2A replaces the
// artifact's content) and the run keeps only what follows.
func (st *streamTurn) replaceText() {
	if st.text == nil {
		return
	}
	st.text.held = nil
	st.text.started = false
	st.text.all.Reset()
}

// emitTextChunk sends one chunk of the current text artifact.
func (st *streamTurn) emitTextChunk(text string, last bool) {
	run := st.text
	st.emit(TaskEvent{ArtifactUpdate: &a2a.TaskArtifactUpdateEvent{
		TaskID:    st.taskID,
		ContextID: st.contextID,
		Artifact:  a2a.Artifact{ArtifactID: run.id, Parts: []a2a.Part{{Text: &text}}},
		Append:    run.started,
		LastChunk: last,
	}})
	run.started = true
}

// flushText closes the current text artifact: the held chunk goes out as the
// last one, and the whole run is kept for the task.
func (st *streamTurn) flushText() {
	run := st.text
	if run == nil {
		return
	}
	if run.held != nil {
		st.emitTextChunk(*run.held, true)
	}
	all := run.all.String()
	st.artifacts = append(st.artifacts, a2a.Artifact{ArtifactID: run.id, Parts: []a2a.Part{{Text: &all}}})
	st.text = nil
}

// addPart streams a non-text part as an artifact of its own.
func (st *streamTurn) addPart(part a2a.Part) {
	st.flushText()
	st.addArtifact(a2a.Artifact{ArtifactID: st.newArtifactID(), Parts: []a2a.Part{part}})
}

// addOutput streams a presented output as an artifact of its own, its URI
// resolved with ctx (see WithOutputURIResolver).
func (st *streamTurn) addOutput(ctx context.Context, output types.PresentedOutput) {
	st.flushText()
	st.addArtifact(st.srv.outputArtifact(ctx, st.newArtifactID(), output))
}

// addArtifact keeps a whole artifact for the task and sends it.
func (st *streamTurn) addArtifact(artifact a2a.Artifact) {
	st.artifacts = append(st.artifacts, artifact)
	st.emit(TaskEvent{ArtifactUpdate: &a2a.TaskArtifactUpdateEvent{
		TaskID: st.taskID, ContextID: st.contextID, Artifact: artifact, LastChunk: true,
	}})
}

// finish records the turn's outcome and sends the status that ends the
// stream.
//
// Only a completed turn stores its artifacts, as the task's result: a failed
// or interrupted one must not leave a partial answer behind as its output. A
// turn that stopped for credentials keeps them in the task's history instead.
// They are stored before the state changes, so a consumer that reacts to the
// final state and immediately reads the task cannot race the write. If the
// state cannot be set — CancelTask got there first — the caller is told the
// state the task actually has, and nothing is published, because whoever set
// that state already did.
func (st *streamTurn) finish(state a2a.TaskState, msg *a2a.Message) {
	st.flushText()
	if state == a2a.TaskStateCompleted && len(st.artifacts) > 0 {
		if err := st.srv.taskStore.AddArtifacts(st.taskID, st.artifacts); err != nil {
			st.srv.log().Warn("a2a: failed to add streamed task artifacts", "task_id", st.taskID, "error", err)
		}
	}
	if msg != nil {
		msg.MessageID, msg.ContextID, msg.TaskID = generateID(), st.contextID, st.taskID
		msg.Role = a2a.RoleAgent
	}
	if err := st.srv.taskStore.SetState(st.taskID, state, msg); err != nil {
		st.srv.logStateWriteError(st.taskID, state, err)
		st.reportActualState()
		return
	}
	if state == a2a.TaskStateAuthRequired {
		st.srv.recordUnfinishedReply(st.taskID, st.contextID, st.artifacts)
	}
	st.srv.recordHistory(st.taskID, msg)
	st.emit(TaskEvent{StatusUpdate: &a2a.TaskStatusUpdateEvent{
		TaskID: st.taskID, ContextID: st.contextID, Status: st.srv.recordedStatus(st.taskID, state, msg),
	}})
}

// reportActualState tells the caller the task's stored status.
func (st *streamTurn) reportActualState() {
	task, err := st.srv.taskStore.Get(st.taskID)
	if err != nil {
		return
	}
	st.out.write(&a2a.TaskStatusUpdateEvent{TaskID: task.ID, ContextID: task.ContextID, Status: stamped(task.Status)})
}

// process consumes the conversation's events until the turn ends. It watches
// ctx so a CancelTask (or Shutdown) ends the loop promptly instead of blocking
// on a channel read (and leaking the goroutine). The caller disconnecting does
// not end it: the task's lifecycle is independent of any one stream's (A2A
// 1.0 §3.5.2).
func (st *streamTurn) process(ctx context.Context, events <-chan StreamEvent) {
	for {
		select {
		case <-ctx.Done():
			// CancelTask stopped the turn: tell the caller, if still
			// there, how its task ended.
			st.flushText()
			st.reportActualState()
			return

		case evt, ok := <-events:
			if !ok {
				st.finishDone()
				return
			}
			if st.handle(ctx, evt) {
				return
			}
		}
	}
}

// finishDone ends a turn whose producer finished normally.
func (st *streamTurn) finishDone() {
	if len(st.clientTools) > 0 {
		parts := make([]a2a.Part, len(st.clientTools))
		for i, tool := range st.clientTools {
			parts[i] = clientToolPart(tool)
		}
		st.finish(a2a.TaskStateInputRequired, &a2a.Message{Parts: parts})
		return
	}
	if st.pending {
		st.finish(a2a.TaskStateInputRequired, nil)
		return
	}
	st.finish(a2a.TaskStateCompleted, nil)
}

// handle processes one stream event and reports whether the turn is over.
func (st *streamTurn) handle(ctx context.Context, evt StreamEvent) (done bool) {
	if evt.Error != nil {
		errText := evt.Error.Error()
		st.finish(a2a.TaskStateFailed, &a2a.Message{Parts: []a2a.Part{{Text: &errText}}})
		return true
	}

	switch evt.Kind {
	case EventText:
		if evt.ReplacesText {
			st.replaceText()
		}
		st.addText(evt.Text)

	case EventMedia:
		if evt.Media == nil {
			return false
		}
		part, err := a2a.ContentPartToA2APart(types.ContentPart{
			Type:  a2a.InferContentType(evt.Media.MIMEType),
			Media: evt.Media,
		})
		if err != nil {
			return false
		}
		st.addPart(part)

	case EventOutput:
		if evt.Output != nil {
			st.addOutput(ctx, *evt.Output)
		}

	case EventToolCall:
		// Suppressed — agent opacity. Task stays working.

	case EventClientTool:
		if st.batchClientTools && evt.ClientTool != nil {
			st.clientTools = append(st.clientTools, *evt.ClientTool)
			return false
		}
		var msg *a2a.Message
		if evt.ClientTool != nil {
			msg = &a2a.Message{Parts: []a2a.Part{clientToolPart(*evt.ClientTool)}}
		}
		st.finish(a2a.TaskStateInputRequired, msg)
		return true

	case EventAuthRequired:
		st.finish(a2a.TaskStateAuthRequired, authRequiredMessage(evt.AuthRequired))
		return true

	case EventPending:
		// As on the SendMessage path: the turn will end waiting, so it must
		// not be reported completed.
		st.pending = true
		st.addText(evt.Text)

	case EventDone:
		st.finishDone()
		return true
	}
	return false
}

// handleStreamMessage processes SendStreamingMessage (0.3: message/stream).
//
// The stream opens with the Task (A2A 1.0 §3.1.2), then carries artifact and
// status updates, and ends with the status that finishes or interrupts the
// task.
func (s *Server) handleStreamMessage(call *rpcCall) {
	var params a2a.SendMessageRequest
	if !call.decodeSendParams(&params) {
		return
	}

	target, ok := s.resolveTarget(call, &params.Message)
	if !ok {
		return
	}
	contextID := target.contextID

	out := newStreamWriter(call)
	if out == nil {
		return
	}

	// Which half of the server owns conversations decides where the events come
	// from. Resolved before the task is claimed, so a refusal costs nothing —
	// except for tool results, which are submitted only once it is.
	startTurn, batch, ok := s.resolveStreamTurn(call, &target, params)
	if !ok {
		return
	}

	if !s.beginTask(call, &target) {
		return
	}
	taskID := target.taskID
	task, err := s.taskStore.Get(taskID)
	if err != nil {
		// The task is claimed (and may hold submitted tool results) but no
		// turn will run: give it back, as claimAndSubmit does.
		s.releaseTask(&target, err)
		call.internalError(fmt.Sprintf("failed to read task %s", taskID), err)
		return
	}
	if params.Configuration != nil {
		applyHistoryLength(task, params.Configuration.HistoryLength)
	}
	out.write(task)

	// The turn is detached from the request: closing a stream must not affect
	// its task (A2A 1.0 §3.5.2). It keeps the request's values, as SendMessage
	// does, and CancelTask still reaches it.
	ctx, cancel := context.WithCancel(context.WithoutCancel(call.r.Context()))
	reg := s.registerCancel(taskID, cancel)
	events := startTurn(ctx, taskID)

	st := &streamTurn{srv: s, out: out, taskID: taskID, contextID: contextID, batchClientTools: batch}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer cancel()
		defer s.unregisterCancel(taskID, reg)
		st.process(ctx, events)
	}()

	select {
	case <-done:
	case <-call.r.Context().Done():
		// The caller left. Its stream ends here; the turn runs on, and its
		// result still reaches the task and its subscribers.
		out.detach()
	}
}

// handleTaskSubscribe processes SubscribeToTask (0.3: tasks/resubscribe).
//
// The stream opens with the task as it stands (A2A 1.0 §3.1.6), then carries
// the task's updates until it finishes or is interrupted. A task that has
// already finished cannot be subscribed to.
func (s *Server) handleTaskSubscribe(call *rpcCall) {
	var params a2a.SubscribeTaskRequest
	if !call.decodeParams(&params) {
		return
	}

	task := s.getTaskFor(call, params.ID)
	if task == nil {
		return
	}
	if task.Status.State.IsTerminal() {
		call.fail(a2a.ErrCodeUnsupportedOperation,
			fmt.Sprintf("Task is %s; a finished task cannot be subscribed to", task.Status.State.V03Name()))
		return
	}

	out := newStreamWriter(call)
	if out == nil {
		return
	}

	// Subscribe before reading the task again, so no update can fall between
	// the snapshot and the first event; a duplicate is harmless, a gap is not.
	ctx := call.r.Context()
	events, err := s.events.Subscribe(ctx, params.ID)
	if err != nil {
		if errors.Is(err, ErrTooManySubscribers) {
			call.fail(a2a.ErrCodeInternal, "Too many subscribers for this task")
			return
		}
		call.internalError(fmt.Sprintf("subscribe to task %s", params.ID), err)
		return
	}
	if task, err = s.taskStore.Get(params.ID); err != nil {
		call.failTask(a2a.ErrCodeTaskNotFound, "Task not found", params.ID)
		return
	}
	out.write(task)
	if state := task.Status.State; state.IsTerminal() || state.IsInterrupted() {
		return
	}
	relayEvents(ctx, out, events)
}

// relayEvents writes a subscription's events to out until a final event, the
// end of the subscription, or the caller going away.
func relayEvents(ctx context.Context, out *streamWriter, events <-chan TaskEvent) {
	for {
		select {
		case evt, ok := <-events:
			if !ok {
				return
			}
			out.write(evt.payload())
			if evt.IsFinal() {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

// resolveStreamTurn produces the function that starts this request's event
// stream, for either server mode, and whether that stream batches its client
// tools (see streamTurn.batchClientTools). ok is false when the request has
// already been answered with an error.
//
// Tool results are submitted here, after the target's task is claimed, so
// the task is already claimed when it returns with them.
func (s *Server) resolveStreamTurn(
	call *rpcCall, target *turnTarget, params a2a.SendMessageRequest,
) (start func(ctx context.Context, taskID string) <-chan StreamEvent, batch, ok bool) {
	toolResults := extractToolResults(params.Message.Parts)
	contextID := target.contextID

	if s.handler != nil {
		start, ok = s.statelessStreamTurn(call, contextID, params, toolResults)
		return start, false, ok
	}

	// Convert before opening, as SendMessage does, so a refused message
	// opens no conversation.
	var pkMsg *types.Message
	if len(toolResults) == 0 {
		if pkMsg = convertMessage(call, &params.Message); pkMsg == nil {
			return nil, false, false
		}
	}

	conv := s.openConversation(call, contextID)
	if conv == nil {
		return nil, false, false
	}

	// A refused message is not recorded, and its turn fails at once, as
	// SendMessage's does (refuseMessage).
	if refusal := admit(conv, pkMsg, toolResults); refusal != nil {
		target.msg = nil
		return func(context.Context, string) <-chan StreamEvent {
			ch := make(chan StreamEvent, 1)
			ch <- StreamEvent{Error: refusal}
			close(ch)
			return ch
		}, false, true
	}

	if len(toolResults) > 0 {
		resumable := s.claimAndSubmit(call, target, conv, toolResults)
		if resumable == nil {
			return nil, false, false
		}
		return func(ctx context.Context, _ string) <-chan StreamEvent {
			return resumable.ResumeStream(ctx)
		}, false, true
	}

	if paused := pausedTurn(call.r.Context(), conv, target); paused != nil {
		return func(ctx context.Context, _ string) <-chan StreamEvent {
			return paused.ResumeStream(ctx)
		}, false, true
	}

	// A conversation that cannot stream is streamed from its Send result, so
	// the streaming the card declares is never refused.
	if streamConv, isStreaming := conv.(StreamingConversation); isStreaming {
		return func(ctx context.Context, _ string) <-chan StreamEvent {
			return streamConv.Stream(ctx, pkMsg)
		}, false, true
	}
	return func(ctx context.Context, _ string) <-chan StreamEvent {
		return sendAsStream(ctx, conv, pkMsg)
	}, true, true
}

// sendAsStream runs a non-streaming conversation's Send and delivers its
// result as stream events: the content, then what the turn ended on.
func sendAsStream(ctx context.Context, conv Conversation, msg any) <-chan StreamEvent {
	ch := make(chan StreamEvent)
	go func() {
		defer close(ch)
		resp, err := conv.Send(ctx, msg)
		for _, evt := range resultEvents(resp, err) {
			select {
			case ch <- evt:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch
}

// resultEvents is a finished turn's SendResult as the stream events a
// streaming conversation would have produced for it.
func resultEvents(resp SendResult, err error) []StreamEvent {
	if err != nil {
		return []StreamEvent{{Error: err}}
	}
	var events []StreamEvent
	parts := resp.Parts()
	for i := range parts {
		switch part := &parts[i]; {
		case part.Media != nil:
			events = append(events, StreamEvent{Kind: EventMedia, Media: part.Media})
		case part.Text != nil:
			events = append(events, StreamEvent{Kind: EventText, Text: *part.Text})
		}
	}
	if len(parts) == 0 && resp.Text() != "" {
		// As on the SendMessage path (GH-428): Text when Parts is empty.
		events = append(events, StreamEvent{Kind: EventText, Text: resp.Text()})
	}
	// After the reply, as SendMessage orders the task's artifacts.
	outputs := resultOutputs(resp)
	for i := range outputs {
		events = append(events, StreamEvent{Kind: EventOutput, Output: &outputs[i]})
	}
	switch {
	case resp.HasPendingClientTools():
		for _, tool := range resp.PendingClientTools() {
			events = append(events, StreamEvent{Kind: EventClientTool, ClientTool: &tool})
		}
	case resp.HasPendingTools():
		events = append(events, StreamEvent{Kind: EventPending})
	}
	return append(events, StreamEvent{Kind: EventDone})
}

// statelessStreamTurn is resolveStreamTurn's handler-mode half: no conversation
// to open, and tool results only when the handler asked for client tools.
func (s *Server) statelessStreamTurn(
	call *rpcCall, contextID string, params a2a.SendMessageRequest, toolResults []toolResultEntry,
) (start func(ctx context.Context, taskID string) <-chan StreamEvent, ok bool) {
	trh, resumable := s.handler.(ToolResultHandler)
	if len(toolResults) > 0 && !resumable {
		call.fail(a2a.ErrCodeUnsupportedOperation, "Client tool results are not supported by this agent")
		return nil, false
	}

	return func(ctx context.Context, taskID string) <-chan StreamEvent {
		if len(toolResults) > 0 {
			return trh.HandleToolResult(ctx, ToolResultRequest{
				ContextID: contextID,
				TaskID:    taskID,
				Results:   toToolResults(toolResults),
				Tenant:    call.tenant,
			})
		}
		return s.handler.Handle(ctx, MessageRequest{
			ContextID: contextID,
			TaskID:    taskID,
			Message:   params.Message,
			Tenant:    call.tenant,
		})
	}, true
}
