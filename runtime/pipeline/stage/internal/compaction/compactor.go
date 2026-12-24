package compaction

import (
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tokenizer"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

const (
	defaultCompactThreshold = 0.70
	// defaultTargetShare is the default Target as a share of the threshold.
	defaultTargetShare    = 0.5 / defaultCompactThreshold
	defaultPinRecentCount = 4
	// DefaultBudgetTokens is the default context window budget for compaction.
	DefaultBudgetTokens = 128000 // sensible default for modern models
	// CompactedMarker tags a folded message, so no rule folds it again.
	CompactedMarker = "compacted"
)

// CompactResult contains the output of a compaction pass.
type CompactResult struct {
	Messages        []types.Message
	OriginalTokens  int
	CompactedTokens int
	MessagesFolded  int
	// RemovedIndices are the positions, in the messages Compact was given,
	// of the messages it removed (in ascending order); nil when it removed
	// none or does not report them. The provider stage uses them to keep its
	// message-log bookkeeping in step.
	RemovedIndices []int
}

// CompactionStrategy is the top-level interface for context compaction.
// Called by ProviderStage between tool loop rounds. Implementations must
// be safe for concurrent use if the provider stage is used concurrently
// across conversations (each conversation has its own message slice).
type CompactionStrategy interface {
	Compact(messages []types.Message, lastInputTokens int) CompactResult
	// TokenBudget returns the configured token budget for event emission.
	TokenBudget() int
}

// CompactionRule transforms individual messages during compaction.
// Rules are applied in order to each compactable message outside the
// pinned window. The first rule whose CanFold returns true wins.
type CompactionRule interface {
	Name() string
	// CanFold reports whether this rule can compact the message at idx.
	CanFold(msg *types.Message, idx int, ctx *CompactionContext) bool
	// Fold returns the compacted content for the message, plus indices of
	// additional messages to remove (e.g., the preceding assistant message
	// in a pair collapse). Return nil for no additional removals.
	Fold(msg *types.Message, idx int, ctx *CompactionContext) (string, []int)
}

// CompactionContext provides read-only context to rules.
type CompactionContext struct {
	Messages    []types.Message // full message slice (read-only view of the copy)
	PinBoundary int             // messages at/after this index are pinned
	Budget      int             // target token count
	Current     int             // current estimated token count
}

var _ CompactionStrategy = (*ContextCompactor)(nil)

// ContextCompactor is the default CompactionStrategy. It applies rules in
// order to fold stale messages, once the context is over Threshold of the token
// budget, until it is down to Target.
// Deterministic, zero LLM calls.
type ContextCompactor struct {
	// BudgetTokens is the context window size. When 0, compaction is disabled.
	BudgetTokens int

	// Threshold is the fraction of BudgetTokens above which compaction triggers.
	// Default: 0.70 (compact when usage exceeds 70% of budget).
	Threshold float64

	// Target is the fraction of BudgetTokens a compaction folds down to, or somewhat
	// more when the system prompt, the tools and the pinned messages, which it cannot
	// fold, take much of the budget. Each one
	// changes the start of the conversation, which the provider then has to read
	// uncached, so folding well below Threshold makes them rare. A lower target
	// costs less and folds more tool results away. A target of Threshold or more
	// folds only down to Threshold, and so on nearly every round after that.
	// Default: five sevenths of Threshold (0.50 when that is unset too).
	Target float64

	// PinRecentCount is the number of recent messages to preserve verbatim.
	// Default: 4 (2 round-trips).
	PinRecentCount int

	// Rules are applied in order; first match wins. When nil/empty,
	// defaults to [FoldToolResults()].
	Rules []CompactionRule

	// BudgetFromProvider marks BudgetTokens as the context window of the
	// provider the turn runs on, rather than a fixed number: ForProvider then
	// re-budgets for whichever provider a round runs on after a workflow
	// handoff switches it.
	BudgetFromProvider bool

	// counter estimates for the provider of the round (ForProvider), as the input
	// Compact is given does. nil is the default estimate.
	counter *tokenizer.HeuristicTokenCounter
}

// count estimates the tokens of messages.
func (c *ContextCompactor) count(messages []types.Message) int {
	if c.counter == nil {
		return tokenizer.CountMessageTokensDefault(messages)
	}
	return c.counter.CountMessageTokens(messages)
}

// ProviderBudgetedCompaction is a CompactionStrategy whose budget follows the
// provider a round runs on. ForProvider returns the strategy for p.
type ProviderBudgetedCompaction interface {
	CompactionStrategy
	ForProvider(p providers.Provider) CompactionStrategy
}

// BudgetTokensFor returns p's context window, or DefaultBudgetTokens when it
// reports none.
func BudgetTokensFor(p providers.Provider) int {
	if cwp, ok := p.(providers.ContextWindowProvider); ok {
		if v := cwp.MaxContextTokens(); v > 0 {
			return v
		}
	}
	return DefaultBudgetTokens
}

// ForProvider implements ProviderBudgetedCompaction. It returns a copy that counts tokens
// as for p's model and, with BudgetFromProvider, is budgeted for p's context window; or c
// itself when neither differs.
func (c *ContextCompactor) ForProvider(p providers.Provider) CompactionStrategy {
	// A zero budget means compaction is off, and stays off.
	if c == nil || p == nil || c.BudgetTokens <= 0 {
		return c
	}
	budget, family := c.BudgetTokens, tokenizer.GetModelFamily(p.Model())
	if c.BudgetFromProvider {
		budget = BudgetTokensFor(p)
	}
	if budget == c.BudgetTokens && family == tokenizer.ModelFamilyDefault {
		return c
	}
	cp := *c
	cp.BudgetTokens = budget
	if family != tokenizer.ModelFamilyDefault {
		cp.counter = tokenizer.NewHeuristicTokenCounter(family)
	}
	return &cp
}

// TokenBudget implements CompactionStrategy.
func (c *ContextCompactor) TokenBudget() int {
	if c == nil {
		return 0
	}
	return c.BudgetTokens
}

// Compact applies rules to fold stale messages, once they are over the threshold,
// until they are down to the target.
// lastInputTokens is the round's whole input (messages, system prompt and
// tool definitions) when known; 0 counts the messages alone.
// Safe to call on a nil receiver (returns messages unchanged).
func (c *ContextCompactor) Compact(messages []types.Message, lastInputTokens int) CompactResult {
	noOp := CompactResult{Messages: messages}
	if c == nil || c.BudgetTokens <= 0 || len(messages) == 0 {
		return noOp
	}

	threshold, pinCount := c.effectiveThresholdAndPin()

	budget := int(float64(c.BudgetTokens) * threshold)

	originalTokens := lastInputTokens
	if originalTokens <= 0 {
		originalTokens = c.count(messages)
	}
	if originalTokens <= budget {
		return noOp
	}

	pinBoundary := len(messages) - pinCount
	if pinBoundary < 0 {
		pinBoundary = 0
	}

	compacted := make([]types.Message, len(messages))
	copy(compacted, messages)

	rules := c.Rules
	if rules == nil {
		rules = []CompactionRule{FoldToolResults()}
	}

	ctx := &CompactionContext{
		Messages:    compacted,
		PinBoundary: pinBoundary,
		Budget:      int(float64(c.BudgetTokens) * c.effectiveTarget(threshold)),
		Current:     originalTokens,
	}

	// What cannot be folded (the system prompt, the tools, the pinned messages, and
	// others no rule folds, such as one with a document) may be over the target by
	// itself. The target is therefore taken of the rest: it is Target when all can be
	// folded, and nearer the threshold the less can.
	target := budget
	if fixed := originalTokens - c.foldableTokens(rules, compacted[:pinBoundary], ctx); fixed < budget {
		target = fixed + int(float64(budget-fixed)*c.effectiveTarget(threshold)/threshold)
	}
	ctx.Budget = target

	totalTokens := originalTokens
	messagesFolded := 0
	removed := map[int]bool{}

	for i := 0; i < pinBoundary && totalTokens > target; i++ {
		if removed[i] {
			continue
		}
		msg := &compacted[i]

		ctx.Current = totalTokens

		matchedRule := firstFoldableRule(rules, msg, i, ctx)
		if matchedRule == nil {
			continue
		}

		beforeTokens := c.count([]types.Message{*msg})
		folded, extraRemovals := matchedRule.Fold(msg, i, ctx)
		applyFold(msg, folded)
		afterTokens := c.count([]types.Message{*msg})
		totalTokens -= beforeTokens - afterTokens
		messagesFolded++

		// Handle additional removals (e.g., pair collapse removes the assistant msg)
		removedTokens, removedCount := c.markExtraRemovals(extraRemovals, pinBoundary, removed, compacted)
		totalTokens -= removedTokens
		messagesFolded += removedCount
	}

	// Build final message slice, excluding removed indices
	var removedIndices []int
	if len(removed) > 0 {
		compacted, removedIndices = dropRemoved(compacted, removed)
	}

	if messagesFolded > 0 {
		logger.Debug("Context compacted",
			"original_tokens", originalTokens,
			"compacted_tokens", totalTokens,
			"messages_folded", messagesFolded,
			"budget", budget,
			"target", target)
	}

	return CompactResult{
		Messages:        compacted,
		OriginalTokens:  originalTokens,
		CompactedTokens: totalTokens,
		MessagesFolded:  messagesFolded,
		RemovedIndices:  removedIndices,
	}
}

// effectiveThresholdAndPin returns the configured threshold and pin count,
// substituting the defaults for unset (non-positive) values.
func (c *ContextCompactor) effectiveThresholdAndPin() (threshold float64, pinCount int) {
	threshold = c.Threshold
	if threshold <= 0 {
		threshold = defaultCompactThreshold
	}
	pinCount = c.PinRecentCount
	if pinCount <= 0 {
		pinCount = defaultPinRecentCount
	}
	return threshold, pinCount
}

// effectiveTarget returns the configured target, or the default for the threshold
// when unset (non-positive). It is never above the threshold.
func (c *ContextCompactor) effectiveTarget(threshold float64) float64 {
	if c.Target <= 0 {
		return threshold * defaultTargetShare
	}
	return min(c.Target, threshold)
}

// foldableTokens returns the tokens of the messages a rule can fold, and of the calls to
// tools, which a rule may remove with the result it folds (CollapsePairs).
func (c *ContextCompactor) foldableTokens(
	rules []CompactionRule, messages []types.Message, ctx *CompactionContext,
) int {
	tokens := 0
	for i := range messages {
		if len(messages[i].ToolCalls) > 0 || firstFoldableRule(rules, &messages[i], i, ctx) != nil {
			tokens += c.count(messages[i : i+1])
		}
	}
	return tokens
}

// firstFoldableRule returns the first rule that can fold msg, or nil.
func firstFoldableRule(
	rules []CompactionRule, msg *types.Message, idx int, ctx *CompactionContext,
) CompactionRule {
	for _, rule := range rules {
		if rule.CanFold(msg, idx, ctx) {
			return rule
		}
	}
	return nil
}

// markExtraRemovals records a fold's additional removals (in range of the
// unpinned prefix and not already removed) in removed, returning the tokens
// they freed and how many were newly removed.
func (c *ContextCompactor) markExtraRemovals(
	extraRemovals []int, pinBoundary int, removed map[int]bool, compacted []types.Message,
) (freedTokens, count int) {
	for _, ri := range extraRemovals {
		if ri >= 0 && ri < pinBoundary && !removed[ri] {
			removed[ri] = true
			freedTokens += c.count(
				[]types.Message{compacted[ri]})
			count++
		}
	}
	return freedTokens, count
}

// dropRemoved returns compacted without the removed indices, plus those
// indices in ascending order.
func dropRemoved(compacted []types.Message, removed map[int]bool) (final []types.Message, removedIndices []int) {
	final = make([]types.Message, 0, len(compacted)-len(removed))
	for i := range compacted {
		if removed[i] {
			removedIndices = append(removedIndices, i)
			continue
		}
		final = append(final, compacted[i])
	}
	return final, removedIndices
}

// applyFold sets the folded content on a message, updating both Content
// and ToolResult.Parts so that GetContent() returns the folded text. msg is
// Compact's copy, but its ToolResult points at the caller's: the fold goes on
// a copy of the tool result, so the message the caller was given (and may
// have handed on, to a stream's consumer for one) keeps its result whole.
func applyFold(msg *types.Message, folded string) {
	msg.Content = folded
	msg.Parts = nil
	if msg.ToolResult != nil {
		result := *msg.ToolResult
		result.Parts = []types.ContentPart{
			{Type: types.ContentTypeText, Text: &folded},
		}
		msg.ToolResult = &result
	}
}
