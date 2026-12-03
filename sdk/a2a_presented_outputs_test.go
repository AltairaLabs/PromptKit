package sdk

import (
	"context"
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/a2a"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
	a2aserver "github.com/AltairaLabs/PromptKit/server/a2a/v2"
)

// presentingA2AClient serves, over A2A, a conversation whose model looks up
// orders 1 and 2, each lookup presenting a file, then answers. Outputs resolve
// to URIs under https://files.test/.
func presentingA2AClient(t *testing.T) *a2a.Client {
	t.Helper()
	return presentingA2AClientFor(t, func() *Conversation {
		conv := presentingRounds(t)
		conv.OnTool("lookup", func(args map[string]any) (any, error) { return presenting(args["id"]), nil })
		return conv
	})
}

// presentingA2AClientFor serves the conversations open opens over A2A.
func presentingA2AClientFor(t *testing.T, open func() *Conversation) *a2a.Client {
	t.Helper()
	opener := func(string) (a2aserver.Conversation, error) {
		return &streamConvAdapter{convAdapter: convAdapter{c: open()}}, nil
	}
	resolve := func(_ context.Context, o types.PresentedOutput) (string, error) {
		return "https://files.test/" + o.ID, nil
	}
	ts := httptest.NewServer(NewA2AServer(opener, WithA2AOutputURIResolver(resolve)).Handler())
	t.Cleanup(ts.Close)
	return a2a.NewClient(ts.URL)
}

// outputArtifacts describes each artifact holding a file part as
// "name url mediaType".
func outputArtifacts(arts []a2a.Artifact) []string {
	var out []string
	for _, art := range arts {
		for _, p := range art.Parts {
			if p.URL != nil {
				out = append(out, fmt.Sprintf("%s %s %s", art.Name, *p.URL, p.MediaType))
			}
		}
	}
	return out
}

var wantOutputArtifacts = []string{
	"chart.png https://files.test/out-1 image/png",
	"summary.pdf https://files.test/out-2 application/pdf",
}

// The files a turn's tools presented reach an A2A caller of message/send as
// task artifacts of their own, after the reply, in the order presented.
func TestA2AServer_SendMessagePresentsOutputsAsArtifacts(t *testing.T) {
	client := presentingA2AClient(t)

	task, err := client.SendMessage(context.Background(), &a2a.SendMessageRequest{
		Message: a2a.Message{Role: a2a.RoleUser, Parts: []a2a.Part{{Text: a2aTextPtr("plot 1 and 2")}}},
	})
	require.NoError(t, err)

	require.Equal(t, a2a.TaskStateCompleted, task.Status.State)
	assert.Equal(t, "Both ready.", orchArtifactText(task.Artifacts[:1]))
	assert.Equal(t, wantOutputArtifacts, outputArtifacts(task.Artifacts))
}

// On message/stream each file reaches the caller as an artifact as it is
// presented.
func TestA2AServer_StreamPresentsOutputsAsArtifacts(t *testing.T) {
	client := presentingA2AClient(t)

	events, err := client.SendMessageStream(context.Background(), &a2a.SendMessageRequest{
		Message: a2a.Message{Role: a2a.RoleUser, Parts: []a2a.Part{{Text: a2aTextPtr("plot 1 and 2")}}},
	})
	require.NoError(t, err)
	var arts []a2a.Artifact
	var states []a2a.TaskState
	for ev := range events {
		require.NoError(t, ev.Error)
		if ev.ArtifactUpdate != nil {
			arts = append(arts, ev.ArtifactUpdate.Artifact)
		}
		if ev.StatusUpdate != nil {
			states = append(states, ev.StatusUpdate.Status.State)
		}
	}

	require.NotEmpty(t, states)
	assert.Equal(t, a2a.TaskStateCompleted, states[len(states)-1])
	assert.Equal(t, wantOutputArtifacts, outputArtifacts(arts))
}

// A presented-output chunk without an output carries nothing to the server.
func TestChunkToEvent_OutputPresentedWithoutOutput(t *testing.T) {
	assert.Equal(t, a2aserver.StreamEvent{}, chunkToEvent(StreamChunk{Type: ChunkOutputPresented}))
}

// streamArtifacts sends text over message/stream and returns the artifacts
// and task states the caller received.
func streamArtifacts(t *testing.T, client *a2a.Client, text string) ([]a2a.Artifact, []a2a.TaskState) {
	t.Helper()
	events, err := client.SendMessageStream(context.Background(), &a2a.SendMessageRequest{
		Message: a2a.Message{Role: a2a.RoleUser, Parts: []a2a.Part{{Text: a2aTextPtr(text)}}},
	})
	require.NoError(t, err)
	var arts []a2a.Artifact
	var states []a2a.TaskState
	for ev := range events {
		require.NoError(t, ev.Error)
		if ev.ArtifactUpdate != nil {
			arts = append(arts, ev.ArtifactUpdate.Artifact)
		}
		if ev.StatusUpdate != nil {
			states = append(states, ev.StatusUpdate.Status.State)
		}
	}
	return arts, states
}

// A file presented in a round that ended the turn (a sibling call held for
// approval) is never streamed as a chunk; it still reaches a message/stream
// caller as an artifact, once, before the task waits for input.
func TestA2AServer_StreamPresentsOutputsOfARoundThatEndedTheTurn(t *testing.T) {
	client := presentingA2AClientFor(t, func() *Conversation {
		conv := openRoundsConv(t,
			mock.Turn{Type: "tool_calls", ToolCalls: []mock.ToolCall{
				{Name: "lookup", Arguments: map[string]any{"id": "1"}},
				{Name: "send_message", Arguments: map[string]any{"body": "hi"}},
			}},
			mock.Turn{Type: "text", StreamChunks: []string{"Sent."}},
		)
		conv.OnTool("lookup", func(args map[string]any) (any, error) { return presenting(args["id"]), nil })
		conv.OnToolAsync("send_message",
			func(map[string]any) sdktools.PendingResult {
				return sdktools.PendingResult{Reason: "requires_approval"}
			},
			func(map[string]any) (any, error) { return "sent", nil })
		return conv
	})

	arts, states := streamArtifacts(t, client, "look up 1 and send hi")

	require.NotEmpty(t, states)
	assert.Equal(t, a2a.TaskStateInputRequired, states[len(states)-1])
	assert.Equal(t, wantOutputArtifacts[:1], outputArtifacts(arts))
}
