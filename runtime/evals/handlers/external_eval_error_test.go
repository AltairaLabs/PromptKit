package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
)

// A service that gave no verdict is an error, not only a score of 0 with an explanation.
func TestExternalEvals_FailureIsAnError(t *testing.T) {
	serve := func(status int, body string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	down := httptest.NewServer(nil)
	down.Close()
	for _, tt := range []struct {
		check  evals.EvalTypeHandler
		params map[string]any
		want   string
	}{
		{&RestEvalHandler{}, map[string]any{}, "rest_eval requires a 'url' param"},
		{&RestEvalHandler{}, map[string]any{"url": down.URL}, "request failed: "},
		{&RestEvalHandler{}, map[string]any{"url": "::"}, "failed to create request: "},
		{&RestEvalSessionHandler{}, map[string]any{"url": serve(500, "oops")}, "endpoint returned status 500: oops"},
		{&RestEvalHandler{}, map[string]any{"url": serve(200, "no verdict")}, "failed to parse response: "},
		{&A2AEvalHandler{}, map[string]any{}, "a2a_eval requires an 'agent_url' param"},
		{&A2AEvalSessionHandler{}, map[string]any{"agent_url": down.URL}, "a2a agent error: "},
	} {
		got, err := tt.check.Eval(context.Background(), &evals.EvalContext{CurrentOutput: "x"}, tt.params)
		require.NoError(t, err)
		assert.Contains(t, got.Error, tt.want)
		assert.Equal(t, got.Error, got.Explanation)
		assert.Zero(t, *got.Score)
		assert.Equal(t, tt.check.Type(), got.Type)
	}

	got, err := (&RestEvalHandler{}).Eval(context.Background(), &evals.EvalContext{CurrentOutput: "x"},
		map[string]any{"url": serve(200, `{"score": 0, "reasoning": "rude"}`)})
	require.NoError(t, err)
	assert.Empty(t, got.Error, "a verdict of 0 is none")
	assert.Equal(t, "rude", got.Explanation)
}

// So is an expression that cannot be run.
func TestChecks_BadExpressionIsAnError(t *testing.T) {
	got, err := (&JSONPathHandler{}).Eval(context.Background(), &evals.EvalContext{CurrentOutput: "{}"},
		map[string]any{"jmespath_expression": "a["})
	require.NoError(t, err)
	assert.Contains(t, got.Error, "JMESPath error: ")
	got, err = (&ToolResultMatchesHandler{}).Eval(context.Background(), &evals.EvalContext{}, map[string]any{"pattern": "("})
	require.NoError(t, err)
	assert.Contains(t, got.Error, "invalid regex: ")
}
