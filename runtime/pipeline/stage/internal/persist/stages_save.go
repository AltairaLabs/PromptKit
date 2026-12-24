package persist

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/compaction"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	rtpipeline "github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/history"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// IncrementalSaveConfig configures the IncrementalSaveStage.
type IncrementalSaveConfig struct {
	// StateStoreConfig for accessing the store.
	StateStoreConfig *rtpipeline.StateStoreConfig

	// MessageIndex for indexing new messages. Optional.
	MessageIndex statestore.MessageIndex

	// Summarizer for auto-summarization. Optional.
	Summarizer statestore.Summarizer

	// SummarizeThreshold is the message count above which summarization triggers.
	// Zero disables summarization.
	SummarizeThreshold int

	// SummarizeBatchSize is how many messages to summarize at once. A summary is
	// written only when at least this many messages are unsummarized.
	SummarizeBatchSize int

	// MessageLog, when set, indicates that messages are already persisted per-round
	// by the provider stage's write-through. The save stage skips message append
	// but still handles indexing and summarization.
	MessageLog statestore.MessageLog

	// FlushEachTurn persists the messages collected so far each time a new
	// assistant message passes, instead of once when the input closes. A
	// duplex session's input stays open for the whole session, so without it
	// nothing reaches the store until the session ends: Messages is empty
	// mid-session, a Fork copies nothing, and a session lost to a crash or a
	// pod disruption leaves nothing for ResumeDuplex.
	FlushEachTurn bool

	// PersistReasoning, when false (the default), strips Message.Reasoning before
	// persisting so model reasoning never lands in the conversation store. Set true
	// to retain reasoning in the persisted record.
	PersistReasoning bool
}

// IncrementalSaveStage saves only new messages from the current turn using
// MessageAppender, avoiding the full load+replace+save cycle. When the store
// doesn't implement MessageAppender, it loads the state, appends the new
// messages and writes it back through BulkWriter. A store that implements
// neither makes the stage return an error.
type IncrementalSaveStage struct {
	core.BaseStage
	config    *IncrementalSaveConfig
	turnState *core.TurnState
}

// NewIncrementalSaveStage creates a new incremental save stage.
func NewIncrementalSaveStage(config *IncrementalSaveConfig) *IncrementalSaveStage {
	return &IncrementalSaveStage{
		BaseStage: core.NewBaseStage("incremental_save", core.StageTypeSink),
		config:    config,
	}
}

// NewIncrementalSaveStageWithTurnState creates an incremental save stage that
// also merges TurnState.ProviderRequestMetadata into the persisted state on
// the fallback fullSave path.
func NewIncrementalSaveStageWithTurnState(
	config *IncrementalSaveConfig,
	turnState *core.TurnState,
) *IncrementalSaveStage {
	return &IncrementalSaveStage{
		BaseStage: core.NewBaseStage("incremental_save", core.StageTypeSink),
		config:    config,
		turnState: turnState,
	}
}

// Process collects new messages and appends them incrementally.
func (s *IncrementalSaveStage) Process(
	ctx context.Context,
	input <-chan core.StreamElement,
	output chan<- core.StreamElement,
) error {
	defer close(output)

	if s.config == nil || s.config.StateStoreConfig == nil || s.config.StateStoreConfig.Store == nil {
		return s.passthrough(ctx, input, output)
	}

	// Collect new (non-history) messages while forwarding elements. History
	// messages are dropped from the in-memory slice — they're already in
	// the store and don't need to be re-persisted. Holding them here would
	// scale O(conversation-length) per Send for long conversations.
	collected := s.collectAndForward(ctx, input, output)

	// A canceled turn still saves what it produced — the user's message and
	// any reply the model had started — so persistence runs on a context the
	// cancellation doesn't reach, and the cancellation is returned afterwards.
	// The caller that canceled is waiting on this, so the save is bounded,
	// and the slower follow-up work (indexing and summarizing, both model
	// calls) is left for a turn that was not canceled.
	cancelErr := ctx.Err()
	if cancelErr != nil {
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), canceledSaveTimeout)
		defer cancel()
		ctx = saveCtx
	}

	if err := s.saveCollected(ctx, collected, cancelErr == nil); err != nil {
		return err
	}
	return cancelErr
}

// canceledSaveTimeout bounds persisting a canceled turn. A variable so tests
// need not wait it out.
var canceledSaveTimeout = 10 * time.Second

// saveCollected persists the messages a turn produced and, when followUp is
// set, indexes and summarizes them.
func (s *IncrementalSaveStage) saveCollected(
	ctx context.Context, collected *incrementalCollectedData, followUp bool,
) error {
	if len(collected.messages) == 0 {
		return nil
	}

	convID := s.config.StateStoreConfig.ConversationID

	// Strip model reasoning before persistence unless explicitly retained, so it
	// never lands in the conversation store (default off).
	toPersist := collected.messages
	if !s.config.PersistReasoning {
		toPersist = types.StripReasoning(toPersist)
	}

	// When MessageLog is NOT active, persist messages via the store.
	// When MessageLog IS active, messages are already persisted per-round
	// by the provider stage write-through — skip message append.
	storedFrom := -1
	if s.config.MessageLog == nil {
		if s.config.MessageIndex != nil {
			storedFrom = s.storedMessageCount(ctx, convID)
		}
		if err := s.persistMessages(ctx, convID, toPersist); err != nil {
			return err
		}
	}

	if !followUp {
		return nil
	}

	// Index and summarize regardless of persistence path
	if s.config.MessageIndex != nil {
		s.indexNewMessages(ctx, convID, collected.messages, storedFrom)
	}
	if s.config.Summarizer != nil && s.config.SummarizeThreshold > 0 {
		s.maybeSummarize(ctx, convID)
	}

	return nil
}

// persistMessages saves new messages to the store via MessageAppender or
// the BulkWriter fallback (Load + append-to-state + Save).
func (s *IncrementalSaveStage) persistMessages(
	ctx context.Context,
	convID string,
	newMessages []types.Message,
) error {
	if appender, ok := s.config.StateStoreConfig.Store.(statestore.MessageAppender); ok {
		if err := appender.AppendMessages(ctx, convID, newMessages); err != nil {
			return fmt.Errorf("incremental save: failed to append messages: %w", err)
		}
		return nil
	}
	return s.fullSave(ctx, newMessages)
}

// incrementalCollectedData holds data collected during processing.
type incrementalCollectedData struct {
	// messages contains only the new (non-history) messages produced by
	// this Send. History elements coming through the stream are filtered
	// out at collect time so we don't duplicate the conversation in memory.
	messages []types.Message
}

// collectAndForward collects new messages while forwarding all elements.
// Messages whose Source is "statestore", "summary", or "retrieved" are
// considered history and are forwarded but not collected — they're
// already persisted upstream.
//
// It reads the input to the end even after ctx is canceled. A failed turn
// emits its partial reply after the cancellation, and stopping early would
// both lose that reply and block the stage sending it.
func (s *IncrementalSaveStage) collectAndForward(
	ctx context.Context,
	input <-chan core.StreamElement,
	output chan<- core.StreamElement,
) *incrementalCollectedData {
	collected := &incrementalCollectedData{}
	var fwd core.CancelForwarder

	for elem := range input {
		newMessage := IsTranscriptMessage(&elem)
		if newMessage {
			// The message is stored with its stable id, and goes on carrying
			// it, so what follows this stage (the caller's Response) reads the
			// id the history holds. A copy: the message may be the caller's.
			stamped := types.EnsureMessageID(*elem.Message)
			elem.Message = &stamped
			collected.messages = append(collected.messages, stamped)
		}

		// Error elements skip the turn flush. Like every element, they are
		// offered only for a bounded time once ctx is done, so a caller that
		// stopped reading does not block the stage.
		if elem.Error != nil {
			fwd.Forward(ctx, output, elem)
			continue
		}

		// The turn is stored before its assistant message goes on, so what
		// follows this stage (the caller, the conversation's per-turn evals and
		// session hooks) finds the turn in the transcript when the message
		// reaches it. A caller transcript that arrives after the reply to it
		// (LateTranscript) completes that turn: it is stored the same way.
		if newMessage && s.config.FlushEachTurn &&
			(elem.Message.Role == core.RoleAssistant || elem.Meta.LateTranscript) {
			s.flushTurn(ctx, collected)
		}

		fwd.Forward(ctx, output, elem)
	}
	return collected
}

// flushTurn persists what the turn collected so far and starts a new batch. A
// failed write is logged and the messages are kept for the final save, so
// nothing is lost to a transient store error.
func (s *IncrementalSaveStage) flushTurn(ctx context.Context, collected *incrementalCollectedData) {
	if err := s.saveCollected(ctx, collected, ctx.Err() == nil); err != nil {
		logger.Warn("Incremental save: persisting a turn mid-session failed; will retry at session end",
			"conversation", s.config.StateStoreConfig.ConversationID, "error", err)
		return
	}
	collected.messages = nil
}

// IsTranscriptMessage reports whether the save stage stores elem's Message in
// the transcript: a message this pipeline produced (not history loaded from
// the store, a summary or a retrieved message) that is not held for playout.
// A held Message is stored from its PlayoutRelease element instead. A stage
// after the save stage counts these to know how far the transcript reaches.
func IsTranscriptMessage(elem *core.StreamElement) bool {
	return elem.Message != nil && !elem.Meta.PlayoutHeld && core.IsNewMessage(elem.Message)
}

// fullSave appends the new messages to the existing state and writes via
// BulkWriter. This path is reached only when the store does not implement
// MessageAppender; persistence requires the store to also implement
// BulkWriter (otherwise the state is fundamentally unwritable and the
// stage errors clearly).
func (s *IncrementalSaveStage) fullSave(ctx context.Context, newMessages []types.Message) error {
	store, ok := s.config.StateStoreConfig.Store.(statestore.Store)
	if !ok {
		return fmt.Errorf("incremental save: invalid store type")
	}
	bulkWriter, ok := s.config.StateStoreConfig.Store.(statestore.BulkWriter)
	if !ok {
		return fmt.Errorf(
			"incremental save: store implements neither MessageAppender nor BulkWriter — cannot persist state")
	}

	convID := s.config.StateStoreConfig.ConversationID
	state, err := store.Load(ctx, convID)
	if err != nil && !errors.Is(err, statestore.ErrNotFound) {
		return fmt.Errorf("incremental save: failed to load state: %w", err)
	}

	if state == nil {
		state = &statestore.ConversationState{
			ID:       convID,
			UserID:   s.config.StateStoreConfig.UserID,
			Messages: make([]types.Message, 0, len(newMessages)),
			Metadata: make(map[string]any),
		}
	}

	// Append the new messages to whatever was already in the store —
	// the stage no longer collects history into memory, so this is the
	// only path that knows the full message set.
	state.Messages = append(state.Messages, newMessages...)

	if state.Metadata == nil {
		state.Metadata = make(map[string]any)
	}

	if s.turnState != nil {
		for k, v := range s.turnState.ProviderRequestMetadata {
			state.Metadata[k] = v
		}
	}

	// Re-load summaries before Save: a typed SaveSummary call may have
	// landed between our Load and Save (e.g., from maybeSummarize on a
	// different goroutine, or a future parallel compaction stage). The
	// snapshot we Loaded would otherwise clobber it.
	if accessor, ok := s.config.StateStoreConfig.Store.(statestore.SummaryAccessor); ok {
		summaries, sumErr := accessor.LoadSummaries(ctx, convID)
		if sumErr != nil {
			return fmt.Errorf("incremental save: failed to reload summaries: %w", sumErr)
		}
		state.Summaries = summaries
	}

	return bulkWriter.Save(ctx, state)
}

// storedMessageCount returns how many messages the conversation holds, or -1
// when the store cannot say. Read before the turn's append, it is a position
// the turn's messages are stored at or after.
func (s *IncrementalSaveStage) storedMessageCount(ctx context.Context, convID string) int {
	reader, ok := s.config.StateStoreConfig.Store.(statestore.MessageReader)
	if !ok {
		return -1
	}
	count, err := reader.MessageCount(ctx, convID)
	if err != nil {
		return -1
	}
	return count
}

// indexNewMessages indexes new messages in the message index. storedFrom is
// the message count read before the turn's append, a position at or before the
// first of them in the transcript, or -1 when there is none: the count could
// not be read, or the provider stage's MessageLog stored the messages.
func (s *IncrementalSaveStage) indexNewMessages(
	ctx context.Context,
	convID string,
	messages []types.Message,
	storedFrom int,
) {
	turnIndex := s.storedTurnIndices(ctx, convID, messages, storedFrom)

	blocked := history.BlockedInputTurns(messages)
	messages = compaction.ModelView(messages) // retrieval finds what it can send
	for i := range messages {
		// An interrupted reply is a fragment the model never finished (unless
		// it is what a caller heard of a spoken reply, which model context
		// keeps), and a blocked input turn is one the model may not see;
		// indexing either would let retrieval put it back into model context.
		if messages[i].LeavesModelContext() || (len(blocked) > i && blocked[i]) {
			continue
		}
		idx, ok := turnIndex(i)
		if !ok {
			logger.Warn("Incremental save: message not found where it was stored, not indexing it",
				"conversation", convID, "message", messages[i].ID())
			continue
		}
		if err := s.config.MessageIndex.Index(ctx, convID, idx, messages[i]); err != nil {
			logger.Warn("Incremental save: failed to index message",
				"conversation", convID, "turnIndex", idx, "error", err)
		}
	}
}

// storedTurnIndices returns a function giving the transcript position of
// messages[i], which the turn has just stored. They are the last
// len(messages) messages only while nothing else writes to the conversation:
// another writer's append after them moves them back. So each message is
// found in a stored tail read together with the count it ends at, and one
// that is not there has no position: indexing it at a guessed one would point
// retrieval at another message. The tail reaches back to storedFrom, or
// len(messages) when storedFrom is unknown; when that misses a message, it is
// read once more, twice as far back. A store that cannot read messages back
// puts the turn at position 0, as it always has.
func (s *IncrementalSaveStage) storedTurnIndices(
	ctx context.Context, convID string, messages []types.Message, storedFrom int,
) func(i int) (int, bool) {
	reader, ok := s.config.StateStoreConfig.Store.(statestore.MessageReader)
	if !ok {
		return func(i int) (int, bool) { return i, true }
	}
	size := func(count int) int {
		if storedFrom < 0 {
			return len(messages)
		}
		return count - storedFrom
	}
	positions, err := locateStored(ctx, reader, convID, messages, size)
	if err != nil || slices.Contains(positions, -1) {
		wider := func(count int) int { return readBackWidening * size(count) }
		positions, err = locateStored(ctx, reader, convID, messages, wider)
	}
	if err != nil {
		logger.Warn("Incremental save: could not read back the stored messages for indexing",
			"conversation", convID, "error", err)
		return func(int) (int, bool) { return 0, false }
	}
	return func(i int) (int, bool) { return positions[i], positions[i] >= 0 }
}

// readBackWidening is how many times further back the second read-back of a
// turn's messages reaches than the first.
const readBackWidening = 2

// locateStored reads the last size(count) messages of the conversation and
// returns the position of each of messages in it, -1 for one not found. The
// turn's messages are matched from the end of the tail backward, in order, so
// each is the latest stored message that matches it.
func locateStored(
	ctx context.Context, reader statestore.MessageReader, convID string,
	messages []types.Message, size func(count int) int,
) ([]int, error) {
	count, err := reader.MessageCount(ctx, convID)
	if err != nil {
		return nil, fmt.Errorf("counting messages: %w", err)
	}
	// At least one message: a store may read a tail of none as the whole
	// conversation.
	tail, err := tailAtCount(ctx, reader, convID, count, max(size(count), 1))
	if err != nil {
		return nil, err
	}
	positions := make([]int, len(messages))
	j := len(tail) - 1
	for i := len(messages) - 1; i >= 0; i-- {
		positions[i] = -1
		for k := j; k >= 0; k-- {
			if isStoredCopy(&tail[k], &messages[i]) {
				positions[i] = count - len(tail) + k
				j = k - 1
				break
			}
		}
	}
	return positions, nil
}

// isStoredCopy reports whether stored is the stored copy of msg: the same id,
// or, from a store that keeps no ids, the same role and text.
func isStoredCopy(stored, msg *types.Message) bool {
	if id := stored.ID(); id != "" {
		return id == msg.ID()
	}
	return stored.Role == msg.Role && stored.GetContent() == msg.GetContent()
}

// errTailMoved reports a message tail that does not end at the count it was
// read for.
var errTailMoved = errors.New("the conversation changed while its messages were read")

// tailAtCount returns the last n messages of a conversation whose message
// count was count when the caller read it. MessageCount and LoadRecentMessages
// are separate reads, so a message appended between them (another writer on
// the same conversation) shifts the tail by the appended messages while
// keeping its length. The count is read again after the tail: when it moved,
// or the tail is not n long, the tail does not end where the caller's count
// says, and errTailMoved is returned instead.
//
// The two counts agreeing shows only that the count is where it was, not that
// nothing changed: a write that shortens the conversation (a BulkWriter.Save
// or a history replacement) together with an append that brings it back to
// the same count is not detected. Comparing ids would need a read of the
// conversation before the count, which this check does without.
func tailAtCount(
	ctx context.Context, reader statestore.MessageReader, convID string, count, n int,
) ([]types.Message, error) {
	tail, err := reader.LoadRecentMessages(ctx, convID, n)
	if err != nil {
		return nil, fmt.Errorf("loading the last %d messages: %w", n, err)
	}
	after, err := reader.MessageCount(ctx, convID)
	if err != nil {
		return nil, fmt.Errorf("counting messages: %w", err)
	}
	if after != count || len(tail) != n {
		return nil, fmt.Errorf("%w: asked for the last %d of %d messages, got %d with %d stored",
			errTailMoved, n, count, len(tail), after)
	}
	return tail, nil
}

// summaryBatch returns the first n messages of tail as a summary may see them:
// as the model was sent them (compaction.ModelView), and without interrupted
// replies or blocked input turns. Blocked turns are found
// on the whole tail before interrupted replies are taken out (see
// history.WithoutInterrupted), so a batch ending between a blocked request and the
// reply that marks it still leaves the request out.
func summaryBatch(tail []types.Message, n int) []types.Message {
	var blocked []bool
	if mask := history.BlockedInputTurns(tail); mask != nil {
		blocked = mask[:n]
	}
	return compaction.ModelView(types.ExcludeInterrupted(history.WithoutMasked(tail[:n], blocked)))
}

// maybeSummarize checks if summarization is needed and triggers it.
func (s *IncrementalSaveStage) maybeSummarize(ctx context.Context, convID string) {
	reader, ok := s.config.StateStoreConfig.Store.(statestore.MessageReader)
	if !ok {
		logger.Warn("Auto-summarize: store does not implement MessageReader, skipping",
			"conversation", convID)
		return
	}

	count, err := reader.MessageCount(ctx, convID)
	if err != nil {
		logger.Warn("Auto-summarize: failed to get message count",
			"conversation", convID, "error", err)
		return
	}
	if count <= s.config.SummarizeThreshold {
		return
	}

	accessor, ok := s.config.StateStoreConfig.Store.(statestore.SummaryAccessor)
	if !ok {
		logger.Warn("Auto-summarize: store does not implement SummaryAccessor, skipping",
			"conversation", convID)
		return
	}

	// Determine how many messages are unsummarized
	summaries, err := accessor.LoadSummaries(ctx, convID)
	if err != nil {
		logger.Warn("Auto-summarize: failed to load summaries",
			"conversation", convID, "error", err)
		return
	}

	lastSummarizedTurn := 0
	for _, sum := range summaries {
		if sum.EndTurn > lastSummarizedTurn {
			lastSummarizedTurn = sum.EndTurn
		}
	}

	unsummarized := count - lastSummarizedTurn
	if unsummarized < s.config.SummarizeBatchSize {
		return
	}

	// Load only the unsummarized tail via MessageReader. We hit this path
	// only when reader is non-nil (asserted at the top of the function),
	// so avoid the legacy Store.Load that deep-copies the entire history.
	// The tail must end at count: a tail that does not starts somewhere other
	// than lastSummarizedTurn, and a summary of it would claim turns it did
	// not summarize, and replace them in model context. The next turn tries
	// again.
	tail, err := tailAtCount(ctx, reader, convID, count, unsummarized)
	if err != nil {
		logger.Warn("Auto-summarize: could not read the unsummarized messages, skipping",
			"conversation", convID, "error", err)
		return
	}

	// unsummarized is at least one batch (checked above), so the batch fits.
	endTurn := lastSummarizedTurn + s.config.SummarizeBatchSize

	// tail covers messages [lastSummarizedTurn, count). Slice off the
	// SummarizeBatchSize prefix to get the oldest unsummarized batch.
	// The summary replaces these turns in model context, so it must not carry
	// interrupted fragments or blocked input turns the model is otherwise never
	// shown. The turn range still covers them. Blocked turns are found on the
	// whole tail, so a batch that ends between a blocked user message and its
	// canned reply still leaves the user message out.
	batch := summaryBatch(tail, endTurn-lastSummarizedTurn)
	content, err := s.config.Summarizer.Summarize(ctx, batch)
	if err != nil {
		logger.Error("Auto-summarize: summarization failed",
			"conversation", convID, "startTurn", lastSummarizedTurn, "endTurn", endTurn, "error", err)
		return
	}

	summary := statestore.Summary{
		StartTurn: lastSummarizedTurn,
		EndTurn:   endTurn,
		Content:   content,
	}

	if err := accessor.SaveSummary(ctx, convID, summary); err != nil {
		logger.Error("Auto-summarize: failed to save summary",
			"conversation", convID, "startTurn", summary.StartTurn, "endTurn", summary.EndTurn, "error", err)
	} else {
		logger.Info("Auto-summarize: created summary",
			"conversation", convID, "startTurn", summary.StartTurn, "endTurn", summary.EndTurn)
	}
}

// passthrough forwards all input elements without saving. Like the saving
// path, it reads the input to the end after ctx is canceled, so a canceled
// turn's partial reply and error still reach the caller; see CancelForwarder.
func (s *IncrementalSaveStage) passthrough(
	ctx context.Context,
	input <-chan core.StreamElement,
	output chan<- core.StreamElement,
) error {
	var fwd core.CancelForwarder
	for elem := range input {
		fwd.Forward(ctx, output, elem)
	}
	return ctx.Err()
}
