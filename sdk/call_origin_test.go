package sdk

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// Every tool call a conversation makes is made in that conversation: the
// executor is given its ID as the call's conversation and session (the
// SDK's session is its conversation), and no run. A fork's calls are made in
// the fork.
func TestCallOrigin_ToolCallsAreMadeInTheConversation(t *testing.T) {
	const convID = "conv-origin"
	for _, tc := range callerCases() {
		t.Run(tc.name, func(t *testing.T) {
			exec := &callerExecutor{}
			tc.run(t, exec, WithConversationID(convID))

			calls := exec.seen()
			require.Len(t, calls, 1)
			origin := calls[0].Origin
			want := convID
			if strings.Contains(tc.name, "fork") {
				want = origin.ConversationID
				assert.NotEqual(t, convID, want, "a fork is a conversation of its own")
				assert.NotEmpty(t, want)
			}
			assert.Equal(t, tools.CallOrigin{SessionID: want, ConversationID: want}, origin)
		})
	}
}

// A composition's tool step is made in the workflow's active conversation.
func TestCallOrigin_CompositionToolStepIsMadeInTheConversation(t *testing.T) {
	wc, err := OpenWorkflow(createTestPackFile(t, compositionExecPackJSON), WithSkipSchemaValidation(),
		WithProvider(mock.NewProvider("mock", "mock-model", false)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })
	exec := &callerLocalExecutor{}
	conv := wc.ActiveConversation()
	conv.ToolRegistry().RegisterExecutor(exec)

	_, err = wc.Send(context.Background(), "hello from composition")
	require.NoError(t, err)

	calls := exec.seen()
	require.Len(t, calls, 1)
	origin := calls[0].Origin
	assert.Regexp(t, `^[^/]+/[^/]+#1$`, origin.StepAttempt, "the step's attempt, within its run")
	assert.Equal(t, origin.StepAttempt+"/call", callOf(t, origin.CallKey))
	origin.StepAttempt, origin.CallKey = "", ""
	assert.Equal(t, tools.CallOrigin{SessionID: conv.ID(), ConversationID: conv.ID()}, origin)
}
