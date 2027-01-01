package team

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// again has the instance that runs a member die, and starts the member on another.
func (x *script) again(member string) []Event {
	x.t.Helper()
	x.ok(Command{Kind: DoGone, Member: member, Number: x.number(member)})
	return x.start(member).Events
}

func TestWhatItWasToldIsToldAgainAfterACrash(t *testing.T) {
	x := started(t, nil)
	task := x.post("lead-1", Task, "Check the disk.")
	x.ok(x.as("worker-1", Command{Kind: DoClaim, Target: task}))
	x.pause("lead-1")
	x.pause("worker-2")
	x.pause("worker-1")
	stopped := []Event{{Kind: EventStopped, Post: task, Holder: "worker-1"}}
	assert.Equal(t, stopped, x.start("lead-1").Events)
	assert.Equal(t, stopped, x.again("lead-1"))
	assert.Equal(t, stopped, x.again("lead-1"), "and after another")
	x.ok(x.as("lead-1", Command{Kind: DoAdd, Role: "worker"}))
	x.pause("lead-1")
	message := x.messaged("lead-1")
	assert.Equal(t, message, x.again("lead-1"), "it had paused, with its conversation stored")
}

func TestToldAsItWouldPauseIsToldAgainToo(t *testing.T) {
	x := started(t, nil)
	question := x.post("worker-1", Question, "?")
	x.post("lead-1", Finding, "Yes.", Cite{CitePost, question})
	want := x.pause("worker-1").Delivery.Events
	require.Len(t, want, 1)
	assert.Equal(t, want, x.again("worker-1"))
}

func TestAnApprovedCallOutlivesItsInstance(t *testing.T) {
	x := started(t, nil)
	call := x.held("worker-1", `{"path":"/x"}`)
	x.ok(Command{Kind: DoDecide, Target: call, Decision: &Decision{}})
	approved := x.start("worker-1").Events
	require.Len(t, approved, 1)
	assert.Equal(t, approved, x.again("worker-1"), "it has not run")
	x.ok(x.as("worker-1", Command{Kind: DoCalls, Calls: []Call{{ID: call, Status: CallStarted}}}))
	assert.Equal(t, []Event{{Kind: EventUnknown, Call: &Call{ID: call, Tool: "search", Status: CallUnknown}}}, x.again("worker-1"))
}

// An offer that it took is not told again. That it holds the task is.
func TestWhatNoLongerHoldsIsNotToldAgain(t *testing.T) {
	x := started(t, nil)
	x.pause("worker-1")
	task := x.post("lead-1", Task, "Check the disk.")
	require.Equal(t, []Event{{Kind: EventOpenTask, Post: task}}, x.start("worker-1").Events)
	assert.Equal(t, []Event{{Kind: EventOpenTask, Post: task}}, x.again("worker-1"))
	x.ok(x.as("worker-1", Command{Kind: DoClaim, Target: task}))
	x.ok(Command{Kind: DoGone, Member: "worker-1", Number: x.number("worker-1")})
	told := x.start("worker-1")
	assert.Equal(t, []Event{{Kind: EventAssigned, Post: task}}, told.Events)
	assert.Equal(t, []string{task}, told.Tasks)
}

func TestAnAnsweredGateOutlivesItsInstance(t *testing.T) {
	x := started(t, gated)
	x.ok(x.as("lead-1", Command{Kind: DoFinish, Output: output("disk")}))
	x.ok(x.as("lead-1", Command{Kind: DoGate, Gate: GateHeld}))
	x.pause("lead-1")
	x.ok(Command{Kind: DoDecide, Decision: &Decision{Output: json.RawMessage(`{"correct":true}`)}})
	answered := x.start("lead-1").Events
	require.Len(t, answered, 1)
	assert.Equal(t, answered, x.again("lead-1"), "and is not run again")
}

func TestAFailedGateOutlivesItsInstance(t *testing.T) {
	x := started(t, gated)
	x.ok(x.as("lead-1", Command{Kind: DoFinish, Output: output("disk")}))
	x.ok(x.as("lead-1", Command{Kind: DoGate, Gate: GateFailed, Output: json.RawMessage(`{"hint":"no"}`)}))
	assert.Equal(t, []Event{{Kind: EventGate, Gate: GateFailed, Output: json.RawMessage(`{"hint":"no"}`)}}, x.again("lead-1"))
	x.pause("lead-1")
	message := x.messaged("lead-1")
	assert.Equal(t, message, x.again("lead-1"))
}

func TestAProposerSettlesItsGateBeforeItPauses(t *testing.T) {
	x := started(t, gated)
	x.ok(x.as("lead-1", Command{Kind: DoFinish, Output: output("disk")}))
	_, err := x.apply(x.as("lead-1", Command{Kind: DoPause}))
	assert.ErrorIs(t, err, ErrBadCommand)
	x.ok(x.as("lead-1", Command{Kind: DoGate, Gate: GateFailed}))
	x.pause("lead-1")
}

func TestARefusedCommandStaysRefused(t *testing.T) {
	x := started(t, nil)
	task := x.post("lead-1", Task, "Check the disk.")
	x.ok(x.as("worker-2", Command{Kind: DoClaim, Target: task}))
	claim := x.as("worker-1", Command{ID: "late", Kind: DoClaim, Target: task})
	first, err := x.apply(claim)
	require.NoError(t, err)
	require.NotEmpty(t, first.Refused)
	x.ok(Command{Kind: DoGone, Member: "worker-2", Number: 1, Lost: true})
	replayed, err := Replay(x.entries)
	require.NoError(t, err)
	x.s = replayed
	second, err := x.apply(claim)
	require.NoError(t, err)
	assert.Equal(t, first, second)
	assert.Equal(t, TaskOpen, x.lookup(task).Status)
}

func TestCallsGoOneWay(t *testing.T) {
	x := started(t, nil)
	set := func(id string, status CallStatus) error {
		_, err := x.apply(x.as("worker-1", Command{Kind: DoCalls, Calls: []Call{{ID: id, Status: status}}}))
		return err
	}
	made := func(status CallStatus) string {
		return x.ok(x.as("worker-1", Command{Kind: DoCalls, Calls: []Call{{Tool: "a", Status: status}}})).Calls[0]
	}
	assert.ErrorIs(t, set(made(CallHeld), CallReturned), ErrBadCommand, "nobody has decided it")
	assert.ErrorIs(t, set(made(CallDenied), CallReturned), ErrBadCommand)
	assert.ErrorIs(t, set(x.called("worker-1").ID, CallStarted), ErrBadCommand, "it is evidence already")
	running := made(CallStarted)
	assert.NoError(t, set(running, CallHeld), "a tool can hold a call itself")
	x.ok(Command{Kind: DoDecide, Target: running, Decision: &Decision{}})
	assert.NoError(t, set(running, CallReturned))
}

func TestAHeldGateWaitsForItsDecision(t *testing.T) {
	x := started(t, gated)
	x.ok(x.as("lead-1", Command{Kind: DoFinish, Output: output("disk")}))
	x.ok(x.as("lead-1", Command{Kind: DoGate, Gate: GateHeld}))
	_, err := x.apply(x.as("lead-1", Command{Kind: DoGate, Gate: GatePassed}))
	assert.ErrorIs(t, err, ErrBadCommand)
	assert.Nil(t, x.s.Ended())
}

func TestCitingWhatWasWithdrawn(t *testing.T) {
	x := started(t, nil)
	fact := x.post("worker-1", Fact, "Full.", x.called("worker-1"))
	finding := x.post("worker-2", Finding, "Logs.", Cite{CitePost, fact})
	x.ok(x.as("worker-1", Command{Kind: DoWithdraw, Target: fact}))
	x.refused("withdrawn", x.as("worker-2", Command{Kind: DoPost, Post: &NewPost{
		Type: Finding, Body: "Logs again.", Cites: []Cite{{CitePost, fact}},
	}}))
	x.ok(x.as("worker-2", Command{Kind: DoCorrect, Target: finding, Post: &NewPost{Body: "It was thought to be logs."}}))
	assert.Equal(t, []Cite{{CitePost, fact}}, x.lookup(finding).Cites, "what it had cited, it keeps")
}

func TestACorrectionThatCites(t *testing.T) {
	x := started(t, nil)
	question := x.post("lead-1", Question, "Why?")
	other := x.post("worker-2", Question, "What?")
	finding := x.post("worker-1", Finding, "Logs.", Cite{CitePost, other})
	x.pause("lead-1")
	both := []Cite{{CitePost, other}, {CitePost, question}}
	x.ok(x.as("worker-1", Command{Kind: DoCorrect, Target: finding, Post: &NewPost{Body: "Logs, because.", Cites: both}}))
	assert.Equal(t, []Event{{Kind: EventCited, Post: finding}}, x.start("lead-1").Events)
	assert.Equal(t, []Event{{Kind: EventCited, Post: finding}}, x.pause("worker-2").Delivery.Events, "once, for the first")
	x.refused("itself", x.as("worker-1", Command{Kind: DoCorrect, Target: finding, Post: &NewPost{
		Body: "Logs.", Cites: []Cite{{CitePost, finding}},
	}}))
}

// A pause that its creator was told of is not told again after a crash when it does not hold any
// more. That the holder left is.
func TestAPauseThatIsOver(t *testing.T) {
	x := started(t, nil)
	task := heldByWorker(x)
	x.pause("worker-1")
	x.pause("lead-1")
	x.ok(x.as("lead-1", Command{Kind: DoClose, Target: task, Outcome: TaskDone}))
	assert.Empty(t, x.again("lead-1"))

	x = started(t, nil)
	task = heldByWorker(x)
	x.ok(Command{Kind: DoGone, Member: "worker-1", Number: 1, Lost: true})
	left := x.pause("lead-1").Delivery.Events
	require.Len(t, left, 1)
	x.ok(x.as("worker-2", Command{Kind: DoClaim, Target: task}))
	assert.Equal(t, left, x.again("lead-1"))
}

func TestCallsOfThoseWhoLeftAreNotHeld(t *testing.T) {
	x := started(t, nil)
	x.held("worker-1", `{}`)
	res := x.ok(x.as("lead-1", Command{Kind: DoRetire, Target: "worker-1"}))
	assert.Empty(t, x.s.Held())
	assert.Empty(t, res.Stop, "it did not run")
}

func TestWhatIsNoJSON(t *testing.T) {
	x := started(t, nil)
	bad := json.RawMessage(`{"answer":`)
	for name, c := range map[string]Command{
		"output":   x.as("lead-1", Command{Kind: DoFinish, Output: bad}),
		"none":     x.as("lead-1", Command{Kind: DoFinish}),
		"args":     x.as("lead-1", Command{Kind: DoCalls, Calls: []Call{{Tool: "a", Status: CallHeld, Args: bad}}}),
		"decision": {Kind: DoDecide, Target: "x", Decision: &Decision{Output: bad}},
	} {
		_, err := x.apply(c)
		assert.ErrorIs(t, err, ErrBadCommand, name)
	}
}

func TestWhatACallerChangesStaysItsOwn(t *testing.T) {
	cfg := &Config{Roles: []Role{{Name: "lead"}, {Name: "worker"}}, Start: []string{"lead"}}
	entries, err := New(cfg, testTime)
	require.NoError(t, err)
	cfg.Roles[1].Name = "changed"
	s, err := Replay(entries)
	require.NoError(t, err)
	x := &script{t: t, s: s, entries: entries}
	x.start("lead-1").Team.Roles[1].Name = "changed"
	add := x.as("lead-1", Command{ID: "add", Kind: DoAdd, Role: "worker"})
	x.ok(add).Members[0] = "changed"
	assert.Equal(t, []string{"worker-1"}, x.ok(add).Members)
	id := x.post("lead-1", Fact, "Seen.", Cite{CiteFile, "a.txt"})
	x.s.Posts(&Query{})[1].Cites[0].ID = "changed"
	assert.Equal(t, "a.txt", x.lookup(id).Cites[0].ID)
}

func TestAnIDThatIsUsedForSomethingElse(t *testing.T) {
	x := newScript(t, nil)
	x.ok(Command{ID: "one", Kind: DoStart, Member: "lead-1"})
	_, err := x.apply(Command{ID: "one", Kind: DoStart, Member: "worker-9"})
	assert.ErrorIs(t, err, ErrBadCommand)
}

func TestReplayNeedsTheBeginning(t *testing.T) {
	_, err := Replay([]Entry{{Format: EntryFormat, Position: 1, Kind: "added", Member: "a-1", Role: "a"}})
	assert.ErrorContains(t, err, "does not begin")
}

// approved has a member told of a call that was approved, and that it has not run.
func (x *script) approved(member string) (string, []Event) {
	x.t.Helper()
	call := x.held(member, `{"path":"/x"}`)
	x.ok(Command{Kind: DoDecide, Target: call, Decision: &Decision{}})
	told := x.start(member).Events
	require.Equal(x.t, []EventKind{EventDecided}, kinds(told))
	return call, told
}

func TestAnApprovedCallIsToldUntilItRuns(t *testing.T) {
	x := started(t, nil)
	call, told := x.approved("worker-1")
	x.ok(x.as("worker-1", Command{Kind: DoHandBack}))
	assert.Equal(t, told, x.start("worker-1").Events, "after a hand-back")
	assert.Equal(t, told, x.pause("worker-1").Delivery.Events, "instead of a pause")
	pause := x.as("worker-1", Command{ID: "pause", Kind: DoPause})
	assert.Equal(t, told, x.ok(pause).Delivery.Events)
	x.ok(x.as("worker-1", Command{Kind: DoCalls, Calls: []Call{{ID: call, Status: CallStarted}}}))
	x.ok(x.as("worker-1", Command{Kind: DoCalls, Calls: []Call{{ID: call, Status: CallReturned}}}))
	assert.Equal(t, told, x.ok(pause).Delivery.Events, "a late copy of the pause does not pause it")
	x.ok(x.as("worker-1", Command{Kind: DoHandBack}))
	assert.Empty(t, x.start("worker-1").Events)
	assert.Nil(t, x.pause("worker-1").Delivery)
}

func TestAnApprovedCallWhileAnotherIsHeld(t *testing.T) {
	x := started(t, nil)
	calls := x.ok(x.as("worker-1", Command{Kind: DoCalls, Calls: []Call{
		{Tool: "a", Status: CallHeld}, {Tool: "b", Status: CallHeld},
	}})).Calls
	x.pause("worker-1")
	x.ok(Command{Kind: DoDecide, Target: calls[0], Decision: &Decision{}})
	told := x.messaged("worker-1")
	require.Equal(t, []EventKind{EventDecided, EventMessage}, kinds(told))
	assert.Nil(t, x.pause("worker-1").Delivery, "it still waits for the other")
	x.ok(Command{Kind: DoDecide, Target: calls[1], Decision: &Decision{Denied: true}})
	again := x.start("worker-1").Events
	require.Len(t, again, 2)
	assert.Equal(t, told[0], again[0])
}

func TestADecidedGateIsToldUntilItIsSettled(t *testing.T) {
	x := started(t, gated)
	x.ok(x.as("lead-1", Command{Kind: DoFinish, Output: output("disk")}))
	x.ok(x.as("lead-1", Command{Kind: DoGate, Gate: GateHeld}))
	x.pause("lead-1")
	x.ok(Command{Kind: DoDecide, Decision: &Decision{Output: json.RawMessage(`{"correct":true}`)}})
	told := x.start("lead-1").Events
	x.ok(x.as("lead-1", Command{Kind: DoHandBack}))
	assert.Equal(t, told, x.start("lead-1").Events)
	assert.Equal(t, told, x.pause("lead-1").Delivery.Events)
	assert.Equal(t, EndAccepted, x.ok(x.as("lead-1", Command{Kind: DoGate, Gate: GatePassed})).End.Kind)
}

// A task the host withdraws is closed with that: who created it and who holds it are told once.
func TestTheHostWithdrawsATask(t *testing.T) {
	x := started(t, nil)
	task := heldByWorker(x)
	x.pause("lead-1")
	x.ok(Command{Kind: DoHostWithdraw, Target: task, Reason: "Not now."})
	want := []Event{{Kind: EventWithdrawn, Post: task, Reason: "Not now."}}
	assert.Equal(t, want, x.start("lead-1").Events)
	assert.Equal(t, want, x.pause("worker-1").Delivery.Events)
}

// The decision on one proposal is not told again with that on the next.
func TestADecidedGateIsNotToldForTheNextProposal(t *testing.T) {
	x := started(t, gated)
	held := func(answer string) {
		x.ok(x.as("lead-1", Command{Kind: DoFinish, Output: output(answer)}))
		x.ok(x.as("lead-1", Command{Kind: DoGate, Gate: GateHeld}))
		x.pause("lead-1")
	}
	decide := func(verdict string) []Event {
		x.ok(Command{Kind: DoDecide, Decision: &Decision{Output: json.RawMessage(verdict)}})
		return x.start("lead-1").Events
	}
	held("disk")
	require.Len(t, decide(`{"left":2}`), 1)
	x.ok(x.as("lead-1", Command{Kind: DoGate, Gate: GateFailed}))
	held("network")
	events := decide(`{"left":0}`)
	require.Len(t, events, 1)
	assert.JSONEq(t, `{"left":0}`, string(events[0].Output))
}

// A member that is cut off as it has claimed a task it was offered is told that it holds it.
func TestAClaimThatWasCutOff(t *testing.T) {
	x := started(t, nil)
	x.pause("worker-1")
	task := x.post("lead-1", Task, "Check the disk.")
	require.Equal(t, []Event{{Kind: EventOpenTask, Post: task}}, x.start("worker-1").Events)
	x.ok(x.as("worker-1", Command{Kind: DoClaim, Target: task}))
	assert.Equal(t, []Event{{Kind: EventAssigned, Post: task}}, x.again("worker-1"))
	assert.Equal(t, []Event{{Kind: EventAssigned, Post: task}}, x.again("worker-1"), "and again")
}

// A pause that the creator has dealt with before it was told of it is not told.
func TestAPauseThatIsDealtWith(t *testing.T) {
	for name, act := range map[string]func(x *script, task string) Command{
		"closed":    func(x *script, task string) Command { return Command{Kind: DoClose, Target: task, Outcome: TaskDone} },
		"withdrawn": func(x *script, task string) Command { return Command{Kind: DoWithdraw, Target: task} },
		"asked about": func(x *script, task string) Command {
			return Command{Kind: DoPost, Post: &NewPost{Type: Question, Body: "Which?", Cites: []Cite{{CitePost, task}}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			x := started(t, nil)
			task := heldByWorker(x)
			x.pause("worker-1")
			x.ok(x.as("lead-1", act(x, task)))
			assert.Nil(t, x.pause("lead-1").Delivery)
			if name != "asked about" {
				return
			}
			x.start("worker-1")
			x.pause("worker-1")
			assert.Equal(t, []Event{{Kind: EventStopped, Post: task, Holder: "worker-1"}}, x.start("lead-1").Events)
		})
	}
}

// That a holder left is told, also when another has the task by then.
func TestALeaveIsToldThoughTheTaskIsTaken(t *testing.T) {
	x := started(t, nil)
	task := heldByWorker(x)
	x.ok(Command{Kind: DoGone, Member: "worker-1", Number: 1, Lost: true})
	x.ok(x.as("worker-2", Command{Kind: DoClaim, Target: task}))
	assert.Equal(t, []Event{{Kind: EventStopped, Post: task, Holder: "worker-1", Reason: "worker-1 was lost."}},
		x.pause("lead-1").Delivery.Events)
}
