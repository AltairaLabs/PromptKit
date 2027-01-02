package stage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/engine"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/inbox"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamhost"
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/selection"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/toolset"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// errToolFailed wraps a tool-reported failure (a non-empty ToolResult.Error) as a
// Go error so composition step execution stops.
var errToolFailed = fmt.Errorf("tool reported failure")

// compositionStepIDKey is the metadata key stamped into TurnState.ProviderRequestMetadata
// so that the mock provider (and any metadata-aware provider) can key per-step responses.
const compositionStepIDKey = "composition_step_id"

// usesPromptTools reports whether step gets the tools its prompt lists: an agent step
// with no tools list of its own (RFC 0023). An empty list is a list, of no tools.
func usesPromptTools(step *composition.Step) bool {
	return step.Kind == composition.KindAgent && step.Tools == nil
}

// toolScopeStage sets TurnState.AllowedTools, after prompt assembly, to the
// composition step's own tools, in place of the prompt's. A prompt step (no tools)
// therefore ends up with no tools; an agent step gets the tools of its own tools[]
// list, whether or not its prompt_task lists them, and keeps the prompt's when it has
// no list (usesPromptTools). A step's list holds exact names, but
// the provider stage reads a trailing "*" as a pattern, so such an entry is left out, and
// so is a tool on the prompt's or the host's blocklist.
type toolScopeStage struct {
	turnState *TurnState
	step      *composition.Step
	blocked   []string // the names the step does not get
	registry  *tools.Registry
}

// withoutBlocked is names without the blocked ones. A pattern that matches one of those
// is replaced by the registered names it matches.
func (s *toolScopeStage) withoutBlocked(names []string) []string {
	if len(s.blocked) == 0 {
		return names
	}
	var kept []string
	for _, name := range names {
		matched := []string{name}
		if strings.HasSuffix(name, "*") && s.registry != nil &&
			slices.ContainsFunc(s.blocked, func(b string) bool { return tools.MatchToolPattern(name, b) }) {
			matched = slices.DeleteFunc(s.registry.List(), func(n string) bool { return !tools.MatchToolPattern(name, n) })
			slices.Sort(matched)
		}
		for _, n := range matched {
			if !slices.Contains(s.blocked, n) {
				kept = append(kept, n)
			}
		}
	}
	return kept
}

func (s *toolScopeStage) Name() string    { return "composition-allowed-tools" } //nolint:revive
func (s *toolScopeStage) Type() StageType { return StageTypeTransform }          //nolint:revive

func (s *toolScopeStage) Process(ctx context.Context, in <-chan StreamElement, out chan<- StreamElement) error { //nolint:revive,lll
	defer close(out)
	applied := false
	for elem := range in {
		if !applied {
			names, own := s.turnState.AllowedTools, !usesPromptTools(s.step)
			if own {
				names = s.step.Tools
			}
			if own {
				names = slices.DeleteFunc(slices.Clone(names), func(name string) bool { return strings.HasSuffix(name, "*") })
			}
			s.turnState.AllowedTools = s.withoutBlocked(names)
			applied = true
		}
		select {
		case out <- elem:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// CompositionEvents is a host's side of the events a composition waits for. Package
// runtime/composition/inbox has the rules for accepting one.
type CompositionEvents interface {
	// Begin starts an execution of run, and returns the payloads its await_event
	// steps have been given, by step path. An event accepted later is for the next
	// execution.
	Begin(ctx context.Context, run string) (map[string]json.RawMessage, error)
	// Waits reports a step that this execution has found waiting for its event. It
	// is called from several goroutines.
	Waits(w inbox.Wait)
	// End ends the execution Begin started.
	End()
}

// CompositionExecutorDeps carries the runtime collaborators a composition step
// needs to execute. Injected once; reused for every step of every Execute call.
type CompositionExecutorDeps struct {
	PromptRegistry *prompt.Registry
	// Provider runs every prompt/agent step, unless ResolveProvider is set.
	Provider providers.Provider
	// ResolveProvider, when set, picks the provider for each prompt/agent step
	// (the step's provider key, else its prompt's, else the default).
	// Optional; without it every step runs on Provider.
	ResolveProvider func(step *composition.Step) (providers.Provider, error)
	ToolRegistry    *tools.Registry
	Emitter         *events.Emitter
	// HookRegistry holds the hooks every step runs, unless StepHookRegistry
	// gives a step its own.
	HookRegistry *hooks.Registry
	// StepHookRegistry, when set, gives the hooks a prompt or agent step runs
	// for its prompt task: the host's hooks with that prompt's own validators,
	// as an opened prompt runs them. A nil return means HookRegistry.
	StepHookRegistry func(promptTask string) *hooks.Registry
	BaseVariables    map[string]string
	// PromptDeclarations maps prompt tasks to their pack declarations, for
	// provider hooks inside each step (see ProviderConfig.PromptDeclarations).
	PromptDeclarations map[string]*packspec.Prompt
	// SchemaResolver maps a step's output_schema path to JSON-schema bytes for
	// structured output. nil (or a nil return) means no ResponseFormat is set.
	// Plan 3 supplies the real resolver from the pack/config dir.
	SchemaResolver func(path string) (json.RawMessage, error)
	// Events has the events delivered to a run's await_event steps (RFC 0019).
	// Without it such a step fails: a host that cannot deliver events refuses the
	// composition when it loads the pack (composition.RuntimeSupport).
	Events CompositionEvents
	// Now is the time that the timeouts of steps run by (RFC 0019), for a host that does
	// not wait for them, such as a test harness. nil means the time of day. Work under way
	// is still cut off after as long as its timeout has left when it starts.
	Now func() time.Time
	// BaseMetadata is merged into each sub-pipeline's ProviderRequestMetadata
	// alongside composition_step_id. Arena uses this to propagate mock_scenario_id
	// so per-step mock responses are keyed against the right scenario.
	BaseMetadata map[string]interface{}

	// ParentTurnState is the enclosing turn's state, read only for its
	// TurnIndex and ConversationID. Each step gets a fresh TurnState (its
	// prompt, tools and system prompt are the step's, not the turn's), but
	// two things must survive the boundary. Without the turn number every
	// step reports turn 1 and no guardrail event inside a composition can be
	// placed against the transcript. Without the conversation ID the step's
	// calls count under no conversation in CallRate. Optional.
	ParentTurnState *TurnState

	// SkipContentValidation is ProviderConfig.SkipContentValidation for every
	// prompt and agent step. False validates.
	SkipContentValidation bool

	// ToolPolicy is the host's own tool policy, the base of every prompt and
	// agent step's (see stepToolPolicy). Pass it raw, WITHOUT
	// pipeline.ApplyLimits: the executor applies Limits to each step itself.
	// A policy that already carries the tool loop's limit (ApplyLimits always
	// sets MaxRounds) caps every agent step at it. Nil: Limits alone.
	ToolPolicy *pipeline.ToolPolicy

	// Limits are the operator's resource limits (RFC 0020). An agent step's
	// tool loop runs to the lower of ToolPolicy.MaxRounds (when set) and
	// Limits.EffectiveAgentStepMaxRounds(). A step's
	// termination.max_steps and its prompt's tool_policy caps narrow that only
	// under Limits.UsePackLimits (or ToolPolicy.UsePackLimits). The
	// composition stage's engine runs under them too, as
	// CompositionEngineLimits returns them: a step with a retry modifier is
	// attempted Limits.EffectiveRetryAttempts() times. A host that builds the
	// engine itself calls eng.SetLimits(stage.CompositionEngineLimits(deps)).
	// The zero value is the runtime's defaults.
	Limits limits.Limits

	// ApprovalChecker is the conversation's human-in-the-loop approval gate
	// (ProviderConfig.ApprovalChecker). A tool call it holds, a tool step's or
	// one an agent step's model makes, waits for its answer in a
	// CompositionStage, and fails the step with ErrCompositionToolNeedsApproval
	// in an executor from NewCompositionStepExecutor. Nil: no tool needs
	// approval.
	ApprovalChecker tools.ApprovalChecker

	// ApprovalGate is the conversation's approval gate when it can refuse a
	// call (ProviderConfig.ApprovalGate). It takes the place of
	// ApprovalChecker: a call it holds waits or fails the step as above, and a
	// call it refuses does not run.
	ApprovalGate tools.ApprovalGate

	// HoldRecorder, when set with ApprovalChecker, has a CompositionStage ask
	// ApprovalChecker instead of ApprovalGate, and record what it holds only once
	// the composition has paused: a run that fails leaves no approval waiting.
	HoldRecorder HoldRecorder

	// StepExecutor, when set, has a CompositionStage hand it every prompt, agent
	// and tool step, and keep no step's outcome: the executor does. Nil runs the
	// steps in process.
	StepExecutor steps.Executor

	// CallRate is the enclosing conversation's call-rate window
	// (ProviderConfig.CallRate). Every step's provider stage counts in it, so
	// ToolPolicy.MaxCallsPerMinute spans the composition's steps and turns.
	// Nil: each step execution gets a window of its own.
	CallRate *CallRateWindow

	// Caller is who the conversation acts for (ProviderConfig.Caller). Tool
	// steps hand it to the registry, and every prompt and agent step's
	// provider stage puts it on its tool calls and tool hook requests. The
	// zero value means none was set.
	Caller types.Caller

	// CallOrigin is the run, session and conversation the composition runs in
	// (ProviderConfig.CallOrigin). Tool steps hand it to the registry, and
	// every prompt and agent step's provider stage puts it on its tool calls.
	CallOrigin tools.CallOrigin

	// BlockedMessage chooses the text a guardrail's block replaces a prompt or
	// agent step's reply with (ProviderConfig.BlockedMessage). Nil keeps the
	// guardrail's message.
	BlockedMessage BlockedMessageFunc

	// ToolCatalog, when set, is the session's tool catalog (runtime/toolset).
	// Each prompt and agent step is then offered, and may call, only the
	// tools toolset.ComputeStep computes for it: the names on the step's
	// tools list, whether or not its prompt's tools list has them (the
	// session's MCP tools among them, SessionMCPToolsSource), and each
	// capability's OfferInStep. An agent step with no tools list has its
	// prompt's, and one with an empty list is offered nothing. ToolRegistry's
	// executors run them, ahead of the catalog's. A tool step whose tool the
	// catalog or the session's MCP tools hold runs on that definition; any
	// other runs on ToolRegistry. Nil offers each step the registry's tools.
	ToolCatalog *toolset.Catalog

	// ToolCatalogSource, when set, returns the session's catalog as it is
	// when a step runs, used in place of ToolCatalog: a session whose catalog
	// changes (a host tool registered after it started) gives its steps the
	// current one. A nil result falls back to ToolCatalog.
	ToolCatalogSource func() *toolset.Catalog

	// ToolSelector narrows the tools each prompt and agent step may call
	// (ProviderConfig.ToolSelector), as it narrows a turn's: it is asked with
	// the step's input, and a call to a tool it left out is refused without
	// running. Nil: no narrowing.
	ToolSelector selection.Selector

	// ToolSearch has each prompt and agent step's model search for the tools it
	// needs (ProviderConfig.ToolSearch).
	ToolSearch *ToolSearch

	// ResultSearchLine is ProviderConfig.ResultSearchLine of each step.
	ResultSearchLine *string

	// Compactor folds stale tool results between an agent step's rounds
	// (ProviderConfig.Compactor), as the conversation's own tool loop does.
	// Nil: no compaction.
	Compactor CompactionStrategy

	// SessionMCPToolsSource, when set, returns the session's own MCP tools as
	// they are when a step runs (toolset.StepInputs.SessionMCPTools): a tool
	// step may run one, and an agent step whose tools list names one is
	// offered it, as the session's prompts are. They run on ToolRegistry's
	// executor for their Mode. Used with ToolCatalog; a catalog tool of the
	// same name wins. Nil: the session has none.
	SessionMCPToolsSource func() []*tools.ToolDescriptor

	// ToolScope is the session's identity scope, as capabilities read it to
	// decide a step's offer (capability.StepView.Scope). Used with
	// ToolCatalog.
	ToolScope map[string]string

	// TeamBoard has the boards of the composition's team steps (RFC 0022): one
	// serves every team, each under an ID that no other execution has. Nil gives
	// each execution of a team step a board in memory, for as long as it runs.
	TeamBoard team.Board

	// TeamPrompt, when set, returns what is added to the system prompt of a member
	// of a team, after its role's own: how teams work here. Nil is
	// DefaultTeamPrompt, and "" adds nothing.
	TeamPrompt func(m *capability.TeamMember) string

	// TeamTools are tools of the host that every member of a team is offered,
	// whatever its prompt lists: they are found where the prompt's are. A name that
	// starts with team__, or is a tool of the pack, fails the step.
	TeamTools []string

	// TeamReply, when set, is given what a member of a team replies before it
	// pauses, or as its turn ends the team, with the IDs of the messages of people
	// (team.DoMessage) it was given since its last reply. A member that is cut off
	// replies nothing: its messages are in team.Result.Unanswered.
	//
	// With TeamConversations, it gets a reply again, with the same text and IDs, when
	// the process was cut off before the store knew that it had it: one with Messages
	// can be told by their IDs. Without it, or when the store has lost the
	// conversation, a member that was cut off is given its messages again and answers
	// them anew.
	//
	// An error fails the step, so that no reply is lost unseen. ctx ends when the
	// member is stopped, as at the end of the team: a host that is storing a reply
	// then should go on (context.WithoutCancel).
	TeamReply func(ctx context.Context, r *TeamReply) error

	// TeamMessage, when set, returns what a person's message to a member says, for
	// a host that gave the board only where it keeps it (team.Command.Message). It
	// is asked as the member is about to read it. No parts mean that the message is
	// gone, as when the person had it erased: the member is not told of it. An error
	// is that it could not be looked up, and fails the step. Nil: the message is the
	// text itself.
	//
	// What it returns is in the member's conversation from then on, and has to be
	// erased there too.
	TeamMessage func(ctx context.Context, m *TeamMessage) ([]types.ContentPart, error)

	// TeamConversations, when set, keeps the conversation of each member of a team
	// after each of its turns, so that a member that was cut off can go on where it
	// was, on a TeamBoard that outlasts the process too. Nil keeps them in this
	// process, and with the run while the team waits for a decision.
	TeamConversations teamhost.Conversations

	// TeamHost, when set, has the members of teams run on instances of its own
	// (CompositionStage.RunTeamMember). A team step then waits, as a step does that
	// StepExecutor runs elsewhere, until the team has ended. It needs a TeamBoard and
	// TeamConversations that the instances share. Nil runs the members in this process.
	//
	// A host with an ApprovalGate and an ApprovalChecker has only the checker asked there.
	TeamHost teamhost.Host

	// TeamLedger, when set, keeps what the teams of a TeamHost cost. ToolPolicy.MaxCostUSD
	// then bounds the run with the members of all its teams, and the run has their cost;
	// steps beside a team count it once the team has ended. Without it each
	// start of a member has the limit for itself, and its cost is in TeamMemberResult only.
	TeamLedger teamhost.Ledger

	// PackDigest tells the pack from another version of it. An instance with another
	// digest, or none, refuses to run a member of a TeamHost's team.
	PackDigest string

	// ToolCallRecorder, when set, is told of every tool call a step runs: a
	// tool step's call, and each call an agent step's provider stage counts.
	// The enclosing workflow's tool-call limit counts them, as it counts the
	// calls its states make. When it also implements ToolCallReserver, each
	// of those calls reserves its slot before it runs, so parallel steps
	// cannot both take the last one; otherwise, when it implements
	// ToolCallLimiter, it is asked before each call. A stop fails the step:
	// a tool step fails with it without running, and an agent step's turn
	// ends with it (RFC 0020 rule 3). Nil counts nothing.
	ToolCallRecorder ToolCallRecorder

	// IdleTimeout, when set, is the idle timeout of each prompt and agent
	// step's sub-pipeline (PipelineConfig.IdleTimeout): pass the enclosing
	// pipeline's, so a step whose provider goes silent is cut off after the
	// window the host chose. 0 disables it. Nil: DefaultIdleTimeoutSeconds.
	IdleTimeout *time.Duration

	// collected, set by the composition stage, gathers what the turn's reply
	// carries of the steps: the files their calls present
	// (types.MetaPresentedOutputs) and what their model calls cost. Nil in an
	// executor a host builds with NewCompositionStepExecutor.
	composition string // the name of the composition, in its stage
	collected   *turnCollector

	// spend, set by the composition stage, is what the conversation has cost, this
	// run's steps included: ToolPolicy.MaxCostUSD bounds it. Nil in an executor a host
	// builds with NewCompositionStepExecutor, where each step has the limit to itself.
	spend *core.RunSpend

	// member is the member of a team that the step is a turn of, or nil.
	member *capability.TeamMember
	// recorder, set by the composition stage, keeps the records of teams. Nil keeps none.
	recorder *CompositionRecorder
	// step is the path of the step that is run, for the record of its calls.
	step string
}

// HoldRecorder keeps the calls a composition's steps hold for approval where an
// approver finds them, as ApprovalGate does those of a tool loop.
type HoldRecorder interface {
	// RecordHold records a held call, under the ID it is answered by
	// (held.CallID). An error refuses the call, as a rejected approval does, and
	// is what the step's model is told. A call whose executor left it pending with a
	// PendingInfo.MustKeep, as one to an agent that waits, is recorded too.
	RecordHold(ctx context.Context, held *tools.PendingToolExecution) error
	// WithdrawHold removes a recorded call that the run no longer waits for, as when
	// it has failed.
	WithdrawHold(ctx context.Context, callID string)
}

// stepCallRecorder is the WorkflowStateResolver a step's provider stage runs
// with when the composition counts its calls: it reports no handoff and no
// state, and hands each round's count to the recorder.
type stepCallRecorder struct {
	rec ToolCallRecorder
}

// ResolveCurrentState implements WorkflowStateResolver: a step never hands
// off.
func (stepCallRecorder) ResolveCurrentState(context.Context) (Handoff, error) { return Handoff{}, nil }

// CurrentStateMeta implements WorkflowStateResolver: a step stamps no state.
func (stepCallRecorder) CurrentStateMeta() map[string]any { return nil }

// RecordToolCalls implements ToolCallRecorder.
func (r stepCallRecorder) RecordToolCalls(n int) { r.rec.RecordToolCalls(n) }

// stepCallReserver is stepCallRecorder for a recorder that is also a
// ToolCallReserver: a step's tool loop reserves each call on it.
type stepCallReserver struct {
	stepCallRecorder
	reserver ToolCallReserver
}

// ReserveToolCall implements ToolCallReserver: the recorder's.
func (r stepCallReserver) ReserveToolCall() (ToolCallReservation, error) {
	return r.reserver.ReserveToolCall()
}

// stepResolver is the resolver a step's provider stage runs with for rec:
// a stepCallReserver when rec reserves calls, else a stepCallRecorder.
func stepResolver(rec ToolCallRecorder) WorkflowStateResolver {
	if reserver, ok := rec.(ToolCallReserver); ok {
		return stepCallReserver{stepCallRecorder: stepCallRecorder{rec: rec}, reserver: reserver}
	}
	return stepCallRecorder{rec: rec}
}

// settleSlot confirms slot when its call ran and releases it when it did not.
func settleSlot(slot ToolCallReservation, ran bool) {
	if ran {
		slot.Confirm()
		return
	}
	slot.Release()
}

// CheckToolCall implements ToolCallLimiter: the recorder's, when it is one.
func (r stepCallRecorder) CheckToolCall(admitted int) error {
	if lim, ok := r.rec.(ToolCallLimiter); ok {
		return lim.CheckToolCall(admitted)
	}
	return nil
}

// NewCompositionStepExecutor returns an engine.StepExecutor that runs prompt/agent
// steps as sub-pipelines and tool steps via the registry. It runs no exit gates, and
// fails a step that has one: a CompositionStage runs them.
func NewCompositionStepExecutor(deps CompositionExecutorDeps) engine.StepExecutor {
	return func(ctx context.Context, step *composition.Step, input json.RawMessage) (json.RawMessage, error) {
		// KindBranch, KindParallel and KindForeach are handled by the engine; a leaf executor never receives them.
		switch step.Kind {
		case composition.KindTool:
			return deps.executeTool(ctx, step, input, nil)
		case composition.KindPrompt, composition.KindAgent:
			if step.Termination != nil && step.Termination.Gate != nil {
				return nil, engine.ErrGateNotRun
			}
			out, _, err := deps.execLLM(ctx, step, input, nil)
			return out, err
		default:
			return nil, fmt.Errorf("composition executor: unsupported step kind %q", step.Kind)
		}
	}
}

// executeTool calls the tool registry with the engine-resolved args and surfaces
// any tool-reported error as a Go error. A call that has to wait, for an approval
// or for its executor, is held by holds (*callsPendingError), or fails the step
// without it.
func (deps CompositionExecutorDeps) executeTool(
	ctx context.Context, step *composition.Step, input json.RawMessage, holds *stepHolds,
) (json.RawMessage, error) {
	out, _, err := deps.callForStep(ctx, &stepCall{tool: step.Tool, args: input}, holds)
	return out, err
}

// stepCall is a call a step makes that no model asked for: a tool step's one call, or an
// exit gate's.
type stepCall struct {
	tool string
	args json.RawMessage
	// place tells the call apart from the others of its attempt, in its key and its ID.
	// Empty for a tool step's, which is the only one.
	place string
	gate  bool // it is an exit gate's
}

// callForStep makes a step's own call: under the workflow's limits, after the approval
// check, and in the turn's record of calls. text is its result as a model reads it.
func (deps CompositionExecutorDeps) callForStep(
	ctx context.Context, c *stepCall, holds *stepHolds,
) (out json.RawMessage, text string, err error) {
	if deps.ToolRegistry == nil {
		return nil, "", fmt.Errorf("tool %q: tool registry not configured", c.tool)
	}
	// The call holds a slot under the workflow's limits from before it runs
	// until it is counted, so parallel tool steps cannot both take the last
	// one (RFC 0020 rule 3).
	var slot ToolCallReservation
	if deps.ToolCallRecorder != nil {
		if slot, err = ReserveToolCallOn(deps.ToolCallRecorder); err != nil {
			return nil, "", fmt.Errorf("tool %q: %w", c.tool, err)
		}
	}
	// The slot is released unless the call ran, a call that panicked
	// included.
	ran := false
	defer func() {
		if slot != nil {
			settleSlot(slot, ran)
		}
	}()
	if err = deps.approveToolStep(ctx, c, holds); err != nil {
		return nil, "", fmt.Errorf("tool %q: %w", c.tool, err)
	}
	id := holds.toolStepID(c)
	call := tools.ToolCall{
		Name: c.tool, Args: c.args, ID: id, AnswerID: id, Caller: deps.Caller,
		Origin: deps.CallOrigin.ForCall(c.place, c.tool, c.args),
	}
	res, err := deps.runToolStep(ctx, call, c, holds)
	if !errors.Is(err, engine.ErrStepPending) {
		made := deps.toolStepCall(ctx, &call, res, err)
		made.Gate, text = c.gate, made.Result
		deps.collected.addCalls(deps.madeBy(made)...)
	}
	if err != nil {
		return nil, "", fmt.Errorf("tool %q: %w", c.tool, err)
	}
	ran = true
	if err := deps.charge(res.Cost); err != nil {
		return nil, "", fmt.Errorf("tool %q: %w", c.tool, err)
	}
	// What the call presented stays presented, whether or not it failed.
	deps.collected.add(res.Outputs)
	if res.Error != "" {
		return nil, "", fmt.Errorf("tool %q: %w: %s", c.tool, errToolFailed, res.Error)
	}
	return res.Content, text, nil
}

// charge counts what a step's own call cost, and returns the error of a run that it took past
// ToolPolicy.MaxCostUSD.
func (deps CompositionExecutorDeps) charge(cost *types.CostInfo) error {
	if cost == nil {
		return nil
	}
	deps.collected.addCost(cost)
	if deps.spend == nil {
		return nil
	}
	spent := deps.spend.Add(cost)
	if err := deps.spend.Err(); err != nil {
		return err
	}
	if p := deps.ToolPolicy; p != nil && p.MaxCostUSD > 0 && spent > p.MaxCostUSD {
		return &limits.CostBudgetError{Spent: spent, Max: p.MaxCostUSD}
	}
	return nil
}

// overBudget is the error of a run that is past ToolPolicy.MaxCostUSD already, or nil.
func (deps CompositionExecutorDeps) overBudget() error {
	if deps.spend == nil {
		return nil
	}
	spent := deps.spend.Total()
	if err := deps.spend.Err(); err != nil {
		return err
	}
	if p := deps.ToolPolicy; p != nil && p.MaxCostUSD > 0 && spent > p.MaxCostUSD {
		return &limits.CostBudgetError{Spent: spent, Max: p.MaxCostUSD}
	}
	return nil
}

// stepToolPolicy returns the per-step tool policy: an agent step's tool loop
// runs to the operator's agent-step limit and stops on its tool_called; a
// prompt step is always single-round.
//
// The policy starts from base, the host's (CompositionExecutorDeps.ToolPolicy),
// and l, the operator's limits (RFC 0020). An agent step's MaxRounds is the
// lower of base.MaxRounds (when set) and l.EffectiveAgentStepMaxRounds(): the
// lower limit always wins.
//
// termination.max_steps bounds THIS agent step's LLM-tool loop, the same rounds
// as the prompt's tool_policy.max_rounds. Both are deprecated pack caps: they
// narrow the step's limit only under UsePackLimits (set on l or on base), and
// then the provider stage runs to the LOWER of max_steps, max_rounds and the
// operator's limit (see pipeline.MergeToolPolicy). It is not a limit on how
// many composition steps execute — the spec requires the step graph to be
// acyclic, so no step runs twice and looping belongs to the workflow layer.
//
// A step's tool_called replaces the host's StopOnTool for that step: it names
// the tool that completes the step's output, and the step is the more specific
// context. Tool scoping is handled by toolScopeStage, not here.
func stepToolPolicy(step *composition.Step, base *pipeline.ToolPolicy, l limits.Limits) *pipeline.ToolPolicy {
	policy := pipeline.ApplyLimits(base, l)
	if step.Kind != composition.KindAgent {
		policy.MaxRounds = 1
		return policy
	}
	policy.MaxRounds = l.EffectiveAgentStepMaxRounds()
	if base != nil && base.MaxRounds > 0 && base.MaxRounds < policy.MaxRounds {
		policy.MaxRounds = base.MaxRounds
	}
	if step.Termination != nil {
		if maxSteps := packspec.Deref(step.Termination.MaxSteps, 0); policy.UsePackLimits &&
			maxSteps > 0 && maxSteps < policy.MaxRounds {
			policy.MaxRounds = maxSteps
		}
		if step.Termination.ToolCalled != "" {
			policy.StopOnTool = step.Termination.ToolCalled
		}
	}
	return policy
}

// stepProviderConfig builds the provider stage config for a prompt/agent step.
func (deps CompositionExecutorDeps) stepProviderConfig(
	step *composition.Step, provider providers.Provider,
) (*ProviderConfig, error) {
	cfg := &ProviderConfig{
		Source:                "agent",
		PromptDeclarations:    deps.PromptDeclarations,
		SkipContentValidation: deps.SkipContentValidation,
		CallRate:              deps.CallRate,
		Spend:                 deps.spend,
		ApprovalChecker:       deps.ApprovalChecker,
		ApprovalGate:          deps.ApprovalGate,
		Caller:                deps.Caller,
		CallOrigin:            deps.CallOrigin,
		BlockedMessage:        deps.BlockedMessage,
		Compactor:             deps.Compactor,
		ToolSelector:          deps.ToolSelector,
		ToolSearch:            deps.ToolSearch,
		ResultSearchLine:      deps.ResultSearchLine,
		SystemPromptEnd:       deps.teamPrompt(),
	}
	// The step's prompt parameters, with its model_overrides entry for the
	// provider that runs the step, as an opened prompt gets them.
	cfg.ApplyCallParams(deps.PromptRegistry.CallParameters(step.PromptTask, provider.Model()))
	rf, err := deps.responseFormat(step)
	if err != nil {
		return nil, err
	}
	cfg.ResponseFormat = rf
	cfg.Toolset = deps.stepToolset(step)
	return cfg, nil
}

// catalog returns the session's catalog as it is now: ToolCatalogSource's,
// else ToolCatalog. Nil without one.
func (deps CompositionExecutorDeps) catalog() *toolset.Catalog {
	if deps.ToolCatalogSource != nil {
		if current := deps.ToolCatalogSource(); current != nil {
			return current
		}
	}
	return deps.ToolCatalog
}

// runToolStep runs a tool step's call. A tool the session's catalog or its
// own MCP tools offer the step runs on its entry in a step toolset of that one tool
// (toolset.ComputeStep): the catalog's definition, descriptor overrides and
// exec bindings applied, and its executor, a capability's Bind included. Any
// other tool runs on the registry, by name. Either way the call runs through
// the entry point the tool loop uses, so the result carries the outputs the
// call presented.
func (deps CompositionExecutorDeps) runToolStep(
	ctx context.Context, call tools.ToolCall, c *stepCall, holds *stepHolds,
) (*tools.ToolExecutionResult, error) {
	res, err := deps.executeToolStepCall(ctx, call)
	if err != nil {
		if res != nil {
			_ = deps.charge(res.Cost) // err ends the step already
		}
		return nil, err
	}
	if res.Status == tools.ToolStatusPending {
		if info := res.PendingInfo; mustKeep(info) && (holds == nil || !deps.keepsHolds()) {
			dropHold(info)
			_ = deps.charge(res.Cost)
			return nil, &toolStepHeldError{err: info.MustKeep}
		}
		if holds != nil {
			err := holdToolStep(c, holds, res.PendingInfo)
			holds.announce(err)
			return nil, err
		}
		// Another attempt meets the same hold: not retried.
		return nil, &toolStepHeldError{err: fmt.Errorf("%w: a tool step cannot wait for approval", errToolFailed)}
	}
	return res, nil
}

// keepsHolds reports whether what a call waits for, when that has to be kept
// (tools.PendingToolInfo.MustKeep), is: the run pauses, and HoldRecorder has it then.
func (deps CompositionExecutorDeps) keepsHolds() bool { return deps.HoldRecorder != nil }

// dropHold says that nobody waits for the call of info after all.
func dropHold(info *tools.PendingToolInfo) {
	if info != nil && info.Dropped != nil {
		info.Dropped()
	}
}

// approveToolStep asks the conversation's approval gate about a tool step's call,
// as a tool loop does before it runs one. It returns nil when the call may run.
func (deps CompositionExecutorDeps) approveToolStep(
	ctx context.Context, c *stepCall, holds *stepHolds,
) error {
	tool := c.tool
	var args map[string]any
	_ = json.Unmarshal(c.args, &args) // the registry reports arguments that are no object
	var info *tools.PendingToolInfo
	if holds != nil {
		holds.place = c.place
		defer func() { holds.place = "" }()
	}
	switch {
	case deps.ApprovalGate != nil:
		var err error
		if info, err = deps.ApprovalGate(ctx, "", tool, args); err != nil {
			return &toolStepHeldError{err: err}
		}
	case deps.ApprovalChecker != nil:
		info = deps.ApprovalChecker(ctx, "", tool, args)
	}
	switch {
	case info == nil:
		return nil
	case holds == nil:
		return &toolStepHeldError{err: ErrCompositionToolNeedsApproval}
	default:
		return holdToolStep(c, holds, info)
	}
}

// holdToolStep is the error of a tool step whose call waits.
func holdToolStep(c *stepCall, holds *stepHolds, info *tools.PendingToolInfo) error {
	pending := tools.PendingToolExecution{ToolName: c.tool, RawArgs: c.args, PendingInfo: info}
	_ = json.Unmarshal(c.args, &pending.Args)
	if c.place != "" {
		origin := tools.CallOrigin{StepAttempt: holds.run.dispatchKey(holds.key)}
		pending.CallKey = origin.ForCall(c.place, c.tool, c.args).CallKey
	}
	return holds.hold([]tools.PendingToolExecution{pending}, c)
}

// executeToolStepCall runs a tool step's call on the catalog's entry for its
// tool, or on the registry by name (runToolStep).
func (deps CompositionExecutorDeps) executeToolStepCall(
	ctx context.Context, call tools.ToolCall,
) (*tools.ToolExecutionResult, error) {
	ctx = tools.WithCallID(ctx, call.ID)
	if cat := deps.catalog(); cat != nil {
		only := []string{call.Name}
		ts := toolset.NewStepToolset(cat, toolset.StepInputs{
			StepTools: only, PromptTools: only, Scope: deps.ToolScope,
			SessionMCPTools: deps.sessionMCPTools(), Executors: deps.ToolRegistry.Executors(),
		})
		if e, ok := ts.Lookup(call.Name); ok {
			return deps.ToolRegistry.ExecuteCallWith(ctx, e.Descriptor, e.Executor, call, nil)
		}
	}
	return deps.ToolRegistry.ExecuteCallAsyncAdmitted(ctx, call, nil)
}

// stepToolset is the toolset a prompt or agent step offers and runs its tools
// from (ToolCatalog), or nil without a catalog.
func (deps CompositionExecutorDeps) stepToolset(step *composition.Step) *toolset.SessionToolset {
	cat := deps.catalog()
	if cat == nil {
		return nil
	}
	var promptTools []string
	if cfg, err := deps.PromptRegistry.LoadConfig(step.PromptTask); err == nil {
		promptTools = cfg.Spec.AllowedTools
	}
	if deps.member != nil {
		promptTools = append(slices.Clone(promptTools), deps.TeamTools...)
	}
	// The registry's executors run the step's tools as the session's own do:
	// read now, so one registered after the session started is used.
	return toolset.NewStepToolset(cat, toolset.StepInputs{
		StepTools: step.Tools, Scope: deps.ToolScope, PromptTools: promptTools, UsePromptTools: usesPromptTools(step),
		Member:          deps.member,
		Blocked:         deps.blockedTools(step),
		SessionMCPTools: deps.sessionMCPTools(), Executors: deps.ToolRegistry.Executors(),
	})
}

// blockedTools are the tools a step does not get, whichever list has them: those on the
// blocklist of its prompt's tool_policy, and on the host's (RFC 0023).
func (deps CompositionExecutorDeps) blockedTools(step *composition.Step) []string {
	var blocked []string
	if deps.ToolPolicy != nil {
		blocked = append(blocked, deps.ToolPolicy.Blocklist...)
	}
	if cfg, err := deps.PromptRegistry.LoadConfig(step.PromptTask); err == nil && cfg.Spec.ToolPolicy != nil {
		blocked = append(blocked, cfg.Spec.ToolPolicy.Blocklist...)
	}
	// The tools of a team are the runtime's, or the host's: no list takes them from a member.
	return slices.DeleteFunc(blocked, func(name string) bool {
		return deps.member != nil &&
			(strings.HasPrefix(name, composition.TeamToolPrefix) || slices.Contains(deps.TeamTools, name))
	})
}

// sessionMCPTools returns the session's own MCP tools as they are now
// (SessionMCPToolsSource), or nil.
func (deps CompositionExecutorDeps) sessionMCPTools() []*tools.ToolDescriptor {
	if deps.SessionMCPToolsSource == nil {
		return nil
	}
	return deps.SessionMCPToolsSource()
}

// stepProvider resolves the provider a step runs on: the step's own when a
// resolver is configured, the composition's otherwise.
func (deps CompositionExecutorDeps) stepProvider(step *composition.Step) (providers.Provider, error) {
	provider := deps.Provider
	if deps.ResolveProvider != nil {
		resolved, err := deps.ResolveProvider(step)
		if err != nil {
			return nil, err
		}
		provider = resolved
	}
	if provider == nil || deps.PromptRegistry == nil {
		return nil, errors.New("provider/prompt registry not configured")
	}
	return provider, nil
}

// stepTurnState builds the step's own TurnState. It stamps the executing step
// id so the mock provider can key per-step responses (Arena testability); the
// id flows to PredictionRequest.Metadata, merged with BaseMetadata (e.g.
// mock_scenario_id from Arena). Only the turn number and the conversation
// carry across the sub-pipeline boundary, with the turn's variables: the
// conversation ID is what the step's calls count under in the shared call-rate
// window, so they share a limit with the conversation's own turns.
func (deps CompositionExecutorDeps) stepTurnState(step *composition.Step) *TurnState {
	meta := map[string]interface{}{compositionStepIDKey: step.ID}
	for k, v := range deps.BaseMetadata {
		meta[k] = v
	}
	turnState := &TurnState{ProviderRequestMetadata: meta}
	turnState.SetTurnIndex(deps.ParentTurnState.TurnIndex())
	if deps.ParentTurnState != nil {
		turnState.ConversationID = deps.ParentTurnState.ConversationID
		// The turn's variables: static, provider and SetVar values, and
		// retrieved grounding (memory_context). The step renders its prompt
		// with them, over BaseVariables.
		turnState.Variables = maps.Clone(deps.ParentTurnState.Variables)
	}
	return turnState
}

// execLLM runs a prompt/agent step as a minimal PromptAssembly → Template →
// Provider sub-pipeline. Agent steps pass their tools + termination bounds to the
// tool loop; prompt steps run a single round with no tools.
//
// A tool loop that ends on calls waiting for an answer is paused, with its
// transcript returned, when attempt is set, and fails the step without one.
func (deps CompositionExecutorDeps) execLLM(
	ctx context.Context, step *composition.Step, input json.RawMessage, attempt *llmAttempt,
) (json.RawMessage, []types.Message, error) {
	provider, err := deps.stepProvider(step)
	if err != nil {
		return nil, nil, err
	}
	turnState := deps.stepTurnState(step)
	message, err := deps.fillPrompt(step, input, turnState)
	if err != nil {
		return nil, nil, err
	}
	promptStage := NewPromptAssemblyStageWithTurnState(
		deps.PromptRegistry, step.PromptTask, deps.BaseVariables, turnState,
	).WithModel(provider.Model())
	templateStage := NewTemplateStageWithTurnState(deps.Emitter, turnState)

	cfg, err := deps.stepProviderConfig(step, provider)
	if err != nil {
		return nil, nil, err
	}

	attempt.configure(cfg)
	if attempt != nil && attempt.holds != nil && deps.keepsHolds() {
		// What the call waits for is kept once the run has paused (HoldRecorder).
		cfg.KeepHold = func(context.Context, string, *tools.PendingToolInfo) error { return nil }
	}

	policy := stepToolPolicy(step, deps.ToolPolicy, deps.Limits)
	deps.narrowToPrompt(step, policy)
	limit := policy.MaxRounds
	reply, err := attempt.goOn(policy)
	if err != nil {
		return nil, nil, stepFailure(step, err)
	}
	if reply != nil {
		out, replyErr := responseToJSON(&Response{Content: reply.GetContent()}, step.OutputSchema != "", step.ID)
		return out, attempt.transcript(), replyErr
	}

	// toolScopeStage runs after PromptAssemblyStage and replaces the prompt
	// template's tools with the step's.
	toolsOverride := &toolScopeStage{
		turnState: turnState, step: step, blocked: deps.blockedTools(step), registry: deps.ToolRegistry,
	}

	provStage := deps.stepProviderStage(step, provider, policy, cfg, turnState)

	pipe, err := NewPipelineBuilderWithConfig(deps.stepPipelineConfig()).
		Chain(promptStage, templateStage, toolsOverride, provStage).Build()
	if err != nil {
		return nil, nil, fmt.Errorf("building sub-pipeline: %w", err)
	}

	userMsg := types.Message{Role: core.RoleUser, Content: message}
	res, err := pipe.ExecuteSync(ctx, attempt.input(&userMsg)...)
	var rounds *core.MaxRoundsError
	if errors.As(err, &rounds) {
		rounds.Rounds = limit // a loop that went on had only what was left of it
	}
	if res != nil {
		// The step spent this and its calls presented these, whether or not
		// the step then failed.
		deps.collect(newMessages(res.Messages, res.PendingTools))
		deps.collected.addCost(core.MessagesCost(res.Messages))
	}
	// A turn that failed kept its messages to itself: its error has them, and
	// what they cost.
	deps.collect(newMessages(core.FailedTurnMessages(err), nil))
	deps.collected.addCost(core.TurnCost(err))
	// A caller cancel is silent in the sub-pipeline: it ends with whatever it
	// produced, which may be nothing or a partial turn. Report the cancel
	// itself, so the caller can tell it from a failed step.
	// A real sub-pipeline error that arrives with the cancel is kept alongside
	// it, and a round stop among them still names the agent step's limit.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, nil, stepFailure(step, errors.Join(ctxErr, err))
	}
	if err != nil {
		return nil, nil, stepFailure(step, err)
	}
	// Without an error ExecuteSync always returns a result.
	if len(res.PendingTools) > 0 {
		return nil, res.Messages, attempt.hold(res.PendingTools)
	}
	// Defensive: the provider stage emits an assistant reply whenever it ends
	// without an error or a held tool call, so this is not reached through
	// the stages execLLM builds.
	if res.Response == nil {
		return nil, nil, errors.New("sub-pipeline produced no response")
	}
	out, err := responseToJSON(res.Response, step.OutputSchema != "", step.ID)
	return out, res.Messages, err
}

// narrowToPrompt lowers policy's round limit to the prompt's, where pack limits count: a
// loop that goes on has what is left of the lower one, and does not start it afresh.
func (deps CompositionExecutorDeps) narrowToPrompt(step *composition.Step, policy *pipeline.ToolPolicy) {
	cfg, err := deps.PromptRegistry.LoadConfig(step.PromptTask)
	if err != nil || cfg.Spec.ToolPolicy == nil || !policy.UsePackLimits {
		return
	}
	if rounds := packspec.Deref(cfg.Spec.ToolPolicy.MaxRounds, 0); rounds > 0 && rounds < policy.MaxRounds {
		policy.MaxRounds = rounds
	}
}

// fillPrompt gives the step's turn the variables of its prompt that input fills, and
// returns the step's user message. A prompt that does not load fails the step later, with
// what is wrong with it.
func (deps CompositionExecutorDeps) fillPrompt(
	step *composition.Step, input json.RawMessage, turnState *TurnState,
) (message string, err error) {
	var variables []prompt.VariableMetadata
	if cfg, loadErr := deps.PromptRegistry.LoadConfig(step.PromptTask); loadErr == nil {
		variables = cfg.Spec.Variables
	}
	filled, message, err := bindStepInput(step, variables, input)
	core.SetInputVariables(turnState, filled)
	return message, err
}

// newMessages are the messages a step's sub-pipeline added, without the calls
// still waiting for an answer: the conversation makes those itself.
func newMessages(msgs []types.Message, pending []tools.PendingToolExecution) []types.Message {
	var added []types.Message
	for i := range msgs {
		if !core.IsNewMessage(&msgs[i]) {
			continue
		}
		msg := msgs[i]
		msg.ToolCalls = slices.DeleteFunc(slices.Clone(msg.ToolCalls), func(tc types.MessageToolCall) bool {
			return slices.ContainsFunc(pending, func(p tools.PendingToolExecution) bool { return p.CallID == tc.ID })
		})
		added = append(added, msg)
	}
	return added
}

// stepPipelineConfig is the config of a prompt or agent step's sub-pipeline:
// the defaults, with IdleTimeout when set.
func (deps CompositionExecutorDeps) stepPipelineConfig() *PipelineConfig {
	cfg := DefaultPipelineConfig()
	if deps.IdleTimeout != nil {
		cfg.IdleTimeout = *deps.IdleTimeout
	}
	return cfg
}

// approvalHeldError fails a step whose tool call is held for an approval the
// step cannot wait for. It matches ErrCompositionToolNeedsApproval, and the
// engine does not retry it (engine.NonRetryable): another attempt repeats the
// step's rounds and meets the same hold.
type approvalHeldError struct {
	tool string
}

// Error names the held tool.
func (e *approvalHeldError) Error() string {
	return fmt.Sprintf("tool %q: %v", e.tool, ErrCompositionToolNeedsApproval)
}

// Unwrap returns ErrCompositionToolNeedsApproval.
func (e *approvalHeldError) Unwrap() error { return ErrCompositionToolNeedsApproval }

// NonRetryable implements engine.NonRetryable.
func (e *approvalHeldError) NonRetryable() bool { return true }

// toolStepHeldError fails a tool step whose tool held the call for approval.
// It reads and matches as the error it wraps, and the engine does not retry
// it (engine.NonRetryable).
type toolStepHeldError struct {
	err error
}

// Error returns the wrapped error's message.
func (e *toolStepHeldError) Error() string { return e.err.Error() }

// Unwrap returns the wrapped error.
func (e *toolStepHeldError) Unwrap() error { return e.err }

// NonRetryable implements engine.NonRetryable.
func (e *toolStepHeldError) NonRetryable() bool { return true }

// stepFailure is the error a prompt or agent step's sub-pipeline ended with.
// An agent step whose tool loop reached its round limit fails with an
// agentStepRoundsError, which names the agent step's limit (RFC 0020). The
// step's name is not added: the engine adds it to every step's error.
//
// One whose prompt cannot be filled is not retried: another attempt has the same values.
func stepFailure(step *composition.Step, err error) error {
	if errors.Is(err, ErrTemplateUnresolved) || errors.Is(err, prompt.ErrVariableNotInEnum) {
		return &stepInputError{err: err}
	}
	var maxRounds *MaxRoundsError
	if step.Kind == composition.KindAgent && errors.As(err, &maxRounds) {
		return &agentStepRoundsError{err: err}
	}
	return err
}

// agentStepRoundsError ends an agent step whose tool loop reached its round
// limit. It unwraps to the step's *MaxRoundsError, so it matches
// ErrMaxRoundsExceeded and limits.ErrBudgetExhausted as that does, and
// reports limits.LimitAgentStepMaxRounds as the limit it stopped at.
type agentStepRoundsError struct {
	err error
}

// Error returns the sub-pipeline error's message, as the step's other
// failures read.
func (e *agentStepRoundsError) Error() string { return e.err.Error() }

// Unwrap returns the sub-pipeline's error.
func (e *agentStepRoundsError) Unwrap() error { return e.err }

// ExhaustedLimit returns limits.LimitAgentStepMaxRounds.
func (e *agentStepRoundsError) ExhaustedLimit() string { return limits.LimitAgentStepMaxRounds }

// stepProviderStage builds a prompt or agent step's provider stage, counting
// its tool calls in ToolCallRecorder when one is set.
func (deps CompositionExecutorDeps) stepProviderStage(
	step *composition.Step, provider providers.Provider, policy *pipeline.ToolPolicy,
	cfg *ProviderConfig, turnState *TurnState,
) *ProviderStage {
	provStage := NewProviderStageWithTurnState(
		provider, deps.ToolRegistry, policy, cfg, deps.Emitter, deps.stepHooks(step), turnState,
	)
	if deps.ToolCallRecorder != nil {
		provStage.SetWorkflowStateResolver(stepResolver(deps.ToolCallRecorder))
	}
	return provStage
}

// stepHooks is the hook registry step runs: its prompt task's own, else the
// shared one.
func (deps CompositionExecutorDeps) stepHooks(step *composition.Step) *hooks.Registry {
	if deps.StepHookRegistry != nil {
		if r := deps.StepHookRegistry(step.PromptTask); r != nil {
			return r
		}
	}
	return deps.HookRegistry
}

// responseFormat builds a structured-output ResponseFormat from the step's
// output_schema via the injected resolver. Returns nil when no schema is set or
// no resolver is configured (Plan 3 wires the real resolver).
func (deps CompositionExecutorDeps) responseFormat(step *composition.Step) (*providers.ResponseFormat, error) {
	if step.OutputSchema == "" || deps.SchemaResolver == nil {
		return nil, nil //nolint:nilnil // "no response format" is a valid, expected result
	}
	raw, err := deps.SchemaResolver(step.OutputSchema)
	if err != nil {
		return nil, fmt.Errorf("resolving output_schema %q: %w", step.OutputSchema, err)
	}
	if len(raw) == 0 {
		return nil, nil //nolint:nilnil // resolver declined; no response format
	}
	// A foreach iteration's ID, "builds[api]", is not a schema name a provider
	// accepts, and its schema is every iteration's: name it after the foreach.
	schemaName, _, _ := strings.Cut(step.ID, "[")
	return &providers.ResponseFormat{
		Type:       providers.ResponseFormatJSONSchema,
		JSONSchema: raw,
		SchemaName: schemaName,
		Strict:     true,
	}, nil
}

// stepInputToText turns the engine-resolved JSON input into the sub-pipeline's
// user-message text. A JSON string becomes its unquoted value; anything else is
// passed through as compact JSON. nil/`null` becomes empty.
func stepInputToText(input json.RawMessage) string {
	if len(input) == 0 || string(input) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(input, &s); err == nil {
		return s
	}
	return string(input)
}

// responseToJSON returns the sub-pipeline response as JSON.
//
// When structured is true (the step declared an output_schema), content that is
// already valid JSON is passed through as-is — the provider was instructed to
// return structured JSON and the raw payload must be preserved.
//
// When structured is false (a plain text step), the content is always
// JSON-encoded as a string, even if it happens to be valid JSON (e.g. the
// literal "null", "42", or "true"). This prevents ambiguity in downstream
// ${step.output} resolution where a bare JSON primitive would be
// indistinguishable from a structured value.
func responseToJSON(resp *Response, structured bool, stepID string) (json.RawMessage, error) {
	if structured {
		if json.Valid([]byte(resp.Content)) {
			return json.RawMessage(resp.Content), nil
		}
		// The step declared an output_schema but the provider returned content
		// that is not valid JSON (e.g. a provider that doesn't enforce structured
		// output, or wrapped the JSON in prose/markdown fences). It's encoded as a
		// plain string below, so downstream ${stepID.output.field} references will
		// not resolve — warn so this isn't silently invisible.
		logger.Warn("composition step declared output_schema but provider returned non-JSON content; "+
			"structured output may not have taken effect (downstream ${...output.field} refs will not resolve)",
			"step", stepID)
	}
	enc, err := json.Marshal(resp.Content)
	if err != nil {
		return nil, fmt.Errorf("encoding response: %w", err)
	}
	return enc, nil
}
