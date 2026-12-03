package a2a

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A call the registry runs on the A2A executor completes with the files the
// remote agent returned as artifacts as its outputs, alongside the reply.
func TestExecutor_CallPresentsTheRemoteAgentsFileArtifacts(t *testing.T) {
	task := &Task{
		ID: "t-1",
		Status: TaskStatus{State: TaskStateCompleted, Message: &Message{
			Role: RoleAgent, Parts: []Part{{Text: strPtr("Both ready.")}},
		}},
		Artifacts: []Artifact{
			{ArtifactID: "a-1", Name: "chart.png", Parts: []Part{
				{URL: strPtr("https://files.test/out-1"), Filename: "chart.png", MediaType: "image/png"},
			}},
			{ArtifactID: "a-2", Name: "summary.pdf", Parts: []Part{
				{Data: map[string]any{"id": "out-2", "filename": "summary.pdf", "mimeType": "application/pdf"}},
			}},
		},
	}
	srv := httptest.NewServer(noCard(func(w http.ResponseWriter, r *http.Request) {
		rpcResult(w, decodeRPC(r).ID, task)
	}))
	defer srv.Close()
	e := NewExecutor(WithNoRetry())
	defer e.Close()
	reg := tools.NewRegistry()
	reg.RegisterExecutor(e)
	require.NoError(t, reg.Register(&tools.ToolDescriptor{
		Name: "a2a__plotter__plot", Description: "plot", Mode: "a2a",
		InputSchema: json.RawMessage(`{"type":"object"}`),
		A2AConfig:   &tools.A2AConfig{AgentURL: srv.URL},
	}))

	res, err := reg.ExecuteAsync(context.Background(), "a2a__plotter__plot", json.RawMessage(`{"query":"plot"}`))
	require.NoError(t, err)

	assert.Equal(t, tools.ToolStatusComplete, res.Status)
	assert.JSONEq(t, `{"response":"Both ready."}`, string(res.Content))
	assert.Equal(t, []types.PresentedOutput{
		{ID: "https://files.test/out-1", Filename: "chart.png", MIMEType: "image/png"},
		{ID: "out-2", Filename: "summary.pdf", MIMEType: "application/pdf"},
	}, res.Outputs)
}

// A call the remote agent fails presents nothing and reports why.
func TestExecutor_FailedCallPresentsNothing(t *testing.T) {
	srv := httptest.NewServer(noCard(func(w http.ResponseWriter, r *http.Request) {
		rpcErrorResp(w, decodeRPC(r).ID, -32600, "bad request")
	}))
	defer srv.Close()
	e := NewExecutor(WithNoRetry())
	defer e.Close()

	res, err := e.ExecuteAsync(context.Background(), &tools.ToolDescriptor{
		Name: "a2a__plotter__plot", A2AConfig: &tools.A2AConfig{AgentURL: srv.URL},
	}, json.RawMessage(`{"query":"plot"}`))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "bad request")
	assert.Nil(t, res)
}

// PresentedOutputs reads a task's artifacts: file parts with a URI and data
// parts that describe an output, and nothing else.
func TestPresentedOutputs(t *testing.T) {
	cases := map[string]struct {
		artifacts []Artifact
		want      []types.PresentedOutput
	}{
		"file part named by the artifact": {
			artifacts: []Artifact{{Name: "chart.png", Parts: []Part{
				{URL: strPtr("https://files.test/c"), MediaType: "image/png"},
			}}},
			want: []types.PresentedOutput{{ID: "https://files.test/c", Filename: "chart.png", MIMEType: "image/png"}},
		},
		"file part's own filename wins": {
			artifacts: []Artifact{{Name: "artifact", Parts: []Part{
				{URL: strPtr("https://files.test/c"), Filename: "chart.png"},
			}}},
			want: []types.PresentedOutput{{ID: "https://files.test/c", Filename: "chart.png"}},
		},
		"empty URI": {
			artifacts: []Artifact{{Parts: []Part{{URL: strPtr(""), Filename: "chart.png"}}}},
		},
		"inline bytes": {
			artifacts: []Artifact{{Parts: []Part{{Raw: []byte("png"), Filename: "chart.png"}}}},
		},
		"text": {
			artifacts: []Artifact{{Parts: []Part{{Text: strPtr("hi")}}}},
		},
		"data reference with every field": {
			artifacts: []Artifact{{Parts: []Part{{Data: map[string]any{
				"id": "out-1", "filename": "chart.png", "mimeType": "image/png", "sizeBytes": float64(2048),
			}}}}},
			want: []types.PresentedOutput{{ID: "out-1", Filename: "chart.png", MIMEType: "image/png", SizeBytes: 2048}},
		},
		"data reference with an id only": {
			artifacts: []Artifact{{Parts: []Part{{Data: map[string]any{"id": "out-1"}}}}},
			want:      []types.PresentedOutput{{ID: "out-1"}},
		},
		"Go-typed sizes": {
			artifacts: []Artifact{{Parts: []Part{
				{Data: map[string]any{"id": "a", "sizeBytes": int64(7)}},
				{Data: map[string]any{"id": "b", "sizeBytes": 9}},
			}}},
			want: []types.PresentedOutput{{ID: "a", SizeBytes: 7}, {ID: "b", SizeBytes: 9}},
		},
		"data without an id": {
			artifacts: []Artifact{{Parts: []Part{{Data: map[string]any{"filename": "chart.png"}}}}},
		},
		"data with an empty id": {
			artifacts: []Artifact{{Parts: []Part{{Data: map[string]any{"id": ""}}}}},
		},
		"data with another key": {
			artifacts: []Artifact{{Parts: []Part{{Data: map[string]any{"id": "out-1", "rows": float64(3)}}}}},
		},
		"data with a non-string id": {
			artifacts: []Artifact{{Parts: []Part{{Data: map[string]any{"id": float64(1)}}}}},
		},
		"data with a non-string filename": {
			artifacts: []Artifact{{Parts: []Part{{Data: map[string]any{"id": "a", "filename": true}}}}},
		},
		"data with a non-string mimeType": {
			artifacts: []Artifact{{Parts: []Part{{Data: map[string]any{"id": "a", "mimeType": 1}}}}},
		},
		"data with a fractional size": {
			artifacts: []Artifact{{Parts: []Part{{Data: map[string]any{"id": "a", "sizeBytes": 1.5}}}}},
		},
		"data with negative sizes": {
			artifacts: []Artifact{{Parts: []Part{
				{Data: map[string]any{"id": "a", "sizeBytes": float64(-1)}},
				{Data: map[string]any{"id": "b", "sizeBytes": int64(-1)}},
				{Data: map[string]any{"id": "c", "sizeBytes": -1}},
			}}},
		},
		"data with a zero size": {
			artifacts: []Artifact{{Parts: []Part{{Data: map[string]any{"id": "a", "sizeBytes": float64(0)}}}}},
			want:      []types.PresentedOutput{{ID: "a"}},
		},
		"data with a string size": {
			artifacts: []Artifact{{Parts: []Part{{Data: map[string]any{"id": "a", "sizeBytes": "7"}}}}},
		},
		"in order across artifacts": {
			artifacts: []Artifact{
				{Parts: []Part{{Text: strPtr("reply")}, {Data: map[string]any{"id": "1"}}}},
				{Parts: []Part{{URL: strPtr("u2")}, {Data: map[string]any{"id": "3"}}}},
			},
			want: []types.PresentedOutput{{ID: "1"}, {ID: "u2"}, {ID: "3"}},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, PresentedOutputs(&Task{Artifacts: tc.artifacts}))
		})
	}
}

// A call with no task presents nothing.
func TestPresentedOutputs_NoTask(t *testing.T) {
	assert.Equal(t, []types.PresentedOutput(nil), PresentedOutputs(nil))
}
