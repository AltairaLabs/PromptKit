// Package teamtest checks a team.Board against the rules of a team step (RFC 0022). It is
// an ordinary package, not a test file, so a host can run it on its own board:
//
//	func TestBoard(t *testing.T) {
//		teamtest.Run(t, func(t *testing.T) team.Board { return myhost.NewBoard(openTestDB(t)) })
//	}
//
// It runs the PromptPack spec's fixtures for teams, and what they leave out: commands that
// are sent twice, members that were replaced, and many members at once. It plays the
// members, so it needs no model.
package teamtest

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
)

// Run checks the board that newBoard returns, an empty one for each test.
func Run(t *testing.T, newBoard func(t *testing.T) team.Board) {
	t.Helper()
	for _, c := range checks {
		t.Run(c.name, func(t *testing.T) { c.run(t, newBoard(t)) })
	}
	t.Run("fixtures", func(t *testing.T) { runFixtures(t, newBoard) })
	t.Run("random teams", func(t *testing.T) { runRandomTeams(t, newBoard) })
}

const (
	teamID   = "run/solve#1"
	lead     = "lead"
	worker   = "worker"
	leadID   = "lead-1"
	workerID = "worker-1"
	secondID = "worker-2"
	someTask = "Check the disk."
	someTool = "remove"
	callKey  = "key-1" // of a held call
)

var someMessage = json.RawMessage(`"Check the disk too."`)

// play drives one team.
type play struct {
	t      *testing.T
	board  team.Board
	id     string
	mu     sync.Mutex
	sent   int
	number map[string]int
}

func newPlay(t *testing.T, b team.Board, cfg *team.Config) *play {
	t.Helper()
	p := &play{t: t, board: b, id: teamID, number: map[string]int{}}
	if err := b.Create(t.Context(), p.id, cfg); err != nil {
		t.Fatalf("Create: %v", err)
	}
	return p
}

func config(start ...string) *team.Config {
	return &team.Config{
		Goal: json.RawMessage(`"Find the fault."`), Roles: []team.Role{{Name: lead}, {Name: worker}}, Start: start,
	}
}

// running is a team of a lead and n workers that all run.
func running(t *testing.T, b team.Board, n int) *play {
	t.Helper()
	p := newPlay(t, b, config(append([]string{lead}, slices.Repeat([]string{worker}, n)...)...))
	for _, due := range p.due() {
		p.start(due.Member)
	}
	return p
}

// prepare gives a command an ID, unless it has one, and a member's its number.
func (p *play) prepare(cmd *team.Command) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if cmd.ID == "" {
		p.sent++
		cmd.ID = fmt.Sprintf("command-%d", p.sent)
	}
	cmd.At = time.Unix(int64(p.sent), 0).UTC()
	if cmd.Member != "" && cmd.Number == 0 {
		cmd.Number = p.number[cmd.Member]
	}
}

func (p *play) try(cmd team.Command) (*team.Result, error) {
	p.prepare(&cmd)
	res, err := p.board.Apply(p.t.Context(), p.id, &cmd)
	if err == nil && res == nil {
		return nil, errors.New("no result and no error")
	}
	if err == nil && res.Number > 0 {
		p.mu.Lock()
		p.number[cmd.Member] = res.Number
		p.mu.Unlock()
	}
	return res, err
}

func (p *play) do(cmd team.Command) *team.Result {
	p.t.Helper()
	res, err := p.try(cmd)
	switch {
	case err != nil:
		p.t.Fatalf("%s by %q: %v", cmd.Kind, cmd.Member, err)
	case res.Refused != "":
		p.t.Fatalf("%s by %q was refused: %s", cmd.Kind, cmd.Member, res.Refused)
	}
	return res
}

// start starts a member that is due, as an instance that never saw it before: with the number
// the board gives.
func (p *play) start(member string) *team.Result {
	p.t.Helper()
	due := p.due()
	i := slices.IndexFunc(due, func(d team.Due) bool { return d.Member == member })
	if i < 0 {
		p.t.Fatalf("%s is not due: %+v", member, due)
	}
	p.mu.Lock()
	p.number[member] = due[i].Number
	p.mu.Unlock()
	res := p.do(team.Command{Kind: team.DoStart, Member: member})
	if res.Delivery == nil {
		p.t.Fatalf("%s started and was told nothing", member)
	}
	return res
}

func (p *play) messaged(member string) *team.Result {
	p.t.Helper()
	p.do(team.Command{Kind: team.DoMessage, Member: member, Message: someMessage})
	return p.start(member)
}

func (p *play) post(member string, typ team.PostType, body string, cites ...team.Cite) string {
	p.t.Helper()
	return p.do(team.Command{
		Kind: team.DoPost, Member: member, Post: &team.NewPost{Type: typ, Body: body, Cites: cites},
	}).Post
}

func (p *play) due() []team.Due {
	p.t.Helper()
	due, err := p.board.Due(p.t.Context(), p.id)
	if err != nil {
		p.t.Fatalf("Due: %v", err)
	}
	return due
}

// read is what the host reads.
func (p *play) read(q *team.Query) []team.Post {
	p.t.Helper()
	posts, err := p.board.Read(p.t.Context(), p.id, team.Reader{Host: true}, q)
	if err != nil {
		p.t.Fatalf("Read: %v", err)
	}
	return posts
}

func (p *play) ended() *team.End {
	p.t.Helper()
	end, err := p.board.Ended(p.t.Context(), p.id)
	if err != nil {
		p.t.Fatalf("Ended: %v", err)
	}
	return end
}

// same compares what a board returned as a host could have stored it: an empty list is no
// list.
func same(t *testing.T, what string, got, want any) {
	t.Helper()
	if a, b := asJSON(t, got), asJSON(t, want); a != b {
		t.Errorf("%s: got %s, want %s", what, a, b)
	}
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	if list := reflect.ValueOf(v); list.Kind() == reflect.Slice && list.Len() == 0 {
		return "[]"
	}
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("%+v as JSON: %v", v, err)
	}
	return string(raw)
}

type check struct {
	name string
	run  func(t *testing.T, b team.Board)
}

var checks = []check{
	{"a team that was not created", func(t *testing.T, b team.Board) {
		_, err := b.Apply(t.Context(), "none", &team.Command{ID: "1", Kind: team.DoResumed})
		if !errors.Is(err, team.ErrNoTeam) {
			t.Errorf("Apply: got %v, want ErrNoTeam", err)
		}
		if _, err = b.Due(t.Context(), "none"); !errors.Is(err, team.ErrNoTeam) {
			t.Errorf("Due: got %v, want ErrNoTeam", err)
		}
	}},
	{"a team created twice is one team", func(t *testing.T, b team.Board) {
		p := newPlay(t, b, config(lead, worker))
		p.start(leadID)
		if err := b.Create(t.Context(), p.id, config(worker)); err != nil {
			t.Fatalf("the second Create: %v", err)
		}
		same(t, "due", p.due(), []team.Due{{Member: workerID, Role: worker}})
	}},
	{"two teams are apart", func(t *testing.T, b team.Board) {
		p := running(t, b, 1)
		other := &play{t: t, board: b, id: "run/solve#2", number: map[string]int{}}
		if err := b.Create(t.Context(), other.id, config(lead)); err != nil {
			t.Fatalf("Create: %v", err)
		}
		p.post(leadID, team.Question, "Is the disk full?")
		same(t, "posts of the other", len(other.read(&team.Query{})), 0)
	}},
	{"a command sent twice is done once", checkSentTwice},
	{"an old number is stale", checkStale},
	{"a post between the last look and the pause", func(t *testing.T, b team.Board) {
		p := running(t, b, 1)
		q := p.post(leadID, team.Question, "Is the disk full?")
		cites := team.Cite{Kind: team.CitePost, ID: q}
		found := p.post(workerID, team.Finding, "It is.", cites)
		res := p.do(team.Command{Kind: team.DoPause, Member: leadID})
		if res.Delivery == nil {
			t.Fatal("the lead paused, and nobody will tell it of the post")
		}
		same(t, "told", res.Delivery.Events, []team.Event{{Kind: team.EventCited, Post: found}})
		if res = p.do(team.Command{Kind: team.DoPause, Member: leadID}); res.Delivery != nil {
			t.Error("it is told the same again")
		}
	}},
	{"what a command returns", checkResults},
	{"what a query returns", checkReading},
	{"what a member was told as its instance died", checkCrashes},
	{"adding members up to the limit", checkLimit},
	{"a member that is handed back", checkHandBack},
	{"a message to a member that waits for a decision", checkMessage},
	{"calls that were cut off", func(t *testing.T, b team.Board) {
		const tool = "deploy"
		p := running(t, b, 1)
		call := p.do(team.Command{Kind: team.DoCalls, Member: workerID, Calls: []team.Call{
			{Tool: tool, Status: team.CallStarted},
		}}).Calls[0]
		p.do(team.Command{Kind: team.DoGone, Member: workerID})
		same(t, "told", p.start(workerID).Delivery.Events, []team.Event{
			{Kind: team.EventUnknown, Call: &team.Call{ID: call, Tool: tool, Status: team.CallUnknown}},
		})
	}},
	{"a held call keeps its arguments", checkHeldCall},
	{"who was ever in the team", checkMembers},
	{"handed back as its gate is decided", checkHandBackAtGate},
	{"why a team failed that lost its lead", checkLostLead},
	{"why a team failed whose gate could not be called", checkGateError},
	{"a proposal whose gate was cut off", checkProposal},
	{"one of many claims a task", checkClaims},
	{"many start at once", checkManyStart},
	{"nothing is done after the end", func(t *testing.T, b team.Board) {
		p := running(t, b, 1)
		p.do(team.Command{Kind: team.DoFinish, Member: leadID, Output: json.RawMessage(`{"answer":"disk"}`)})
		_, err := p.try(team.Command{
			Kind: team.DoPost, Member: workerID, Post: &team.NewPost{Type: team.Question, Body: "?"},
		})
		if !errors.Is(err, team.ErrEnded) {
			t.Errorf("a post: got %v, want ErrEnded", err)
		}
		_, err = b.Read(t.Context(), p.id, team.Reader{Member: workerID, Number: 1}, &team.Query{})
		if !errors.Is(err, team.ErrNotMember) {
			t.Errorf("a read: got %v, want ErrNotMember", err)
		}
		same(t, "due", p.due(), []team.Due{{Run: true}})
		p.do(team.Command{Kind: team.DoResumed})
		same(t, "due once the run has gone on", len(p.due()), 0)
	}},
}

func checkSentTwice(t *testing.T, b team.Board) {
	const workers = 2 // one asks, and the other posts in between
	p := running(t, b, workers)
	ask := team.Command{
		ID: "ask", Kind: team.DoPost, Member: workerID, Post: &team.NewPost{Type: team.Question, Body: "Which disk?"},
	}
	first := p.do(ask)
	p.post(secondID, team.Question, "Which host?")
	same(t, "the second result", p.do(ask), first)
	other := ask
	other.Member = secondID
	if _, err := p.try(other); !errors.Is(err, team.ErrBadCommand) {
		t.Errorf("the same ID from another member: got %v, want ErrBadCommand", err)
	}
	same(t, "posts", len(p.read(&team.Query{})), workers)

	task := p.post(leadID, team.Task, "Check the disk.")
	claim := team.Command{ID: opClaim, Kind: team.DoClaim, Member: workerID, Target: task}
	p.do(team.Command{Kind: team.DoClaim, Member: secondID, Target: task})
	for range 2 {
		if res, err := p.try(claim); err != nil || res.Refused == "" {
			t.Errorf("a claim that was refused: got %+v and %v", res, err)
		}
		p.do(team.Command{ID: "gone", Kind: team.DoGone, Member: secondID, Number: 1, Lost: true})
	}

	end := team.Command{ID: "end", Kind: team.DoFinish, Member: leadID, Output: json.RawMessage(`{}`)}
	first = p.do(end)
	same(t, "the second result, of the command that ended the team", p.do(end), first)
}

func checkStale(t *testing.T, b team.Board) {
	p := running(t, b, 1)
	ask := team.Command{
		Kind: team.DoPost, Member: workerID, Number: 1, Post: &team.NewPost{Type: team.Question, Body: "?"},
	}
	p.do(team.Command{Kind: team.DoGone, Member: workerID, Number: 1})
	if _, err := p.try(ask); !errors.Is(err, team.ErrStale) {
		t.Errorf("a post by a start that was reported gone: got %v, want ErrStale", err)
	}
	const second = 2
	same(t, "the next number", p.start(workerID).Number, second)
	if _, err := p.try(ask); !errors.Is(err, team.ErrStale) {
		t.Errorf("a post with number 1: got %v, want ErrStale", err)
	}
	p.do(team.Command{Kind: team.DoGone, Member: workerID, Number: 1, Lost: true})
	p.post(workerID, team.Question, "Is it still me?")
	same(t, "posts", len(p.read(&team.Query{})), 1)
	if res, err := p.try(team.Command{Kind: team.DoStart, Member: workerID}); err != nil || res.Refused == "" {
		t.Errorf("a start of a member that runs: got %+v and %v, want a refusal", res, err)
	}
}

func checkHeldCall(t *testing.T, b team.Board) {
	p := running(t, b, 1)
	args := json.RawMessage(`{"path":"/secret"}`)
	call := p.do(team.Command{Kind: team.DoCalls, Member: workerID, Calls: []team.Call{
		{Tool: someTool, Status: team.CallHeld, Args: args, CallKey: callKey},
	}}).Calls[0]
	p.do(team.Command{Kind: team.DoPause, Member: workerID})
	held, err := b.Held(t.Context(), p.id)
	if err != nil || len(held) != 1 {
		t.Fatalf("Held: got %+v and %v, want one call", held, err)
	}
	same(t, "held", held[0].Call.ID, call)
	same(t, "its arguments", string(held[0].Call.Args), string(args))
	same(t, "its key", held[0].Call.CallKey, callKey)
	p.do(team.Command{Kind: team.DoDecide, Target: call, Decision: &team.Decision{}})
	events := p.start(workerID).Delivery.Events
	if len(events) != 1 || events[0].Call == nil || events[0].Call.Status != team.CallApproved ||
		string(events[0].Call.Args) != string(args) {
		t.Errorf("told %+v, want the approved call with its arguments", events)
	}
}

func checkClaims(t *testing.T, b team.Board) {
	const workers = 20
	p := running(t, b, workers)
	task := p.post(leadID, team.Task, "Check the disk.")
	claimed := make([]bool, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			res, err := p.try(team.Command{Kind: team.DoClaim, Member: fmt.Sprintf("worker-%d", i+1), Target: task})
			if err != nil {
				t.Errorf("claim: %v", err)
				return
			}
			claimed[i] = res.Refused == ""
		})
	}
	wg.Wait()
	holder := slices.Index(claimed, true)
	if holder < 0 || slices.Contains(claimed[holder+1:], true) {
		t.Fatalf("got %v, want one claim that was accepted", claimed)
	}
	same(t, "holder", p.read(&team.Query{IDs: []string{task}})[0].Holder, fmt.Sprintf("worker-%d", holder+1))
}

func checkManyStart(t *testing.T, b team.Board) {
	const members = 300
	p := newPlay(t, b, config(append([]string{lead}, slices.Repeat([]string{worker}, members-1)...)...))
	due := p.due()
	same(t, "due", len(due), members)
	var wg sync.WaitGroup
	for _, d := range due {
		wg.Go(func() {
			if res, err := p.try(team.Command{Kind: team.DoStart, Member: d.Member}); err != nil || res.Number != 1 {
				t.Errorf("start of %s: got %+v and %v", d.Member, res, err)
			}
		})
	}
	wg.Wait()
	same(t, "due", len(p.due()), 0)
}

// checkResults checks what a host and a member learn from the result of a command.
func checkResults(t *testing.T, b team.Board) {
	p := newPlay(t, b, config(lead, worker, worker))
	first := p.start(leadID).Delivery
	if first.Team == nil || first.Team.Roles[1].Name != worker || string(first.Team.Goal) != `"Find the fault."` {
		t.Errorf("the lead was told of the team %+v", first.Team)
	}
	same(t, "members", first.Members, []team.Member{
		{ID: leadID, Role: lead, Status: team.MemberRunning, Number: 1},
		{ID: workerID, Role: worker, Status: team.MemberDue},
		{ID: secondID, Role: worker, Status: team.MemberDue},
	})
	p.start(workerID)
	p.do(team.Command{Kind: team.DoPause, Member: workerID})
	res := p.do(team.Command{
		Kind: team.DoAssign, Member: leadID, Target: workerID, Post: &team.NewPost{Body: "Check the disk."},
	})
	task := res.Post
	same(t, "wake", res.Wake, []team.Due{{Member: workerID, Role: worker, Number: 1}})
	same(t, "tasks", p.start(workerID).Delivery.Tasks, []string{task})
	p.post(workerID, team.Finding, "It is full.", team.Cite{Kind: team.CitePost, ID: task})
	res = p.do(team.Command{Kind: team.DoClose, Member: leadID, Target: task, Outcome: team.TaskDone})
	same(t, "wake, of a member that runs", res.Wake, []team.Due{})
	res = p.do(team.Command{Kind: team.DoPause, Member: leadID})
	same(t, "after", res.Delivery.After, 0)
	question := p.post(workerID, team.Question, "Why?")
	p.do(team.Command{Kind: team.DoPause, Member: leadID})
	res = p.messaged(leadID)
	same(t, "after, once told", res.Delivery.After, 1+1)
	res = p.do(team.Command{Kind: team.DoRetire, Member: leadID, Target: workerID})
	same(t, "stop, of a member that runs", res.Stop, []team.Member{
		{ID: workerID, Role: worker, Status: team.MemberRetired, Number: 2}, //nolint:mnd // its second start
	})
	p.do(team.Command{Kind: team.DoHostWithdraw, Target: question})
	res = p.do(team.Command{Kind: team.DoFinish, Member: leadID, Output: json.RawMessage(`{"answer":"disk"}`)})
	same(t, "end", res.End, &team.End{Kind: team.EndAccepted, Output: json.RawMessage(`{"answer":"disk"}`)})
	same(t, "stop, at the end", len(res.Stop), 1)
}

func checkReading(t *testing.T, b team.Board) {
	p := running(t, b, 1)
	disk := p.post(leadID, team.Question, "Is the DISK full?")
	task := p.post(workerID, team.Question, "Is the network slow?")
	host := p.post(leadID, team.Question, "Which host?")
	for name, c := range map[string]struct { //nolint:gocritic // a copy of a case is cheap here
		q    team.Query
		want []string
	}{
		"everything":       {team.Query{}, []string{disk, task, host}},
		"after a position": {team.Query{After: 1}, []string{task, host}},
		"by type":          {team.Query{Types: []team.PostType{team.Question}}, []string{disk, task, host}},
		"by author":        {team.Query{Author: workerID}, []string{task}},
		"by text":          {team.Query{Text: "disk"}, []string{disk}},
		"by ID":            {team.Query{IDs: []string{host}}, []string{host}},
		"the first":        {team.Query{Limit: 1}, []string{disk}},
	} {
		ids := []string{}
		posts := p.read(&c.q)
		for i := range posts {
			ids = append(ids, posts[i].ID)
		}
		same(t, name, ids, c.want)
	}
	p.do(team.Command{Kind: team.DoCorrect, Member: leadID, Target: disk, Post: &team.NewPost{Body: "Is memory full?"}})
	posts := p.read(&team.Query{IDs: []string{disk}})
	same(t, "a corrected post", posts[0].Body, "Is memory full?")
	same(t, "its position", posts[0].Position, 1)
	p.do(team.Command{Kind: team.DoGone, Member: workerID})
	p.start(workerID)
	_, err := b.Read(t.Context(), p.id, team.Reader{Member: workerID, Number: 1}, &team.Query{})
	if !errors.Is(err, team.ErrStale) {
		t.Errorf("a read by a start that was replaced: got %v, want ErrStale", err)
	}
}

func checkCrashes(t *testing.T, b team.Board) {
	p := running(t, b, 1)
	question := p.post(leadID, team.Question, "Is it full?")
	p.do(team.Command{Kind: team.DoPause, Member: leadID})
	answer := p.post(workerID, team.Finding, "It is.", team.Cite{Kind: team.CitePost, ID: question})
	want := []team.Event{{Kind: team.EventCited, Post: answer}}
	same(t, "told", p.start(leadID).Delivery.Events, want)
	p.do(team.Command{Kind: team.DoGone, Member: leadID})
	same(t, "told, after a crash", p.start(leadID).Delivery.Events, want)
}

func checkHandBack(t *testing.T, b team.Board) {
	p := running(t, b, 1)
	question := p.post(leadID, team.Question, "Is it full?")
	p.post(workerID, team.Finding, "It is.", team.Cite{Kind: team.CitePost, ID: question})
	same(t, "told", len(p.do(team.Command{Kind: team.DoPause, Member: leadID}).Delivery.Events), 1)
	p.do(team.Command{Kind: team.DoHandBack, Member: leadID})
	same(t, "told again", p.start(leadID).Delivery.Events, []team.Event{})

	call := p.do(team.Command{Kind: team.DoCalls, Member: leadID, Calls: []team.Call{
		{Tool: someTool, Status: team.CallHeld},
	}}).Calls[0]
	p.do(team.Command{Kind: team.DoPause, Member: leadID})
	p.do(team.Command{Kind: team.DoDecide, Target: call, Decision: &team.Decision{}})
	told := p.start(leadID).Delivery.Events
	p.do(team.Command{Kind: team.DoHandBack, Member: leadID})
	same(t, "told of an approved call that has not run", p.start(leadID).Delivery.Events, told)
	res := p.do(team.Command{Kind: team.DoPause, Member: leadID})
	if res.Delivery == nil {
		t.Fatal("it paused, and the approved call will never run")
	}
	same(t, "told as it would pause", res.Delivery.Events, told)
	p.do(team.Command{Kind: team.DoCalls, Member: leadID, Calls: []team.Call{{ID: call, Status: team.CallReturned}}})
	if res = p.do(team.Command{Kind: team.DoPause, Member: leadID}); res.Delivery != nil {
		t.Errorf("told %+v once it has run", res.Delivery.Events)
	}
}

func checkMessage(t *testing.T, b team.Board) {
	p := running(t, b, 1)
	call := p.do(team.Command{Kind: team.DoCalls, Member: leadID, Calls: []team.Call{
		{Tool: someTool, Status: team.CallHeld},
	}}).Calls[0]
	p.do(team.Command{Kind: team.DoPause, Member: leadID})
	const first, id = "message-1", "message-2"
	p.do(team.Command{ID: first, Kind: team.DoMessage, Member: leadID, Message: someMessage})
	p.start(leadID)
	p.do(team.Command{Kind: team.DoDecide, Target: call, Decision: &team.Decision{}})
	res := p.do(team.Command{Kind: team.DoPause, Member: leadID})
	if res.Delivery == nil || len(res.Delivery.Events) != 1 || res.Delivery.Events[0].Kind != team.EventDecided {
		t.Errorf("told %+v, want the decision", res.Delivery)
	}
	p.do(team.Command{Kind: team.DoCalls, Member: leadID, Calls: []team.Call{{ID: call, Status: team.CallReturned}}})
	p.do(team.Command{Kind: team.DoPause, Member: workerID})
	p.do(team.Command{ID: id, Kind: team.DoMessage, Member: leadID, Message: someMessage})
	res = p.do(team.Command{Kind: team.DoPause, Member: leadID})
	if res.Delivery == nil {
		t.Fatal("a message came for the last member that runs, which paused without it")
	}
	same(t, "told of the message", res.Delivery.Events, []team.Event{
		{Kind: team.EventMessage, ID: id, Message: someMessage},
	})
	res = p.do(team.Command{Kind: team.DoGone, Member: leadID, Lost: true})
	same(t, "undelivered, as it never paused", res.Unanswered, []string{first, id})
}

func checkLimit(t *testing.T, b team.Board) {
	const limit = 4
	cfg := config(lead)
	cfg.MaxMembers = limit
	p := newPlay(t, b, cfg)
	p.start(leadID)
	res := p.do(team.Command{
		Kind: team.DoAdd, Member: leadID, Role: worker, Count: limit * limit, Tasks: []string{someTask},
	})
	same(t, "added", res.Members, []string{workerID, secondID, "worker-3"})
	same(t, "their tasks", len(p.start(workerID).Delivery.Tasks), 1)
	add := team.Command{Kind: team.DoAdd, Member: leadID, Role: worker}
	if res, err := p.try(add); err != nil || res.Refused == "" {
		t.Errorf("one more than the limit: got %+v and %v, want a refusal", res, err)
	}
	p.do(team.Command{Kind: team.DoLimit, Count: limit + 1})
	same(t, "added, with a higher limit", p.do(add).Members, []string{"worker-4"})
}

// checkMembers checks that members which have left are still listed.
func checkMembers(t *testing.T, b team.Board) {
	p := running(t, b, 1)
	p.do(team.Command{Kind: team.DoAdd, Member: leadID, Role: worker})
	p.do(team.Command{Kind: team.DoRetire, Member: leadID, Target: workerID})
	members, err := b.Members(t.Context(), p.id)
	if err != nil {
		t.Fatalf("Members: %v", err)
	}
	same(t, "members", members, []team.Member{
		{ID: leadID, Role: lead, Number: 1, Status: team.MemberRunning},
		{ID: workerID, Role: worker, Number: 1, Status: team.MemberRetired},
		{ID: secondID, Role: worker, Status: team.MemberDue},
	})
}

// checkHandBackAtGate checks that a member can be handed back whose gate was decided since it was
// last told anything, and that its next start is told.
func checkHandBackAtGate(t *testing.T, b team.Board) {
	cfg := config(lead)
	cfg.Gated = true
	p := newPlay(t, b, cfg)
	p.start(leadID)
	p.do(team.Command{Kind: team.DoFinish, Member: leadID, Output: json.RawMessage(`{"answer":"disk"}`)})
	p.do(team.Command{Kind: team.DoGate, Member: leadID, Gate: team.GateHeld})
	p.do(team.Command{Kind: team.DoDecide, Decision: &team.Decision{}})
	p.do(team.Command{Kind: team.DoHandBack, Member: leadID})
	events := p.start(leadID).Delivery.Events
	if len(events) != 1 || events[0].Kind != team.EventGate {
		t.Errorf("told %+v, want that its gate was decided", events)
	}
}

// checkProposal checks that a member started again has the output it proposed.
func checkProposal(t *testing.T, b team.Board) {
	cfg, output := config(lead), json.RawMessage(`{"answer":"disk"}`)
	cfg.Gated = true
	p := newPlay(t, b, cfg)
	same(t, "proposal, before there is one", p.start(leadID).Delivery.Proposal, (*team.Proposal)(nil))
	res := p.do(team.Command{Kind: team.DoFinish, Member: leadID, Output: output})
	same(t, "number", res.Proposal, 1)
	p.do(team.Command{Kind: team.DoGate, Member: leadID, Gate: team.GateFailed})
	res = p.do(team.Command{Kind: team.DoFinish, Member: leadID, Output: output})
	same(t, "number of the second", res.Proposal, 1+1)
	p.do(team.Command{Kind: team.DoGone, Member: leadID, Number: 1})
	same(t, "proposal", p.start(leadID).Delivery.Proposal, &team.Proposal{Number: 1 + 1, Output: output})
	p.do(team.Command{Kind: team.DoGate, Member: leadID, Gate: team.GateHeld,
		Calls: []team.Call{{Tool: someTool, CallKey: callKey}}})
	held, err := b.Held(t.Context(), p.id)
	if err != nil {
		t.Fatalf("Held: %v", err)
	}
	same(t, "held", held, []team.HeldCall{{
		Member: leadID, Call: team.Call{
			Tool: someTool, CallKey: callKey, Status: team.CallHeld, Args: output,
		}, Gate: true, Proposal: 1 + 1,
	}})
	p.do(team.Command{Kind: team.DoPause, Member: leadID})
	p.do(team.Command{Kind: team.DoDecide, Decision: &team.Decision{}})
	var gates []team.Event
	for _, e := range p.start(leadID).Delivery.Events { //nolint:gocritic // a copy of an event is fine here
		if e.Kind == team.EventGate {
			gates = append(gates, e)
		}
	}
	same(t, "told of the gate", gates, []team.Event{
		{Kind: team.EventGate, Call: &team.Call{Status: team.CallApproved}},
	})
}
