package stage

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/engine"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamtools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/toolset"
)

// ErrTeamStalled fails a team step in which every member waits and nothing can wake one
// (RFC 0022).
var ErrTeamStalled = errors.New("the team stalled")

// errTeamWaits fails a team in which nobody can go on until a call is decided.
var errTeamWaits = errors.New("the team waits for a decision on a tool call, which this executor cannot wait for")

// errNoBoard refuses stored conversations of a team whose board ends with the run: they would
// be of a team that no longer exists.
var errNoBoard = errors.New("a team whose members' conversations the host keeps needs a board of the host too")

// teamRun runs one execution of a team step in this process: it starts the members that are
// due, and ends when the board says that the team has.
type teamRun struct {
	deps    *CompositionExecutorDeps
	attempt *engine.Attempt
	runs    *compositionRun // that the step is part of
	id      string
	board   team.Board
	journal team.Journal // of a board that is the run's own, or nil
	pauses  int          // the times the team has waited for a decision before
	limit   int          // the members that run at once

	mu      sync.Mutex
	queue   []team.Due                    // the members to start, in the order they became due
	running map[string]context.CancelFunc // by member ID
	members map[string]*teamMember
	numbers map[string]int           // of the last start of each member
	decided map[string]*approvedCall // by the board's ID
	working int                      // how many of decided run now
	gated   json.RawMessage          // the output of a gate that was approved on the board and run elsewhere
	work    sync.WaitGroup           // the calls of decided that run
	ctx     context.Context          //nolint:containedctx // of the run, for those calls
	joined  []string                 // the IDs of members, in the order they were first due
	waiting []waitingCall            // for a decision
	gates   int                      // the number of the last proposal the board took
	output  json.RawMessage          // the last proposal the board took
	causes  map[string]error         // by the ID of the member that was lost, or "" for the team
	dropped []string                 // the messages that the board has said are unanswered
	broken  error                    // why the team cannot be run on
	bill    *memberBill              // of the member that a host runs here, nil without a ledger
	over    bool                     // a member that a host has run here ended it
	record  TeamRecord

	changed chan struct{}
}

// runTeam runs a team step, or goes on with a team that waited.
func (deps *CompositionExecutorDeps) runTeam(
	ctx context.Context, run *compositionRun, a *engine.Attempt, answered *waitingCalls,
) (json.RawMessage, error) {
	if err := deps.checkTeam(a); err != nil {
		return nil, err
	}
	r := deps.newTeamRun(ctx, run, a)
	board := deps.TeamBoard
	if board == nil {
		r.journal = team.NewMemoryJournal()
		board = team.NewBoard(r.journal)
	}
	if w, ok := board.(team.Watcher); ok {
		r.board = board
		defer w.Watch(r.id, r.note)()
	} else {
		r.board = &notedBoard{Board: board, note: r.note}
	}
	if err := r.equip(board); err != nil {
		return nil, err
	}
	out, err := r.begin(ctx, answered)
	r.keepRecord(ctx)
	if !errors.As(err, new(*callsPendingError)) {
		r.runs.giveUp(r.waiting, "the team ended without it")
	}
	return out, err
}

// checkTeam checks what a team needs, before any member starts.
func (deps *CompositionExecutorDeps) checkTeam(a *engine.Attempt) error {
	err := errors.Join(deps.checkTeamTools(), deps.checkGoal(a))
	if (deps.TeamConversations != nil || deps.TeamHost != nil) && deps.TeamBoard == nil {
		err = errors.Join(err, errNoBoard)
	}
	if deps.TeamHost != nil && deps.TeamConversations == nil {
		err = errors.Join(err, errNoConversations)
	}
	if err != nil {
		return &stepInputError{err: err}
	}
	return nil
}

var errNoConversations = errors.New("TeamHost needs TeamConversations")

// newTeamRun is the team of an attempt, without a board yet.
func (deps *CompositionExecutorDeps) newTeamRun(
	ctx context.Context, run *compositionRun, a *engine.Attempt,
) *teamRun {
	return &teamRun{
		deps: deps, attempt: a, runs: run, id: deps.CallOrigin.StepAttempt,
		limit:   deps.Limits.EffectiveTeamConcurrency(),
		running: map[string]context.CancelFunc{}, members: map[string]*teamMember{},
		numbers: map[string]int{}, decided: map[string]*approvedCall{}, ctx: ctx, causes: map[string]error{},
		changed: make(chan struct{}, 1),
	}
}

// equip gives the members the team's tools, on r.board. host is the board without what r put
// around it.
func (r *teamRun) equip(host team.Board) error {
	own := *r.deps
	catalog, err := own.teamCatalog(r.board, host)
	if err != nil {
		return err
	}
	own.ToolCatalog, own.ToolCatalogSource = catalog, nil
	r.deps = &own
	return nil
}

// begin makes the team, or has it as it was when it paused for answered, and runs it.
func (r *teamRun) begin(ctx context.Context, answered *waitingCalls) (json.RawMessage, error) {
	if answered == nil || answered.Team == nil {
		if err := r.board.Create(ctx, r.id, r.config()); err != nil {
			return nil, err
		}
		if err := r.askAgain(ctx); err != nil {
			return nil, err
		}
		return r.run(ctx)
	}
	r.pauses = answered.Pause
	if r.journal != nil {
		if err := r.journal.Append(ctx, r.id, 0, answered.Team.Entries); err != nil {
			return nil, err
		}
	}
	if err := r.restore(ctx, answered); err != nil {
		return nil, err
	}
	if err := r.askAgain(ctx); err != nil {
		return nil, err
	}
	return r.run(ctx)
}

// checkTeamTools refuses tools of the host that a pack's own, or a team's, would be taken for.
func (deps *CompositionExecutorDeps) checkTeamTools() error {
	catalog := deps.catalog()
	for _, name := range deps.TeamTools {
		if strings.HasPrefix(name, composition.TeamToolPrefix) || catalog != nil && catalog.HasPackTool(name) {
			return fmt.Errorf("the host's tool %q for teams has a name that the pack or the runtime uses", name)
		}
	}
	return nil
}

// checkGoal checks the goal against the prompt of every role, before any member starts.
func (deps *CompositionExecutorDeps) checkGoal(a *engine.Attempt) error {
	for _, role := range a.Step.Roles {
		cfg, err := deps.PromptRegistry.LoadConfig(role)
		if err != nil {
			return fmt.Errorf("role %q: %w", role, err)
		}
		filled, _, err := bindStepInput(&composition.Step{Input: a.Step.Goal}, cfg.Spec.Variables, a.Input)
		if err != nil {
			return fmt.Errorf("role %q: %w", role, err)
		}
		vars := deps.teamVariables()
		maps.Copy(vars, filled)
		if _, err := deps.PromptRegistry.LoadTemplate(role, vars, ""); err != nil {
			return fmt.Errorf("role %q: %w", role, err)
		}
	}
	return nil
}

// teamVariables are those that the prompts of a team's roles are filled with, beside the goal.
func (deps *CompositionExecutorDeps) teamVariables() map[string]string {
	vars := map[string]string{}
	maps.Copy(vars, deps.BaseVariables)
	if deps.ParentTurnState != nil {
		maps.Copy(vars, deps.ParentTurnState.Variables)
	}
	return vars
}

// teamCatalog is the session's catalog with the team's tools on noted, which is what the
// members use for board.
func (deps *CompositionExecutorDeps) teamCatalog(noted, board team.Board) (*toolset.Catalog, error) {
	catalog := deps.catalog()
	if catalog == nil {
		var err error
		if catalog, err = toolset.NewCatalog(registrySources(deps.ToolRegistry)); err != nil {
			return nil, err
		}
	}
	cfg := teamtools.CapabilityConfig{Board: noted}
	cfg.Tools, _ = board.(teamtools.ToolProvider)
	return catalog.WithCapability(teamtools.NewCapability(cfg))
}

// registrySources are the tools of a registry, for a session without a catalog.
func registrySources(registry *tools.Registry) toolset.Sources {
	var src toolset.Sources
	if registry == nil {
		return src
	}
	for _, name := range registry.List() {
		src.HostTools = append(src.HostTools, registry.Get(name))
	}
	src.Executors = registry.Executors()
	return src
}

// config is the team as its step has it.
func (r *teamRun) config() *team.Config {
	step := r.attempt.Step
	cfg := &team.Config{
		Goal: r.attempt.Input, Start: step.Start, Gated: r.attempt.Gate != nil,
	}
	if r.deps.Limits.TeamMembers > 0 || team.IsNewBoard(r.deps.TeamBoard) { // or else the host's board says
		cfg.MaxMembers = max(r.deps.Limits.EffectiveTeamMembers(), len(step.Start))
	}
	if step.Organize != nil {
		cfg.Organize = *step.Organize
	}
	for _, name := range step.Roles {
		role := team.Role{Name: name}
		if prompt, err := r.deps.PromptRegistry.LoadConfig(name); err == nil {
			role.Description = prompt.Spec.Description
		}
		cfg.Roles = append(cfg.Roles, role)
	}
	return cfg
}

// notedBoard is a board that has its team's runner told what came of each command.
type notedBoard struct {
	team.Board
	note func(cmd *team.Command, res *team.Result)
}

// Apply implements team.Board.
func (b *notedBoard) Apply(ctx context.Context, id string, cmd *team.Command) (*team.Result, error) {
	res, err := b.Board.Apply(ctx, id, cmd)
	if err == nil {
		b.note(cmd, res)
	}
	return res, err
}

// note takes up what a command came to: members to start, and members to stop. A member that
// ends the team, or its own part in it, is at the end of its turn, and is left to come to it.
func (r *teamRun) note(cmd *team.Command, res *team.Result) {
	r.mu.Lock()
	if res.Gate {
		r.output, r.gates = cmd.Output, res.Proposal
	}
	r.record.note(cmd, res)
	r.dropped = append(r.dropped, res.Unanswered...)
	if cmd.Kind == team.DoStart && res.Number > 0 {
		r.numbers[cmd.Member] = max(r.numbers[cmd.Member], res.Number)
	}
	if cmd.Kind == team.DoDecide && cmd.Target != "" && res.Refused == "" && cmd.Decision.Runs() {
		r.runDecided(cmd.Target)
	}
	r.enqueue(res.Wake)
	by := cmd.Member
	if cmd.Kind.ByHost() {
		by = "" // it is whom the host does it to
	}
	for i := range res.Stop {
		if stop := r.running[res.Stop[i].ID]; stop != nil && res.Stop[i].ID != by {
			stop()
		}
	}
	r.mu.Unlock()
	r.wake()
}

// enqueue adds members that are not to be started already. r is locked.
func (r *teamRun) enqueue(due []team.Due) {
	for _, d := range due {
		same := func(q team.Due) bool { return q.Member == d.Member }
		if d.Member == "" {
			continue
		}
		if !slices.Contains(r.joined, d.Member) {
			r.joined = append(r.joined, d.Member)
		}
		r.record.member(d.Member, d.Role)
		if i := slices.IndexFunc(r.queue, same); i >= 0 {
			r.queue[i].Number = max(r.queue[i].Number, d.Number)
			continue
		}
		r.queue = append(r.queue, d)
	}
}

// wake has run look at the team again.
func (r *teamRun) wake() {
	select {
	case r.changed <- struct{}{}:
	default: // it is to look already
	}
}

func (r *teamRun) run(ctx context.Context) (json.RawMessage, error) {
	ctx, stop := context.WithCancel(ctx)
	r.mu.Lock()
	r.ctx = ctx
	r.mu.Unlock()
	var members sync.WaitGroup
	defer func() {
		stop()
		members.Wait()
		r.work.Wait()
	}()
	for {
		end, err := r.ended(ctx)
		switch {
		case err != nil:
			return nil, r.abandon(ctx, err)
		case end != nil:
			members.Wait() // what they spent counts, and what they did
			if err := r.wrapUp(ctx, end, stop); err != nil {
				return nil, err // the last reply was not handed over
			}
			return r.outcome(ctx, end)
		}
		if err := r.launch(ctx, &members); err != nil {
			if errors.As(err, new(*callsPendingError)) && ctx.Err() == nil {
				return nil, err // the team waits: it has not ended
			}
			return nil, r.abandon(ctx, err)
		}
		select {
		case <-r.changed:
		case <-ctx.Done():
			return nil, r.abandon(ctx, ctx.Err())
		}
	}
}

// wrapUp hands over what is left of a team that ended as end, and has the calls that still run
// stopped.
func (r *teamRun) wrapUp(ctx context.Context, end *team.End, stop context.CancelFunc) error {
	failed := r.failure()
	if failed == nil {
		failed = r.lastReplies(ctx, end)
	}
	stop()
	r.work.Wait()
	return cmp.Or(failed, r.failure())
}

// ended is how the team ended, or nil, and the error that keeps it from being run on.
func (r *teamRun) ended(ctx context.Context) (*team.End, error) {
	if err := r.failure(); err != nil {
		return nil, err
	}
	return r.board.Ended(ctx, r.id)
}

func (r *teamRun) failure() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.broken
}

// abandon ends a team that is not run on, and returns why. A run that was canceled says so,
// whatever that made of the team first.
func (r *teamRun) abandon(ctx context.Context, why error) error {
	kind := team.EndFailed
	if err := ctx.Err(); err != nil {
		if r.pauses > 0 {
			defer r.interrupted(context.WithoutCancel(ctx)) // it can be gone on with from where it waited
		}
		kind, why = team.EndCanceled, err
		if cause := context.Cause(ctx); !errors.Is(cause, err) {
			why = errors.Join(err, cause)
		}
		if r.pauses > 0 {
			return why
		}
	}
	_, _ = r.board.Apply(context.WithoutCancel(ctx), r.id, &team.Command{
		ID: r.id + "/end", Kind: team.DoEnd, End: &team.End{Kind: kind, Reason: why.Error()},
	}) // the step fails with why, whether or not the board can keep it
	return why
}

// interrupted has the members that ran be due again.
func (r *teamRun) interrupted(ctx context.Context) {
	r.mu.Lock()
	var cut []team.Member
	for id := range r.running {
		cut = append(cut, team.Member{ID: id, Number: r.numbers[id]})
	}
	r.mu.Unlock()
	for _, m := range cut {
		_, _ = r.board.Apply(ctx, r.id, &team.Command{
			ID:   fmt.Sprintf("%s/cut-%s-%d", r.id, m.ID, m.Number),
			Kind: team.DoGone, Member: m.ID, Number: m.Number, Reason: "the turn was canceled",
		}) // or its host reports it
	}
}

// tell gives the board a command of the runner's own, for what why did. The team cannot be
// run on when the board does not take it.
func (r *teamRun) tell(ctx context.Context, why error, cmd *team.Command) {
	if _, err := r.board.Apply(ctx, r.id, cmd); err != nil && !isOver(err) && ctx.Err() == nil {
		r.fail(errors.Join(why, &boardError{err: err}))
	}
}

// fail has the step fail with err.
func (r *teamRun) fail(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.broken == nil {
		r.broken = err
	}
}

// isOver reports whether err is the board's for a start of a member, or a team, that is over.
func isOver(err error) bool {
	return errors.Is(err, team.ErrStale) || errors.Is(err, team.ErrEnded) || errors.Is(err, team.ErrNotMember) ||
		errors.Is(err, errLeft)
}

// launch starts the members that are due, as many as may run at once.
func (r *teamRun) launch(ctx context.Context, members *sync.WaitGroup) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.broken != nil {
		return r.broken // since run looked
	}
	if len(r.queue) == 0 && len(r.running) == 0 {
		due, err := r.board.Due(ctx, r.id)
		if err != nil {
			return err
		}
		if len(due) == 0 {
			if err := r.pause(ctx); err != nil {
				return err
			}
		}
		r.enqueue(due)
	}
	for len(r.running) < r.limit {
		due := r.next()
		if due == nil {
			return nil
		}
		m := r.members[due.Member]
		if m == nil {
			m = r.newMember(due)
			r.members[due.Member] = m
		}
		own, stop := context.WithCancel(ctx)
		r.running[due.Member] = stop
		members.Add(1)
		go func() {
			defer members.Done()
			defer stop()
			r.stopped(own, m, m.run(own, due.Number))
		}()
	}
	return nil
}

// next takes the first member off the queue that does not run, or nil. One that was started
// since it was queued has been told what it was queued for. r is locked.
func (r *teamRun) next() *team.Due {
	r.queue = slices.DeleteFunc(r.queue, func(d team.Due) bool {
		m := r.members[d.Member]
		return r.running[d.Member] == nil && m != nil && d.Number < m.number
	})
	i := slices.IndexFunc(r.queue, func(d team.Due) bool { return r.running[d.Member] == nil })
	if i < 0 {
		return nil
	}
	due := r.queue[i]
	r.queue = slices.Delete(r.queue, i, i+1)
	return &due
}

// stopped takes note of a member that runs no more, and why when it failed.
func (r *teamRun) stopped(ctx context.Context, m *teamMember, err error) {
	var broken *boardError
	switch {
	case err == nil, isOver(err), ctx.Err() != nil:
	case errors.As(err, &broken):
		r.fail(err)
	case endsTeam(err):
		r.cause("", err)
		r.tell(ctx, err, &team.Command{
			ID: r.id + "/budget", Kind: team.DoEnd,
			End: &team.End{Kind: team.EndBudget, Reason: err.Error(), Cause: causeOf(err)},
		})
	default:
		r.cause(m.id, err)
		r.tell(ctx, err, &team.Command{
			ID: fmt.Sprintf("%s/lost-%s-%d", r.id, m.id, m.number), Kind: team.DoGone,
			Member: m.id, Number: m.number, Lost: true, Reason: err.Error(), Cause: causeOf(err),
		})
	}
	r.mu.Lock()
	delete(r.running, m.id)
	r.mu.Unlock()
	r.wake()
}

func (r *teamRun) cause(of string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.causes[of] = err
}

// endsTeam reports whether err is a limit of the whole run. A member that reaches one of its
// own, its rounds, is lost, and the others go on.
func endsTeam(err error) bool {
	var rounds *core.MaxRoundsError
	return errors.Is(err, limits.ErrBudgetExhausted) && !errors.As(err, &rounds)
}

// outcome is the step's, by how the team ended.
func (r *teamRun) outcome(ctx context.Context, end *team.End) (json.RawMessage, error) {
	r.readRecord(ctx, end)
	_, _ = r.board.Apply(context.WithoutCancel(ctx), r.id, &team.Command{
		ID: r.id + "/resumed", Kind: team.DoResumed,
	}) // it only tells the board that it can forget the team
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.causes) == 0 && end.Cause != nil { // another process had the error
		r.causes[""] = &recordedFailure{outcome: &stepOutcome{
			Error: end.Reason, Final: end.Cause.Final, Budget: end.Cause.Budget, Limit: end.Cause.Limit,
		}}
	}
	switch end.Kind { //nolint:exhaustive // EndFailed is the rest
	case team.EndAccepted:
		return end.Output, nil
	case team.EndStalled:
		return nil, fmt.Errorf("%w: %s", ErrTeamStalled, end.Reason)
	case team.EndDenied:
		return nil, &toolStepHeldError{err: fmt.Errorf("exit gate: %s", end.Reason)} // not retried
	case team.EndCanceled:
		return nil, context.Canceled
	case team.EndBudget:
		if err := r.causes[""]; err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("the team: %w: %s", limits.ErrBudgetExhausted, end.Reason)
	default:
		return nil, &teamFailure{reason: end.Reason, causes: r.failedBy()}
	}
}

// causeOf is what of err its words do not say, or nil.
func causeOf(err error) *team.Cause {
	failed := outcomeOf(err)
	if !failed.Final && !failed.Budget && failed.Limit == "" {
		return nil
	}
	return &team.Cause{Final: failed.Final, Budget: failed.Budget, Limit: failed.Limit}
}

// failedBy are the errors that a failed team can be matched by: that of its gate, or of its
// lead.
func (r *teamRun) failedBy() []error {
	var causes []error
	for _, of := range []string{"", r.lead()} {
		if err := r.causes[of]; err != nil {
			causes = append(causes, err)
		}
	}
	return causes
}

func (r *teamRun) lead() string { return r.attempt.Step.Start[0] + "-1" }

// teamFailure is the error of a team that failed.
type teamFailure struct {
	reason string
	causes []error
}

func (e *teamFailure) Error() string { return "the team failed: " + e.reason }

// Unwrap returns what it failed by.
func (e *teamFailure) Unwrap() []error { return e.causes }

// boardError is a host's board, or what takes its members' replies, that failed. No member is
// to blame for it, and the team cannot be run on.
type boardError struct{ err error }

func (e *boardError) Error() string { return "running the team: " + e.err.Error() }

// Unwrap returns the host's error.
func (e *boardError) Unwrap() error { return e.err }
