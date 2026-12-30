package replay

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/recording"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Ensure imports are used
var (
	_ providers.Provider
	_ types.Message
)

func createTestRecording(t *testing.T, turns int) *recording.SessionRecording {
	t.Helper()

	baseTime := time.Now()
	var recEvents []recording.RecordedEvent

	for i := 0; i < turns; i++ {
		// User message
		userContent := "Hello " + string(rune('A'+i))
		userMsgData, _ := json.Marshal(events.MessageCreatedData{
			Role:    "user",
			Content: userContent,
		})
		recEvents = append(recEvents, recording.RecordedEvent{
			Sequence:  int64(i*3 + 1),
			Type:      events.EventMessageCreated,
			Timestamp: baseTime.Add(time.Duration(i*3) * time.Second),
			Offset:    time.Duration(i*3) * time.Second,
			SessionID: "test-session",
			Data:      userMsgData,
		})

		// Assistant message
		assistantContent := "Response " + string(rune('A'+i))
		assistantMsgData, _ := json.Marshal(events.MessageCreatedData{
			Role:    "assistant",
			Content: assistantContent,
		})
		recEvents = append(recEvents, recording.RecordedEvent{
			Sequence:  int64(i*3 + 2),
			Type:      events.EventMessageCreated,
			Timestamp: baseTime.Add(time.Duration(i*3+1) * time.Second),
			Offset:    time.Duration(i*3+1) * time.Second,
			SessionID: "test-session",
			Data:      assistantMsgData,
		})

		// Provider call completed (with cost info)
		callData, _ := json.Marshal(events.ProviderCallCompletedData{
			Duration:     100 * time.Millisecond,
			InputTokens:  10,
			OutputTokens: 20,
			Cost:         0.001,
		})
		recEvents = append(recEvents, recording.RecordedEvent{
			Sequence:  int64(i*3 + 3),
			Type:      events.EventProviderCallCompleted,
			Timestamp: baseTime.Add(time.Duration(i*3+2) * time.Second),
			Offset:    time.Duration(i*3+2) * time.Second,
			SessionID: "test-session",
			Data:      callData,
		})
	}

	return &recording.SessionRecording{
		Metadata: recording.Metadata{
			SessionID:  "test-session",
			StartTime:  baseTime,
			EndTime:    baseTime.Add(time.Duration(turns*3) * time.Second),
			Duration:   time.Duration(turns*3) * time.Second,
			EventCount: len(recEvents),
			Version:    "1.0",
		},
		Events: recEvents,
	}
}

func TestNewProvider(t *testing.T) {
	rec := createTestRecording(t, 3)

	t.Run("creates provider with default config", func(t *testing.T) {
		p, err := NewProvider(rec, nil)
		require.NoError(t, err)
		assert.NotNil(t, p)
		assert.Equal(t, "replay", p.ID())
		assert.Equal(t, 3, p.TurnCount())
	})

	t.Run("creates provider with custom config", func(t *testing.T) {
		cfg := &Config{
			Timing: TimingRealTime,
			Speed:  4.0,
		}
		p, err := NewProvider(rec, cfg)
		require.NoError(t, err)
		assert.Equal(t, TimingRealTime, p.config.Timing)
		assert.Equal(t, 4.0, p.config.Speed)
	})

	t.Run("fails with nil recording", func(t *testing.T) {
		_, err := NewProvider(nil, nil)
		require.Error(t, err)
	})

	t.Run("fails with empty recording", func(t *testing.T) {
		emptyRec := &recording.SessionRecording{
			Metadata: recording.Metadata{Version: "1.0"},
		}
		_, err := NewProvider(emptyRec, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no assistant responses")
	})
}

func TestProvider_Predict(t *testing.T) {
	rec := createTestRecording(t, 3)
	p, err := NewProvider(rec, nil)
	require.NoError(t, err)

	t.Run("returns recorded responses in order", func(t *testing.T) {
		for i := 0; i < 3; i++ {
			resp, err := p.Predict(context.Background(), providers.PredictionRequest{})
			require.NoError(t, err)
			assert.Equal(t, "Response "+string(rune('A'+i)), resp.Content)
		}
	})

	t.Run("returns error when exhausted", func(t *testing.T) {
		// Provider already at turn 3, one more should fail
		_, err := p.Predict(context.Background(), providers.PredictionRequest{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "replay exhausted")
	})
}

func TestProvider_Reset(t *testing.T) {
	rec := createTestRecording(t, 3)
	p, err := NewProvider(rec, nil)
	require.NoError(t, err)

	// Consume some turns
	_, _ = p.Predict(context.Background(), providers.PredictionRequest{})
	_, _ = p.Predict(context.Background(), providers.PredictionRequest{})
	assert.Equal(t, 2, p.CurrentTurn())

	// Reset
	p.Reset()
	assert.Equal(t, 0, p.CurrentTurn())

	// Should replay from beginning
	resp, err := p.Predict(context.Background(), providers.PredictionRequest{})
	require.NoError(t, err)
	assert.Equal(t, "Response A", resp.Content)
}

func TestProvider_PredictStream(t *testing.T) {
	rec := createTestRecording(t, 2)
	p, err := NewProvider(rec, nil)
	require.NoError(t, err)

	ch, err := p.PredictStream(context.Background(), providers.PredictionRequest{})
	require.NoError(t, err)

	var chunks []providers.StreamChunk
	for chunk := range ch {
		chunks = append(chunks, chunk)
	}

	require.Len(t, chunks, 1)
	assert.Equal(t, "Response A", chunks[0].Content)
	assert.NotNil(t, chunks[0].FinalResult)
	assert.Equal(t, "stop", *chunks[0].FinishReason)
}

func TestProvider_MatchByContent(t *testing.T) {
	rec := createTestRecording(t, 3)
	cfg := &Config{MatchMode: MatchByContent}
	p, err := NewProvider(rec, cfg)
	require.NoError(t, err)

	// Request with specific content should get matching response
	req := providers.PredictionRequest{
		Messages: []types.Message{
			{Role: "user", Content: "Hello B"},
		},
	}

	resp, err := p.Predict(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, "Response B", resp.Content)
}

func TestProvider_SupportsStreaming(t *testing.T) {
	rec := createTestRecording(t, 1)
	p, err := NewProvider(rec, nil)
	require.NoError(t, err)

	assert.True(t, p.SupportsStreaming())
}

func TestProvider_ShouldIncludeRawOutput(t *testing.T) {
	rec := createTestRecording(t, 1)
	p, err := NewProvider(rec, nil)
	require.NoError(t, err)

	assert.False(t, p.ShouldIncludeRawOutput())
}

func TestProvider_CalculateCost(t *testing.T) {
	rec := createTestRecording(t, 1)
	p, err := NewProvider(rec, nil)
	require.NoError(t, err)

	cost := p.CalculateCost(100, 50, 10)
	assert.Equal(t, 100, cost.InputTokens)
	assert.Equal(t, 50, cost.OutputTokens)
	assert.Equal(t, 10, cost.CachedTokens)
	assert.Equal(t, 0.0, cost.TotalCost) // Replays are free
}

func TestProvider_TimingInstant(t *testing.T) {
	rec := createTestRecording(t, 2)
	cfg := &Config{Timing: TimingInstant}
	p, err := NewProvider(rec, cfg)
	require.NoError(t, err)

	start := time.Now()
	_, _ = p.Predict(context.Background(), providers.PredictionRequest{})
	_, _ = p.Predict(context.Background(), providers.PredictionRequest{})
	elapsed := time.Since(start)

	// Should be nearly instant (< 100ms for both)
	assert.Less(t, elapsed, 100*time.Millisecond)
}

func TestProvider_ContextCancellation(t *testing.T) {
	rec := createTestRecording(t, 2)
	cfg := &Config{Timing: TimingRealTime}
	p, err := NewProvider(rec, cfg)
	require.NoError(t, err)

	// The first turn's recorded response arrives 1s in; a canceled context
	// must abandon that wait instead of serving it out.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	_, err = p.Predict(ctx, providers.PredictionRequest{})
	assert.ErrorIs(t, err, context.Canceled)
	assert.Less(t, time.Since(start), 500*time.Millisecond)
}

func TestProvider_CostInfoPreserved(t *testing.T) {
	rec := createTestRecording(t, 1)
	p, err := NewProvider(rec, nil)
	require.NoError(t, err)

	resp, err := p.Predict(context.Background(), providers.PredictionRequest{})
	require.NoError(t, err)

	// Cost info should be preserved from recording
	require.NotNil(t, resp.CostInfo)
	assert.Equal(t, 10, resp.CostInfo.InputTokens)
	assert.Equal(t, 20, resp.CostInfo.OutputTokens)
	assert.Equal(t, 0.001, resp.CostInfo.TotalCost)
}

func TestDefaultConfig(t *testing.T) {
	cfg := DefaultConfig()
	assert.Equal(t, TimingInstant, cfg.Timing)
	assert.Equal(t, 2.0, cfg.Speed)
	assert.Equal(t, MatchByTurn, cfg.MatchMode)
}

func TestProvider_TimingAccelerated(t *testing.T) {
	rec := createTestRecording(t, 2)
	cfg := &Config{Timing: TimingAccelerated, Speed: 10.0} // 10x speed
	p, err := NewProvider(rec, cfg)
	require.NoError(t, err)

	start := time.Now()
	_, _ = p.Predict(context.Background(), providers.PredictionRequest{})
	_, _ = p.Predict(context.Background(), providers.PredictionRequest{})
	elapsed := time.Since(start)

	// Should be much faster than real-time
	assert.Less(t, elapsed, 500*time.Millisecond)
}

func TestProvider_EstimateCost(t *testing.T) {
	// Create a recording without cost info to trigger estimation
	baseTime := time.Now()
	assistantMsgData, _ := json.Marshal(events.MessageCreatedData{
		Role:    "assistant",
		Content: "This is a test response with some content",
	})
	rec := &recording.SessionRecording{
		Metadata: recording.Metadata{
			SessionID: "test-session",
			StartTime: baseTime,
			EndTime:   baseTime.Add(time.Second),
			Duration:  time.Second,
			Version:   "1.0",
		},
		Events: []recording.RecordedEvent{
			{
				Sequence:  1,
				Type:      events.EventMessageCreated,
				Timestamp: baseTime,
				SessionID: "test-session",
				Data:      assistantMsgData,
			},
		},
	}

	p, err := NewProvider(rec, nil)
	require.NoError(t, err)

	resp, err := p.Predict(context.Background(), providers.PredictionRequest{})
	require.NoError(t, err)

	// Cost should be estimated (zero cost but non-zero output tokens)
	require.NotNil(t, resp.CostInfo)
	assert.Equal(t, 0.0, resp.CostInfo.TotalCost)
	assert.Greater(t, resp.CostInfo.OutputTokens, 0)
}

func TestNewProviderFromFile(t *testing.T) {
	// Create a test recording and save it
	rec := createTestRecording(t, 2)
	path := filepath.Join(t.TempDir(), "test.recording.json")
	require.NoError(t, rec.SaveTo(path, recording.FormatJSON))

	t.Run("loads from valid file", func(t *testing.T) {
		p, err := NewProviderFromFile(path, nil)
		require.NoError(t, err)
		assert.Equal(t, 2, p.TurnCount())
	})

	t.Run("fails with invalid path", func(t *testing.T) {
		_, err := NewProviderFromFile("/nonexistent/path.json", nil)
		require.Error(t, err)
	})
}

func TestProvider_ToolCallsPreserved(t *testing.T) {
	// Create recording with tool calls
	baseTime := time.Now()
	assistantMsgData, _ := json.Marshal(events.MessageCreatedData{
		Role:    "assistant",
		Content: "Let me check that",
		ToolCalls: []events.MessageToolCall{
			{ID: "call_1", Name: "get_weather", Args: `{"location":"SF"}`},
		},
	})
	rec := &recording.SessionRecording{
		Metadata: recording.Metadata{
			SessionID: "test-session",
			StartTime: baseTime,
			EndTime:   baseTime.Add(time.Second),
			Duration:  time.Second,
			Version:   "1.0",
		},
		Events: []recording.RecordedEvent{
			{
				Sequence:  1,
				Type:      events.EventMessageCreated,
				Timestamp: baseTime,
				SessionID: "test-session",
				Data:      assistantMsgData,
			},
		},
	}

	p, err := NewProvider(rec, nil)
	require.NoError(t, err)

	resp, err := p.Predict(context.Background(), providers.PredictionRequest{})
	require.NoError(t, err)

	require.Len(t, resp.ToolCalls, 1)
	assert.Equal(t, "call_1", resp.ToolCalls[0].ID)
	assert.Equal(t, "get_weather", resp.ToolCalls[0].Name)
}

func TestCreateProviderFromSpec(t *testing.T) {
	// Create a test recording file
	rec := createTestRecording(t, 2)
	path := filepath.Join(t.TempDir(), "test.recording.json")
	require.NoError(t, rec.SaveTo(path, recording.FormatJSON))

	t.Run("creates provider from spec", func(t *testing.T) {
		spec := providers.ProviderSpec{
			ID:   "my-replay",
			Type: "replay",
			AdditionalConfig: map[string]interface{}{
				"recording": path,
				"timing":    "instant",
				"match":     "turn",
			},
		}

		provider, err := providers.CreateProviderFromSpec(spec)
		require.NoError(t, err)
		assert.Equal(t, "my-replay", provider.ID())

		// Should work as a provider
		resp, err := provider.Predict(context.Background(), providers.PredictionRequest{})
		require.NoError(t, err)
		assert.Equal(t, "Response A", resp.Content)
	})

	t.Run("fails without recording path", func(t *testing.T) {
		spec := providers.ProviderSpec{
			ID:   "bad-replay",
			Type: "replay",
		}

		_, err := providers.CreateProviderFromSpec(spec)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "recording")
	})

	t.Run("fails with invalid recording path", func(t *testing.T) {
		spec := providers.ProviderSpec{
			ID:   "bad-replay",
			Type: "replay",
			AdditionalConfig: map[string]interface{}{
				"recording": "/nonexistent/path.json",
			},
		}

		_, err := providers.CreateProviderFromSpec(spec)
		require.Error(t, err)
	})

	t.Run("respects timing config", func(t *testing.T) {
		spec := providers.ProviderSpec{
			ID:   "realtime-replay",
			Type: "replay",
			AdditionalConfig: map[string]interface{}{
				"recording": path,
				"timing":    "accelerated",
				"speed":     5.0,
			},
		}

		provider, err := providers.CreateProviderFromSpec(spec)
		require.NoError(t, err)

		// Cast to access config (for testing)
		rp := provider.(*Provider)
		assert.Equal(t, TimingAccelerated, rp.config.Timing)
		assert.Equal(t, 5.0, rp.config.Speed)
	})
}

func TestProvider_GetMetadata(t *testing.T) {
	t.Run("returns only the session id when none configured", func(t *testing.T) {
		rec := createTestRecording(t, 1)
		p, err := NewProvider(rec, nil)
		require.NoError(t, err)

		assert.Equal(t, map[string]interface{}{"session_id": "test-session"}, p.GetMetadata())
	})

	t.Run("returns configured metadata", func(t *testing.T) {
		rec := createTestRecording(t, 1)
		cfg := &Config{
			Metadata: map[string]interface{}{
				"judge_targets": map[string]interface{}{
					"default": map[string]interface{}{
						"type":  "openai",
						"model": "gpt-4",
						"id":    "gpt-4-judge",
					},
				},
				"tags": []string{"evaluation", "test"},
			},
		}

		p, err := NewProvider(rec, cfg)
		require.NoError(t, err)

		metadata := p.GetMetadata()
		assert.Contains(t, metadata, "judge_targets")
		assert.Contains(t, metadata, "tags")

		judgeTargets := metadata["judge_targets"].(map[string]interface{})
		assert.Contains(t, judgeTargets, "default")
	})

	t.Run("includes recording metadata", func(t *testing.T) {
		rec := createTestRecording(t, 1)
		rec.Metadata.ProviderName = "openai"
		rec.Metadata.Model = "gpt-4-turbo"
		rec.Metadata.Custom = map[string]any{
			"custom_field": "custom_value",
		}

		p, err := NewProvider(rec, nil)
		require.NoError(t, err)

		metadata := p.GetMetadata()
		assert.Contains(t, metadata, "provider_info")
		assert.Contains(t, metadata, "session_id")
		assert.Contains(t, metadata, "custom_field")

		providerInfo := metadata["provider_info"].(map[string]interface{})
		assert.Equal(t, "openai", providerInfo["provider_id"])
		assert.Equal(t, "gpt-4-turbo", providerInfo["model"])
		assert.Equal(t, "test-session", metadata["session_id"])
		assert.Equal(t, "custom_value", metadata["custom_field"])
	})

	t.Run("config metadata takes precedence over recording metadata", func(t *testing.T) {
		rec := createTestRecording(t, 1)
		rec.Metadata.Custom = map[string]any{
			"priority_field": "from_recording",
		}

		cfg := &Config{
			Metadata: map[string]interface{}{
				"priority_field": "from_config",
			},
		}

		p, err := NewProvider(rec, cfg)
		require.NoError(t, err)

		metadata := p.GetMetadata()
		assert.Equal(t, "from_config", metadata["priority_field"])
	})

	t.Run("merges provider info when already exists in config", func(t *testing.T) {
		rec := createTestRecording(t, 1)
		rec.Metadata.ProviderName = "openai"
		rec.Metadata.Model = "gpt-4"

		cfg := &Config{
			Metadata: map[string]interface{}{
				"provider_info": map[string]interface{}{
					"existing_field": "existing_value",
				},
			},
		}

		p, err := NewProvider(rec, cfg)
		require.NoError(t, err)

		metadata := p.GetMetadata()
		providerInfo := metadata["provider_info"].(map[string]interface{})

		// Should have both existing field and new fields from recording
		assert.Equal(t, "existing_value", providerInfo["existing_field"])
		assert.Equal(t, "openai", providerInfo["provider_id"])
		assert.Equal(t, "gpt-4", providerInfo["model"])
	})
}

func TestProvider_MultimodalParts(t *testing.T) {
	t.Run("includes multimodal parts in response", func(t *testing.T) {
		baseTime := time.Now()
		textContent := "Here is an image:"
		imageURL := "https://example.com/image.jpg"

		// Create recording with multimodal content
		assistantMsgData, _ := json.Marshal(events.MessageCreatedData{
			Role:    "assistant",
			Content: textContent,
			Parts: []types.ContentPart{
				{
					Type: types.ContentTypeText,
					Text: &textContent,
				},
				{
					Type: types.ContentTypeImage,
					Media: &types.MediaContent{
						URL:      &imageURL,
						MIMEType: types.MIMETypeImageJPEG,
					},
				},
			},
		})

		rec := &recording.SessionRecording{
			Metadata: recording.Metadata{
				SessionID: "test-multimodal",
			},
			Events: []recording.RecordedEvent{
				{
					Sequence:  1,
					Type:      events.EventMessageCreated,
					Timestamp: baseTime,
					Offset:    0,
					SessionID: "test-multimodal",
					Data:      assistantMsgData,
				},
			},
		}

		p, err := NewProvider(rec, nil)
		require.NoError(t, err)

		// Make a prediction
		ctx := context.Background()
		resp, err := p.Predict(ctx, providers.PredictionRequest{
			Messages: []types.Message{
				{Role: "user", Content: "Show me an image"},
			},
		})

		require.NoError(t, err)
		assert.Equal(t, textContent, resp.Content)
		require.Len(t, resp.Parts, 2)

		// Verify text part
		assert.Equal(t, types.ContentTypeText, resp.Parts[0].Type)
		assert.NotNil(t, resp.Parts[0].Text)
		assert.Equal(t, textContent, *resp.Parts[0].Text)

		// Verify image part
		assert.Equal(t, types.ContentTypeImage, resp.Parts[1].Type)
		assert.NotNil(t, resp.Parts[1].Media)
		assert.Equal(t, imageURL, *resp.Parts[1].Media.URL)
		assert.Equal(t, types.MIMETypeImageJPEG, resp.Parts[1].Media.MIMEType)
	})
}

// A recorded Gemini 3 tool-call turn: its completion carries no cost, and its
// usage follows as provider.call.usage. The replayed turn costs both.
func TestProvider_CostIncludesLateUsage(t *testing.T) {
	base := time.Now()
	mk := func(seq int64, tp events.EventType, data any) recording.RecordedEvent {
		b, _ := json.Marshal(data)
		return recording.RecordedEvent{Sequence: seq, Type: tp, Timestamp: base, SessionID: "s", Data: b}
	}
	rec := &recording.SessionRecording{
		Metadata: recording.Metadata{SessionID: "s", StartTime: base, EndTime: base, Version: "1.0"},
		Events: []recording.RecordedEvent{
			mk(1, events.EventMessageCreated, events.MessageCreatedData{Role: "user", Content: "weather?"}),
			mk(2, events.EventMessageCreated, events.MessageCreatedData{Role: "assistant", Content: ""}),
			mk(3, events.EventProviderCallCompleted, events.ProviderCallCompletedData{CallID: "call-1"}),
			mk(4, events.EventProviderCallUsage, events.ProviderCallUsageData{CallID: "call-1",
				InputTokens: 661, OutputTokens: 12, Cost: 0.001245}),
			mk(5, events.EventProviderCallUsage, events.ProviderCallUsageData{CallID: "unknown", Cost: 9}),
		},
	}
	p, err := NewProvider(rec, nil)
	require.NoError(t, err)

	resp, err := p.Predict(context.Background(), providers.PredictionRequest{})
	require.NoError(t, err)
	require.NotNil(t, resp.CostInfo)
	assert.Equal(t, 661, resp.CostInfo.InputTokens)
	assert.Equal(t, 12, resp.CostInfo.OutputTokens)
	assert.InDelta(t, 0.001245, resp.CostInfo.TotalCost, 1e-12)
}

// A recorded duplex session: each call is recorded before its assistant
// message (the stage completes the call, then saves the message), and a
// Gemini 3 tool-call turn's usage arrives after both. Each replayed turn costs
// what its call did.
func TestProvider_DuplexOrderCallBeforeMessage(t *testing.T) {
	base := time.Now()
	mk := func(seq int64, tp events.EventType, data any) recording.RecordedEvent {
		b, _ := json.Marshal(data)
		return recording.RecordedEvent{Sequence: seq, Type: tp, Timestamp: base, SessionID: "s", Data: b}
	}
	rec := &recording.SessionRecording{
		Metadata: recording.Metadata{SessionID: "s", StartTime: base, EndTime: base, Version: "1.0"},
		Events: []recording.RecordedEvent{
			mk(1, events.EventMessageCreated, events.MessageCreatedData{Role: "user", Content: "weather?"}),
			mk(2, events.EventProviderCallCompleted, events.ProviderCallCompletedData{CallID: "call-1"}),
			mk(3, events.EventMessageCreated, events.MessageCreatedData{Role: "assistant", Content: ""}),
			mk(4, events.EventProviderCallUsage, events.ProviderCallUsageData{CallID: "call-1",
				InputTokens: 661, OutputTokens: 12, Cost: 0.001245}),
			mk(5, events.EventProviderCallCompleted, events.ProviderCallCompletedData{CallID: "call-2",
				InputTokens: 728, OutputTokens: 81, Cost: 0.002339}),
			mk(6, events.EventProviderCallUsage, events.ProviderCallUsageData{CallID: "call-2",
				InputTokens: 1, OutputTokens: 1, Cost: 0.000001}),
			mk(7, events.EventMessageCreated, events.MessageCreatedData{Role: "assistant", Content: "Hazy."}),
		},
	}
	p, err := NewProvider(rec, nil)
	require.NoError(t, err)

	first, err := p.Predict(context.Background(), providers.PredictionRequest{})
	require.NoError(t, err)
	require.NotNil(t, first.CostInfo)
	assert.Equal(t, 661, first.CostInfo.InputTokens)
	assert.InDelta(t, 0.001245, first.CostInfo.TotalCost, 1e-12)

	second, err := p.Predict(context.Background(), providers.PredictionRequest{})
	require.NoError(t, err)
	require.NotNil(t, second.CostInfo)
	assert.Equal(t, 729, second.CostInfo.InputTokens, "its usage arrived before its message")
	assert.InDelta(t, 0.00234, second.CostInfo.TotalCost, 1e-12)
}

// A recorded call with no message (cut short before any output) is reported
// on its own, not shifted onto the next message; so is a call still waiting
// for a message when the recording ends.
func TestProvider_CallsWithoutMessagesAreUnattached(t *testing.T) {
	base := time.Now()
	mk := func(seq int64, tp events.EventType, data any) recording.RecordedEvent {
		b, _ := json.Marshal(data)
		return recording.RecordedEvent{Sequence: seq, Type: tp, Timestamp: base, SessionID: "s", Data: b}
	}
	rec := &recording.SessionRecording{
		Metadata: recording.Metadata{SessionID: "s", StartTime: base, EndTime: base, Version: "1.0"},
		Events: []recording.RecordedEvent{
			mk(1, events.EventMessageCreated, events.MessageCreatedData{Role: "user", Content: "hi"}),
			mk(2, events.EventProviderCallCompleted, events.ProviderCallCompletedData{CallID: "cut",
				FinishReason: "interrupted", NoMessage: true, Cost: 0.001}),
			mk(3, events.EventProviderCallUsage, events.ProviderCallUsageData{CallID: "cut", Cost: 0.0005}),
			mk(4, events.EventProviderCallCompleted, events.ProviderCallCompletedData{CallID: "reply",
				InputTokens: 30, Cost: 0.002}),
			mk(5, events.EventMessageCreated, events.MessageCreatedData{Role: "assistant", Content: "Hello."}),
			mk(6, events.EventProviderCallCompleted, events.ProviderCallCompletedData{CallID: "closing",
				Cost: 0.004}),
		},
	}
	p, err := NewProvider(rec, nil)
	require.NoError(t, err)

	resp, err := p.Predict(context.Background(), providers.PredictionRequest{})
	require.NoError(t, err)
	require.NotNil(t, resp.CostInfo)
	assert.Equal(t, 30, resp.CostInfo.InputTokens, "the message takes its own call")
	assert.InDelta(t, 0.002, resp.CostInfo.TotalCost, 1e-12)

	unattached := p.UnattachedCalls()
	require.Len(t, unattached, 2)
	assert.Equal(t, "cut", unattached[0].CallID)
	assert.InDelta(t, 0.0015, unattached[0].Cost, 1e-12, "with its late usage")
	assert.Equal(t, "closing", unattached[1].CallID)
}

// In duplex order a message with no call before it (a blocked turn's reply)
// is costless and does not take the next call, which belongs to the message
// after it; usage naming no call is a session-level total.
func TestProvider_DuplexMessageWithoutCallIsCostless(t *testing.T) {
	base := time.Now()
	mk := func(seq int64, tp events.EventType, data any) recording.RecordedEvent {
		b, _ := json.Marshal(data)
		return recording.RecordedEvent{Sequence: seq, Type: tp, Timestamp: base, SessionID: "s", Data: b}
	}
	rec := &recording.SessionRecording{
		Metadata: recording.Metadata{SessionID: "s", StartTime: base, EndTime: base, Version: "1.0"},
		Events: []recording.RecordedEvent{
			mk(1, events.EventMessageCreated, events.MessageCreatedData{Role: "user", Content: "hi"}),
			mk(2, events.EventProviderCallCompleted, events.ProviderCallCompletedData{CallID: "first", Cost: 0.001, Realtime: true}),
			mk(3, events.EventMessageCreated, events.MessageCreatedData{Role: "assistant", Content: "Hello."}),
			mk(4, events.EventMessageCreated, events.MessageCreatedData{Role: "assistant", Content: "Not here."}),
			mk(5, events.EventProviderCallCompleted, events.ProviderCallCompletedData{CallID: "second", Cost: 0.002, Realtime: true}),
			mk(6, events.EventMessageCreated, events.MessageCreatedData{Role: "assistant", Content: "Bye."}),
			mk(7, events.EventProviderCallUsage, events.ProviderCallUsageData{Cost: 0.0004}),
			mk(8, events.EventProviderCallUsage, events.ProviderCallUsageData{Cost: 0.0001}),
		},
	}
	p, err := NewProvider(rec, nil)
	require.NoError(t, err)

	var costs []float64
	for i := 0; i < 3; i++ {
		resp, err := p.Predict(context.Background(), providers.PredictionRequest{})
		require.NoError(t, err)
		c := 0.0
		if resp.CostInfo != nil {
			c = resp.CostInfo.TotalCost
		}
		costs = append(costs, c)
	}
	assert.InDeltaSlice(t, []float64{0.001, 0, 0.002}, costs, 1e-12)
	unattached := p.UnattachedCalls()
	require.Len(t, unattached, 1)
	assert.Empty(t, unattached[0].CallID)
	assert.InDelta(t, 0.0005, unattached[0].Cost, 1e-12, "the session-level usage total")
}

// A realtime recording that starts with a resumed conversation's history:
// the earlier assistant messages come before any call, are costless, and do
// not take the calls recorded after them.
func TestProvider_RealtimeRecordingWithResumedHistory(t *testing.T) {
	base := time.Now()
	mk := func(seq int64, tp events.EventType, data any) recording.RecordedEvent {
		b, _ := json.Marshal(data)
		return recording.RecordedEvent{Sequence: seq, Type: tp, Timestamp: base, SessionID: "s", Data: b}
	}
	rec := &recording.SessionRecording{
		Metadata: recording.Metadata{SessionID: "s", StartTime: base, EndTime: base, Version: "1.0"},
		Events: []recording.RecordedEvent{
			mk(1, events.EventMessageCreated, events.MessageCreatedData{Role: "user", Content: "earlier"}),
			mk(2, events.EventMessageCreated, events.MessageCreatedData{Role: "assistant", Content: "Earlier reply."}),
			mk(3, events.EventMessageCreated, events.MessageCreatedData{Role: "user", Content: "now"}),
			mk(4, events.EventProviderCallCompleted, events.ProviderCallCompletedData{CallID: "now",
				Cost: 0.003, Realtime: true}),
			mk(5, events.EventMessageCreated, events.MessageCreatedData{Role: "assistant", Content: "Now reply."}),
		},
	}
	p, err := NewProvider(rec, nil)
	require.NoError(t, err)

	first, err := p.Predict(context.Background(), providers.PredictionRequest{})
	require.NoError(t, err)
	require.NotNil(t, first.CostInfo)
	assert.Zero(t, first.CostInfo.TotalCost, "the resumed reply took no call's cost")
	second, err := p.Predict(context.Background(), providers.PredictionRequest{})
	require.NoError(t, err)
	require.NotNil(t, second.CostInfo)
	assert.InDelta(t, 0.003, second.CostInfo.TotalCost, 1e-12)
	assert.Empty(t, p.UnattachedCalls())
}

// A judge's call in a recording is a check's, not a turn's: the turns keep their own cost,
// recorded before or after it.
func TestProvider_LeavesOutJudgeCalls(t *testing.T) {
	rec := createTestRecording(t, 2)
	judge, err := json.Marshal(events.ProviderCallCompletedData{Source: events.SourceJudge, CallID: "j", Cost: 9})
	require.NoError(t, err)
	call := recording.RecordedEvent{Type: events.EventProviderCallCompleted, SessionID: "test-session", Data: judge}
	evs := rec.Events
	rec.Events = append(append(append([]recording.RecordedEvent{call}, evs[:2]...), call), evs[2:]...)

	p, err := NewProvider(rec, nil)
	require.NoError(t, err)
	for range 2 {
		resp, err := p.Predict(context.Background(), providers.PredictionRequest{})
		require.NoError(t, err)
		require.NotNil(t, resp.CostInfo)
		assert.InDelta(t, 0.001, resp.CostInfo.TotalCost, 1e-9)
	}
	assert.Empty(t, p.unattached)
}
