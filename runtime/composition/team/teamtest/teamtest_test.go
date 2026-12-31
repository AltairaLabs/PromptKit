package teamtest

import (
	"path"
	"testing"

	"github.com/stretchr/testify/assert"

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
