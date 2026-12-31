package team

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An instance that never saw a member before has only what the board returns.
func TestTheBoardGivesTheNumberToStartWith(t *testing.T) {
	x := started(t, nil)
	x.pause("worker-1")
	res := x.ok(x.as("lead-1", Command{Kind: DoAssign, Target: "worker-1", Post: &NewPost{Body: "Check."}}))
	due := []Due{{Member: "worker-1", Role: "worker", Number: 1}}
	assert.Equal(t, due, res.Wake)
	assert.Equal(t, due, x.s.Due())
	assert.Equal(t, 2, x.ok(Command{Kind: DoStart, Member: due[0].Member, Number: due[0].Number}).Number)
	res = x.ok(x.as("lead-1", Command{Kind: DoRetire, Target: "worker-1"}))
	assert.Equal(t, []Member{{ID: "worker-1", Role: "worker", Status: MemberRetired, Number: 2}}, res.Stop)
}

func TestAMessageToAMemberThatWaitsForADecision(t *testing.T) {
	x := started(t, nil)
	call := x.held("lead-1", `{}`)
	x.refused("waits for a decision", x.as("lead-1", Command{Kind: DoStart}))
	x.ok(x.as("lead-1", Command{Kind: DoStart, Message: true}))
	assert.Len(t, x.s.Held(), 1)
	x.post("lead-1", Question, "Can it wait?")
	x.pause("lead-1")
	assert.Equal(t, MemberHeld, x.status("lead-1"))

	x.ok(x.as("lead-1", Command{Kind: DoStart, Message: true}))
	assert.Empty(t, x.ok(Command{Kind: DoDecide, Target: call, Decision: &Decision{}}).Wake)
	assert.Equal(t, []EventKind{EventDecided}, kinds(x.pause("lead-1").Delivery.Events))
}

func TestAMessageWhileTheGateIsHeld(t *testing.T) {
	x := started(t, gated)
	x.ok(x.as("lead-1", Command{Kind: DoFinish, Output: output("disk")}))
	x.ok(x.as("lead-1", Command{Kind: DoGate, Gate: GateHeld}))
	x.pause("lead-1")
	x.ok(x.as("lead-1", Command{Kind: DoStart, Message: true}))
	x.ok(Command{Kind: DoDecide, Decision: &Decision{}})
	assert.Equal(t, []EventKind{EventGate}, kinds(x.pause("lead-1").Delivery.Events))
	_, err := x.apply(x.as("lead-1", Command{Kind: DoPause}))
	assert.ErrorIs(t, err, ErrBadCommand, "it has yet to say what the gate came to")
}

func TestAnIDOfAnotherMembersCommand(t *testing.T) {
	x := started(t, nil)
	x.ok(x.as("worker-1", Command{ID: "1", Kind: DoPost, Post: &NewPost{Type: Question, Body: "Mine?"}}))
	for name, c := range map[string]Command{
		"another member": x.as("worker-2", Command{ID: "1", Kind: DoPost, Post: &NewPost{Type: Question, Body: "Or mine?"}}),
		"another kind":   x.as("worker-1", Command{ID: "1", Kind: DoPause}),
	} {
		_, err := x.apply(c)
		assert.ErrorIs(t, err, ErrBadCommand, name)
	}
}

func TestAMemberThatIsHandedBack(t *testing.T) {
	x := started(t, nil)
	question := x.post("worker-1", Question, "?")
	x.post("lead-1", Finding, "Yes.", Cite{CitePost, question})
	require.Len(t, x.pause("worker-1").Delivery.Events, 1)
	task := x.post("lead-1", Task, "Check.")
	x.ok(x.as("lead-1", Command{Kind: DoAssign, Target: "worker-1", Task: task}))
	res := x.ok(x.as("worker-1", Command{Kind: DoHandBack}))
	assert.Equal(t, []Due{{Member: "worker-1", Role: "worker", Number: 1}}, res.Wake)
	_, err := x.apply(x.as("worker-1", Command{Kind: DoPause}))
	assert.ErrorIs(t, err, ErrStale)
	assert.Equal(t, []Event{{Kind: EventAssigned, Post: task}}, x.start("worker-1").Events, "only what is new to it")
}

func TestNoHandBackInTheMiddleOfACall(t *testing.T) {
	x := started(t, gated)
	call := x.ok(x.as("worker-1", Command{Kind: DoCalls, Calls: []Call{{Tool: "a", Status: CallStarted}}})).Calls[0]
	_, err := x.apply(x.as("worker-1", Command{Kind: DoHandBack}))
	assert.ErrorIs(t, err, ErrBadCommand)
	x.ok(x.as("worker-1", Command{Kind: DoCalls, Calls: []Call{{ID: call, Status: CallReturned}}}))
	x.ok(x.as("worker-1", Command{Kind: DoHandBack}))
	x.ok(x.as("lead-1", Command{Kind: DoFinish, Output: output("disk")}))
	_, err = x.apply(x.as("lead-1", Command{Kind: DoHandBack}))
	assert.ErrorIs(t, err, ErrBadCommand, "nor while its gate runs")
}

func TestWhoTheHostActedForAndWhy(t *testing.T) {
	x := started(t, nil)
	id := x.post("worker-1", Question, "?")
	x.ok(Command{Kind: DoHostWithdraw, Target: id, By: "person-7", Reason: "It names a customer."})
	assert.Equal(t, []Event{{Kind: EventWithdrawn, Post: id, Reason: "It names a customer."}},
		x.pause("worker-1").Delivery.Events)
	assert.Equal(t, "It names a customer.", x.lookup(id).Reason)
	var by []string
	for i := range x.entries {
		if done := x.entries[i].Done; done != nil && done.Kind == DoHostWithdraw {
			by = append(by, done.By)
		}
	}
	assert.Equal(t, []string{"person-7"}, by)
}

func TestWhichCommandsAreTheHosts(t *testing.T) {
	for _, k := range []Kind{DoHostWithdraw, DoDecide, DoGone, DoLimit, DoEnd, DoResumed} {
		assert.True(t, k.ByHost(), k)
	}
	for _, k := range []Kind{
		DoStart, DoPause, DoHandBack, DoPost, DoCorrect, DoWithdraw, DoClaim, DoClose, DoAssign, DoAdd, DoRetire,
		DoCalls, DoFinish, DoGate,
	} {
		assert.False(t, k.ByHost(), k)
	}
	assert.True(t, Kind("later").ByHost(), "one it does not know is not a member's")
}
