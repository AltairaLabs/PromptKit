package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/compaction"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/heard"
	hist "github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/history"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/selection"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tokenizer"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/toolset"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

const (
	// DefaultMaxRounds is the round limit of a tool loop whose policy sets none.
	DefaultMaxRounds            = 50
	defaultMaxParallelToolCalls = 10
	defaultMaxIdenticalCalls    = 3
	toolChoiceAuto              = "auto"
	toolChoiceRequired          = "required"
	toolChoiceAny               = "any" // Claude's name for a required call
	// ToolChoiceNone is the tool_choice that offers the model no tools.
	ToolChoiceNone = "none"

	// selectionKindTool is the selection.Query Kind for tool selection.
	selectionKindTool = "tool"

	// HookDeniedError fields for provider hook denials (BeforeCall/AfterCall).
	providerHookName       = "provider_hook"
	providerHookTypeBefore = "provider_before"
	providerHookTypeAfter  = "provider_after"
)

// ProviderStage implementation notes:
// - ✅ Multi-round tool execution with automatic tool result handling
// - ✅ Tool execution via toolRegistry.ExecuteCallAsyncAdmitted(), which hands
//      each executor the whole call (ID, arguments and the caller)
// - ✅ Human-in-the-loop approval gate via ProviderConfig.ApprovalChecker: a
//      held call is surfaced pending (ErrToolsPending / PendingTools metadata)
//      and the pipeline suspends until the caller resolves it; in streaming
//      mode the turn ends there and the answers continue it (streaming_hold.go)

// ProviderStage executes LLM calls and handles tool execution.
//
// With ProviderConfig.Streaming unset it runs in request/response mode: it reads
// its input to the end, calls the model, runs the tool loop, and emits the
// resulting messages. With Streaming set it fires on each EndOfTurn element and
// stays open for the next turn.
//
// In request/response mode a failed call makes the stage emit the error as an
// error element and return it, so the caller receives the provider's error as
// the provider returned it, not wrapped in a *StageError. A tool loop that
// reaches its round limit ends the same way with a *MaxRoundsError. In streaming
// mode a failed turn emits the error element and the stage stays open for the
// next turn. A streaming turn whose tool round holds calls for the caller (an
// approval, a deferred client tool) is not failed: it ends with the held calls
// on a PendingTools element, and an element carrying their answers
// (ElementMetadata.ToolResultMessages) continues it. If an upstream stage
// failed the turn, the stage forwards that failure and does not call the
// model.
type ProviderStage struct {
	core.BaseStage
	provider     providers.Provider
	toolRegistry *tools.Registry
	toolPolicy   *pipeline.ToolPolicy
	config       *ProviderConfig
	emitter      *events.Emitter // Optional event emitter for provider call events
	hookRegistry *hooks.Registry // Optional hook registry for policy enforcement
	// turnState is the per-Turn shared state. SystemPrompt, AllowedTools,
	// and ProviderRequestMetadata are sourced from it. Nil-safe (the
	// stage emits an empty system prompt and no allowed tools).
	turnState *core.TurnState
	// promptTask is the prompt task the model is currently invoked for: the
	// task the turn started on, updated when a workflow handoff switches
	// state mid-turn. Read by provider hooks to find the prompt declaration.
	promptTask atomic.Value // string
	// active is what the model is invoked on next: the provider and the
	// max_tokens/temperature. Each execution starts on the stage's own; a
	// workflow handoff to a state whose prompt runs elsewhere swaps
	// it mid-turn, as promptTask is swapped. Read through callProvider,
	// callMaxTokens and callTemperature, never s.provider directly.
	active atomic.Pointer[activeCall]
	// stateResolver advances workflow state between tool-loop rounds, so a
	// transition's destination state generates the next round instead of the
	// turn ending with the origin state still in control. Nil for
	// non-workflow runs. See state_handoff.go.
	stateResolver WorkflowStateResolver
	// cutUsageWait overrides how long a round an output guardrail cut waits
	// for its stream's usage (awaitCutUsage); zero is the default.
	cutUsageWait time.Duration
	// offers is the stage's offer state: the tool names handed to the provider
	// across this turn's rounds, stamped onto each assistant message and reset
	// per turn by newToolLoop (see ToolRunner.ResetOffered), and the
	// fingerprint of the tools array last built. Every runner the stage builds
	// shares it. Created by the constructor, or on first use (offerState).
	//
	// Held behind a pointer deliberately: a map field of its own would make
	// ProviderStage non-comparable, which is an incompatible API change for a
	// published exported type and blocks every subsequent minor release.
	offers *ToolOffer

	// offerHistory is what tool.offer.rebuilt compares each call's tools
	// array against: ProviderConfig.ToolOfferHistory, or the stage's own,
	// created on first use (offerLog).
	offerHistory *ToolOfferHistory

	// toolsDropped is set once warnToolsDropped has logged.
	toolsDropped atomic.Bool

	// streamTurn is the caller turn a continuous-mode turn being fired
	// answers, plus one (0 outside one): see fireStreamingTurn.
	streamTurn atomic.Int64

	// callRate counts the calls admitted under ToolPolicy.MaxCallsPerMinute,
	// per conversation and tool, across turns. A pointer for the same reason
	// as offeredTools.
	callRate *CallRateWindow

	// toolLoadingWarned records that the stage logged that ToolLoading is
	// ignored beside a toolset (warnToolLoadingIgnored).
	toolLoadingWarned atomic.Bool

	// toolSearchWarned records that the stage logged that its provider has no
	// tool search (deferTools).
	toolSearchWarned atomic.Bool

	// toolsetLimits is the registry whose limits a toolset call runs under
	// when the stage has no registry: one with no limits of its own, made on
	// first use (runner).
	toolsetLimits *tools.Registry
}

// turnIndex is the 0-based index of the turn being processed, as every host
// sees it: ProviderRequest.TurnIndex, ValidationEventData.TurnIndex and
// BlockedMessage.TurnIndex. 0 is the conversation's first turn, as on the
// realtime path (DuplexProviderStage.hookTurnIndex), and is also what a turn
// reports when no state store established one.
//
// TurnState holds the 1-based number of the turn, which the state-store load
// stage derives from the persisted transcript. There is deliberately no local
// counter to fall back on: counting executions here would be right only while
// one stage instance outlives the conversation, and silently report the first
// turn forever for any caller that rebuilds the pipeline per turn.
//
// A continuous-mode turn (voice, or a custom ingestion sub-graph) reports the
// caller turn it answers instead (streamTurn): the user messages persisted
// before it and in it are not passed through a load stage that counts them.
func (s *ProviderStage) turnIndex() int {
	if n := s.streamTurn.Load(); n > 0 {
		return int(n) - 1
	}
	return max(s.turnState.TurnIndex()-1, 0)
}

// beginStreamTurn places a continuous-mode turn against the caller's turns:
// every turn fired is one, so its index is the user turns of the history it
// runs on, this one's included, less one, as the load stages count them from
// the transcript. It returns the index.
func (s *ProviderStage) beginStreamTurn(history, pending []types.Message) int {
	index := max(core.CountUserTurns(history)+core.CountUserTurns(pending)-1, 0)
	s.streamTurn.Store(int64(index) + 1)
	core.SetCallerTurn(s.turnState, index)
	return index
}

// chooseBlocked is the text firing d blocks the turn with, in direction:
// ProviderConfig.BlockedMessage's choice for text, else text.
func (s *ProviderStage) chooseBlocked(ctx context.Context, d *hooks.Decision, direction, text string) string {
	return ChooseBlockedText(ctx, s.config.BlockedMessage, 0, BlockedFiring{
		Decision: d, Direction: direction, Text: text, Turn: s.turnIndex(), Caller: s.config.Caller,
		Variables: core.PromptVariables(s.turnState),
	})
}

// guardrailOutcome is the stage's judge of its guardrails' firings
// (GuardrailOutcome).
func (s *ProviderStage) guardrailOutcome() GuardrailOutcome {
	return GuardrailOutcome{
		Registry: s.hookRegistry,
		Emitter:  s.emitter,
		Caller:   s.config.Caller,
		Turn:     s.turnIndex(),
		Choose:   s.chooseBlocked,
	}
}

// SetWorkflowStateResolver installs the resolver that applies workflow state
// changes mid-turn. Pass nil to disable. Must be called before the stage runs.
func (s *ProviderStage) SetWorkflowStateResolver(r WorkflowStateResolver) {
	s.stateResolver = r
}

// ProviderConfig contains configuration for the provider stage.
type ProviderConfig struct {
	// TurnTimeout bounds each turn of a streaming (continuous-input) session,
	// a cascaded or VAD one: the turn's generation, from its first model call
	// to its last, tool rounds and handing on its streamed reply included. A
	// turn that reaches it fails with an error that wraps
	// core.ErrExecutionTimeout; what the user said and the tool rounds that
	// completed stay in the history, and the session goes on. Zero, the
	// default, leaves a turn unbounded. It does not apply to a unary
	// execution, which the pipeline's ExecutionTimeout bounds.
	TurnTimeout time.Duration
	// MaxTokens limits the tokens in a response. Zero leaves the provider's default.
	MaxTokens int
	// Temperature is the sampling temperature. Zero is the provider's default
	// unless TemperatureSet is true.
	Temperature float32
	// TemperatureSet marks Temperature as set, so a zero is requested rather
	// than the provider's default (providers.ResolveTemperature).
	TemperatureSet bool
	// TopP, FrequencyPenalty, PresencePenalty and TopK are the prompt's
	// other sampling parameters; nil pointers are unset, and a zero TopP is
	// unset unless TopPSet is true.
	TopP             float32
	FrequencyPenalty *float32
	PresencePenalty  *float32
	TopK             *int
	Seed             *int
	ResponseFormat   *providers.ResponseFormat // Optional response format (JSON mode)
	// TopPSet marks TopP as set, so a zero is requested rather than the
	// provider's default (providers.ResolveSampling).
	TopPSet bool

	// StructuredOutputMode selects when ResponseFormat is applied to a tool
	// loop. Empty means final_turn: the schema is withheld from tool-calling
	// rounds and the final answer is re-asked under it, because a schema on
	// every round suppresses tool calling.
	// Ignored when ResponseFormat is nil or the turn uses no tools, where
	// there is no loop to protect.
	StructuredOutputMode StructuredOutputMode
	Labels               map[string]string // Optional labels propagated to events, metrics, and traces
	Source               string            // Origin of the call: "agent" (default), "judge", "selfplay"

	// MessageLog enables per-round write-through persistence during tool loops.
	// When set, messages are appended to the log after each tool-loop round
	// completes, so they survive process crashes. Best-effort: failures are
	// logged but don't abort the loop.
	MessageLog statestore.MessageLog

	// MessageLogConvID is the conversation ID for message log operations.
	MessageLogConvID string

	// HeardReplies, shared with a cascaded voice pipeline's
	// TTSStageWithInterruption, swaps each reply the caller cut off for what
	// they heard of it in the history the next turn sends the model. Optional.
	HeardReplies *heard.HeardReplies

	// Compactor folds stale tool results between rounds when token usage
	// exceeds the configured threshold. Nil = disabled.
	Compactor compaction.CompactionStrategy

	// Streaming enables continuous multi-turn mode: instead of draining the
	// input channel and firing the provider once at close (the unary default,
	// correct for Arena's "pipeline per turn"), the stage fires the tool loop
	// on each EndOfTurn control element, emits that turn's reply, stays open,
	// and threads conversation history across turns within the session. Used by
	// the composed-VAD voice path (one continuous mic session). Default false
	// fires once at close.
	Streaming bool

	// ToolSelector, when set, narrows the pack-declared allowedTools
	// each turn before tools are sent to the provider. The selector
	// receives the latest user message as its query and the current
	// allowedTools as candidates; only the IDs it returns are surfaced.
	// System tools (skill__, a2a__, workflow__, mcp__, memory__) are
	// always preserved regardless of selection. Selection is a no-op
	// when nil, when allowedTools is empty, or when the user message
	// has no text content. On any selector failure the full eligible
	// set is used (the provider stage never crashes a turn because
	// selection broke).
	ToolSelector selection.Selector

	// ToolGrants, when set, returns the pack tools currently granted beyond the
	// prompt's baseline: the union of active skills' allowed-tools. It
	// is a live accessor rather than a list because the set changes while a
	// turn is running: a skill is usually activated by a tool call in round 1
	// and its tools must be offered in round 2 of the same Send. The stage
	// merges the grants into allowedTools on every build and rebuilds the
	// tools array after any tool round that changed them. Grants are
	// applied after ToolSelector narrowing, so a selector never hides a tool
	// the model was just told it gained. Each grant is a tool name, matched
	// exactly: unlike an allowed_tools entry, a trailing "*" is not a
	// wildcard, so a grant offers at most the one tool it names. Ignored with
	// Toolset set.
	//
	// Deprecated: set Toolset; a skill's grants are its activation in the
	// toolset's inputs (toolset.Inputs.Skills), appended to the array.
	ToolGrants func() []string

	// DescribeTool, when set, returns the descriptor to offer the model for a
	// registered tool on this build, or nil to withhold the tool. It runs on
	// every tools build, so a tool's description can follow per-conversation
	// state that changes mid-turn, such as the skill__activate index narrowed to what
	// the current workflow state admits. It must not mutate the
	// descriptor it is handed, which the registry owns: return a copy to change
	// it. After any tool round the stage re-runs it and rebuilds the tools
	// array when what it returns changed.
	DescribeTool func(*tools.ToolDescriptor) *tools.ToolDescriptor

	// ApprovalChecker, when set, is consulted before each tool executes. If it
	// returns a non-nil PendingToolInfo the call is HELD pending (surfaced via
	// ErrToolsPending / PendingTools metadata) instead of executing. This is
	// the human-in-the-loop approval gate. In streaming mode the held turn
	// ends and the session stays open; the calls' answers, sent as a
	// ToolResultMessages element, continue it. Nil (default) executes every
	// tool normally.
	ApprovalChecker tools.ApprovalChecker

	// HeldCallID, when set, gives the ID a call is answered by if it has to wait:
	// its executor sees it (tools.ToolCall.AnswerID), and its tool.client.request event
	// carries it. A composition sets it for its steps, whose models may give two
	// calls the same ID. Nil: the call's own.
	HeldCallID func(providerID, tool string, args map[string]any) string

	// ApprovalGate, when set, is the approval gate and ApprovalChecker is not
	// consulted. It holds a call as ApprovalChecker does, and can also refuse
	// it: a call it returns an error for does not execute, the model is given
	// the error as the call's result (ErrorType ToolErrorApproval), and a
	// tool.call.failed event is emitted.
	//
	// A call a tool makes (tools.ToolCall.CallTool) cannot be held, so it fails
	// when it needs approval. ApprovalChecker, when it is set as well, is asked
	// about such a call instead of the gate, so that no hold is recorded for it.
	ApprovalGate tools.ApprovalGate

	// KeepHold, when set, is given each call that its executor left pending, before the
	// turn ends on it, to keep what has to be decided. A call it returns an error for
	// has failed with that error, and is not waited for. callID is the one the call is
	// answered by.
	KeepHold func(ctx context.Context, callID string, info *tools.PendingToolInfo) error

	// CallRate, when set, is the window ToolPolicy.MaxCallsPerMinute counts
	// calls in. Share one across the stages of a conversation. The stage
	// counts each call it runs, immediately before running it. It does not count a
	// call it holds for approval or its executor defers: call Admit on this
	// window when the call is approved, or when its result is used, and refuse
	// the call if Admit does. Nil gives the stage a window of its own.
	CallRate *CallRateWindow

	// Spend, when set, is what ToolPolicy.MaxCostUSD bounds, in place of the cost on
	// the history the stage is given plus this turn's. Share one across stages that
	// work on the same run, as a composition's steps do: the stage adds the cost of
	// its model calls, and stops once the total passes the limit. Calls already under
	// way in the other stages can take it further over.
	Spend *core.RunSpend

	// Caller is who the conversation acts for, as the host set it with
	// sdk.WithCaller. The stage puts it on every tool call it hands the
	// registry (tools.ToolCall.Caller), on every tool hook request
	// (hooks.ToolRequest.Caller), on every provider hook request
	// (hooks.ProviderRequest.Caller) and on every streamed chunk it hands a
	// chunk interceptor (hooks.ChunkRequest.Caller), for the host's executors
	// and hooks. The zero
	// value means none was set. The stage never reads, persists, logs or emits
	// it.
	Caller types.Caller

	// CallOrigin is the run, session and conversation the stage's tool calls
	// are made in. The stage puts it on every tool call it hands the registry
	// (tools.ToolCall.Origin), so an executor that stores media for a call,
	// such as a mock tool storing its file outputs, files it under them. A
	// field left empty is passed empty. For a composition's step, the stage gives each
	// call a CallKey of its own.
	CallOrigin tools.CallOrigin

	// CallPlace, when set, starts the place of each call in its step attempt
	// (tools.CallOrigin.ForCall), which is otherwise its round and position in it. A
	// composition sets it to tell the rounds after a pause from those before.
	CallPlace string

	// CallLog, when set, keeps a log of the turn's tool calls (CallLog).
	CallLog CallLog

	// InOrder, when set, says which tools' calls in one reply run one after another, in the
	// order the model made them. The others run beside them, as many as may.
	InOrder func(tool string) bool

	// EndsTurn, when set, is asked after each round with the results of its calls, and
	// ends the turn as a call to ToolPolicy.StopOnTool does. It is for a turn that ends on
	// what came of a call, and not on its having been made.
	EndsTurn func(results []types.Message) bool

	// BlockedMessage, when set, chooses the text a guardrail's block replaces
	// a turn with (BlockedMessageFunc). Nil keeps the guardrail's message.
	BlockedMessage BlockedMessageFunc

	// PromptDeclarations maps each prompt task to the pack's definition of
	// that prompt, copies taken when the conversation was built.
	// Hook requests carry the one for the prompt the model is being invoked
	// for (hooks.ProviderRequest.Prompt). Nil or a missing task means
	// undeclared. The stage hands them to hooks and does not interpret them.
	PromptDeclarations map[string]*packspec.Prompt

	// SkipContentValidation turns off the check, made before every provider
	// call, that each image, audio, video and document part of the request's
	// input messages is a modality and MIME type the provider's adapter can
	// send (providers.ValidateMultimodalRequest). A config's capabilities list
	// never narrows the check. With the check on, an unsupported part fails
	// the round with a *providers.UnsupportedContentError before any request
	// is sent. Set it for a custom provider whose declaration is narrower than
	// what it sends. Providers that do not implement
	// providers.MultimodalCapabilityProvider are never checked.
	SkipContentValidation bool

	// StreamHold sizes the segments stream_hold: segment output guardrails
	// judge a streamed reply in, and bounds their judging. Zero fields take
	// the defaults.
	StreamHold StreamHoldConfig

	// ToolOfferHistory, when set, is what the stage compares each provider
	// call's tools array against for tool.offer.rebuilt. Share one across the
	// stages of a conversation. Nil gives the stage one of its own.
	ToolOfferHistory *ToolOfferHistory

	// ToolLoading is how the tools array follows a change to what the model
	// may call: rebuilt on each change (the default), or kept the same and
	// narrowed per call. See ToolLoading. Ignored with Toolset set, which
	// logs a warning once.
	//
	// Deprecated: set Toolset, whose array is kept and whose active set is
	// narrowed per call, as ToolLoadingStable did.
	ToolLoading ToolLoading

	// Toolset, when set, is the session's tools (runtime/toolset), and the
	// stage offers and runs tools from it alone:
	//
	//   - the tools array is the toolset's array, as DescribeTool describes
	//     it. DescribeTool runs again only when the toolset's array changes,
	//     on a state change or a skill activation. A tool it withholds is not
	//     sent, and one it renames is sent under the new name and cannot be
	//     called;
	//   - what the model may call in a round is the toolset's active set,
	//     narrowed by the turn: the ToolSelector's choice among the prompt's
	//     tools, the tools excluded after repeated rejection, and none at all
	//     under tool_choice none or once max_tool_calls_per_turn is spent. It
	//     is sent beside the array (providers.PredictionRequest.ActiveTools),
	//     with tool choice none when it is empty. None of these changes the
	//     array;
	//   - DescribeTool also runs again when the workflow state the resolver
	//     reports (WorkflowStateResolver.CurrentStateMeta) changes;
	//   - a call runs only when the model may call the tool in its round, on
	//     the toolset entry's executor, its arguments checked against the
	//     entry's definition, under the registry's rate limit, timeouts and
	//     result checks (tools.Registry.ExecuteCallWith). Any other call is
	//     refused without running, with a tool result naming the tool (and,
	//     for a tool only a deactivated skill granted, that skill), and
	//     counts toward no call budget. The registry's capability tools are
	//     neither offered nor run;
	//   - the turn's offered tools (types.MetaToolsOffered) are what the model
	//     could call in any of its rounds;
	//   - ToolGrants and ToolLoading are ignored.
	//
	// The session owner recomputes Toolset (SessionToolset.Recompute) when
	// an input changes. For a workflow state committed mid-turn, it does so
	// in its WorkflowStateResolver: the stage reads Toolset after each
	// ResolveCurrentState, before the next round. The registry passed to the
	// constructor may be nil.
	Toolset *toolset.SessionToolset

	// ToolSearch, when set, has the model search for the tools it needs instead
	// of being sent every definition. See ToolSearch.
	ToolSearch *ToolSearch

	// SystemPromptEnd is added to the system prompt, after a blank line. It is not a
	// template.
	SystemPromptEnd string

	// ResultSearchLine replaces DefaultResultSearchLine, the line that ends the
	// system prompt once the model is offered the search of the tool results that
	// Compactor shortened. "" adds none.
	ResultSearchLine *string

	// RequestMessages, when set, rewrites the messages each round sends the
	// model, after interrupted replies and blocked turns are left out and
	// before the request is built. It is given a slice it may not modify, and
	// returns the messages to send. The turn's messages, what is stored and
	// what hooks see are not rewritten. Set it to
	// skills.WithoutForgottenInstructions for skills.deactivate
	// revoke_and_forget.
	RequestMessages func([]types.Message) []types.Message
}

// roundSystemPrompt returns the system prompt a round sends: prompt with the
// TemplateStage's suffix (TemplateStage.WithSystemPromptSuffix) as its source
// returns it now (core.RoundSystemPrompt). Once a workflow state resolver
// has supplied the state's prompt (applyStateHandoff), prompt is the
// resolver's, which it renders, suffix included, every round, and is sent as
// it is. The tool search line, when there is one, ends it (deferTools).
func (s *ProviderStage) roundSystemPrompt(sys string) string {
	sys = core.RoundSystemPrompt(s.turnState, sys)
	if s.config != nil && s.config.SystemPromptEnd != "" {
		sys = strings.TrimPrefix(sys+"\n\n"+s.config.SystemPromptEnd, "\n\n")
	}
	return s.offerState().withSearchLine(sys)
}

// requestMessages returns msgs as config's RequestMessages rewrites them, or
// msgs when it sets none.
func (s *ProviderStage) requestMessages(msgs []types.Message) []types.Message {
	if s.config == nil || s.config.RequestMessages == nil {
		return msgs
	}
	return s.config.RequestMessages(msgs)
}

// CallParams returns c's sampling fields as one value.
func (c *ProviderConfig) CallParams() prompt.CallParams {
	return prompt.CallParams{
		MaxTokens: c.MaxTokens, Temperature: c.Temperature, TemperatureSet: c.TemperatureSet,
		TopP: c.TopP, TopPSet: c.TopPSet, FrequencyPenalty: c.FrequencyPenalty, PresencePenalty: c.PresencePenalty,
		TopK: c.TopK,
	}
}

// ApplyCallParams sets c's sampling fields from a prompt's resolved
// parameters (prompt.Registry.CallParameters).
func (c *ProviderConfig) ApplyCallParams(p prompt.CallParams) {
	c.MaxTokens = p.MaxTokens
	c.Temperature = p.Temperature
	c.TemperatureSet = p.TemperatureSet
	c.TopP = p.TopP
	c.TopPSet = p.TopPSet
	c.FrequencyPenalty = p.FrequencyPenalty
	c.PresencePenalty = p.PresencePenalty
	c.TopK = p.TopK
}

// streamingRoundParams holds parameters for a streaming round execution.
type streamingRoundParams struct {
	messages      []types.Message
	systemPrompt  string
	providerTools interface{}
	toolChoice    string
	round         int
	metadata      map[string]interface{}
	// providerCallID identifies this round's provider call, stamped on its
	// provider events and on every tool event the round produces.
	providerCallID string
	// reportsEnd sends the call's ProviderCallEnd element when its stream
	// ends (toolLoop.reportsRounds).
	reportsEnd bool
}

// RoundRef names the model turn that requested a set of tool calls: the 1-based
// tool-loop round, and the ID of the provider call that produced them.
//
// A tool call is made BY a turn, and consumers need that linkage to render a
// transcript. Reconstructing it from event ordering fails silently — a round's
// tool calls are dispatched before that round's provider call reports
// completion — so it is passed down explicitly rather than inferred.
type RoundRef struct {
	Round          int
	ProviderCallID string
	// nested marks calls a tool makes (ToolRunner.toolCaller), and ParentCallID is
	// the ID of the call they are made for.
	nested       bool
	ParentCallID string
	// place is where the call being run is among those of its step attempt
	// (tools.CallOrigin.ForCall).
	place string
	// messageID is the stable id of the round's reply (types.MetaMessageID),
	// set before it streams: its text elements carry it, and the reply is
	// stored under it.
	messageID string
}

// NewProviderCallID mints an identifier for one provider call. Shared by the
// call's own provider events and by the tool events its tool calls produce, so
// the relationship survives retries and any change to how rounds are counted.
func NewProviderCallID() string {
	return uuid.NewString()
}

// RunsToolCalls reports whether the stage runs the model's tool calls itself:
// it does whenever it has a tool registry or a toolset (ToolCallRunner).
func (s *ProviderStage) RunsToolCalls() bool { return s.toolRegistry != nil || s.toolsetMode() }

// NewProviderStage creates a new provider stage for request/response mode.
func NewProviderStage(
	provider providers.Provider,
	toolRegistry *tools.Registry,
	toolPolicy *pipeline.ToolPolicy,
	config *ProviderConfig,
) *ProviderStage {
	return NewProviderStageWithEmitter(provider, toolRegistry, toolPolicy, config, nil)
}

// NewProviderStageWithEmitter creates a new provider stage with event emission support.
// The stage emits provider.call.started, provider.call.completed, and
// provider.call.failed events through it for observability and session recording.
func NewProviderStageWithEmitter(
	provider providers.Provider,
	toolRegistry *tools.Registry,
	toolPolicy *pipeline.ToolPolicy,
	config *ProviderConfig,
	emitter *events.Emitter,
) *ProviderStage {
	return NewProviderStageWithHooks(provider, toolRegistry, toolPolicy, config, emitter, nil)
}

// NewProviderStageWithHooks creates a provider stage with event emission and hook support.
// The hookRegistry enables synchronous interception of provider calls, streaming chunks,
// and tool execution. Pass nil for no hooks (zero overhead).
func NewProviderStageWithHooks(
	provider providers.Provider,
	toolRegistry *tools.Registry,
	toolPolicy *pipeline.ToolPolicy,
	config *ProviderConfig,
	emitter *events.Emitter,
	hookRegistry *hooks.Registry,
) *ProviderStage {
	return NewProviderStageWithTurnState(provider, toolRegistry, toolPolicy, config, emitter, hookRegistry, nil)
}

// NewProviderStageWithTurnState creates a provider stage that sources
// system_prompt, allowed_tools, and provider-bound metadata from the shared
// *TurnState. Pass nil for ad-hoc / test usage where TurnState is not wired.
func NewProviderStageWithTurnState(
	provider providers.Provider,
	toolRegistry *tools.Registry,
	toolPolicy *pipeline.ToolPolicy,
	config *ProviderConfig,
	emitter *events.Emitter,
	hookRegistry *hooks.Registry,
	turnState *core.TurnState,
) *ProviderStage {
	if config == nil {
		config = &ProviderConfig{}
	}
	// Hooks that emit their own events (guardrails) cannot build an emitter for
	// themselves — they are compiled from the pack before the conversation, and
	// therefore its IDs, exist. This constructor is the one place holding both,
	// so joining them here covers every consumer at once.
	hookRegistry.SetEmitter(emitter)
	callRate := config.CallRate
	if callRate == nil {
		callRate = NewCallRateWindow()
	}
	return &ProviderStage{
		BaseStage:    core.NewBaseStage("provider", core.StageTypeGenerate),
		provider:     provider,
		toolRegistry: toolRegistry,
		toolPolicy:   toolPolicy,
		config:       config,
		emitter:      emitter,
		hookRegistry: hookRegistry,
		turnState:    turnState,
		callRate:     callRate,
		offers:       &ToolOffer{},
		offerHistory: config.ToolOfferHistory,
	}
}

// offerState returns the stage's offer state, creating it for a stage built
// without the constructor. Called on the turn's goroutine.
func (s *ProviderStage) offerState() *ToolOffer {
	if s.offers == nil {
		s.offers = &ToolOffer{}
	}
	return s.offers
}

// runner returns the tool runner for the stage's current state. It is built on
// each use, from the fields as they are now, so it never runs on a stale copy
// of a field set after construction.
func (s *ProviderStage) runner() *ToolRunner {
	var cfg ToolRunnerConfig
	if s.config != nil {
		cfg = ToolRunnerConfig{
			ApprovalGate:    s.config.ApprovalGate,
			KeepHold:        s.config.KeepHold,
			ApprovalChecker: s.config.ApprovalChecker,
			HeldCallID:      s.config.HeldCallID,
			Caller:          s.config.Caller,
			Origin:          s.config.CallOrigin,
			CallPlace:       s.config.CallPlace,
			CallLog:         s.config.CallLog,
			EndsTurn:        s.config.EndsTurn,
			InOrder:         s.config.InOrder,
			Spend:           s.config.Spend,
			ToolGrants:      s.config.ToolGrants,
			DescribeTool:    s.config.DescribeTool,
		}
		if s.toolsetMode() {
			cfg.ToolGrants = nil // the toolset holds the skills' grants
		}
	}
	cfg.CallRate = s.callRate
	r := &ToolRunner{
		Registry:      s.toolRegistry,
		Policy:        s.policy,
		Emitter:       s.emitter,
		HookRegistry:  s.hookRegistry,
		TurnState:     s.turnState,
		Config:        cfg,
		StateResolver: s.stateResolver,
		offers:        s.offerState(),
	}
	if s.toolsetMode() {
		r.Toolset = s.config.Toolset
		if s.toolRegistry == nil {
			if s.toolsetLimits == nil {
				s.toolsetLimits = tools.NewRegistry()
			}
			r.limits = s.toolsetLimits
		}
	}
	r.Availability = func(called []*tools.ToolDescriptor, _ map[string]bool) RoundRefusals {
		return s.roundRefusals(r, called)
	}
	return r
}

// toolCallingProvider returns the provider a tools array is built for, and
// whether there is one: a registry and a provider that takes tools. Without
// one the provider is never sent tools.
func (s *ProviderStage) toolCallingProvider() (providers.ToolSupport, bool) {
	if s.toolRegistry == nil && !s.toolsetMode() {
		return nil, false
	}
	toolProvider, ok := s.callProvider().(providers.ToolSupport)
	return toolProvider, ok
}

// roundRefusals refuses each called tool the model may not call this round:
// those outside the offer the turn's allowed tools build (before a
// ToolSelector narrows the request, without the turn's exclusions). A
// provider that is never sent tools refuses nothing; one that is refuses
// every tool outside the offer, all of them under tool_choice none.
//
// In tool_loading mode stable the tools array holds more than the model may
// call, so every called tool outside the round's active tools is refused
// (prepareActive): one the prompt does not allow, one a ToolSelector left out
// or the turn excluded, and one only a later grant would let it call.
func (s *ProviderStage) roundRefusals(r *ToolRunner, called []*tools.ToolDescriptor) RoundRefusals {
	if _, ok := s.toolCallingProvider(); !ok {
		return nil
	}
	if active, ok := r.offers.stableActive(); ok {
		return RefuseAmong(called, func(name string) (string, bool) {
			if r.Toolset != nil {
				if !active[name] && r.offers.spent() && r.Toolset.Allows(name) {
					// The session allows it; the turn's budget is what is
					// spent. The turn's budget check answers it, after the
					// loop breaker, as it does once the array is withdrawn.
					return "", false
				}
				return toolsetRefusal(r.Toolset, name), !active[name]
			}
			return NotAvailableRefusal(name), !active[name]
		})
	}
	offered := r.OfferedAmong(r.offers.allowedTools(), called)
	return RefuseAmong(called, func(name string) (string, bool) {
		return NotAvailableRefusal(name), !offered[name]
	})
}

// executeToolCalls runs a round's tool calls (see ToolRunner.executeToolCalls),
// refusing those the round would (ToolRunner.ClassifyRound).
//
//nolint:unused // tests call it on the stage
func (s *ProviderStage) executeToolCalls(
	ctx context.Context, toolCalls []types.MessageToolCall, rr RoundRef,
) ([]types.Message, error) {
	r := s.runner()
	return r.executeToolCalls(ctx, toolCalls, rr, r.ClassifyRound(toolCalls, nil))
}

// updateExcludedTools records a round's rejections (see
// ToolRunner.updateExcludedTools).
//
//nolint:unused // tests call it on the stage
func (s *ProviderStage) updateExcludedTools(
	ctx context.Context, results []types.Message, rejectionCounts map[string]int,
	excluded map[string]bool, round int,
) bool {
	return s.runner().updateExcludedTools(ctx, results, rejectionCounts, excluded, round, RoundDecision{})
}

// getMaxParallelToolCalls returns the max concurrency for parallel tool execution.
//
//nolint:unused // tests call it on the stage
func (s *ProviderStage) getMaxParallelToolCalls() int {
	return s.runner().getMaxParallelToolCalls()
}

// handleToolResult converts tool execution result to MessageToolResult.
//
//nolint:unused // tests call it on the stage
func (s *ProviderStage) handleToolResult(
	call types.MessageToolCall, asyncResult *tools.ToolExecutionResult,
) types.MessageToolResult {
	return s.runner().handleToolResult(call, asyncResult)
}

// enforceResultSizeLimit truncates a tool result over the registry's size limit.
//
//nolint:unused // tests call it on the stage
func (s *ProviderStage) enforceResultSizeLimit(toolName, content string) string {
	return tools.TruncateResultText(toolName, content, s.runner().maxResultSize(false))
}

// activeCall is the provider and parameters the next round runs with.
type activeCall struct {
	provider providers.Provider
	params   prompt.CallParams
}

// applyCallParams sets req's sampling fields from p.
func applyCallParams(req *providers.PredictionRequest, p *prompt.CallParams) {
	req.MaxTokens = p.MaxTokens
	req.Temperature = p.Temperature
	req.TemperatureSet = p.TemperatureSet
	req.TopP = p.TopP
	req.TopPSet = p.TopPSet
	req.FrequencyPenalty = p.FrequencyPenalty
	req.PresencePenalty = p.PresencePenalty
	req.TopK = p.TopK
}

// sameCallParams compares by value: the penalties and TopK are pointers.
func sameCallParams(a, b *prompt.CallParams) bool {
	return a.MaxTokens == b.MaxTokens && a.Temperature == b.Temperature &&
		a.TemperatureSet == b.TemperatureSet && a.TopP == b.TopP && a.TopPSet == b.TopPSet &&
		equalPtr(a.FrequencyPenalty, b.FrequencyPenalty) && equalPtr(a.PresencePenalty, b.PresencePenalty) &&
		equalPtr(a.TopK, b.TopK)
}

func equalPtr[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// resetActiveCall starts an execution on the stage's own provider and
// parameters, so a stage reused across executions never runs on a previous
// execution's handoff.
func (s *ProviderStage) resetActiveCall() {
	call := &activeCall{provider: s.provider}
	if s.config != nil {
		call.params = s.config.CallParams()
	}
	s.active.Store(call)
}

func (s *ProviderStage) activeCallOrDefault() *activeCall {
	if call := s.active.Load(); call != nil {
		return call
	}
	s.resetActiveCall()
	return s.active.Load()
}

// callProvider returns the provider the next round runs on.
func (s *ProviderStage) callProvider() providers.Provider { return s.activeCallOrDefault().provider }

// applySampling sets req's sampling fields to what the next round requests.
func (s *ProviderStage) applySampling(req *providers.PredictionRequest) {
	applyCallParams(req, &s.activeCallOrDefault().params)
}

// setPromptTask records the prompt task the model is invoked for next.
func (s *ProviderStage) setPromptTask(task string) { s.promptTask.Store(task) }

// promptTaskFromTurnState records the task the turn's template was loaded for,
// or none when no template was loaded, so a stage reused across executions
// never reports the previous turn's prompt (or a previous handoff's).
func (s *ProviderStage) promptTaskFromTurnState() {
	task := ""
	if s.turnState != nil && s.turnState.Template != nil {
		task = s.turnState.Template.TaskType
	}
	s.setPromptTask(task)
}

// promptDeclaration returns the pack declaration of the prompt the model is
// currently invoked for, or nil when there is none.
func (s *ProviderStage) promptDeclaration() *packspec.Prompt {
	if s.config == nil || s.config.PromptDeclarations == nil {
		return nil
	}
	task, _ := s.promptTask.Load().(string)
	return s.config.PromptDeclarations[task]
}

// providerInput holds accumulated input data for provider execution.
type providerInput struct {
	messages     []types.Message
	systemPrompt string
	allowedTools []string
	// eligibleTools is allowedTools before a ToolSelector narrowed it: the
	// tools the prompt or workflow state declares (promptTools), which the
	// stable tools array is built from. In stable mode and with a toolset the
	// model may call only what the narrowed allowedTools offer
	// (prepareActive), and a call to a tool the selector left out is refused;
	// in rebuild mode a round refuses only calls outside eligibleTools
	// (roundRefusals). Nil when no selector narrowed it.
	eligibleTools []string
	metadata      map[string]interface{}

	// upstreamErrors are the error elements an upstream stage's failure put
	// on the input (see IsTurnFailureSignal). Any of them means the turn failed.
	upstreamErrors []core.StreamElement
}

// promptTools is the turn's allowed tools as the prompt or the workflow
// state declares them: eligibleTools when a ToolSelector narrowed
// allowedTools, else allowedTools.
func (acc *providerInput) promptTools() []string {
	if acc.eligibleTools != nil {
		return acc.eligibleTools
	}
	return acc.allowedTools
}

// Process executes the LLM provider call and handles tool execution.
func (s *ProviderStage) Process(
	ctx context.Context,
	input <-chan core.StreamElement,
	output chan<- core.StreamElement,
) error {
	defer close(output)

	if s.provider == nil {
		return errors.New("provider stage: no provider configured")
	}

	if s.config != nil && s.config.Streaming {
		return s.processStreaming(ctx, input, output)
	}

	accumulated := s.accumulateInput(input)

	// An upstream stage failed: the input ended because the turn did, not
	// because it was complete. Calling the model now would answer an
	// incomplete request, without its system prompt for one. Pass the
	// failure on instead.
	if len(accumulated.upstreamErrors) > 0 {
		return core.ForwardUpstreamErrors(ctx, accumulated.upstreamErrors, output)
	}
	// The same goes for a turn that is over, by its deadline or the caller: that ends the
	// input too, wherever it had got to, and leaves no error on it.
	if err := ctx.Err(); err != nil {
		return err
	}

	logger.Debug("ProviderStage accumulated input",
		"messages", len(accumulated.messages),
		"allowed_tools", accumulated.allowedTools,
		"mock_scenario_id", accumulated.metadata["mock_scenario_id"],
		"mock_turn_number", accumulated.metadata["mock_turn_number"])

	return s.executeAndEmit(ctx, accumulated, output)
}

// inputMessage returns the conversation message an input element carries:
// its Message, or, for a bare text element (a duplex or VAD session's
// SendText), that text as the user's message. Without the second case typed
// input reached the model as nothing at all. Synthesized-speech text is a
// copy of a reply already spoken, and a streaming delta is a fragment of an
// upstream reply; neither is input.
func inputMessage(elem *core.StreamElement) *types.Message {
	if elem.Message != nil {
		return elem.Message
	}
	if elem.Text == nil || *elem.Text == "" || elem.Meta.SynthesizedSpeech || elem.Meta.StreamingDelta {
		return nil
	}
	return &types.Message{Role: core.RoleUser, Content: *elem.Text}
}

// accumulateInput collects messages from the input channel and seeds
// per-Turn provider request metadata from TurnState.
//
// Input ends on either a closed channel (the unary "pipeline per turn" shape)
// or an EndOfStream control element. Honoring EndOfStream is what lets a duplex
// session shut down gracefully: duplexSession.Drain signals end-of-input with
// that element and then waits for the pipeline to finish *before* closing the
// channel, so waiting on channel close alone deadlocks the drain until its
// timeout expires. EndOfStream is the same session-over signal AudioTurnStage,
// ResponseVAD and processStreaming already honor.
func (s *ProviderStage) accumulateInput(input <-chan core.StreamElement) *providerInput {
	acc := &providerInput{
		metadata: make(map[string]interface{}),
	}

	for elem := range input {
		if core.IsTurnFailureSignal(&elem) {
			acc.upstreamErrors = append(acc.upstreamErrors, elem)
		}
		if msg := inputMessage(&elem); msg != nil {
			acc.messages = append(acc.messages, *msg)
		}
		if elem.EndOfStream {
			break
		}
	}

	if s.turnState != nil {
		acc.systemPrompt = s.turnState.SystemPrompt
		acc.allowedTools = s.turnState.AllowedTools
		if len(s.turnState.AllowedTools) > 0 {
			logger.Debug("ProviderStage allowed_tools from TurnState",
				"tools", s.turnState.AllowedTools, "count", len(s.turnState.AllowedTools))
		}
		for k, v := range s.turnState.ProviderRequestMetadata {
			acc.metadata[k] = v
		}
	}
	s.promptTaskFromTurnState()
	s.resetActiveCall()

	return acc
}

// streamingConfig holds the per-session invariants for continuous multi-turn
// mode, read once from TurnState. The metadata map is copied so per-turn
// mutation does not leak back onto TurnState.
type streamingConfig struct {
	systemPrompt string
	allowedTools []string
	baseMeta     map[string]interface{}
}

// streamingTurnState snapshots the per-session invariants for a streaming run.
func (s *ProviderStage) streamingTurnState() streamingConfig {
	cfg := streamingConfig{baseMeta: map[string]interface{}{}}
	s.promptTaskFromTurnState()
	s.resetActiveCall()
	if s.turnState == nil {
		return cfg
	}
	cfg.systemPrompt = s.turnState.SystemPrompt
	cfg.allowedTools = s.turnState.AllowedTools
	cfg.baseMeta = make(map[string]interface{}, len(s.turnState.ProviderRequestMetadata))
	for k, v := range s.turnState.ProviderRequestMetadata {
		cfg.baseMeta[k] = v
	}
	return cfg
}

// processStreaming runs the continuous multi-turn mode. It accumulates input
// messages (Message elements, and bare user text; see inputMessage) until an
// EndOfTurn control element arrives, fires the existing tool
// loop on the accumulated history, emits that turn's new messages, re-emits an
// EndOfTurn boundary, and stays open for the next turn. History threads across
// turns within the session. Other non-control elements (e.g. an Interrupt
// arriving between turns) are forwarded downstream unchanged so later stages and
// follow-up work (the barge-in path) can act on them. An upstream turn-failure
// signal (see IsTurnFailureSignal) drops the turn in progress and is passed on:
// the model is not called for a turn whose input an upstream failure cut short.
// A turn whose tool round holds calls ends with them on a PendingTools element
// (holdStreamingTurn); an element carrying their answers continues it
// (continueHeldTurn) and is not passed on.
func (s *ProviderStage) processStreaming(
	ctx context.Context,
	input <-chan core.StreamElement,
	output chan<- core.StreamElement,
) error {
	// A concurrent reader cancels in-flight generation the instant a barge-in
	// Interrupt arrives, so a blocking provider call cannot swallow it.
	canceller := core.NewTurnCanceller(ctx)
	defer canceller.Stop()
	work := make(chan core.StreamElement, core.InterruptWorkBuffer)
	go core.DrainCancelingOnInterrupt(input, work, canceller)

	var history []types.Message
	var pending []types.Message

	for elem := range work {
		next, stop, err := s.streamingStep(ctx, canceller, &history, pending, elem, output)
		if err != nil || stop {
			return err
		}
		pending = next
	}

	// Input closed without an explicit EndOfStream: fire any trailing turn.
	_, err := s.fireIfPending(ctx, canceller.Context(), &history, pending, output)
	return err
}

// streamingStep handles one input element of the continuous mode and returns
// the pending input after it. stop is set when the session is over.
func (s *ProviderStage) streamingStep(
	ctx context.Context,
	canceller *core.TurnCanceller,
	history *[]types.Message,
	pending []types.Message,
	elem core.StreamElement,
	output chan<- core.StreamElement,
) (next []types.Message, stop bool, err error) {
	inMsg := inputMessage(&elem)
	switch {
	case elem.Interrupt:
		// Barge-in: in-flight generation was already canceled out of band by
		// the reader. Drop the partial turn's input, roll a fresh context,
		// and forward the Interrupt downstream, where the speech-out stage
		// reports what was heard of the reply it cut (heardReplies).
		canceller.Refresh()
		heard.Expect(s.heardReplies())
		return nil, false, core.SendStreamElement(ctx, elem, output)
	case elem.EndOfTurn:
		next, err = s.fireIfPending(ctx, canceller.Context(), history, pending, output)
		return next, false, err
	case elem.EndOfStream:
		// Session over: fire any partial turn, then stop. Closing output
		// downstream signals end-of-conversation to the next stages.
		_, err = s.fireIfPending(ctx, canceller.Context(), history, pending, output)
		return nil, true, err
	case elem.Message == nil && len(elem.Meta.ToolResultMessages) > 0:
		// The caller's answers to calls a turn held (continueHeldTurn): the turn
		// goes on once every held call has one.
		return pending, false, s.continueHeldTurn(ctx, canceller.Context(), history,
			elem.Meta.ToolResultMessages, output)
	case core.IsTurnFailureSignal(&elem):
		// An upstream stage failed the turn in progress. Its input is
		// incomplete, so it is not fired when the input then ends.
		return nil, false, core.SendStreamElement(ctx, elem, output)
	case inMsg != nil && elem.Message == nil:
		// Typed text (SendText, TriggerStart) is a whole user turn: no
		// turn detector will end it, since it never passed through one.
		next, err = s.fireIfPending(ctx, canceller.Context(), history, append(pending, *inMsg), output)
		return next, false, err
	case inMsg != nil:
		return append(pending, *inMsg), false, nil
	default:
		// Stray content passes through unchanged.
		return pending, false, core.SendStreamElement(ctx, elem, output)
	}
}

// heardReplies is the configured HeardReplies, nil when there is none.
func (s *ProviderStage) heardReplies() *heard.HeardReplies {
	if s.config == nil {
		return nil
	}
	return s.config.HeardReplies
}

// fireIfPending fires a streaming turn when there is buffered input, returning
// the reset pending slice. A no-op (returning pending unchanged) when empty.
// forwardCtx carries the downstream emits; genCtx (cancelable per turn) governs
// the provider call so a barge-in can abort it.
func (s *ProviderStage) fireIfPending(
	forwardCtx, genCtx context.Context,
	history *[]types.Message,
	pending []types.Message,
	output chan<- core.StreamElement,
) ([]types.Message, error) {
	if len(pending) == 0 {
		return pending, nil
	}
	if err := s.fireStreamingTurn(forwardCtx, genCtx, history, pending, output); err != nil {
		return pending, err
	}
	return nil, nil
}

// fireStreamingTurn runs the tool loop for one turn against (history + pending),
// emits only this turn's new messages (the turn's user transcript plus the
// assistant reply and any tool messages — the provider drains its input, so it
// must re-emit the user messages itself for the save stage), advances history to
// the full conversation, and emits an EndOfTurn boundary.
//
// genCtx governs the provider call: a barge-in cancels it, which drops the turn
// (no reply) without tearing down the session. A non-cancellation error is
// surfaced as an error element but likewise keeps the session alive — a live
// conversation survives one failed turn. forwardCtx carries the downstream emits
// so a late interrupt that cancels genCtx after a successful generation does not
// abort the emit.
func (s *ProviderStage) fireStreamingTurn(
	forwardCtx, genCtx context.Context,
	history *[]types.Message,
	pending []types.Message,
	output chan<- core.StreamElement,
) error {
	// Read the per-session invariants here, not before the loop: upstream
	// prompt/template stages write TurnState lazily as elements flow, and this
	// turn's messages have already passed through them by fire time, so the read
	// is safely ordered after those writes (channel happens-before).
	cfg := s.streamingTurnState()
	// A reply the caller cut off goes on in the history as what they heard.
	if hr := s.heardReplies(); hr != nil {
		heard.Await(forwardCtx, hr)
		*history = heard.Apply(hr, *history)
	}
	turn := s.beginStreamTurn(*history, pending)

	// Emit this turn's user transcript(s) BEFORE generation, so the UI shows what
	// the user said immediately (and the save stage persists it) instead of the
	// transcript and the reply appearing together after the LLM responds.
	if emitErr := s.emitResponseMessages(forwardCtx, pending, output); emitErr != nil {
		return emitErr
	}

	priorLen := len(*history)
	messages := make([]types.Message, 0, priorLen+len(pending))
	messages = append(messages, *history...)
	messages = append(messages, pending...)

	metadata := make(map[string]interface{}, len(cfg.baseMeta))
	for k, v := range cfg.baseMeta {
		metadata[k] = v
	}
	acc := &providerInput{
		messages:     messages,
		systemPrompt: cfg.systemPrompt,
		allowedTools: cfg.allowedTools,
		metadata:     metadata,
	}

	if d := s.turnTimeout(); d > 0 {
		var cancel context.CancelFunc
		genCtx, cancel = context.WithTimeoutCause(genCtx, d, core.ErrExecutionTimeout)
		defer cancel()
	}

	var full []types.Message
	var err error
	if s.callProvider().SupportsStreaming() {
		full, err = s.executeStreamingMultiRound(genCtx, acc, output)
	} else {
		full, err = s.executeMultiRound(genCtx, acc)
	}
	if err != nil {
		return s.endFailedStreamingTurn(forwardCtx, turnTimedOut(genCtx, err), full, history, pending, output)
	}

	// full = (history + pending) + new assistant/tool messages. The user
	// messages (pending) were already emitted above, so emit only the new reply.
	newStart := priorLen + len(pending)
	if newStart <= len(full) {
		for i := newStart; i < len(full); i++ {
			core.StoreCallerTurn(&full[i], turn)
		}
		if emitErr := s.emitResponseMessages(forwardCtx, full[newStart:], output); emitErr != nil {
			return emitErr
		}
	}
	*history = full

	return core.SendStreamElement(forwardCtx, endOfTurnFor(full[min(newStart, len(full)):], turn), output)
}

// turnTimeout is the configured TurnTimeout, zero when there is none.
func (s *ProviderStage) turnTimeout() time.Duration {
	if s.config == nil {
		return 0
	}
	return s.config.TurnTimeout
}

// turnTimedOut returns err, from a turn whose generation ran under genCtx,
// wrapped in core.ErrExecutionTimeout when the turn's TurnTimeout ended it
// (the deadline passed and err is the deadline's, not a failure of its own),
// so the caller can tell the limit from its own cancellation.
func turnTimedOut(genCtx context.Context, err error) error {
	if errors.Is(context.Cause(genCtx), core.ErrExecutionTimeout) && errors.Is(err, context.DeadlineExceeded) &&
		!errors.Is(err, core.ErrExecutionTimeout) {
		return fmt.Errorf("%w: %w", core.ErrExecutionTimeout, err)
	}
	return err
}

// endFailedStreamingTurn ends a streaming turn whose generation returned err.
// full is what the tool loop produced (history + pending + any partial reply).
func (s *ProviderStage) endFailedStreamingTurn(
	forwardCtx context.Context, err error, full []types.Message,
	history *[]types.Message, pending []types.Message, output chan<- core.StreamElement,
) error {
	newStart := len(*history) + len(pending)
	if ep, ok := tools.IsErrToolsPending(err); ok && forwardCtx.Err() == nil {
		return s.holdStreamingTurn(forwardCtx, ep.Pending, full, newStart, history, output)
	}
	if errors.Is(err, core.ErrExecutionTimeout) && forwardCtx.Err() == nil {
		return s.endTimedOutTurn(forwardCtx, err, full, newStart, history, pending, output)
	}
	if !endsInterrupted(full) && errors.Is(err, context.Canceled) && forwardCtx.Err() == nil {
		// A barge-in after one or more rounds completed (a tool ran, its
		// result came back) and before the next said anything: the rounds
		// that completed are kept, so the tool's call and result stay in the
		// conversation, and the speech-out stage records what was heard.
		if kept := completedRounds(full[min(newStart, len(full)):]); len(kept) > 0 {
			return s.keepTurn(forwardCtx, append(full[:newStart:newStart], kept...), newStart, history, output)
		}
	}
	if keepErr := s.keepInterruptedTurn(forwardCtx, full, newStart, history, output); keepErr != nil {
		return keepErr
	}
	if forwardCtx.Err() != nil {
		// The stage's own context ended (the caller canceled, or the
		// pipeline's timeout fired), not just this turn's: the session is
		// over. Return the context's error; the pipeline keeps a caller's
		// cancellation silent and fails the turn on its own timeout.
		return forwardCtx.Err()
	}
	if errors.Is(err, context.Canceled) {
		// Barge-in canceled this turn's generation; the session continues
		// with a fresh context. A turn canceled before the model said anything
		// still keeps what the user said (it was emitted and saved above): a
		// caller who paused and went on speaking cut off the reply, not their
		// own first half.
		if !endsInterrupted(full) {
			*history = append(*history, pending...)
		}
		logger.Debug("ProviderStage streaming turn canceled (barge-in)")
		return nil
	}
	if endsInterrupted(full) {
		err = core.WithTurnCost(err, nil) // the messages it kept carry it
	}
	logger.Error("ProviderStage streaming turn failed", "error", err)
	return core.SendStreamElement(forwardCtx, core.NewErrorElement(err), output)
}

// endTimedOutTurn ends a streaming turn its TurnTimeout cut. Like a
// barge-in it keeps what happened: what the user said, and the tool rounds
// that completed (emitted for the transcript, their calls and results as
// pairs), so the next turn sees them. Then it reports err; the session goes
// on.
func (s *ProviderStage) endTimedOutTurn(
	forwardCtx context.Context, err error, full []types.Message, newStart int,
	history *[]types.Message, pending []types.Message, output chan<- core.StreamElement,
) error {
	added := full[min(newStart, len(full)):]
	rounds := completedRounds(added)
	if s.config.MessageLog == nil { // a log has the completed rounds, and err leaves them out
		err = core.WithTurnCost(err, core.MessagesCost(added[len(rounds):]))
	}
	if emitErr := s.emitResponseMessages(forwardCtx, rounds, output); emitErr != nil {
		return emitErr
	}
	kept := make([]types.Message, 0, len(*history)+len(pending)+len(rounds))
	kept = append(kept, *history...)
	kept = append(kept, pending...)
	kept = append(kept, rounds...)
	*history = kept
	logger.Warn("ProviderStage streaming turn reached its timeout", "error", err)
	return core.SendStreamElement(forwardCtx, core.NewErrorElement(err), output)
}

// endOfTurnFor builds the EndOfTurn boundary for a turn whose new messages are
// msgs, carrying the finish reason of its last assistant reply so a caller
// delimiting turns can tell why the reply ended.
func endOfTurnFor(msgs []types.Message, callerTurn int) core.StreamElement {
	elem := core.NewEndOfTurnElement()
	elem.Meta.CallerTurn = &callerTurn
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == core.RoleAssistant {
			if fr := msgs[i].FinishReason; fr != "" {
				elem.Meta.FinishReason = &fr
			}
			break
		}
	}
	return elem
}

// keepInterruptedTurn keeps a reply the model had started before a streaming
// turn died: the turn's new messages (from newStart) are emitted for the save
// stage and the turn joins the history, where the reply's interrupted marker
// keeps it out of every later request. The kept turn is closed with an
// EndOfTurn like a completed one, so a caller delimiting assistant turns sees
// the cut-short reply end too. A turn that produced nothing is left
// out, as before.
func (s *ProviderStage) keepInterruptedTurn(
	ctx context.Context, full []types.Message, newStart int, history *[]types.Message, output chan<- core.StreamElement,
) error {
	if !endsInterrupted(full) {
		return nil
	}
	return s.keepTurn(ctx, full, newStart, history, output)
}

// keepTurn emits a cut-short turn's new messages (from newStart) for the
// stages after this one, makes full the history, and closes the turn with
// an EndOfTurn.
func (s *ProviderStage) keepTurn(
	ctx context.Context, full []types.Message, newStart int, history *[]types.Message, output chan<- core.StreamElement,
) error {
	if newStart <= len(full) {
		if err := s.emitResponseMessages(ctx, full[newStart:], output); err != nil {
			return err
		}
	}
	*history = full
	return core.SendStreamElement(ctx, endOfTurnFor(full[min(newStart, len(full)):], s.turnIndex()), output)
}

// markRoundTextEnd tells the stages after this one, on a streaming (duplex)
// turn, that a round's text is complete when its stream finished with tool
// calls (hasToolCalls):
// and the tools run next (ElementMetadata.RoundTextEnd). A speech-out stage
// speaks the round's last sentence now instead of after the tools. A round
// that streamed no text has nothing to mark. Best effort: a consumer that has
// gone away does not fail the turn.
func (s *ProviderStage) markRoundTextEnd(
	ctx context.Context, response *types.Message, hasToolCalls bool, output chan<- core.StreamElement,
) {
	if !hasToolCalls || s.config == nil || !s.config.Streaming || output == nil || response.Content == "" {
		return
	}
	elem := core.StreamElement{Timestamp: core.TimeNow(), Priority: core.PriorityNormal}
	elem.Meta.RoundTextEnd = true
	elem.Meta.MessageID = response.ID()
	_ = core.SendStreamElement(ctx, elem, output)
}

// completedRounds returns the rounds of msgs (a turn's new messages) that
// completed: each assistant message with every tool call it made answered by
// the tool results after it. It stops at the first round that did not (its
// calls ran no further, or were never answered), so the calls it returns are
// all paired, as providers require. Nil when no round completed.
func completedRounds(msgs []types.Message) []types.Message {
	end := 0
	for i := 0; i < len(msgs); {
		if msgs[i].Role != core.RoleAssistant {
			i++
			continue
		}
		next, complete := roundEnd(msgs, i)
		if !complete {
			break
		}
		end, i = next, next
	}
	if end == 0 {
		return nil
	}
	return msgs[:end:end]
}

// roundEnd returns where the round the assistant message at i opens ends
// (after its tool results), and whether it completed: a reply that finished,
// with every tool call it made answered.
func roundEnd(msgs []types.Message, i int) (int, bool) {
	answered := map[string]bool{}
	j := i + 1
	for ; j < len(msgs) && msgs[j].Role == core.RoleTool; j++ {
		if r := msgs[j].ToolResult; r != nil {
			answered[r.ID] = true
		}
	}
	if len(msgs[i].ToolCalls) == 0 {
		return j, !msgs[i].IsInterrupted()
	}
	return j, allAnswered(msgs[i].ToolCalls, answered)
}

// allAnswered reports whether every call has a result in answered.
func allAnswered(calls []types.MessageToolCall, answered map[string]bool) bool {
	for _, call := range calls {
		if !answered[call.ID] {
			return false
		}
	}
	return true
}

// executeAndEmit runs provider execution and emits results.
func (s *ProviderStage) executeAndEmit(
	ctx context.Context,
	acc *providerInput,
	output chan<- core.StreamElement,
) error {
	var responseMessages []types.Message
	var err error

	if s.callProvider().SupportsStreaming() {
		responseMessages, err = s.executeStreamingMultiRound(ctx, acc, output)
	} else {
		responseMessages, err = s.executeMultiRound(ctx, acc)
	}

	if err != nil {
		// If tools are pending, emit collected messages and propagate the
		// pending list on a typed marker element so the SDK can surface
		// them to the caller.
		if ep, ok := tools.IsErrToolsPending(err); ok {
			pendingElem := core.StreamElement{}
			pendingElem.Meta.PendingTools = ep.Pending
			emitWhole(ctx, responseMessages, output, pendingElem)
			return nil
		}
		if endsInterrupted(responseMessages) {
			s.emitInterruptedTranscript(ctx, responseMessages, output)
			err = core.WithTurnCost(err, nil) // the messages carry it
		} else {
			err = core.WithFailedTurn(err, responseMessages)
		}
		output <- core.NewErrorElement(err)
		return err
	}

	emitWhole(ctx, responseMessages, output)
	return nil
}

// emitWhole emits what a turn that is done produced, and then more. When ctx has ended by then,
// it is still delivered to a consumer that is reading (CancelForwarder): part of a round in the
// transcript, such as calls without their results, could not be gone on from.
func emitWhole(
	ctx context.Context, messages []types.Message, output chan<- core.StreamElement, more ...core.StreamElement,
) {
	var fwd core.CancelForwarder
	for i := range messages {
		fwd.Forward(ctx, output, core.NewMessageElement(&messages[i]))
	}
	for i := range more {
		fwd.Forward(ctx, output, more[i])
	}
}

// endsInterrupted reports whether a turn's messages end in a reply kept from a
// stream that failed partway.
func endsInterrupted(messages []types.Message) bool {
	n := len(messages)
	return n > 0 && messages[n-1].FinishReason == types.FinishReasonInterrupted
}

// emitInterruptedTranscript emits a failed turn's messages when they end in an
// interrupted reply, so the save stage persists the partial output next to the
// error that follows. The turn's context is often the thing that was
// canceled, so the sends go through CancelForwarder: delivered to a consumer
// that is still reading, dropped after a short wait if it has gone.
func (s *ProviderStage) emitInterruptedTranscript(
	ctx context.Context, messages []types.Message, output chan<- core.StreamElement,
) {
	if !endsInterrupted(messages) {
		return
	}
	var fwd core.CancelForwarder
	for i := range messages {
		fwd.Forward(ctx, output, core.NewMessageElement(&messages[i]))
	}
}

// emitResponseMessages sends response messages to output channel.
func (s *ProviderStage) emitResponseMessages(
	ctx context.Context,
	messages []types.Message,
	output chan<- core.StreamElement,
) error {
	for i := range messages {
		elem := core.NewMessageElement(&messages[i])

		logger.Debug("ProviderStage emitting response message",
			"role", messages[i].Role)

		select {
		case output <- elem:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (s *ProviderStage) executeMultiRound(
	ctx context.Context,
	acc *providerInput,
) (_ []types.Message, turnErr error) {
	s.applyToolSelector(ctx, acc)
	loop, err := s.newToolLoop(acc)
	if err != nil {
		return nil, err
	}
	defer func() { turnErr = loop.withCost(turnErr) }()
	// Pre-seed: persist history messages into the log before the tool loop
	// starts. This guarantees the full transcript is recoverable even if a
	// mid-loop error prevents the normal end-of-turn save from running.
	// LogAppend's idempotent-dedup skips messages already in the store, so
	// calling this at loop-start is safe for multi-turn conversations where
	// the history was persisted by a previous turn.
	loop.preSeedLog(ctx)
	// Reconcile before the first round. A resumed execution (HITL approval,
	// deferred client tool) re-ran PromptAssemblyStage, which reset the prompt
	// to the state the pipeline was built for even though the workflow has
	// already moved on. Nothing is "pending" by then, so only a comparison
	// against the current state recovers it.
	if stop, hErr := s.applyStateHandoff(ctx, acc, loop); hErr != nil {
		return loop.messages, hErr
	} else if stop {
		return loop.messages, nil
	}
	for round := 1; round <= loop.MaxRounds; round++ {
		if err := contextEndedAfterRound(ctx, round); err != nil {
			return loop.messages, err
		}
		loop.compactBeforeRound(round)
		rr := RoundRef{Round: round, ProviderCallID: NewProviderCallID()}
		sent := loop.modelMessages()
		response, hasToolCalls, err := s.executeRound(
			ctx, sent, acc.systemPrompt, loop.providerTools, loop.toolChoice, rr, acc.metadata)
		loop.messages = compaction.KeepEdits(loop.messages, sent)
		if err != nil {
			loop.refused = response.CostInfo
			return loop.messages, err
		}
		// Stamp before afterRound appends the response: the active state right
		// now is the one that generated this round, and applyStateHandoff may
		// move it on before the next round runs.
		s.stampWorkflowState(&response)
		if done, msgs, err := loop.afterRound(ctx, acc.allowedTools, &response, hasToolCalls, rr); done {
			return msgs, err
		}
		if stop, hErr := s.applyStateHandoff(ctx, acc, loop); hErr != nil {
			return loop.messages, hErr
		} else if stop {
			return loop.messages, nil
		}
	}
	// Unreachable: afterRound returns done with an error at round == maxRounds,
	// so every exit goes through it. Kept as a compile-time fallthrough.
	return loop.messages, nil
}

// contextEndedAfterRound is ctx's error when ctx ended before round, a round
// after the first: the tool loop does not call the provider again once the
// turn's context is done (its ExecutionTimeout, or the caller's cancel), even
// with a provider that would not notice.
func contextEndedAfterRound(ctx context.Context, round int) error {
	if round == 1 {
		return nil
	}
	return ctx.Err()
}

// stampWorkflowState records the workflow state that produced this round's
// assistant message. A turn can span several states once handoffs are applied
// mid-loop, so attribution has to be per message rather than per turn. No-op
// for non-workflow runs.
func (s *ProviderStage) stampWorkflowState(response *types.Message) {
	StampWorkflowStateMeta(s.stateResolver, response)
}

// StampWorkflowStateMeta records on response the state resolver reports
// active. No-op without a resolver or a response, or when there is nothing to
// record.
func StampWorkflowStateMeta(resolver WorkflowStateResolver, response *types.Message) {
	if resolver == nil || response == nil {
		return
	}
	meta := resolver.CurrentStateMeta()
	if len(meta) == 0 {
		return
	}
	if response.Meta == nil {
		response.Meta = map[string]interface{}{}
	}
	response.Meta[WorkflowStateMetaKey] = meta
}

// applyStateHandoff commits a workflow transition left pending by this round's
// tool calls, then swaps the turn's system prompt and tool set to the
// destination state's so the next round runs as that state. This is what makes
// the destination state speak without waiting for a user message.
//
// No-op without a resolver, or when the resolver reports no pending transition
// (including the states it declines to advance through: external, terminal,
// composition).
// Returns stop=true when the turn must end without a further provider round.
func (s *ProviderStage) applyStateHandoff(
	ctx context.Context, acc *providerInput, loop *toolLoop,
) (stop bool, err error) {
	if s.stateResolver == nil {
		return false, nil
	}
	handoff, err := s.stateResolver.ResolveCurrentState(ctx)
	if err != nil {
		return false, fmt.Errorf("provider stage: workflow handoff: %w", err)
	}
	if handoff.Stop {
		return true, nil
	}
	// Recorded before the prompt comparison below: two states may render the
	// same system prompt from different prompt tasks, and the hooks must
	// still see the state actually running.
	if handoff.Valid && handoff.PromptTask != "" {
		s.setPromptTask(handoff.PromptTask)
	}
	// Compare rather than trust a change flag. PromptAssemblyStage re-runs on
	// every pipeline execution and resets the prompt to the one the pipeline
	// was built for, so a resumed turn (HITL, deferred client tool) can find
	// itself back on the origin state's prompt with nothing "pending" to
	// signal it. Reconciling against what is actually loaded self-corrects.
	// The call switches before the prompt comparison for the same reason: two
	// states may share a prompt text and still run on different providers.
	providerChanged := handoff.Valid && s.applyHandoffCall(handoff.Call)
	if !handoff.Valid {
		return false, nil
	}
	// The state's prompt carries the suffix as the resolver rendered it this
	// round; the TemplateStage's render no longer applies to this execution.
	core.SetSystemPromptSuffix(s.turnState, "", "", nil)
	// What the model may call follows the state every round, whether or not
	// the tools array is rebuilt below.
	s.offerState().setAllowed(handoff.AllowedTools)
	if s.stableTools() {
		return false, s.applyStableHandoff(acc, loop, handoff, providerChanged)
	}
	// Two states may also share a prompt and differ only in what the
	// conversation's DescribeTool makes of the tools — a workflow state's
	// skills filter, which the commit that resolving runs has just applied.
	// That change needs the same rebuild.
	// The tools array is rebuilt when the state's allowed tools differ too:
	// what the model is offered and what it may call change together.
	var offered *describedTools
	if handoff.SystemPrompt == acc.systemPrompt && !providerChanged &&
		s.runner().selectsSameTools(handoff.AllowedTools, acc.promptTools()) {
		var describedChanged bool
		if describedChanged, offered = s.describedToolsChanged(handoff.AllowedTools, loop.Excluded); !describedChanged {
			return false, nil
		}
	}
	// Tools are rebuilt on a provider change too: their wire form is the
	// provider's (BuildTooling).
	rebuilt, _, err := s.rebuildProviderTools(handoff.AllowedTools, loop.Excluded, offered)
	if err != nil {
		return false, fmt.Errorf("provider stage: workflow handoff: rebuild tools: %w", err)
	}
	acc.systemPrompt = handoff.SystemPrompt
	acc.allowedTools, acc.eligibleTools = handoff.AllowedTools, nil
	loop.useTools(rebuilt)
	// offered is set only when the state kept the prompt, the provider and
	// the tools, and DescribeTool alone changed the array.
	s.noteHandoffOffer(acc, providerChanged, offered != nil)
	if providerChanged {
		loop.cachingSupported = supportsPromptCaching(s.callProvider())
	}

	// Write through to TurnState so anything else reading it this execution
	// sees the same state. Note this does NOT survive the next execution --
	// PromptAssemblyStage overwrites it -- which is why the comparison above,
	// not this write, is what makes resume correct.
	if s.turnState != nil {
		s.turnState.SystemPrompt = handoff.SystemPrompt
		s.turnState.AllowedTools = handoff.AllowedTools
	}
	return false, nil
}

// toolLoop holds shared state for multi-round tool execution.
type toolLoop struct {
	// ToolTurn is the turn's tool-round state: exclusions, call counts, the
	// round limit and the run's spend.
	*ToolTurn

	stage            *ProviderStage
	messages         []types.Message
	providerTools    interface{}
	toolChoice       string
	lastPersistedSeq int  // messages in the MessageLog: LogAppend's next start seq
	persistedIdx     int  // tl.messages[:persistedIdx] are already in the log
	reserve          int  // tokens the system prompt and tools take (reservedTokens)
	reserveValid     bool // reserve is current
	warnedReserve    bool // one-time warning that the reserve fills the window
	sent             sentRound
	cumulativeInput  int  // accumulated input tokens across this loop's rounds
	cumulativeCached int  // accumulated cache-read tokens across this loop's rounds
	cachingSupported bool // provider advertises prompt caching (gates the stall warning)
	warnedNoCaching  bool // one-time guard for the caching-stalled warning
	excludedNoted    int  // len(Excluded) when the last rebuild was noted (noteRoundOffer)

	// catalog is, in tool_loading mode stable, the tools array the loop
	// sends (syncStable); exhausted marks max_tool_calls_per_turn spent, so
	// the rest of the turn is sent tool choice none.
	catalog   offerSnapshot
	exhausted bool

	// acc is the live turn input. Held as a pointer rather than copied because
	// applyStateHandoff can swap the system prompt mid-loop, and the
	// final-turn re-ask must use the prompt in force when the loop ended.
	acc *providerInput

	// schemaWithheld records that ResponseFormat was kept off this loop's
	// rounds, so the final answer still owes a constrained re-ask. Set once at
	// construction: whether a schema was withheld is a property of the loop,
	// not of the round that happens to finish it.
	schemaWithheld bool

	// output is the pipeline's element channel, set only on the streaming path.
	// Its presence is what tells the final-turn re-ask to stream its answer —
	// with every round's text suppressed, that re-ask is the only text a
	// streaming consumer receives.
	output chan<- core.StreamElement

	// refused is what the reply of a round that failed after its call cost: a
	// hook denied it, so it is in no message.
	refused *types.CostInfo

	// reportsRounds sends each tool round's messages on output as the round
	// happens (ElementMetadata.RoundMessages).
	reportsRounds bool
}

// sentRound is the last round's input: what was sent, and the tokens the provider
// counted for it.
type sentRound struct {
	provider providers.Provider
	messages int // how many of the loop's messages
	reserve  int // reservedTokens at the time
	tokens   int // all input tokens, cached or not; 0 when not known
}

// keepInterruptedReply appends and persists a streamed round's partial reply
// when the round failed because it was interrupted, and returns the loop's
// messages. The turn's context may be the thing that was canceled, and the
// partial reply is exactly what must not be lost with it.
func (tl *toolLoop) keepInterruptedReply(ctx context.Context, response *types.Message, round int) []types.Message {
	if response.FinishReason == types.FinishReasonInterrupted {
		tl.messages = append(tl.messages, *response)
		tl.persistMessages(context.WithoutCancel(ctx), round)
	} else {
		tl.refused = response.CostInfo
	}
	return tl.messages
}

// withCost puts on err, which ended the loop, what the loop spent that the
// MessageLog does not have (core.TurnCost).
func (tl *toolLoop) withCost(err error) error {
	if err == nil {
		return nil
	}
	unlogged := tl.messages[min(tl.persistedIdx, len(tl.messages)):]
	return core.WithTurnCost(err, core.TotalCost(core.MessagesCost(unlogged), tl.refused))
}

// reportRound sends msgs, a tool round's messages, downstream as a
// RoundMessages element when the loop reports its rounds. It is a progress
// report, so a consumer that has gone away does not fail the turn: the send
// gives up when ctx is done.
func (tl *toolLoop) reportRound(ctx context.Context, msgs []types.Message) {
	if !tl.reportsRounds || tl.output == nil || len(msgs) == 0 {
		return
	}
	elem := core.StreamElement{Timestamp: core.TimeNow(), Priority: core.PriorityNormal}
	elem.Meta.RoundMessages = msgs
	_ = core.SendStreamElement(ctx, elem, tl.output)
}

// afterStreamedRound is afterRound for a streamed round. It reports the
// round's calls before they run and, when the turn goes on, the results they
// gave (reportRound).
func (tl *toolLoop) afterStreamedRound(
	ctx context.Context, allowedTools []string, response *types.Message, hasToolCalls bool, rr RoundRef,
) (bool, []types.Message, error) {
	if hasToolCalls {
		tl.reportRound(ctx, []types.Message{*response})
	}
	resultsFrom := len(tl.messages) // afterRound appends the response, then the results we report
	if done, msgs, err := tl.afterRound(ctx, allowedTools, response, hasToolCalls, rr); done {
		return true, msgs, err
	}
	tl.reportRound(ctx, toolMessagesOf(tl.messages[resultsFrom:]))
	return false, nil, nil
}

// toolMessagesOf copies the tool messages in msgs.
func toolMessagesOf(msgs []types.Message) []types.Message {
	var out []types.Message
	for i := range msgs {
		if msgs[i].Role == core.RoleTool {
			out = append(out, msgs[i])
		}
	}
	return out
}

// reservedTokens estimates what the next round sends besides its messages —
// the system prompt and the tool definitions — computed once and again only
// after a handoff or a tool rebuild changes them (invalidateReserve).
func (tl *toolLoop) reservedTokens() int {
	if tl.reserveValid {
		return tl.reserve
	}
	tokens := 0
	if tl.acc != nil {
		tokens = tokenizer.CountTokens(tl.acc.systemPrompt)
	}
	if tl.providerTools != nil {
		raw, err := json.Marshal(tl.providerTools)
		if err != nil {
			logger.Debug("tool definitions not counted toward the compaction reserve", "error", err)
		} else {
			tokens += tl.stage.offerState().inContext(tokenizer.CountTokens(string(raw)))
		}
	}
	tl.reserve, tl.reserveValid = tokens, true
	return tokens
}

// invalidateReserve marks the reserve stale after the system prompt or the
// tool definitions changed.
func (tl *toolLoop) invalidateReserve() { tl.reserveValid = false }

// movePersistedBoundary keeps persistedIdx pointing past the messages already
// in the log after a compaction removed some: only removals before the
// boundary move it. A strategy that does not report which it removed is
// taken to have removed persisted ones, the usual case since persistence
// follows every round.
func (tl *toolLoop) movePersistedBoundary(before int, cr *compaction.CompactResult) {
	removed := before - len(cr.Messages)
	if removed <= 0 {
		return
	}
	if cr.RemovedIndices != nil {
		removed = 0
		for _, i := range cr.RemovedIndices {
			if i < tl.persistedIdx {
				removed++
			}
		}
	}
	tl.persistedIdx = max(0, tl.persistedIdx-removed)
}

// compactBeforeRound folds stale tool results to the budget of the provider
// round runs on, once, just before it: after the previous round's results
// were appended and after any workflow handoff switched the provider, which
// may have a smaller context window. A turn's first round is compacted like that
// only when a handoff already moved it off the stage's own provider (a resumed
// turn), and else only when it does not fit (fitFirstRound).
func (tl *toolLoop) compactBeforeRound(round int) {
	if tl.stage.config == nil || tl.stage.config.Compactor == nil {
		return
	}
	defer func() {
		tl.offerSearch()
		tl.sent = sentRound{provider: tl.stage.callProvider(), messages: len(tl.messages), reserve: tl.reservedTokens()}
	}()
	compactor := tl.stage.config.Compactor
	if pb, ok := compactor.(compaction.ProviderBudgetedCompaction); ok {
		compactor = pb.ForProvider(tl.stage.callProvider())
	}
	if round == 1 && sameProvider(tl.stage.callProvider(), tl.stage.provider) {
		tl.fitFirstRound(compactor)
		return
	}
	// Compact against the round's whole input: the messages plus what else it
	// sends, so a large system prompt or many tools leave the messages less
	// room. Passed as lastInputTokens, which every strategy, a wrapper
	// included, already compares against its budget.
	input := 0
	if budget := compactor.TokenBudget(); budget > 0 {
		reserved := tl.reservedTokens()
		if reserved >= budget && !tl.warnedReserve {
			tl.warnedReserve = true
			logger.Warn("the system prompt and tool definitions alone fill the context window; "+
				"compacting the messages cannot make the request fit",
				"reserved_tokens", reserved, "budget_tokens", budget)
		}
		input = tl.inputTokens(reserved)
	}
	before := len(tl.messages)
	cr := compactor.Compact(compaction.Copy(tl.modelMessages()), input)
	// The turn keeps what was folded whole, for the store and whoever reads the
	// response. Only the model is sent the folded text. A provider hook may redact
	// a message when it is first sent, so one that no hook has seen is not kept.
	keep := len(tl.messages)
	if tl.stage.hookRegistry.HasProviderHooks() {
		keep = tl.sent.messages
	}
	tl.messages = compaction.Record(tl.messages, &cr, keep)
	tl.movePersistedBoundary(before, &cr)
	if cr.MessagesFolded > 0 && tl.stage.emitter != nil {
		// Reported against the round whose results were compacted.
		tl.stage.emitter.ContextCompacted(round-1, cr.OriginalTokens, cr.CompactedTokens,
			cr.MessagesFolded, compactor.TokenBudget())
	}
}

// firstRoundLimit is the share of the context window a turn's first request may take.
const firstRoundLimit = 0.9

// fitFirstRound folds the history of a turn whose first request would not fit the
// context window. The last turn's requests may have fitted because it was compacted,
// and the history is whole again: a message log has it so. A history that fits is left
// alone, as folding it would cost the provider's prompt cache on every turn.
//
// Only what the model has already had is folded, not what came since its last reply, and
// nothing is removed or rewritten: a strategy that does more than fold changes nothing
// here, as the messages are the conversation's and not this turn's.
func (tl *toolLoop) fitFirstRound(compactor compaction.CompactionStrategy) {
	budget := compactor.TokenBudget()
	if budget <= 0 {
		return
	}
	// The messages the model is sent, and where they are in the turn's.
	var history []types.Message
	var at []int
	left := hist.ModelContextMask(tl.messages)
	for i := range tl.messages {
		if len(left) == 0 || !left[i] {
			history, at = append(history, tl.messages[i]), append(at, i)
		}
	}
	view := compaction.ModelView(history)
	size := tl.countTokens(view)
	input := size + tl.reservedTokens()
	if input <= int(firstRoundLimit*float64(budget)) {
		return
	}
	cr := compactor.Compact(compaction.Copy(view), input)
	folded, count := compaction.RecordFolds(history, &cr, lastReply(history))
	if count == 0 {
		return
	}
	if tl.stage.hookRegistry.HasProviderHooks() {
		// A hook that redacts sees only the folded text, so the whole is not kept.
		folded = compaction.ModelView(folded)
	}
	tl.messages = slices.Clone(tl.messages)
	for i := range folded {
		tl.messages[at[i]] = folded[i]
	}
	if tl.stage.emitter != nil {
		saved := size - tl.countTokens(compaction.ModelView(folded))
		tl.stage.emitter.ContextCompacted(0, input, input-saved, count, budget)
	}
}

// lastReply is the index of the last assistant message, or 0 when there is none.
func lastReply(msgs []types.Message) int {
	for i := len(msgs) - 1; i > 0; i-- {
		if msgs[i].Role == core.RoleAssistant {
			return i
		}
	}
	return 0
}

// modelMessages is the loop's messages as the model is sent them: with what
// compaction folded.
func (tl *toolLoop) modelMessages() []types.Message { return compaction.ModelView(tl.messages) }

// countTokens estimates the tokens of messages for the model the next round runs on: what a
// document takes, above all, is not the same for each.
func (tl *toolLoop) countTokens(messages []types.Message) int {
	family := tokenizer.GetModelFamily(tl.stage.callProvider().Model())
	return tokenizer.NewHeuristicTokenCounter(family).CountMessageTokens(messages)
}

// inputTokens is the size of the next round's input, of which reserved is not
// messages: what the provider counted for the last round, and an estimate of only
// what has changed since. All of it is an estimate when there is no count to go by:
// none was reported, the round goes to another provider, which counts differently, or
// the count is under half the estimate, so it leaves out part of the input.
func (tl *toolLoop) inputTokens(reserved int) int {
	estimate := tl.countTokens(tl.modelMessages()) + reserved
	if tl.sent.tokens == 0 || tl.sent.messages > len(tl.messages) ||
		!sameProvider(tl.sent.provider, tl.stage.callProvider()) {
		return estimate
	}
	counted := tl.sent.tokens + reserved - tl.sent.reserve + tl.countTokens(tl.messages[tl.sent.messages:])
	if counted < estimate/2 {
		return estimate
	}
	return counted
}

// applyHandoffCall switches the next round to call's provider and parameters.
// Reports whether the provider changed. nil keeps the current call.
func (s *ProviderStage) applyHandoffCall(call *HandoffCall) (providerChanged bool) {
	if call == nil || call.Provider == nil {
		return false
	}
	current := s.activeCallOrDefault()
	same := sameProvider(call.Provider, current.provider)
	if same && sameCallParams(&call.Params, &current.params) {
		return false
	}
	s.active.Store(&activeCall{provider: call.Provider, params: call.Params})
	return !same
}

// sameProvider reports whether a and b are the same provider value, without
// the panic == raises on an interface holding an uncomparable type.
func sameProvider(a, b providers.Provider) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	ta := reflect.TypeOf(a)
	if ta != reflect.TypeOf(b) {
		return false
	}
	if !ta.Comparable() {
		// A value-type provider holding a map or slice: identity is out of
		// reach, so the same type and id stands for the same provider.
		return a.ID() == b.ID()
	}
	return a == b
}

// applyToolSelector narrows acc.allowedTools through the configured
// external Selector. Mutates acc in place so subsequent rebuilds
// (afterRound on tool rejection) see the same narrowed set. No-op
// when no selector is configured, the candidate list is empty, the
// user query is empty, the selector errors, or the selection result
// is empty — fallback is always "use the full eligible list."
func (s *ProviderStage) applyToolSelector(ctx context.Context, acc *providerInput) {
	if s.config == nil || s.config.ToolSelector == nil || (s.toolRegistry == nil && !s.toolsetMode()) {
		return
	}
	query := lastUserMessageText(acc.messages)
	candidates := s.toolCandidates(acc.allowedTools)
	if query == "" || len(candidates) == 0 {
		return
	}
	ids, err := s.config.ToolSelector.Select(ctx,
		selection.Query{Text: query, Kind: selectionKindTool, K: len(candidates)},
		candidates,
	)
	if err != nil || len(ids) == 0 {
		return
	}
	if narrowed := IntersectInOrder(acc.allowedTools, ids); len(narrowed) > 0 {
		acc.eligibleTools = acc.allowedTools
		acc.allowedTools = narrowed
	}
}

// toolCandidates resolves the named tool list against the registry and
// returns one Candidate per registered entry. Unknown names are
// dropped silently.
func (s *ProviderStage) toolCandidates(names []string) []selection.Candidate {
	out := make([]selection.Candidate, 0, len(names))
	for _, name := range names {
		td := s.candidateTool(name)
		if td == nil {
			continue
		}
		out = append(out, selection.Candidate{
			ID:          td.Name,
			Name:        td.Name,
			Description: td.Description,
		})
	}
	return out
}

// candidateTool is the tool a selector candidate describes: the toolset's
// entry with a toolset, else the registry's tool. Nil when there is none.
func (s *ProviderStage) candidateTool(name string) *tools.ToolDescriptor {
	if s.toolsetMode() {
		if e, ok := s.config.Toolset.Lookup(name); ok {
			return e.Descriptor
		}
		return nil
	}
	return s.toolRegistry.Get(name)
}

// IntersectInOrder returns the elements of source that appear in keep,
// preserving source order.
func IntersectInOrder(source, keep []string) []string {
	keepSet := make(map[string]bool, len(keep))
	for _, id := range keep {
		keepSet[id] = true
	}
	out := make([]string, 0, len(keep))
	for _, name := range source {
		if keepSet[name] {
			out = append(out, name)
		}
	}
	return out
}

// lastUserMessageText returns the concatenated text of the most
// recent user message in the slice, or "" when none is found. A message
// without parts is its Content, as a composition step's input is. What the runtime said,
// as of a step's exit gate, is no user's.
func lastUserMessageText(msgs []types.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != core.RoleUser || msgs[i].FromRuntime() {
			continue
		}
		return messageText(&msgs[i])
	}
	return ""
}

// messageText is the text of a message's parts, or its Content when it has none.
func messageText(msg *types.Message) string {
	if len(msg.Parts) == 0 {
		return msg.Content
	}
	var texts []string
	for _, p := range msg.Parts {
		if p.Type == types.ContentTypeText && p.Text != nil {
			texts = append(texts, *p.Text)
		}
	}
	return strings.Join(texts, " ")
}

// policy returns the tool policy in force for this turn: the policy this stage
// was built with, merged with the tool_policy of the prompt PromptAssemblyStage
// loaded onto TurnState. Limits only narrow — see pipeline.MergeToolPolicy for
// how this relates to composition max_steps and workflow budgets.
//
// It is the prompt the turn STARTED with. An in-turn workflow handoff
// (state_handoff.go) swaps the system prompt and tools mid-turn but not the
// template, so the new state's tool_policy applies from its next turn.
//
// Every read of the policy goes through here; never read s.toolPolicy directly,
// or the prompt's tool_policy is silently ignored again.
func (s *ProviderStage) policy() *pipeline.ToolPolicy {
	if s.turnState == nil || s.turnState.Template == nil {
		return s.toolPolicy
	}
	return pipeline.MergeToolPolicy(s.toolPolicy, s.turnState.Template.ToolPolicy)
}

// getMaxRounds returns the maximum number of tool call rounds.
func (s *ProviderStage) getMaxRounds() int {
	if p := s.policy(); p != nil && p.MaxRounds > 0 {
		return p.MaxRounds
	}
	return DefaultMaxRounds
}

// getMaxIdenticalToolCalls returns the threshold for aborting a loop where the
// same tool is called repeatedly with identical arguments.
//
//nolint:unused // tests call it on the stage
func (s *ProviderStage) getMaxIdenticalToolCalls() int {
	return s.runner().getMaxIdenticalToolCalls()
}

// canonicalArgs returns a stable, order-insensitive string representation of
// raw JSON arguments for use as an identical-call detection key. If the raw
// bytes cannot be parsed as JSON, the raw bytes are used directly so the key
// is still meaningful (just byte-order-sensitive).
func canonicalArgs(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return string(raw)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return string(raw)
	}
	return string(b)
}

func (s *ProviderStage) executeStreamingMultiRound(
	ctx context.Context,
	acc *providerInput,
	output chan<- core.StreamElement,
) (_ []types.Message, turnErr error) {
	s.applyToolSelector(ctx, acc)
	loop, err := s.newToolLoop(acc)
	if err != nil {
		return nil, err
	}
	defer func() { turnErr = loop.withCost(turnErr) }()
	loop.output = output
	// A per-turn execution reports its tool rounds as they happen; the
	// continuous (duplex) mode delimits its turns with its own elements.
	loop.reportsRounds = s.config == nil || !s.config.Streaming
	loop.preSeedLog(ctx)
	// Reconcile before the first round. A resumed execution (HITL approval,
	// deferred client tool) re-ran PromptAssemblyStage, which reset the prompt
	// to the state the pipeline was built for even though the workflow has
	// already moved on. Nothing is "pending" by then, so only a comparison
	// against the current state recovers it.
	if stop, hErr := s.applyStateHandoff(ctx, acc, loop); hErr != nil {
		return loop.messages, hErr
	} else if stop {
		return loop.messages, nil
	}
	for round := 1; round <= loop.MaxRounds; round++ {
		if err := contextEndedAfterRound(ctx, round); err != nil {
			return loop.messages, err
		}
		loop.compactBeforeRound(round)
		rr := RoundRef{Round: round, ProviderCallID: NewProviderCallID()}
		sent := loop.modelMessages()
		params := &streamingRoundParams{
			messages:       sent,
			systemPrompt:   acc.systemPrompt,
			providerTools:  loop.providerTools,
			toolChoice:     loop.toolChoice,
			round:          round,
			metadata:       acc.metadata,
			providerCallID: rr.ProviderCallID,
			reportsEnd:     loop.reportsRounds,
		}
		response, hasToolCalls, err := s.executeStreamingRound(ctx, params, output)
		loop.messages = compaction.KeepEdits(loop.messages, sent)
		if err != nil {
			return loop.keepInterruptedReply(ctx, &response, round), err
		}
		// Same per-round stamp/handoff as the unary loop — the next round's
		// streamingRoundParams re-read acc.systemPrompt and loop.providerTools,
		// so a mid-loop swap takes effect there.
		s.stampWorkflowState(&response)
		s.markRoundTextEnd(ctx, &response, hasToolCalls, output)
		if done, msgs, err := loop.afterStreamedRound(ctx, acc.allowedTools, &response, hasToolCalls, rr); done {
			return msgs, err
		}
		if stop, hErr := s.applyStateHandoff(ctx, acc, loop); hErr != nil {
			return loop.messages, hErr
		} else if stop {
			return loop.messages, nil
		}
	}
	// Unreachable: afterRound returns done with an error at round == maxRounds,
	// so every exit goes through it. Kept as a compile-time fallthrough.
	return loop.messages, nil
}

// promptCachingProvider is optionally implemented by providers that support
// prompt caching. The caching-stall warning only fires for providers that
// advertise support, so a provider without caching (local models, etc.) never
// produces false "caching not engaging" warnings.
type promptCachingProvider interface {
	SupportsPromptCaching() bool
}

// cachingStallRounds is how many rounds of a tool loop must pass with a large,
// uncached input before we warn that prompt caching isn't engaging.
const cachingStallRounds = 3

// warnIfCachingStalled emits a one-time warning when an agent loop has run
// several rounds re-sending a large input with zero cache reads — the signature
// of prompt caching not engaging (an unstable request prefix). It is the
// operational backstop for the non-deterministic-tool-order class of bug, which
// silently re-bills the full context at full price every round. Gated on the
// provider advertising caching support so no-cache providers don't false-alarm.
// Cheap: a couple of int comparisons per round.
func (tl *toolLoop) warnIfCachingStalled(round int) {
	if tl.warnedNoCaching || !tl.cachingSupported || round < cachingStallRounds {
		return
	}
	// Average input per round as a proxy for "there is a substantial prefix that
	// caching would help" (Claude's cacheable floor is ~2048 tokens).
	avgInput := tl.cumulativeInput / (round + 1)
	if tl.cumulativeCached == 0 && avgInput >= 2048 {
		tl.warnedNoCaching = true
		logger.Warn("prompt caching not engaging: zero cache reads over a multi-round tool loop "+
			"with a large input — verify the provider supports caching and the request prefix "+
			"(tools+system) is stable across rounds",
			"rounds", round+1,
			"avg_input_tokens", avgInput,
			"cumulative_input_tokens", tl.cumulativeInput)
	}
}

func (s *ProviderStage) newToolLoop(acc *providerInput) (*toolLoop, error) {
	// The one place both multi-round paths pass through exactly once per turn,
	// and therefore where the turn's offered set begins.
	s.resetOffered()
	s.offerState().setAllowed(acc.promptTools())
	s.offerState().setResultLine("")
	s.offerState().withholdSearch(false)
	s.offerState().setSystemSearch(s.holdsSearch())
	if s.holdsSearch() {
		s.offerState().setResultLine(s.resultSearchLine())
		s.offerState().withholdSearch(len(s.shortenedResults(acc.messages)) == 0)
	}
	// Seeded with the cost already incurred in this conversation (prior
	// turns), so MaxCostUSD bounds the whole RUN, not just this turn's loop.
	// Arena builds a fresh pipeline (and toolLoop) per turn, so without this
	// seed the cap would reset every turn and a multi-turn run could spend
	// MaxCostUSD per turn. History cost is carried on the input messages'
	// CostInfo.
	turn := s.runner().NewTurn(acc.messages, s.getMaxRounds())
	var (
		providerTools interface{}
		toolChoice    string
		catalog       offerSnapshot
		err           error
	)
	if s.stableTools() {
		providerTools, toolChoice, catalog, err = s.buildStableTools(s.catalogOffer(acc))
	} else {
		providerTools, toolChoice, err = s.buildProviderTools(acc.allowedTools, turn.Excluded)
	}
	if err != nil {
		return nil, fmt.Errorf("provider stage: %w", err)
	}
	if providerTools == nil {
		s.warnToolsDropped(acc.allowedTools)
	}
	s.noteTurnOffer(acc)
	cachingSupported := supportsPromptCaching(s.callProvider())
	tl := &toolLoop{
		ToolTurn:         turn,
		stage:            s,
		acc:              acc,
		schemaWithheld:   s.withholdsSchema(providerTools),
		messages:         acc.messages,
		providerTools:    providerTools,
		toolChoice:       toolChoice,
		cachingSupported: cachingSupported,
		lastPersistedSeq: len(acc.messages), // history already in store
		persistedIdx:     len(acc.messages),
		catalog:          catalog,
	}
	if s.stableTools() {
		tl.prepareActive()
		tl.chooseTool(false, false)
	}
	return tl, nil
}

// afterRound handles tool execution, rejection tracking, and loop control after
// a provider round completes. Returns (done, messages, error). When done is true,
// the caller should return immediately with the provided messages and error.
func (tl *toolLoop) afterRound(
	ctx context.Context,
	allowedTools []string,
	response *types.Message,
	hasToolCalls bool,
	rr RoundRef,
) (bool, []types.Message, error) {
	round := rr.Round
	tl.messages = append(tl.messages, *response)

	// Emit this round's assembled reasoning before its tool events, matching
	// the causal order a consumer renders: the model reasons, then calls.
	//
	// This is the only emit site for both the unary and streaming paths — they
	// converge here with the response and the round in hand — so the two cannot
	// drift. It is also the signal a consumer WITHOUT a recording stage
	// depends on: message.created only exists when RecordingStage is wired, so
	// without this the accumulated trace never leaves the process and the
	// consumer is left re-accumulating reasoning.delta fragments.
	if tl.stage.emitter != nil {
		tl.stage.emitter.ReasoningCompletedCtx(ctx, response.Reasoning, rr.Round, rr.ProviderCallID)
	}

	// The turn's runner is rebuilt from the stage's current fields each round,
	// as every other use of it is (runner).
	if tl.ToolTurn != nil {
		tl.r = tl.stage.runner()
		tl.r.shortened = tl.shortened
	}

	// Track cumulative cost for budget enforcement
	tl.addRoundTokens(response)
	costErr := tl.AddCost(response.CostInfo)
	tl.warnIfCachingStalled(round)
	if costErr != nil {
		tl.persistMessages(ctx, round)
		return true, tl.messages, costErr
	}

	if !hasToolCalls {
		// The loop has ended. This is the first and only moment that is
		// knowable, so a withheld schema is applied here — the answer that
		// revealed the ending is regenerated under it. Before persistMessages,
		// so the log holds the constrained answer rather than the discarded one.
		// A turn a guardrail blocked is not: its reply is the guardrail's
		// message, and a re-ask would send what it blocked to the model.
		if tl.schemaWithheld && !hist.IsMarkedBlockedInput(response) {
			tl.reaskUnderSchema(ctx, rr)
		}
		tl.persistMessages(ctx, round)
		return true, tl.messages, nil
	}

	calls := WithArguments(response.ToolCalls, response.FinishReason == types.FinishReasonMaxOutputTokens)
	return tl.applyRound(ctx, allowedTools, tl.RunRound(ctx, calls, rr), round)
}

// applyRound folds a tool round's outcome into the loop: appends its results,
// persists them, rebuilds the offered tools when the round changed them, and
// ends the turn when the round says to. Returns afterRound's (done, messages,
// error).
func (tl *toolLoop) applyRound(
	ctx context.Context, allowedTools []string, out RoundOutcome, round int,
) (bool, []types.Message, error) {
	if out.Err != nil && !out.Stop {
		tl.refused = core.TotalCost(tl.refused, core.TurnCost(out.Err)) // of the calls, which no message answers
		return true, tl.messages, out.Err
	}
	tl.messages = append(tl.messages, out.Results...)
	if len(out.Pending) > 0 {
		tl.persistMessages(ctx, round)
		return true, tl.messages, &tools.ErrToolsPending{Pending: out.Pending}
	}
	var maxRounds *core.MaxRoundsError
	if out.Err != nil && !errors.As(out.Err, &maxRounds) {
		// A repeated-call loop that survived the nudge.
		tl.persistMessages(ctx, round)
		return true, tl.messages, out.Err
	}
	core.ResetIdleFromContext(ctx)
	tl.persistMessages(ctx, round)

	// Rebuild the tools array when this round changed what the model may call:
	// a tool crossed the rejection threshold (excluded), or a tool call such as
	// skill__activate / skill__deactivate changed the granted set. Rebuilding
	// busts the provider's cached prefix, so it happens only on a real change.
	// A nudged round's other calls change it as any round's do.
	if err := tl.rebuildToolsIfChanged(allowedTools, out); err != nil {
		return true, tl.messages, err
	}

	tl.chooseTool(true, out.Nudged)

	// max_tool_calls_per_turn spent: offer no tools from here on, so the next
	// round is the model's answer rather than more calls to reject. In
	// stable mode the array stays, under tool choice none (stableChoiceNone).
	if out.OfferExhausted && tl.stage.stableTools() {
		tl.exhausted = true
		if tl.stage.toolsetMode() {
			tl.prepareToolsetActive() // the model may call nothing more
		}
		tl.chooseTool(true, out.Nudged)
	} else if out.OfferExhausted {
		tl.providerTools = nil
		tl.invalidateReserve()
		tl.toolChoice = ""
		tl.stage.withdrawOffer(events.ToolOfferReasonExhausted)
	}

	// termination.tool_called, or the round limit. The round's results are
	// already recorded in tl.messages.
	if out.Stop {
		return true, tl.messages, out.Err
	}
	return false, nil, nil
}

// useTools makes rebuilt the tools array the next round is offered, and
// decides the tool choice for it (chooseTool).
func (tl *toolLoop) useTools(rebuilt interface{}) {
	if rebuilt == nil {
		tl.stage.warnToolsDropped(tl.acc.allowedTools)
	}
	tl.providerTools = rebuilt
	tl.invalidateReserve()
	tl.chooseTool(false, false)
}

// chooseTool decides the tool choice for the next round, after a round
// (roundEnded) or a change to the tools array; every path that changes
// either goes through it:
//
//   - after a round that was not nudged, the choice is auto;
//   - a forced choice (required, any, or a tool's name) is kept, a nudged
//     round's retry included, while the tools the provider was last sent fit
//     it (ToolRunner.choiceFits), and falls back to auto when they do not;
//   - in tool_loading mode stable, none once the model may call no tool in
//     the array (stableChoiceNone). There the tools a forced choice must fit
//     are those the model may call, not the whole array.
func (tl *toolLoop) chooseTool(roundEnded, nudged bool) {
	switch {
	case tl.stableChoiceNone():
		tl.toolChoice = ToolChoiceNone
	case roundEnded && !nudged:
		tl.toolChoice = toolChoiceAuto
	case isForcedChoice(tl.toolChoice) && !tl.stage.runner().choiceFits(tl.toolChoice):
		tl.toolChoice = toolChoiceAuto
	}
}

// isForcedChoice reports whether tool choice choice forces a call: required,
// or a tool's name.
func isForcedChoice(choice string) bool {
	return choice != "" && choice != toolChoiceAuto && choice != ToolChoiceNone
}

// addRoundTokens accumulates a round's token usage for the caching-stall
// warning, and notes its input for the next compaction. A nil cost adds nothing.
func (tl *toolLoop) addRoundTokens(response *types.Message) {
	cost := response.CostInfo
	if cost == nil {
		return
	}
	tl.cumulativeInput += cost.InputTokens
	tl.cumulativeCached += cost.CachedTokens
	if response.Meta[types.MetaToolSearch] == nil {
		// A tool search has the model read its input again, and Claude counts both.
		tl.sent.tokens = cost.InputTokens + cost.CachedTokens + cost.CacheWriteTokens()
	}
}

// rebuildToolsIfChanged rebuilds the tools array when this round changed what
// the model may call: the round reported an offer change (a tool excluded, the
// granted set moved), or DescribeTool now describes the tools differently (a
// mid-turn workflow transition narrowing the skill index). Rebuilding busts the
// provider's cached prefix, so it happens only on a real change.
//
// In tool_loading mode stable the array is rebuilt only when the catalog
// changed, and what the model may call is prepared again either way
// (syncStable).
func (tl *toolLoop) rebuildToolsIfChanged(allowedTools []string, out RoundOutcome) error {
	if tl.stage.stableTools() {
		rebuilt, err := tl.syncStable()
		if err != nil {
			return fmt.Errorf("provider stage: rebuild tools: %w", err)
		}
		if rebuilt {
			tl.noteStableRoundOffer()
		}
		return nil
	}
	var offered *describedTools
	if !out.OfferChanged {
		var describedChanged bool
		if describedChanged, offered = tl.stage.describedToolsChanged(allowedTools, tl.Excluded); !describedChanged {
			return nil
		}
	}
	rebuilt, _, rebuildErr := tl.stage.rebuildProviderTools(allowedTools, tl.Excluded, offered)
	if rebuildErr != nil {
		return fmt.Errorf("provider stage: rebuild tools: %w", rebuildErr)
	}
	tl.useTools(rebuilt)
	tl.noteRoundOffer(out.OfferChanged)
	return nil
}

// preSeedLog writes the history messages that were already present in
// acc.messages (i.e. messages[0:lastPersistedSeq]) into the MessageLog.
// This ensures the full initial context is persisted before the first
// tool-loop round fires, so a mid-loop error doesn't lose the transcript.
// LogAppend's idempotent-dedup skips messages already stored from prior
// turns, so this is safe to call on every turn start.
func (tl *toolLoop) preSeedLog(ctx context.Context) {
	cfg := tl.stage.config
	if cfg == nil || cfg.MessageLog == nil || tl.persistedIdx == 0 {
		return
	}
	history := tl.messages[:tl.persistedIdx]
	if len(history) == 0 {
		return
	}
	stampMessageIDs(history)
	newTotal, err := cfg.MessageLog.LogAppend(ctx, cfg.MessageLogConvID, 0, history)
	if err != nil {
		logger.Warn("message log pre-seed failed", "error", err)
		return
	}
	// After pre-seeding, lastPersistedSeq reflects what's now in the store.
	// If the store already had these messages (multi-turn case), newTotal may
	// be > lastPersistedSeq (store has more history from previous turns).
	// Keep lastPersistedSeq as the larger of the two so we don't re-send old
	// messages in subsequent persistMessages calls.
	if newTotal > tl.lastPersistedSeq {
		tl.lastPersistedSeq = newTotal
	}
}

// withStableID gives msg the stable id id (types.MetaMessageID), on a Meta
// of its own, unless it has one.
func withStableID(msg *types.Message, id string) {
	if msg.ID() != "" || id == "" {
		return
	}
	meta := make(map[string]interface{}, len(msg.Meta)+1)
	for k, v := range msg.Meta {
		meta[k] = v
	}
	meta[types.MetaMessageID] = id
	msg.Meta = meta
}

// stampMessageIDs gives each message without a stable id one, in place, before
// the MessageLog stores it: the turn's messages carry on from here, so the id
// the log holds is the id the turn reports.
func stampMessageIDs(msgs []types.Message) {
	for i := range msgs {
		msgs[i] = types.EnsureMessageID(msgs[i])
	}
}

// persistMessages writes new messages to the MessageLog if configured.
// Best-effort: failures are logged but don't affect the tool loop.
func (tl *toolLoop) persistMessages(ctx context.Context, round int) {
	cfg := tl.stage.config
	if cfg == nil || cfg.MessageLog == nil {
		return
	}
	// The log's count and the transcript's persisted boundary are separate
	// numbers: the log can hold more history than this turn loaded, and a
	// compaction rule that removes messages (CollapsePairs) moves the boundary
	// back without changing the log.
	newMsgs := tl.messages[min(tl.persistedIdx, len(tl.messages)):]
	if len(newMsgs) == 0 {
		return
	}
	stampMessageIDs(newMsgs)
	newTotal, err := cfg.MessageLog.LogAppend(ctx, cfg.MessageLogConvID, tl.lastPersistedSeq, newMsgs)
	if err != nil {
		logger.Warn("message log append failed", "round", round, "error", err)
		return
	}
	tl.lastPersistedSeq = newTotal
	tl.persistedIdx = len(tl.messages)
}

// providerToolCount returns how many tool descriptors a round offers, for
// event emission; 0 when providerTools is nil or not a descriptor slice.
func providerToolCount(providerTools interface{}) int {
	if providerTools == nil {
		return 0
	}
	if toolDescs, ok := providerTools.([]*providers.ToolDescriptor); ok {
		return len(toolDescs)
	}
	return 0
}

// emitProviderCallStarted emits provider.call.started for a round. No-op
// without an emitter.
func (s *ProviderStage) emitProviderCallStarted(
	ctx context.Context, prov providers.Provider, messageCount, toolCount int, rr RoundRef,
) {
	if s.emitter == nil {
		return
	}
	s.emitter.ProviderCallStartedCtx(ctx, &events.ProviderCallStartedData{
		Provider:     prov.ID(),
		Model:        prov.Model(),
		MessageCount: messageCount,
		ToolCount:    toolCount,
		Labels:       s.config.Labels,
		Round:        rr.Round,
		CallID:       rr.ProviderCallID,
	})
}

// emitProviderCallFailed emits provider.call.failed for a round. No-op
// without an emitter.
func (s *ProviderStage) emitProviderCallFailed(
	ctx context.Context, prov providers.Provider, err error, duration time.Duration, rr RoundRef,
) {
	if s.emitter == nil {
		return
	}
	s.emitter.ProviderCallFailedCtx(ctx, &events.ProviderCallFailedData{
		Provider: prov.ID(),
		Model:    prov.Model(),
		Error:    err,
		Duration: duration,
		Source:   s.config.Source,
		Labels:   s.config.Labels,
		Round:    rr.Round,
		CallID:   rr.ProviderCallID,
	})
}

// emitProviderCallCompleted emits provider.call.completed for a round, with
// token counts and cost from costInfo when present. No-op without an emitter.
func (s *ProviderStage) emitProviderCallCompleted(
	ctx context.Context,
	prov providers.Provider,
	duration time.Duration,
	toolCallCount int,
	finishReason string,
	costInfo *types.CostInfo,
	rr RoundRef,
) {
	if s.emitter == nil {
		return
	}
	completedData := &events.ProviderCallCompletedData{
		Provider:      prov.ID(),
		Model:         prov.Model(),
		Duration:      duration,
		ToolCallCount: toolCallCount,
		FinishReason:  finishReason,
		Source:        s.config.Source,
		Labels:        s.config.Labels,
		Round:         rr.Round,
		CallID:        rr.ProviderCallID,
	}
	if costInfo != nil {
		completedData.InputTokens = costInfo.InputTokens
		completedData.OutputTokens = costInfo.OutputTokens
		completedData.CachedTokens = costInfo.CachedTokens
		completedData.CacheWriteTokens = costInfo.CacheWriteTokens()
		completedData.Cost = costInfo.TotalCost
	}
	s.emitter.ProviderCallCompletedCtx(ctx, completedData)
}

// stampCostIdentity fills the unified CostInfo identity fields (provider name,
// model, capability, latency) the provider left empty. No-op for a nil
// costInfo.
func stampCostIdentity(costInfo *types.CostInfo, prov providers.Provider, duration time.Duration) {
	if costInfo == nil {
		return
	}
	if costInfo.ProviderName == "" {
		costInfo.ProviderName = prov.Name()
	}
	if costInfo.Model == "" {
		costInfo.Model = prov.Model()
	}
	if costInfo.Capability == "" {
		costInfo.Capability = string(prov.Type())
	}
	if costInfo.Latency == 0 {
		costInfo.Latency = duration
	}
}

func (s *ProviderStage) executeRound(
	ctx context.Context,
	messages []types.Message,
	systemPrompt string,
	providerTools interface{},
	toolChoice string,
	rr RoundRef,
	metadata map[string]interface{},
) (types.Message, bool, error) {
	round := rr.Round
	prov := s.callProvider() // one read per round: events, call and cost agree
	core.ResetIdleFromContext(ctx)
	systemPrompt = s.roundSystemPrompt(systemPrompt)
	// Interrupted replies stay in the transcript but never go back to the
	// model, its guardrails, or the tool-path decision. Blocked input turns
	// are found first, on the history as given (see hist.WithoutInterrupted).
	given := messages
	messages, blockedTurns := hist.WithoutInterrupted(given)

	blocked, handled, hookErr := s.runBeforeCallHooks(ctx, messages, systemPrompt, round, metadata)
	keepHookEdits(given, messages)
	if handled {
		return blocked, false, hookErr
	}

	// Build provider request. A turn an input guardrail blocked reaches the
	// hooks above but never the model (see hist.BlockedInputTurns).
	req := providers.PredictionRequest{
		System: systemPrompt,
		Messages: hist.WithRenderedMessageMetadata(
			s.requestMessages(hist.WithoutMasked(messages, blockedTurns)), hist.MessageMetadataTemplate(prov)),
		Seed:           s.config.Seed,
		ResponseFormat: s.roundResponseFormat(providerTools),
		Metadata:       metadata,
		ActiveTools:    s.requestActiveTools(providerTools),
	}
	s.applySampling(&req)

	// Normalize: merge any system-role messages from Messages into the System
	// field so all providers receive system context through the dedicated field.
	req.NormalizeMessages()

	if err := s.validateRequestContent(prov, &req); err != nil {
		return types.Message{}, false, err
	}

	// Count tools for event emission
	toolCount := providerToolCount(providerTools)

	logger.Debug("Provider round starting",
		"round", round,
		"messages", len(messages),
		"tools", providerTools != nil)

	s.reportOfferSent(ctx, round)
	// Emit provider call started event
	s.emitProviderCallStarted(ctx, prov, len(messages), toolCount, rr)

	// Call provider (with or without tools)
	startTime := time.Now()
	var resp providers.PredictionResponse
	var toolCalls []types.MessageToolCall
	var err error

	toolProvider, supportsTools := prov.(providers.ToolSupport)
	if s.useToolPath(providerTools, req.Messages, supportsTools) {
		// Use tool-aware provider interface
		if !supportsTools {
			return types.Message{}, false, errors.New("provider does not support tools")
		}
		resp, toolCalls, err = toolProvider.PredictWithTools(ctx, req, providerTools, toolChoice)
	} else {
		// Regular prediction
		resp, err = prov.Predict(ctx, req)
		toolCalls = resp.ToolCalls
	}

	duration := time.Since(startTime)

	if err != nil {
		logger.Error("Provider call failed", "error", err, "duration", duration)
		// Emit provider call failed event
		s.emitProviderCallFailed(ctx, prov, err, duration, rr)
		return types.Message{}, false, fmt.Errorf("provider call failed: %w", err)
	}

	// Emit provider call completed event
	s.emitProviderCallCompleted(ctx, prov, duration, len(toolCalls), resp.FinishReason, resp.CostInfo, rr)

	// Stamp the unified CostInfo identity fields if the provider didn't fill
	// them in itself. Most chat providers leave these empty since they only
	// populate the legacy token-cost fields; Imagen and post-migration
	// ancillary providers populate them at source. Either way, after this
	// stamp every assistant message's cost_info carries the provider name
	// and capability discriminator the breakdown / aggregation paths expect.
	stampCostIdentity(resp.CostInfo, prov, duration)

	// Build response message with latency and cost info
	responseMsg := types.Message{
		Role:         core.RoleAssistant,
		Content:      resp.Content,
		Parts:        resp.Parts,
		Reasoning:    resp.Reasoning,
		ToolCalls:    toolCalls,
		Timestamp:    core.TimeNow(),
		LatencyMs:    duration.Milliseconds(),
		CostInfo:     resp.CostInfo,
		FinishReason: resp.FinishReason,
	}

	stampToolSearch(&responseMsg, resp.ToolSearch)
	s.stampToolsOffered(&responseMsg)

	// Run AfterCall hooks
	if err := s.runAfterCallHooks(ctx, &afterCallParams{
		messages:     messages,
		systemPrompt: systemPrompt,
		round:        round,
		metadata:     metadata,
		duration:     duration,
		responseMsg:  &responseMsg,
		toolCalls:    &toolCalls,
	}); err != nil {
		return responseMsg, false, err
	}

	logger.Debug("Provider round completed",
		"round", round,
		"duration", duration,
		"latencyMs", responseMsg.LatencyMs,
		"tool_calls", len(toolCalls))

	// Check for tool calls
	hasToolCalls := len(toolCalls) > 0

	return responseMsg, hasToolCalls, nil
}

func (s *ProviderStage) executeStreamingRound(
	ctx context.Context,
	params *streamingRoundParams,
	output chan<- core.StreamElement,
) (types.Message, bool, error) {
	core.ResetIdleFromContext(ctx)
	prov := s.callProvider() // one read per round: events, call and cost agree
	params.systemPrompt = s.roundSystemPrompt(params.systemPrompt)
	// Interrupted replies stay in the transcript but never go back to the
	// model, its guardrails, or the tool-path decision. Blocked input turns
	// are found first, on the history as given (see hist.WithoutInterrupted).
	var blockedTurns []bool
	given := params.messages
	params.messages, blockedTurns = hist.WithoutInterrupted(given)

	blocked, handled, hookErr := s.runBeforeCallHooks(
		ctx, params.messages, params.systemPrompt, params.round, params.metadata)
	keepHookEdits(given, params.messages)
	if handled {
		if hookErr == nil {
			if emitErr := s.emitBlockedTurnText(ctx, &blocked, output); emitErr != nil {
				return blocked, false, emitErr
			}
		}
		return blocked, false, hookErr
	}

	// Build provider request. A turn an input guardrail blocked reaches the
	// hooks above but never the model (see hist.BlockedInputTurns).
	req := providers.PredictionRequest{
		System: params.systemPrompt,
		Messages: hist.WithRenderedMessageMetadata(
			s.requestMessages(hist.WithoutMasked(params.messages, blockedTurns)), hist.MessageMetadataTemplate(prov)),
		Seed:           s.config.Seed,
		Metadata:       params.metadata,
		ResponseFormat: s.roundResponseFormat(params.providerTools),
		ActiveTools:    s.requestActiveTools(params.providerTools),
	}
	s.applySampling(&req)

	// Normalize: merge any system-role messages from Messages into the System
	// field so all providers receive system context through the dedicated field.
	req.NormalizeMessages()

	if err := s.validateRequestContent(prov, &req); err != nil {
		return types.Message{}, false, err
	}

	// Count tools for event emission
	toolCount := providerToolCount(params.providerTools)

	logger.Debug("Provider streaming round starting",
		"round", params.round,
		"messages", len(params.messages),
		"tools", params.providerTools != nil)

	rr := RoundRef{Round: params.round, ProviderCallID: params.providerCallID, messageID: types.NewMessageID()}

	s.reportOfferSent(ctx, params.round)
	// Emit provider call started event
	s.emitProviderCallStarted(ctx, prov, len(params.messages), toolCount, rr)

	startTime := time.Now()

	// Start the streaming request
	streamChan, err := s.startStreamingRequest(ctx, req, params.providerTools, params.toolChoice)
	if err != nil {
		duration := time.Since(startTime)
		// Emit provider call failed event
		s.emitProviderCallFailed(ctx, prov, err, duration, rr)
		s.endProviderCall(ctx, params, rr, nil, output)
		return types.Message{}, false, err
	}

	// Process all chunks and collect response
	suppressText := s.withholdsSchema(params.providerTools)
	got, err := s.processHeldStreamChunks(ctx, streamChan, output, rr, suppressText,
		func(text *HoldController) *StreamHold {
			return s.newStreamHold(ctx, s.streamHoldRequest(params), rr, text, suppressText)
		})
	content, toolCalls, costInfo, reasoning, chunkValidations, finishReason :=
		got.content, got.toolCalls, got.costInfo, got.reasoning, got.validations, got.finishReason
	duration := time.Since(startTime)

	if err != nil {
		// Emit provider call failed event
		s.emitProviderCallFailed(ctx, prov, err, duration, rr)
		kept := s.keptInterruptedReply(ctx, params, &got, duration, err)
		withStableID(&kept, rr.messageID)
		s.endProviderCall(ctx, params, rr, &kept, output)
		return kept, false, err
	}

	// Emit provider call completed event with cost info from streaming response
	// (token counts are present in the final chunk when available).
	s.emitProviderCallCompleted(ctx, prov, duration, len(toolCalls), finishReason, costInfo, rr)
	s.reportLateUsage(ctx, got.lateUsage, prov, rr)

	// Stamp identity fields onto the streaming-path cost info; mirrors the
	// non-streaming path above so every assistant message has a consistent
	// provider/capability stamp.
	stampCostIdentity(costInfo, prov, duration)

	// Build final response message with latency and cost info. Stamp any
	// chunk-interceptor firings up-front so downstream readers see streaming
	// guardrail decisions in msg.Validations the same way they see AfterCall
	// firings — without this, a guardrail that aborts mid-stream produces
	// no observable validation record.
	responseMsg := types.Message{
		Role:      core.RoleAssistant,
		Content:   content,
		ToolCalls: toolCalls,
		Reasoning: reasoning,
		Timestamp: core.TimeNow(),
		LatencyMs: duration.Milliseconds(),
		CostInfo:  costInfo,
		// Stamp the provider's own reason, mirroring the non-streaming path.
		// Enforcement below overwrites this with FinishReasonSafety when a
		// guardrail fires. Without it a streaming turn reports no finish
		// reason at all, so max_output_tokens and refusal are indistinguishable
		// from a normal completion once the SDK surfaces the field.
		FinishReason: finishReason,
		Validations:  chunkValidations,
	}
	stampToolSearch(&responseMsg, got.toolSearch)
	s.stampToolsOffered(&responseMsg)
	withStableID(&responseMsg, rr.messageID)
	if got.cut != nil {
		// The reply an output guardrail cut mid-stream is the one its verdict
		// leaves; it has no tool calls (interceptChunk).
		got.cut.Enforce(&responseMsg)
	}

	// Run AfterCall hooks, unless a chunk interceptor replaced the reply with
	// its own text: that text is not the model's, and a message that names
	// what it blocks would fail the check a second time.
	if !got.replaced {
		if err := s.runAfterCallHooks(ctx, &afterCallParams{
			messages:     params.messages,
			systemPrompt: params.systemPrompt,
			round:        params.round,
			metadata:     params.metadata,
			duration:     duration,
			responseMsg:  &responseMsg,
			toolCalls:    &toolCalls,
		}); err != nil {
			s.endProviderCall(ctx, params, rr, nil, output)
			return responseMsg, false, err
		}
	}
	if err := s.finishStreamedText(ctx, &got, &responseMsg, output, suppressText); err != nil {
		s.endProviderCall(ctx, params, rr, nil, output)
		return responseMsg, false, err
	}
	s.endProviderCall(ctx, params, rr, &responseMsg, output)

	logger.Debug("Provider streaming round completed",
		"round", params.round,
		"duration", duration,
		"latencyMs", responseMsg.LatencyMs,
		"tool_calls", len(toolCalls))

	return responseMsg, len(toolCalls) > 0, nil
}

// endProviderCall sends the ProviderCallEnd element that ends a streamed
// provider call, when the round reports it (streamingRoundParams.reportsEnd):
// after the call's last delta, before its tool calls run. msg is the reply
// the call leaves, stored under rr.messageID; nil, or an empty interrupted
// reply, for a call that failed and kept nothing. Only a completed reply's
// tool calls are reported: an interrupted reply's never run. The turn's
// context may be the thing that ended the call, so the send goes through
// CancelForwarder.
func (s *ProviderStage) endProviderCall(
	ctx context.Context, params *streamingRoundParams, rr RoundRef, msg *types.Message, output chan<- core.StreamElement,
) {
	if !params.reportsEnd || output == nil {
		return
	}
	end := &providers.ProviderCallEnd{MessageID: rr.messageID, FinishReason: types.FinishReasonError}
	if msg != nil && msg.Role == core.RoleAssistant {
		end.FinishReason = msg.FinishReason
		if msg.FinishReason != types.FinishReasonInterrupted {
			end.ToolCalls = append([]types.MessageToolCall(nil), msg.ToolCalls...)
		}
	}
	sendProviderCallEnd(ctx, end, output)
}

// sendProviderCallEnd sends end downstream as its own element.
func sendProviderCallEnd(ctx context.Context, end *providers.ProviderCallEnd, output chan<- core.StreamElement) {
	elem := core.StreamElement{Timestamp: core.TimeNow(), Priority: core.PriorityNormal}
	elem.Meta.ProviderCallEnd = end
	var fwd core.CancelForwarder
	fwd.Forward(ctx, output, elem)
}

// validateRequestContent fails a round whose input messages carry a media part
// the provider does not declare supporting, before anything is sent. It checks
// only providers that declare multimodal capabilities, and nothing when
// ProviderConfig.SkipContentValidation is set.
func (s *ProviderStage) validateRequestContent(prov providers.Provider, req *providers.PredictionRequest) error {
	if s.config.SkipContentValidation || providers.GetMultimodalProvider(prov) == nil {
		return nil
	}
	if err := providers.ValidateMultimodalRequest(prov, req); err != nil {
		return fmt.Errorf("request content not supported by provider: %w", err)
	}
	return nil
}

// messagesHaveToolLinkage reports whether the history contains assistant tool
// calls or tool results. Providers keep two message serializers — a tool-aware
// one and a plain one — and only the tool-aware one can represent that linkage
// (Claude's splits []claudeMessage vs []claudeToolMessage that way, so its
// plain path strips the linkage and the provider rejects the array). OpenAI's
// plain path now serializes with the tool-aware code and keeps the linkage, so
// the routing is not needed for it; it stays for the providers that still split.
func messagesHaveToolLinkage(messages []types.Message) bool {
	for i := range messages {
		if len(messages[i].ToolCalls) > 0 || messages[i].ToolResult != nil {
			return true
		}
	}
	return false
}

// useToolPath decides whether a round goes to the provider's tool-aware entry
// point. Having tools to declare is the obvious reason, but it is not the only
// one: buildProviderTools returns nil both when the pack never had tools and
// when the round's tools were filtered away (every tool excluded after repeated
// rejection, or tool_choice "none"). In the second case the history already
// carries tool linkage, so the tool-aware serializer is still required even
// though there is nothing left to declare. Providers accept tool history with
// no tools declared — verified against OpenAI, Anthropic and Gemini.
func (s *ProviderStage) useToolPath(
	providerTools interface{}, messages []types.Message, supportsTools bool,
) bool {
	if providerTools != nil {
		return true
	}
	return supportsTools && messagesHaveToolLinkage(messages)
}

// startStreamingRequest initiates a streaming request with or without tools.
func (s *ProviderStage) startStreamingRequest(
	ctx context.Context,
	req providers.PredictionRequest,
	providerTools interface{},
	toolChoice string,
) (<-chan providers.StreamChunk, error) {
	prov := s.callProvider()
	toolProvider, supportsTools := prov.(providers.ToolSupport)
	useTools := s.useToolPath(providerTools, req.Messages, supportsTools)
	if useTools && !supportsTools {
		return nil, errors.New("provider does not support tools")
	}
	// A workflow handoff can switch a streaming turn to a provider that does
	// not stream. Call it whole and present the reply as one final chunk, so
	// the rest of the streaming loop is unchanged.
	if !prov.SupportsStreaming() {
		return s.predictAsStream(ctx, prov, toolProvider, useTools, req, providerTools, toolChoice)
	}
	if useTools {
		streamChan, err := toolProvider.PredictStreamWithTools(ctx, req, providerTools, toolChoice)
		if err != nil {
			logger.Error("Provider stream failed", "error", err)
			return nil, fmt.Errorf("provider stream failed: %w", err)
		}
		return streamChan, nil
	}

	streamChan, err := prov.PredictStream(ctx, req)
	if err != nil {
		logger.Error("Provider stream failed", "error", err)
		return nil, fmt.Errorf("provider stream failed: %w", err)
	}
	return streamChan, nil
}

// predictAsStream runs a non-streaming call and returns its reply as a single
// final stream chunk.
func (s *ProviderStage) predictAsStream(
	ctx context.Context,
	prov providers.Provider,
	toolProvider providers.ToolSupport,
	useTools bool,
	req providers.PredictionRequest,
	providerTools interface{},
	toolChoice string,
) (<-chan providers.StreamChunk, error) {
	var (
		resp providers.PredictionResponse
		err  error
	)
	if useTools {
		// The tool calls are PredictWithTools' second result, as the unary
		// round reads them; the response need not carry them.
		var toolCalls []types.MessageToolCall
		resp, toolCalls, err = toolProvider.PredictWithTools(ctx, req, providerTools, toolChoice)
		if len(resp.ToolCalls) == 0 {
			resp.ToolCalls = toolCalls
		}
	} else {
		resp, err = prov.Predict(ctx, req)
	}
	if err != nil {
		return nil, fmt.Errorf("provider call failed: %w", err)
	}
	// A provider that reports no finish reason gets the provider contract's
	// own values, not a vocabulary of the stage's.
	finish := resp.FinishReason
	if finish == "" {
		finish = types.FinishReasonStop
		if len(resp.ToolCalls) > 0 {
			finish = types.FinishReasonToolUse
		}
	}
	out := make(chan providers.StreamChunk, 1)
	out <- providers.StreamChunk{
		Content:      resp.Content,
		Delta:        resp.Content,
		ToolCalls:    resp.ToolCalls,
		CostInfo:     resp.CostInfo,
		FinishReason: &finish,
	}
	close(out)
	return out, nil
}

// streamedRound is what one streamed provider call produced. On error it holds
// whatever arrived before the failure, so the caller can keep it as an
// interrupted message rather than lose it.
type streamedRound struct {
	content      string
	toolCalls    []types.MessageToolCall
	costInfo     *types.CostInfo // from the final chunk; usually nil when interrupted
	reasoning    *types.ReasoningTrace
	toolSearch   string                   // providers.StreamChunk.ToolSearch
	validations  []types.ValidationResult // chunk-interceptor firings
	finishReason string
	// replaced is set when a chunk interceptor replaced the reply with its
	// own text: the reply was judged, and its text is not the model's.
	replaced bool
	// cut is the verdict of the output guardrails that blocked the reply
	// mid-stream (interceptChunk), nil when none did.
	cut *OutputVerdict
	// released is the text the caller had of the round, for a round read
	// without a stream_hold.
	released string
	// hold is the round read under a stream_hold, whose held text the
	// completed reply's check decides (finishStreamedText); nil without one.
	hold *roundStream
	// lateUsage, when set, delivers the usage of a stream a chunk interceptor
	// cut, which the provider sends after the round ended (awaitCutUsage).
	lateUsage <-chan *types.CostInfo
}

// hasOutput reports whether the model produced anything worth keeping.
func (r *streamedRound) hasOutput() bool {
	return r.content != "" || len(r.toolCalls) > 0 || r.reasoning != nil
}

// interruptedMessage keeps what a failed stream produced as an assistant
// message marked FinishReasonInterrupted, with the failure recorded in Meta.
// The round's error is still returned to the caller; this only makes sure the
// transcript shows what the model said before it stopped.
func (s *ProviderStage) interruptedMessage(got *streamedRound, duration time.Duration, cause error) types.Message {
	msg := types.Message{
		Role:         core.RoleAssistant,
		Content:      got.content,
		ToolCalls:    got.toolCalls,
		Reasoning:    got.reasoning,
		Timestamp:    core.TimeNow(),
		LatencyMs:    duration.Milliseconds(),
		CostInfo:     got.costInfo,
		FinishReason: types.FinishReasonInterrupted,
		Validations:  got.validations,
		Meta:         map[string]interface{}{types.MetaInterruptedCause: cause.Error()},
	}
	s.stampToolsOffered(&msg)
	return msg
}

// keptInterruptedReply returns what a failed round produced as an interrupted
// reply, once it has passed the output guardrails, or an empty message when
// there is nothing to keep.
func (s *ProviderStage) keptInterruptedReply(
	ctx context.Context, params *streamingRoundParams, got *streamedRound, duration time.Duration, cause error,
) types.Message {
	if got.toolCalls = completeToolCalls(got.toolCalls); !got.hasOutput() {
		return types.Message{}
	}
	msg := s.interruptedMessage(got, duration, cause)
	if !s.guardInterrupted(ctx, params, &msg, duration) {
		return types.Message{}
	}
	return msg
}

// guardInterrupted runs the output guardrails on a partial reply before it is
// returned, saved or recorded — the same AfterCall hooks a completed reply
// goes through, so a redaction or substitution applies to the fragment too.
// It reports whether the reply may be kept: a guardrail that denies it without
// enforcing a replacement drops it. Hooks run on a context the turn's
// cancellation does not reach (the guardrail adapters bound their own calls),
// and an enforced replacement stays marked interrupted: the turn still ended
// early, and the firing is recorded in Validations.
func (s *ProviderStage) guardInterrupted(
	ctx context.Context, params *streamingRoundParams, msg *types.Message, duration time.Duration,
) bool {
	if s.hookRegistry == nil {
		return true
	}
	err := s.runAfterCallHooks(core.LiveContext(ctx), &afterCallParams{
		messages:     params.messages,
		systemPrompt: params.systemPrompt,
		round:        params.round,
		metadata:     params.metadata,
		duration:     duration,
		responseMsg:  msg,
		toolCalls:    &msg.ToolCalls,
	})
	if err != nil {
		logger.Warn("output guardrail denied an interrupted reply; dropping it", "error", err)
		return false
	}
	msg.FinishReason = types.FinishReasonInterrupted
	return true
}

// completeToolCalls drops tool calls whose arguments were still streaming when
// the reply was cut off. Providers accumulate argument JSON as raw bytes, so a
// half-written call holds invalid JSON, and json.Marshal fails on an invalid
// RawMessage — one such call would make every store fail to save the whole
// transcript. A call with no arguments yet is kept: it marshals as null.
func completeToolCalls(calls []types.MessageToolCall) []types.MessageToolCall {
	var kept []types.MessageToolCall
	for _, tc := range calls {
		if len(tc.Args) == 0 || json.Valid(tc.Args) {
			kept = append(kept, tc)
		}
	}
	return kept
}

// processStreamChunks processes streaming chunks and emits elements to output.
// It returns the round's accumulated output and any error. When it returns an
// error, the round still holds everything received before the failure, less
// text the chunk interceptors were holding back, which the caller never had.
//
// A chunk reaches output only after the chunk interceptors (the streaming
// output guardrails) have passed it, and without the tail they hold back
// (hooks.Decision.Hold): text that could be the start of something they block.
// Media a chunk carries follows the chunk's text, so it waits while text before
// it is held. A chunk they block is never emitted; the text that replaces the
// reply is emitted in its place (emitCutText), and the round ends at once. The
// provider's usage for a cut stream arrives when it finishes the reply: the
// round waits for it only briefly, then reports it as late usage
// (streamedRound.lateUsage, reportLateUsage).
func (s *ProviderStage) processStreamChunks(
	ctx context.Context,
	streamChan <-chan providers.StreamChunk,
	output chan<- core.StreamElement,
	rr RoundRef,
	suppressText bool,
) (streamedRound, error) {
	return s.processHeldStreamChunks(ctx, streamChan, output, rr, suppressText, nil)
}

// processHeldStreamChunks is processStreamChunks for a round whose
// stream_hold guardrails' hold hold builds (readHeldStream); a nil hold, or
// one that returns nil, reads the round without one.
func (s *ProviderStage) processHeldStreamChunks(
	ctx context.Context,
	streamChan <-chan providers.StreamChunk,
	output chan<- core.StreamElement,
	rr RoundRef,
	suppressText bool,
	hold func(*HoldController) *StreamHold,
) (streamedRound, error) {
	rs := &roundStream{streamChan: streamChan, output: output, rr: rr, suppressText: suppressText}
	if hold != nil {
		rs.hold = hold(&rs.text)
	}

	// Every return before the provider closes the channel — a canceled emit,
	// a guardrail abort or enforcement — leaves the provider (and the relay in
	// front of it) blocked sending its remaining chunks, often a terminal
	// error chunk. Drain what is left so those goroutines finish and release
	// the response body and stream slot.
	defer drainIfAbandoned(streamChan, &rs.drained)

	if rs.hold != nil {
		return s.readHeldStream(ctx, rs)
	}
	for chunk := range streamChan {
		if got, done, err := s.handleStreamChunk(ctx, rs, &chunk); done {
			return got, err
		}
	}
	rs.drained = true // the range ended because the provider closed the channel

	// The reply has ended, so nothing can complete what is still held.
	if err := s.flushHeld(ctx, &rs.text, &rs.acc, output, suppressText, rr.messageID); err != nil {
		return rs.acc.collected(), err
	}

	got := rs.acc.collected()
	got.released = rs.text.sent.String()
	return got, canceledBeforeFinish(ctx, rs.acc.finishReason)
}

// roundStream is one streamed round being read (processStreamChunks).
type roundStream struct {
	streamChan   <-chan providers.StreamChunk
	output       chan<- core.StreamElement
	rr           RoundRef
	suppressText bool
	acc          streamAccumulator
	text         HoldController
	// hold is the round's stream_hold guardrails' hold, nil when none holds.
	hold *StreamHold
	// drained is set once the stream needs no further reading by the round.
	drained bool
}

// handleStreamChunk takes one chunk of a streamed round. done reports that the
// round ends here, with got and err as its result.
func (s *ProviderStage) handleStreamChunk(
	ctx context.Context, rs *roundStream, chunk *providers.StreamChunk,
) (got streamedRound, done bool, err error) {
	core.ResetIdleFromContext(ctx)

	// Reset signal: the retry driver failed mid-stream and is retrying from
	// scratch. Discard all accumulated state so the caller sees only the
	// retry's response, not a mashup of the failed attempt and the retry.
	if chunk.Reset {
		rs.acc.reset()
		rs.text.Reset()
		return streamedRound{}, false, nil
	}

	if chunk.Error != nil {
		logger.Error("Stream chunk error", "error", chunk.Error)
		return rs.text.withoutHeld(&rs.acc), true, fmt.Errorf("stream chunk error: %w", chunk.Error)
	}

	rs.acc.absorb(chunk)
	rs.text.Add(chunk.Delta)

	// The output guardrails judge the chunk before anything of it is emitted.
	holds, stop := s.interceptChunk(ctx, chunk, &rs.acc)
	if stop {
		got, err = s.cutStream(ctx, rs)
		return got, true, err
	}

	// Once the reply has finished, nothing can follow what is held.
	if chunk.FinishReason != nil {
		rs.text.ClearAll()
	} else {
		rs.text.ClearTails(holds)
	}
	if err := s.emitChunkElement(ctx, chunk, rs.text.Release(), rs.output, rs.rr, rs.suppressText); err != nil {
		return rs.text.withoutHeld(&rs.acc), true, err
	}
	if err := rs.text.emitMedia(ctx, chunk, rs.output); err != nil {
		return rs.text.withoutHeld(&rs.acc), true, err
	}
	return streamedRound{}, false, nil
}

// cutStream ends a round an enforcing chunk interceptor cut: the text that
// replaces the reply goes out (emitCutText) and the round waits briefly for
// the provider's usage (awaitCutUsage). A truncation in a round stream_hold
// guardrails hold (holdTruncation) releases only what they have cleared.
func (s *ProviderStage) cutStream(ctx context.Context, rs *roundStream) (streamedRound, error) {
	if rs.hold != nil && !rs.acc.replaced {
		return s.holdTruncation(ctx, rs)
	}
	if err := s.emitCutText(ctx, &rs.acc, &rs.text, rs.output, rs.suppressText, rs.rr.messageID); err != nil {
		return rs.acc.collected(), err
	}
	var late <-chan *types.CostInfo
	rs.drained, late = s.awaitCutUsage(ctx, rs.streamChan, &rs.acc)
	got := rs.acc.collected()
	got.lateUsage = late
	return got, nil
}

// flushHeld emits what is still held when a stream ends without a finish
// reason, then the media that waited behind it.
func (s *ProviderStage) flushHeld(
	ctx context.Context, text *HoldController, acc *streamAccumulator, output chan<- core.StreamElement,
	suppressText bool, messageID string,
) error {
	text.ClearAll()
	if rest := text.Release(); rest != "" && !suppressText {
		var finish *string
		if acc.finishReason != "" {
			finish = &acc.finishReason
		}
		elem := textDeltaElement(rest, finish)
		elem.Meta.MessageID = messageID
		if err := core.SendStreamElement(ctx, elem, output); err != nil {
			return err
		}
	}
	return text.sendMedia(ctx, output)
}

// emitCutText emits the text of a reply an enforcing chunk interceptor cut,
// in place of the chunk it blocked: the guardrail's message when it replaced
// the reply, or what the caller has not yet had of a truncated one. Every
// interceptor has judged the cut text (hooks.Registry.JudgeChunk), and no
// stream_hold guardrail holds it (a held round's truncation goes through
// holdTruncation); media still waiting behind held text is dropped with the
// blocked reply. The element carries types.FinishReasonSafety like a
// blocked turn's (emitBlockedTurnText), and is a delta, so it is spoken once:
// TTSStage speaks the completed Message, and TTSStageWithInterruption, which
// speaks released deltas as they arrive, drops what it has not yet spoken of
// the reply and speaks this instead. A replacement is marked ReplacesText,
// whether or not any of the reply was released before the cut: the message
// alone is the turn's text, so a caller swaps any clean text it already showed
// for it.
func (s *ProviderStage) emitCutText(
	ctx context.Context, acc *streamAccumulator, text *HoldController, output chan<- core.StreamElement,
	suppressText bool, messageID string,
) error {
	cut := acc.content
	if !acc.replaced {
		// A truncation keeps the model's own text: send what follows what
		// was already sent.
		rest, ok := strings.CutPrefix(cut, text.sent.String())
		if !ok {
			return nil
		}
		cut = rest
	}
	if cut == "" || suppressText {
		return nil
	}
	fr := types.FinishReasonSafety
	elem := textDeltaElement(cut, &fr)
	elem.Meta.ReplacesText = acc.replaced
	elem.Meta.MessageID = messageID
	return core.SendStreamElement(ctx, elem, output)
}

// cutUsageHold bounds how long a round an output guardrail cut waits for the
// usage the provider sends when it finishes the reply (awaitCutUsage) before
// the round ends without it.
const cutUsageHold = 250 * time.Millisecond

// awaitCutUsage reads the rest of a stream an output guardrail cut, discarding
// its content, for the usage the provider sends at its end (OpenAI, Claude and
// Gemini all send it on the stream's last chunk). The provider generated and
// billed the whole reply, so without it the call would report no cost. It
// waits at most cutUsageHold (ProviderStage.cutUsageWait in tests): the cut
// turn does not wait for the provider to finish a reply nobody will see. When
// the usage is not in by then, the stream is read on in the background and its
// usage, when it arrives, is sent on late, for reportLateUsage. drained reports
// whether the stream needs no further reading here.
func (s *ProviderStage) awaitCutUsage(
	ctx context.Context, streamChan <-chan providers.StreamChunk, acc *streamAccumulator,
) (drained bool, late <-chan *types.CostInfo) {
	wait := s.cutUsageWait
	if wait <= 0 {
		wait = cutUsageHold
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case chunk, ok := <-streamChan:
			if !ok {
				return true, nil
			}
			if chunk.CostInfo != nil {
				acc.costInfo = chunk.CostInfo
				return false, nil
			}
		case <-timer.C:
			return true, readLateUsage(streamChan)
		case <-ctx.Done():
			return true, readLateUsage(streamChan)
		}
	}
}

// readLateUsage reads a cut stream to its end in the background and sends the
// first usage it carries on the returned channel, which is closed when the
// stream ends.
func readLateUsage(streamChan <-chan providers.StreamChunk) <-chan *types.CostInfo {
	late := make(chan *types.CostInfo, 1)
	go func() {
		defer close(late)
		sent := false
		for chunk := range streamChan {
			if chunk.CostInfo != nil && !sent {
				late <- chunk.CostInfo
				sent = true
			}
		}
	}()
	return late
}

// reportLateUsage reports the usage of a cut provider call that arrives on
// late after the call completed, as provider.call.usage for the call: a call's
// total is its completion plus its usage events. Call it once the call's
// completion is emitted. No-op for a nil late.
func (s *ProviderStage) reportLateUsage(
	ctx context.Context, late <-chan *types.CostInfo, prov providers.Provider, rr RoundRef,
) {
	if late == nil {
		return
	}
	ctx = core.LiveContext(ctx)
	go func() {
		for cost := range late {
			s.emitter.ProviderCallUsageCtx(ctx, &events.ProviderCallUsageData{
				Provider:         prov.ID(),
				Model:            prov.Model(),
				InputTokens:      cost.InputTokens,
				OutputTokens:     cost.OutputTokens,
				CachedTokens:     cost.CachedTokens,
				CacheWriteTokens: cost.CacheWriteTokens(),
				Cost:             cost.TotalCost,
				Source:           s.config.Source,
				Labels:           s.config.Labels,
				Round:            rr.Round,
				CallID:           rr.ProviderCallID,
			})
		}
	}()
}

// streamAccumulator gathers a streaming round's output across chunks.
type streamAccumulator struct {
	content            string
	toolCalls          []types.MessageToolCall
	costInfo           *types.CostInfo
	reasoning          strings.Builder
	opaqueReasoning    []types.OpaqueReasoning
	toolSearch         string
	pendingValidations []types.ValidationResult
	finishReason       string
	// replaced is set when an enforcing chunk interceptor replaced the reply
	// with its own text (streamedRound.replaced).
	replaced bool
	// cut is the verdict of the output guardrails that blocked the reply
	// mid-stream, nil while none has.
	cut *OutputVerdict
}

// reset discards the accumulated response after a retry restarts the stream.
// Pending validations and the finish reason are deliberately kept.
func (a *streamAccumulator) reset() {
	a.content = ""
	a.toolCalls = nil
	a.costInfo = nil
	a.reasoning.Reset()
	a.opaqueReasoning = nil
	a.toolSearch = ""
}

// absorb folds one (non-reset, non-error) chunk into the accumulated state.
func (a *streamAccumulator) absorb(chunk *providers.StreamChunk) {
	a.content = chunk.Content
	if len(chunk.ToolCalls) > 0 {
		a.toolCalls = chunk.ToolCalls
	}
	// Capture cost info from final chunk (only present when FinishReason != nil)
	if chunk.CostInfo != nil {
		a.costInfo = chunk.CostInfo
	}
	// Capture the finish reason (last non-nil wins) so the completion event
	// carries it instead of an empty string.
	if chunk.FinishReason != nil {
		a.finishReason = *chunk.FinishReason
	}
	// Accumulate reasoning (deltas) separately from content; it surfaces on
	// Message.Reasoning, never as content or future context.
	a.reasoning.WriteString(chunk.Reasoning)
	a.opaqueReasoning = append(a.opaqueReasoning, chunk.OpaqueReasoning...)
	if chunk.ToolSearch != "" {
		a.toolSearch = chunk.ToolSearch
	}
}

// collected returns the round's output so far.
func (a *streamAccumulator) collected() streamedRound {
	r := streamedRound{
		content: a.content, toolCalls: a.toolCalls, costInfo: a.costInfo,
		validations: a.pendingValidations, finishReason: a.finishReason, replaced: a.replaced, cut: a.cut,
		toolSearch: a.toolSearch,
	}
	if a.reasoning.Len() > 0 || len(a.opaqueReasoning) > 0 {
		r.reasoning = &types.ReasoningTrace{Text: a.reasoning.String(), Opaque: a.opaqueReasoning}
	}
	return r
}

// interceptChunk has the output guardrails judge one chunk (GuardrailOutcome).
// holds is each chunk interceptor's hold on the reply so far, for the hold
// controller, when they allow it. stop reports a chunk they blocked: the
// round's reply is what the verdict leaves (truncated, or replaced with the
// guardrail's message, a deny's or a failed check's included), its tool calls
// are dropped, and the stream must stop being read.
func (s *ProviderStage) interceptChunk(
	ctx context.Context, chunk *providers.StreamChunk, acc *streamAccumulator,
) (holds []int, stop bool) {
	if !s.hookRegistry.HasChunkInterceptors() {
		return nil, false
	}
	v := s.guardrailOutcome().JudgeChunk(ctx, chunk)
	if !v.Blocks() {
		return v.Holds, false
	}
	acc.pendingValidations = append(acc.pendingValidations, v.Validations...)
	acc.content = v.Text
	acc.toolCalls = nil
	acc.finishReason = types.FinishReasonSafety
	acc.replaced = v.Replaces()
	acc.cut = &v
	return nil, true
}

// canceledBeforeFinish reports a stream that ended because the caller
// canceled it. Such a stream can close without an error chunk: not every
// provider streams through the relay that reports the cancellation. Without
// this check a truncated reply would pass for a complete one. A finish reason
// means the reply did complete before the cancel landed.
func canceledBeforeFinish(ctx context.Context, finishReason string) error {
	if ctxErr := ctx.Err(); ctxErr != nil && finishReason == "" {
		return fmt.Errorf("stream interrupted: %w", ctxErr)
	}
	return nil
}

// drainIfAbandoned reads the rest of a stream the round stopped reading
// early, so the provider (and the relay in front of it) can finish sending and
// release the response body and stream slot. drained is set once the round
// has read the stream to its end.
func drainIfAbandoned(streamChan <-chan providers.StreamChunk, drained *bool) {
	if *drained {
		return
	}
	go func() {
		for range streamChan {
		}
	}()
}

// textDeltaElement builds a text delta element carrying text, ending the
// reply with finishReason when it is set.
func textDeltaElement(text string, finishReason *string) core.StreamElement {
	elem := core.NewTextElement(text)
	elem.Timestamp = core.TimeNow()
	elem.Priority = core.PriorityNormal

	// Mark as an incremental delta: the released text of the reply, which
	// TTSStageWithInterruption speaks a segment at a time and TTSStage skips
	// for the complete assistant Message (see
	// ElementMetadata.StreamingDelta).
	elem.Meta.StreamingDelta = true
	if finishReason != nil {
		fr := *finishReason
		elem.Meta.FinishReason = &fr
	}
	return elem
}

// emitChunkElement emits a chunk's reasoning and text; its media follows
// (HoldController.emitMedia). text is the reply text the
// chunk releases to the caller: its Delta, less any the chunk interceptors
// hold back, plus any they held from earlier chunks and have now cleared.
func (s *ProviderStage) emitChunkElement(
	ctx context.Context,
	chunk *providers.StreamChunk,
	text string,
	output chan<- core.StreamElement,
	rr RoundRef,
	suppressText bool,
) error {
	// Emit a live, non-content reasoning element if present, so the UI can stream
	// thinking as it arrives (it also accumulates onto Message.Reasoning). Mirror
	// onto the events bus as a distinct non-content signal for live consumers.
	if chunk.Reasoning != "" || len(chunk.OpaqueReasoning) > 0 {
		if s.emitter != nil && chunk.Reasoning != "" {
			// Attributed to its round so a streaming consumer can tell which
			// model turn it is watching think, and can tie these fragments to
			// the reasoning.completed that follows them.
			s.emitter.ReasoningDeltaCtx(ctx, chunk.Reasoning, rr.Round, rr.ProviderCallID)
		}
		select {
		case output <- core.StreamElement{
			Reasoning: &core.ReasoningDelta{Text: chunk.Reasoning, Opaque: chunk.OpaqueReasoning},
			Meta:      core.ElementMetadata{MessageID: rr.messageID},
		}:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	// Emit text element if present.
	//
	// Suppressed for the whole of a schema-withheld tool loop. None of that
	// loop's prose is the deliverable: a tool-calling round's preamble is not
	// part of a JSON contract, and the closing round's answer is discarded and
	// re-asked under the schema. Suppressing unconditionally is what makes this
	// work without lookahead — a round is only known to be the last one after
	// it has finished, far too late to have withheld its deltas selectively.
	// The consumer sees exactly one thing: the constrained final answer.
	//
	// Reasoning deltas above are deliberately NOT suppressed. They are a
	// separate, non-content channel that a UI renders as thinking, and they
	// never form part of the schema-constrained answer.
	if text != "" && !suppressText {
		elem := textDeltaElement(text, chunk.FinishReason)
		elem.Meta.TokenCount = chunk.TokenCount
		elem.Meta.MessageID = rr.messageID
		if err := core.SendStreamElement(ctx, elem, output); err != nil {
			return err
		}
	}
	return nil
}

// StreamMediaToElement converts a StreamMediaData to a StreamElement.
// Routes by MIME type: audio/* → AudioData, video/* → VideoData, image/* → ImageData.
func StreamMediaToElement(media *providers.StreamMediaData) core.StreamElement {
	elem := core.StreamElement{
		Timestamp: core.TimeNow(),
	}

	switch {
	case strings.HasPrefix(media.MIMEType, "audio/"):
		sampleRate := media.SampleRate
		if sampleRate == 0 {
			sampleRate = 16000
		}
		channels := media.Channels
		if channels == 0 {
			channels = 1
		}
		elem.Audio = &core.AudioData{
			Samples:    media.Data,
			SampleRate: sampleRate,
			Channels:   channels,
			Format:     core.AudioFormatPCM16,
		}

	case strings.HasPrefix(media.MIMEType, "video/"):
		elem.Video = &core.VideoData{
			Data:       media.Data,
			MIMEType:   media.MIMEType,
			Width:      media.Width,
			Height:     media.Height,
			FrameRate:  media.FrameRate,
			IsKeyFrame: media.IsKeyFrame,
			FrameNum:   media.FrameNum,
		}
		elem.Priority = core.PriorityHigh

	case strings.HasPrefix(media.MIMEType, "image/"):
		elem.Image = &core.ImageData{
			Data:     media.Data,
			MIMEType: media.MIMEType,
			Width:    media.Width,
			Height:   media.Height,
			FrameNum: media.FrameNum,
		}
	}

	return elem
}

// afterCallParams carries what the AfterCall hook chain needs from either
// round function. responseMsg and toolCalls are pointers because an enforcing
// guardrail rewrites the response and drops its tool calls in place.
type afterCallParams struct {
	messages     []types.Message
	systemPrompt string
	round        int
	metadata     map[string]interface{}
	duration     time.Duration
	responseMsg  *types.Message
	toolCalls    *[]types.MessageToolCall
}

// runAfterCallHooks runs the AfterCall hook chain, shared by the unary and
// streaming rounds so the two cannot drift.
//
// A non-nil error is a hook denial, which aborts the pipeline. An enforcing
// guardrail returns nil: it rewrites the response and clears its tool calls via
// applyEnforcedResponse, so the caller reports hasToolCalls=false and the round
// loop stops while the pipeline continues.
func (s *ProviderStage) runAfterCallHooks(ctx context.Context, p *afterCallParams) error {
	if s.hookRegistry == nil {
		return nil
	}

	// An output guardrail's judge call is activity, not idle silence — hold the
	// idle timer open across it exactly as tool execution does, so a
	// classifier slower than IdleTimeout does not cancel the very context the
	// pipeline needs to emit the enforced (or allowed) result on. The
	// handler itself stays bounded — see GuardrailHookAdapter's own timeout
	// around handler.Eval.
	defer core.KeepIdleAlive(ctx)()

	hookReq := s.providerHookRequest(p.messages, p.systemPrompt, p.round, p.metadata)
	v := s.guardrailOutcome().JudgeResponse(ctx, hookReq, p.responseMsg, p.round, p.duration.Milliseconds(), true)
	if !v.Blocks() {
		return nil
	}
	p.responseMsg.Validations = append(p.responseMsg.Validations, v.Validations...)
	if v.kind == verdictDeny {
		return &hooks.HookDeniedError{
			HookName: providerHookName,
			HookType: providerHookTypeAfter,
			Reason:   v.Decision.Reason,
			Metadata: v.Decision.Metadata,
		}
	}
	v.Enforce(p.responseMsg)
	*p.toolCalls = nil
	return nil
}

// providerHookRequest is the request the provider hooks judge a round's call
// by.
func (s *ProviderStage) providerHookRequest(
	messages []types.Message, systemPrompt string, round int, metadata map[string]interface{},
) *hooks.ProviderRequest {
	return &hooks.ProviderRequest{
		ProviderID:   s.callProvider().ID(),
		Model:        s.callProvider().Model(),
		Messages:     messages,
		SystemPrompt: systemPrompt,
		Round:        round,
		Metadata:     metadata,
		TurnIndex:    s.turnIndex(),
		Prompt:       s.promptDeclaration(),
		Caller:       s.config.Caller,
	}
}

// keepHookEdits puts the messages the hooks were given, which they may have rewritten,
// back in the history those came from: given, without its interrupted replies.
func keepHookEdits(given, hooked []types.Message) {
	if len(given) == len(hooked) {
		return // the same messages
	}
	next := 0
	for i := range given {
		if !given[i].LeavesModelContext() {
			given[i] = hooked[next]
			next++
		}
	}
}

// runBeforeCallHooks runs the BeforeCall hook chain. It is called BEFORE the
// provider request is built, because hooks may mutate the message slice in
// place (e.g. redaction) and NormalizeMessages copies that slice when a system
// message is present — a hook running after the build would have its mutations
// silently discarded.
//
// handled is true when the round must not call the provider:
//   - a guardrail enforced: blocked is the canned assistant turn, err is nil,
//     and the caller returns hasToolCalls=false so the round loop stops
//     (afterRound returns done on !hasToolCalls). The pipeline is NOT aborted —
//     the message is emitted and every downstream stage still runs.
//   - a hook denied: err is a HookDeniedError, which does abort the pipeline.
func (s *ProviderStage) runBeforeCallHooks(
	ctx context.Context,
	messages []types.Message,
	systemPrompt string,
	round int,
	metadata map[string]interface{},
) (types.Message, bool, error) {
	if s.hookRegistry == nil {
		return types.Message{}, false, nil
	}

	// An input guardrail's classifier call is activity, not idle silence — hold
	// the idle timer open across it exactly as tool execution does, so
	// a classifier slower than IdleTimeout does not cancel the very context the
	// pipeline needs to emit the enforced (or allowed) result on afterward.
	// Before this fix a classifier that timed out lost the race with its own
	// idle-timeout cancellation: BeforeCall correctly built the canned blocked
	// message, but by the time it returned, the shared ctx was already done, so
	// emitResponseMessages/emitBlockedTurnText's select dropped the message
	// instead of sending it, and Send() returned an empty response with no
	// error. The handler itself stays bounded — see
	// GuardrailHookAdapter's own timeout around handler.Eval.
	defer core.KeepIdleAlive(ctx)()

	hookReq := &hooks.ProviderRequest{
		ProviderID:   s.callProvider().ID(),
		Model:        s.callProvider().Model(),
		Messages:     messages,
		SystemPrompt: systemPrompt,
		Round:        round,
		Metadata:     metadata,
		TurnIndex:    s.turnIndex(),
		Prompt:       s.promptDeclaration(),
		Caller:       s.config.Caller,
	}
	hookStart := time.Now()
	d := s.hookRegistry.RunBeforeProviderCall(ctx, hookReq)
	if d.Allow {
		return types.Message{}, false, nil
	}
	if !d.Enforced {
		return types.Message{}, true, &hooks.HookDeniedError{
			HookName: providerHookName,
			HookType: providerHookTypeBefore,
			Reason:   d.Reason,
			Metadata: d.Metadata,
		}
	}
	// Guardrail skipped the provider call: no request, no tokens.
	g := s.guardrailOutcome()
	blocked := g.BlockedMessage(ctx, hookReq, &d, hooks.DirectionInput)
	hist.MarkBlockedInput(&blocked)
	g.Record(&blocked.Validations, d, hooks.DirectionInput, time.Since(hookStart))
	return blocked, true, nil
}

// emitBlockedTurnText streams the canned assistant text of a guardrail-blocked
// turn as a text element, so a blocked turn reaches the caller the same way
// every unblocked turn does. Enforcement returns before startStreamingRequest,
// so no chunk ever passes through emitChunkElement: without this the caller
// received nothing at all until the whole message landed at once at the end of
// the turn, and a UI rendering text deltas showed an empty reply.
//
// The element is shaped exactly like the element a real final chunk produces
// (emitChunkElement), which is what keeps the reply delivered exactly once:
//
//   - Meta.StreamingDelta marks it as the live-text feed. TTSStage skips
//     deltas and speaks the complete Message; TTSStageWithInterruption speaks
//     the deltas and matches the Message to them (replySpeech). Either way the
//     canned reply is synthesized once; and
//     accumulateResult only folds text that arrives after the assistant message,
//     which this element precedes. Consumers that render deltas concatenate them
//     to exactly the Message content, as on any other turn.
//   - Meta.FinishReason carries the message's finish reason
//     (types.FinishReasonSafety), the element-level marker
//     PRE_LLM_GUARDRAILS_DESIGN.md §4.1.2 calls for. It mirrors how the duplex
//     stage marks an interrupted turn, and lets a consumer reading element
//     metadata rather than the message tell a policy block from a model reply.
func (s *ProviderStage) emitBlockedTurnText(
	ctx context.Context, blocked *types.Message, output chan<- core.StreamElement,
) error {
	if blocked == nil || blocked.Content == "" {
		return nil
	}
	*blocked = types.EnsureMessageID(*blocked)
	elem := core.NewTextElement(blocked.Content)
	elem.Meta.MessageID = blocked.ID()
	elem.Timestamp = core.TimeNow()
	elem.Priority = core.PriorityNormal
	elem.Meta.StreamingDelta = true
	if blocked.FinishReason != "" {
		fr := blocked.FinishReason
		elem.Meta.FinishReason = &fr
	}
	return core.SendStreamElement(ctx, elem, output)
}

// addedValidations returns the validations a hook appended to its copy of a
// message that started with known entries. A hook that replaced the slice
// with a shorter one added nothing the message does not already hold.
func addedValidations(vs []types.ValidationResult, known int) []types.ValidationResult {
	if known >= len(vs) {
		return nil
	}
	return vs[known:]
}

// DecisionMessageMeta copies a guardrail decision's metadata for the message
// it is recorded on, or returns nil when there is none. Meta is
// map[string]interface{} (types/message.go:39); copying rather than aliasing
// the decision's map keeps a hook from mutating an already-recorded message
// afterwards. The validator declaration is left out: it rides on the decision
// only to reach the validation event, and Meta is public and persisted with
// the message (the same reason guardrailValidation drops it from Details).
func DecisionMessageMeta(d hooks.Decision) map[string]interface{} {
	meta := make(map[string]interface{}, len(d.Metadata))
	for k, v := range d.Metadata {
		if k == hooks.MetadataKeyValidatorDeclaration || k == hooks.MetadataKeyValidationID {
			continue
		}
		meta[k] = v
	}
	if len(meta) == 0 {
		return nil
	}
	return meta
}

// recordGuardrailFiring stamps a guardrail firing onto msg.Validations, when
// msg is not nil, and emits the validation event, so an input firing is
// exactly as observable as an output firing: the guardrail_triggered
// assertion reads msg.Validations via EvalContext.PriorResults. Every stage
// records through GuardrailOutcome.Record. emitter may be nil (no event).
func recordGuardrailFiring(
	emitter *events.Emitter, msg *types.Message, d hooks.Decision,
	direction string, duration time.Duration, turn int,
) {
	vType, _ := d.Metadata["validator_type"].(string)

	if msg != nil {
		if v, ok := guardrailValidation(d, direction); ok {
			msg.Validations = append(msg.Validations, v)
		}
	}

	if emitter == nil {
		return
	}
	data := &events.ValidationEventData{
		ValidatorName: vType,
		ValidatorType: vType,
		Direction:     direction,
		Duration:      duration,
		Enforced:      d.Enforced,
		Score:         metadataScore(d.Metadata),
		TurnIndex:     turn,
	}
	data.Validator, _ = d.Metadata[hooks.MetadataKeyValidatorDeclaration].(*packspec.Validator)
	data.ValidationID, _ = d.Metadata[hooks.MetadataKeyValidationID].(string)
	data.SegmentIndex, _ = d.Metadata[hooks.MetadataKeySegmentIndex].(int)
	data.SegmentEnd, _ = d.Metadata[hooks.MetadataKeySegmentEnd].(int)
	if !d.Allow {
		data.Violations = []string{d.Reason}
	}
	emitter.GuardrailResult(data)
}

// guardrailValidation builds the ValidationResult recorded for a guardrail
// firing. Every path that records a firing goes through here — the before/after
// call phases via recordGuardrailFiring, and the streaming chunk interceptor,
// which cannot use recordGuardrailFiring for the stamp because no message
// exists yet at that point. Sharing the construction is what keeps a streaming
// firing shaped like every other one: same direction tag, same timestamp, same
// copied details map (§4.5 observability parity).
//
// ok is false when the decision carries no validator_type — there is no
// validation to record without a validator identity.
//
// The details map is copied, never aliased: a hook that holds a reference to
// the metadata map it returned must not be able to mutate an already-recorded
// validation afterwards (mirrors GuardrailOutcome.BlockedMessage and applyEnforcedResponse).
func guardrailValidation(d hooks.Decision, direction string) (types.ValidationResult, bool) {
	vType, _ := d.Metadata["validator_type"].(string)
	if vType == "" {
		return types.ValidationResult{}, false
	}

	details := make(map[string]any, len(d.Metadata)+1)
	for k, v := range d.Metadata {
		details[k] = v
	}
	// Details is public API via sdk.Response.Validations(), and the guardrail
	// adapter stores evals.EvalResult.Score — a *float64. Copied verbatim, a
	// consumer doing Details["score"].(float64) gets 0, false, and the map
	// renders as an address. Dereference to the same plain float64 the event
	// payload already carries via metadataScore. Any other shape (a
	// hand-written hook's own type) is left untouched.
	if _, isPtr := details["score"].(*float64); isPtr {
		details["score"] = metadataScore(d.Metadata)
	}
	details["direction"] = direction
	// The declaration rides on the decision only to reach the validation
	// event. Details is public and persisted with the message, so it stays out;
	// only the validator's id is recorded, to tell two of one type apart.
	delete(details, hooks.MetadataKeyValidatorDeclaration)
	delete(details, hooks.MetadataKeyValidationID)

	return types.ValidationResult{
		ValidatorType: vType,
		ValidatorID:   validatorID(d.Metadata),
		Passed:        false,
		Details:       details,
		Timestamp:     core.TimeNow(),
	}, true
}

// validatorID is the id the pack gave the validator behind a decision, from
// its metadata: empty when it gave none or no pack validator decided.
func validatorID(metadata map[string]any) string {
	if decl, ok := metadata[hooks.MetadataKeyValidatorDeclaration].(*packspec.Validator); ok && decl != nil {
		return decl.ID
	}
	return ""
}

// metadataScore extracts a guardrail's eval score from decision metadata.
//
// The guardrail adapter stores evals.EvalResult.Score, which is a *float64, so
// a plain float64 type assertion silently yields 0 and every event under-reports
// the score. Accept both shapes: a hand-written hook may reasonably put a plain
// float64 there.
func metadataScore(metadata map[string]any) float64 {
	switch v := metadata["score"].(type) {
	case *float64:
		if v != nil {
			return *v
		}
	case float64:
		return v
	}
	return 0
}

// BlockedTurnMessage builds the assistant turn substituted for a provider call
// that an enforcing BeforeCall hook skipped.
//
// This mirrors preExecCheck's handling of a blocked tool call: substitute a
// well-formed result of the same shape, mark it with a typed indicator, attach
// the decision metadata, and let the caller return normally so the pipeline
// continues. Only the provider work is skipped — downstream stages still run.
//
// Text resolution order: the hook's req.Replacement, then
// Decision.Metadata["replacement"] (the only channel an exec hook has), then
// the default blocked message.
//
// Both stages build it through GuardrailOutcome.BlockedMessage, so a blocked
// realtime turn is shaped like a blocked text turn.
func BlockedTurnMessage(req *hooks.ProviderRequest, d hooks.Decision) types.Message {
	content := ""
	if req != nil {
		content = req.Replacement
	}
	if content == "" {
		if m, ok := d.Metadata["replacement"].(string); ok {
			content = m
		}
	}
	if content == "" {
		content = prompt.DefaultBlockedMessage
	}

	msg := types.Message{
		Role:         core.RoleAssistant,
		Content:      content,
		Timestamp:    core.TimeNow(),
		FinishReason: types.FinishReasonSafety,
	}
	msg.Meta = DecisionMessageMeta(d)
	return msg
}

// resetOffered starts a fresh offered set for a turn (see
// ToolRunner.ResetOffered).
func (s *ProviderStage) resetOffered() {
	s.runner().ResetOffered()
}

// recordOffered accumulates the tool names handed to the provider this turn
// (see ToolRunner.RecordOffered). Nil descriptors are skipped.
func (s *ProviderStage) recordOffered(descriptors []*providers.ToolDescriptor) {
	names := make([]string, 0, len(descriptors))
	for _, d := range descriptors {
		if d != nil {
			names = append(names, d.Name)
		}
	}
	s.runner().RecordOffered(names...)
}

// stampToolsOffered records on an assistant message what this turn offered the
// model (see ToolRunner.StampToolsOffered).
//
// Both round implementations must call it. A streaming round that skips it
// leaves the eval with no evidence of the tools offered.
func (s *ProviderStage) stampToolsOffered(msg *types.Message) {
	s.runner().StampToolsOffered(msg)
}

// offeredToolNames returns the accumulated set, sorted, or nil when the turn
// offered no tools at all.
//
//nolint:unused // tests call it on the stage
func (s *ProviderStage) offeredToolNames() []string {
	return s.runner().OfferedToolNames()
}

// collectProviderDescriptors builds the sorted tool-descriptor list for a
// provider call (see ToolRunner.collectDescriptors).
//
//nolint:unused // tests call it on the stage
func (s *ProviderStage) collectProviderDescriptors(
	allowedTools []string, excluded map[string]bool,
) []*providers.ToolDescriptor {
	return providerDescriptors(s.runner().collectDescriptors(allowedTools, excluded))
}

// providerDescriptors converts an offer to the descriptors a provider builds
// its tools array from. Nil for an empty offer.
func providerDescriptors(offer []*tools.ToolDescriptor) []*providers.ToolDescriptor {
	if len(offer) == 0 {
		return nil
	}
	out := make([]*providers.ToolDescriptor, len(offer))
	for i, d := range offer {
		out[i] = &providers.ToolDescriptor{Name: d.Name, Description: d.Description, InputSchema: d.InputSchema}
	}
	return out
}

// toolDescriptors is the inverse of providerDescriptors.
//
//nolint:unused // tests call describedToolsKey on the stage
func toolDescriptors(descriptors []*providers.ToolDescriptor) []*tools.ToolDescriptor {
	out := make([]*tools.ToolDescriptor, len(descriptors))
	for i, d := range descriptors {
		out[i] = &tools.ToolDescriptor{Name: d.Name, Description: d.Description, InputSchema: d.InputSchema}
	}
	return out
}

// grantedTools returns the currently granted tool names, sorted, or nil when
// no grant source is configured (see ToolRunner.grantedTools).
//
//nolint:unused // tests call it on the stage
func (s *ProviderStage) grantedTools() []string {
	return s.runner().grantedTools()
}

// withGrantedTools returns allowedTools extended with the currently granted
// tools (see ToolRunner.withGrantedTools).
//
//nolint:unused // tests call it on the stage
func (s *ProviderStage) withGrantedTools(allowedTools []string) []string {
	return s.runner().withGrantedTools(allowedTools)
}

// stringSlicesEqual reports whether two string slices hold the same elements
// in the same order.
func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// offerableDescriptors returns the tools a tools build would offer
// (ToolRunner.Offer), and the provider to build them for. Nil offer and
// provider when this call offers no tools at all: no registry, a provider
// without tool support, or tool calling disabled for the turn.
func (s *ProviderStage) offerableDescriptors(
	allowedTools []string, excluded map[string]bool,
) ([]*tools.ToolDescriptor, providers.ToolSupport) {
	toolProvider, ok := s.toolCallingProvider()
	if !ok {
		return nil, nil
	}
	// With tool calling disabled for this turn (tool_choice: none) no tool
	// declarations are sent at all: a nil provider routes the call to its
	// non-tool path, which omits both the declarations and any tool_config.
	r := s.runner()
	if r.ToolsDisabled() {
		return nil, nil
	}
	return r.Offer(allowedTools, excluded), toolProvider
}

// describedToolsKey fingerprints what DescribeTool made of a tools build (see
// ToolRunner.describedToolsKey).
//
//nolint:unused // tests call it on the stage
func (s *ProviderStage) describedToolsKey(descriptors []*providers.ToolDescriptor) string {
	return s.runner().describedToolsKey(toolDescriptors(descriptors))
}

// describedTools is one computation of what a tools build would offer: the
// offer and the provider to build it for (see offerableDescriptors).
type describedTools struct {
	descriptors []*tools.ToolDescriptor
	provider    providers.ToolSupport
}

// describedToolsChanged reports whether DescribeTool would now give a
// different tools array from the one last built — a workflow transition
// mid-turn changing the skill__activate index, say, with no grant or exclusion
// changing alongside it. When it did compute the array it returns it too, so a
// rebuild for the same allowedTools and excluded can reuse it
// (buildProviderToolsFrom) instead of describing every tool again.
func (s *ProviderStage) describedToolsChanged(
	allowedTools []string, excluded map[string]bool,
) (bool, *describedTools) {
	r := s.runner()
	if r.Config.DescribeTool == nil {
		return false, nil
	}
	descriptors, toolProvider := s.offerableDescriptors(allowedTools, excluded)
	offered := &describedTools{descriptors: descriptors, provider: toolProvider}
	return r.DescribedChanged(descriptors), offered
}

// rebuildProviderTools builds the tools array for allowedTools and excluded,
// from offered when describedToolsChanged already computed it for them, or
// from scratch when offered is nil.
func (s *ProviderStage) rebuildProviderTools(
	allowedTools []string, excluded map[string]bool, offered *describedTools,
) (providerTools interface{}, toolChoice string, err error) {
	if offered == nil {
		return s.buildProviderTools(allowedTools, excluded)
	}
	return s.buildProviderToolsFrom(offered.descriptors, offered.provider)
}

// buildProviderTools constructs the tools array sent to the provider. Tools in
// the excluded set are omitted from the result.
func (s *ProviderStage) buildProviderTools(
	allowedTools []string, excluded map[string]bool,
) (providerTools interface{}, toolChoice string, err error) {
	return s.buildProviderToolsFrom(s.offerableDescriptors(allowedTools, excluded))
}

// buildProviderToolsFrom builds the provider's tools array from the offer
// offerableDescriptors returned, and records it as the array last built.
func (s *ProviderStage) buildProviderToolsFrom(
	offer []*tools.ToolDescriptor, toolProvider providers.ToolSupport,
) (providerTools interface{}, toolChoice string, err error) {
	r := s.runner()
	r.MarkBuilt(offer)
	r.markSent(nil) // until a tools array is built for the provider
	s.offerState().setSearch("", 0)
	s.offerLog().setCurrent(s.snapshotOf(nil))
	if toolProvider == nil {
		return nil, "", nil
	}
	policy := s.policy()

	descriptors := providerDescriptors(offer)
	if !s.stableTools() { // stable mode records the tools the model may call (prepareActive)
		s.recordOffered(descriptors)
	}
	if len(descriptors) == 0 {
		return nil, "", nil
	}

	s.deferTools(descriptors, toolProvider)

	// Build provider-specific tools
	providerTools, err = toolProvider.BuildTooling(descriptors)
	if err != nil {
		return nil, "", fmt.Errorf("failed to build tools: %w", err)
	}
	r.markSent(offer)
	s.offerLog().setCurrent(s.snapshotOf(offer))

	// Determine tool choice from policy
	toolChoice = toolChoiceAuto // default
	if policy != nil && policy.ToolChoice != "" {
		toolChoice = policy.ToolChoice
	}

	return providerTools, toolChoice, nil
}

// supportsPromptCaching reports whether p advertises prompt caching.
func supportsPromptCaching(p providers.Provider) bool {
	pc, ok := p.(promptCachingProvider)
	return ok && pc.SupportsPromptCaching()
}
