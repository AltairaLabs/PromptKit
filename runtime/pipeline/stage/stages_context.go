package stage

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/compaction"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	rtpipeline "github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/history"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

const (
	// DefaultMaxMessages is the maximum number of messages retained when no
	// explicit context window is configured. Older non-system messages are
	// discarded to prevent unbounded context growth.
	DefaultMaxMessages = 200

	// DefaultWarningThreshold is the message count above which a warning is
	// logged when no context window or token budget is configured.
	DefaultWarningThreshold = 100
)

// ContextAssemblyConfig configures the ContextAssemblyStage.
type ContextAssemblyConfig struct {
	// StateStoreConfig for accessing the store.
	StateStoreConfig *rtpipeline.StateStoreConfig

	// RecentMessages is the number of recent messages to include (hot window).
	// Zero or negative means 20.
	RecentMessages int

	// MessageIndex for semantic retrieval of relevant older messages.
	// When nil, only the hot window and summaries are used. The save stage
	// indexes the messages each turn adds; the history already stored when
	// the stage first runs (a resumed, reopened or forked conversation, or a
	// pipeline rebuilt mid-conversation) is indexed by this stage, once, at
	// that first turn, so retrieval can bring it back too.
	MessageIndex statestore.MessageIndex

	// RetrievalTopK is the number of results to retrieve from the message index.
	// Zero or negative disables retrieval.
	RetrievalTopK int

	// MaxMessages is the hard cap on total messages retained when no explicit
	// context window is set. System messages at the start are always preserved.
	// Zero or negative means DefaultMaxMessages (200).
	MaxMessages int

	// WarningThreshold is the message count above which a warning is logged
	// when no context window or token budget is configured.
	// Zero or negative means DefaultWarningThreshold (100).
	WarningThreshold int

	// HasTokenBudget indicates whether a token budget stage is configured
	// downstream. When true, the large-conversation warning is suppressed
	// because the token budget stage handles overflow.
	HasTokenBudget bool

	// HasContextWindow indicates whether an explicit context window (hot
	// window) size was set by the caller. When false and messages exceed
	// MaxMessages, automatic truncation is applied.
	HasContextWindow bool
}

// ContextAssemblyStage loads a subset of conversation history using efficient
// partial reads (MessageReader) instead of loading the full state. It assembles
// context from three tiers: summaries, semantically retrieved messages, and
// the most recent messages (hot window).
//
// When the store doesn't implement MessageReader, it falls back to loading
// all history via Store.Load (same behavior as StateStoreLoadStage).
type ContextAssemblyStage struct {
	BaseStage
	config    *ContextAssemblyConfig
	turnState *TurnState

	// backfillOnce indexes the history stored before this stage's first
	// turn; the save stage indexes every message stored after it.
	backfillOnce sync.Once
}

// NewContextAssemblyStage creates a new context assembly stage.
func NewContextAssemblyStage(config *ContextAssemblyConfig) *ContextAssemblyStage {
	return NewContextAssemblyStageWithTurnState(config, nil)
}

// NewContextAssemblyStageWithTurnState creates a context assembly stage
// that publishes ConversationID/UserID onto the supplied TurnState.
func NewContextAssemblyStageWithTurnState(
	config *ContextAssemblyConfig, turnState *TurnState,
) *ContextAssemblyStage {
	if config != nil {
		if config.MaxMessages <= 0 {
			config.MaxMessages = DefaultMaxMessages
		}
		if config.WarningThreshold <= 0 {
			config.WarningThreshold = DefaultWarningThreshold
		}
	}
	return &ContextAssemblyStage{
		BaseStage: NewBaseStage("context_assembly", StageTypeTransform),
		config:    config,
		turnState: turnState,
	}
}

// Process loads context tiers and emits them before the current input.
func (s *ContextAssemblyStage) Process(
	ctx context.Context,
	input <-chan StreamElement,
	output chan<- StreamElement,
) error {
	defer close(output)

	if s.config == nil || s.config.StateStoreConfig == nil || s.config.StateStoreConfig.Store == nil {
		return s.forwardAll(ctx, input, output)
	}

	store, ok := s.config.StateStoreConfig.Store.(statestore.Store)
	if !ok {
		return fmt.Errorf("context assembly: invalid store type")
	}

	convID := s.config.StateStoreConfig.ConversationID

	if s.turnState != nil {
		s.turnState.ConversationID = convID
		s.turnState.UserID = s.config.StateStoreConfig.UserID
	}

	// Retrieval searches with what the user is asking now, so the turn's
	// first input element is read before the history is assembled. It is
	// forwarded, unchanged, after the history.
	first, query, err := s.peekCurrentInput(ctx, input)
	if err != nil {
		return err
	}

	historyMessages, err := s.loadHistory(ctx, convID, store, query)
	if err != nil {
		return err
	}

	// Warn about large conversations without token budget or context window
	s.warnLargeConversation(historyMessages)

	// Apply default message limit when no explicit context window is set
	historyMessages = s.applyDefaultMessageLimit(historyMessages)

	// Emit history messages
	if err := s.emitHistory(ctx, historyMessages, output); err != nil {
		return err
	}

	if first != nil {
		if err := s.forwardElement(ctx, *first, output); err != nil {
			return err
		}
	}
	return s.forwardInput(ctx, input, output)
}

// peekCurrentInput reads the turn's first input element when retrieval is
// configured, returning it (nil when input is closed or retrieval is off) and
// its user text.
func (s *ContextAssemblyStage) peekCurrentInput(
	ctx context.Context, input <-chan StreamElement,
) (*StreamElement, string, error) {
	if !s.retrievalEnabled() {
		return nil, "", nil
	}
	elem, ok, err := receiveFirst(ctx, input)
	if err != nil || !ok {
		return nil, "", err
	}
	return &elem, userText(elem), nil
}

// loadHistory loads the history to send before the input and places this turn
// against the transcript: from the hot window, summaries and retrieval when the
// store can read partially, or the whole stored conversation otherwise.
func (s *ContextAssemblyStage) loadHistory(
	ctx context.Context, convID string, store statestore.Store, query string,
) ([]types.Message, error) {
	reader, hasReader := s.config.StateStoreConfig.Store.(statestore.MessageReader)
	if !hasReader {
		msgs, err := s.loadFullHistory(ctx, convID, store)
		if err != nil {
			return nil, err
		}
		s.noteTranscript(msgs)
		return msgs, nil
	}
	// The hot window is a subset, so the turn cannot be counted from it.
	// Read the transcript once to place this turn against it (a
	// context-window conversation otherwise reports turn 0 on every
	// guardrail and eval event) and, on the first turn, to index the
	// history stored before it.
	transcript, err := loadTranscript(ctx, store, convID)
	if err != nil {
		return nil, fmt.Errorf("context assembly: %w", err)
	}
	if s.retrievalEnabled() {
		s.backfillOnce.Do(func() { s.indexStoredHistory(ctx, convID, transcript) })
	}
	msgs, err := s.assembleFromReader(ctx, convID, reader, query)
	if err != nil {
		return nil, err
	}
	s.noteTranscript(transcript)
	return msgs, nil
}

// noteTranscript places the turn against the whole transcript, and has the model search all
// the shortened results in it: also those outside the hot window, which retrieval can
// bring back shortened.
func (s *ContextAssemblyStage) noteTranscript(transcript []types.Message) {
	s.turnState.SetTurnIndex(core.CountUserTurns(transcript))
	if s.turnState != nil {
		s.turnState.Shortened = compaction.Shortened(transcript)
	}
}

// loadTranscript returns the conversation's stored messages, or nil when it
// has none stored.
func loadTranscript(ctx context.Context, store statestore.Store, convID string) ([]types.Message, error) {
	state, err := store.Load(ctx, convID)
	if err != nil && !errors.Is(err, statestore.ErrNotFound) {
		return nil, fmt.Errorf("derive turn index: %w", err)
	}
	if state == nil {
		return nil, nil
	}
	return state.Messages, nil
}

// indexStoredHistory adds the messages stored before this stage's first turn
// to the message index, at their positions in the transcript, leaving out
// those the save stage would not index either: an interrupted reply and a
// blocked input turn, which the model may not see again. A message that fails
// to index is logged and skipped; retrieval then cannot bring that one back.
func (s *ContextAssemblyStage) indexStoredHistory(ctx context.Context, convID string, transcript []types.Message) {
	blocked := history.BlockedInputTurns(transcript)
	transcript = compaction.ModelView(transcript) // retrieval finds what it can send
	for i := range transcript {
		if transcript[i].LeavesModelContext() || (len(blocked) > i && blocked[i]) {
			continue
		}
		if err := s.config.MessageIndex.Index(ctx, convID, i, transcript[i]); err != nil {
			logger.Warn("Context assembly: failed to index a stored message",
				"conversation", convID, "turnIndex", i, "error", err)
		}
	}
}

// retrievalEnabled reports whether semantic retrieval is configured.
func (s *ContextAssemblyStage) retrievalEnabled() bool {
	return s.config.MessageIndex != nil && s.config.RetrievalTopK > 0
}

// receiveFirst reads one element from input; ok is false when input is
// already closed.
func receiveFirst(ctx context.Context, input <-chan StreamElement) (elem StreamElement, ok bool, err error) {
	select {
	case elem, ok = <-input:
		return elem, ok, nil
	case <-ctx.Done():
		return StreamElement{}, false, ctx.Err()
	}
}

// userText returns the text of elem's user message, or "" when it carries none
// (audio, a tool result, a resumed turn).
func userText(elem StreamElement) string {
	if elem.Message == nil || elem.Message.Role != core.RoleUser || elem.Meta.FromHistory {
		return ""
	}
	return elem.Message.GetContent()
}

// assembleFromReader uses MessageReader and SummaryAccessor for efficient loading.
func (s *ContextAssemblyStage) assembleFromReader(
	ctx context.Context,
	convID string,
	reader statestore.MessageReader,
	query string,
) ([]types.Message, error) {
	var assembled []types.Message

	// 1. Load summaries (prepended as context)
	if accessor, ok := s.config.StateStoreConfig.Store.(statestore.SummaryAccessor); ok {
		summaries, err := accessor.LoadSummaries(ctx, convID)
		if err != nil {
			return nil, fmt.Errorf("context assembly: failed to load summaries: %w", err)
		}
		for _, summary := range summaries {
			content := fmt.Sprintf("[Conversation summary (turns %d-%d)]: %s",
				summary.StartTurn, summary.EndTurn, summary.Content)
			assembled = append(assembled, types.Message{
				Role:    core.RoleSystem,
				Content: content,
				Source:  core.SourceSummary,
			})
		}
	}

	// 2. Load hot window (recent messages)
	n := s.config.RecentMessages
	if n <= 0 {
		n = 20 // sensible default
	}

	recentMsgs, err := reader.LoadRecentMessages(ctx, convID, n)
	if err != nil {
		if errors.Is(err, statestore.ErrNotFound) {
			return assembled, nil
		}
		return nil, fmt.Errorf("context assembly: failed to load recent messages: %w", err)
	}

	// 3. Semantic retrieval, inserted between summaries and hot window
	if s.retrievalEnabled() {
		retrieved, err := s.retrieveRelevant(ctx, convID, reader, query, recentMsgs)
		if err != nil {
			logger.Warn("Context assembly: semantic retrieval failed, using hot window only",
				"conversation", convID, "error", err)
		} else {
			assembled = append(assembled, retrieved...)
		}
	}

	assembled = append(assembled, recentMsgs...)
	return assembled, nil
}

// retrieveRelevant searches the message index for messages relevant to the current context.
func (s *ContextAssemblyStage) retrieveRelevant(
	ctx context.Context,
	convID string,
	reader statestore.MessageReader,
	query string,
	recentMsgs []types.Message,
) ([]types.Message, error) {
	// Search with the current input; a turn with no user text of its own (a
	// resumed turn, audio) falls back to the last stored user message.
	for i := len(recentMsgs) - 1; query == "" && i >= 0; i-- {
		if recentMsgs[i].Role == core.RoleUser {
			// GetContent, not Content: a user message built from a Send keeps
			// its text in Parts, so Content is empty and retrieval never ran.
			query = recentMsgs[i].GetContent()
			break
		}
	}
	if query == "" {
		return nil, nil
	}

	results, err := s.config.MessageIndex.Search(ctx, convID, query, s.config.RetrievalTopK)
	if err != nil {
		return nil, fmt.Errorf("context assembly: index search failed: %w", err)
	}

	inWindow, err := windowMembership(ctx, convID, reader, recentMsgs)
	if err != nil {
		return nil, err
	}
	kept := slices.DeleteFunc(slices.Clone(results), inWindow)
	// Results arrive by relevance; the model reads them as conversation, so
	// they go back in the order they were said.
	slices.SortStableFunc(kept, func(a, b statestore.IndexResult) int { return cmp.Compare(a.TurnIndex, b.TurnIndex) })

	retrieved := make([]types.Message, 0, len(kept))
	for i := range kept {
		msg := kept[i].Message
		msg.Source = "retrieved"
		retrieved = append(retrieved, msg)
	}

	return retrieved, nil
}

// windowMembership returns whether an index result is a message the hot window
// already holds, which retrieval would repeat. A message is matched by its id
// when the window's messages all carry one. Otherwise results are matched by
// their position in the transcript, against the window's last len(recentMsgs)
// positions; that needs the message count, read after the window, so a
// message another writer appends in between makes the window look one message
// later than it is, and its first message can be repeated.
func windowMembership(
	ctx context.Context, convID string, reader statestore.MessageReader, recentMsgs []types.Message,
) (func(statestore.IndexResult) bool, error) {
	ids := make(map[string]bool, len(recentMsgs))
	for i := range recentMsgs {
		ids[recentMsgs[i].ID()] = true
	}
	if !ids[""] {
		return func(r statestore.IndexResult) bool { return ids[r.Message.ID()] }, nil
	}
	total, err := reader.MessageCount(ctx, convID)
	if err != nil {
		return nil, fmt.Errorf("context assembly: counting messages: %w", err)
	}
	windowStart := total - len(recentMsgs)
	return func(r statestore.IndexResult) bool { return r.TurnIndex >= windowStart }, nil
}

// loadFullHistory loads all messages from state store (fallback path).
func (s *ContextAssemblyStage) loadFullHistory(
	ctx context.Context,
	convID string,
	store statestore.Store,
) ([]types.Message, error) {
	state, err := store.Load(ctx, convID)
	if err != nil && !errors.Is(err, statestore.ErrNotFound) {
		return nil, fmt.Errorf("context assembly: failed to load state: %w", err)
	}

	if state == nil || len(state.Messages) == 0 {
		return nil, nil
	}

	return state.Messages, nil
}

// emitHistory sends history messages to the output channel, as the model was sent
// them (compaction.ModelView); the store has them whole.
func (s *ContextAssemblyStage) emitHistory(
	ctx context.Context,
	messages []types.Message,
	output chan<- StreamElement,
) error {
	messages = compaction.ModelView(messages)
	for i := range messages {
		messages[i].Source = core.SourceStateStore
		elem := NewMessageElement(&messages[i])
		elem.Meta.FromHistory = true
		select {
		case output <- elem:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// warnLargeConversation logs a warning when the conversation has many
// messages and neither a token budget nor an explicit context window is set.
func (s *ContextAssemblyStage) warnLargeConversation(messages []types.Message) {
	if s.config == nil {
		return
	}
	if s.config.HasTokenBudget || s.config.HasContextWindow {
		return
	}
	if len(messages) > s.config.WarningThreshold {
		logger.Warn("Large conversation detected without token budget or context window",
			"message_count", len(messages),
			"threshold", s.config.WarningThreshold,
			"suggestion", "Configure WithTokenBudget or WithContextWindow to manage context size")
	}
}

// applyDefaultMessageLimit truncates messages to DefaultMaxMessages when no
// explicit context window is configured. System messages at the beginning
// are always preserved; only non-system messages are subject to truncation.
func (s *ContextAssemblyStage) applyDefaultMessageLimit(messages []types.Message) []types.Message {
	if s.config == nil || s.config.HasContextWindow {
		return messages
	}
	if len(messages) <= s.config.MaxMessages {
		return messages
	}

	// Separate leading system messages from the rest
	systemCount := 0
	for i := range messages {
		if messages[i].Role == core.RoleSystem {
			systemCount++
		} else {
			break
		}
	}

	systemMsgs := messages[:systemCount]
	conversationMsgs := messages[systemCount:]

	// Keep the most recent conversation messages that fit within the limit
	maxConversation := s.config.MaxMessages - systemCount
	if maxConversation <= 0 {
		// System messages alone exceed the limit; return them all
		return systemMsgs
	}

	if len(conversationMsgs) <= maxConversation {
		return messages
	}

	truncated := len(conversationMsgs) - maxConversation

	logger.Warn("Truncating conversation to default message limit",
		"original_count", len(messages),
		"kept_count", systemCount+maxConversation,
		"truncated_count", truncated,
		"max_messages", s.config.MaxMessages)

	result := make([]types.Message, 0, s.config.MaxMessages)
	result = append(result, systemMsgs...)
	result = append(result, conversationMsgs[truncated:]...)
	return result
}

// forwardInput forwards input elements unchanged. Conversation/user IDs
// are published to TurnState in Process() before this loop runs.
func (s *ContextAssemblyStage) forwardInput(
	ctx context.Context,
	input <-chan StreamElement,
	output chan<- StreamElement,
) error {
	for elem := range input {
		if err := s.forwardElement(ctx, elem, output); err != nil {
			return err
		}
	}
	return nil
}

// forwardElement forwards one input element. This turn's own user message
// completes the count started from the persisted transcript, exactly as
// StateStoreLoadStage does. A resumed turn whose user message is already
// persisted carries no new user element and so does not advance twice.
func (s *ContextAssemblyStage) forwardElement(
	ctx context.Context, elem StreamElement, output chan<- StreamElement,
) error {
	if elem.Message != nil && elem.Message.Role == core.RoleUser && !elem.Meta.FromHistory {
		s.turnState.AdvanceTurn()
	}
	select {
	case output <- elem:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// forwardAll forwards all elements without modification.
func (s *ContextAssemblyStage) forwardAll(
	ctx context.Context,
	input <-chan StreamElement,
	output chan<- StreamElement,
) error {
	for elem := range input {
		select {
		case output <- elem:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}
