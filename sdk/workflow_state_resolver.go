package sdk

import (
	"context"
	"fmt"
	"maps"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/template"
	"github.com/AltairaLabs/PromptKit/runtime/v2/workflow"
	"github.com/AltairaLabs/PromptKit/sdk/v2/internal/pack"
)

// workflowResolverHolder is a stable stage.WorkflowStateResolver that the
// pipeline can be built against before the real resolver exists.
//
// Open() builds the pipeline — and therefore the ProviderStage — before
// WorkflowConversation has created the TransitionExecutor the resolver needs.
// Every Conversation is built against a holder; a workflow populates it in
// registerWorkflowTools, and a plain conversation leaves it empty, in which
// case it reports no handoff and no state metadata.
type workflowResolverHolder struct {
	mu    sync.RWMutex
	inner stage.WorkflowStateResolver
}

func (h *workflowResolverHolder) set(inner stage.WorkflowStateResolver) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.inner = inner
}

// get is nil-receiver safe. A nil *workflowResolverHolder is NOT nil once
// boxed into the stage.WorkflowStateResolver interface, so the pipeline
// builder installs it and the tool loop calls straight through — any
// Conversation built without a holder (tests, and any construction path that
// predates this field) would otherwise panic on the first round.
func (h *workflowResolverHolder) get() stage.WorkflowStateResolver {
	if h == nil {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.inner
}

// ResolveCurrentState implements stage.WorkflowStateResolver.
func (h *workflowResolverHolder) ResolveCurrentState(ctx context.Context) (stage.Handoff, error) {
	inner := h.get()
	if inner == nil {
		return stage.Handoff{}, nil
	}
	return inner.ResolveCurrentState(ctx)
}

// CurrentStateMeta implements stage.WorkflowStateResolver.
func (h *workflowResolverHolder) CurrentStateMeta() map[string]any {
	inner := h.get()
	if inner == nil {
		return nil
	}
	return inner.CurrentStateMeta()
}

// RecordToolCalls implements stage.ToolCallRecorder.
//
// The holder is what the pipeline installs, so the stage type-asserts against
// it, not the inner resolver — without this hop the count stops here and never
// reaches a workflow. Inner resolvers that do not record are skipped.
func (h *workflowResolverHolder) RecordToolCalls(n int) {
	inner := h.get()
	if inner == nil {
		return
	}
	if rec, ok := inner.(stage.ToolCallRecorder); ok {
		rec.RecordToolCalls(n)
	}
}

// CheckToolCall implements stage.ToolCallLimiter, forwarding to the inner
// resolver, as RecordToolCalls does. Nil when there is no inner resolver or
// it enforces no limits.
func (h *workflowResolverHolder) CheckToolCall(admitted int) error {
	if lim, ok := h.get().(stage.ToolCallLimiter); ok {
		return lim.CheckToolCall(admitted)
	}
	return nil
}

// ReserveToolCall implements stage.ToolCallReserver, forwarding to the inner
// resolver. An inner resolver that does not reserve is checked with its
// ToolCallLimiter, when it is one, and its reservation records the call with
// its ToolCallRecorder when confirmed. Without an inner resolver the
// reservation does nothing.
func (h *workflowResolverHolder) ReserveToolCall() (stage.ToolCallReservation, error) {
	inner := h.get()
	if reserver, ok := inner.(stage.ToolCallReserver); ok {
		return reserver.ReserveToolCall()
	}
	if lim, ok := inner.(stage.ToolCallLimiter); ok {
		if err := lim.CheckToolCall(0); err != nil {
			return nil, err
		}
	}
	rec, _ := inner.(stage.ToolCallRecorder)
	return recordOnConfirm{rec: rec}, nil
}

// recordOnConfirm is a reservation that holds no slot: Confirm records the
// call with rec, when set, and Release does nothing.
type recordOnConfirm struct {
	rec stage.ToolCallRecorder
}

// Confirm records the call, when there is a recorder.
func (r recordOnConfirm) Confirm() {
	if r.rec != nil {
		r.rec.RecordToolCalls(1)
	}
}

// Release does nothing: no slot is held.
func (recordOnConfirm) Release() {}

// reserveWorkflowToolCall reserves a slot, under the workflow's tool-call
// and wall-time limits, for a call the conversation runs outside the tool
// loop (an approved call, a client tool's answer), or returns the error that
// stops it. Confirming the reservation counts the call. Outside a workflow
// it always succeeds and counts nothing.
func (c *Conversation) reserveWorkflowToolCall() (stage.ToolCallReservation, error) {
	return c.workflowResolver.ReserveToolCall()
}

// workflowStateResolver implements stage.WorkflowStateResolver for the SDK.
//
// It commits the transition the workflow tool left pending and renders the
// destination state's system prompt, so the provider tool loop's next round
// runs as that state. Without it a transition advances the state machine and
// the destination state never speaks — see
// docs/local-backlog/WORKFLOW_IN_TURN_STATE_HANDOFF_DESIGN.md.
type workflowStateResolver struct {
	machine   *workflow.StateMachine
	spec      *workflow.Spec
	transExec *workflow.TransitionExecutor
	registry  *prompt.Registry
	renderer  *template.Renderer
	// model is the model of the provider the turn runs on, which selects the
	// destination prompt's model_overrides entry when the resolver cannot
	// resolve the state's own provider (no pack or config).
	model string

	// pack and cfg resolve the provider each state's prompt runs on (RFC
	// 0017), so a handoff switches the turn to it; see withConversation.
	pack *pack.Pack
	cfg  *config

	// contextSummary is the brief the outgoing state wrote for the incoming
	// one (the transition tool's `context` argument). Retained across calls
	// because ResolveCurrentState re-renders on every execution, including
	// resumes long after the transition committed and cleared the record.
	contextSummary string

	// systemPromptSuffix is the text TemplateStage appends to every prompt it
	// renders (the conversation's preloaded skill instructions). The handoff
	// appends it too: the stage compares this render against the prompt it has
	// loaded, and a render without the suffix never matches, so the suffix was
	// stripped before every round of a workflow conversation.
	systemPromptSuffix func() string

	// onBudgetExhausted, when set, is told of each stop CheckToolCall
	// reports, so workflow.budget_exhausted is emitted for a stop inside a
	// state as for one at a transition.
	onBudgetExhausted func(error)

	// turnState returns the conversation's TurnState, whose Variables hold
	// every variable the turn renders with (WithVariables, SetVar, variable
	// providers). The handoff renders with them, as TemplateStage does.
	turnState func() *stage.TurnState
}

func newWorkflowStateResolver(
	machine *workflow.StateMachine,
	spec *workflow.Spec,
	transExec *workflow.TransitionExecutor,
	registry *prompt.Registry,
) *workflowStateResolver {
	return &workflowStateResolver{
		machine:   machine,
		spec:      spec,
		transExec: transExec,
		registry:  registry,
		renderer:  template.NewRenderer(),
	}
}

// withConversation lets the resolver resolve each state's provider and
// parameters from conv's pack and bindings. Returns r.
func (r *workflowStateResolver) withConversation(conv *Conversation) *workflowStateResolver {
	r.pack = conv.pack
	r.cfg = conv.config
	r.model = conv.callModel()
	r.systemPromptSuffix = conv.preloadedSkillInstructions
	r.turnState = func() *stage.TurnState { return conv.turnState }
	return r
}

// callFor returns the provider and parameters task's prompt runs with, as
// Open would give them: its RFC 0017 provider, and its parameters with that
// provider's model_overrides entry. nil without a pack and config.
func (r *workflowStateResolver) callFor(task string) (*stage.HandoffCall, error) {
	if r.pack == nil || r.cfg == nil {
		return nil, nil
	}
	prov, err := resolvePromptCallProvider(r.pack, r.cfg, task)
	if err != nil {
		return nil, err
	}
	if prov == nil {
		return nil, nil
	}
	call := &stage.HandoffCall{Provider: prov}
	if r.registry != nil {
		call.Params = r.registry.CallParameters(task, prov.Model())
	}
	return call, nil
}

// RecordToolCalls implements stage.ToolCallRecorder, feeding the workflow's
// tool-call limit. The runtime tool loop counts what executed;
// this forwards it to the workflow context, where CheckToolCall reads it
// before the next call and checkBudgetLocked on the next ProcessEvent.
// Before this existed the counter had no production caller at all, so the
// limit could never fire (#1785).
func (r *workflowStateResolver) RecordToolCalls(n int) {
	if r == nil || r.machine == nil || n <= 0 {
		return
	}
	r.machine.IncrementToolCalls(n)
}

// CheckToolCall implements stage.ToolCallLimiter: the workflow's tool-call
// and wall-time limits stop a turn inside the state, before the call that
// would go past them (workflow.StateMachine.CheckToolCall).
// Each stop is reported to onBudgetExhausted, once: the caller does not ask
// again after a stop.
func (r *workflowStateResolver) CheckToolCall(admitted int) error {
	if r == nil || r.machine == nil {
		return nil
	}
	return r.reportStop(r.machine.CheckToolCall(admitted))
}

// ReserveToolCall implements stage.ToolCallReserver: CheckToolCall and a
// reservation in one step (workflow.StateMachine.ReserveToolCall), so calls
// running concurrently against the workflow cannot both take its last slot.
// A stop is reported to onBudgetExhausted.
func (r *workflowStateResolver) ReserveToolCall() (stage.ToolCallReservation, error) {
	if r == nil || r.machine == nil {
		return recordOnConfirm{}, nil
	}
	res, err := r.machine.ReserveToolCall()
	if err != nil {
		return nil, r.reportStop(err)
	}
	return res, nil
}

// reportStop reports err, a stop at the workflow's limits, to
// onBudgetExhausted, and returns it. Nil is returned as it is.
func (r *workflowStateResolver) reportStop(err error) error {
	if err != nil && r.onBudgetExhausted != nil {
		r.onBudgetExhausted(err)
	}
	return err
}

// ResolveCurrentState implements stage.WorkflowStateResolver.
//
// It reports what the turn *should* be running rather than whether something
// just changed, so a re-executed pipeline (HITL resume, deferred client tool)
// — which re-runs PromptAssemblyStage and resets the prompt to the pipeline's
// build-time state — is corrected on the next call. Safe to call repeatedly.
func (r *workflowStateResolver) ResolveCurrentState(_ context.Context) (stage.Handoff, error) {
	justTransitioned, err := r.commitPendingTransition()
	if err != nil {
		return stage.Handoff{}, err
	}

	if r.machine == nil {
		return stage.Handoff{}, nil
	}
	name := r.machine.CurrentState()
	current := r.spec.States[name]
	if current == nil {
		return stage.Handoff{}, fmt.Errorf("current state %q not found in spec", name)
	}

	// States the turn must not auto-advance INTO. This applies only when we
	// arrived here by committing a transition during this turn — an
	// externally orchestrated state still handles ordinary user turns
	// normally. RFC 0009 says the runtime pauses there for an injected event,
	// which constrains where transitions come from, not whether the state may
	// converse. Treating it as "never run" ends a plain Send with no rounds
	// and an empty response.
	//
	//   external    — RFC 0009: wait for the injected event, don't run on.
	//   composition — CompositionStage runs the state itself.
	if justTransitioned && stopsOnArrival(current) {
		return stage.Handoff{Stop: true}, nil
	}

	// Nothing to render: leave the turn on whatever prompt it already has
	// rather than blanking it.
	if current.PromptTask == "" {
		return stage.Handoff{}, nil
	}

	call, err := r.callFor(current.PromptTask)
	if err != nil {
		return stage.Handoff{}, err
	}
	model := r.model
	if call != nil {
		model = call.Provider.Model()
	}
	systemPrompt, allowedTools, err := r.renderState(current, r.contextSummary, model)
	if err != nil {
		return stage.Handoff{}, err
	}
	systemPrompt = r.withSuffix(systemPrompt)
	return stage.Handoff{
		Valid:        true,
		SystemPrompt: systemPrompt,
		AllowedTools: allowedTools,
		PromptTask:   current.PromptTask,
		Call:         call,
	}, nil
}

// commitPendingTransition commits any transition the tool left pending and
// reports whether one was committed. It captures the brief first:
// CommitPending clears the record, and the LLM's `context` argument is what
// the outgoing state wrote for the incoming one.
func (r *workflowStateResolver) commitPendingTransition() (bool, error) {
	if r.transExec == nil {
		return false, nil
	}
	pending := r.transExec.Pending()
	if pending == nil {
		return false, nil
	}
	r.contextSummary = pending.ContextSummary
	if _, err := r.transExec.CommitPending(); err != nil {
		return false, err
	}
	return true, nil
}

// stopsOnArrival reports whether a turn that just transitioned into current
// must stop instead of running on as that state.
func stopsOnArrival(current *workflow.State) bool {
	switch workflow.OrchestrationOf(current) {
	case workflow.OrchestrationExternal, workflow.OrchestrationComposition:
		return true
	case workflow.OrchestrationInternal, workflow.OrchestrationHybrid:
		// Both are runtime-driven: continue the turn as this state.
		// An undeclared state arrives as internal — OrchestrationOf
		// resolves the default, so "" never reaches here.
	}
	// RFC 0014: the destination may hand the turn straight back to the
	// user instead of speaking. Checked after orchestration because those
	// two stop for structural reasons that outrank an author's preference,
	// and `control` is inert on an externally orchestrated state anyway —
	// there is no floor to hold when the runtime is not mid-turn.
	return !workflow.HoldsFloor(current)
}

// renderState loads and renders the destination state's prompt with the
// carry-forward context and current artifact values bound, mirroring what
// openConvForCurrentState injects when it opens a conversation for a state.
func (r *workflowStateResolver) renderState(
	dest *workflow.State, contextSummary, model string,
) (systemPrompt string, allowedTools []string, err error) {
	if r.registry == nil {
		return "", nil, fmt.Errorf("no prompt registry configured")
	}

	vars := map[string]string{}
	for name, value := range r.machine.Artifacts() {
		vars["artifacts."+name] = value
	}
	if contextSummary != "" {
		vars[workflowContextVar] = contextSummary
	}

	// Load with the turn's variables under the handoff's own, so a fragment a
	// variable chooses resolves from them, as PromptAssemblyStage loads.
	// Required variables are checked below, against every source merged.
	loadVars := make(map[string]string, len(vars))
	if r.turnState != nil {
		if ts := r.turnState(); ts != nil {
			maps.Copy(loadVars, ts.Variables)
		}
	}
	maps.Copy(loadVars, vars)
	tmpl, err := r.registry.LoadTemplateDeferRequired(dest.PromptTask, loadVars, model)
	if err != nil {
		return "", nil, fmt.Errorf("load prompt %q for state: %w", dest.PromptTask, err)
	}

	// Same precedence as TemplateStage: template defaults, then fragments,
	// then the turn's variables, then the values we bind for this handoff.
	merged := make(map[string]string, len(tmpl.DefaultVars)+len(tmpl.FragmentVars)+len(vars))
	maps.Copy(merged, tmpl.DefaultVars)
	maps.Copy(merged, tmpl.FragmentVars)
	if r.turnState != nil {
		if ts := r.turnState(); ts != nil {
			maps.Copy(merged, ts.Variables)
		}
	}
	maps.Copy(merged, vars)

	for _, name := range tmpl.RequiredVars {
		if merged[name] == "" {
			return "", nil, fmt.Errorf("%w: %s: missing required variable %s",
				stage.ErrTemplateUnresolved, dest.PromptTask, name)
		}
	}

	rendered, err := r.renderer.RenderDetailed(tmpl.RawTemplate, merged)
	if err != nil {
		// Fail the round as TemplateStage fails a turn: a raw template would
		// put literal {{...}} in front of the model.
		return "", nil, fmt.Errorf("%w: %s: %w", stage.ErrTemplateUnresolved, dest.PromptTask, err)
	}
	return rendered.Text, tmpl.AllowedTools, nil
}

// withSuffix appends the conversation's system prompt suffix exactly as
// TemplateStage does (stage.TemplateStage.WithSystemPromptSuffix), so the
// handoff's render and the stage's render agree for the same state.
func (r *workflowStateResolver) withSuffix(systemPrompt string) string {
	if r.systemPromptSuffix == nil {
		return systemPrompt
	}
	if suffix := r.systemPromptSuffix(); suffix != "" {
		return systemPrompt + "\n\n" + suffix
	}
	return systemPrompt
}

// CurrentStateMeta implements stage.WorkflowStateResolver. The returned map is
// stamped onto each assistant message so output can be attributed to the state
// that produced it, which per-turn attribution cannot do once a turn spans
// states.
func (r *workflowStateResolver) CurrentStateMeta() map[string]any {
	if r.machine == nil {
		return nil
	}
	name := r.machine.CurrentState()
	meta := map[string]any{"current_state": name}
	if state := r.spec.States[name]; state != nil {
		if state.Description != "" {
			meta["description"] = state.Description
		}
		meta["terminal"] = workflow.IsTerminal(state)
	}
	return meta
}
