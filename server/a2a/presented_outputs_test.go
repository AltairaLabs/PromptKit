package a2aserver

import (
	"context"
	"errors"
	"log/slog"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/a2a"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A tool that ran in a sandbox presents files to the person (#2952). The
// server hands each one to the A2A caller as a task artifact of its own: a
// file part whose URI the host resolves from the output's opaque ID.

var (
	chartOutput  = types.PresentedOutput{ID: "out-1", Filename: "chart.png", MIMEType: "image/png", SizeBytes: 2048}
	reportOutput = types.PresentedOutput{ID: "out-2", Filename: "report.pdf", MIMEType: "application/pdf"}
)

// outputsSendResult is a turn whose tools presented files.
type outputsSendResult struct {
	mockSendResult
	outputs []types.PresentedOutput
}

func (r *outputsSendResult) Outputs() []types.PresentedOutput { return r.outputs }

// presentingConv answers every message with reply and the given outputs.
func presentingConv(reply string, outputs ...types.PresentedOutput) *mockConv {
	return &mockConv{sendFunc: func(context.Context, any) (SendResult, error) {
		return &outputsSendResult{
			mockSendResult: mockSendResult{parts: []types.ContentPart{types.NewTextPart(reply)}, text: reply},
			outputs:        outputs,
		}, nil
	}}
}

// filesAt resolves an output to a URI under base.
func filesAt(base string) OutputURIResolver {
	return func(_ context.Context, o types.PresentedOutput) (string, error) {
		return base + o.ID, nil
	}
}

func fileArtifact(id, uri string, o types.PresentedOutput) a2a.Artifact {
	return a2a.Artifact{
		ArtifactID: id,
		Name:       o.Filename,
		Parts:      []a2a.Part{{URL: &uri, Filename: o.Filename, MediaType: o.MIMEType}},
	}
}

func TestPresentedOutputs_SendMessage_FileArtifactPerOutput(t *testing.T) {
	conv := presentingConv("Here is the analysis", chartOutput, reportOutput)
	_, ts := newTestServer(func(string) (Conversation, error) { return conv, nil },
		WithOutputURIResolver(filesAt("https://files.test/")))
	defer ts.Close()

	task := a2aSendMessage(t, ts, "ctx-outputs-send", "plot it")

	require.Equal(t, a2a.TaskStateCompleted, task.Status.State)
	require.Len(t, task.Artifacts, 3, "the reply, then one artifact per presented output")
	require.NotNil(t, task.Artifacts[0].Parts[0].Text)
	assert.Equal(t, "Here is the analysis", *task.Artifacts[0].Parts[0].Text,
		"the reply stays the first artifact")
	assert.Equal(t, fileArtifact("artifact-2", "https://files.test/out-1", chartOutput), task.Artifacts[1])
	assert.Equal(t, fileArtifact("artifact-3", "https://files.test/out-2", reportOutput), task.Artifacts[2])
}

// The file part is spelled as each protocol version spells it: 1.0's url,
// filename and mediaType on the part; 0.3's kind-tagged file object.
func TestPresentedOutputs_SendMessage_WireShapePerVersion(t *testing.T) {
	_, ts := newTestServer(func(string) (Conversation, error) { return presentingConv("ok", chartOutput), nil },
		WithOutputURIResolver(filesAt("https://files.test/")))
	defer ts.Close()

	v1 := rawResult(t, rawRPC(t, ts, "1.0", a2a.MethodV1SendMessage,
		a2a.SendMessageRequest{Message: userMessage("ctx-outputs-v1")}))
	v1Artifact := v1["task"].(map[string]any)["artifacts"].([]any)[1]
	assert.Equal(t, map[string]any{
		"artifactId": "artifact-2",
		"name":       "chart.png",
		"parts": []any{map[string]any{
			"url": "https://files.test/out-1", "filename": "chart.png", "mediaType": "image/png",
		}},
	}, v1Artifact)

	v03 := rawResult(t, rawRPC(t, ts, "", a2a.MethodV03SendMessage, a2a.SendMessageRequest{
		Message: userMessage("ctx-outputs-v03"), Configuration: &a2a.SendMessageConfiguration{Blocking: true},
	}))
	v03Artifact := v03["artifacts"].([]any)[1]
	assert.Equal(t, map[string]any{
		"artifactId": "artifact-2",
		"name":       "chart.png",
		"parts": []any{map[string]any{
			"kind": "file",
			"file": map[string]any{"uri": "https://files.test/out-1", "name": "chart.png", "mimeType": "image/png"},
		}},
	}, v03Artifact)
}

// Neither version allows a file part with no content, so with no resolver the
// output is described in a data part: the caller still learns the file exists,
// and holds the reference the host issued for it.
func TestPresentedOutputs_NoResolver_DataPartDescribesTheOutput(t *testing.T) {
	bare := types.PresentedOutput{ID: "out-9"}
	_, ts := newTestServer(func(string) (Conversation, error) {
		return presentingConv("ok", chartOutput, reportOutput, bare), nil
	})
	defer ts.Close()

	task := a2aSendMessage(t, ts, "ctx-outputs-noresolver", "plot it")

	require.Equal(t, a2a.TaskStateCompleted, task.Status.State)
	require.Len(t, task.Artifacts, 4)
	assert.Equal(t, a2a.Artifact{
		ArtifactID: "artifact-2",
		Name:       "chart.png",
		Parts: []a2a.Part{{Data: map[string]any{
			"id": "out-1", "filename": "chart.png", "mimeType": "image/png", "sizeBytes": float64(2048),
		}}},
	}, task.Artifacts[1])
	assert.Equal(t, a2a.Artifact{
		ArtifactID: "artifact-3",
		Name:       "report.pdf",
		Parts: []a2a.Part{{Data: map[string]any{
			"id": "out-2", "filename": "report.pdf", "mimeType": "application/pdf",
		}}},
	}, task.Artifacts[2], "an unknown size is left out, not reported as zero")
	assert.Equal(t, a2a.Artifact{
		ArtifactID: "artifact-4",
		Parts:      []a2a.Part{{Data: map[string]any{"id": "out-9"}}},
	}, task.Artifacts[3], "an output known only by its reference is described by it alone")
}

// A resolver that fails, or has no URI for an output, costs that output its
// URI and nothing else: the task completes and the other outputs resolve.
func TestPresentedOutputs_ResolverFailureFallsBackForThatOutputOnly(t *testing.T) {
	third := types.PresentedOutput{ID: "out-3", Filename: "data.csv", MIMEType: "text/csv"}
	resolve := func(_ context.Context, o types.PresentedOutput) (string, error) {
		switch o.ID {
		case chartOutput.ID:
			// A URI alongside an error is not one to send.
			return "https://files.test/half-written", errors.New("storage unavailable")
		case reportOutput.ID:
			return "", nil
		}
		return "https://files.test/" + o.ID, nil
	}
	_, ts := newTestServer(func(string) (Conversation, error) {
		return presentingConv("ok", chartOutput, reportOutput, third), nil
	}, WithOutputURIResolver(resolve))
	defer ts.Close()

	task := a2aSendMessage(t, ts, "ctx-outputs-resolver-error", "plot it")

	require.Equal(t, a2a.TaskStateCompleted, task.Status.State, "a resolver error must not fail the task")
	require.Len(t, task.Artifacts, 4)
	assert.Equal(t, []a2a.Part{{Data: map[string]any{
		"id": "out-1", "filename": "chart.png", "mimeType": "image/png", "sizeBytes": float64(2048),
	}}}, task.Artifacts[1].Parts)
	assert.Equal(t, []a2a.Part{{Data: map[string]any{
		"id": "out-2", "filename": "report.pdf", "mimeType": "application/pdf",
	}}}, task.Artifacts[2].Parts)
	assert.Equal(t, fileArtifact("artifact-4", "https://files.test/out-3", third), task.Artifacts[3])
}

// The resolver runs with the turn's context, so a host can issue a URI for
// the caller its authentication identified, on either RPC.
func TestPresentedOutputs_ResolverSeesTheCallersContext(t *testing.T) {
	resolve := func(ctx context.Context, o types.PresentedOutput) (string, error) {
		caller, _ := ctx.Value(callerValueKey{}).(string)
		return "https://files.test/" + caller + "/" + o.ID, nil
	}
	conv := streamConv(StreamEvent{Kind: EventOutput, Output: &chartOutput})
	conv.sendFunc = presentingConv("ok", chartOutput).sendFunc
	srv := NewServer(func(string) (Conversation, error) { return conv, nil }, WithOutputURIResolver(resolve))
	ts := httptest.NewServer(withCallerValue(srv.Handler(), "alice"))
	defer ts.Close()
	want := fileArtifact("artifact-2", "https://files.test/alice/out-1", chartOutput)

	task := a2aSendMessage(t, ts, "ctx-outputs-caller", "plot it")
	require.Len(t, task.Artifacts, 2)
	assert.Equal(t, want, task.Artifacts[1], "SendMessage")

	events := readSSEEvents(t, ts, a2a.MethodV1SendStreamingMessage, a2a.SendMessageRequest{
		Message: userMessage("ctx-outputs-caller-stream"),
	})
	var streamed []a2a.Artifact
	for _, evt := range events {
		if evt.ArtifactUpdate != nil {
			streamed = append(streamed, evt.ArtifactUpdate.Artifact)
		}
	}
	require.Len(t, streamed, 1)
	want.ArtifactID = "artifact-1"
	assert.Equal(t, want, streamed[0], "SendStreamingMessage")
}

// A streamed turn sends each output as it is presented, as an artifact of its
// own between the text runs around it, and the task keeps it.
func TestPresentedOutputs_Stream_ArtifactUpdatePerOutput(t *testing.T) {
	conv := streamingConvSaying(
		StreamEvent{Kind: EventText, Text: "Plotting"},
		StreamEvent{Kind: EventOutput, Output: &chartOutput},
		StreamEvent{Kind: EventOutput}, // no output: nothing to present
		StreamEvent{Kind: EventText, Text: "Done"},
	)
	srv, ts := newTestServer(func(string) (Conversation, error) { return conv, nil },
		WithOutputURIResolver(filesAt("https://files.test/")))
	defer ts.Close()

	events := readSSEEvents(t, ts, a2a.MethodV1SendStreamingMessage, a2a.SendMessageRequest{
		Message: userMessage("ctx-outputs-stream"),
	})

	var updates []*a2a.TaskArtifactUpdateEvent
	for _, evt := range events {
		if evt.ArtifactUpdate != nil {
			updates = append(updates, evt.ArtifactUpdate)
		}
	}
	require.Len(t, updates, 3, "text, the output, text")
	want := fileArtifact("artifact-2", "https://files.test/out-1", chartOutput)
	assert.Equal(t, want, updates[1].Artifact)
	assert.True(t, updates[1].LastChunk, "an output goes out whole")
	assert.False(t, updates[1].Append)
	require.NotNil(t, updates[2].Artifact.Parts[0].Text)
	assert.Equal(t, "artifact-3", updates[2].Artifact.ArtifactID, "the text after the output is a new artifact")

	task, err := srv.taskStore.Get(taskIDFromEvents(t, events))
	require.NoError(t, err)
	require.Len(t, task.Artifacts, 3)
	assert.Equal(t, want, task.Artifacts[1])
}

// A conversation that cannot stream is streamed from its Send result: its
// outputs go out after the reply, in the 0.3 shape for a 0.3 caller.
func TestPresentedOutputs_StreamFromSendResult(t *testing.T) {
	_, ts := newTestServer(func(string) (Conversation, error) { return presentingConv("ok", chartOutput), nil },
		WithOutputURIResolver(filesAt("https://files.test/")))
	defer ts.Close()

	_, results := rawStream(t, rawRPC(t, ts, "", a2a.MethodV03SendStreamingMessage,
		a2a.SendMessageRequest{Message: userMessage("ctx-outputs-sendstream")}))

	var artifacts []any
	for _, r := range results {
		if r["kind"] == "artifact-update" {
			artifacts = append(artifacts, r["artifact"])
		}
	}
	require.Len(t, artifacts, 2, "the reply, then the output")
	assert.Equal(t, map[string]any{
		"artifactId": "artifact-2",
		"name":       "chart.png",
		"parts": []any{map[string]any{
			"kind": "file",
			"file": map[string]any{"uri": "https://files.test/out-1", "name": "chart.png", "mimeType": "image/png"},
		}},
	}, artifacts[1])
}

// A stateless handler presents an output with an EventOutput; message/send
// answers with it as it does for a conversation.
func TestPresentedOutputs_StatelessSendMessage(t *testing.T) {
	h := &recordingHandler{events: []StreamEvent{
		{Kind: EventText, Text: "Here it is"},
		{Kind: EventOutput, Output: &chartOutput},
	}}
	srv := NewStatelessServer(h, WithOutputURIResolver(filesAt("https://files.test/")))
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	task := a2aSendMessage(t, ts, "ctx-outputs-stateless", "plot it")

	require.Equal(t, a2a.TaskStateCompleted, task.Status.State)
	require.Len(t, task.Artifacts, 2)
	assert.Equal(t, fileArtifact("artifact-2", "https://files.test/out-1", chartOutput), task.Artifacts[1])
}

// A turn with neither a reply nor outputs has nothing to store, so a store
// that cannot keep artifacts has nothing to warn about.
func TestPresentedOutputs_NothingToStoreWritesNothing(t *testing.T) {
	empty := &mockConv{sendFunc: func(context.Context, any) (SendResult, error) {
		return &outputsSendResult{}, nil
	}}
	records := &logRecords{}
	_, ts := newTestServer(func(string) (Conversation, error) { return empty, nil },
		WithTaskStore(artifactFailingStore{NewInMemoryTaskStore()}), WithLogger(slog.New(records)))
	defer ts.Close()

	task := a2aSendMessage(t, ts, "ctx-outputs-empty", "hi")

	assert.Equal(t, a2a.TaskStateCompleted, task.Status.State)
	_, _, logged := records.find("a2a: failed to add task artifacts")
	assert.False(t, logged, "no artifacts means no write, so no failed write")
}
