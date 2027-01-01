package steps

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fixedItems struct{}

func (fixedItems) Requests(item, attempt int) ([]*Request, error) {
	return []*Request{{StepID: "all[1]", Attempt: attempt}}, nil
}

func (fixedItems) Run(_ context.Context, item int) (*Result, error) {
	return &Result{Status: StatusPending, Limit: string(rune('a' + item))}, nil
}

// A test of an executor can give it requests of its own, and a journal can hold one.
func TestNewForeachRequest(t *testing.T) {
	req := NewForeachRequest(ForeachRequest{
		Key: "r/all#1", RunID: "r", StepID: "all", MaxAttempts: 2,
		Items: []ForeachItem{{StepID: "all[0]", Value: json.RawMessage(`{"n":1}`)}},
	}, fixedItems{})
	asked, err := req.Requests(1, 2)
	require.NoError(t, err)
	assert.Equal(t, []*Request{{StepID: "all[1]", Attempt: 2}}, asked)
	res, err := req.Run(t.Context(), 1)
	require.NoError(t, err)
	assert.Equal(t, &Result{Status: StatusPending, Limit: "b"}, res)

	text, err := json.Marshal(req)
	require.NoError(t, err)
	var stored ForeachRequest
	require.NoError(t, json.Unmarshal(text, &stored))
	assert.Equal(t, req.Items, stored.Items)
	assert.Equal(t, "r/all#1", stored.Key)
}
