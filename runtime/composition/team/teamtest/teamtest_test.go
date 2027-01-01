package teamtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamhost"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

func TestDefaultBoard(t *testing.T) {
	Run(t, func(*testing.T) team.Board { return team.NewBoard(team.NewMemoryJournal()) })
	for name := range notTheBoards {
		raw, err := fixtures.ReadFile(path.Join(fixtureDir, name+".yaml"))
		assert.NoError(t, err)
		assert.Contains(t, string(raw), "description:", "a fixture that is left out has to be there")
	}
}

// broken is a store with one thing wrong.
type broken struct {
	teamhost.Conversations
	number func(int) int
	keep   func(*teamhost.Conversation)
}

func (b broken) Load(ctx context.Context, id string, m team.Member) (*teamhost.Conversation, error) {
	m.Number = b.number(m.Number)
	return b.Conversations.Load(ctx, id, m)
}

func (b broken) Save(ctx context.Context, id string, m team.Member, c *teamhost.Conversation) error {
	stored := *c
	b.keep(&stored)
	m.Number = b.number(m.Number)
	return b.Conversations.Save(ctx, id, m, &stored)
}

func TestConversations(t *testing.T) {
	RunConversations(t, func(*testing.T) teamhost.Conversations { return teamhost.NewMemoryConversations() })

	same := func(n int) int { return n }
	all := func(*teamhost.Conversation) {}
	for name, b := range map[string]broken{
		"it takes any start":   {number: func(int) int { return 1 }, keep: all},
		"it drops the reply":   {number: same, keep: func(c *teamhost.Conversation) { c.Reply = nil }},
		"it drops the results": {number: same, keep: func(c *teamhost.Conversation) { c.Results = nil }},
	} {
		assert.NotEmpty(t, checkConversations(t.Context(), func() teamhost.Conversations {
			b.Conversations = teamhost.NewMemoryConversations()
			return b
		}), name)
	}
}

// Whatever happened to a team, its entries give it again.
func TestReplayOfRandomTeams(t *testing.T) {
	var journals []team.Journal
	var boards []team.Board
	runRandomTeams(t, func(*testing.T) team.Board {
		j := team.NewMemoryJournal()
		journals, boards = append(journals, j), append(boards, team.NewBoard(j))
		return boards[len(boards)-1]
	})
	require.Len(t, journals, randomTeams)
	ends := map[team.EndKind]int{}
	for i, j := range journals {
		entries, err := j.Load(t.Context(), teamID, 0)
		require.NoError(t, err)
		raw, err := json.Marshal(entries)
		require.NoError(t, err)
		var stored []team.Entry
		require.NoError(t, json.Unmarshal(raw, &stored))
		s, err := team.Replay(stored)
		require.NoError(t, err)
		posts, err := boards[i].Read(t.Context(), teamID, team.Reader{Host: true}, &team.Query{})
		require.NoError(t, err)
		same(t, "posts", s.Posts(&team.Query{}), posts)
		end, err := boards[i].Ended(t.Context(), teamID)
		require.NoError(t, err)
		same(t, "end", s.Ended(), end)
		ends[end.Kind]++
	}
	assert.Greater(t, ends[team.EndAccepted], 0, "the random teams get somewhere")
	assert.Greater(t, ends[team.EndStalled], 0)
	assert.Greater(t, ends[team.EndFailed], 0)
}

// brokenLedger is a ledger with something wrong.
type brokenLedger struct {
	teamhost.Ledger
	how string
	n   int
}

func (b *brokenLedger) Charge(
	ctx context.Context, id string, m team.Member, key string, cost *types.CostInfo,
) (float64, error) {
	b.n++
	switch {
	case b.how == "counts twice":
		key = fmt.Sprint(key, b.n)
	case b.how == "one for all teams":
		id = ""
	case b.how == "refuses an old start" && m.Number == 1 && key == "b":
		return 0, team.ErrStale
	}
	return b.Ledger.Charge(ctx, id, m, key, cost)
}

func (b *brokenLedger) Total(ctx context.Context, id string) (*types.CostInfo, error) {
	switch b.how {
	case "one for all teams":
		id = ""
	case "cannot tell":
		return nil, errors.New("down")
	}
	return b.Ledger.Total(ctx, id)
}

func TestLedger(t *testing.T) {
	RunLedger(t, func(*testing.T) teamhost.Ledger { return teamhost.NewMemoryLedger() })
	for how, want := range map[string]string{
		"counts twice":         "what every member spent counts once: sent again: got 0.02, want 0.01",
		"one for all teams":    "each team has its own: Total: got 0.01, want 0",
		"refuses an old start": "a start that was replaced has spent it too: Charge b: " + team.ErrStale.Error(),
		"cannot tell":          "nothing was charged: Total: down",
	} {
		wrong := checkLedger(t.Context(), func() teamhost.Ledger {
			return &brokenLedger{Ledger: teamhost.NewMemoryLedger(), how: how}
		})
		assert.Contains(t, wrong, want, how)
	}
}
