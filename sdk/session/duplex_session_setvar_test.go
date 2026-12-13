package session

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	mock "github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// lockedLogBuffer captures the global logger's output. The logger is global,
// so a session another test left winding down may write to it at the same
// time as this test: writes and reads are serialized.
type lockedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// records returns the JSON log records written so far whose session_id is id,
// so that records from other tests' sessions do not count.
func (b *lockedLogBuffer) records(t *testing.T, id string) []map[string]any {
	t.Helper()
	b.mu.Lock()
	data := b.buf.String()
	b.mu.Unlock()
	var out []map[string]any
	sc := bufio.NewScanner(strings.NewReader(data))
	for sc.Scan() {
		var rec map[string]any
		require.NoError(t, json.Unmarshal(sc.Bytes(), &rec), "log line: %s", sc.Text())
		if rec["session_id"] == id {
			out = append(out, rec)
		}
	}
	require.NoError(t, sc.Err())
	return out
}

// TestDuplexSession_SetVarAfterStart_Warns covers #1962: a duplex pipeline
// renders the system prompt once, when the first input starts it, so a
// variable set afterwards can never reach the provider. The value is still
// stored, but the first such call must be reported rather than dropped
// silently — and a variable set before the first input must not be.
func TestDuplexSession_SetVarAfterStart_Warns(t *testing.T) {
	buf := &lockedLogBuffer{}
	logger.SetLogger(slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { logger.SetLogger(nil) })

	ctx := context.Background()
	provider := mock.NewStreamingProvider("mock-provider", "mock-model", false)
	sess, err := NewDuplexSession(ctx, &DuplexSessionConfig{
		Provider:        provider,
		PipelineBuilder: testPipelineBuilder,
		Config: &providers.StreamingInputConfig{
			Config: types.StreamingMediaConfig{Type: types.ContentTypeAudio},
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sess.Close() })

	sess.SetVar("before", "x")
	assert.Empty(t, buf.records(t, sess.ID()), "a variable set before the first input is rendered and must not warn")

	require.NoError(t, sess.SendText(ctx, "hello"))

	sess.SetVar("after", "y")
	sess.SetVar("again", "z")

	const lateVarWarning = "duplexSession: variable set after the session started will not reach the provider; " +
		"the system prompt is rendered once, when the first input arrives — set variables before sending input"
	recs := buf.records(t, sess.ID())
	require.Len(t, recs, 1, "warn once per session, not per call: %v", recs)
	assert.Equal(t, "WARN", recs[0]["level"])
	assert.Equal(t, lateVarWarning, recs[0]["msg"])
	assert.Equal(t, "after", recs[0]["variable"], "the warning names the first late variable")

	got, ok := sess.GetVar("after")
	assert.True(t, ok)
	assert.Equal(t, "y", got, "the value is stored even though it cannot be rendered")
}
