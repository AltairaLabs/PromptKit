package teamtest

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
)

const (
	randomTeams    = 40
	randomCommands = 150
	maxWorkers     = 8
)

// runRandomTeams sends teams commands at random. Whatever they do, a task has one holder,
// no member waits for ever, and the history gives the team again.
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
			checkHistory(p)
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
		{Kind: team.DoPost, Post: &team.NewPost{Type: team.Task, Body: "Check."}},
		{Kind: team.DoPost, Post: &team.NewPost{
			Type: team.Finding, Body: "So.", Cites: []team.Cite{{Kind: team.CitePost, ID: pick(r, posts)}},
		}},
		{Kind: team.DoClaim, Target: pick(r, posts)}, {Kind: team.DoClaim, Target: pick(r, posts)},
		{Kind: team.DoClose, Target: pick(r, posts), Outcome: team.TaskDone},
		{Kind: team.DoWithdraw, Target: pick(r, posts)},
		{Kind: team.DoAssign, Target: pick(r, names), Post: &team.NewPost{Body: "Look."}},
		{Kind: team.DoAdd, Role: worker, Count: atOnce},
		{Kind: team.DoRetire, Target: pick(r, names)},
		{Kind: team.DoCalls, Calls: []team.Call{{Tool: tool, Status: team.CallStarted}}},
		{Kind: team.DoCalls, Calls: []team.Call{{Tool: tool, Status: team.CallHeld}}},
		{Kind: team.DoGone}, {Kind: team.DoGone, Lost: pick(r, []bool{true, false, false, false})},
		{Kind: team.DoFinish, Output: json.RawMessage(`{}`)},
		{Kind: team.DoGate, Gate: pick(r, []team.GateOutcome{team.GateFailed, team.GateHeld, team.GatePassed})},
		{Kind: team.DoDecide, Decision: &team.Decision{}},
		{Kind: team.DoDecide, Target: pick(r, names) + "/call-1", Decision: &team.Decision{Denied: true}},
	})
	if cmd.Kind != team.DoDecide {
		cmd.Member = pick(r, names)
	}
	return cmd
}

// checkHistory rebuilds the team from its history and checks both.
func checkHistory(p *play) {
	p.t.Helper()
	history, err := p.board.History(p.t.Context(), p.id, 0)
	if err != nil {
		p.t.Fatalf("History: %v", err)
	}
	s, err := team.Replay(history)
	if err != nil {
		p.t.Fatalf("Replay of the history: %v", err)
	}
	same(p.t, "posts", s.Posts(&team.Query{}), p.read(&team.Query{}))
	same(p.t, "due", s.Due(), p.due())
	same(p.t, "ended", s.Ended(), p.ended())
	checkTasks(p.t, s)
	checkGoesOn(p.t, s)
	stored, err := json.Marshal(history)
	if err != nil {
		p.t.Fatalf("the history as JSON: %v", err)
	}
	var again []team.Entry
	if err = json.Unmarshal(stored, &again); err != nil || len(again) != len(history) {
		p.t.Fatalf("the history from JSON: %v", err)
	}
}

// checkTasks checks that a task has a holder exactly while it is claimed.
func checkTasks(t *testing.T, s *team.State) {
	t.Helper()
	posts := s.Posts(&team.Query{Types: []team.PostType{team.Task}})
	for i := range posts {
		if p := &posts[i]; (p.Status == team.TaskClaimed) != (p.Holder != "") {
			t.Errorf("task %s is %s, held by %q", p.ID, p.Status, p.Holder)
		}
	}
}

// checkGoesOn checks that a team ends when nobody can go on, and stalls only then.
func checkGoesOn(t *testing.T, s *team.State) {
	t.Helper()
	active := slices.ContainsFunc(s.Members(), func(m team.Member) bool {
		return m.Status == team.MemberDue || m.Status == team.MemberRunning || m.Status == team.MemberHeld
	})
	switch end := s.Ended(); {
	case end == nil && !active:
		t.Error("nobody can go on, and the team has not ended")
	case end != nil && end.Kind == team.EndStalled && active:
		t.Errorf("the team stalled, and has %+v", s.Members())
	}
}
