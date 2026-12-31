package stage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"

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
	joined  []string         // the IDs of members, in the order they were first due
	waiting []waitingCall    // for a decision
	gates   int              // the calls of the gate so far
	output  json.RawMessage  // the last proposal the board took
	causes  map[string]error // by the ID of the member that was lost, or "" for the team
	broken  error            // why the team cannot be run on

	changed chan struct{}
}

// runTeam runs a team step.
func (deps *CompositionExecutorDeps) runTeam(
	ctx context.Context, run *compositionRun, a *engine.Attempt, answered *waitingCalls,
) (json.RawMessage, error) {
	r := &teamRun{
		attempt: a, runs: run, id: deps.CallOrigin.StepAttempt, limit: deps.Limits.EffectiveTeamConcurrency(),
		running: map[string]context.CancelFunc{}, members: map[string]*teamMember{}, causes: map[string]error{},
		changed: make(chan struct{}, 1),
	}
	board := deps.TeamBoard
	if board == nil {
		r.journal = team.NewMemoryJournal()
		board = team.NewBoard(r.journal)
	}
	r.board = &notedBoard{Board: board, note: r.note}
	own := *deps
	catalog, err := own.teamCatalog(r.board, board)
	if err != nil {
		return nil, err
	}
	own.ToolCatalog, own.ToolCatalogSource = catalog, nil
	r.deps = &own
	if answered == nil || answered.Team == nil {
		if err := r.board.Create(ctx, r.id, r.config()); err != nil {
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
	return r.run(ctx)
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
		MaxMembers: max(r.deps.Limits.EffectiveTeamMembers(), len(step.Start)),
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
		r.output = cmd.Output
	}
	r.enqueue(res.Wake)
	for i := range res.Stop {
		if stop := r.running[res.Stop[i].ID]; stop != nil && res.Stop[i].ID != cmd.Member {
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
	var members sync.WaitGroup
	defer func() {
		stop()
		members.Wait()
	}()
	for {
		end, err := r.ended(ctx)
		switch {
		case err != nil:
			return nil, r.abandon(ctx, err)
		case end != nil:
			members.Wait() // what they spent counts, and what they did
			if err := r.failure(); err != nil {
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
		kind, why = team.EndCanceled, err
		if cause := context.Cause(ctx); !errors.Is(cause, err) {
			why = errors.Join(err, cause)
		}
	}
	_, _ = r.board.Apply(context.WithoutCancel(ctx), r.id, &team.Command{
		ID: r.id + "/end", Kind: team.DoEnd, End: &team.End{Kind: kind, Reason: why.Error()},
	}) // the step fails with why, whether or not the board can keep it
	return why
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
			return r.pause(ctx)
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
			ID: r.id + "/budget", Kind: team.DoEnd, End: &team.End{Kind: team.EndBudget, Reason: err.Error()},
		})
	default:
		r.cause(m.id, err)
		r.tell(ctx, err, &team.Command{
			ID: fmt.Sprintf("%s/lost-%s-%d", r.id, m.id, m.number), Kind: team.DoGone,
			Member: m.id, Number: m.number, Lost: true, Reason: err.Error(),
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
	_, _ = r.board.Apply(context.WithoutCancel(ctx), r.id, &team.Command{
		ID: r.id + "/resumed", Kind: team.DoResumed,
	}) // it only tells the board that it can forget the team
	r.mu.Lock()
	defer r.mu.Unlock()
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
