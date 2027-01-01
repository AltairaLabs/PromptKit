package teamhost_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamhost"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamtest"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

func TestMemoryLedger(t *testing.T) {
	teamtest.RunLedger(t, func(*testing.T) teamhost.Ledger { return teamhost.NewMemoryLedger() })

	l := teamhost.NewMemoryLedger()
	for i, model := range []string{"a", "a", "b"} {
		_, err := l.Charge(t.Context(), "t", team.Member{}, string(rune('0'+i)), &types.CostInfo{
			ProviderName: "p", Model: model, TotalCost: 0.5})
		require.NoError(t, err)
		total, err := l.Total(t.Context(), "t")
		require.NoError(t, err)
		assert.Equal(t, map[bool]string{true: "a", false: ""}[i < 2], total.Model, "no one model's in the end")
	}
}
