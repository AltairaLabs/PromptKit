package core

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Every cost counts once, from however many loops at once.
func TestRunSpend(t *testing.T) {
	s := NewRunSpend(0.5)
	assert.Equal(t, 0.5, s.Add(nil))
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() { s.Add(&types.CostInfo{TotalCost: 1}) })
	}
	wg.Wait()
	assert.Equal(t, 100.5, s.Total())
}
