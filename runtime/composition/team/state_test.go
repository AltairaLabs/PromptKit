package team

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var testTime = time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

// script drives a team one command at a time, keeping every entry.
type script struct {
	t       *testing.T
	s       *State
	entries []Entry
	n       int
}

func newScript(t *testing.T, change func(*Config)) *script {
	t.Helper()
	cfg := &Config{
		Goal:  json.RawMessage(`"Find the fault."`),
		Roles: []Role{{Name: "lead"}, {Name: "worker", Description: "Does the work."}},
		Start: []string{"lead", "worker", "worker"},
	}
	if change != nil {
		change(cfg)
	}
	entries, err := New(cfg, testTime)
	require.NoError(t, err)
	s, err := Replay(entries)
	require.NoError(t, err)
	return &script{t: t, s: s, entries: entries}
}

// started is a script whose members all run.
func started(t *testing.T, change func(*Config)) *script {
	t.Helper()
	x := newScript(t, change)
	for _, due := range x.s.Due() {
		x.ok(Command{Kind: DoStart, Member: due.Member})
	}
	return x
}

func (x *script) apply(c Command) (*Result, error) {
	x.t.Helper()
	if c.ID == "" {
		x.n++
		c.ID = fmt.Sprintf("c%d", x.n)
	}
	c.At = testTime
	entries, res, err := x.s.Apply(&c)
	x.entries = append(x.entries, entries...)
	if err != nil {
		assert.Empty(x.t, entries, "a command that is malformed has no entries")
	} else if res.Refused != "" && len(entries) > 0 {
		assert.Len(x.t, entries, 1, "only that it was refused")
		assert.Equal(x.t, EntryRefused, entries[0].Kind)
	}
	return res, err
}

func (x *script) ok(c Command) *Result {
	x.t.Helper()
	res, err := x.apply(c)
	require.NoError(x.t, err)
	require.Empty(x.t, res.Refused)
	return res
}

func (x *script) refused(why string, c Command) {
	x.t.Helper()
	res, err := x.apply(c)
	require.NoError(x.t, err)
	assert.Contains(x.t, res.Refused, why)
}

func (x *script) number(member string) int { return x.member(member).Number }

func (x *script) member(id string) Member {
	x.t.Helper()
	for _, m := range x.s.Members() {
		if m.ID == id {
			return m
		}
	}
	require.Fail(x.t, "no member "+id)
	return Member{}
}

// as is a command by member, in its current start.
func (x *script) as(member string, c Command) Command {
	x.t.Helper()
	c.Member, c.Number = member, x.number(member)
	return c
}

func (x *script) post(member string, typ PostType, body string, cites ...Cite) string {
	x.t.Helper()
	return x.ok(x.as(member, Command{Kind: DoPost, Post: &NewPost{Type: typ, Body: body, Cites: cites}})).Post
}

// called is a call by member that returned.
func (x *script) called(member string) Cite {
	x.t.Helper()
	id := x.ok(x.as(member, Command{Kind: DoCalls, Calls: []Call{{Tool: "search", Status: CallStarted}}})).Calls[0]
	x.ok(x.as(member, Command{Kind: DoCalls, Calls: []Call{{ID: id, Status: CallReturned}}}))
	return Cite{CiteCall, id}
}

// held is a call by member that waits for a decision, for which the member has stopped.
func (x *script) held(member, args string) string {
	x.t.Helper()
	id := x.ok(x.as(member, Command{Kind: DoCalls, Calls: []Call{
		{Tool: "search", Status: CallHeld, Args: json.RawMessage(args)},
	}})).Calls[0]
	x.pause(member)
	assert.Equal(x.t, MemberHeld, x.member(member).Status)
	return id
}

func (x *script) pause(member string) *Result {
	x.t.Helper()
	return x.ok(x.as(member, Command{Kind: DoPause}))
}

// start starts a member that is due, and returns what it is told.
func (x *script) start(member string) *Delivery {
	x.t.Helper()
	return x.ok(x.as(member, Command{Kind: DoStart})).Delivery
}

// messaged is what a member is told when it starts for a person's message.
func (x *script) messaged(member string) []Event {
	x.t.Helper()
	x.ok(Command{Kind: DoMessage, Member: member, Message: hello})
	return x.start(member).Events
}

func (x *script) status(member string) MemberStatus { return x.member(member).Status }

func (x *script) lookup(id string) Post {
	x.t.Helper()
	posts := x.s.Posts(&Query{IDs: []string{id}})
	require.Len(x.t, posts, 1)
	return posts[0]
}

var hello = json.RawMessage(`"Check the disk too."`)

func self(c *Config) { c.Organize = OrganizeSelf }

func TestNewStartsOneMemberPerEntry(t *testing.T) {
	x := newScript(t, nil)
	assert.Equal(t, []Member{
		{ID: "lead-1", Role: "lead", Status: MemberDue},
		{ID: "worker-1", Role: "worker", Status: MemberDue},
		{ID: "worker-2", Role: "worker", Status: MemberDue},
	}, x.s.Members())
	assert.Equal(t, []Due{
		{Member: "lead-1", Role: "lead"}, {Member: "worker-1", Role: "worker"}, {Member: "worker-2", Role: "worker"},
	}, x.s.Due())
}

func TestNewRefusesATeamThatCannotRun(t *testing.T) {
	roles := []Role{{Name: "lead"}}
	for name, cfg := range map[string]*Config{
		"nobody starts":        {Roles: roles},
		"a role it has not":    {Roles: roles, Start: []string{"writer"}},
		"unknown organize":     {Roles: roles, Start: []string{"lead"}, Organize: "vote"},
		"more than it may add": {Roles: roles, Start: []string{"lead", "lead"}, MaxMembers: 1},
	} {
		_, err := New(cfg, testTime)
		assert.ErrorIs(t, err, ErrBadCommand, name)
	}
}

func TestATeamCanStartAtItsLimit(t *testing.T) {
	x := newScript(t, func(c *Config) { c.MaxMembers = len(c.Start) })
	assert.Len(t, x.s.Members(), 3)
}

func TestStartGivesTheNextNumberAndRefusesARunningMember(t *testing.T) {
	x := newScript(t, nil)
	res := x.ok(Command{Kind: DoStart, Member: "worker-1"})
	assert.Equal(t, 1, res.Number)
	assert.Equal(t, "Does the work.", res.Delivery.Team.Roles[1].Description)
	assert.Len(t, res.Delivery.Members, 3)
	x.refused("already runs", Command{Kind: DoStart, Member: "worker-1", Number: 1})
	assert.Equal(t, 1, x.number("worker-1"))
	x.pause("worker-1")
	x.refused("nothing to do", Command{Kind: DoStart, Member: "worker-1", Number: 1})
}

func TestTwoStartsOfOneDueMember(t *testing.T) {
	x := newScript(t, nil)
	x.ok(Command{Kind: DoStart, Member: "worker-1"})
	_, err := x.apply(Command{Kind: DoStart, Member: "worker-1"})
	assert.ErrorIs(t, err, ErrStale)
}

func TestWriteWithAnOldNumberIsStale(t *testing.T) {
	x := started(t, nil)
	x.ok(Command{Kind: DoGone, Member: "worker-1", Number: 1})
	assert.Equal(t, MemberDue, x.status("worker-1"))
	_, err := x.apply(Command{Kind: DoPost, Member: "worker-1", Number: 1, Post: &NewPost{Type: Question, Body: "?"}})
	assert.ErrorIs(t, err, ErrStale, "it is out from the moment it is reported gone")
	x.start("worker-1")
	assert.Equal(t, 2, x.number("worker-1"))
	_, err = x.apply(Command{Kind: DoPost, Member: "worker-1", Number: 1, Post: &NewPost{Type: Question, Body: "?"}})
	assert.ErrorIs(t, err, ErrStale)
	assert.Empty(t, x.s.Posts(&Query{Types: []PostType{Question}}))
}

func TestGoneNamesTheNumber(t *testing.T) {
	x := started(t, nil)
	x.ok(Command{Kind: DoGone, Member: "worker-1", Number: 1})
	x.start("worker-1")
	x.ok(Command{Kind: DoGone, Member: "worker-1", Number: 1, Lost: true})
	assert.Equal(t, Member{ID: "worker-1", Role: "worker", Status: MemberRunning, Number: 2}, x.member("worker-1"))
}

func TestSameCommandTwiceCountsOnce(t *testing.T) {
	x := started(t, nil)
	say := x.as("worker-1", Command{ID: "same", Kind: DoPost, Post: &NewPost{Type: Question, Body: "Which disk?"}})
	first := x.ok(say)
	x.post("worker-2", Question, "Which host?")
	x.pause("worker-1")
	entries := len(x.entries)
	assert.Equal(t, first, x.ok(say))
	assert.Len(t, x.entries, entries)
	assert.Len(t, x.s.Posts(&Query{Types: []PostType{Question}}), 2)
}

func TestSameStartTwiceHasTheSameDelivery(t *testing.T) {
	x := newScript(t, nil)
	start := Command{ID: "same", Kind: DoStart, Member: "worker-1"}
	assert.Equal(t, x.ok(start), x.ok(start))
}

func TestReplayGivesTheSameState(t *testing.T) {
	x := longTeam(t)
	for n := 1; n <= len(x.entries); n++ {
		raw, err := json.Marshal(x.entries[:n])
		require.NoError(t, err)
		var stored []Entry
		require.NoError(t, json.Unmarshal(raw, &stored))
		replayed, err := Replay(stored)
		require.NoError(t, err)
		inSteps, err := Replay(x.entries[:1])
		require.NoError(t, err)
		require.NoError(t, inSteps.Advance(x.entries[1:n]...))
		if n == len(x.entries) {
			assert.Equal(t, asJSON(t, x.s), asJSON(t, replayed))
		}
		require.Equal(t, asJSON(t, inSteps), asJSON(t, replayed), "after %d entries", n)
	}
}

// asJSON is all that can be seen of a state.
func asJSON(t *testing.T, s *State) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"posts": s.Posts(&Query{}), "members": s.Members(), "due": s.Due(), "end": s.Ended(), "at": s.Position(),
	})
	require.NoError(t, err)
	return string(raw)
}

// longTeam is a team that has had some of everything happen to it.
func longTeam(t *testing.T) *script {
	x := started(t, func(c *Config) { c.Gated = true })
	task := x.post("lead-1", Task, "Check the disk.")
	x.ok(x.as("worker-1", Command{Kind: DoClaim, Target: task}))
	fact := x.post("worker-1", Fact, "The disk is full.", x.called("worker-1"))
	x.post("lead-1", Finding, "Logs filled it.", Cite{CitePost, fact})
	call := x.held("worker-2", `{"q":1}`)
	x.ok(Command{Kind: DoDecide, Target: call, Decision: &Decision{Denied: true, Reason: "no"}})
	x.ok(x.as("lead-1", Command{Kind: DoAdd, Role: "worker", Count: 2, Tasks: []string{"Check the network."}}))
	x.ok(x.as("lead-1", Command{Kind: DoRetire, Target: "worker-4"}))
	x.ok(x.as("worker-1", Command{Kind: DoWithdraw, Target: fact}))
	x.ok(Command{Kind: DoGone, Member: "worker-1", Number: 1, Lost: true})
	x.ok(x.as("lead-1", Command{Kind: DoFinish, Output: json.RawMessage(`{"answer":"disk"}`)}))
	x.ok(x.as("lead-1", Command{Kind: DoGate, Gate: GatePassed}))
	return x
}

func TestReplayRefusesWhatItDoesNotKnow(t *testing.T) {
	x := started(t, nil)
	for name, change := range map[string]func(*Entry){
		"a kind":   func(e *Entry) { e.Kind = "vote" },
		"a format": func(e *Entry) { e.Format = EntryFormat + 1 },
	} {
		entries := append([]Entry{}, x.entries...)
		change(&entries[len(entries)-1])
		_, err := Replay(entries)
		assert.ErrorIs(t, err, ErrUnknownEntry, name)
	}
	gap := append(append([]Entry{}, x.entries[:2]...), x.entries[3:]...)
	_, err := Replay(gap)
	assert.ErrorContains(t, err, "entry 4 follows 2")
	_, err = Replay(nil)
	assert.ErrorIs(t, err, ErrNoTeam)
}

func TestMalformedCommands(t *testing.T) {
	x := started(t, nil)
	for name, c := range map[string]Command{
		"no such kind":          {ID: "a", Kind: "vote"},
		"no such member":        {ID: "b", Kind: DoPause, Member: "worker-9"},
		"a member's, by nobody": {ID: "c", Kind: DoPost, Post: &NewPost{Type: Question}},
		"no post":               x.as("worker-1", Command{ID: "d", Kind: DoPost}),
		"no decision":           {ID: "e", Kind: DoDecide, Target: "worker-1/call-1"},
		"no end":                {ID: "f", Kind: DoEnd},
	} {
		_, err := x.apply(c)
		assert.ErrorIs(t, err, ErrBadCommand, name)
	}
	_, _, err := x.s.Apply(&Command{Kind: DoResumed})
	assert.ErrorIs(t, err, ErrBadCommand, "no ID")
}
