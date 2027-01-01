package team

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWhatWakesAMember(t *testing.T) {
	cite := func(id string) Cite { return Cite{CitePost, id} }
	for name, tt := range map[string]struct {
		// before runs while lead-1 works, and act once it has paused.
		before func(x *script) string
		act    func(x *script, id string)
		// want is what wakes lead-1, given the ID before returned. Nil: nothing does.
		want func(id string) []Event
	}{
		"a task assigned to it": {
			act: func(x *script, _ string) {
				x.ok(x.as("worker-1", Command{Kind: DoAssign, Target: "lead-1", Post: &NewPost{Body: "Decide."}}))
			},
			want: func(string) []Event { return []Event{{Kind: EventAssigned, Post: "worker-1/post-1"}} },
		},
		"a post that cites one of its own": {
			before: func(x *script) string { return x.post("lead-1", Question, "Is it full?") },
			act: func(x *script, id string) {
				x.post("worker-1", Fact, "It is.", x.called("worker-1"), cite(id))
			},
			want: func(string) []Event { return []Event{{Kind: EventCited, Post: "worker-1/post-1"}} },
		},
		"a correction to one it cited": {
			before: func(x *script) string {
				fact := x.post("worker-1", Fact, "It is full.", x.called("worker-1"))
				x.post("lead-1", Finding, "Logs.", cite(fact))
				return fact
			},
			act: func(x *script, id string) {
				x.ok(x.as("worker-1", Command{Kind: DoCorrect, Target: id, Post: &NewPost{Body: "Half full."}}))
			},
			want: func(id string) []Event { return []Event{{Kind: EventRevised, Post: id}} },
		},
		"a withdrawal of one it cited through another": {
			before: func(x *script) string {
				fact := x.post("worker-1", Fact, "It is full.", x.called("worker-1"))
				finding := x.post("worker-2", Finding, "Logs.", cite(fact))
				x.post("lead-1", Finding, "Turn off logs.", cite(finding))
				return fact
			},
			act:  func(x *script, id string) { x.ok(x.as("worker-1", Command{Kind: DoWithdraw, Target: id})) },
			want: func(id string) []Event { return []Event{{Kind: EventWithdrawn, Post: id}} },
		},
		"the host withdrawing one of its own": {
			before: func(x *script) string { return x.post("lead-1", Question, "Is it full?") },
			act:    func(x *script, id string) { x.ok(Command{Kind: DoHostWithdraw, Target: id}) },
			want:   func(id string) []Event { return []Event{{Kind: EventWithdrawn, Post: id}} },
		},
		"a new open task": {
			act:  func(x *script, _ string) { x.post("worker-1", Task, "Check.") },
			want: func(string) []Event { return []Event{{Kind: EventOpenTask, Post: "worker-1/post-1"}} },
		},
		"a task it made, closed": {
			before: func(x *script) string {
				task := x.post("lead-1", Task, "Check.")
				x.ok(x.as("worker-1", Command{Kind: DoClaim, Target: task}))
				return task
			},
			act: func(x *script, id string) {
				x.ok(x.as("worker-1", Command{Kind: DoClose, Target: id, Outcome: TaskDropped}))
			},
			want: func(id string) []Event { return []Event{{Kind: EventClosed, Post: id, Outcome: TaskDropped}} },
		},
		"a task it gave out, closed": {
			before: func(x *script) string {
				task := x.post("worker-2", Task, "Check.")
				x.ok(x.as("lead-1", Command{Kind: DoAssign, Target: "worker-1", Task: task}))
				return task
			},
			act: func(x *script, id string) {
				x.ok(x.as("worker-1", Command{Kind: DoClose, Target: id, Outcome: TaskDone}))
			},
			want: func(id string) []Event { return []Event{{Kind: EventClosed, Post: id, Outcome: TaskDone}} },
		},
		"its own task, reopened": {
			before: func(x *script) string {
				task := x.post("lead-1", Task, "Check.")
				x.ok(x.as("worker-1", Command{Kind: DoClaim, Target: task}))
				return task
			},
			act: func(x *script, _ string) {
				x.ok(Command{Kind: DoGone, Member: "worker-1", Number: 1, Lost: true})
			},
			want: func(id string) []Event { return []Event{{Kind: EventOpenTask, Post: id}} },
		},
		"not a post that has nothing to do with it": {
			before: func(x *script) string { return x.post("worker-2", Question, "?") },
			act:    func(x *script, id string) { x.post("worker-1", Fact, "Yes.", x.called("worker-1"), cite(id)) },
		},
		"not a new open task, when it holds one": {
			before: func(x *script) string {
				task := x.post("worker-1", Task, "One.")
				x.ok(x.as("lead-1", Command{Kind: DoClaim, Target: task}))
				return task
			},
			act: func(x *script, _ string) { x.post("worker-1", Task, "Two.") },
		},
	} {
		t.Run(name, func(t *testing.T) {
			x := started(t, self)
			id := ""
			if tt.before != nil {
				id = tt.before(x)
			}
			x.pause("lead-1")
			require.Equal(t, MemberPaused, x.status("lead-1"))
			tt.act(x, id)
			if tt.want == nil {
				assert.Equal(t, MemberPaused, x.status("lead-1"))
				return
			}
			require.Equal(t, MemberDue, x.status("lead-1"))
			assert.Equal(t, tt.want(id), x.start("lead-1").Events)
			assert.Nil(t, x.pause("lead-1").Delivery, "it is told once")
		})
	}
}

func TestItsOwnNewTaskDoesNotWakeIt(t *testing.T) {
	x := started(t, nil)
	x.post("lead-1", Task, "Check the disk.")
	assert.Nil(t, x.pause("lead-1").Delivery)
	assert.Equal(t, MemberPaused, x.status("lead-1"))
}

func TestOneCiterIsToldOnce(t *testing.T) {
	x := started(t, nil)
	a := x.post("worker-1", Question, "a")
	b := x.post("worker-1", Question, "b")
	x.post("lead-1", Finding, "Both.", Cite{CitePost, a}, Cite{CitePost, b})
	x.post("lead-1", Finding, "Again.", Cite{CitePost, a})
	assert.Equal(t, []Event{
		{Kind: EventCited, Post: "lead-1/post-1"}, {Kind: EventCited, Post: "lead-1/post-2"},
	}, x.pause("worker-1").Delivery.Events)
	x.ok(x.as("worker-1", Command{Kind: DoWithdraw, Target: a}))
	assert.Equal(t, []Event{{Kind: EventWithdrawn, Post: a}}, x.pause("lead-1").Delivery.Events)
	assert.Nil(t, x.pause("worker-1").Delivery, "it withdrew the post itself")
}

func TestPauseWithSomethingWaitingDoesNotPause(t *testing.T) {
	x := started(t, nil)
	before := x.post("worker-1", Question, "Is it full?")
	x.post("worker-2", Finding, "It is.", Cite{CitePost, before})
	res := x.pause("worker-1")
	assert.Equal(t, []Event{{Kind: EventCited, Post: "worker-2/post-1"}}, res.Delivery.Events)
	assert.Equal(t, MemberRunning, x.status("worker-1"))
	assert.Equal(t, 0, res.Delivery.After, "nothing was on the board when it started")
	x.post("worker-2", Finding, "Really.", Cite{CitePost, before})
	assert.Equal(t, 2, x.pause("worker-1").Delivery.After)
	assert.Nil(t, x.pause("worker-1").Delivery)
	assert.Equal(t, MemberPaused, x.status("worker-1"))
}

func TestAMessageWakesAPausedMember(t *testing.T) {
	x := started(t, nil)
	x.pause("lead-1")
	x.refused("nothing to do", x.as("lead-1", Command{Kind: DoStart}))
	res := x.ok(Command{ID: "m", Kind: DoMessage, Member: "lead-1", Message: hello})
	assert.Equal(t, []Due{{Member: "lead-1", Role: "lead", Number: 1}}, res.Wake)
	assert.Equal(t, []Event{{Kind: EventMessage, ID: "m", Message: hello}}, x.start("lead-1").Events)
	assert.Nil(t, x.pause("worker-1").Delivery, "it is told to nobody else")
	assert.Empty(t, x.s.Posts(&Query{}), "and is not a post")
}

func TestAMessageToAMemberThatRunsKeepsTheTeamFromStalling(t *testing.T) {
	x := started(t, nil)
	x.pause("worker-1")
	x.pause("worker-2")
	assert.Empty(t, x.ok(Command{ID: "m", Kind: DoMessage, Member: "lead-1", Message: hello}).Wake)
	assert.Equal(t, []Event{{Kind: EventMessage, ID: "m", Message: hello}}, x.pause("lead-1").Delivery.Events)
	assert.Nil(t, x.s.Ended())
	assert.Equal(t, EndStalled, x.pause("lead-1").End.Kind, "once it was given")
}

func TestAMessageThatComesAsAMemberStopsForADecision(t *testing.T) {
	x := started(t, nil)
	x.ok(x.as("lead-1", Command{Kind: DoCalls, Calls: []Call{{Tool: "search", Status: CallHeld}}}))
	x.ok(Command{ID: "m", Kind: DoMessage, Member: "lead-1", Message: hello})
	assert.Equal(t, []Event{{Kind: EventMessage, ID: "m", Message: hello}}, x.pause("lead-1").Delivery.Events)
	assert.Nil(t, x.pause("lead-1").Delivery)
	assert.Equal(t, MemberHeld, x.status("lead-1"))
}

func TestAMessageThatCannotBePassedOn(t *testing.T) {
	x := started(t, nil)
	x.ok(x.as("lead-1", Command{Kind: DoRetire, Target: "worker-1"}))
	x.refused("no member", Command{Kind: DoMessage, Member: "worker-1", Message: hello})
	x.refused("no member", Command{Kind: DoMessage, Member: "worker-9", Message: hello})
	for _, bad := range []string{"", `{"a":`} {
		_, err := x.apply(Command{Kind: DoMessage, Member: "lead-1", Message: json.RawMessage(bad)})
		assert.ErrorIs(t, err, ErrBadCommand, bad)
	}
}

func TestOpenTaskWakesOneThenTheOthers(t *testing.T) {
	x := started(t, nil)
	x.pause("worker-1")
	x.pause("worker-2")
	x.post("lead-1", Task, "Check the disk.")
	assert.Equal(t, []MemberStatus{MemberDue, MemberPaused}, []MemberStatus{x.status("worker-1"), x.status("worker-2")})
	x.pause("lead-1")
	x.start("worker-1")
	assert.Equal(t, MemberPaused, x.status("worker-2"), "worker-1 may still take it")
	res := x.pause("worker-1")
	assert.Equal(t, []Due{{Member: "worker-2", Role: "worker", Number: 1}}, res.Wake)
	assert.Nil(t, x.s.Ended())
	x.start("worker-2")
	res = x.pause("worker-2")
	assert.Equal(t, &End{Kind: EndStalled, Reason: res.End.Reason}, x.s.Ended())
}

func TestAWorkingMemberIsOfferedAnOpenTaskWhenItWouldPause(t *testing.T) {
	x := started(t, nil)
	task := x.post("lead-1", Task, "Check the disk.")
	assert.Equal(t, []Event{{Kind: EventOpenTask, Post: task}}, x.pause("worker-1").Delivery.Events)
	assert.Nil(t, x.pause("worker-2").Delivery, "worker-1 has just been offered it")
	assert.Equal(t, MemberPaused, x.status("worker-2"))
}

func TestHolderIsRemindedOnce(t *testing.T) {
	x := started(t, nil)
	task := x.post("lead-1", Task, "Check the disk.")
	x.ok(x.as("worker-1", Command{Kind: DoClaim, Target: task}))
	x.pause("worker-2")
	x.pause("worker-1")
	assert.Equal(t, MemberPaused, x.status("worker-1"), "the lead still works: no reminder")
	x.pause("lead-1")
	require.Equal(t, MemberDue, x.status("worker-1"))
	assert.Equal(t, []Event{{Kind: EventUnclosed, Post: task}}, x.start("worker-1").Events)
	x.pause("worker-1")
	require.Nil(t, x.s.Ended(), "who made the task is told first")
	assert.Equal(t, MemberPaused, x.status("worker-1"), "it is not told twice")
	assert.Equal(t, []Event{{Kind: EventUnclosed, Post: task, Holder: "worker-1"}}, x.start("lead-1").Events)
	assert.Equal(t, EndStalled, x.pause("lead-1").End.Kind, "once")
}

// unclosed is a team in which worker-1 holds a task that maker made, and everybody has paused
// with worker-1 reminded of it.
func unclosed(t *testing.T, cfg func(*Config), maker string) (*script, string) {
	t.Helper()
	x := started(t, cfg)
	task := x.post(maker, Task, "Check the disk.")
	x.ok(x.as("worker-1", Command{Kind: DoClaim, Target: task}))
	x.pause("worker-2")
	x.pause("lead-1")
	x.pause("worker-1")
	x.start("worker-1")
	return x, task
}

func TestWhoeverMadeTheTaskIsToldBeforeTheTeamStalls(t *testing.T) {
	x, task := unclosed(t, self, "worker-2")
	x.pause("worker-1")
	assert.Equal(t, []Due{{Member: "worker-2", Role: "worker", Number: 1}}, x.s.Due())
	assert.Equal(t, []Event{{Kind: EventUnclosed, Post: task, Holder: "worker-1"}}, x.start("worker-2").Events)
	x.ok(x.as("worker-2", Command{Kind: DoFinish, Output: output("disk")}))
	assert.Equal(t, EndAccepted, x.s.Ended().Kind, "it can go on without it")
}

func TestWhoGaveOutTheTaskIsToldToo(t *testing.T) {
	x := started(t, self) // or the lead is told anyway
	task := x.post("worker-2", Task, "Check the disk.")
	x.ok(x.as("lead-1", Command{Kind: DoAssign, Target: "worker-1", Task: task}))
	x.pause("worker-2")
	x.pause("lead-1")
	require.NotNil(t, x.pause("worker-1").Delivery, "it is given the task")
	x.pause("worker-1")
	x.start("worker-1") // for the reminder
	x.pause("worker-1")
	assert.Equal(t, []Due{
		{Member: "lead-1", Role: "lead", Number: 1}, {Member: "worker-2", Role: "worker", Number: 1},
	}, x.s.Due())
}

// A maker that asks its holder what it is waiting for does not keep the team going.
func TestAMakerIsToldOnceWhateverItPosts(t *testing.T) {
	x, task := unclosed(t, nil, "lead-1")
	x.pause("worker-1")
	x.start("lead-1")
	x.post("lead-1", Question, "What does it take?")
	x.pause("lead-1")
	assert.Equal(t, []Event{{Kind: EventUnclosed, Post: task}}, x.start("worker-1").Events, "the board has changed")
	assert.Equal(t, EndStalled, x.pause("worker-1").End.Kind)
}

func TestAMakerIsToldOfTheNextHolder(t *testing.T) {
	x, task := unclosed(t, nil, "lead-1")
	x.pause("worker-1")
	x.start("lead-1")
	x.ok(x.as("lead-1", Command{Kind: DoRetire, Target: "worker-1"}))
	x.pause("lead-1")
	x.start("worker-2")
	x.ok(x.as("worker-2", Command{Kind: DoClaim, Target: task}))
	x.pause("worker-2")
	x.start("worker-2")
	x.pause("worker-2")
	assert.Equal(t, []Event{{Kind: EventUnclosed, Post: task, Holder: "worker-2"}}, x.start("lead-1").Events)
}

func TestAHolderThatMadeTheTask(t *testing.T) {
	x, task := unclosed(t, nil, "worker-1")
	x.pause("worker-1")
	assert.Equal(t, []Event{{Kind: EventUnclosed, Post: task, Holder: "worker-1"}}, x.start("lead-1").Events)

	x, _ = unclosed(t, self, "worker-1")
	assert.Equal(t, EndStalled, x.pause("worker-1").End.Kind, "there is no lead to tell")
}

// A worker that made the task can neither retire its holder nor finish: the lead is told too.
func TestTheLeadIsToldOfATaskAWorkerMade(t *testing.T) {
	x, task := unclosed(t, nil, "worker-2")
	x.pause("worker-1")
	for _, id := range []string{"lead-1", "worker-2"} {
		assert.Equal(t, []Event{{Kind: EventUnclosed, Post: task, Holder: "worker-1"}}, x.start(id).Events, id)
	}
}

func TestTheMakerOfTheTaskHasLeft(t *testing.T) {
	for name, tt := range map[string]struct {
		cfg func(*Config)
		due int
	}{"led: the lead is told": {nil, 1}, "self-organized: nobody is": {self, 0}} {
		t.Run(name, func(t *testing.T) {
			x := started(t, tt.cfg)
			task := x.post("worker-2", Task, "Check the disk.")
			x.ok(x.as("worker-1", Command{Kind: DoClaim, Target: task}))
			x.ok(x.as(map[bool]string{true: "lead-1", false: "worker-2"}[tt.due > 0], Command{Kind: DoRetire, Target: "worker-2"}))
			x.pause("lead-1")
			x.pause("worker-1")
			x.start("worker-1")
			x.pause("worker-1")
			assert.Equal(t, tt.due == 0, x.s.Ended() != nil)
			if tt.due > 0 {
				assert.Equal(t, []Event{{Kind: EventUnclosed, Post: task, Holder: "worker-1"}}, x.start("lead-1").Events)
			}
		})
	}
}

func TestHolderIsRemindedAgainOnceTheBoardChanged(t *testing.T) {
	x := started(t, nil)
	task := x.post("lead-1", Task, "Check the disk.")
	x.ok(x.as("worker-1", Command{Kind: DoClaim, Target: task}))
	x.pause("worker-2")
	x.pause("lead-1")
	x.pause("worker-1")
	x.start("worker-1")
	x.post("worker-1", Question, "Which disk?")
	x.pause("worker-1")
	assert.Equal(t, []Event{{Kind: EventUnclosed, Post: task}}, x.start("worker-1").Events)
	x.ok(x.as("worker-1", Command{Kind: DoClose, Target: task, Outcome: TaskDone}))
	x.pause("worker-1")
	assert.Equal(t, []Event{{Kind: EventClosed, Post: task, Outcome: TaskDone}}, x.start("lead-1").Events)
}

func TestDueMemberIsNotStalled(t *testing.T) {
	x := newScript(t, nil)
	x.start("lead-1")
	x.pause("lead-1")
	assert.Nil(t, x.s.Ended(), "the workers have not even started")
	assert.Equal(t, MemberPaused, x.status("lead-1"))
	assert.Len(t, x.s.Due(), 2)
}

func TestHeldCallIsNotStalled(t *testing.T) {
	x := started(t, nil)
	call := x.held("worker-1", `{}`)
	x.pause("worker-2")
	x.pause("lead-1")
	assert.Nil(t, x.s.Ended())
	assert.Empty(t, x.s.Due())
	x.ok(Command{Kind: DoDecide, Target: call, Decision: &Decision{}})
	assert.Equal(t, []Due{{Member: "worker-1", Role: "worker", Number: 1}}, x.s.Due())
}

func TestLostLeadEndsTheTeam(t *testing.T) {
	x := started(t, nil)
	res := x.ok(Command{Kind: DoGone, Member: "lead-1", Number: 1, Lost: true, Reason: "no provider"})
	require.NotNil(t, res.End)
	assert.Equal(t, EndFailed, res.End.Kind)
	assert.Contains(t, res.End.Reason, "no provider")
	assert.Len(t, res.Stop, 2)
	assert.Equal(t, Member{ID: "worker-1", Role: "worker", Status: MemberRunning, Number: 1}, res.Stop[0])

	x = started(t, self)
	assert.Nil(t, x.ok(Command{Kind: DoGone, Member: "lead-1", Number: 1, Lost: true}).End)
}

func TestMembersWhoLeftAreNotTold(t *testing.T) {
	x := started(t, nil)
	question := x.post("worker-1", Question, "?")
	x.ok(x.as("lead-1", Command{Kind: DoRetire, Target: "worker-1"}))
	x.post("worker-2", Finding, "Yes.", Cite{CitePost, question})
	assert.Equal(t, MemberRetired, x.status("worker-1"))
	assert.Empty(t, x.s.Due())
}

func TestTheLastMemberLeaving(t *testing.T) {
	x := started(t, self)
	x.ok(x.as("lead-1", Command{Kind: DoRetire, Target: "worker-1"}))
	x.ok(x.as("lead-1", Command{Kind: DoRetire, Target: "worker-2"}))
	res := x.ok(x.as("lead-1", Command{Kind: DoRetire, Target: "lead-1"}))
	require.NotNil(t, res.End)
	assert.Equal(t, EndStalled, res.End.Kind)
}

func output(answer string) json.RawMessage { return json.RawMessage(`{"answer":"` + answer + `"}`) }

func TestAMessageKeepsItsIDWhenItIsToldAgain(t *testing.T) {
	x := started(t, nil)
	for _, id := range []string{"m1", "m2"} {
		x.ok(Command{ID: id, Kind: DoMessage, Member: "lead-1", Message: hello})
	}
	want := []Event{{Kind: EventMessage, ID: "m1", Message: hello}, {Kind: EventMessage, ID: "m2", Message: hello}}
	assert.Equal(t, want, x.pause("lead-1").Delivery.Events)
	assert.Equal(t, want, x.again("lead-1"))
}

func TestMessagesThatNobodyWillAnswer(t *testing.T) {
	setup := func(t *testing.T) *script {
		x := started(t, nil)
		x.ok(Command{ID: "told", Kind: DoMessage, Member: "worker-1", Message: hello})
		x.pause("worker-1")
		x.ok(Command{ID: "new", Kind: DoMessage, Member: "worker-1", Message: hello})
		x.ok(Command{ID: "other", Kind: DoMessage, Member: "worker-2", Message: hello})
		return x
	}
	finish := Command{Kind: DoFinish, Output: output("disk")}

	x := setup(t)
	assert.Equal(t, []string{"told", "new"}, x.ok(x.as("lead-1", Command{Kind: DoRetire, Target: "worker-1"})).Unanswered)
	assert.Equal(t, []string{"other"}, x.ok(x.as("lead-1", finish)).Unanswered, "each is reported once")
	_, err := x.apply(Command{Kind: DoMessage, Member: "lead-1", Message: hello})
	assert.ErrorIs(t, err, ErrEnded)

	x = setup(t)
	assert.Equal(t, []string{"told", "new", "other"}, x.ok(x.as("lead-1", finish)).Unanswered, "worker-1 is stopped")

	x = setup(t)
	x.ok(Command{ID: "lead's", Kind: DoMessage, Member: "lead-1", Message: hello})
	x.pause("lead-1")
	assert.Equal(t, []string{"told", "new", "other"}, x.ok(x.as("lead-1", finish)).Unanswered,
		"the lead comes to the end of its turn, and can answer")

	x = setup(t)
	x.ok(x.as("worker-1", Command{Kind: DoHandBack}))
	assert.Equal(t, []string{"new", "other"}, x.ok(Command{Kind: DoEnd, End: &End{Kind: EndCanceled}}).Unanswered,
		"it had stopped by itself, and answered")

	x = setup(t)
	lost := Command{Kind: DoGone, Member: "worker-1", Number: 1}
	assert.Empty(t, x.ok(lost).Unanswered, "it is started again")
	lost.Lost = true
	assert.Equal(t, []string{"told", "new"}, x.ok(lost).Unanswered)

	x = setup(t)
	assert.Equal(t, []string{"told", "new"}, x.ok(lost).Unanswered, "it was cut off with the first")

	x = setup(t)
	x.ok(Command{ID: "lead's", Kind: DoMessage, Member: "lead-1", Message: hello})
	res := x.ok(Command{Kind: DoGone, Member: "lead-1", Number: 1, Lost: true})
	assert.Equal(t, []string{"lead's", "told", "new", "other"}, res.Unanswered, "the team ends without its lead")
}

// What a member was to be told of a task is not told once another member has seen to it.
func TestAWarningThatNoLongerHolds(t *testing.T) {
	x, task := unclosed(t, nil, "worker-2")
	x.ok(Command{ID: "m", Kind: DoMessage, Member: "lead-1", Message: hello})
	x.pause("worker-1") // the lead is due, so nobody is warned yet
	x.start("lead-1")
	x.pause("lead-1")
	require.Equal(t, MemberDue, x.status("worker-2"))
	x.ok(Command{ID: "m2", Kind: DoMessage, Member: "lead-1", Message: hello})
	x.start("lead-1")
	x.ok(x.as("lead-1", Command{Kind: DoRetire, Target: "worker-1"}))
	x.ok(x.as("lead-1", Command{Kind: DoClaim, Target: task}))
	for _, e := range x.start("worker-2").Events {
		assert.NotEqual(t, EventUnclosed, e.Kind, "worker-1 does not hold it any more")
	}
}

// Nor is it told again after a crash.
func TestAWarningThatNoLongerHoldsAfterACrash(t *testing.T) {
	x, task := unclosed(t, nil, "lead-1")
	x.pause("worker-1")
	require.Len(t, x.start("lead-1").Events, 1)
	x.ok(x.as("lead-1", Command{Kind: DoRetire, Target: "worker-1"}))
	x.start("worker-2")
	x.ok(x.as("worker-2", Command{Kind: DoClaim, Target: task}))
	x.ok(Command{Kind: DoGone, Member: "lead-1", Number: 2})
	for _, e := range x.start("lead-1").Events {
		assert.NotEqual(t, EventUnclosed, e.Kind)
	}
}
