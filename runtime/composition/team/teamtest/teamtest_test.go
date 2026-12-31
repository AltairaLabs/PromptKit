package teamtest

import (
	"encoding/json"
	"path"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
)

func TestDefaultBoard(t *testing.T) {
	Run(t, func(*testing.T) team.Board { return team.NewBoard(team.NewMemoryJournal()) })
	for name := range notTheBoards {
		raw, err := fixtures.ReadFile(path.Join(fixtureDir, name+".yaml"))
		assert.NoError(t, err)
		assert.Contains(t, string(raw), "description:", "a fixture that is left out has to be there")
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
