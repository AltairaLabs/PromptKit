package team

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// oddJournal is a memory journal whose next appends go wrong.
type oddJournal struct {
	Journal
	before func()       // runs before the next append
	after  func() error // runs after it, and may say that it failed
}

func (j *oddJournal) Append(ctx context.Context, id string, after int, batch []Entry) error {
	if before := j.before; before != nil {
		j.before = nil
		before()
	}
	if err := j.Journal.Append(ctx, id, after, batch); err != nil {
		return err
	}
	if lost := j.after; lost != nil {
		j.after = nil
		return lost()
	}
	return nil
}

func testBoard(t *testing.T, j Journal, start int) Board {
	t.Helper()
	cfg := &Config{Roles: []Role{{Name: "lead"}, {Name: "worker"}}, Start: []string{"lead"}}
	for range start - 1 {
		cfg.Start = append(cfg.Start, "worker")
	}
	b := NewBoard(j)
	require.NoError(t, b.Create(t.Context(), "t", cfg))
	return b
}

func run(t *testing.T, b Board, c Command) *Result {
	t.Helper()
	res, err := b.Apply(t.Context(), "t", &c)
	require.NoError(t, err)
	return res
}

func TestCreateLeavesATeamThatExists(t *testing.T) {
	b := testBoard(t, NewMemoryJournal(), 2)
	run(t, b, Command{ID: "1", Kind: DoStart, Member: "lead-1"})
	require.NoError(t, b.Create(t.Context(), "t", &Config{Roles: []Role{{Name: "x"}}, Start: []string{"x"}}))
	due, err := b.Due(t.Context(), "t")
	require.NoError(t, err)
	assert.Equal(t, []Due{{Member: "worker-1", Role: "worker"}}, due)
	assert.ErrorIs(t, b.Create(t.Context(), "u", &Config{}), ErrBadCommand)
}

func TestNoSuchTeam(t *testing.T) {
	b := NewBoard(NewMemoryJournal())
	_, err := b.Apply(t.Context(), "t", &Command{ID: "1", Kind: DoStart})
	assert.ErrorIs(t, err, ErrNoTeam)
	_, err = b.Due(t.Context(), "t")
	assert.ErrorIs(t, err, ErrNoTeam)
	_, err = b.Held(t.Context(), "t")
	assert.ErrorIs(t, err, ErrNoTeam)
	_, err = b.Read(t.Context(), "t", Reader{Host: true}, &Query{})
	assert.ErrorIs(t, err, ErrNoTeam)
}

func TestTheBoardsOfTwoInstancesAreOne(t *testing.T) {
	j := &oddJournal{Journal: NewMemoryJournal()}
	a := testBoard(t, j, 3)
	b := NewBoard(j)
	for i, m := range []string{"lead-1", "worker-1", "worker-2"} {
		run(t, a, Command{ID: fmt.Sprint("s", i), Kind: DoStart, Member: m})
	}
	task := run(t, a, Command{
		ID: "task", Kind: DoPost, Member: "lead-1", Number: 1, Post: &NewPost{Type: Task, Body: "Check."},
	}).Post
	posts, err := b.Read(t.Context(), "t", Reader{Member: "worker-2", Number: 1}, &Query{})
	require.NoError(t, err)
	assert.Len(t, posts, 1)
	// worker-2 claims it on b, while a is about to store worker-1's claim.
	j.before = func() {
		assert.Empty(t, run(t, b, Command{ID: "c2", Kind: DoClaim, Member: "worker-2", Number: 1, Target: task}).Refused)
	}
	assert.Contains(t, run(t, a, Command{ID: "c1", Kind: DoClaim, Member: "worker-1", Number: 1, Target: task}).Refused, "worker-2")
}

func TestLostReplyIsNotAppliedTwice(t *testing.T) {
	j := &oddJournal{Journal: NewMemoryJournal()}
	b := testBoard(t, j, 1)
	run(t, b, Command{ID: "s", Kind: DoStart, Member: "lead-1"})
	broken := errors.New("connection reset")
	j.after = func() error { return broken }
	post := Command{ID: "p", Kind: DoPost, Member: "lead-1", Number: 1, Post: &NewPost{Type: Question, Body: "?"}}
	_, err := b.Apply(t.Context(), "t", &post)
	require.ErrorIs(t, err, broken)
	assert.Equal(t, "lead-1/post-1", run(t, b, post).Post)
	posts, err := b.Read(t.Context(), "t", Reader{Host: true}, &Query{})
	require.NoError(t, err)
	assert.Len(t, posts, 1)
}

func TestAWriteThatFailedIsNotSeen(t *testing.T) {
	broken := errors.New("disk full")
	j := &failingJournal{Journal: NewMemoryJournal()}
	b := testBoard(t, j, 1)
	run(t, b, Command{ID: "s", Kind: DoStart, Member: "lead-1"})
	j.err = broken
	_, err := b.Apply(t.Context(), "t", &Command{
		ID: "p", Kind: DoPost, Member: "lead-1", Number: 1, Post: &NewPost{Type: Question, Body: "?"},
	})
	require.ErrorIs(t, err, broken)
	j.err = nil
	posts, err := b.Read(t.Context(), "t", Reader{Host: true}, &Query{})
	require.NoError(t, err)
	assert.Empty(t, posts)
}

type failingJournal struct {
	Journal
	err error
}

func (j *failingJournal) Append(ctx context.Context, id string, after int, batch []Entry) error {
	if j.err != nil {
		return j.err
	}
	return j.Journal.Append(ctx, id, after, batch)
}

func TestTwoClaimsAtOnce(t *testing.T) {
	j := NewMemoryJournal()
	boards := []Board{testBoard(t, j, 51), NewBoard(j), NewBoard(j)}
	run(t, boards[0], Command{ID: "s", Kind: DoStart, Member: "lead-1"})
	task := run(t, boards[0], Command{
		ID: "task", Kind: DoPost, Member: "lead-1", Number: 1, Post: &NewPost{Type: Task, Body: "Check."},
	}).Post
	var got atomic.Int32
	var wg sync.WaitGroup
	for n := 1; n <= 50; n++ {
		wg.Go(func() {
			b, m := boards[n%len(boards)], fmt.Sprintf("worker-%d", n)
			_, err := b.Apply(t.Context(), "t", &Command{ID: "s" + m, Kind: DoStart, Member: m})
			assert.NoError(t, err)
			res, err := b.Apply(t.Context(), "t", &Command{ID: "c" + m, Kind: DoClaim, Member: m, Number: 1, Target: task})
			if assert.NoError(t, err) && res.Refused == "" {
				got.Add(1)
			}
		})
	}
	wg.Wait()
	assert.Equal(t, int32(1), got.Load())
}

func TestThreeHundredStartAtOnce(t *testing.T) {
	j := NewMemoryJournal()
	b := testBoard(t, j, 300)
	due, err := b.Due(t.Context(), "t")
	require.NoError(t, err)
	require.Len(t, due, 300)
	var wg sync.WaitGroup
	for _, d := range due {
		wg.Go(func() {
			res, err := b.Apply(t.Context(), "t", &Command{ID: "s" + d.Member, Kind: DoStart, Member: d.Member})
			if assert.NoError(t, err) {
				assert.Equal(t, 1, res.Number)
			}
		})
	}
	wg.Wait()
	due, err = b.Due(t.Context(), "t")
	require.NoError(t, err)
	assert.Empty(t, due)
	history, err := j.Load(t.Context(), "t", 0)
	require.NoError(t, err)
	for i := range history {
		require.Equal(t, i+1, history[i].Position)
	}
}

func TestWhoReadsTheBoard(t *testing.T) {
	b := testBoard(t, NewMemoryJournal(), 2)
	run(t, b, Command{ID: "s", Kind: DoStart, Member: "lead-1"})
	run(t, b, Command{ID: "r", Kind: DoRetire, Member: "lead-1", Number: 1, Target: "worker-1"})
	_, err := b.Read(t.Context(), "t", Reader{Member: "worker-1"}, &Query{})
	assert.ErrorIs(t, err, ErrNotMember)
	run(t, b, Command{ID: "f", Kind: DoFinish, Member: "lead-1", Number: 1, Output: output("disk")})
	_, err = b.Read(t.Context(), "t", Reader{Member: "lead-1", Number: 1}, &Query{})
	assert.ErrorIs(t, err, ErrNotMember)
	posts, err := b.Read(t.Context(), "t", Reader{Host: true}, &Query{})
	require.NoError(t, err, "the host reads it after the end too")
	_, readErr := b.Read(t.Context(), "t", Reader{}, &Query{})
	assert.ErrorIs(t, readErr, ErrNotMember, "nobody has the host's rights by leaving out who it is")
	assert.Len(t, posts, 1)
}

func TestTheBoardSaysWhatIsHeldAndHowItEnded(t *testing.T) {
	b := testBoard(t, NewMemoryJournal(), 1)
	run(t, b, Command{ID: "s", Kind: DoStart, Member: "lead-1"})
	run(t, b, Command{ID: "c", Kind: DoCalls, Member: "lead-1", Number: 1, Calls: []Call{{Tool: "a", Status: CallHeld}}})
	held, err := b.Held(t.Context(), "t")
	require.NoError(t, err)
	assert.Equal(t, []HeldCall{{Member: "lead-1", Call: Call{ID: "lead-1/call-1", Tool: "a", Status: CallHeld}}}, held)
	end, err := b.Ended(t.Context(), "t")
	require.NoError(t, err)
	assert.Nil(t, end)
	run(t, b, Command{ID: "e", Kind: DoEnd, End: &End{Kind: EndCanceled}})
	end, err = b.Ended(t.Context(), "t")
	require.NoError(t, err)
	assert.Equal(t, &End{Kind: EndCanceled}, end)
}

func TestMemoryJournalKeepsItsOwnCopy(t *testing.T) {
	j := NewMemoryJournal()
	batch := []Entry{{Position: 1}, {Position: 2}}
	require.NoError(t, j.Append(t.Context(), "t", 0, batch))
	batch[0].Position = 9
	assert.ErrorIs(t, j.Append(t.Context(), "t", 1, []Entry{{Position: 2}}), ErrMoved)
	got, err := j.Load(t.Context(), "t", 0)
	require.NoError(t, err)
	assert.Equal(t, []int{1, 2}, []int{got[0].Position, got[1].Position})
	got, err = j.Load(t.Context(), "t", 2)
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestApplyStopsWithItsContext(t *testing.T) {
	j := &movingJournal{Journal: NewMemoryJournal()}
	b := testBoard(t, j, 1)
	j.moving = true
	ctx, cancel := context.WithCancel(t.Context())
	j.cancel = cancel
	_, err := b.Apply(ctx, "t", &Command{ID: "s", Kind: DoStart, Member: "lead-1"})
	assert.ErrorIs(t, err, context.Canceled)
}

// movingJournal is always ahead of who writes to it.
type movingJournal struct {
	Journal
	moving bool
	cancel func()
}

func (j *movingJournal) Append(ctx context.Context, id string, after int, batch []Entry) error {
	if !j.moving {
		return j.Journal.Append(ctx, id, after, batch)
	}
	j.cancel()
	return ErrMoved
}

func TestATeamThatIsOverIsNotKept(t *testing.T) {
	b := testBoard(t, NewMemoryJournal(), 1).(*board)
	run(t, b, Command{ID: "e", Kind: DoEnd, End: &End{Kind: EndCanceled}})
	assert.Len(t, b.teams, 1)
	run(t, b, Command{ID: "r", Kind: DoResumed})
	assert.Empty(t, b.teams)
	end, err := b.Ended(t.Context(), "t")
	require.NoError(t, err)
	assert.Equal(t, EndCanceled, end.Kind, "it can still be read")
}

func TestDecisionsThatHaveTheCallRun(t *testing.T) {
	assert.True(t, (&Decision{}).Runs())
	assert.False(t, (&Decision{Denied: true}).Runs())
	assert.False(t, (&Decision{Output: []byte(`{}`)}).Runs(), "it was answered")
	assert.False(t, (*Decision)(nil).Runs())
}

func TestABoardIsWatched(t *testing.T) {
	b := NewBoard(NewMemoryJournal())
	cfg := &Config{Roles: []Role{{Name: "lead"}}, Start: []string{"lead"}}
	require.NoError(t, b.Create(t.Context(), "a", cfg))
	require.NoError(t, b.Create(t.Context(), "b", cfg))
	var seen []Kind
	stop := b.(Watcher).Watch("a", func(cmd *Command, res *Result) {
		assert.NotNil(t, res)
		seen = append(seen, cmd.Kind)
		_, err := b.Due(t.Context(), "a") // it can use the board
		assert.NoError(t, err)
	})
	do := func(id, cmd string) {
		_, _ = b.Apply(t.Context(), id, &Command{ID: cmd, Kind: DoLimit, Count: 3})
	}
	do("a", "1")
	do("b", "1")
	_, err := b.Apply(t.Context(), "a", &Command{Kind: DoLimit})
	require.Error(t, err)
	stop()
	do("a", "2")
	assert.Equal(t, []Kind{DoLimit}, seen)
}

// wrapped is a host's own board around PromptKit's.
type wrapped struct{ Board }

func TestIsNewBoard(t *testing.T) {
	own := NewBoard(NewMemoryJournal())
	for board, want := range map[Board]bool{nil: true, own: true, wrapped{own}: false} {
		if got := IsNewBoard(board); got != want {
			t.Errorf("IsNewBoard(%T) = %v", board, got)
		}
	}
}
