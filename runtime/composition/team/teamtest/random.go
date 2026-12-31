package teamtest

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
)

const (
	randomTeams    = 40
	randomCommands = 150
	maxWorkers     = 8
)

// runRandomTeams sends teams commands at random. Whatever they do, a task has one holder,
// nobody waits for ever.
func runRandomTeams(t *testing.T, newBoard func(t *testing.T) team.Board) {
	const withGate, selfOrganized = 2, 3 // one team in so many
	for seed := range uint64(randomTeams) {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			r := rand.New(rand.NewPCG(seed, 0)) //nolint:gosec // a test that repeats
			cfg := config(lead, worker, worker, worker)
			cfg.Gated, cfg.MaxMembers = seed%withGate == 0, maxWorkers
			if seed%selfOrganized == 0 {
				cfg.Organize = team.OrganizeSelf
			}
			p := newPlay(t, newBoard(t), cfg)
			for range randomCommands {
				if p.ended() != nil {
					break
				}
				doSomething(r, p)
			}
			checkTasks(p)
			running := map[string]bool{}
			for name := range p.number {
				running[name] = true
			}
			checkEnds(p, running)
		})
	}
}

// doSomething starts members, and has one of them, or the host, do something.
func doSomething(r *rand.Rand, p *play) {
	p.t.Helper()
	startSome(r, p)
	cmd := randomCommand(r, p)
	if _, err := p.try(cmd); err != nil && !isRuleError(err) {
		p.t.Fatalf("%+v: %v", cmd, err)
	}
}

// isRuleError reports whether err is what a command at the wrong time comes to.
func isRuleError(err error) bool {
	return errors.Is(err, team.ErrStale) || errors.Is(err, team.ErrEnded) || errors.Is(err, team.ErrBadCommand)
}

// startSome starts most of the members that are due.
func startSome(r *rand.Rand, p *play) {
	const oneIn = 3
	for _, due := range p.due() {
		if r.IntN(oneIn) > 0 {
			p.start(due.Member)
		}
	}
}

func pick[T any](r *rand.Rand, from []T) T { return from[r.IntN(len(from))] }

func randomCommand(r *rand.Rand, p *play) team.Command {
	names := []string{leadID}
	for i := range maxWorkers {
		if name := fmt.Sprintf("%s-%d", worker, i+1); p.number[name] > 0 {
			names = append(names, name)
		}
	}
	posts := []string{"none"}
	for _, post := range p.read(&team.Query{}) { //nolint:gocritic // a copy of a post is cheap here
		posts = append(posts, post.ID)
	}
	const tool, atOnce = "search", 2
	cmd := pick(r, []team.Command{
		{Kind: team.DoPause}, {Kind: team.DoPause}, {Kind: team.DoPause},
		{Kind: team.DoPost, Post: &team.NewPost{Type: team.Task, Body: someTask}},
		{Kind: team.DoPost, Post: &team.NewPost{
			Type: team.Finding, Body: "So.", Cites: []team.Cite{{Kind: team.CitePost, ID: pick(r, posts)}},
		}},
		{Kind: team.DoClaim, Target: pick(r, posts)}, {Kind: team.DoClaim, Target: pick(r, posts)},
		{Kind: team.DoClose, Target: pick(r, posts), Outcome: team.TaskDone},
		{Kind: team.DoWithdraw, Target: pick(r, posts)}, {Kind: team.DoHostWithdraw, Target: pick(r, posts)},
		{Kind: team.DoAssign, Target: pick(r, names), Post: &team.NewPost{Body: "Look."}},
		{Kind: team.DoAdd, Role: worker, Count: atOnce},
		{Kind: team.DoRetire, Target: pick(r, names)},
		{Kind: team.DoCalls, Calls: []team.Call{{Tool: tool, Status: team.CallStarted}}},
		{Kind: team.DoCalls, Calls: []team.Call{{Tool: tool, Status: team.CallHeld}}},
		{Kind: team.DoMessage, Message: someMessage},
		{Kind: team.DoGone}, {Kind: team.DoGone, Lost: pick(r, []bool{true, false, false, false})},
		{Kind: team.DoFinish, Output: json.RawMessage(`{}`)},
		{Kind: team.DoGate, Gate: pick(r, []team.GateOutcome{team.GateFailed, team.GateHeld, team.GatePassed})},
		{Kind: team.DoDecide, Decision: &team.Decision{}},
		{Kind: team.DoDecide, Target: pick(r, names) + "/call-1", Decision: &team.Decision{Denied: true}},
	})
	if cmd.Kind != team.DoDecide && cmd.Kind != team.DoHostWithdraw {
		cmd.Member = pick(r, names)
	}
	return cmd
}

// checkTasks checks that a task has a holder exactly while it is claimed, and that no post is
// missing.
func checkTasks(p *play) {
	p.t.Helper()
	posts := p.read(&team.Query{})
	for i := range posts {
		post := &posts[i]
		if (post.Status == team.TaskClaimed) != (post.Holder != "") {
			p.t.Errorf("task %s is %s, held by %q", post.ID, post.Status, post.Holder)
		}
		if post.Position != i+1 {
			p.t.Errorf("post %d, %s, has position %d", i+1, post.ID, post.Position)
		}
	}
}

// checkEnds has every member do nothing from now on, and checks that the team ends.
func checkEnds(p *play, running map[string]bool) {
	p.t.Helper()
	const rounds = 200
	for range rounds {
		if p.ended() != nil {
			same(p.t, "due after the end", p.due(), []team.Due{{Run: true}})
			return
		}
		denyAll(p)
		if p.ended() != nil {
			continue
		}
		for _, due := range p.due() {
			p.start(due.Member)
			running[due.Member] = true
		}
		for name := range running {
			doNothing(p, name)
		}
	}
	p.t.Error("every member waits, and the team does not end")
}

// denyAll denies every call that waits for a decision.
func denyAll(p *play) {
	p.t.Helper()
	held, err := p.board.Held(p.t.Context(), p.id)
	if err != nil {
		p.t.Fatalf("Held: %v", err)
	}
	for i := range held { // the ID of a gate is empty, as DoDecide has it
		p.do(team.Command{Kind: team.DoDecide, Target: held[i].Call.ID, Decision: &team.Decision{Denied: true}})
	}
}

// doNothing has a member pause, once the gate of its proposal, if it has one, has failed.
func doNothing(p *play, member string) {
	p.t.Helper()
	for _, kind := range []team.Kind{team.DoGate, team.DoPause} {
		cmd := team.Command{Kind: kind, Member: member, Gate: team.GateFailed}
		if _, err := p.try(cmd); err != nil && !isRuleError(err) {
			p.t.Fatalf("%s by %s: %v", kind, member, err)
		}
	}
}
