package session

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
)

// A session closed, and its pipeline shut down (as Conversation.Close does),
// after the first send launched the pipeline's execution but before that
// execution started, ended by Close: Error() is nil, input is refused with
// ErrSessionClosed, and the pipeline's shutdown error reaches no one.
func TestDuplexSession_ClosedBeforeThePipelineStartsEndsByClose(t *testing.T) {
	sess := scriptedSession(t, func(_ context.Context, in <-chan stage.StreamElement, out chan<- stage.StreamElement) error {
		defer close(out)
		for range in { //nolint:revive // drain
		}
		return nil
	})
	ds := sess.(*duplexSession)
	sent := make(chan struct{})
	ds.beforeStart = func() {
		<-sent // the first send has handed its input over
		assert.NoError(t, ds.Close())
		assert.NoError(t, ds.pipeline.Shutdown(context.Background()))
	}
	resp := sess.Response()

	require.NoError(t, sess.SendText(context.Background(), "hi"))
	close(sent)
	chunks := drainResponse(t, resp)
	requireClosedSoon(t, sess.Done(), "Done() did not close")

	for _, chunk := range chunks {
		assert.NotErrorIs(t, chunk.Error, stage.ErrPipelineShuttingDown)
	}
	assert.NoError(t, sess.Error())
	assert.ErrorIs(t, sess.SendText(context.Background(), "again"), ErrSessionClosed)
}
