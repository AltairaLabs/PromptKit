package main

import (
	"bytes"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamhost"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamtest"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// TestMain is the program itself in the processes that a test starts as workers.
func TestMain(m *testing.M) {
	if os.Getenv("TEAM_WORKERS_CHILD") != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

func testStore(t *testing.T) store {
	t.Helper()
	db := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = db.Close() })
	return store{db}
}

// What the processes share keeps to what the runtime asks of it, and two of them that write at
// once do not undo each other.
func TestStores(t *testing.T) {
	m := team.Member{ID: "counter-1", Number: 1}
	t.Run("journal", func(t *testing.T) {
		teamtest.Run(t, func(t *testing.T) team.Board { return team.NewBoard(testStore(t)) })

		s := testStore(t)
		require.NoError(t, s.Append(t.Context(), "t", 0, make([]team.Entry, 2)))
		assert.ErrorIs(t, s.Append(t.Context(), "t", 1, make([]team.Entry, 1)), team.ErrMoved)
		entries, err := s.Load(t.Context(), "t", 0)
		require.NoError(t, err)
		assert.Len(t, entries, 2)
	})
	t.Run("conversations", func(t *testing.T) {
		teamtest.RunConversations(t, func(t *testing.T) teamhost.Conversations { return conversations{testStore(t)} })

		c := conversations{testStore(t)}
		_, err := c.Load(t.Context(), "t", team.Member{ID: m.ID, Number: 2})
		require.NoError(t, err)
		assert.ErrorIs(t, c.Save(t.Context(), "t", m, &teamhost.Conversation{}), team.ErrStale)
	})
	t.Run("ledger", func(t *testing.T) {
		teamtest.RunLedger(t, func(t *testing.T) teamhost.Ledger { return ledger{testStore(t)} })

		l := ledger{testStore(t)}
		c := &teamhost.Charge{Run: "r", Team: "t", Member: m, Key: "k", Cost: &types.CostInfo{TotalCost: 0.5}}
		for range 2 { // the answer to the first was lost
			usd, err := l.Charge(t.Context(), c)
			require.NoError(t, err)
			assert.InDelta(t, 0.5, usd, 1e-9)
		}
	})
}

type lockedBuffer struct {
	mu sync.Mutex
	bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(p)
}

// Workers are killed and shut down as the team works. Each shop is counted, and is on the board
// once. The run has what its members cost.
func TestStocktake(t *testing.T) {
	out := &lockedBuffer{}
	got, err := stocktake(t.Context(), out, &config{
		Shops: 16, Workers: 3, AtOnce: 3, Takes: 60 * time.Millisecond, Kill: 300 * time.Millisecond, Kills: 6, MaxCost: 1})
	require.NoError(t, err, out.String())
	assert.Equal(t, 16, got.Shops)
	assert.Equal(t, 16, got.Facts)
	assert.GreaterOrEqual(t, got.Counts, 16)
	assert.Positive(t, got.Killed)
	assert.Greater(t, got.Cost, 16*2*perCall, "two calls of each counter's model at least")
}

// A job that was lost with the worker that took it is put on the list again, however many jobs of
// other teams wait there. One that waits is not.
func TestALostJob(t *testing.T) {
	q := queue{testStore(t)}
	board := team.NewBoard(q)
	require.NoError(t, board.Create(t.Context(), "t", &team.Config{
		Roles: []team.Role{{Name: "lead"}}, Start: []string{"lead"}, MaxMembers: 1}))
	due := []team.Due{{Member: "lead-1", Role: "lead"}}
	require.NoError(t, q.Start(t.Context(), &teamhost.Team{Request: &steps.Request{Key: "t"}}, due))
	jobs := func() int64 {
		_, err := q.see(t.Context(), board, "t")
		require.NoError(t, err)
		n, err := q.db.LLen(t.Context(), queueKey).Result()
		require.NoError(t, err)
		return n
	}
	assert.EqualValues(t, 1, jobs(), "it waits")
	require.NoError(t, q.Wake(t.Context(), "another", due))
	_, err := q.take(t.Context())
	require.NoError(t, err)
	assert.EqualValues(t, 2, jobs(), "the other team's, and this one again")
}

// A worker that lost its lease neither renews nor gives up the one that the next has.
func TestALeaseIsItsHolders(t *testing.T) {
	s := testStore(t)
	require.NoError(t, s.db.Set(t.Context(), "l", "mine", 0).Err())
	for _, script := range []*redis.Script{renewIf, giveUpIf} {
		n, err := script.Run(t.Context(), s.db, []string{"l"}, "theirs", 1000).Int()
		require.NoError(t, err)
		assert.Zero(t, n)
	}
	assert.Equal(t, "mine", s.db.Get(t.Context(), "l").Val())
	n, err := giveUpIf.Run(t.Context(), s.db, []string{"l"}, "mine").Int()
	require.NoError(t, err)
	assert.Equal(t, 1, n)
}

// A fact that its member withdrew does not count, and two that stand are an error.
func TestStanding(t *testing.T) {
	post := func(by string, withdrawn bool) team.Post {
		return team.Post{Author: team.Author{ID: by}, Type: team.Fact, Withdrawn: withdrawn}
	}
	n, err := standing([]team.Post{post("counter-1", true), post("counter-1", false), post("counter-2", false)})
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	_, err = standing([]team.Post{post("counter-1", false), post("counter-1", false)})
	assert.ErrorContains(t, err, "counter-1 has two facts")
}
