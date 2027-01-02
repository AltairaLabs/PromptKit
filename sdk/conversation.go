package sdk

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/audio"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/inbox"
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/mcp"
	"github.com/AltairaLabs/PromptKit/runtime/v2/memory"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
	rtpipeline "github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/skills"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/telemetry"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/PromptKit/sdk/v2/internal/pack"
	intpipeline "github.com/AltairaLabs/PromptKit/sdk/v2/internal/pipeline"
	"github.com/AltairaLabs/PromptKit/sdk/v2/session"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// Default parameter values for LLM calls.
const (
	streamChannelBufferSize = 100 // Buffer size for streaming channels

	// roleAssistant is the standard role string for assistant messages.
	roleAssistant = "assistant"
)

// Error message templates for mode-specific operations.
const (
	errDuplexModeRequired = "%s only available in duplex mode; use OpenDuplex()"
	errUnaryModeRequired  = "%s only available in unary mode; use OpenDuplex() for duplex streaming"
)

// Content type constants.
const contentTypeText = "text"

// SessionMode represents the conversation's session mode.
type SessionMode int

const (
	// UnaryMode for request/response conversations.
	UnaryMode SessionMode = iota
	// DuplexMode for bidirectional streaming conversations.
	DuplexMode
)

// Conversation represents an active LLM conversation.
//
// A conversation maintains:
//   - Connection to the LLM provider
//   - Message history (context)
//   - Variable state for template substitution
//   - Tool handlers for function calling
//   - Validation state
//
// Conversations are created via [Open] or [Resume] and are safe for concurrent use.
// Each [Open] call creates an independent conversation with isolated state.
//
// Basic usage:
//
//	conv, _ := sdk.Open("./assistant.pack.json", "chat")
//	conv.SetVar("user_name", "Alice")
//
//	resp, _ := conv.Send(ctx, "Hello!")
//	fmt.Println(resp.Text())
//
//	resp, _ = conv.Send(ctx, "What's my name?")  // Remembers context
//	fmt.Println(resp.Text())  // "Your name is Alice"
type Conversation struct {
	// Pack and prompt configuration
	pack           *pack.Pack
	prompt         *pack.Prompt
	promptName     string
	promptRegistry *prompt.Registry      // Registry for PromptAssemblyMiddleware
	toolRegistry   *tools.Registry       // Registry for tools (pre-populated from pack)
	serverExecutor *tools.ServerExecutor // Long-running server executor (may be nil)

	// workflowResolver lets the provider tool loop apply workflow state
	// changes mid-turn. The pipeline is built against this holder before the
	// real resolver exists (it needs the TransitionExecutor, created after
	// Open returns); WorkflowConversation populates it in
	// registerWorkflowTools. Empty for plain conversations.
	workflowResolver *workflowResolverHolder

	// setVars records the variables the application set (SetVar, SetVars,
	// SetVarsFromEnv), which a workflow carries into each state's conversation.
	setVars setVarNames

	// Configuration from options (includes provider)
	config *config

	// eventTurn is what the composition that a turn is running waits for
	// (DeliverEvent).
	eventTurn inbox.Turn

	// provider runs this conversation's prompt: the provider bound to the
	// prompt's RFC 0017 `provider` key, or the agent provider. Resolved and
	// validated at Open; nil means the agent provider.
	provider providers.Provider

	// Session management - mode-based approach
	mode SessionMode

	// Union: exactly one is populated based on mode
	unarySession  session.UnarySession
	duplexSession session.DuplexSession

	// Tool handlers
	handlers    map[string]ToolHandler
	ctxHandlers map[string]ToolHandlerCtx
	// callHandlers take the whole tool call (ID, caller); they win over
	// ctxHandlers for the same name. OnToolExecutor fills it for a
	// tools.CallExecutor.
	callHandlers map[string]toolCallHandler
	// asyncCallHandlers run a call through an executor's entry point that may
	// suspend it; OnToolExecutor fills it for a tools.AsyncCallExecutor or
	// tools.AsyncToolExecutor. A later registration for the name removes it
	// with the call handler.
	asyncCallHandlers map[string]toolAsyncCallHandler
	handlersMu        sync.RWMutex

	// Client tool handlers (mode: "client")
	clientHandlers   map[string]ClientToolHandler
	clientHandlersMu sync.RWMutex

	// turnTools are the client tools the current turn offers (WithClientTools).
	turnTools turnTools
	// turnVars are the variables the current turn binds (WithJSONInput).
	turnVars turnVars
	// historyCleared is set once Clear or ReplaceHistory has emptied or
	// replaced the history. A history with no assistant message is then known
	// to await no call (awaitsNoCall); otherwise it may be one the
	// conversation cannot see, and an answer is not refused for it.
	historyCleared atomic.Bool

	// Async tool handlers for HITL
	asyncHandlers map[string]sdktools.AsyncToolCheck
	// approvalExecs run a held call once it is approved: the execution
	// handler OnToolAsync, OnToolAsyncWithContext or OnToolAsyncCall
	// registered with the check. Guarded by asyncHandlersMu.
	approvalExecs   map[string]approvalExec
	asyncHandlersMu sync.RWMutex

	// Pending tool calls awaiting approval
	pendingStore sdktools.PendingStore
	// ownsPendingStore is true when the SDK created pendingStore (the default
	// in-memory store) and is therefore responsible for closing it. A store
	// injected via WithPendingStore is owned by the caller and never closed here.
	ownsPendingStore bool

	// eventScope is the conversation IDs whose events are this
	// conversation's: its own and its forks'. Nil for a conversation not
	// built by Open or Fork, which then claims every event (OwnsEvent).
	eventScope *conversationScope

	// busRef is this conversation's reference on its event bus, released by
	// Close. Nil once released, and on a conversation built without Open.
	busRef *sharedEventBus

	// pipelines are the pipelines built for this conversation. Close waits for
	// their in-flight executions before releasing the bus, because a pipeline
	// publishes its completion events after the turn's output has closed.
	pipelinesMu sync.Mutex
	pipelines   []*stage.StreamPipeline

	// Resolved tool calls awaiting processing by Continue()
	resolvedStore *sdktools.ResolvedStore

	// callRate is the window ToolPolicy.MaxCallsPerMinute counts this
	// conversation's tool calls in, shared by its pipelines' provider stages
	// and, in a workflow, by every state's conversation (withCallRateWindow).
	// The stage counts each call it runs. A held call is admitted here when
	// ResolveToolWithArgs approves it, and a deferred call when its result is
	// used (admitDeferredResults).
	callRate *stage.CallRateWindow

	// offerHistory is what the conversation's provider stages compare each
	// call's tools array against for tool.offer.rebuilt, shared, in a
	// workflow, by every state's conversation (withToolOfferHistory).
	offerHistory *stage.ToolOfferHistory

	// agentDecisions are the decisions on held calls of agents, by the ID of the call to
	// the agent. Guarded by agentMu.
	agentMu        sync.Mutex
	agentDecisions map[string][]agentDecision
	// stepHolds are the holds of agents that steps of a composition asked, by the ID of the call:
	// a run that pauses can take one back, and keep it again when it next does.
	stepHolds map[string]*agentHold
	// continuedWith are the answers that Continue took, until the model has been given them.
	continuedWith []*sdktools.ToolResolution
	ownAgents     *packAgents // those it can ask that WithLocalAgents opened, or nil
	// completesAgents is set for what those were opened for: they complete when it does.
	completesAgents bool
	agentTurn       int      // counts the turns, for decisions that come after theirs was given up
	agentDeciding   underWay // the decisions that are being made
	agentsGoOn      underWay // the calls of continueAgents

	// shared counts who uses the capabilities and the MCP servers: this conversation and its
	// forks.
	shared *sharedUse

	// MCP registry for managing MCP servers
	mcpRegistry            mcp.Registry
	mcpExecutorsRegistered bool // guards against re-registering MCP executors on every pipeline build
	// mcpTools passes the servers' tool listings to the conversation and
	// retries a server that could not be listed. Shared with forks, which
	// share mcpRegistry.
	mcpTools *mcpToolSync
	// mcpSnapshot is, for each of the conversation's MCP servers, the tools
	// of its first successful listing (#2958); mcpGrantsChecked records that
	// skill grants were checked against them. Guarded by mcpMu.
	mcpMu            sync.Mutex
	mcpSnapshot      map[string][]*tools.ToolDescriptor
	mcpGrantsChecked bool
	// forkID is a fork's own conversation ID (its parent's with a "-fork"
	// suffix), which its session hooks report; "" for a conversation that is
	// not a fork. A fork shares its parent's config, whose conversationID is
	// the parent's.
	forkID string

	// owned is what the conversation closes when it is done: the provider
	// pool and what its options built (ownedResources). A fork shares its
	// parent's, so the last of them to close closes it; releaseOwned makes
	// each conversation release it once.
	owned        *ownedResources
	releaseOwned sync.Once

	// compositionStage runs the conversation's composition, and members of its teams
	// (RunTeamMember). It is nil without a composition.
	compositionStage *stage.CompositionStage

	// eventsID is the session ID the conversation's tool events carry, set
	// on the first pipeline build.
	eventsID string

	// duplexToolsFresh is set once a duplex conversation's tools were brought
	// up to date for its first input (refreshDuplexTools).
	duplexToolsFresh atomic.Bool

	// turnSkillsSelected is set once the skills selector has run for a turn
	// of this conversation (selectTurnSkills). A conversation reopened on a
	// held turn has not run it, so Resume and Continue run it on the held
	// turn's user message (selectHeldTurnSkills).
	turnSkillsSelected atomic.Bool

	// streamingTools names the tools a realtime session declares on its
	// streaming config (declareStreamingTools): the session holds them
	// whatever the prompt selects, so they are inputs of the toolset.
	// streamingToolDefs holds the definitions of those the registry does not
	// hold, built from the streaming config.
	streamingTools    []string
	streamingToolDefs map[string]*tools.ToolDescriptor

	// tools is the conversation's catalog and session toolset, built on the
	// first pipeline build (initSessionTools). The provider stage offers and
	// runs tools from the toolset.
	tools *sessionTools

	// Platform capabilities (workflow, a2a, memory, etc.)
	capabilities []Capability

	// Per-conversation state for capabilities whose executors are shared.
	// A tools.Registry holds exactly one executor per name, and a host may
	// share a capability or a registry across conversations, so this state
	// cannot live on the executor — it travels on the context of every call
	// instead. See #2011.
	skillSet    *skills.ActiveSet
	memoryScope map[string]string

	// Hook registry for policy enforcement (nil = no hooks)
	hookRegistry *hooks.Registry

	// settledMu guards the held calls approved and not yet given to the
	// model, by call ID (recordAdmittedRaw).
	settledMu sync.Mutex
	admitted  map[string]admittedCall
	// prepared holds the results settleClientTool prepared, by resolution,
	// which Resume and Continue give the model without rewriting them again.
	prepared map[*sdktools.ToolResolution]preparedAnswer
	// settledClosed is set, under settledMu, once the conversation closes:
	// an answer prepared after it is refused (settle).
	settledClosed bool
	// settleMu guards every record of an answer in resolvedStore and the
	// calls settleClientTool is settling, so no answer comes between a
	// settle's check for an earlier one and its own.
	settleMu sync.Mutex
	// settling holds the calls a settleClientTool has claimed and is
	// preparing an answer for, under settleMu.
	settling map[string]bool

	// Session hook dispatcher for lifecycle events (start, update, end)
	sessionHooks *sessionHookDispatcher

	// Eval middleware for dispatching evals after Send/Close
	evalMW *evalMiddleware

	// turnReports reports a duplex session's turns (duplexTurnRecorded),
	// and tells Close when the last has been reported.
	turnReports *duplexTurnReporter

	// turnState is the per-Turn state shared with the pipeline's stages.
	// Owned here rather than by the builder so the eval dispatch can read the
	// turn number the pipeline derived from the transcript, and report the
	// same one the guardrails did.
	turnState *stage.TurnState

	// turn serializes the turns run on this conversation (#2570): the
	// pipeline and its TurnState are built once and shared by every turn.
	turn turnGate

	// beforeExecution, when set, runs as a turn is about to start its
	// pipeline execution, after the turn has found the conversation open. It
	// is a test seam: tests close the conversation from it, to land a Close in
	// the window between that check and the execution.
	beforeExecution func()

	// sessionStore is the store the unary session keeps history in: the
	// caller's WithStateStore, or the private memory store Open made. Fork
	// builds the fork's pipeline on it, so the fork reads the history it
	// copied and records its own turns.
	sessionStore statestore.Store

	// Stream event handler for StreamWithCallback
	streamEventHandler StreamEventHandler

	// audioMonitor receives the pipeline's tapped audio when WithAudioMonitor
	// turned monitoring on; created once, on first use.
	audioMonitorOnce sync.Once
	audioMonitor     *audioMonitor

	// Closed flag
	closed bool
	mu     sync.RWMutex
}

// requireDuplex checks that the conversation is in duplex mode and not closed.
// It must be called while c.mu is held (at least RLock).
func (c *Conversation) requireDuplex(op string) error {
	if c.mode != DuplexMode {
		return fmt.Errorf(errDuplexModeRequired, op)
	}
	if c.closed {
		return ErrConversationClosed
	}
	return nil
}

// requireUnary checks that the conversation is in unary mode and not closed.
// It must be called while c.mu is held (at least RLock).
func (c *Conversation) requireUnary(op string) error {
	if c.mode != UnaryMode {
		return fmt.Errorf(errUnaryModeRequired, op)
	}
	if c.closed {
		return ErrConversationClosed
	}
	return nil
}

// ToolHandler is a function that executes a tool call.
// It receives the parsed arguments from the LLM and returns a result.
//
// The args map contains the arguments as specified in the tool's schema.
// The return value should be JSON-serializable.
//
//	conv.OnTool("get_weather", func(args map[string]any) (any, error) {
//	    city := args["city"].(string)
//	    return weatherAPI.GetCurrent(city)
//	})
type ToolHandler func(args map[string]any) (any, error)

// ToolHandlerCtx is like [ToolHandler] but receives a context.
// Use this when your tool implementation needs context for cancellation or deadlines.
//
//	conv.OnToolCtx("search_db", func(ctx context.Context, args map[string]any) (any, error) {
//	    return db.SearchWithContext(ctx, args["query"].(string))
//	})
type ToolHandlerCtx func(ctx context.Context, args map[string]any) (any, error)

// Send sends a message to the LLM and returns the response.
//
// The message can be a simple string or a *types.Message for multimodal content.
// Variables are substituted into the system prompt template before sending.
//
// Basic usage:
//
//	resp, err := conv.Send(ctx, "Hello!")
//	if err != nil {
//	    log.Fatal(err)
//	}
//	fmt.Println(resp.Text())
//
// With message options:
//
//	resp, err := conv.Send(ctx, "What's in this image?",
//	    sdk.WithImageFile("/path/to/image.jpg"),
//	)
//
// Send automatically:
//   - Substitutes variables into the system prompt
//   - Runs any registered validators
//   - Handles tool calls if tools are defined
//   - Persists state if a state store is configured
//
// If the model's stream fails or the context is canceled after the model has
// started replying, Send returns the error AND a non-nil Response holding what
// the model produced (text, reasoning, completed tool calls), with FinishReason
// types.FinishReasonInterrupted. That partial reply is saved to the
// conversation, but is never sent back to the model on later turns.
func (c *Conversation) Send(ctx context.Context, message any, opts ...SendOption) (*Response, error) {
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

	c.startOTelSession(ctx)

	// Parse send options once: they carry content parts and any WithJSONInput
	// binding (per-send variables + a fallback user turn).
	sendCfg, err := parseSendOptions(opts)
	if err != nil {
		return nil, err
	}

	// Build user message from input, falling back to the JSON input when the
	// caller passes an empty message.
	userMsg, err := c.buildUserMessageWithInput(message, sendCfg)
	if err != nil {
		return nil, err
	}
	if userMsg, err = c.withSendMetadata(userMsg, sendCfg.messageMetadata); err != nil {
		return nil, err
	}
	userMsg = withRunID(userMsg, sendCfg)
	if optErr := c.addContentParts(userMsg, sendCfg.parts); optErr != nil {
		return nil, optErr
	}
	if inputErr := c.startTurnInput(ctx, sendCfg); inputErr != nil {
		return nil, inputErr
	}

	// Refresh per-send skill index in case an external selector is
	// configured. Runs after capability registration (which happens
	// inside the pipeline build); calling it before is a no-op because
	// executor.SkillIndexFiltered handles the pre-registration state.
	c.refreshSelectorBoundCapabilities(ctx, extractUserText(userMsg))

	// End the previous turn's render cache. The pipeline is built once and the
	// TurnState is reused across turns, so without this the system prompt is
	// rendered once per conversation and every later turn ships turn one's
	// variables (#1959).
	c.turnState.BeginTurn()
	if !c.tellsWaitingTeam(ctx, userMsg) {
		c.discardAbandonedResolutions()
	}

	// Build and execute pipeline
	result, err := c.executePipeline(ctx, userMsg)
	if err != nil {
		// The model's stream died partway: return what it produced with the
		// error, marked FinishReasonInterrupted, so the caller can show it.
		if result != nil && endsInterrupted(result.Messages) {
			return c.buildResponse(ctx, result, startTime), err
		}
		return nil, err
	}

	resp := c.buildResponse(ctx, result, startTime)

	c.endTurnUnlessHeld(ctx, resp)
	return resp, nil
}

// endTurnUnlessHeld runs the turn's lifecycle hooks (turn count, session
// update, turn evals) when resp ends the turn. A turn held on a client tool, an
// approval or a composition's step has not ended: the hooks run when Resume or
// Continue completes it.
func (c *Conversation) endTurnUnlessHeld(ctx context.Context, resp *Response) {
	if resp.waits() {
		return
	}
	c.endTurn(ctx)
}

// endTurn runs the turn's lifecycle hooks.
func (c *Conversation) endTurn(ctx context.Context) {
	c.sessionHooks.IncrementTurn()
	c.sessionHooks.SessionUpdate(ctx)
	c.evalMW.dispatchTurnEvals(ctx) // nil-safe, no-op if middleware is nil
}

// validateSendState checks if the conversation is in a valid state for Send().
func (c *Conversation) validateSendState() error {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return c.requireUnary("Send()")
}

// buildUserMessage creates a user message from the input.
func (c *Conversation) buildUserMessage(message any) (*types.Message, error) {
	switch m := message.(type) {
	case string:
		if err := c.validateMessageSize(len(m)); err != nil {
			return nil, err
		}
		userMsg := &types.Message{Role: roleUser}
		userMsg.AddTextPart(m)
		return userMsg, nil
	case *types.Message:
		if err := c.admitMessage(m); err != nil {
			return nil, err
		}
		return m, nil
	default:
		return nil, fmt.Errorf("message must be string or *types.Message, got %T", message)
	}
}

// extractUserText concatenates the text parts of a user message for
// use as a selector query. Non-text parts are skipped. Returns empty
// when the message contains no text.
func extractUserText(msg *types.Message) string {
	if msg == nil {
		return ""
	}
	var sb strings.Builder
	for i, part := range msg.Parts {
		if part.Type != "text" || part.Text == nil {
			continue
		}
		if i > 0 && sb.Len() > 0 {
			sb.WriteByte(' ')
		}
		sb.WriteString(*part.Text)
	}
	return sb.String()
}

// refreshDuplexTools brings a duplex conversation's tools up to date before
// its first input, which creates the realtime session with them. The realtime
// stage refreshes them itself as each later tool turn begins, and before the
// answers ContinueDuplex submits to a held round
// (DuplexToolConfig.RefreshTools), and a VAD pipeline before each voice turn
// (toolRefreshStage).
func (c *Conversation) refreshDuplexTools() {
	if c.duplexToolsFresh.CompareAndSwap(false, true) {
		c.refreshTools()
	}
}

// withConversationState attaches the memory scope a memory store's own tool
// executors read (memory.ToolProvider): they are shared by every
// conversation, so the scope travels on the call. The skills ActiveSet does
// not: every pipeline runs skill__ tools on the executor the conversation's
// toolset binds to its own set (skills.SessionKey).
//
// It also attaches the turn's WithJSONInput variables as request variables
// (variables.RequestVars), where a host's variables.Provider reads them, on
// every round of the turn. The render takes them from the turn state
// (turnVarProvider), not from the context.
func (c *Conversation) withConversationState(ctx context.Context) context.Context {
	return memory.WithScope(c.withTurnRequestVars(ctx), c.memoryScope)
}

// initConversationState gives the conversation its own capability state:
// an ActiveSet seeded with the preloaded skills, and the memory scope.
func (c *Conversation) initConversationState() {
	for _, cap := range c.capabilities {
		switch typed := cap.(type) {
		case *SkillsCapability:
			c.skillSet = typed.NewActiveSet()
		case *MemoryCapability:
			c.memoryScope = typed.scope
		}
	}
	if c.skillSet == nil {
		c.skillSet = skills.NewActiveSet()
	}
}

// applySkillFilter restricts which skills this conversation may activate to
// those a workflow state's `skills` admits: a skill directory path, "none", or
// "" for no restriction. Skills already active that the filter no longer
// admits are deactivated — the tools they granted leave the conversation's
// toolset, which is computed from the same set — and logged.
//
// Only this conversation's own set changes; see [skills.ActiveSet.SetFilter].
func (c *Conversation) applySkillFilter(state, filter string) {
	if c == nil || c.skillSet == nil {
		return
	}
	var dropped []string
	if sc := c.skillsCapability(); sc != nil && sc.executor != nil {
		// A state change: the skills revoked in the previous state are
		// dropped, and the preloaded skills the filter admits are active
		// again from its start (#2957).
		dropped = sc.executor.EnterState(c.skillSet, filter)
	} else {
		dropped = c.skillSet.SetFilter(filter)
	}
	if len(dropped) > 0 {
		logger.Info("skills: deactivated by workflow state filter",
			"state", state, "filter", filter, "skills", dropped)
	}
	// The filter is an input of the toolset: skill__activate's index, and
	// the tools the dropped skills granted.
	c.recomputeTools()
}

// refreshSelectorBoundCapabilities lets capabilities that depend on
// per-turn context (currently only SkillsCapability) re-select before the
// pipeline runs: the skills selector ranks this turn's user text, and its
// choice narrows which skills skill__activate may activate this turn
// (skills.ActiveSet.SetSelection). skill__activate's index still lists every
// skill the state allows, so the tools array does not change per turn
// (#2957). It then brings the turn's tools up to date (refreshTools).
func (c *Conversation) refreshSelectorBoundCapabilities(ctx context.Context, query string) {
	c.selectTurnSkills(ctx, query)
	// The turn's tools: its client tools, and any host tool registered since
	// the last turn.
	c.refreshTools()
}

// selectTurnSkills runs the skills selector on a turn's user text: its choice
// narrows which skills skill__activate may activate for the rest of the turn
// (skills.ActiveSet.SetSelection). Empty text narrows nothing.
func (c *Conversation) selectTurnSkills(ctx context.Context, query string) {
	if sc := c.skillsCapability(); sc != nil && c.skillSet != nil {
		c.skillSet.SetSelection(sc.selectSkills(ctx, query, c.skillSet))
	}
	c.turnSkillsSelected.Store(true)
}

// selectUserTurnSkills is selectTurnSkills for a turn that starts without a
// Send (intpipeline.Config.UserTurn): a duplex session's typed text or
// transcript, a VAD or ingestion pipeline's user message.
func (c *Conversation) selectUserTurnSkills(ctx context.Context, msg *types.Message) {
	c.selectTurnSkills(c.withConversationState(ctx), userTurnText(msg))
}

// selectHeldTurnSkills runs the skills selector for the turn Resume or
// Continue carries on, when this conversation has not run it for a turn: it
// was reopened on the held turn. The turn's selection is then recovered from
// its user message, the last one in history. A conversation that selected
// for the turn keeps that choice, or the lack of one after a workflow state
// change.
func (c *Conversation) selectHeldTurnSkills(ctx context.Context, history []types.Message) {
	if c.turnSkillsSelected.Load() {
		return
	}
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role == roleUser {
			c.selectTurnSkills(ctx, userTurnText(&history[i]))
			return
		}
	}
}

// userTurnText is a user message's text for the skills selector: its text
// parts, or its Content when it has none.
func userTurnText(msg *types.Message) string {
	if text := extractUserText(msg); text != "" {
		return text
	}
	if msg == nil {
		return ""
	}
	return msg.Content
}

// skillsCapability returns the conversation's skills capability, or nil.
func (c *Conversation) skillsCapability() *SkillsCapability {
	for _, cap := range c.capabilities {
		if sc, ok := cap.(*SkillsCapability); ok {
			return sc
		}
	}
	return nil
}

// preloadedSkillInstructions is the text appended to this conversation's system
// prompt on every Send, and read again before each later provider round of the
// turn: the instructions of the skills marked preload, as
// skills.Executor.PreloadedInstructions renders them for the state
// (intpipeline.Config.SystemPromptSuffix, stage.TemplateStage.WithSystemPromptSuffix).
func (c *Conversation) preloadedSkillInstructions() string {
	sc := c.skillsCapability()
	if sc == nil || sc.executor == nil {
		return ""
	}
	return sc.executor.PreloadedInstructions(c.skillSet)
}

// requestMessages returns what rewrites the messages each provider round
// sends the model (stage.ProviderConfig.RequestMessages): under
// skills.deactivate revoke_and_forget, the instructions of the skills the
// conversation deactivated are stripped. Nil otherwise.
func (c *Conversation) requestMessages() func([]types.Message) []types.Message {
	sc := c.skillsCapability()
	if sc == nil || sc.executor == nil || sc.executor.DeactivateMode() != skills.DeactivateRevokeAndForget {
		return nil
	}
	return skills.WithoutForgottenInstructions
}

// maxMessageSize returns the configured maximum message size, falling back to the default.
func (c *Conversation) maxMessageSize() int {
	if c.config != nil && c.config.maxMessageSize > 0 {
		return c.config.maxMessageSize
	}
	return defaultMaxMessageSize
}

// validateMessageSize checks whether the given size exceeds the configured limit.
func (c *Conversation) validateMessageSize(size int) error {
	if size > c.maxMessageSize() {
		return fmt.Errorf("%w: %d bytes exceeds limit of %d bytes", ErrMessageTooLarge, size, c.maxMessageSize())
	}
	return nil
}

// withSendMetadata attaches the send's WithMessageMetadata metadata to msg
// (withMessageMetadata) and holds the result to the message size limit, which
// counts the metadata. msg is returned unchanged when there is none.
func (c *Conversation) withSendMetadata(msg *types.Message, md map[string]any) (*types.Message, error) {
	if len(md) == 0 {
		return msg, nil
	}
	out := withMessageMetadata(msg, md)
	if err := c.validateMessageSize(messageContentSize(out)); err != nil {
		return nil, err
	}
	return out, nil
}

// withRunID returns msg carrying the send's WithCompositionRunID and ForTeamMember, or msg
// itself without either.
func withRunID(msg *types.Message, cfg *sendConfig) *types.Message {
	if cfg.compositionRunID == "" && cfg.teamMember == "" {
		return msg
	}
	out := *msg
	out.Meta = maps.Clone(msg.Meta)
	if out.Meta == nil {
		out.Meta = map[string]any{}
	}
	if cfg.compositionRunID != "" {
		out.Meta[types.MetaCompositionRunID] = cfg.compositionRunID
	}
	if cfg.teamMember != "" {
		out.Meta[types.MetaTeamMember] = cfg.teamMember
	}
	return &out
}

// messageContentSize returns the total content size of a message in bytes:
// len(Content) for a text-only message, or the size of each part's text or
// data payload for a multimodal one, plus its tool calls' arguments, its
// tool result's parts and its JSON-encoded Meta (messageMetaSize).
func messageContentSize(msg *types.Message) int {
	total := len(msg.Content)
	if len(msg.Parts) > 0 {
		total = partsSize(msg.Parts)
	}
	total += messageMetaSize(msg.Meta)
	for _, tc := range msg.ToolCalls {
		total += len(tc.Args)
	}
	if msg.ToolResult != nil {
		total += partsSize(msg.ToolResult.Parts)
	}
	return total
}

// partsSize counts the text and inline data of content parts, and a media
// part's filename and JSON-encoded metadata.
func partsSize(parts []types.ContentPart) int {
	total := 0
	for _, p := range parts {
		switch p.Type {
		case types.ContentTypeText:
			if p.Text != nil {
				total += len(*p.Text)
			}
		default:
			total += mediaSize(p.Media)
		}
	}
	return total
}

// mediaSize counts a media item's inline data payload (base64 or raw), its
// filename and its JSON-encoded metadata.
func mediaSize(m *types.MediaContent) int {
	if m == nil {
		return 0
	}
	total := len(m.Filename)
	if m.Data != nil {
		total += len(*m.Data)
	}
	return total + metadataSize(m.Metadata)
}

// messageMetaSize is the length of a message's Meta encoded as JSON, without
// the AG-UI context block (types.MetaInjectedContext), which the message's
// first part repeats and partsSize has counted.
func messageMetaSize(meta map[string]any) int {
	if _, ok := meta[types.MetaInjectedContext]; !ok {
		return metadataSize(meta)
	}
	rest := make(map[string]any, len(meta)-1)
	for k, v := range meta {
		if k != types.MetaInjectedContext {
			rest[k] = v
		}
	}
	return metadataSize(rest)
}

// metadataSize is the length of metadata's JSON encoding, 0 when it is empty.
func metadataSize(metadata map[string]any) int {
	if len(metadata) == 0 {
		return 0
	}
	// Metadata that cannot be encoded cannot be stored either; it counts 0.
	encoded, _ := json.Marshal(metadata)
	return len(encoded)
}

// parseSendOptions applies all send options to a fresh sendConfig.
func parseSendOptions(opts []SendOption) (*sendConfig, error) {
	sendCfg := &sendConfig{}
	for _, opt := range opts {
		if err := opt(sendCfg); err != nil {
			return nil, fmt.Errorf("failed to apply send option: %w", err)
		}
	}
	return sendCfg, nil
}

// buildUserMessageWithInput builds the user message, substituting the WithJSONInput
// payload as the user turn when the caller passes an empty message.
func (c *Conversation) buildUserMessageWithInput(message any, sendCfg *sendConfig) (*types.Message, error) {
	if isEmptyMessage(message) && len(sendCfg.jsonInputRaw) > 0 {
		return c.buildUserMessage(string(sendCfg.jsonInputRaw))
	}
	return c.buildUserMessage(message)
}

// isEmptyMessage reports whether the caller supplied no usable message text,
// which triggers the WithJSONInput fallback turn.
func isEmptyMessage(message any) bool {
	switch m := message.(type) {
	case nil:
		return true
	case string:
		return m == ""
	default:
		return false
	}
}

// defaultTranscriptPlaceholder is the user-turn text shown when a turn ends with
// no transcription and reordering is active.
const defaultTranscriptPlaceholder = "[no transcription available]"

// resolveTranscriptReorder decides whether the pipeline should reorder a late
// input transcript (so each turn's user text precedes its assistant text) and
// what placeholder to use for a turn with no transcript. Inputs come from the
// provider's LateInputTranscriber capability and the streaming config's
// additional properties (Metadata):
//   - input_transcript_ordering: "reorder" | "passthrough" — explicit override.
//   - input_transcription: bool — auto mode requires transcription to be on.
//   - input_transcript_placeholder: string — overrides the default placeholder.
//
// Default (no override): on when the provider emits the transcript late AND input
// transcription is enabled — so it stays off for providers that don't need it.
func resolveTranscriptReorder(
	prov providers.StreamInputSupport, cfg *providers.StreamingInputConfig,
) (enabled bool, placeholder string) {
	placeholder = defaultTranscriptPlaceholder
	if cfg == nil {
		return false, placeholder
	}
	if v, ok := cfg.Metadata["input_transcript_placeholder"].(string); ok {
		placeholder = v
	}
	switch ordering, _ := cfg.Metadata["input_transcript_ordering"].(string); ordering {
	case "reorder":
		return true, placeholder
	case "passthrough":
		return false, placeholder
	}
	late := false
	if lt, ok := prov.(providers.LateInputTranscriber); ok {
		late = lt.EmitsLateInputTranscription()
	}
	transcriptionOn, _ := cfg.Metadata["input_transcription"].(bool)
	return late && transcriptionOn, placeholder
}

// buildPipelineConfig assembles the shared intpipeline.Config used by both unary
// and duplex pipeline builders.  Callers may further mutate the returned config
// (e.g. to add VAD settings) before passing it to intpipeline.Build.
func (c *Conversation) buildPipelineConfig(
	store statestore.Store,
	conversationID string,
	streamProvider providers.StreamInputSupport,
	streamConfig *providers.StreamingInputConfig,
) *intpipeline.Config {
	// Get initial variables from config (required for prompt template resolution)
	vars := c.initialVariablesSnapshot()

	// Snapshot handler maps and build tool registry under a single lock to avoid
	// a TOCTOU window between the snapshot and executor registration.
	clientHandlersCopy := c.clientHandlersSnapshot()

	c.handlersMu.Lock()
	if c.eventsID == "" {
		c.eventsID = conversationID
	}
	handlersCopy := make(map[string]ToolHandler, len(c.handlers))
	for k, v := range c.handlers {
		handlersCopy[k] = v
	}
	ctxHandlersCopy := make(map[string]ToolHandlerCtx, len(c.ctxHandlers))
	for k, v := range c.ctxHandlers {
		ctxHandlersCopy[k] = v
	}

	clientExec := &clientExecutor{
		handlers:   clientHandlersCopy,
		handlersMu: &clientHandlersMuAccessor{conv: c},
	}
	// The local executor hands calls for client-bound pack tools to clientExec:
	// OnClientTool, not the pack, makes a tool a client tool.
	localExec := &localExecutor{
		handlers:    handlersCopy,
		ctxHandlers: ctxHandlersCopy,
		live:        &localHandlersAccessor{conv: c},
		client:      clientExec,
	}
	c.registerHandlerExecutors(localExec, clientExec)

	c.registerMCPExecutors()
	// The catalog and toolset the provider stage offers and runs tools from,
	// built once: the pack's tools, the capabilities, exec bindings and
	// descriptor overrides are its configuration (#2956).
	c.initSessionTools()
	toolRegistry := c.toolRegistry
	c.handlersMu.Unlock()

	// Create event emitter if event bus is configured
	var eventEmitter *events.Emitter
	if c.config.eventBus != nil {
		eventEmitter = events.NewEmitter(c.config.eventBus, "", conversationID, conversationID).
			WithUserID(c.config.userID)
	}

	// Resolve input-transcript reordering from the provider capability + streaming
	// config additional properties (see resolveTranscriptReorder).
	reorderTranscript, transcriptPlaceholder := resolveTranscriptReorder(streamProvider, streamConfig)

	// Build pipeline configuration
	if c.turnState == nil {
		c.turnState = stage.NewTurnState()
	}

	pipelineCfg := &intpipeline.Config{
		Provider:              c.callProvider(),
		ToolRegistry:          toolRegistry,
		PromptRegistry:        c.promptRegistry,
		WorkflowStateResolver: c.workflowResolver,
		TurnState:             c.turnState,
		TaskType:              c.promptName,
		PromptDeclarations:    promptDeclarations(c.pack),
		Variables:             vars,
		// Dynamic providers, then the conversation's live SetVar map, then
		// the turn's bindings (WithJSONInput) — least to most specific. The live map has to be
		// read through a provider because the pipeline is built once, at
		// Open(), and SetVar is called after (#1959).
		VariableProviders:     c.withTurnVars(c.withSessionVars(c.config.variableProviders)),
		StateStore:            store,
		ConversationID:        conversationID,
		UserID:                c.config.userID,
		StreamInputProvider:   streamProvider, // For duplex mode: provider creates session lazily
		StreamInputConfig:     streamConfig,   // Base config for session
		TokenBudget:           c.config.tokenBudget,
		TruncationStrategy:    c.config.truncationStrategy,
		RelevanceConfig:       c.buildRelevanceConfig(),
		ImagePreprocessConfig: c.config.imagePreprocessConfig,
		VideoStreamConfig:     c.buildVideoStreamConfig(),
		VideoFrameResize:      c.buildVideoFrameResize(),
		AudioTap:              c.audioTap(),
		EventEmitter:          eventEmitter,
		ResponseFormat:        c.config.responseFormat,
		StructuredOutputMode:  c.config.structuredOutputMode,
		ContextWindow:         c.config.contextWindow,
		RetrievalTopK:         c.config.retrievalTopK,
		SummarizeThreshold:    c.config.summarizeThreshold,
		SummarizeBatchSize:    c.config.summarizeBatchSize,
		HookRegistry:          c.hookRegistry,
		ExecutionTimeout:      c.config.executionTimeout,
		IdleTimeout:           c.config.idleTimeout,
		MessageLog:            c.config.messageLog,
		CompactionEnabled:     c.config.compactionEnabled,
		CompactionStrategy:    c.config.compactionStrategy,
		CompactionRules:       c.config.compactionRules,
		ToolSelector:          c.config.selectors[c.config.toolSelectorName],
		ToolSearch:            c.config.toolSearch,
		ResultSearchLine:      c.config.resultSearchLine,
		Toolset:               c.toolset(),
		RefreshTools:          c.refreshTools,
		UserTurn:              c.selectUserTurnSkills,
		ToolCatalog:           c.toolCatalog(),
		ToolCatalogSource:     c.toolCatalog,
		SessionMCPToolsSource: c.sessionMCPTools,
		ToolScope:             c.memoryScope,
		SystemPromptSuffix:    c.preloadedSkillInstructions,
		RequestMessages:       c.requestMessages(),
		ApprovalGate:          c.newApprovalGate(),
		KeepHold:              c.keepAgentHold,
		ApprovalChecker:       c.needsApproval,
		StepHoldRecorder:      stepHoldRecorder{c},
		StepExecutor:          c.config.stepExecutor,
		Team:                  c.teamConfig(),
		Caller:                c.config.caller,
		BlockedMessage:        c.blockedMessageFunc(),
		CallRate:              c.callRateWindow(),
		ToolOfferHistory:      c.toolOfferHistory(),
		SkipContentValidation: c.config.skipContentValidation,
		StreamHold:            c.config.streamHold,
		ToolPolicy:            c.callerToolPolicy(),
		CompositionToolPolicy: c.config.toolPolicy,
		Limits:                c.limits(),
		InferenceRegistry:     c.config.inferenceRegistry,
		ProviderBinding:       newHostBinding(c.config),
		// A bound audio session (OpenVoice) plays response audio to a realtime
		// speaker; pace the output so a streaming provider's whole-reply burst
		// doesn't overrun the sink's jitter buffer and drop audio (stutter).
		PaceOutputAudio: c.config.audioSession != nil,
		TrackPlayout:    c.config.playoutTracking,
		// Reorder late-arriving input transcripts (OpenAI Realtime) so each turn's
		// user text precedes its assistant text.
		ReorderInputTranscript:     reorderTranscript,
		InputTranscriptPlaceholder: transcriptPlaceholder,
	}

	c.wireMemoryConfig(pipelineCfg)

	// Wire recording config if enabled. The recording stage requires an EventStore
	// destination — when one isn't supplied via WithEventStore, the recording stage
	// has nowhere to write and is skipped.
	if c.config.recordingConfig != nil && c.config.eventStore != nil {
		pipelineCfg.RecordingConfig = &stage.RecordingStageConfig{
			SessionID:      conversationID,
			ConversationID: conversationID,
			IncludeAudio:   c.config.recordingConfig.IncludeAudio,
			IncludeVideo:   c.config.recordingConfig.IncludeVideo,
			IncludeImages:  c.config.recordingConfig.IncludeImages,
		}
		pipelineCfg.RecordingStore = c.config.eventStore
	}

	// Wire up RAG context components from SDK options
	if c.config.retrievalProvider != nil {
		pipelineCfg.MessageIndex = statestore.NewInMemoryIndex(c.config.retrievalProvider)
	}
	if sp := c.config.getSummarizeProvider(); sp != nil {
		pipelineCfg.Summarizer = statestore.NewLLMSummarizer(sp)
	}

	// Parameters from the prompt, then from its model_overrides entry for the
	// model this conversation runs on.
	if c.promptRegistry != nil {
		pipelineCfg.SetCallParams(c.promptRegistry.CallParameters(c.promptName, c.callModel()))
	}

	// RFC 0010 — composition execution. When the active config carries a
	// resolved composition (set by withResolvedComposition in workflow.go),
	// thread it into the pipeline so CompositionStage runs instead of the
	// normal prompt-assembly → LLM path.
	if c.config.activeComposition != nil {
		c.wireComposition(pipelineCfg)
	}

	return pipelineCfg
}

// initialVariablesSnapshot copies the configured initial variables.
func (c *Conversation) initialVariablesSnapshot() map[string]string {
	vars := make(map[string]string)
	if c.config != nil && c.config.initialVariables != nil {
		for k, v := range c.config.initialVariables {
			vars[k] = v
		}
	}
	return vars
}

// clientHandlersSnapshot copies the client tool handler map under its lock.
func (c *Conversation) clientHandlersSnapshot() map[string]ClientToolHandler {
	c.clientHandlersMu.RLock()
	defer c.clientHandlersMu.RUnlock()
	clientHandlersCopy := make(map[string]ClientToolHandler, len(c.clientHandlers))
	for k, v := range c.clientHandlers {
		clientHandlersCopy[k] = v
	}
	return clientHandlersCopy
}

// wireMemoryConfig wires memory stages from the MemoryCapability, if present,
// then applies the WithRetriever / retrieval formatter options.
func (c *Conversation) wireMemoryConfig(pipelineCfg *intpipeline.Config) {
	for _, capItem := range c.capabilities {
		mc, ok := capItem.(*MemoryCapability)
		if !ok {
			continue
		}
		pipelineCfg.MemoryStore = mc.store
		pipelineCfg.MemoryScope = mc.scope
		pipelineCfg.MemoryRetriever = mc.retriever
		pipelineCfg.MemoryExtractor = mc.extractor
		pipelineCfg.MemoryContextFormatter = mc.formatter
		break
	}

	// WithRetriever wires ambient grounding on its own — no store, no scope,
	// no memory capability — and wins over a retriever the capability carried,
	// since it is the more specific declaration.
	if c.config.retriever != nil {
		pipelineCfg.MemoryRetriever = c.config.retriever
	}
	if c.config.retrievalFormatter != nil {
		pipelineCfg.MemoryContextFormatter = c.config.retrievalFormatter
	}
}

// wireComposition threads the active RFC 0010 composition into the pipeline.
func (c *Conversation) wireComposition(pipelineCfg *intpipeline.Config) {
	pipelineCfg.ActiveComposition = c.config.activeComposition
	pipelineCfg.OnComposition = func(s *stage.CompositionStage) { c.compositionStage = s }
	if c.pack != nil {
		pipelineCfg.PackDigest = c.pack.Digest
	}
	pipelineCfg.CompositionName = c.config.compositionName
	pipelineCfg.Events = conversationEvents{c}
	pipelineCfg.StepProviderResolver = stepProviderResolver(c.pack, c.config)
	pipelineCfg.StepHookRegistry = c.config.stepHookRegistries()
	pipelineCfg.SchemaResolver = pack.SchemaResolver(c.pack)
}

// buildPipelineWithParams builds a stage pipeline with explicit parameters.
// Used during initialization for unary sessions.
func (c *Conversation) buildPipelineWithParams(
	store statestore.Store,
	conversationID string,
	streamProvider providers.StreamInputSupport,
	streamConfig *providers.StreamingInputConfig,
) (*stage.StreamPipeline, error) {
	pipelineCfg := c.buildPipelineConfig(store, conversationID, streamProvider, streamConfig)
	return c.trackPipeline(intpipeline.Build(pipelineCfg))
}

// callRateWindow returns the conversation's tool-call rate window, creating it
// on first use. Pipelines are built while the conversation is constructed, on
// one goroutine, so the lazy creation needs no lock.
func (c *Conversation) callRateWindow() *stage.CallRateWindow {
	if c.callRate == nil {
		c.callRate = stage.NewCallRateWindow()
	}
	return c.callRate
}

// toolOfferHistory returns the conversation's tool offer history, creating
// it on first use, as callRateWindow does its window.
func (c *Conversation) toolOfferHistory() *stage.ToolOfferHistory {
	if c.offerHistory == nil {
		c.offerHistory = stage.NewToolOfferHistory()
	}
	return c.offerHistory
}

// callerToolPolicy is the policy every tool loop of the conversation runs
// under, before the prompt's: WithToolPolicy's, with WithLimits' round limit
// and UsePackLimits applied (pipeline.ApplyLimits). Without WithLimits it is
// WithToolPolicy's alone, which may be nil.
func (c *Conversation) callerToolPolicy() *rtpipeline.ToolPolicy {
	if c.config.limits == nil {
		return c.config.toolPolicy
	}
	return rtpipeline.ApplyLimits(c.config.toolPolicy, *c.config.limits)
}

// limits are the conversation's resource limits (WithLimits), or the
// runtime's defaults (the zero value) without them.
func (c *Conversation) limits() Limits {
	return c.config.workflowLimits()
}

// workflowLimits are the resource limits WithLimits set, or the runtime's
// defaults (the zero value) without them, with UsePackLimits also set when
// WithToolPolicy's policy sets it, as pipeline.ApplyLimits does. Every
// workflow state machine the SDK builds runs under them
// (StateMachine.SetLimits), and so does a composition.
func (c *config) workflowLimits() Limits {
	if c == nil {
		return Limits{}
	}
	var l Limits
	if c.limits != nil {
		l = *c.limits
	}
	if c.toolPolicy != nil && c.toolPolicy.UsePackLimits {
		l.UsePackLimits = true
	}
	return l
}

// callRateLimit is the ToolPolicy.MaxCallsPerMinute the conversation's calls
// run under: the caller policy's (WithToolPolicy), which every turn's merged
// policy takes, since a pack cannot declare one. 0 is no limit.
func (c *Conversation) callRateLimit() int {
	if c.config == nil || c.config.toolPolicy == nil {
		return 0
	}
	return c.config.toolPolicy.MaxCallsPerMinute
}

// trackPipeline records a successfully built pipeline so Close can wait for
// its in-flight executions, and passes the Build result through.
func (c *Conversation) trackPipeline(p *stage.StreamPipeline, err error) (*stage.StreamPipeline, error) {
	if err == nil {
		c.pipelinesMu.Lock()
		c.pipelines = append(c.pipelines, p)
		c.pipelinesMu.Unlock()
	}
	return p, err
}

// buildStreamPipelineWithParams builds a stage pipeline directly for duplex sessions.
// Returns *stage.StreamPipeline which DuplexSession uses directly without wrapping.
func (c *Conversation) buildStreamPipelineWithParams(
	store statestore.Store,
	conversationID string,
	streamProvider providers.StreamInputSupport,
	streamConfig *providers.StreamingInputConfig,
) (*stage.StreamPipeline, error) {
	pipelineCfg := c.buildPipelineConfig(store, conversationID, streamProvider, streamConfig)
	// A realtime session's cues (a guardrail's spoken message) are voiced by
	// the cue voice, when one is set, and kept in the clip cache.
	pipelineCfg.CueVoice = c.config.cueVoice
	pipelineCfg.CueClipCache = c.config.cueCache
	pipelineCfg.Backchannel = c.config.backchannel
	// Each turn the transcript takes runs the per-turn work a text turn runs
	// after Send: the session update hooks and the turn evals. The transcript
	// the session opens on is what the store holds for it now, before its
	// pipeline has stored anything.
	c.turnReports = newDuplexTurnReporter(c, storedMessageCount(store, conversationID))
	pipelineCfg.TurnReporter = c.turnReports
	pipelineCfg.LateTranscriptWait = lateTranscriptWait(streamProvider, streamConfig)

	// Add VAD mode configuration if present (duplex-only)
	if c.config.vadModeConfig != nil && c.config.sttService != nil && c.config.ttsService != nil {
		// Create shared interruption handler for barge-in support
		interruptionHandler := audio.NewInterruptionHandler(
			audio.InterruptionImmediate,
			nil, // VAD is managed by AudioTurnStage
		)

		// Convert SDK config to internal stage configs
		vadCfg := c.config.vadModeConfig
		audioTurnCfg := vadCfg.toAudioTurnConfig(interruptionHandler)

		// Wire custom turn detector from WithTurnDetector option
		if c.config.turnDetector != nil {
			audioTurnCfg.TurnDetector = c.config.turnDetector
		}

		// Wire custom VAD from WithVAD option. Takes precedence over any VAD set
		// directly on VADModeConfig, since the option is the more specific
		// expression of intent.
		if c.config.vad != nil {
			audioTurnCfg.VAD = c.config.vad
		}

		sttCfg := vadCfg.toSTTStageConfig()
		// The STT stage ends the reply AudioTurnStage began for a turn that
		// transcribes to nothing, so the bot does not stay "responding" to it.
		sttCfg.InterruptionHandler = interruptionHandler
		ttsCfg := vadCfg.toTTSStageConfig(interruptionHandler)

		pipelineCfg.VADConfig = &audioTurnCfg
		pipelineCfg.STTService = c.config.sttService
		pipelineCfg.STTConfig = &sttCfg
		pipelineCfg.TTSService = c.config.ttsService
		pipelineCfg.TTSConfig = &ttsCfg
		pipelineCfg.InterruptionHandler = interruptionHandler
	}

	// Custom ingestion sub-graph configuration (duplex-only), mutually
	// exclusive with VAD mode: both author the input side of the pipeline.
	if c.config.ingestion != nil {
		if c.config.vadModeConfig != nil {
			return nil, fmt.Errorf("WithIngestion and WithVADMode are mutually exclusive")
		}
		pipelineCfg.Ingestion = c.config.ingestion
		if c.config.sttService != nil {
			pipelineCfg.STTService = c.config.sttService
		}
	}

	return c.trackPipeline(intpipeline.Build(pipelineCfg))
}

// duplexTurnRecorded runs, for a duplex turn the transcript now holds, what a
// text turn runs once Send has its response: the turn counted, the session
// update hooks, and the turn evals. A reply that called tools does not end the
// caller's turn (the reply to the tools' results does), so it runs nothing.
// The hooks and the evals see the transcript's first upTo messages, the
// turn's transcript: the store may already hold later messages (a reply
// released with it). The turn evals report the caller turn the provider
// stage placed the reply in, the index its guardrails reported.
//
// A reply barge-in cut short is a completed turn: its evals see it as stored.
// Cut while it still arrived, it holds the text the provider sent before the
// cut; cut while it played (playout tracked), it keeps its full text, with
// what the caller heard of it in Meta (heard_ms, played_fraction,
// playout_cut). It runs on the pipeline's goroutine, after the save stage.
func (c *Conversation) duplexTurnRecorded(ctx context.Context, turn intpipeline.TurnRecord, upTo int) {
	if turn.Continues {
		return
	}
	// The hooks and the evals' transcript read must not fail because the
	// session is winding down: the turn is already stored.
	ctx = context.WithoutCancel(ctx)
	c.turnReports.count(c.sessionHooks, upTo)
	c.sessionHooks.SessionUpdateUpTo(ctx, upTo)
	index := -1
	if turn.HasTurn {
		index = turn.Turn
	}
	c.evalMW.dispatchTurnEvalsUpTo(ctx, upTo, index)
}

// duplexLateTranscriptWait is how long a duplex turn whose caller transcript
// has not arrived yet waits for it before it is reported (see the pipeline's
// turn observer). A var so tests need not wait it out.
var duplexLateTranscriptWait = intpipeline.DefaultLateTranscriptWait

// lateTranscriptWait is how long a duplex turn waits for a caller transcript
// that has not arrived: duplexLateTranscriptWait for a provider that delivers
// transcripts after the reply (providers.LateInputTranscriber) with
// transcription not turned off, and no wait (-1) otherwise, where a transcript
// that has not arrived by the reply's end is not coming.
func lateTranscriptWait(prov providers.StreamInputSupport, cfg *providers.StreamingInputConfig) time.Duration {
	lt, ok := prov.(providers.LateInputTranscriber)
	if !ok || !lt.EmitsLateInputTranscription() {
		return -1
	}
	if cfg != nil {
		if on, set := cfg.Metadata["input_transcription"].(bool); set && !on {
			return -1
		}
	}
	return duplexLateTranscriptWait
}

// duplexTurnReporter is the conversation's intpipeline.TurnReporter: it runs
// duplexTurnRecorded for each turn, on the transcript the session opened on
// (prior messages) plus what the pipeline has stored, and closes done once
// the pipeline's turn observer has reported its last turn.
type duplexTurnReporter struct {
	conv    *Conversation
	prior   int
	begun   atomic.Bool
	done    chan struct{}
	endOnce sync.Once

	countMu sync.Mutex
	counted int // the messages of the transcript whose turns the hooks' count has
}

func newDuplexTurnReporter(conv *Conversation, prior int) *duplexTurnReporter {
	return &duplexTurnReporter{conv: conv, prior: prior, counted: prior, done: make(chan struct{})}
}

// count counts the turn that ends the transcript's first upTo messages. Nil-safe.
func (r *duplexTurnReporter) count(turns *sessionHookDispatcher, upTo int) {
	if r == nil {
		turns.IncrementTurn()
		return
	}
	r.countMu.Lock()
	defer r.countMu.Unlock()
	turns.IncrementTurn()
	r.counted = upTo
}

// countedSoFar is turns' count, and how many messages of the transcript it covers: a turn
// is stored before it is counted, so the transcript may be ahead.
func (r *duplexTurnReporter) countedSoFar(turns *sessionHookDispatcher) (count, messages int) {
	r.countMu.Lock()
	defer r.countMu.Unlock()
	return turns.TurnIndex(), r.counted
}

// Begin records that the turn observer has started.
func (r *duplexTurnReporter) Begin() { r.begun.Store(true) }

// TurnRecorded runs the turn's per-turn work over its transcript.
func (r *duplexTurnReporter) TurnRecorded(ctx context.Context, turn intpipeline.TurnRecord) {
	r.conv.duplexTurnRecorded(ctx, turn, r.prior+turn.Stored)
}

// End records that the turn observer has reported its last turn.
func (r *duplexTurnReporter) End() { r.endOnce.Do(func() { close(r.done) }) }

// await waits, at most duplexTurnReportTimeout, until the turn observer has
// reported its last turn: their OnSessionUpdate hooks have returned and their
// turn evals are dispatched. An observer that never started reports nothing.
// Nil-safe.
func (r *duplexTurnReporter) await() {
	if r == nil || !r.begun.Load() {
		return
	}
	timer := time.NewTimer(duplexTurnReportTimeout)
	defer timer.Stop()
	select {
	case <-r.done:
	case <-timer.C:
		logger.Warn("duplex session still reporting its last turn after Close; not waiting for it",
			"timeout", duplexTurnReportTimeout)
	}
}

// storedMessageCount is how many messages store holds for conversationID,
// 0 when it holds none or cannot be read.
func storedMessageCount(store statestore.Store, conversationID string) int {
	if store == nil {
		return 0
	}
	state, err := store.Load(context.Background(), conversationID)
	if err != nil || state == nil {
		return 0
	}
	return len(state.Messages)
}

// startingExecution runs the beforeExecution test seam, if set.
func (c *Conversation) startingExecution() {
	if c.beforeExecution != nil {
		c.beforeExecution()
	}
}

// executePipeline builds and executes the LLM pipeline.
func (c *Conversation) executePipeline(
	ctx context.Context,
	userMsg *types.Message,
) (*rtpipeline.ExecutionResult, error) {
	// Execute through the unary session (only called from Send which checks mode)
	c.startingExecution()
	result, err := c.unarySession.ExecuteWithMessage(c.withConversationState(ctx), *userMsg)
	return result, c.wrapTurnError(err)
}

// lastAssistantFinishReason returns the FinishReason of the most recent
// assistant message, or "" when there is none. Used to recover the field the
// pipeline's narrower Response type drops.
// endsInterrupted reports whether a turn's messages end in a partial reply kept
// from a stream that failed before the model finished.
func endsInterrupted(msgs []types.Message) bool {
	return len(msgs) > 0 && msgs[len(msgs)-1].IsInterrupted()
}

func lastAssistantFinishReason(msgs []types.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == roleAssistant {
			return msgs[i].FinishReason
		}
	}
	return ""
}

// lastAssistantReasoning recovers the final assistant turn's ReasoningTrace
// from the execution's messages, mirroring lastAssistantFinishReason.
//
// The pipeline's Response type is narrower than types.Message and carries no
// reasoning, so a Response built from it alone reports Reasoning as nil on
// every turn — indistinguishable from a model that did not reason at all.
//
// This is the LAST round's reasoning by design: Response means "the final
// response". In a multi-round tool loop the earlier rounds' traces reach a
// recorder as separate message.created events, one per round.
func lastAssistantReasoning(msgs []types.Message) *types.ReasoningTrace {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == roleAssistant {
			return msgs[i].Reasoning
		}
	}
	return nil
}

// buildResponse creates a Response from the pipeline result.
func (c *Conversation) buildResponse(
	ctx context.Context, result *rtpipeline.ExecutionResult, startTime time.Time,
) *Response {
	var assistantMsg *types.Message
	if result.Response != nil {
		assistantMsg = &types.Message{
			Role:     roleAssistant,
			Content:  result.Response.Content,
			Parts:    result.Response.Parts,
			CostInfo: turnCost(result.Messages),
		}
		// The pipeline's Response type is narrower than types.Message and does
		// not carry FinishReason, but ExecutionResult.Messages holds the full
		// assistant message — so recover it from there. Without this a caller
		// cannot distinguish a guardrail-blocked turn (marked
		// types.FinishReasonSafety) from a real model reply, nor see
		// max_output_tokens or refusal.
		assistantMsg.FinishReason = lastAssistantFinishReason(result.Messages)
		// Same recovery for the reasoning trace, and for the same reason: the
		// pipeline Response drops it, so without this the caller cannot read
		// the model's thinking for the turn at all.
		assistantMsg.Reasoning = lastAssistantReasoning(result.Messages)
	}

	resp := &Response{
		message:      assistantMsg,
		duration:     time.Since(startTime),
		turnMessages: turnMessagesOf(result.Messages),
		pendingSteps: waitingSteps(result.Messages),
		deadline:     firstDeadline(result.Messages),
	}

	// Extract tool calls from response if present
	if result.Response != nil && len(result.Response.ToolCalls) > 0 {
		resp.toolCalls = make([]types.MessageToolCall, len(result.Response.ToolCalls))
		for i, tc := range result.Response.ToolCalls {
			resp.toolCalls[i] = types.MessageToolCall{
				ID:   tc.ID,
				Name: tc.Name,
				Args: tc.Args,

				MadeBy: tc.MadeBy,
			}
		}
	}

	// Extract validation results from the assistant message in history
	// The DynamicValidatorMiddleware adds validations to the last assistant message
	for i := len(result.Messages) - 1; i >= 0; i-- {
		if result.Messages[i].Role == roleAssistant && len(result.Messages[i].Validations) > 0 {
			resp.validations = result.Messages[i].Validations
			break
		}
	}

	c.splitSuspendedTools(ctx, resp, result.PendingTools)

	return resp
}

// splitSuspendedTools routes each suspended tool call to the right response
// bucket. A call the OnToolAsync approval gate registered in the pending store
// is a HITL approval hold — surfaced via PendingTools() for ResolveTool/
// RejectTool. Everything else is a client-mode tool awaiting external
// fulfillment — surfaced via ClientTools() for SendToolResult.
func (c *Conversation) splitSuspendedTools(
	ctx context.Context, resp *Response, pending []tools.PendingToolExecution,
) {
	for i := range pending {
		pt := &pending[i]
		if held, ok := c.heldTools(ctx, pt); ok {
			resp.pendingTools = append(resp.pendingTools, held...)
			continue
		}
		resp.clientTools = append(resp.clientTools, buildPendingClientToolFromExecution(pt))
	}
}

// heldTools reports whether a suspended call is an OnToolAsync approval hold, or a call to an
// agent whose own calls are, and the holds as Response.PendingTools reports them.
func (c *Conversation) heldTools(ctx context.Context, pt *tools.PendingToolExecution) ([]PendingTool, bool) {
	if waits := c.heldForAgent(ctx, pt); len(waits) > 0 || toWaitingAgent(pt.PendingInfo) {
		held := make([]PendingTool, len(waits))
		for i, call := range waits {
			held[i] = pendingTool(call)
		}
		return held, true
	}
	held, ok := c.heldApproval(ctx, pt.CallID)
	if !ok {
		return nil, false
	}
	tool := pendingTool(held)
	tool.Member, tool.Step = pt.Member, pt.Step
	return []PendingTool{tool}, true
}

// toWaitingAgent reports whether info is of a call to an agent that waits. With none of the agent's
// calls left to decide, as when the last was decided this moment, Continue goes on with it.
func toWaitingAgent(info *tools.PendingToolInfo) bool {
	return info != nil && info.Reason == reasonAgentWaits
}

// heldForAgent are the calls that the agent a suspended call is to waits for, which keepAgentHold
// has kept. It is empty for any other call.
func (c *Conversation) heldForAgent(
	ctx context.Context, pt *tools.PendingToolExecution,
) []*sdktools.PendingToolCall {
	if hold := agentHoldOf(pt.PendingInfo); hold != nil {
		return hold.calls
	}
	if !toWaitingAgent(pt.PendingInfo) || c.pendingStore == nil {
		return nil
	}
	held, err := c.pendingStore.List(ctx, c.ID()) // a composition's run that paused before
	if err != nil {
		logger.Error("listing the held calls of an agent", "call_id", pt.CallID, "error", err)
	}
	return slices.DeleteFunc(slices.Clone(held), func(call *sdktools.PendingToolCall) bool {
		return call.Agent == nil || call.Agent.Call != pt.CallID
	})
}

// pendingTool is a held call as Response.PendingTools reports it.
func pendingTool(held *sdktools.PendingToolCall) PendingTool {
	tool := PendingTool{
		ID:        held.ID,
		Name:      held.Name,
		Arguments: held.Arguments,
		Reason:    held.Reason,
		Message:   held.Message,
		Step:      held.Step,
		Member:    held.Member,
	}
	if held.Agent != nil {
		tool.Agent, tool.AgentCall = held.Agent.Name, held.Agent.Call
		for of := held.Agent.Held; of != nil && of.Agent != nil; of = of.Agent.Held {
			tool.Agent += "/" + of.Agent.Name
		}
	}
	return tool
}

// heldApproval reports whether callID is a HITL approval hold in the pending
// store. A durable-store error is logged (not swallowed) and treated as
// "not a hold" — the call is still in the store, so conv.PendingTools(ctx)
// surfaces it — rather than silently reclassifying it as a client tool.
func (c *Conversation) heldApproval(ctx context.Context, callID string) (*sdktools.PendingToolCall, bool) {
	if c.pendingStore == nil {
		return nil, false
	}
	held, ok, err := c.pendingStore.Get(ctx, c.ID(), callID)
	if err != nil {
		logger.Warn("pending store lookup failed; suspended tool not classified as HITL hold",
			"call_id", callID, "error", err)
		return nil, false
	}
	return held, ok
}

// getBaseSession returns the active session as BaseSession.
func (c *Conversation) getBaseSession() session.BaseSession {
	if c.mode == UnaryMode {
		return c.unarySession
	}
	return c.duplexSession
}

// newEmitter creates an events.Emitter for this conversation, populating
// the sessionID from the active session. Returns nil if the event bus is not
// configured.
func (c *Conversation) newEmitter(bus events.Bus) *events.Emitter {
	if bus == nil {
		return nil
	}
	sessionID := ""
	if s := c.getBaseSession(); s != nil {
		sessionID = s.ID()
	}
	return events.NewEmitter(bus, "", sessionID, "").WithUserID(c.config.userID)
}

// SendChunk sends a streaming chunk in duplex mode.
// Only available when the conversation was opened with OpenDuplex().
//
// Once the session has ended (Close, the idle timeout, a provider error, the
// provider closing the session) it returns at once: with the error that ended
// the session, as SessionError reports it, else with [ErrSessionClosed].
// SendText, SendFrame, SendVideoChunk and TriggerStart do the same.
func (c *Conversation) SendChunk(ctx context.Context, chunk *providers.StreamChunk) error {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if err := c.requireDuplex("SendChunk()"); err != nil {
		return err
	}

	c.refreshDuplexTools()
	return c.duplexSession.SendChunk(c.withConversationState(ctx), chunk)
}

// SendText sends text in duplex mode.
// Only available when the conversation was opened with OpenDuplex().
//
// The text is the user's turn: it is saved to the state store and recorded
// (WithRecording) as a user message, ahead of the reply. It is not echoed on
// Response().
func (c *Conversation) SendText(ctx context.Context, text string) error {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if err := c.requireDuplex("SendText()"); err != nil {
		return err
	}

	c.refreshDuplexTools()
	return c.duplexSession.SendText(c.withConversationState(ctx), text)
}

// SendFrame sends an image frame in duplex mode for realtime video scenarios.
// Only available when the conversation was opened with OpenDuplex().
//
// Example:
//
//	frame := &session.ImageFrame{
//	    Data:      jpegBytes,
//	    MIMEType:  "image/jpeg",
//	    Timestamp: time.Now(),
//	}
//	conv.SendFrame(ctx, frame)
func (c *Conversation) SendFrame(ctx context.Context, frame *session.ImageFrame) error {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if err := c.requireDuplex("SendFrame()"); err != nil {
		return err
	}

	c.refreshDuplexTools()
	return c.duplexSession.SendFrame(c.withConversationState(ctx), frame)
}

// SendVideoChunk sends a video chunk in duplex mode for encoded video streaming.
// Only available when the conversation was opened with OpenDuplex().
//
// Example:
//
//	chunk := &session.VideoChunk{
//	    Data:       h264Data,
//	    MIMEType:   "video/h264",
//	    IsKeyFrame: true,
//	    Timestamp:  time.Now(),
//	}
//	conv.SendVideoChunk(ctx, chunk)
func (c *Conversation) SendVideoChunk(ctx context.Context, chunk *session.VideoChunk) error {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if err := c.requireDuplex("SendVideoChunk()"); err != nil {
		return err
	}

	c.refreshDuplexTools()
	return c.duplexSession.SendVideoChunk(c.withConversationState(ctx), chunk)
}

// TriggerStart sends a text message to make the model initiate the conversation.
// Use this in ASM mode when you want the model to speak first (e.g., introducing itself).
// Only available when the conversation was opened with OpenDuplex().
//
// Example:
//
//	conv, _ := sdk.OpenDuplex("./assistant.pack.json", "interviewer", ...)
//	// Start processing responses first
//	go processResponses(conv.Response())
//	// Trigger the model to begin
//	conv.TriggerStart(ctx, "Please introduce yourself and begin the interview.")
func (c *Conversation) TriggerStart(ctx context.Context, message string) error {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if err := c.requireDuplex("TriggerStart()"); err != nil {
		return err
	}

	c.refreshDuplexTools()
	return c.duplexSession.SendText(c.withConversationState(ctx), message)
}

// Response returns the response channel for duplex streaming.
// Only available when the conversation was opened with OpenDuplex().
//
// The caller MUST drain the returned channel for the lifetime of the session,
// even when it consumes results by other means (e.g. OnClientTool handlers) and
// discards the streamed content — run a goroutine that ranges over it. The
// pipeline's output stage sends here; an unread channel fills and back-pressures
// the whole pipeline to a halt.
//
// A session whose Response() is never called does not stall: the SDK drops
// output once the buffer fills, logging a one-time warning. Call Response()
// before the session produces output, or early chunks may be dropped.
//
// A chunk with Error set does not end the channel: some errors are reported
// while the session goes on (a realtime tool turn a limit stopped, say), and
// later input is still answered. The channel closes when the session ends,
// after any error that ended it.
func (c *Conversation) Response() (<-chan providers.StreamChunk, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if err := c.requireDuplex("Response()"); err != nil {
		return nil, err
	}

	return c.duplexSession.Response(), nil
}

// Done returns a channel that's closed when the duplex session ends.
// Only available when the conversation was opened with OpenDuplex().
func (c *Conversation) Done() (<-chan struct{}, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if err := c.requireDuplex("Done()"); err != nil {
		return nil, err
	}

	return c.duplexSession.Done(), nil
}

// SessionError returns the error that ended the duplex session (the idle
// timeout, a provider error): nil while the session runs, and nil when it
// ended without one (Close, or the provider closing the session). The error
// is also delivered on Response() before it closes.
// Only available when the conversation was opened with OpenDuplex().
// Note: This is named SessionError to avoid conflict with the Error interface method.
func (c *Conversation) SessionError() error {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if err := c.requireDuplex("SessionError()"); err != nil {
		return err
	}

	return c.duplexSession.Error()
}

// SetVar sets a single template variable.
//
// Variables are substituted into the system prompt template:
//
//	conv.SetVar("customer_name", "Alice")
//	// Template: "You are helping {{customer_name}}"
//	// Becomes: "You are helping Alice"
//
// A unary conversation renders the system prompt on every Send, so a value
// changed between sends changes the next prompt. A duplex conversation
// (OpenDuplex) renders it once, when the first input starts the session, and
// the provider session is created with that render as its system instruction.
// Set duplex variables before the first SendChunk/SendText; a later SetVar is
// stored but never reaches the provider, and the first one is logged at Warn.
func (c *Conversation) SetVar(name, value string) {
	c.mu.RLock()
	closed := c.closed
	c.mu.RUnlock()
	if closed {
		return
	}
	c.getBaseSession().SetVar(name, value)
	c.noteSetVar(name)
}

// SetVars sets multiple template variables at once.
//
//	conv.SetVars(map[string]any{
//	    "customer_name": "Alice",
//	    "customer_tier": "premium",
//	    "max_discount": 20,
//	})
func (c *Conversation) SetVars(vars map[string]any) {
	c.mu.RLock()
	closed := c.closed
	c.mu.RUnlock()
	if closed {
		return
	}
	sess := c.getBaseSession()
	for k, v := range vars {
		sess.SetVar(k, fmt.Sprintf("%v", v))
		c.noteSetVar(k)
	}
}

// SetVarsFromEnv sets variables from environment variables with a given prefix.
//
// Environment variables matching the prefix are added as template variables
// with the prefix stripped and converted to lowercase:
//
//	// If PROMPTKIT_CUSTOMER_NAME=Alice is set:
//	conv.SetVarsFromEnv("PROMPTKIT_")
//	// Sets variable "customer_name" = "Alice"
func (c *Conversation) SetVarsFromEnv(prefix string) {
	c.mu.RLock()
	closed := c.closed
	c.mu.RUnlock()
	if closed {
		return
	}
	// O(N) scan of all env vars is acceptable here — os.Environ() is called
	// infrequently (typically once at startup) and the alternative (os.LookupEnv
	// per variable) would require knowing variable names in advance.
	const envKeyValueParts = 2 // key=value split parts
	for _, env := range os.Environ() {
		parts := strings.SplitN(env, "=", envKeyValueParts)
		if len(parts) != envKeyValueParts {
			continue
		}
		key, value := parts[0], parts[1]
		if strings.HasPrefix(key, prefix) {
			varName := strings.ToLower(strings.TrimPrefix(key, prefix))
			c.getBaseSession().SetVar(varName, value)
			c.noteSetVar(varName)
		}
	}
}

// GetVar returns the current value of a template variable.
// Returns empty string and false if the variable is not set.
func (c *Conversation) GetVar(name string) (string, bool) {
	c.mu.RLock()
	closed := c.closed
	c.mu.RUnlock()
	if closed {
		return "", false
	}
	return c.getBaseSession().GetVar(name)
}

// Messages returns the conversation history.
//
// The returned slice is a copy - modifying it does not affect the conversation.
func (c *Conversation) Messages(ctx context.Context) []types.Message {
	messages, err := c.getBaseSession().Messages(ctx)
	if err != nil {
		return nil
	}

	// Return a copy
	result := make([]types.Message, len(messages))
	copy(result, messages)
	return result
}

// Clear removes all messages from the conversation history.
//
// This keeps the system prompt and variables but removes all user/assistant
// messages. Useful for starting fresh within the same conversation session.
// In duplex mode, this will close the session first if actively streaming.
//
// Clearing a turn held on a client tool or an approval clears the held calls
// with the rest of the history, as [Conversation.ReplaceHistory] with an empty
// history does: answers recorded for the turn are discarded, an answer for
// one of its calls (SendToolResult, ResolveTool, ...) is refused with
// [ErrToolCallNotAwaited], and Resume and Continue have no turn to resume.
//
// It waits for a running turn to end, so it must not be called from inside
// one of the conversation's own turns (a tool handler of the conversation).
func (c *Conversation) Clear() error {
	// TODO: Clear should accept a context parameter in a future API revision
	// instead of using context.Background().
	ctx := context.Background()

	release, err := c.turn.acquire(ctx, c)
	if err != nil {
		return err
	}
	defer release()

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return ErrConversationClosed
	}

	// For duplex mode, close the session first
	if c.mode == DuplexMode && c.duplexSession != nil {
		_ = c.duplexSession.Close()
	}

	if err := c.getBaseSession().Clear(ctx); err != nil {
		return err
	}
	c.historyCleared.Store(true)
	c.discardAbandonedResolutions()
	return nil
}

// forkObservers gives fork its session hooks, continuing c's turn count, and
// its eval middleware: the pack's evals judge the fork's turns as they judge
// the parent's.
func (c *Conversation) forkObservers(fork *Conversation) {
	fork.sessionHooks = newSessionHookDispatcher(fork.hookRegistry, fork.sessionInfo)
	fork.sessionHooks.continueFrom(c.sessionHooks)
	if c.config != nil {
		fork.sessionHooks.caller = c.config.caller
	}
	fork.evalMW = newEvalMiddleware(fork)
}

// Fork creates a copy of the current conversation state.
//
// Use this to explore alternative conversation branches:
//
//	conv.Send(ctx, "I want to plan a trip")
//	conv.Send(ctx, "What cities should I visit?")
//
//	// Fork to explore different paths
//	branch, err := conv.Fork()
//
//	conv.Send(ctx, "Tell me about Tokyo")     // Original path
//	branch.Send(ctx, "Tell me about Kyoto")   // Branch path
//
// The fork gets a copy of the message history and variables, its own session
// ID (the original's with a "-fork" suffix), tool registry, pending tool calls,
// active skills and memory scope. Over a host registry (WithToolRegistry) the
// fork's tool registry is a child of the host's, as the original's is, so a
// tool the host registers later reaches the fork too. Handlers registered with OnTool, OnToolCtx,
// OnToolHTTP, OnToolExecutor, OnToolAsync and the client tool handlers are
// copied, and the fork acts for the same caller (WithCaller). The fork shares the original's
// providers, MCP servers, capabilities, hooks and event bus, and the event bus stays open
// until the original and every fork have closed. So do the MCP servers, the capabilities, the providers and the
// state store the options built: the last of the original and its forks to
// close closes them. The fork's session hooks
// report its own ID as the SessionEvent's ConversationID, as its events and
// state store do, and number its turns after the ones it copied: the fork's
// first completed turn of a two-turn conversation is TurnIndex 3.
//
// The fork starts with the original's active skills. A fork of a workflow
// state's conversation runs its own copy of the workflow, from the state and
// context the workflow is in: a transition the fork's model makes moves the
// fork only, and the workflow moving does not move the fork.
func (c *Conversation) Fork() (*Conversation, error) {
	return c.fork("", true)
}

// anew returns a conversation like c, with its tools, handlers and providers, that has the ID id
// and what the state store has under it: nothing, for a new one. c must be a unary one.
func (c *Conversation) anew(id string) (*Conversation, error) {
	own, err := c.fork(id, false)
	if err != nil {
		return nil, err
	}
	// It counts its own turns. A hook may use c, which fork has let go of.
	own.sessionHooks.SessionStart(context.Background())
	return own, nil
}

// fork is Fork, for a fork named id, or after c when it is empty. Without history the fork
// starts with what the state store has under id.
func (c *Conversation) fork(id string, history bool) (*Conversation, error) {
	// Need write lock because buildPipelineWithParams mutates shared tool registry
	c.mu.Lock()
	defer c.mu.Unlock()

	// A closed conversation has closed its providers and released its event
	// bus, so a fork of it could neither run a turn nor publish an event.
	if c.closed {
		return nil, ErrConversationClosed
	}

	c.handlersMu.RLock()
	// Copy handlers, context-aware handlers (OnToolCtx, OnToolHTTP,
	// OnToolExecutor) and call handlers (OnToolExecutor with a CallExecutor).
	handlers := copyHandlerMap(c.handlers)
	ctxHandlers := copyHandlerMap(c.ctxHandlers)
	callHandlers := copyHandlerMap(c.callHandlers)
	asyncCallHandlers := copyHandlerMap(c.asyncCallHandlers)
	c.handlersMu.RUnlock()

	c.asyncHandlersMu.RLock()
	// Copy async handlers
	asyncHandlers := make(map[string]sdktools.AsyncToolCheck, len(c.asyncHandlers))
	for k, v := range c.asyncHandlers {
		asyncHandlers[k] = v
	}
	approvalExecs := copyHandlerMap(c.approvalExecs)
	c.asyncHandlersMu.RUnlock()

	// Copy client handlers
	clientHandlers := c.clientHandlersSnapshot()

	// Create fork with new ID
	sess := c.getBaseSession()
	forkID := cmp.Or(id, sess.ID()+"-fork")

	// Build a new pipeline for the fork
	// The fork's pipeline must load and save history in the store the session
	// forks into, the private memory store included: a pipeline without one
	// sends the fork's turns with no history and records none of them.
	store := c.sessionStore
	if store == nil && c.config != nil {
		store = c.config.stateStore
	}

	ctx := context.Background()

	// The fork's registry is the runtime's copy of the parent's descriptors:
	// full copies, so a change in the fork does not reach the parent's. Over a
	// host registry (WithToolRegistry) it is a new child of the host's, as
	// Open makes, so a tool the host registers later reaches the fork too,
	// and what the fork registers for itself stays its own. The parent's
	// executors are adopted after the fork's build registers its own.
	forkRegistry := c.forkRegistry()

	// Create the forked conversation
	forkPendingStore, forkOwnsPending := newPendingStore(c.config)
	fork := &Conversation{
		pack:           c.pack,
		prompt:         c.prompt,
		promptName:     c.promptName,
		promptRegistry: c.promptRegistry,
		toolRegistry:   forkRegistry,
		// A fork gets its own holder: workflow state is not shared across forks.
		workflowResolver:  &workflowResolverHolder{},
		config:            c.config,
		provider:          c.provider, // the prompt's RFC 0017 provider, not the agent
		mode:              c.mode,
		handlers:          handlers,
		ctxHandlers:       ctxHandlers,
		callHandlers:      callHandlers,
		asyncCallHandlers: asyncCallHandlers,
		clientHandlers:    clientHandlers,
		asyncHandlers:     asyncHandlers,
		approvalExecs:     approvalExecs,
		pendingStore:      forkPendingStore,
		ownsPendingStore:  forkOwnsPending,
		resolvedStore:     sdktools.NewResolvedStore(),
		mcpRegistry:       c.mcpRegistry, // Share MCP registry
		mcpTools:          c.mcpTools,
		hookRegistry:      c.hookRegistry, // Share hook registry
		// Capabilities are shared -- their executors hold no conversation
		// state -- but the fork must carry them, or nothing registers an
		// executor into forkRegistry and its skill and memory tools resolve to
		// descriptors with no executor behind them (#2011).
		capabilities:      c.capabilities,
		sessionStore:      store,
		streamingTools:    c.streamingTools,
		streamingToolDefs: c.streamingToolDefs,
	}
	fork.forkID = forkID
	c.forkObservers(fork)
	c.copyTurnTools(fork)
	fork.setTurnVars(c.turnVarsSnapshot())
	// A fork gets its own active skills and memory scope: what it activates
	// must not reach the conversation it was forked from, and vice versa. Its
	// skills start as the parent's are now, so its toolset is computed from
	// the same state.
	fork.initConversationState()
	if c.skillSet != nil {
		fork.skillSet = c.skillSet.Clone()
	}

	// Build the fork's pipeline from the FORK, not the parent. Building it from
	// the parent wired the fork's tool execution to the parent's registry and
	// the parent's capability executors, which made forkRegistry decorative --
	// a fork's skill activation landed in the parent.
	pipeline, err := fork.buildPipelineWithParams(store, forkID, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("fork: failed to build pipeline: %w", err)
	}
	// Carry over the executors the host registered, for tools whose Mode names
	// one: after the build, so the fork's own (local, client, MCP) keep their
	// place. The fork's toolset is then computed from the copied state: the
	// workflow state the parent runs, its skills, and those executors.
	fork.adoptParentExecutors(c.toolRegistry)
	// The fork's build listed the MCP servers again. A server it could not
	// list keeps the tools the parent has, not none (#3015).
	fork.inheritMCPSnapshot(c)
	if wf := c.workflowToolsSnapshot(); wf != nil {
		fork.forkWorkflow(wf)
	}
	fork.refreshTools()

	// Fork the session based on current mode
	switch c.mode {
	case UnaryMode:
		forkSession, err := c.forkUnary(ctx, forkID, pipeline, history)
		if err != nil {
			return nil, fmt.Errorf("fork: failed to fork unary session: %w", err)
		}
		fork.unarySession = forkSession

	case DuplexMode:
		// For duplex mode, create pipeline builder for the fork
		// Returns *stage.StreamPipeline directly for duplex sessions
		pipelineBuilder := func(
			ctx context.Context,
			provider providers.Provider,
			streamProvider providers.StreamInputSupport,
			streamConfig *providers.StreamingInputConfig,
			convID string,
			stateStore statestore.Store,
		) (*stage.StreamPipeline, error) {
			return fork.buildStreamPipelineWithParams(stateStore, convID, streamProvider, streamConfig)
		}

		// Read before the transcript is copied, so the copy has at least the turns counted.
		turns, counted := c.turnReports.countedSoFar(c.sessionHooks)
		forkSession, err := c.duplexSession.ForkSession(ctx, forkID, pipelineBuilder)
		if err != nil {
			return nil, fmt.Errorf("fork: failed to fork duplex session: %w", err)
		}
		fork.duplexSession = forkSession
		fork.sessionHooks.continueAt(turns, fork.Messages(ctx), counted)
	}

	// The fork's events carry its own ID: they belong to the fork, and to the
	// parent and what it was forked from, whose listeners receive them.
	fork.eventScope = c.eventScope.fork(fork.ID())

	c.shareWith(fork)
	return fork, nil
}

// shareWith has fork hold on to what it shares with c: the last of them to close closes it.
func (c *Conversation) shareWith(fork *Conversation) {
	fork.ownAgents = c.ownAgents.acquire()
	if c.shared != nil {
		c.shared.acquire()
		fork.shared = c.shared
	}

	// The fork runs on the parent's providers and stores, so it holds them
	// too: the last of them to close closes them.
	if c.owned.acquire() {
		fork.owned = c.owned
	}

	// The fork publishes to the parent's bus, so it holds a reference too:
	// the bus closes when the last of them closes. Taken last, so a fork that
	// failed to build never holds one.
	if c.busRef != nil && c.busRef.acquire() {
		fork.busRef = c.busRef
	}
}

// startOTelSession registers (or re-registers) the caller's context with the
// OTel event listener so that pipeline spans are parented under the caller's span.
func (c *Conversation) startOTelSession(ctx context.Context) {
	if c.config != nil && c.config.otelListener != nil {
		var agent telemetry.AgentInfo
		if c.pack != nil {
			agent.Name = c.pack.Name
			agent.ID = c.pack.ID
		}
		c.config.otelListener.StartSession(ctx, c.ID(), agent)
	}
}

// Close ends the conversation's session and releases its resources. It runs
// the pack's on_session_complete (and sample_sessions) evals, and not its
// on_conversation_complete evals: closing ends a session, and a closed
// conversation can be resumed. A host that suspends a conversation (for
// example, while a held tool call waits for a human's approval) closes it
// at each suspension, and calls [Conversation.Complete] instead of Close
// once the conversation is finished.
//
// After Close is called, Send and Stream will return [ErrConversationClosed].
// It's safe to call Close multiple times.
//
// On a duplex session Close drains: it ends the session's input, lets the
// turn in flight finish and be saved, then closes. It waits at most
// [session.DefaultDrainTimeout] for the pipeline to take the end of input,
// then at most a short playout grace for it to finish, and cancels what is
// still running after that. A Response() channel left unread does not hold
// it: while Close runs, a chunk that finds Response() full is dropped. A
// turn still in the pipeline when the grace ends is canceled and its
// response dropped (on the streaming ingestion path, turns are processed
// after the last chunk is queued), so wait for the responses you expect
// before closing. To stop a voice session at once, cancel the context passed
// to [Conversation.Start].
//
// Close closes the providers in the conversation's pool (WithProvider's
// included) and what its options built: the TTS, STT, embedding, rerank and
// inference providers, a runtime config's sandboxes, and the state store a
// runtime config built (its redis client, for one). A state store passed with
// [WithStateStore] is the caller's and stays open. A fork shares them, so they
// are closed once, by the last of this conversation and its forks to close.
// The states of a workflow close their own; the workflow closes the state
// store its runtime config built when it ends.
//
// An event bus the SDK created is closed last, once this conversation and
// any forks of it are all closed. Before closing it, Close waits up to one
// second for pipeline executions still in flight, so the events
// a turn publishes after it returns (pipeline.completed among them) reach the
// bus's subscribers. A bus supplied via [WithEventBus] is left open for the
// caller to close.
func (c *Conversation) Close() error {
	_, err := c.end(false)
	return err
}

// Complete ends the conversation: it runs the pack's on_session_complete
// evals and then its on_conversation_complete evals, over the whole
// transcript, and closes the conversation as [Conversation.Close] does.
//
// The SDK cannot tell a finished conversation from a suspended one, so
// finishing is the host's call. A conversation that pauses for human
// approval is closed (not completed) at each pause and resumed when the
// decision arrives; when the interaction is over, the host calls Complete
// once, and the conversation evals score it once.
//
// Complete on a conversation that is already closed or completed runs no
// evals and returns [ErrConversationClosed]: the session evals ran on the
// earlier close. To complete a conversation that was suspended, resume it
// and call Complete on the resumed conversation.
func (c *Conversation) Complete() error {
	first, err := c.end(true)
	if !first {
		return ErrConversationClosed
	}
	return err
}

// end closes the conversation, running its conversation evals as well when
// complete is set. Reports whether this call closed it.
func (c *Conversation) end(complete bool) (bool, error) {
	if complete && c.completesAgents {
		c.ownAgents.completes()
	}
	busRef, convID, first, err := c.closeLocked(complete)
	if !first {
		return false, err
	}
	// Answers prepared for a turn that will never resume give back what they
	// hold: their rate admissions and their workflow tool-call slots, which
	// the workflow's machine outlives this conversation with.
	c.closeSettled()
	// Outside c.mu: both steps wait on work that may call back into the
	// conversation (a pipeline stage, or a subscriber draining the bus).
	c.awaitPipelines()
	if executor := c.agentExecutor(); executor != nil {
		executor.waiting.forgetCaller(convID)
	}
	c.closeAudioMonitor()
	c.endTrace(convID, busRef != nil && busRef.release())
	return true, err
}

// endTrace ends the conversation's OTel session span. It is the last step of a close:
// the evals that ran in it, and their judges' calls, are in the trace and its cost once
// the bus has delivered their events. When letGo is set the conversation was the last on
// its bus, and the listener is waited for, up to pipelineFlushTimeout; a fork that is
// still open keeps the listener, and an event still on its way may then come too late.
func (c *Conversation) endTrace(convID string, letGo bool) {
	if c.config == nil || c.config.otelListener == nil {
		return
	}
	if letGo && c.config.otelDone != nil {
		select {
		case <-c.config.otelDone:
		case <-time.After(pipelineFlushTimeout):
		}
	}
	c.config.otelListener.EndSession(convID)
}

// takeBusRef hands over this conversation's event bus reference, leaving it
// without one. The caller releases it, outside c.mu, since closing the bus
// drains it through subscribers. Caller must hold c.mu: Fork reads busRef
// under it to take its own reference.
func (c *Conversation) takeBusRef() *sharedEventBus {
	ref := c.busRef
	c.busRef = nil
	return ref
}

// failOpen is how Open and its variants fail once the conversation holds an
// event bus reference: the caller never receives the conversation, so Close
// never runs, and without this a failed Open leaked the bus's workers (started
// as soon as anything subscribed). No pipeline has executed yet, so there is
// nothing to wait for.
// releaseOpenResources releases what an Open that is being refused created
// for this conversation: its capabilities, MCP connections, server executor
// and its own pending store. It leaves the provider pool alone — those
// providers may be the caller's, shared with other conversations — and runs no
// session hooks, since no session started.
func (c *Conversation) releaseOpenResources() {
	for _, cap := range c.capabilities {
		if err := cap.Close(); err != nil {
			logger.Warn("closing capability of a refused open", "capability", cap.Name(), "error", err)
		}
	}
	if c.mcpTools != nil {
		c.mcpTools.untrack(c)
		c.mcpTools.close()
	}
	if c.mcpRegistry != nil {
		_ = c.mcpRegistry.Close()
	}
	if c.serverExecutor != nil {
		_ = c.serverExecutor.Close()
	}
	if c.ownsPendingStore {
		if closer, ok := c.pendingStore.(sdktools.Closer); ok {
			_ = closer.Close()
		}
	}
	c.releaseOwned.Do(func() { _ = c.owned.releaseRefused() })
}

func (c *Conversation) failOpen(err error) (*Conversation, error) {
	c.mu.Lock()
	c.closed = true
	busRef := c.takeBusRef()
	c.mu.Unlock()
	c.releaseOpenResources()
	if busRef != nil {
		busRef.release()
	}
	return nil, err
}

// pipelineFlushTimeout bounds how long Close waits for in-flight pipeline
// executions. A turn that has returned publishes its remaining events within
// microseconds; a turn abandoned mid-flight is not waited for beyond this,
// and the events it publishes afterwards are dropped.
const pipelineFlushTimeout = time.Second

// awaitPipelines shuts down the conversation's pipelines, waiting for their
// in-flight executions to finish publishing events.
func (c *Conversation) awaitPipelines() {
	c.pipelinesMu.Lock()
	pipelines := c.pipelines
	c.pipelinesMu.Unlock()

	shutdownPipelines(pipelines, pipelineFlushTimeout)
}

// pipelineShutdowner is the part of a pipeline Close needs.
type pipelineShutdowner interface {
	Shutdown(ctx context.Context) error
}

// shutdownPipelines shuts every pipeline down at once, so each gets the whole
// timeout for its in-flight executions rather than what an earlier one left,
// and the total wait is still one timeout however many there are.
func shutdownPipelines[P pipelineShutdowner](pipelines []P, timeout time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var wg sync.WaitGroup
	for _, p := range pipelines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := p.Shutdown(ctx); err != nil {
				logger.Warn("conversation closed with a pipeline execution still running; "+
					"events it publishes from now on are dropped", "error", err)
			}
		}()
	}
	wg.Wait()
}

// closeLocked releases everything Close releases except the pipelines and
// the event bus, which Close handles after releasing c.mu; it hands over the
// bus reference for that, and the ID of the session that ended, empty when none
// had started. Reports whether this call closed the conversation (false when it
// was already closed). complete also runs the conversation
// evals (Complete rather than Close).
//
// The session and conversation evals run between two critical sections, with
// c.mu released: a slow judge must not block every other call on the
// Conversation, and those calls see it closed and return at once. Resources
// are released only after the evals finish, since a judge may use the
// conversation's providers.
func (c *Conversation) closeLocked(complete bool) (busRef *sharedEventBus, convID string, first bool, err error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, "", false, nil
	}
	c.closed = true
	if (c.mode == UnaryMode && c.unarySession != nil) || (c.mode == DuplexMode && c.duplexSession != nil) {
		convID = c.ID()
	}
	evalMW := c.evalMW
	c.mu.Unlock()

	// A duplex session is drained before the evals and the session-end hooks
	// run, so the replies it still holds (a reply still playing) reach the
	// transcript they score, and the turns they complete are reported (their
	// OnSessionUpdate hooks and turn evals) before the session ends. Neither
	// wait holds c.mu: a session hook may call back into the conversation,
	// which sees it closed.
	drainErr := c.drainDuplexSession()
	c.turnReports.await()

	c.mu.Lock()
	c.finishSession()
	c.mu.Unlock()

	runCloseEvals(evalMW, complete)
	agentsErr := c.ownAgents.release() // their evals run too

	c.mu.Lock()
	defer c.mu.Unlock()
	// Collect all errors and always execute all cleanup steps.
	errs := drainErr
	if agentsErr != nil {
		errs = append(errs, agentsErr)
	}
	errs = append(errs, c.releaseResources()...)

	// State is automatically persisted by the StateStore middleware in the pipeline
	// No explicit save needed here

	logger.Info("conversation closed", "id", convID)
	return c.takeBusRef(), convID, true, errors.Join(errs...)
}

// finishSession ends the conversation's session for its observers: it
// deregisters from the shutdown manager and runs session-end hooks. Its OTel
// session span ends later (endTrace). Caller must hold c.mu.
func (c *Conversation) finishSession() {
	// Deregister from shutdown manager if configured
	c.deregisterFromShutdownManager()

	// Run session end hooks before cleanup
	c.sessionHooks.SessionEnd(context.Background())
}

// runCloseEvals waits for any in-flight turn evals, then dispatches the
// session-complete evals, and the conversation-complete evals when complete
// is set: Close ends a session, Complete ends the conversation. Finally it
// closes the middleware to cancel its context and release resources.
// Nil-safe. Caller must not hold c.mu: the evals may call a model.
func runCloseEvals(evalMW *evalMiddleware, complete bool) {
	if evalMW == nil {
		return
	}
	// No turn eval starts from here on: a duplex session reports its turns
	// from its pipeline's goroutine.
	evalMW.stopDispatch()
	evalMW.wait()
	evalMW.dispatchSessionEvals(context.Background())
	if complete {
		evalMW.dispatchConversationEvals(context.Background())
	}
	evalMW.close()
}

// drainDuplexSession drains the duplex session, if any (graceful shutdown
// bounded by session.DefaultDrainTimeout), returning its error. Draining a
// session already drained or closed is a no-op. Close calls it without c.mu,
// once the conversation is marked closed.
func (c *Conversation) drainDuplexSession() []error {
	if c.mode != DuplexMode || c.duplexSession == nil {
		return nil
	}
	drainCtx, drainCancel := context.WithTimeout(context.Background(), session.DefaultDrainTimeout)
	defer drainCancel()
	var errs []error
	if err := c.duplexSession.Drain(drainCtx); err != nil {
		errs = append(errs, fmt.Errorf("failed to drain duplex session: %w", err))
	}
	// Drain can return with the pipeline still winding down (its playout
	// grace, or a timeout); wait for it, bounded, so the turns it still
	// reports are reported before the session ends.
	c.awaitDuplexDone()
	return errs
}

// awaitDuplexDone waits, at most duplexStopTimeout, for the duplex session's
// pipeline to end.
func (c *Conversation) awaitDuplexDone() {
	timer := time.NewTimer(duplexStopTimeout)
	defer timer.Stop()
	select {
	case <-c.duplexSession.Done():
	case <-timer.C:
		logger.Warn("duplex session did not end after Close; not waiting for it", "timeout", duplexStopTimeout)
	}
}

// stopDuplexSession stops the duplex session, if any, at once, and waits for
// its pipeline to wind down: a model or TTS call in flight is canceled,
// queued audio is dropped, and a reply still held for playout is released,
// with what was heard, into the transcript before Done closes. The wait is
// bounded by the session's own teardown timeout. Stopping a session already
// stopped is a no-op. Start uses it when its context is canceled, without
// c.mu: the session and its Done are safe to use concurrently.
func (c *Conversation) stopDuplexSession() []error {
	if c.mode != DuplexMode || c.duplexSession == nil {
		return nil
	}
	if err := c.duplexSession.Close(); err != nil {
		return []error{fmt.Errorf("failed to close duplex session: %w", err)}
	}
	c.awaitDuplexDone()
	return nil
}

// duplexStopTimeout is a backstop on stopDuplexSession's wait, above the
// session's own teardown bound, for a session that never reports Done.
const duplexStopTimeout = 2 * time.Second

// duplexTurnReportTimeout bounds how long Close waits for a duplex session to
// finish reporting its last turns (their OnSessionUpdate hooks and turn evals)
// once its pipeline has stopped. A var so tests need not wait it out.
var duplexTurnReportTimeout = 5 * time.Second

// releaseResources closes everything the conversation holds except the event
// bus, attempting every step and returning the errors. Caller must hold c.mu.
func (c *Conversation) releaseResources() []error {
	errs := c.drainDuplexSession() // drained already on close; a no-op then

	if c.mcpTools != nil {
		c.mcpTools.untrack(c)
	}
	if c.shared.release() {
		errs = append(errs, c.closeShared()...)
	}
	return append(errs, c.closeOwnedServices()...)
}

// closeShared closes what the conversation shares with its forks, returning the errors.
// Caller must hold c.mu.
func (c *Conversation) closeShared() []error {
	var errs []error

	// Close capabilities
	for _, cap := range c.capabilities {
		if c.config != nil && c.config.borrows && slices.Contains(c.config.capabilities, cap) {
			continue // the host's, which it has given to another conversation too
		}
		logger.Debug("closing capability", "capability", cap.Name())
		if err := cap.Close(); err != nil {
			errs = append(errs, fmt.Errorf("failed to close capability %q: %w", cap.Name(), err))
		}
	}

	if c.mcpTools != nil {
		c.mcpTools.close()
	}

	// Close MCP registry if present
	if c.mcpRegistry != nil {
		if err := c.mcpRegistry.Close(); err != nil {
			errs = append(errs, fmt.Errorf("failed to close MCP registry: %w", err))
		}
	}
	return errs
}

// closeOwnedServices closes the provider pool, the server executor and an
// SDK-created pending store, returning the errors. Caller must hold c.mu.
func (c *Conversation) closeOwnedServices() []error {
	var errs []error

	// Release the provider pool — every provider registered via WithProvider,
	// WithAutoSummarize, etc. — and what the options built: the last of the
	// conversation and its forks to close closes them.
	if err := c.releaseOwnedResources(); err != nil {
		errs = append(errs, err)
	}

	// Close server executor (terminates long-running subprocesses)
	if c.serverExecutor != nil {
		if err := c.serverExecutor.Close(); err != nil {
			errs = append(errs, fmt.Errorf("failed to close server executor: %w", err))
		}
	}

	// Stop the pending store cleanup goroutine — but only for a store the SDK
	// created. A store injected via WithPendingStore is owned by the caller
	// (it may be shared across conversations), so we must not close it.
	if c.ownsPendingStore {
		if closer, ok := c.pendingStore.(sdktools.Closer); ok {
			_ = closer.Close()
		}
	}

	return errs
}

// releaseOwnedResources releases the conversation's hold on its owned
// resources, once.
func (c *Conversation) releaseOwnedResources() error {
	var err error
	c.releaseOwned.Do(func() { err = c.owned.release() })
	return err
}

// deregisterFromShutdownManager removes the conversation from its shutdown
// manager, if one is configured. Must be called while c.mu is held.
func (c *Conversation) deregisterFromShutdownManager() {
	if c.config == nil || c.config.shutdownManager == nil {
		return
	}
	if (c.mode == UnaryMode && c.unarySession != nil) || (c.mode == DuplexMode && c.duplexSession != nil) {
		c.config.shutdownManager.Deregister(c.ID())
	}
}

// ID returns the conversation's unique identifier.
func (c *Conversation) ID() string {
	return c.getBaseSession().ID()
}

// EventBus returns the conversation's event bus for observability.
//
// Use this to subscribe to runtime events like tool calls, validations,
// and provider requests:
//
//	conv.EventBus().Subscribe(events.EventToolCallStarted, func(e *events.Event) {
//	    log.Printf("Tool call: %s", e.Data.(*events.ToolCallStartedData).ToolName)
//	})
//
// For convenience methods, see the [hooks] package.
func (c *Conversation) EventBus() events.Bus {
	return c.config.eventBus
}

// OwnsEvent reports whether e belongs to this conversation. On a bus supplied
// with [WithEventBus], which other conversations may share, that is an event
// this conversation or a fork of it published, by the event's ConversationID
// (its SessionID when it carries none); an event that names neither is
// attributed to no conversation and is reported as owned. On the bus the SDK
// created for the conversation, every event is its own, the host's included.
// The [hooks] helpers and the AG-UI adapter deliver only the events this
// reports.
func (c *Conversation) OwnsEvent(e *events.Event) bool {
	return c.eventScope.holds(e)
}

// OwnSubscription ties a subscription on [Conversation.EventBus] to this
// conversation: unsubscribe runs when the conversation, and every fork sharing
// its bus, has closed. On a closed conversation it runs at once.
//
// The [hooks] helpers call it, so their handlers stop with the conversation
// even on a bus supplied with [WithEventBus], which outlives it.
func (c *Conversation) OwnSubscription(unsubscribe func()) {
	c.mu.RLock()
	ref := c.busRef
	c.mu.RUnlock()
	if ref == nil {
		unsubscribe()
		return
	}
	ref.own(unsubscribe)
}

// sessionInfo returns the dynamic session state needed by the sessionHookDispatcher
// to build hooks.SessionEvent payloads. It is used as a sessionInfoFunc callback.
func (c *Conversation) sessionInfo() (sessionID, conversationID string, messages []types.Message) {
	// Safely access session IDs
	if c.unarySession != nil || c.duplexSession != nil {
		sessionID = c.ID()
		messages = c.Messages(context.Background())
	}
	switch {
	case c.forkID != "":
		conversationID = c.forkID
	case c.config != nil:
		conversationID = c.config.conversationID
	}
	return sessionID, conversationID, messages
}

// buildVideoStreamConfig converts SDK VideoStreamConfig to stage.FrameRateLimitConfig.
func (c *Conversation) buildVideoStreamConfig() *stage.FrameRateLimitConfig {
	if c.config.videoStreamConfig == nil {
		return nil
	}
	cfg := stage.DefaultFrameRateLimitConfig()
	if c.config.videoStreamConfig.TargetFPS > 0 {
		cfg.TargetFPS = c.config.videoStreamConfig.TargetFPS
	}
	return &cfg
}

// buildVideoFrameResize converts the resize fields of the SDK VideoStreamConfig
// to a stage.ImageResizeStageConfig. It returns nil — no resize stage — unless
// EnableResize is set and MaxWidth or MaxHeight bounds the frame, so a config
// without dimensions (DefaultVideoStreamConfig) passes frames through untouched.
func (c *Conversation) buildVideoFrameResize() *stage.ImageResizeStageConfig {
	vc := c.config.videoStreamConfig
	if vc == nil || !vc.EnableResize || (vc.MaxWidth <= 0 && vc.MaxHeight <= 0) {
		return nil
	}
	cfg := stage.DefaultImageResizeStageConfig()
	cfg.MaxWidth = max(vc.MaxWidth, 0)
	cfg.MaxHeight = max(vc.MaxHeight, 0)
	if vc.Quality > 0 {
		cfg.Quality = min(vc.Quality, maxVideoStreamQuality)
	}
	return &cfg
}

// buildRelevanceConfig converts SDK RelevanceConfig to stage.RelevanceConfig.
func (c *Conversation) buildRelevanceConfig() *stage.RelevanceConfig {
	if c.config.relevanceConfig == nil {
		return nil
	}

	cfg := c.config.relevanceConfig
	stageConfig := &stage.RelevanceConfig{
		EmbeddingProvider:    cfg.EmbeddingProvider,
		MinRecentMessages:    cfg.MinRecentMessages,
		AlwaysKeepSystemRole: cfg.AlwaysKeepSystemRole,
		SimilarityThreshold:  cfg.SimilarityThreshold,
		LastNCount:           cfg.LastNCount,
		CustomQuery:          cfg.CustomQuery,
		CacheEmbeddings:      cfg.CacheEmbeddings,
	}

	// Convert query source string to type
	switch cfg.QuerySource {
	case "last_user", "":
		stageConfig.QuerySource = stage.QuerySourceLastUser
	case "last_n":
		stageConfig.QuerySource = stage.QuerySourceLastN
	case "custom":
		stageConfig.QuerySource = stage.QuerySourceCustom
	default:
		stageConfig.QuerySource = stage.QuerySourceLastUser
	}

	// Set defaults if not specified
	if stageConfig.MinRecentMessages == 0 {
		stageConfig.MinRecentMessages = 3
	}

	return stageConfig
}

// promptDeclarations copies each of the pack's prompt declarations, keyed by
// prompt task, for provider hooks (RFC 0016). Copies, so a hook cannot change
// the loaded pack through them.
func promptDeclarations(p *pack.Pack) map[string]*packspec.Prompt {
	if p == nil || len(p.Prompts) == 0 {
		return nil
	}
	out := make(map[string]*packspec.Prompt, len(p.Prompts))
	for task, pr := range p.Prompts {
		out[task] = packspec.Clone(pr)
	}
	return out
}

// forkRegistry returns the registry a fork of c runs on. Over a host registry
// (WithToolRegistry) it is a new conversation registry of the host's, as Open
// makes (conversationRegistry): the host link is kept, the pack's descriptors
// are fresh copies, and the fork's own executors are its own. Otherwise it is
// a full copy of c's descriptors (Registry.DetachedCopy).
func (c *Conversation) forkRegistry() *tools.Registry {
	if c.config == nil || c.config.toolRegistry == nil || c.pack == nil {
		return c.toolRegistry.DetachedCopy()
	}
	return conversationRegistry(c.config, pack.ToToolRepository(c.pack))
}

// copyHandlerMap returns a copy of m that is never nil, so the copy can be
// registered into.
func copyHandlerMap[V any](m map[string]V) map[string]V {
	out := make(map[string]V, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
