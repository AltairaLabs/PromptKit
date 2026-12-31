package team

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
)

func gated(c *Config) { c.Gated = true }

func TestCallsOfALostStartAreUnknown(t *testing.T) {
	x := started(t, nil)
	x.called("worker-1")
	cut := x.ok(x.as("worker-1", Command{Kind: DoCalls, Calls: []Call{
		{Tool: "deploy", Status: CallStarted}, {Tool: "search", Status: CallStarted},
	}})).Calls
	assert.Equal(t, []string{"worker-1/call-2", "worker-1/call-3"}, cut)
	x.ok(x.as("worker-1", Command{Kind: DoCalls, Calls: []Call{{ID: cut[1], Status: CallReturned}}}))
	x.ok(Command{Kind: DoGone, Member: "worker-1", Number: 1})
	assert.Equal(t, []Event{
		{Kind: EventUnknown, Call: &Call{ID: cut[0], Tool: "deploy", Status: CallUnknown}},
	}, x.start("worker-1").Events)
	x.refused(cut[0], x.as("worker-1", Command{Kind: DoPost, Post: &NewPost{
		Type: Fact, Body: "Deployed.", Cites: []Cite{{CiteCall, cut[0]}},
	}}))
}

func TestAMemberKeepsItsOwnCalls(t *testing.T) {
	x := started(t, nil)
	call := x.called("worker-1").ID
	_, err := x.apply(x.as("worker-2", Command{Kind: DoCalls, Calls: []Call{{ID: call, Status: CallDenied}}}))
	assert.ErrorIs(t, err, ErrBadCommand)
	_, err = x.apply(x.as("worker-1", Command{Kind: DoCalls, Calls: []Call{{Tool: "a", Status: "maybe"}}}))
	assert.ErrorIs(t, err, ErrBadCommand)
	_, err = x.apply(x.as("worker-1", Command{Kind: DoCalls, Calls: []Call{{Status: CallStarted}}}))
	assert.ErrorIs(t, err, ErrBadCommand, "a new call has a tool")
}

func TestHeldCallKeepsItsArguments(t *testing.T) {
	x := started(t, nil)
	call := x.held("worker-1", `{"path":"/secret"}`)
	assert.Equal(t, []HeldCall{{
		Member: "worker-1", Call: Call{ID: call, Tool: "search", Status: CallHeld, Args: json.RawMessage(`{"path":"/secret"}`)},
	}}, x.s.Held())
	x.ok(Command{Kind: DoDecide, Target: call, Decision: &Decision{}})
	assert.Empty(t, x.s.Held())
	assert.Equal(t, []Event{{Kind: EventDecided, Call: &Call{
		ID: call, Tool: "search", Status: CallApproved, Args: json.RawMessage(`{"path":"/secret"}`),
	}}}, x.start("worker-1").Events)
	x.ok(x.as("worker-1", Command{Kind: DoCalls, Calls: []Call{{ID: call, Status: CallStarted}}}))
	x.ok(x.as("worker-1", Command{Kind: DoCalls, Calls: []Call{{ID: call, Status: CallReturned}}}))
	x.post("worker-2", Fact, "Seen.", Cite{CiteCall, call})
}

func TestDecisionReachesItsMember(t *testing.T) {
	x := started(t, nil)
	denied, answered := x.held("worker-1", `{}`), x.held("worker-2", `{}`)
	x.ok(Command{Kind: DoDecide, Target: denied, Decision: &Decision{Denied: true, Reason: "not today"}})
	assert.Equal(t, MemberHeld, x.status("worker-2"), "its own call still waits")
	x.refused("no call waits", Command{Kind: DoDecide, Target: denied, Decision: &Decision{}})
	x.ok(Command{Kind: DoDecide, Target: answered, Decision: &Decision{Output: json.RawMessage(`{"lines":3}`)}})
	assert.Equal(t, []Event{{
		Kind: EventDecided, Call: &Call{ID: denied, Tool: "search", Status: CallDenied, Args: json.RawMessage(`{}`)},
		Reason: "not today",
	}}, x.start("worker-1").Events)
	assert.Equal(t, []Event{{
		Kind: EventDecided, Call: &Call{ID: answered, Tool: "search", Status: CallReturned, Args: json.RawMessage(`{}`)},
		Output: json.RawMessage(`{"lines":3}`),
	}}, x.start("worker-2").Events)
	x.post("worker-1", Fact, "Three lines.", Cite{CiteCall, answered})
}

func TestAMemberWaitsForAllItsDecisions(t *testing.T) {
	x := started(t, nil)
	ids := x.ok(x.as("worker-1", Command{Kind: DoCalls, Calls: []Call{
		{Tool: "a", Status: CallHeld}, {Tool: "b", Status: CallHeld},
	}})).Calls
	x.ok(Command{Kind: DoDecide, Target: ids[0], Decision: &Decision{}})
	assert.Nil(t, x.pause("worker-1").Delivery, "the other still waits")
	assert.Equal(t, MemberHeld, x.status("worker-1"))
	assert.Len(t, x.ok(Command{Kind: DoDecide, Target: ids[1], Decision: &Decision{}}).Wake, 1)
	assert.Len(t, x.start("worker-1").Events, 2)
}

func TestADecisionBeforeTheMemberStopped(t *testing.T) {
	x := started(t, nil)
	id := x.ok(x.as("worker-1", Command{Kind: DoCalls, Calls: []Call{{Tool: "a", Status: CallHeld}}})).Calls[0]
	x.ok(Command{Kind: DoDecide, Target: id, Decision: &Decision{}})
	assert.Len(t, x.pause("worker-1").Delivery.Events, 1)
	assert.Equal(t, MemberRunning, x.status("worker-1"))
}

func TestHeldMemberIsNotWokenByAnythingElse(t *testing.T) {
	x := started(t, nil)
	question := x.post("worker-1", Question, "?")
	call := x.held("worker-1", `{}`)
	x.post("worker-2", Finding, "Yes.", Cite{CitePost, question})
	assert.Equal(t, MemberHeld, x.status("worker-1"))
	x.ok(Command{Kind: DoDecide, Target: call, Decision: &Decision{}})
	assert.Equal(t, []EventKind{EventCited, EventDecided}, kinds(x.start("worker-1").Events))
}

func kinds(events []Event) []EventKind {
	var got []EventKind
	for _, e := range events {
		got = append(got, e.Kind)
	}
	return got
}

func TestProposalWithoutAGateEndsTheTeam(t *testing.T) {
	x := started(t, nil)
	res := x.ok(x.as("lead-1", Command{Kind: DoFinish, Output: output("disk")}))
	assert.Equal(t, &End{Kind: EndAccepted, Output: output("disk")}, res.End)
	assert.False(t, res.Gate)
	assert.Equal(t, []string{"lead-1", "worker-1", "worker-2"}, res.Stop)
}

func TestOneProposalAtATime(t *testing.T) {
	x := started(t, func(c *Config) { gated(c); self(c) })
	assert.True(t, x.ok(x.as("lead-1", Command{Kind: DoFinish, Output: output("disk")})).Gate)
	x.refused("being checked", x.as("worker-1", Command{Kind: DoFinish, Output: output("network")}))
	x.post("worker-1", Question, "The others go on.")
	_, err := x.apply(x.as("worker-1", Command{Kind: DoGate, Gate: GatePassed}))
	assert.ErrorIs(t, err, ErrBadCommand, "it is not its proposal")
	x.ok(x.as("lead-1", Command{Kind: DoGate, Gate: GateFailed, Output: json.RawMessage(`{"hint":"no"}`)}))
	assert.Nil(t, x.s.Ended())
	x.ok(x.as("worker-1", Command{Kind: DoFinish, Output: output("network")}))
	res := x.ok(x.as("worker-1", Command{Kind: DoGate, Gate: GatePassed}))
	assert.Equal(t, &End{Kind: EndAccepted, Output: output("network")}, res.End)
}

func TestGateThatDidNotRunEndsTheTeam(t *testing.T) {
	for outcome, want := range map[GateOutcome]EndKind{GateError: EndFailed, GateDenied: EndDenied} {
		x := started(t, gated)
		x.ok(x.as("lead-1", Command{Kind: DoFinish, Output: output("disk")}))
		res := x.ok(x.as("lead-1", Command{Kind: DoGate, Gate: outcome, Reason: "it broke"}))
		assert.Equal(t, &End{Kind: want, Reason: "it broke"}, res.End)
	}
}

func TestHeldGate(t *testing.T) {
	x := started(t, func(c *Config) { gated(c); self(c) })
	x.ok(x.as("lead-1", Command{Kind: DoFinish, Output: output("disk")}))
	x.refused("no gate waits", Command{Kind: DoDecide, Decision: &Decision{}})
	x.ok(x.as("lead-1", Command{Kind: DoGate, Gate: GateHeld}))
	x.pause("lead-1")
	assert.Equal(t, MemberHeld, x.status("lead-1"))
	x.pause("worker-1")
	x.pause("worker-2")
	assert.Nil(t, x.s.Ended(), "a held gate is not a stall")
	x.ok(Command{Kind: DoDecide, Decision: &Decision{Output: json.RawMessage(`{"correct":true}`)}})
	assert.Equal(t, []Event{{Kind: EventGate, Call: &Call{Status: CallReturned}, Output: json.RawMessage(`{"correct":true}`)}},
		x.start("lead-1").Events)
	assert.Equal(t, EndAccepted, x.ok(x.as("lead-1", Command{Kind: DoGate, Gate: GatePassed})).End.Kind)
}

func TestDeniedGateEndsTheTeamAtOnce(t *testing.T) {
	x := started(t, gated)
	x.ok(x.as("lead-1", Command{Kind: DoFinish, Output: output("disk")}))
	x.ok(x.as("lead-1", Command{Kind: DoGate, Gate: GateHeld}))
	x.pause("lead-1")
	res := x.ok(Command{Kind: DoDecide, Decision: &Decision{Denied: true, Reason: "not today"}})
	assert.Equal(t, &End{Kind: EndDenied, Reason: "not today"}, res.End)
}

func TestTheProposerIsCutOffWhileItsGateRuns(t *testing.T) {
	x := started(t, gated)
	x.ok(x.as("lead-1", Command{Kind: DoFinish, Output: output("disk")}))
	x.ok(Command{Kind: DoGone, Member: "lead-1", Number: 1})
	assert.Equal(t, []Event{{Kind: EventGate, Call: &Call{Status: CallUnknown}, Output: output("disk")}},
		x.start("lead-1").Events, "it runs the gate of the same proposal again")
	assert.Equal(t, EndAccepted, x.ok(x.as("lead-1", Command{Kind: DoGate, Gate: GatePassed})).End.Kind)
}

func TestTheProposerLeaves(t *testing.T) {
	for name, leave := range map[string]func(x *script){
		"lost":    func(x *script) { x.ok(Command{Kind: DoGone, Member: "worker-1", Number: 1, Lost: true}) },
		"retired": func(x *script) { x.ok(x.as("lead-1", Command{Kind: DoRetire, Target: "worker-1"})) },
	} {
		t.Run(name, func(t *testing.T) {
			x := started(t, func(c *Config) { gated(c); self(c) })
			x.ok(x.as("worker-1", Command{Kind: DoFinish, Output: output("disk")}))
			leave(x)
			assert.True(t, x.ok(x.as("lead-1", Command{Kind: DoFinish, Output: output("network")})).Gate)
		})
	}
}

func TestNothingIsAcceptedAfterTheEnd(t *testing.T) {
	x := started(t, nil)
	finish := x.as("lead-1", Command{ID: "finish", Kind: DoFinish, Output: output("disk")})
	res := x.ok(finish)
	_, err := x.apply(x.as("worker-1", Command{Kind: DoPost, Post: &NewPost{Type: Question, Body: "?"}}))
	assert.ErrorIs(t, err, ErrEnded)
	_, err = x.apply(Command{Kind: DoEnd, End: &End{Kind: EndCanceled}})
	assert.ErrorIs(t, err, ErrEnded)
	assert.Equal(t, res, x.ok(finish), "sent again, it has the result it had")
	assert.Equal(t, []Due{{Run: true}}, x.s.Due())
	x.ok(Command{Kind: DoResumed})
	assert.Empty(t, x.s.Due())
	assert.Equal(t, EndAccepted, x.s.Ended().Kind)
	assert.ErrorIs(t, x.s.CanRead("lead-1", 1), ErrNotMember)
}

func TestTheHostEndsTheTeam(t *testing.T) {
	x := started(t, nil)
	_, err := x.apply(Command{Kind: DoResumed})
	assert.ErrorIs(t, err, ErrBadCommand, "it has not ended")
	res := x.ok(Command{Kind: DoEnd, End: &End{Kind: EndBudget, Reason: "max cost"}})
	assert.Equal(t, &End{Kind: EndBudget, Reason: "max cost"}, res.End)
	assert.Len(t, res.Stop, 3)
}
