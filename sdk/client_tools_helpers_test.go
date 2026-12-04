package sdk

import (
	"context"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// buildToolResultMessages is buildToolResultMessagesFrom over the history
// Resume reads.
func (c *Conversation) buildToolResultMessages(ctx context.Context) ([]types.Message, error) {
	history, err := c.settlementHistory(ctx)
	if err != nil {
		return nil, err
	}
	return c.buildToolResultMessagesFrom(ctx, history)
}
