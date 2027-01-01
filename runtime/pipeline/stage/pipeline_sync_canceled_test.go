package stage

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A turn that its caller stopped before it had a reply is not one that succeeded. One that has its
// reply, or waits for a call, is.
func TestExecuteSync_CallerStopped(t *testing.T) {
	gone := errors.New("the caller is gone")
	reply := StreamElement{Message: &types.Message{Role: "assistant", Content: "hello"}}
	calls := StreamElement{Message: &types.Message{Role: "assistant", ToolCalls: []types.MessageToolCall{{ID: "1", Name: "t"}}}}
	waits := StreamElement{}
	waits.Meta.PendingTools = []tools.PendingToolExecution{{CallID: "1"}}
	for name, tc := range map[string]struct {
		emits   []StreamElement
		stopped bool
	}{
		"nothing":     {nil, true},
		"calls":       {[]StreamElement{calls}, true},
		"a reply":     {[]StreamElement{reply}, false},
		"calls, held": {[]StreamElement{calls, waits}, false},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			p, err := NewPipelineBuilder().Chain(NewStageFunc("s", StageTypeTransform,
				func(ctx context.Context, _ <-chan StreamElement, out chan<- StreamElement) error {
					defer close(out)
					for i := range tc.emits {
						out <- tc.emits[i]
					}
					cancel(gone)
					<-ctx.Done()
					return ctx.Err()
				})).Build()
			require.NoError(t, err)
			_, err = p.ExecuteSync(ctx, userElement("hi"))
			if !tc.stopped {
				require.NoError(t, err)
				return
			}
			assert.ErrorIs(t, err, gone)
			assert.ErrorIs(t, err, context.Canceled)
		})
	}
}
