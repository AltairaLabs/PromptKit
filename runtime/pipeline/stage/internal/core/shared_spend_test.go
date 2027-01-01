package core

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A spend that is shared between processes has the total that they share. What it could not
// charge is an error until a charge succeeds.
func TestSharedSpend(t *testing.T) {
	elsewhere, down := 1.0, error(nil)
	s := NewSharedSpend(func(cost *types.CostInfo) (float64, error) {
		if down != nil {
			return 0, down
		}
		if cost != nil {
			elsewhere += cost.TotalCost
		}
		return elsewhere, nil
	})
	assert.InDelta(t, 1.5, s.Add(&types.CostInfo{TotalCost: 0.5}), 1e-9)
	elsewhere++
	assert.InDelta(t, 2.5, s.Total(), 1e-9)
	assert.NoError(t, s.Err())
	down = errors.New("down")
	assert.InDelta(t, 2.5, s.Add(&types.CostInfo{TotalCost: 0.5}), 1e-9, "what it knew")
	assert.Equal(t, down, s.Err())
	down = nil
	s.Add(nil)
	assert.NoError(t, s.Err())
	assert.InDelta(t, 0.25, NewRunSpend(0.25).Total(), 1e-9)
}
