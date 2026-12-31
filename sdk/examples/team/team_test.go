package main

import (
	"bytes"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/sdk/v2"
)

// lockedBuffer is written to by the event bus too.
type lockedBuffer struct {
	mu sync.Mutex
	bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(p)
}

// The script plays out: the investigator answers while its query waits, and the query runs
// once, after it was approved.
func TestInvestigate(t *testing.T) {
	out := &lockedBuffer{}
	got, err := investigate(t.Context(), out, sdk.WithProvider(scripted()),
		sdk.WithLimits(limits.Limits{TeamConcurrency: 1})) // the script counts on the order
	require.NoError(t, err, out.String())
	assert.Equal(t, &found{
		Cause:   "Checkout v212 raised its connection pool from 20 to 200, which used up the database's 300 connections.",
		Answer:  "Only the database knows which service holds its connections, and counting them changes nothing.",
		Queries: 1,
	}, got)
}
