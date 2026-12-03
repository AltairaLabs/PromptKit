package sdk

import (
	"context"
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/a2a"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	a2aserver "github.com/AltairaLabs/PromptKit/server/a2a/v2"
)

// presentingA2AClient serves, over A2A, a conversation whose model looks up
// orders 1 and 2, each lookup presenting a file, then answers. Outputs resolve
// to URIs under https://files.test/.
func presentingA2AClient(t *testing.T) *a2a.Client {
	t.Helper()
	opener := func(string) (a2aserver.Conversation, error) {
		conv := presentingRounds(t)
		conv.OnTool("lookup", func(args map[string]any) (any, error) { return presenting(args["id"]), nil })
		return &streamConvAdapter{convAdapter: convAdapter{c: conv}}, nil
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
