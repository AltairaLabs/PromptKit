package session

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

type unarySession struct {
	id        string
	store     statestore.Store
	pipeline  *stage.StreamPipeline
	variables map[string]string
	// streamReasoning forwards reasoning deltas on the streaming methods
	// (UnarySessionConfig.StreamReasoning).
	streamReasoning bool
	mu              sync.RWMutex
}

// NewUnarySession creates a new unary session.
func NewUnarySession(cfg UnarySessionConfig) (UnarySession, error) {
	if cfg.ConversationID == "" {
		cfg.ConversationID = uuid.New().String()
	}
	if cfg.StateStore == nil {
		cfg.StateStore = statestore.NewMemoryStore()
	}
	if cfg.Pipeline == nil {
		return nil, fmt.Errorf("pipeline is required")
	}

	if err := seedUserID(context.Background(), cfg.StateStore, cfg.ConversationID, cfg.UserID); err != nil {
		return nil, err
	}

	// Seed initial metadata if provided. Otherwise the conversation is
	// created lazily on the first typed write (AppendMessages, MergeMetadata,
	// SaveSummary). No bulk Save needed.
	if len(cfg.Metadata) > 0 {
		if accessor, ok := cfg.StateStore.(statestore.MetadataAccessor); ok {
			if err := accessor.MergeMetadata(context.Background(), cfg.ConversationID, cfg.Metadata); err != nil {
				return nil, fmt.Errorf("failed to seed conversation metadata: %w", err)
			}
		} else {
			return nil, fmt.Errorf("session: store does not implement MetadataAccessor; cannot seed initial metadata")
		}
	}

	return &unarySession{
		id:              cfg.ConversationID,
		store:           cfg.StateStore,
		pipeline:        cfg.Pipeline,
		variables:       cfg.Variables,
		streamReasoning: cfg.StreamReasoning,
	}, nil
}

// A turn runs without holding s.mu: the pipeline, store and ID never change
// after construction, and the pipeline reads the variables through Variables,
// which takes s.mu itself. Holding the read lock for the turn made that read a
// recursive RLock, which deadlocks once a SetVar is waiting for the write lock.

// ID implements TextSession.
func (s *unarySession) ID() string {
	return s.id
}

// Execute implements TextSession.
func (s *unarySession) Execute(ctx context.Context, role, content string) (*pipeline.ExecutionResult, error) {
	// Create input message
	message := types.Message{
		Role:    role,
		Content: content,
	}

	// Create input element
	inputElem := stage.StreamElement{
		Message: &message,
	}

	// Execute synchronously
	result, err := s.pipeline.ExecuteSync(ctx, inputElem)
	if err != nil {
		// A failed turn can still carry what it produced — notably a reply
		// the model had started before its stream died — so hand the result
		// back alongside the error rather than dropping it.
		if result != nil {
			return convertExecutionResult(result), err
		}
		return nil, err
	}

	// Convert stage.ExecutionResult to pipeline.ExecutionResult
	return convertExecutionResult(result), nil
}

// ExecuteWithMessage implements TextSession.
func (s *unarySession) ExecuteWithMessage(
	ctx context.Context,
	message types.Message,
) (*pipeline.ExecutionResult, error) {
	// Create input element
	inputElem := stage.StreamElement{
		Message: &message,
	}

	// Execute synchronously
	result, err := s.pipeline.ExecuteSync(ctx, inputElem)
	if err != nil {
		// A failed turn can still carry what it produced — notably a reply
		// the model had started before its stream died — so hand the result
		// back alongside the error rather than dropping it.
		if result != nil {
			return convertExecutionResult(result), err
		}
		return nil, err
	}

	// Convert stage.ExecutionResult to pipeline.ExecutionResult
	return convertExecutionResult(result), nil
}

// resumeElements is the input that resumes a turn: one element per tool result
// message, or, without any, one that has a paused composition look again.
func resumeElements(toolResults []types.Message) []stage.StreamElement {
	if len(toolResults) == 0 {
		elem := stage.StreamElement{}
		elem.Meta.ResumeComposition = true
		return []stage.StreamElement{elem}
	}
	elems := make([]stage.StreamElement, len(toolResults))
	for i := range toolResults {
		elems[i].Message = &toolResults[i]
	}
	return elems
}

// ResumeWithToolResults injects tool result messages and re-executes the pipeline.
func (s *unarySession) ResumeWithToolResults(
	ctx context.Context,
	toolResults []types.Message,
) (*pipeline.ExecutionResult, error) {
	inputElems := resumeElements(toolResults)

	result, err := s.pipeline.ExecuteSync(ctx, inputElems...)
	if err != nil {
		return nil, err
	}

	return convertExecutionResult(result), nil
}

// ExecuteStream implements TextSession.
func (s *unarySession) ExecuteStream(ctx context.Context, role, content string) (<-chan providers.StreamChunk, error) {
	// Create input message
	message := types.Message{
		Role:    role,
		Content: content,
	}

	// Create input element
	inputElem := stage.StreamElement{
		Message: &message,
	}

	// Create input channel
	inputChan := make(chan stage.StreamElement, 1)
	inputChan <- inputElem
	close(inputChan)

	// Execute as stream
	outputChan, err := s.pipeline.Execute(ctx, inputChan)
	if err != nil {
		return nil, err
	}

	// Convert stage output to StreamChunk output
	return s.convertStream(ctx, outputChan), nil
}

// ExecuteStreamWithMessage implements TextSession.
func (s *unarySession) ExecuteStreamWithMessage(
	ctx context.Context,
	message types.Message,
) (<-chan providers.StreamChunk, error) {
	// Create input element
	inputElem := stage.StreamElement{
		Message: &message,
	}

	// Create input channel
	inputChan := make(chan stage.StreamElement, 1)
	inputChan <- inputElem
	close(inputChan)

	// Execute as stream
	outputChan, err := s.pipeline.Execute(ctx, inputChan)
	if err != nil {
		return nil, err
	}

	// Convert stage output to StreamChunk output
	return s.convertStream(ctx, outputChan), nil
}

// ResumeStreamWithToolResults injects tool result messages and returns a streaming channel.
func (s *unarySession) ResumeStreamWithToolResults(
	ctx context.Context,
	toolResults []types.Message,
) (<-chan providers.StreamChunk, error) {
	inputElems := resumeElements(toolResults)

	// Create input channel from tool result messages
	inputChan := make(chan stage.StreamElement, len(inputElems))
	for i := range inputElems {
		inputChan <- inputElems[i]
	}
	close(inputChan)

	// Execute as stream
	outputChan, err := s.pipeline.Execute(ctx, inputChan)
	if err != nil {
		return nil, err
	}

	return s.convertStream(ctx, outputChan), nil
}

// SetVar sets a template variable that will be available for substitution.
func (s *unarySession) SetVar(name, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.variables == nil {
		s.variables = make(map[string]string)
	}
	s.variables[name] = value
}

// GetVar retrieves the value of a template variable.
func (s *unarySession) GetVar(name string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	val, ok := s.variables[name]
	return val, ok
}

// Variables returns a copy of all template variables.
func (s *unarySession) Variables() map[string]string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	vars := make(map[string]string, len(s.variables))
	for k, v := range s.variables {
		vars[k] = v
	}
	return vars
}

// Messages implements BaseSession.
func (s *unarySession) Messages(ctx context.Context) ([]types.Message, error) {
	return loadMessages(ctx, s.store, s.id)
}

// Clear implements BaseSession.
func (s *unarySession) Clear(ctx context.Context) error {
	return clearSession(ctx, s.store, s.id)
}

// ForkSession implements UnarySession.
func (s *unarySession) ForkSession(
	ctx context.Context,
	forkID string,
	pipelineArg *stage.StreamPipeline,
) (UnarySession, error) {
	if err := forkOrCreate(ctx, s.store, s.id, forkID); err != nil {
		return nil, err
	}

	// Copy variables
	s.mu.RLock()
	forkVars := make(map[string]string, len(s.variables))
	for k, v := range s.variables {
		forkVars[k] = v
	}
	s.mu.RUnlock()

	// Create new session with forked state
	return &unarySession{
		id:        forkID,
		store:     s.store,
		pipeline:  pipelineArg,
		variables: forkVars,
	}, nil
}

// convertExecutionResult converts stage.ExecutionResult to pipeline.ExecutionResult
func convertExecutionResult(result *stage.ExecutionResult) *pipeline.ExecutionResult {
	pipelineResult := &pipeline.ExecutionResult{
		Messages:     result.Messages,
		CostInfo:     result.CostInfo,
		Metadata:     result.Metadata,
		PendingTools: result.PendingTools,
		Trace: pipeline.ExecutionTrace{
			LLMCalls: make([]pipeline.LLMCall, 0),
			Events:   make([]pipeline.TraceEvent, 0),
		},
	}

	if result.Response != nil {
		pipelineResult.Response = &pipeline.Response{
			Role:      result.Response.Role,
			Content:   result.Response.Content,
			Parts:     result.Response.Parts,
			ToolCalls: result.Response.ToolCalls,
		}
	}

	return pipelineResult
}

const streamChunkBufferSize = 100

// convertStream converts the stage's StreamElement channel to a StreamChunk
// channel, forwarding reasoning when the session streams it. It accepts a
// context for cancellation propagation: if the context is canceled, the
// goroutine exits promptly instead of blocking on chunkChan sends.
func (s *unarySession) convertStream(
	ctx context.Context, stageChan <-chan stage.StreamElement,
) <-chan providers.StreamChunk {
	return convertStreamWith(ctx, stageChan, s.streamReasoning)
}

func convertStreamWith(
	ctx context.Context, stageChan <-chan stage.StreamElement, streamReasoning bool,
) <-chan providers.StreamChunk {
	chunkChan := make(chan providers.StreamChunk, streamChunkBufferSize)

	go func() {
		defer close(chunkChan)
		p := &streamProcessor{ctx: ctx, chunkChan: chunkChan, streamReasoning: streamReasoning}
		p.run(stageChan)
	}()

	return chunkChan
}

// streamProcessor holds state for processing stream elements into chunks.
type streamProcessor struct {
	ctx                 context.Context
	chunkChan           chan<- providers.StreamChunk
	sb                  strings.Builder
	finalResult         *pipeline.ExecutionResult
	pendingToolsEmitted bool
	// consumerGone is set once a send times out after cancellation.
	consumerGone bool
	// streamReasoning forwards reasoning deltas as reasoning-only chunks.
	streamReasoning bool
}

// canceledChunkSendTimeout bounds each send once the caller's context is done.
// A variable so tests need not wait it out.
var canceledChunkSendTimeout = 500 * time.Millisecond

// sendChunk sends a chunk to the output channel.
//
// A canceled turn still ends with its error and the partial reply the model
// had started, and they arrive after the cancellation. A caller that canceled
// usually keeps draining to receive them, so once ctx is done each send waits
// briefly instead of giving up; the first one that times out marks the
// consumer gone and every later chunk is dropped, so an abandoned channel
// never leaks this goroutine.
func (p *streamProcessor) sendChunk(chunk *providers.StreamChunk) {
	if p.consumerGone {
		return
	}
	if p.ctx.Err() == nil {
		select {
		case p.chunkChan <- *chunk:
			return
		case <-p.ctx.Done():
		}
	}
	timer := time.NewTimer(canceledChunkSendTimeout)
	defer timer.Stop()
	select {
	case p.chunkChan <- *chunk:
	case <-timer.C:
		p.consumerGone = true
	}
}

// processElement processes a single stream element.
func (p *streamProcessor) processElement(elem *stage.StreamElement) {
	if elem.Error != nil {
		p.sendChunk(&providers.StreamChunk{
			Error:        elem.Error,
			FinishReason: strPtr("error"),
		})
		return
	}

	// Fold emitted messages into finalResult so the terminal chunk carries real
	// cost/token/validation data. Without this the streaming Response reports
	// zero cost/tokens even though tokens were spent (the non-streaming Send()
	// path is unaffected). Mirrors stage.accumulateResult.
	if elem.Message != nil {
		p.accumulateMessage(elem.Message)
	}

	// Reasoning text streams as its own chunk, never as part of the text; its
	// opaque round-trip tokens stay in the turn's messages.
	if p.streamReasoning && elem.Reasoning != nil && elem.Reasoning.Text != "" {
		p.sendChunk(&providers.StreamChunk{Reasoning: elem.Reasoning.Text, MessageID: elem.Meta.MessageID})
	}

	if elem.Text != nil && *elem.Text != "" {
		// A replacement is the turn's whole text from here on.
		if elem.Meta.ReplacesText {
			p.sb.Reset()
		}
		p.sb.WriteString(*elem.Text)
		p.sendChunk(&providers.StreamChunk{
			Delta: *elem.Text, ReplacesText: elem.Meta.ReplacesText, MessageID: elem.Meta.MessageID,
		})
	}

	if elem.Meta.ProviderCallEnd != nil {
		p.sendChunk(&providers.StreamChunk{ProviderCallEnd: elem.Meta.ProviderCallEnd})
	}

	if len(elem.Meta.RoundMessages) > 0 {
		p.sendChunk(&providers.StreamChunk{RoundMessages: elem.Meta.RoundMessages})
	}

	if len(elem.Meta.PendingTools) > 0 {
		p.emitPendingTools(elem.Meta.PendingTools)
	}
}

// streamRoleAssistant is the role of assistant messages whose cost/token usage
// is accumulated into the streaming final result.
const streamRoleAssistant = "assistant"

// accumulateMessage folds an emitted message into finalResult, summing cost/token
// usage from assistant messages and recording the response so the terminal
// stream chunk (and thus the streaming Response) reports real values instead of
// zeros. Mirrors stage.accumulateResult for the streaming path.
func (p *streamProcessor) accumulateMessage(msg *types.Message) {
	if p.finalResult == nil {
		p.finalResult = &pipeline.ExecutionResult{}
	}
	p.finalResult.Messages = append(p.finalResult.Messages, *msg)
	if msg.Role != streamRoleAssistant {
		return
	}
	p.finalResult.Response = &pipeline.Response{
		Role:      msg.Role,
		Content:   msg.Content,
		Parts:     msg.Parts,
		ToolCalls: msg.ToolCalls,
	}
	if msg.CostInfo != nil {
		p.finalResult.CostInfo = base.AggregateCost(&p.finalResult.CostInfo, msg.CostInfo)
	}
}

// emitPendingTools surfaces pending tool calls as a final stream chunk.
func (p *streamProcessor) emitPendingTools(pending []tools.PendingToolExecution) {
	p.sendChunk(&providers.StreamChunk{
		FinishReason: strPtr("pending_tools"),
		PendingTools: pending,
		FinalResult:  p.finalResult,
	})
	p.pendingToolsEmitted = true
}

// run processes stream elements to the end of stageChan and sends chunks. It
// respects context cancellation to avoid goroutine leaks when the consumer
// abandons the channel.
func (p *streamProcessor) run(stageChan <-chan stage.StreamElement) {
	// Read to the end even after cancellation: the pipeline emits a canceled
	// turn's partial reply and error last, and must not block sending them.
	for elem := range stageChan {
		p.processElement(&elem)
	}

	// Send final chunk only if we didn't already emit a pending_tools chunk.
	// Set Content to the fully accumulated text here (once) instead of on every
	// intermediate chunk, avoiding O(N^2) string allocation.
	if !p.pendingToolsEmitted {
		p.sendChunk(&providers.StreamChunk{
			Content:      p.sb.String(),
			FinishReason: strPtr("stop"),
			FinalResult:  p.finalResult,
		})
	}
}

func strPtr(s string) *string {
	return &s
}

// seedUserID records userID on a new conversation's persisted state. An
// existing conversation keeps the state it has: a resumed conversation belongs
// to whoever started it. A store that cannot write a whole state (no
// BulkWriter) is left as it is.
func seedUserID(ctx context.Context, store statestore.Store, convID, userID string) error {
	writer, ok := store.(statestore.BulkWriter)
	if userID == "" || !ok {
		return nil
	}
	state, err := store.Load(ctx, convID)
	switch {
	case errors.Is(err, statestore.ErrNotFound) || (err == nil && state == nil):
	case err != nil:
		return fmt.Errorf("session: loading state to record its user: %w", err)
	default:
		// An existing conversation is never rewritten here: a whole-state
		// Save would race with turns other processes append.
		return nil
	}
	state = &statestore.ConversationState{ID: convID, UserID: userID, Metadata: map[string]any{}}
	if err := writer.Save(ctx, state); err != nil {
		return fmt.Errorf("session: recording the conversation's user: %w", err)
	}
	return nil
}
