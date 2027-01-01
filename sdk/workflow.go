package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/PromptKit/runtime/v2/workflow"
	"github.com/AltairaLabs/PromptKit/sdk/v2/internal/pack"
)

// Persisted-state keys for split workflow context storage.
//
// `workflowCurrentKey` lives in the conversation's user metadata hash and
// holds the small struct (current_state, visit_counts, artifacts, etc.).
// History and ArtifactHistory live in their own append-only lists keyed
// by `workflowHistoryListName` and `workflowArtifactListName`. Splitting
// keeps per-transition write cost O(1 new entry) instead of O(full
// History) every time. See plans/2026-04-28-workflow-context-incremental-history.md.
const (
	workflowCurrentKey       = "workflow.current"
	workflowHistoryListName  = "workflow.history"
	workflowArtifactListName = "workflow.artifact_history"
	// workflowContextVar is the template variable name that carries the
	// previous state's conversation summary into the new state's prompt.
	workflowContextVar = "workflow_context"

	// orchestrationComposition is the string value of orchestration: composition in pack
	// workflow states. Kept as a local constant to avoid importing runtime/workflow into
	// this package just for the constant (runtime → sdk import is forbidden).
	orchestrationComposition = "composition"
)

// WorkflowConversation manages a stateful workflow that transitions between
// different prompts in a pack based on events.
//
// Each state in the workflow maps to a prompt_task in the pack. When a
// transition occurs, the current conversation is closed and a new one is
// opened for the target state's prompt.
//
// Basic usage:
//
//	wc, err := sdk.OpenWorkflow("./support.pack.json")
//	if err != nil {
//	    log.Fatal(err)
//	}
//	defer wc.Close()
//
//	resp, _ := wc.Send(ctx, "I need help with billing")
//	fmt.Println(resp.Text())
//
//	newState, _ := wc.Transition("Escalate")
//	fmt.Println("Moved to:", newState)
type WorkflowConversation struct {
	mu           sync.RWMutex
	machine      *workflow.StateMachine
	workflowSpec *workflow.Spec
	packPath     string
	sdkPack      *pack.Pack
	activeConv   *Conversation
	// activeStateName is the workflow state name for which activeConv was
	// opened. It is set by openConvForCurrentState so reconcileActiveConv can
	// detect drift on composition states whose prompt_task is "".
	activeStateName string
	// suspendedTurn is set when the last Send ended suspended on client tools
	// or approval holds, leaving any transition it made pending.
	suspendedTurn bool
	opts          []Option
	emitter       *events.Emitter
	stateStore    statestore.Store
	// stateStoreCloser closes stateStore when a runtime config built it: the
	// workflow's states run on it without owning it, and the workflow closes
	// it when it ends. Nil for a store the host passed (WithStateStore).
	stateStoreCloser    io.Closer
	workflowID          string
	ownAgents           *packAgents // those opened for it (WithLocalAgents), or nil
	startState          string      // that it was opened at, or empty for the workflow's entry
	contextCarryForward bool
	workflowCap         *WorkflowCapability
	transExec           *workflow.TransitionExecutor
	artifactExec        *workflow.ArtifactExecutor
	// historyAppended is the length of machine.Context().History at the
	// last persistWorkflowContext call. Used to compute the per-transition
	// delta — only the new tail is RPUSH'd to the workflow.history list.
	historyAppended int
	// artifactHistoryAppended is the analogous tracker for ArtifactHistory.
	artifactHistoryAppended int
	closed                  bool
}

// defaultMaxSummaryMessages is the max messages to include in a carry-forward summary.
const defaultMaxSummaryMessages = 10

// OpenWorkflow loads a pack file and creates a WorkflowConversation.
//
// The pack must contain a workflow section. The initial conversation is opened
// for the workflow's entry state prompt_task.
//
//	wc, err := sdk.OpenWorkflow("./support.pack.json",
//	    sdk.WithModel("gpt-6-luna"),
//	)
func OpenWorkflow(packPath string, opts ...Option) (*WorkflowConversation, error) {
	return openWorkflowAtState(packPath, "", opts...)
}

// openWorkflowAtState builds a WorkflowConversation whose state machine starts
// at startState. When startState is empty it starts at the workflow's entry
// (the OpenWorkflow behavior). RFC 0011 state-backed agents enter the workflow
// at the agent's declared state via this helper.
func openWorkflowAtState(packPath, startState string, opts ...Option) (_ *WorkflowConversation, err error) {
	opts, agents, err := withPackAgents(packPath, opts)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = agents.end()
		}
	}()
	absPath, err := resolvePackPath(packPath)
	if err != nil {
		return nil, packLoadError(packPath, fmt.Errorf("failed to resolve pack path: %w", err))
	}

	// Read skip-schema and the workflow's settings from the options; each
	// state's Open applies them. Every state runs on the one state store,
	// which the workflow closes when a runtime config built it.
	cfg, err := peekOptionsWithStore(opts)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			cfg.closeBuilt()
		}
	}()
	opts = withWorkflowCallRate(pinStateStore(opts, cfg))
	opts = withWorkflowA2ADiscovery(opts, cfg)

	// Set custom logger before any logging occurs — only once
	if cfg.logger != nil {
		setLoggerOnce(cfg.logger)
	}

	p, err := pack.Load(absPath, cfg.packLoadOptions())
	if err != nil {
		return nil, packLoadError(absPath, err)
	}

	if p.Workflow == nil {
		return nil, ErrNoWorkflow
	}

	// p.Workflow is already a *workflow.Spec (the pack types are runtime-owned),
	// so use it directly — no lossy re-copy.
	spec := p.Workflow
	opts = withWorkflowToolCapability(opts, spec)
	machine := workflow.NewStateMachine(spec)
	if startState != "" {
		machine = workflow.NewStateMachineFromContext(spec, workflow.NewContext(startState, time.Now()))
	}
	machine.SetLimits(cfg.workflowLimits())

	// Open initial conversation for the current state's prompt_task.
	// For composition states (RFC 0010), promptName is empty and a composition
	// option is prepended so the pipeline runs CompositionStage instead.
	promptName := machine.CurrentPromptTask()
	initOpts := withArtifactVars(opts, spec, machine.Artifacts())
	if compOpt, compErr := resolveCompositionOptForState(p, machine.CurrentState()); compErr != nil {
		return nil, fmt.Errorf("failed to resolve composition for initial state %q: %w",
			machine.CurrentState(), compErr)
	} else if compOpt != nil {
		initOpts = append(append([]Option{}, initOpts...), compOpt)
	}
	conv, err := Open(packPath, promptName, initOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to open initial conversation for state %q (prompt %q): %w",
			machine.CurrentState(), promptName, err)
	}

	// Create and init WorkflowCapability
	wfCap := NewWorkflowCapability()
	if err := wfCap.Init(newCapabilityContext(p, promptName, conv.config)); err != nil {
		_ = conv.Close()
		return nil, fmt.Errorf("workflow capability init failed: %w", err)
	}

	wc := &WorkflowConversation{
		machine:             machine,
		workflowSpec:        spec,
		packPath:            packPath,
		sdkPack:             p,
		activeConv:          conv,
		activeStateName:     machine.CurrentState(),
		opts:                opts,
		emitter:             conv.newEmitter(cfg.eventBus),
		stateStore:          cfg.stateStore,
		stateStoreCloser:    cfg.stateStoreCloser,
		workflowID:          cfg.conversationID,
		startState:          startState,
		ownAgents:           agents,
		contextCarryForward: cfg.contextCarryForward,
		workflowCap:         wfCap,
	}

	// Register workflow tools for the initial state
	wc.registerWorkflowTools()

	return wc, nil
}

// withWorkflowCallRate returns opts with one call-rate window and one tool
// offer history for the whole workflow appended. Every state's conversation
// is opened with these options, so ToolPolicy.MaxCallsPerMinute spans the
// workflow's states and transitions, and so does tool.offer.rebuilt: the
// first call in a state is compared with the previous state's last call.
// The window is scoped because each state's conversation has its own ID.
func withWorkflowCallRate(opts []Option) []Option {
	window := stage.NewCallRateWindow().Scoped("workflow")
	return append(append([]Option{}, opts...),
		withCallRateWindow(window), withToolOfferHistory(stage.NewToolOfferHistory()))
}

// withWorkflowToolCapability returns opts with the workflow's runtime
// capability for spec appended, built once for the whole workflow: every
// state's conversation computes its workflow tools from it, offered for the
// state the conversation runs (#2955).
func withWorkflowToolCapability(opts []Option, spec *workflow.Spec) []Option {
	capab := workflow.NewCapability(spec)
	return append(append([]Option{}, opts...), func(c *config) error {
		c.workflowCapability = capab
		return nil
	})
}

// withWorkflowA2ADiscovery returns opts with the workflow's WithA2AAgent
// agents built once and appended as a shared set, so every state's Open reuses
// the first discovery instead of fetching each agent card again (#2962). A
// capability the host passed with WithCapability is the host's to share, so
// opts is returned as it is then; so it is when no agent was configured.
func withWorkflowA2ADiscovery(opts []Option, cfg *config) []Option {
	if len(cfg.a2aAgents) == 0 {
		return opts
	}
	for _, c := range cfg.capabilities {
		if c.Name() == capabilityNameA2A {
			return opts
		}
	}
	shared := NewA2ACapability()
	for _, agentCfg := range cfg.a2aAgents {
		addA2AAgentBridge(shared, agentCfg, len(cfg.a2aAgents))
	}
	return append(append([]Option{}, opts...), func(c *config) error {
		c.a2aShared = shared
		return nil
	})
}

// resolveCompositionForState returns a withResolvedComposition Option when the
// named state has orchestration: composition, or nil when it does not. Returns
// an error when the state references a composition name that is absent from the
// pack or that fails to parse.
func resolveCompositionForState(p *pack.Pack, stateName string) (Option, error) {
	if p == nil || p.Workflow == nil {
		return nil, nil
	}
	state, ok := p.Workflow.States[stateName]
	if !ok || workflow.OrchestrationOf(state) != orchestrationComposition {
		return nil, nil
	}
	compName := state.Composition
	comp, ok := p.Compositions[compName]
	if !ok {
		return nil, fmt.Errorf("composition %q not found in pack", compName)
	}
	return withResolvedComposition(compName, comp), nil
}

// resolveCompositionOptForState delegates to resolveCompositionForState and is
// kept for callers that use the older name (initial workflow construction path).
func resolveCompositionOptForState(p *pack.Pack, stateName string) (Option, error) {
	return resolveCompositionForState(p, stateName)
}

// ResumeWorkflow restores a WorkflowConversation from a persisted state.
//
// The workflow context is loaded from the state store's metadata["workflow"] key.
// A state store must be configured via WithStateStore.
//
//	wc, err := sdk.ResumeWorkflow("workflow-123", "./support.pack.json",
//	    sdk.WithStateStore(store),
//	)
func ResumeWorkflow(workflowID, packPath string, opts ...Option) (*WorkflowConversation, error) {
	opts = append(slices.Clone(opts), WithConversationID(workflowID))
	opts, agents, err := withPackAgents(packPath, opts)
	if err != nil {
		return nil, err
	}
	wc, err := resumeWorkflow(workflowID, packPath, opts)
	if err != nil {
		_ = agents.end()
		return nil, err
	}
	wc.ownAgents = agents
	return wc, nil
}

// resumeWorkflow is ResumeWorkflow once the pack's agents are open.
func resumeWorkflow(workflowID, packPath string, opts []Option) (_ *WorkflowConversation, err error) {
	cfg, err := peekOptionsWithStore(opts)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			cfg.closeBuilt() // the store a runtime config built
		}
	}()

	if cfg.stateStore == nil {
		return nil, ErrNoStateStore
	}

	absPath, err := resolvePackPath(packPath)
	if err != nil {
		return nil, packLoadError(packPath, fmt.Errorf("failed to resolve pack path: %w", err))
	}

	p, err := pack.Load(absPath, cfg.packLoadOptions())
	if err != nil {
		return nil, packLoadError(absPath, err)
	}

	if p.Workflow == nil {
		return nil, ErrNoWorkflow
	}

	// Load workflow context from state store
	ctx := context.Background()
	state, err := cfg.stateStore.Load(ctx, workflowID)
	if err != nil {
		return nil, fmt.Errorf("failed to load workflow state: %w", err)
	}
	if state == nil {
		return nil, ErrConversationNotFound
	}

	// Extract the small workflow.current view from metadata.
	wfCtx, err := extractWorkflowContext(state.Metadata)
	if err != nil {
		return nil, fmt.Errorf("failed to restore workflow context: %w", err)
	}

	// Hydrate the append-only History / ArtifactHistory collections from
	// their dedicated lists. The returned lengths seed the per-instance
	// delta trackers so subsequent persists only RPUSH new entries.
	historyLen, artifactHistoryLen, err := hydrateWorkflowContextLists(ctx, cfg.stateStore, workflowID, wfCtx)
	if err != nil {
		return nil, fmt.Errorf("failed to hydrate workflow context lists: %w", err)
	}

	spec := p.Workflow
	machine := workflow.NewStateMachineFromContext(spec, wfCtx)
	machine.SetLimits(cfg.workflowLimits())

	// Open conversation for current state's prompt_task.
	// For composition states (RFC 0010) promptName is empty; a composition
	// option is appended so the pipeline runs CompositionStage instead.
	promptName := machine.CurrentPromptTask()
	// Every state runs on the store the workflow was read from.
	optsWithID := pinStateStore(append([]Option{}, opts...), cfg)
	optsWithID = append(withWorkflowToolCapability(withWorkflowCallRate(optsWithID), spec),
		WithConversationID(workflowID))
	// The artifacts are bound for this conversation only: wc.opts is reused
	// for every later state, which binds the artifacts' values at that time.
	convOpts := withArtifactVars(optsWithID, spec, machine.Artifacts())
	if compOpt, compErr := resolveCompositionOptForState(p, machine.CurrentState()); compErr != nil {
		return nil, fmt.Errorf("failed to resolve composition for state %q: %w",
			machine.CurrentState(), compErr)
	} else if compOpt != nil {
		convOpts = append(append([]Option{}, convOpts...), compOpt)
	}
	conv, err := Open(packPath, promptName, convOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to open conversation for state %q (prompt %q): %w",
			machine.CurrentState(), promptName, err)
	}

	// Create and init WorkflowCapability
	wfCap := NewWorkflowCapability()
	if err := wfCap.Init(newCapabilityContext(p, promptName, conv.config)); err != nil {
		_ = conv.Close()
		return nil, fmt.Errorf("workflow capability init failed: %w", err)
	}

	wc := &WorkflowConversation{
		machine:         machine,
		workflowSpec:    spec,
		packPath:        packPath,
		sdkPack:         p,
		activeConv:      conv,
		activeStateName: machine.CurrentState(),
		// optsWithID, not opts: openConvForCurrentState reuses this slice for
		// every state entered after a transition, so the workflow ID has to be
		// in it or the destination state's conversation is issued a fresh UUID
		// and persists under a key no later Resume looks up.
		opts:                    optsWithID,
		stateStore:              cfg.stateStore,
		stateStoreCloser:        cfg.stateStoreCloser,
		workflowID:              workflowID,
		contextCarryForward:     cfg.contextCarryForward,
		workflowCap:             wfCap,
		historyAppended:         historyLen,
		artifactHistoryAppended: artifactHistoryLen,
	}
	wc.emitter = conv.newEmitter(cfg.eventBus)

	// Register workflow tools for the current state
	wc.registerWorkflowTools()

	return wc, nil
}

// Send sends a message to the active state's conversation and returns the response.
// If the LLM calls the workflow__transition tool, the transition is processed
// after the Send completes.
//
//	resp, err := wc.Send(ctx, "Hello!")
//	fmt.Println(resp.Text())
func (wc *WorkflowConversation) Send(ctx context.Context, message any, opts ...SendOption) (*Response, error) {
	wc.mu.Lock()
	if wc.closed {
		wc.mu.Unlock()
		return nil, ErrWorkflowClosed
	}
	if err := wc.settlePendingTransition(); err != nil {
		wc.mu.Unlock()
		return nil, err
	}
	// Heal any state-machine / active-conv drift left over from a prior
	// Send that errored mid-pipeline. Without this, the next Send runs in
	// the stale conv for one full turn before end-of-Send reconciliation
	// kicks in. Carry-forward summary intentionally empty here: the prior
	// Send's conv history is what would have been summarized, and we don't
	// retroactively rebuild it on the recovery path.
	if err := wc.reconcileActiveConv(""); err != nil {
		wc.mu.Unlock()
		return nil, err
	}
	conv := wc.activeConv
	wc.mu.Unlock()

	resp, err := conv.Send(ctx, message, opts...)
	if err != nil {
		wc.keepCutShortRun(ctx, conv)
		return nil, err
	}

	// Commit any pending transition from a workflow__transition tool call.
	// The TransitionExecutor deferred the ProcessEvent until now.
	wc.mu.Lock()
	defer wc.mu.Unlock()
	if wc.closed {
		return nil, ErrWorkflowClosed
	}
	// A turn suspended on client tools, approval holds or a composition's steps is
	// not finished.
	// Committing now would swap in the destination state's conversation, and
	// the answers would go to a conversation that never made the calls. The
	// transition stays pending; the resumed turn commits it in its tool loop
	// once the answers are in.
	if resp.waits() {
		wc.suspendedTurn = true
		// ResumeWorkflow needs the context, which is otherwise first saved by a
		// transition.
		wc.persistWorkflowContext()
		return resp, nil
	}
	if err := wc.commitDeferredTransition(); err != nil {
		return resp, err
	}
	return resp, nil
}

// keepCutShortRun saves the workflow's context when a Send that failed left a
// composition's run to resume, so that ResumeWorkflow finds it.
func (wc *WorkflowConversation) keepCutShortRun(ctx context.Context, conv *Conversation) {
	if conv.config == nil || conv.config.stepExecutor == nil {
		return
	}
	history, err := conv.settlementHistory(context.WithoutCancel(ctx))
	if err != nil || !pausedOnComposition(history) {
		return
	}
	wc.mu.Lock()
	defer wc.mu.Unlock()
	if !wc.closed {
		wc.suspendedTurn = true
		wc.persistWorkflowContext()
	}
}

// settlePendingTransition deals with a transition left pending when a new Send
// starts. One left by a turn that suspended on client tools or approval holds
// is committed: the model was told it succeeded, and the user moving on
// without answering abandons the suspended calls, not the transition, so the
// new message goes to the destination state as it would have had the turn not
// suspended. Any other pending transition is left over from a Send that failed
// mid-pipeline and is discarded. Caller must hold wc.mu.
func (wc *WorkflowConversation) settlePendingTransition() error {
	suspended := wc.suspendedTurn
	wc.suspendedTurn = false
	if wc.transExec == nil {
		return nil
	}
	if suspended && wc.transExec.Pending() != nil {
		return wc.commitDeferredTransition()
	}
	wc.transExec.ClearPending()
	return nil
}

// commitDeferredTransition finalizes any workflow transition that fired
// during the just-completed Send. The workflow__transition tool stored a
// pending transition during the pipeline; CommitPending now runs
// ProcessEvent and fires OnCommit (or OnCommitError on failure).
//
// If the machine has moved past the active conversation's prompt task,
// reconcileActiveConv closes the old conv and opens a new one for the
// destination state's prompt. Failure observability events are emitted by
// the OnCommitError hook wired in registerWorkflowTools, not from this
// function. Caller must hold wc.mu.
//
// Note: capturing pending.ContextSummary before CommitPending is safe —
// the caller holds wc.mu and the runtime executor's only mutator under
// its own lock is Execute, which can only be invoked by the pipeline
// tool loop, and the pipeline is no longer running at this point.
func (wc *WorkflowConversation) commitDeferredTransition() error {
	if wc.transExec == nil {
		return nil
	}
	var contextSummary string
	if pending := wc.transExec.Pending(); pending != nil {
		contextSummary = pending.ContextSummary
		if _, commitErr := wc.transExec.CommitPending(); commitErr != nil {
			return commitErr
		}
	}
	return wc.reconcileActiveConv(contextSummary)
}

// reconcileActiveConv brings the active conversation in line with the
// workflow machine's current state. If they already match (no transition
// happened during the just-completed Send) this is a no-op. Otherwise the
// active conv is closed and a new one is opened for the destination
// state's prompt_task, with the optional context summary injected as the
// {{workflow_context}} template variable.
//
// The deferred transition committed at end-of-Send funnels through here
// once, opening the destination state's conversation.
func (wc *WorkflowConversation) reconcileActiveConv(contextSummary string) error {
	if wc.activeConv == nil {
		return nil
	}
	// A closed activeConv is its own failure mode — the caller (typically
	// Send) will observe ErrConversationClosed from the next operation.
	// Don't conflate that with state drift; reconcile only when the conv
	// is open but its prompt has fallen behind the machine.
	if wc.activeConv.closed {
		return nil
	}
	// The turn that committed any transition has finished, and the
	// conversation that ran it is still open, so its on_workflow_step evals
	// run now, before it is swapped out. A self-transition keeps the
	// conversation, which is why this is not left to its Close.
	wc.dispatchWorkflowStepEvals()
	// Primary comparison: by state name. This handles composition states whose
	// prompt_task is "" — prompt-name comparison would return early on "" == ""
	// even when the machine moved to a different composition state, or would
	// skip reconciliation when transitioning between a normal state and a
	// composition state.
	//
	// When activeStateName is not set (e.g. WorkflowConversation constructed
	// directly in tests without going through openConvForCurrentState), fall
	// back to prompt-name comparison so existing tests remain valid.
	if wc.activeStateName != "" {
		if wc.activeStateName == wc.machine.CurrentState() {
			return nil
		}
	} else {
		targetPrompt := wc.machine.CurrentPromptTask()
		if targetPrompt == "" {
			return nil
		}
		if wc.activeConv.promptName == targetPrompt {
			return nil
		}
	}
	return wc.openConvForCurrentState(contextSummary)
}

// withArtifactVars returns opts with the workflow's artifacts bound as
// "artifacts.<name>" variables: each value in set, after opts, and every
// artifact a state of spec declares bound to "", before opts, so a variable
// the application set under the same name outranks the empty default.
func withArtifactVars(opts []Option, spec *workflow.Spec, set map[string]string) []Option {
	out := opts
	if unset := unsetArtifactVars(spec); len(unset) > 0 {
		out = append([]Option{WithVariables(unset)}, out...)
	}
	if len(set) > 0 {
		vars := make(map[string]string, len(set))
		for name, value := range set {
			vars["artifacts."+name] = value
		}
		out = append(append([]Option{}, out...), WithVariables(vars))
	}
	return out
}

// unsetArtifactVars returns "artifacts.<name>" bound to "" for every artifact
// a state of spec declares. Bound beneath the artifacts' current values, it
// makes a prompt that reads an artifact no state has set yet render it empty,
// as a missing optional fragment renders empty, instead of failing the render.
func unsetArtifactVars(spec *workflow.Spec) map[string]string {
	if spec == nil {
		return nil
	}
	vars := map[string]string{}
	for _, state := range spec.States {
		if state == nil {
			continue
		}
		for name := range state.Artifacts {
			vars["artifacts."+name] = ""
		}
	}
	return vars
}

// openConvForCurrentState closes the active conversation (if any) and opens
// a new one for the workflow machine's current prompt_task. The new conv
// receives carry-forward context (when non-empty) and artifact values as
// template variables, and workflow tools are re-registered on its registry.
//
// Shared between applyTransition (manual Transition path) and
// reconcileActiveConv (post-Send / post-CommitPending). The two paths
// differ only in what they do AFTER the conv is opened — applyTransition
// also fires transition events and persists context, since it bypasses
// the OnCommit hook. reconcileActiveConv relies on the hook having
// already done that work.
//
// Caller must hold wc.mu.
func (wc *WorkflowConversation) openConvForCurrentState(contextSummary string) error {
	targetPrompt := wc.machine.CurrentPromptTask()
	// The variables the application set on the outgoing state's conversation
	// carry into the incoming one: they belong to the workflow, not the state.
	var carried map[string]string
	if wc.activeConv != nil {
		carried = wc.activeConv.appSetVars()
		// The workflow never returns to the outgoing state's conversation, so
		// leaving the state finishes it: its conversation evals run now.
		_ = wc.activeConv.Complete()
	}

	opts := wc.opts
	if contextSummary != "" {
		opts = append(append([]Option{}, opts...), WithVariables(map[string]string{
			workflowContextVar: contextSummary,
		}))
	}
	opts = withArtifactVars(opts, wc.workflowSpec, wc.machine.Artifacts())

	// RFC 0010: composition states have no prompt_task — resolve and thread the
	// composition so the pipeline runs CompositionStage instead of the normal
	// prompt-assembly → LLM path.
	if compOpt, err := wc.resolveCompositionOpt(wc.machine.CurrentState()); err != nil {
		return fmt.Errorf("failed to resolve composition for state %q: %w",
			wc.machine.CurrentState(), err)
	} else if compOpt != nil {
		opts = append(append([]Option{}, opts...), compOpt)
	}

	// The first Open checked every call site's provider against these same
	// bindings; the pack has not changed since.
	opts = append(append([]Option{}, opts...), withCallProvidersChecked())
	conv, err := Open(wc.packPath, targetPrompt, opts...)
	if err != nil {
		return fmt.Errorf("failed to open conversation for state %q (prompt %q): %w",
			wc.machine.CurrentState(), targetPrompt, err)
	}
	for name, value := range carried {
		conv.SetVar(name, value)
	}
	wc.activeConv = conv
	wc.activeStateName = wc.machine.CurrentState()
	wc.registerWorkflowTools()
	return nil
}

// resolveCompositionOpt returns a withResolvedComposition option when the named
// workflow state has orchestration: composition, or nil when it does not.
// Returns an error when the state references a composition name that is absent
// from the pack or that fails to parse.
func (wc *WorkflowConversation) resolveCompositionOpt(stateName string) (Option, error) {
	return resolveCompositionForState(wc.sdkPack, stateName)
}

// Transition processes an event and moves to the next state.
//
// The current conversation is closed and a new one is opened for the target
// state's prompt_task. Returns the new state name.
//
//	newState, err := wc.Transition("Escalate")
//	if errors.Is(err, workflow.ErrInvalidEvent) {
//	    fmt.Println("Available events:", wc.AvailableEvents())
//	}
func (wc *WorkflowConversation) Transition(event string) (string, error) {
	wc.mu.Lock()
	defer wc.mu.Unlock()

	if wc.closed {
		return "", ErrWorkflowClosed
	}

	if wc.machine.IsTerminal() {
		return "", ErrWorkflowTerminal
	}

	// Build context summary from active conversation if carry-forward is enabled
	var contextSummary string
	if wc.contextCarryForward && wc.activeConv != nil {
		contextSummary = buildContextSummary(wc.machine.CurrentState(), wc.activeConv)
	}

	return wc.transitionInternal(event, contextSummary)
}

// registerWorkflowTools binds the active conversation's tools to the current
// state: a TransitionExecutor on the workflow's machine, and the state, from
// which the conversation's toolset computes the workflow tools the state
// offers (workflow.Capability). Nothing is registered on the conversation's
// registry, so a host's registry never holds one state's tools (#2014).
//
// Also installs the OnCommit hook on the TransitionExecutor so post-commit
// work (the destination state's tools, observability events, workflow
// context) runs from a single place when the deferred transition commits via
// CommitPending, mid-turn in the provider tool loop or after Send.
//
// The active conv itself stays unchanged for the rest of the Send so the
// pipeline tool loop keeps running on it. The post-Send reconcileActiveConv
// step opens a new conversation if the workflow has moved on.
func (wc *WorkflowConversation) registerWorkflowTools() {
	state := wc.workflowSpec.States[wc.machine.CurrentState()]

	// Every conversation opened for a state — on open, on resume, and after a
	// transition — comes through here, so this is where it takes the state's
	// skills filter (#2314).
	wc.applyStateSkillFilter(wc.machine.CurrentState(), state)

	// Create the transition executor (deferred commit pattern)
	wc.transExec = workflow.NewTransitionExecutor(wc.machine, wc.workflowSpec)
	wc.transExec.SetOnCommit(wc.onTransitionCommitted)
	// OnCommitError covers deferred ProcessEvent failures so
	// max_visits_exceeded / budget_exhausted observability events fire.
	wc.transExec.SetOnCommitError(wc.emitWorkflowError)
	wc.transExec.SetAuthorizer(wc.transitionAuthorizer())
	wc.transExec.SetCaller(wc.caller())
	wc.artifactExec = workflow.NewArtifactExecutor(wc.machine)

	wc.activeConv.setWorkflowState(wc.transExec, state, nil)

	// Hand the provider tool loop a resolver so a transition applies mid-turn
	// and the destination state generates the next round. The pipeline was
	// built against the conversation's holder before transExec existed, so
	// populating it here is what activates the handoff.
	if wc.activeConv.workflowResolver != nil {
		resolver := newWorkflowStateResolver(
			wc.machine, wc.workflowSpec, wc.transExec, wc.activeConv.promptRegistry,
		).withConversation(wc.activeConv)
		resolver.onBudgetExhausted = func(err error) { wc.emitWorkflowError("", err) }
		wc.activeConv.workflowResolver.set(resolver)
	}
}

// onTransitionCommitted runs the post-commit work after a deferred
// transition commits. It updates the active conversation's transition tool
// for the new state's events, fires observability events, and persists the
// updated workflow context.
//
// Closing the active conversation and opening a new one for the destination
// state's prompt is deferred to reconcileActiveConv, which runs once at the
// end of Send / Transition.
func (wc *WorkflowConversation) onTransitionCommitted(result *workflow.TransitionResult) {
	if result == nil {
		return
	}
	if wc.activeConv != nil && wc.transExec != nil {
		if newState := wc.workflowSpec.States[result.To]; newState != nil {
			// A mid-turn handoff runs the destination state's rounds in this
			// same conversation, so its skills filter and its tools apply
			// here, before those rounds, not only once reconcileActiveConv
			// opens the next conversation. The commit runs inside the
			// conversation's WorkflowStateResolver (or after Send), so the
			// provider stage reads the recomputed toolset for the next round.
			wc.applyStateSkillFilter(result.To, newState)
			wc.activeConv.setWorkflowState(wc.transExec, newState, wc.statePromptTools(newState))
		}
	}
	wc.emitTransitionEvents(result, result.To, wc.machine.CurrentPromptTask())
	if wc.stateStore != nil && wc.workflowID != "" {
		wc.persistWorkflowContext()
	}
	// A mid-turn commit runs while the turn is still going, so the step is
	// only recorded here; reconcileActiveConv dispatches its evals once the
	// turn has finished.
	if wc.activeConv != nil {
		wc.activeConv.evalMW.recordWorkflowStep()
	}
}

// statePromptTools returns the tools list of state's prompt, as the pack
// declares it; nil for a state with no prompt.
func (wc *WorkflowConversation) statePromptTools(state *workflow.State) []string {
	if wc.sdkPack == nil || state == nil {
		return nil
	}
	if p := wc.sdkPack.Prompts[state.PromptTask]; p != nil {
		return p.Tools
	}
	return []string{}
}

// dispatchWorkflowStepEvals runs the active conversation's on_workflow_step
// evals for every transition recorded on it since the last dispatch. Caller
// must hold wc.mu.
func (wc *WorkflowConversation) dispatchWorkflowStepEvals() {
	if wc.activeConv == nil || wc.activeConv.closed {
		return
	}
	wc.activeConv.evalMW.dispatchWorkflowStepEvals(context.Background())
}

// applyStateSkillFilter restricts the active conversation's skills to what the
// named workflow state's `skills` admits. A state without the field (or an
// unknown state) clears any restriction a previous state set. Skills active
// in the conversation that the new filter excludes are deactivated.
func (wc *WorkflowConversation) applyStateSkillFilter(name string, state *workflow.State) {
	filter := ""
	if state != nil {
		filter = state.Skills
	}
	wc.activeConv.applySkillFilter(name, filter)
}

// applyTransition handles post-commit transition logic for the manual
// Transition() path: open a fresh conversation for the new state, persist
// the workflow context, and emit transition events.
//
// Only the manual path (Transition / transitionInternal) goes through here
// because it bypasses the TransitionExecutor (calls ProcessEvent directly),
// so the OnCommit hook never fires. The LLM-initiated path
// (commitDeferredTransition) flows through onTransitionCommitted +
// reconcileActiveConv instead.
func (wc *WorkflowConversation) applyTransition(
	result *workflow.TransitionResult, contextSummary string,
) (string, error) {
	toState := result.To
	if err := wc.openConvForCurrentState(contextSummary); err != nil {
		return "", err
	}
	if wc.stateStore != nil && wc.workflowID != "" {
		wc.persistWorkflowContext()
	}
	wc.emitTransitionEvents(result, toState, wc.machine.CurrentPromptTask())
	return toState, nil
}

// CurrentState returns the current workflow state name.
func (wc *WorkflowConversation) CurrentState() string {
	wc.mu.RLock()
	defer wc.mu.RUnlock()
	return wc.machine.CurrentState()
}

// CurrentPromptTask returns the prompt_task for the current state.
func (wc *WorkflowConversation) CurrentPromptTask() string {
	wc.mu.RLock()
	defer wc.mu.RUnlock()
	return wc.machine.CurrentPromptTask()
}

// IsComplete returns true if the workflow is in a terminal state (no outgoing transitions).
func (wc *WorkflowConversation) IsComplete() bool {
	wc.mu.RLock()
	defer wc.mu.RUnlock()
	return wc.machine.IsTerminal()
}

// AvailableEvents returns the events available in the current state, sorted alphabetically.
func (wc *WorkflowConversation) AvailableEvents() []string {
	wc.mu.RLock()
	defer wc.mu.RUnlock()
	return wc.machine.AvailableEvents()
}

// Context returns a snapshot of the workflow execution context including
// transition history and metadata.
func (wc *WorkflowConversation) Context() *workflow.Context {
	wc.mu.RLock()
	defer wc.mu.RUnlock()
	return wc.machine.Context()
}

// OrchestrationMode returns the orchestration mode of the current state.
// External orchestration means transitions are driven by outside callers
// (e.g., HTTP handlers, message queues) rather than from within the conversation loop.
func (wc *WorkflowConversation) OrchestrationMode() workflow.Orchestration {
	wc.mu.RLock()
	defer wc.mu.RUnlock()

	if wc.workflowSpec == nil {
		return workflow.OrchestrationInternal
	}
	state := wc.workflowSpec.States[wc.machine.CurrentState()]
	// OrchestrationOf resolves the default and is nil-safe. The named type is
	// kept on the way out: this is a published SDK signature, and the schema
	// having no enum for orchestration is no reason to change it on callers.
	return workflow.Orchestration(workflow.OrchestrationOf(state))
}

// ActiveConversation returns the current state's Conversation.
// Use this to access conversation-specific methods like SetVar, OnTool, etc.
func (wc *WorkflowConversation) ActiveConversation() *Conversation {
	wc.mu.RLock()
	defer wc.mu.RUnlock()
	return wc.activeConv
}

// Close closes the active conversation and marks the workflow as closed. Like
// [Conversation.Close], it ends a session: the active state's
// on_session_complete evals run, its on_conversation_complete evals do not,
// since the workflow may be resumed in that state. Call
// [WorkflowConversation.Complete] when the workflow is finished.
func (wc *WorkflowConversation) Close() error {
	_, err := wc.end(false)
	return err
}

// Complete finishes the workflow: it completes the active state's
// conversation ([Conversation.Complete]), so its session and conversation
// evals run, and closes the workflow. Each state has its own conversation,
// which the workflow never returns to: a state change completes the outgoing
// state's conversation, and Complete completes the one the workflow finished
// in. Close, by contrast, suspends the active state's conversation to be
// resumed with [ResumeWorkflow]. Reaching a terminal state does not complete
// the workflow by itself; the host decides when it is finished.
//
// Complete on a workflow that is already closed or completed runs no evals
// and returns [ErrWorkflowClosed].
func (wc *WorkflowConversation) Complete() error {
	first, err := wc.end(true)
	if !first {
		return ErrWorkflowClosed
	}
	return err
}

// end closes the workflow, completing its active conversation when complete
// is set. Reports whether this call closed it.
func (wc *WorkflowConversation) end(complete bool) (bool, error) {
	wc.mu.Lock()
	defer wc.mu.Unlock()

	if wc.closed {
		return false, nil
	}
	wc.closed = true

	defer wc.closeStateStore()
	if complete {
		wc.ownAgents.completes()
	}
	if wc.activeConv == nil {
		return true, wc.ownAgents.release()
	}
	// A transition committed by a turn that then suspended has not had its
	// evals dispatched; Close waits for them.
	wc.dispatchWorkflowStepEvals()
	end := wc.activeConv.Close
	if complete {
		end = wc.activeConv.Complete
	}
	err := end()
	if agentsErr := wc.ownAgents.release(); agentsErr != nil {
		err = errors.Join(err, agentsErr)
	}
	return true, err
}

// closeStateStore closes the state store the workflow's options built, once
// the active state's conversation, which runs on it, has closed. Caller must
// hold wc.mu.
func (wc *WorkflowConversation) closeStateStore() {
	if wc.stateStoreCloser != nil {
		_ = wc.stateStoreCloser.Close()
		wc.stateStoreCloser = nil
	}
}

// roleSystem is the role string for system messages (extracted as a constant to satisfy goconst).
const roleSystem = "system"

// extractMessageText returns the text content of a message, checking Content
// first and falling back to the first text Part.
func extractMessageText(msg *types.Message) string {
	if msg.Content != "" {
		return msg.Content
	}
	for _, part := range msg.Parts {
		if part.Text != nil {
			return *part.Text
		}
	}
	return ""
}

// persistWorkflowContext saves the workflow context to the state store
// using the split storage layout: the small "current" view (everything
// except the unbounded history collections) goes to a single field of the
// metadata hash, while History and ArtifactHistory deltas are RPUSH'd to
// their own append-only lists. This keeps per-transition write cost
// O(1 new entry) regardless of conversation length.
//
// It respects the persistence hint on the current state: transient states
// skip writes.
//
// Requires the state store to implement both MetadataAccessor and
// ListAccessor. Stores that don't satisfy both interfaces log an error
// and skip the write — the workflow continues in memory but won't be
// recoverable. All built-in stores (MemoryStore, RedisStore, ArenaStateStore)
// satisfy both.
func (wc *WorkflowConversation) persistWorkflowContext() {
	currentState := wc.machine.CurrentState()
	if wc.workflowSpec != nil {
		if st, ok := wc.workflowSpec.States[currentState]; ok {
			if st.Persistence == workflow.PersistenceTransient {
				return
			}
		}
	}

	ctx := context.Background()
	wfCtx := wc.machine.Context()

	accessor, hasMeta := wc.stateStore.(statestore.MetadataAccessor)
	listAcc, hasList := wc.stateStore.(statestore.ListAccessor)
	if !hasMeta || !hasList {
		logger.Error("workflow context not persisted: state store missing required interfaces",
			"workflow_id", wc.workflowID,
			"has_metadata_accessor", hasMeta,
			"has_list_accessor", hasList)
		return
	}

	// 1. Write the small "current" view — everything except the
	// append-only history collections, which live in their own lists.
	current := *wfCtx
	current.History = nil
	current.ArtifactHistory = nil
	if err := accessor.MergeMetadata(ctx, wc.workflowID, map[string]any{
		workflowCurrentKey: current,
	}); err != nil {
		logger.Warn("failed to persist workflow.current",
			"workflow_id", wc.workflowID, "error", err)
	}

	// 2. Append History delta — only entries added since the last persist.
	if err := appendWorkflowListDelta(ctx, listAcc, wc.workflowID, workflowHistoryListName,
		wfCtx.History, &wc.historyAppended,
	); err != nil {
		logger.Warn("failed to append workflow.history delta",
			"workflow_id", wc.workflowID, "error", err)
	}

	// 3. Append ArtifactHistory delta.
	if err := appendWorkflowListDelta(ctx, listAcc, wc.workflowID, workflowArtifactListName,
		wfCtx.ArtifactHistory, &wc.artifactHistoryAppended,
	); err != nil {
		logger.Warn("failed to append workflow.artifact_history delta",
			"workflow_id", wc.workflowID, "error", err)
	}
}

// appendWorkflowListDelta marshals only the new tail of items (those past
// *appended) and appends them to the named list. On success it advances
// *appended to len(items) so the next call computes the correct delta.
// Returns nil with no write when there are no new items.
func appendWorkflowListDelta[T any](
	ctx context.Context,
	listAcc statestore.ListAccessor,
	id, listName string,
	items []T,
	appended *int,
) error {
	if *appended >= len(items) {
		return nil
	}
	delta := items[*appended:]
	encoded := make([][]byte, len(delta))
	for i, item := range delta {
		b, err := json.Marshal(item)
		if err != nil {
			return fmt.Errorf("marshal item %d in %q: %w", *appended+i, listName, err)
		}
		encoded[i] = b
	}
	if err := listAcc.AppendList(ctx, id, listName, encoded); err != nil {
		return err
	}
	*appended = len(items)
	return nil
}

// extractWorkflowContext extracts and deserializes the small workflow
// "current" view from state metadata. The returned Context has nil
// History and ArtifactHistory — those are stored in append-only lists
// and must be hydrated separately via hydrateWorkflowContextLists.
func extractWorkflowContext(metadata map[string]any) (*workflow.Context, error) {
	raw, ok := metadata[workflowCurrentKey]
	if !ok {
		return nil, ErrWorkflowNotStarted
	}

	switch v := raw.(type) {
	case *workflow.Context:
		return v, nil
	case workflow.Context:
		return &v, nil
	case map[string]any:
		// Re-serialize and deserialize through JSON for type safety —
		// stores that round-trip through JSON (RedisStore) hand back a
		// generic map.
		data, err := json.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal workflow context: %w", err)
		}
		var wfCtx workflow.Context
		if err := json.Unmarshal(data, &wfCtx); err != nil {
			return nil, fmt.Errorf("failed to unmarshal workflow context: %w", err)
		}
		return &wfCtx, nil
	default:
		return nil, fmt.Errorf("unexpected workflow context type: %T", raw)
	}
}

// hydrateWorkflowContextLists loads History and ArtifactHistory from the
// state store's append-only lists and assigns them onto wfCtx. Returns
// the loaded slice lengths so the caller can initialize the per-instance
// delta trackers (historyAppended, artifactHistoryAppended) — without
// these the next persist would re-RPUSH the entire history.
func hydrateWorkflowContextLists(
	ctx context.Context,
	store statestore.Store,
	id string,
	wfCtx *workflow.Context,
) (historyLen, artifactHistoryLen int, err error) {
	listAcc, ok := store.(statestore.ListAccessor)
	if !ok {
		return 0, 0, fmt.Errorf("workflow restore: state store does not implement ListAccessor")
	}

	history, err := loadWorkflowList[workflow.StateTransition](ctx, listAcc, id, workflowHistoryListName)
	if err != nil {
		return 0, 0, fmt.Errorf("load workflow history: %w", err)
	}
	wfCtx.History = history

	artHist, err := loadWorkflowList[workflow.ArtifactSnapshot](ctx, listAcc, id, workflowArtifactListName)
	if err != nil {
		return 0, 0, fmt.Errorf("load workflow artifact history: %w", err)
	}
	wfCtx.ArtifactHistory = artHist

	return len(history), len(artHist), nil
}

func loadWorkflowList[T any](
	ctx context.Context,
	listAcc statestore.ListAccessor,
	id, listName string,
) ([]T, error) {
	items, err := listAcc.LoadList(ctx, id, listName)
	if err != nil && !errors.Is(err, statestore.ErrNotFound) {
		return nil, err
	}
	if len(items) == 0 {
		return nil, nil
	}
	out := make([]T, len(items))
	for i, raw := range items {
		if err := json.Unmarshal(raw, &out[i]); err != nil {
			return nil, fmt.Errorf("decode item %d in %q: %w", i, listName, err)
		}
	}
	return out, nil
}

// emitTransitionEvents and maxVisitsForState live in sdk/workflow_events.go.

// transitionAuthorizer returns the host's TransitionAuthorizer, or nil.
func (wc *WorkflowConversation) transitionAuthorizer() workflow.TransitionAuthorizer {
	if wc.activeConv == nil || wc.activeConv.config == nil {
		return nil
	}
	return wc.activeConv.config.transitionAuthorizer
}

// caller is who the workflow acts for, as the host set it with WithCaller.
func (wc *WorkflowConversation) caller() types.Caller {
	if wc.activeConv == nil || wc.activeConv.config == nil {
		return types.Caller{}
	}
	return wc.activeConv.config.caller
}
