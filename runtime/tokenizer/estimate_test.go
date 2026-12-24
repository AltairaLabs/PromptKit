package tokenizer

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// estimateSamples are texts with the characters per token that Claude Haiku 5.5,
// GPT-6 Luna and Gemini 3 Flash counted for them.
func estimateSamples(t *testing.T) map[string]struct {
	text          string
	charsPerToken [3]float64
} {
	t.Helper()
	type row struct {
		ID     int      `json:"id"`
		Name   string   `json:"name"`
		Status string   `json:"status"`
		Total  float64  `json:"total"`
		Tags   []string `json:"tags"`
	}
	var rows []row
	var logs strings.Builder
	for i := range 200 {
		rows = append(rows, row{1000 + i, fmt.Sprintf("Customer %d", i), "open", float64(i) * 13.5, []string{"new", "eu"}})
		fmt.Fprintf(&logs, "2026-12-24T14:%02d:52Z level=INFO msg=\"request done\" path=/v1/items/%d status=200 ms=%d\n",
			i%60, i*7919%9999, i*104729%900)
	}
	compact, err := json.Marshal(rows)
	require.NoError(t, err)
	indented, err := json.MarshalIndent(rows, "", "  ")
	require.NoError(t, err)
	return map[string]struct {
		text          string
		charsPerToken [3]float64
	}{
		"compact JSON":  {string(compact), [3]float64{2.07, 2.93, 2.54}},
		"indented JSON": {string(indented), [3]float64{2.05, 2.64, 2.04}},
		"logs":          {logs.String(), [3]float64{1.97, 2.47, 1.78}},
		"prose": {strings.Repeat("The museum opened its new wing last spring, and visitors have been arriving in steady "+
			"numbers ever since. Local shops say the extra trade has helped them through a slow winter, although parking "+
			"remains difficult at weekends. ", 40), [3]float64{3.40, 5.46, 5.48}},
		"Chinese": {strings.Repeat("今天的会议讨论了新产品的发布计划，大家一致认为需要更多的测试时间。", 60), [3]float64{0.97, 1.64, 1.94}},
	}
}

// The estimate decides when a conversation is compacted, so it has to be near what a
// provider counts whether or not the text has spaces between its words.
func TestEstimate_NearProviderCounts(t *testing.T) {
	for name, s := range estimateSamples(t) {
		for i, provider := range []string{"claude", "openai", "gemini"} {
			real := float64(len([]rune(s.text))) / s.charsPerToken[i]
			for how, got := range map[string]int{
				"CountTokens":             CountTokens(s.text),
				"CountTokensContentAware": DefaultTokenCounter.CountTokensContentAware(s.text),
				"CountMessageTokens":      CountMessageTokensDefault([]types.Message{{Role: "user", Content: s.text}}),
			} {
				share := float64(got) / real
				assert.True(t, share > 0.55 && share < 1.55, "%s of %s is %.0f%% of what %s counts", how, name, 100*share, provider)
			}
		}
	}
}

// A ratio the caller measured is used as it is: tokens per word, and nothing else.
func TestEstimate_CallersRatio(t *testing.T) {
	text := `{"id":1000,"name":"Customer"} next`
	assert.Equal(t, 6, NewHeuristicTokenCounterWithRatio(3).CountTokens(text))
	c := NewHeuristicTokenCounter(ModelFamilyClaude)
	assert.Greater(t, c.CountTokens(text), 6)
	c.SetRatio(3)
	assert.Equal(t, 6, c.CountTokens(text))
	assert.Equal(t, 6, c.CountMultiple([]string{text}))
}
