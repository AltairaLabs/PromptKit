package compaction

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Compact folds its own copies: the messages it was given, which the caller
// may already have handed on (a stream's consumer reads a round's tool
// results), keep their tool results whole.
func TestCompactor_LeavesTheGivenToolResultsWhole(t *testing.T) {
	c := &ContextCompactor{BudgetTokens: 500, Threshold: 0.70, PinRecentCount: 2}
	old := largeToolResult("file_read", 2000)
	original := old.ToolResult.GetTextContent()
	msgs := []types.Message{
		{Role: "user", Content: "read main.go"},
		old,
		{Role: "user", Content: "run tests"},
		{Role: "assistant", Content: "running tests now"},
	}

	result := c.Compact(msgs, 0)

	require.Len(t, result.Messages, 4)
	assert.True(t, strings.Contains(result.Messages[1].ToolResult.GetTextContent(), "compacted"),
		"the result's copy is folded: %q", result.Messages[1].ToolResult.GetTextContent())
	assert.Equal(t, original, msgs[1].ToolResult.GetTextContent())
	assert.Equal(t, original, msgs[1].GetContent())
}
