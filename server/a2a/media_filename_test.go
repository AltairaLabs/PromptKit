package a2aserver

import (
	"context"
	"encoding/base64"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/a2a"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A conversation that returns a file can name it and describe it: the
// MediaContent's Filename and Metadata reach the A2A client as the file
// part's name and the part's metadata, in both protocol versions, whether the
// file is streamed, returned by message/send, or read back with tasks/get
// (#2990).

var reportBytes = []byte("%PDF-1.7 report")

// reportMedia returns a fresh PDF media item named report.pdf with a size in
// its metadata.
func reportMedia() *types.MediaContent {
	b64 := base64.StdEncoding.EncodeToString(reportBytes)
	return &types.MediaContent{
		Data:     &b64,
		MIMEType: types.MIMETypePDF,
		Filename: "report.pdf",
		Metadata: reportMetadata(1234),
	}
}

// reportMetadata is reportMedia's metadata, with size as given: an int as
// the conversation sets it, a float64 as JSON decodes it.
func reportMetadata(size any) map[string]any {
	return map[string]any{
		"size":     size,
		"origin":   map[string]any{"tool": "pdf"},
		"sections": []any{map[string]any{"title": "intro"}},
	}
}

// wantV1ReportPart is the 1.0 wire form of reportMedia.
func wantV1ReportPart() map[string]any {
	return map[string]any{
		"raw":       base64.StdEncoding.EncodeToString(reportBytes),
		"mediaType": types.MIMETypePDF,
		"filename":  "report.pdf",
		"metadata":  reportMetadata(float64(1234)),
	}
}

// wantV03ReportPart is the 0.3 wire form of reportMedia.
func wantV03ReportPart() map[string]any {
	return map[string]any{
		"kind": "file",
		"file": map[string]any{
			"bytes":    base64.StdEncoding.EncodeToString(reportBytes),
			"mimeType": types.MIMETypePDF,
			"name":     "report.pdf",
		},
		"metadata": reportMetadata(float64(1234)),
	}
}

// firstArtifactPart returns the first part of the first artifact of a task
// or of an artifact-update event.
func firstArtifactPart(t *testing.T, artifact any) map[string]any {
	t.Helper()
	parts, ok := artifact.(map[string]any)["parts"].([]any)
	require.True(t, ok, "artifact has no parts: %v", artifact)
	require.NotEmpty(t, parts)
	return parts[0].(map[string]any)
}

func TestMediaFilename_StreamedArtifactV1(t *testing.T) {
	media := reportMedia()
	_, ts := newTestServer(func(string) (Conversation, error) {
		return streamConv(StreamEvent{Kind: EventMedia, Media: media}), nil
	})
	defer ts.Close()

	_, events := rawStream(t, rawRPC(t, ts, "1.0", a2a.MethodV1SendStreamingMessage,
		a2a.SendMessageRequest{Message: userMessage("ctx-file-s1")}))
	require.Len(t, events, 3, "task, artifact update, final status")
	update := events[1]["artifactUpdate"].(map[string]any)
	assert.Equal(t, wantV1ReportPart(), firstArtifactPart(t, update["artifact"]))

	// The conversation changing its map afterwards does not change the task.
	media.Metadata["size"] = 0
	media.Metadata["origin"].(map[string]any)["tool"] = "changed"
	taskID := events[0]["task"].(map[string]any)["id"].(string)
	stored := rawResult(t, rawRPC(t, ts, "1.0", a2a.MethodV1GetTask, a2a.GetTaskRequest{ID: taskID}))
	artifacts := stored["artifacts"].([]any)
	require.Len(t, artifacts, 1)
	assert.Equal(t, wantV1ReportPart(), firstArtifactPart(t, artifacts[0]),
		"tasks/get returns the file part as it was streamed")
}

func TestMediaFilename_StreamedArtifactV03(t *testing.T) {
	_, ts := newTestServer(func(string) (Conversation, error) {
		return streamConv(StreamEvent{Kind: EventMedia, Media: reportMedia()}), nil
	})
	defer ts.Close()

	_, events := rawStream(t, rawRPC(t, ts, "", a2a.MethodV03SendStreamingMessage,
		a2a.SendMessageRequest{Message: userMessage("ctx-file-s03")}))
	require.Len(t, events, 3, "task, artifact update, final status")
	require.Equal(t, "artifact-update", events[1]["kind"])
	assert.Equal(t, wantV03ReportPart(), firstArtifactPart(t, events[1]["artifact"]))

	taskID := events[0]["id"].(string)
	stored := rawResult(t, rawRPC(t, ts, "0.3", a2a.MethodV03GetTask, a2a.GetTaskRequest{ID: taskID}))
	artifacts := stored["artifacts"].([]any)
	require.Len(t, artifacts, 1)
	assert.Equal(t, wantV03ReportPart(), firstArtifactPart(t, artifacts[0]))
}

func TestMediaFilename_SendMessageResult(t *testing.T) {
	media := reportMedia()
	conv := func(string) (Conversation, error) {
		return &mockConv{sendFunc: func(context.Context, any) (SendResult, error) {
			return &mockSendResult{parts: []types.ContentPart{{Type: types.ContentTypeDocument, Media: media}}}, nil
		}}, nil
	}
	srv, ts := newTestServer(conv)
	defer ts.Close()

	v1 := rawResult(t, rawRPC(t, ts, "1.0", a2a.MethodV1SendMessage,
		a2a.SendMessageRequest{Message: userMessage("ctx-file-send1")}))
	task := v1["task"].(map[string]any)
	assert.Equal(t, wantV1ReportPart(), firstArtifactPart(t, task["artifacts"].([]any)[0]))

	v03 := rawResult(t, rawRPC(t, ts, "", a2a.MethodV03SendMessage, a2a.SendMessageRequest{
		Message:       userMessage("ctx-file-send03"),
		Configuration: &a2a.SendMessageConfiguration{Blocking: true},
	}))
	assert.Equal(t, wantV03ReportPart(), firstArtifactPart(t, v03["artifacts"].([]any)[0]))

	// The stored task keeps its own copy of the metadata: neither the
	// conversation's map nor a copy a reader changes reaches it.
	media.Metadata["size"] = 0
	media.Metadata["origin"].(map[string]any)["tool"] = "changed"
	read, err := srv.taskStore.Get(task["id"].(string))
	require.NoError(t, err)
	read.Artifacts[0].Parts[0].Metadata["size"] = -1
	read.Artifacts[0].Parts[0].Metadata["origin"].(map[string]any)["tool"] = "reader"
	read.Artifacts[0].Parts[0].Metadata["sections"].([]any)[0].(map[string]any)["title"] = "reader"
	again, err := srv.taskStore.Get(task["id"].(string))
	require.NoError(t, err)
	assert.Equal(t, reportMetadata(1234), again.Artifacts[0].Parts[0].Metadata)
	assert.Equal(t, "report.pdf", again.Artifacts[0].Parts[0].Filename)
}

// capturingConv records the parts of the message it is sent.
func capturingConv(got *[]types.ContentPart) ConversationOpener {
	return func(string) (Conversation, error) {
		return &mockConv{sendFunc: func(_ context.Context, msg any) (SendResult, error) {
			*got = msg.(*types.Message).Parts
			return &mockSendResult{text: "ok"}, nil
		}}, nil
	}
}

func assertReceivedReport(t *testing.T, got []types.ContentPart) {
	t.Helper()
	require.Len(t, got, 2)
	require.NotNil(t, got[1].Media)
	assert.Equal(t, "report.pdf", got[1].Media.Filename)
	assert.Equal(t, map[string]any{"size": float64(1234)}, got[1].Media.Metadata)
	assert.Equal(t, types.MIMETypePDF, got[1].Media.MIMEType)
}

func TestMediaFilename_InboundFilePartV1(t *testing.T) {
	var got []types.ContentPart
	_, ts := newTestServer(capturingConv(&got))
	defer ts.Close()

	file := a2a.Part{
		Raw: reportBytes, MediaType: types.MIMETypePDF,
		Filename: "report.pdf", Metadata: map[string]any{"size": 1234},
	}
	rawResult(t, rawRPC(t, ts, "1.0", a2a.MethodV1SendMessage, a2a.SendMessageRequest{
		Message: userMessage("ctx-file-in1", a2a.Part{Text: serverTextPtr("read this")}, file),
	}))

	assertReceivedReport(t, got)
}

func TestMediaFilename_InboundFilePartV03(t *testing.T) {
	var got []types.ContentPart
	_, ts := newTestServer(capturingConv(&got))
	defer ts.Close()

	body := `{"jsonrpc":"2.0","id":1,"method":"message/send","params":{"configuration":{"blocking":true},
		"message":{"kind":"message","messageId":"m","role":"user","parts":[
			{"kind":"text","text":"read this"},
			{"kind":"file","file":{"bytes":"` + base64.StdEncoding.EncodeToString(reportBytes) +
		`","mimeType":"application/pdf","name":"report.pdf"},"metadata":{"size":1234}}]}}}`
	resp, err := http.Post(ts.URL+"/a2a", "application/json", strings.NewReader(body))
	require.NoError(t, err)
	rawResult(t, resp)

	assertReceivedReport(t, got)
}
