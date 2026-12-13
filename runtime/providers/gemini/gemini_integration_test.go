package gemini

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPredict_Integration tests the Predict method with HTTP mocking
func TestPredict_Integration(t *testing.T) {
	tests := []struct {
		name           string
		messages       []types.Message
		system         string
		serverResponse geminiResponse
		serverStatus   int
		wantErr        bool
		errContains    string
	}{
		{
			name: "Successful predict request",
			messages: []types.Message{
				{Role: "user", Content: "Hello"},
			},
			system: "You are helpful",
			serverResponse: geminiResponse{
				Candidates: []geminiCandidate{
					{
						Content: geminiContent{
							Parts: []geminiPart{{Text: "Hi there!"}},
							Role:  "model",
						},
						FinishReason: "STOP",
					},
				},
				UsageMetadata: &geminiUsage{
					PromptTokenCount:     10,
					CandidatesTokenCount: 5,
					TotalTokenCount:      15,
				},
			},
			serverStatus: http.StatusOK,
			wantErr:      false,
		},
		{
			name: "API error response",
			messages: []types.Message{
				{Role: "user", Content: "Test"},
			},
			serverResponse: geminiResponse{},
			serverStatus:   http.StatusBadRequest,
			wantErr:        true,
			errContains:    "400",
		},
		{
			name: "Empty candidates",
			messages: []types.Message{
				{Role: "user", Content: "Test"},
			},
			serverResponse: geminiResponse{
				Candidates: []geminiCandidate{},
			},
			serverStatus: http.StatusOK,
			wantErr:      true,
			errContains:  "no candidates",
		},
		{
			name: "Safety blocked response",
			messages: []types.Message{
				{Role: "user", Content: "Test"},
			},
			serverResponse: geminiResponse{
				Candidates: []geminiCandidate{
					{
						Content:      geminiContent{Parts: []geminiPart{{Text: ""}}},
						FinishReason: "SAFETY",
					},
				},
			},
			serverStatus: http.StatusOK,
			wantErr:      true,
			errContains:  "safety filters",
		},
		{
			name: "Prompt blocked with feedback",
			messages: []types.Message{
				{Role: "user", Content: "Bad content"},
			},
			serverResponse: geminiResponse{
				Candidates: []geminiCandidate{},
				PromptFeedback: &geminiPromptFeedback{
					BlockReason: "SAFETY",
					SafetyRatings: []geminiSafetyRating{
						{Category: "HARM_CATEGORY_HARASSMENT", Probability: "HIGH"},
					},
				},
			},
			serverStatus: http.StatusOK,
			wantErr:      true,
			errContains:  "prompt blocked",
		},
		{
			name: "MAX_TOKENS finish reason",
			messages: []types.Message{
				{Role: "user", Content: "Test"},
			},
			serverResponse: geminiResponse{
				Candidates: []geminiCandidate{
					{
						Content:      geminiContent{Parts: []geminiPart{}},
						FinishReason: "MAX_TOKENS",
					},
				},
			},
			serverStatus: http.StatusOK,
			wantErr:      true,
			errContains:  "output-token limit",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create test server
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.serverStatus)
				json.NewEncoder(w).Encode(tt.serverResponse)
			}))
			defer server.Close()

			// Create provider
			provider := NewProvider(
				"test",
				"gemini-2.0-flash",
				server.URL,
				providers.ProviderDefaults{
					Temperature: 0.7,
					TopP:        0.9,
					MaxTokens:   1000,
				},
				false,
			)

			// Create request
			req := providers.PredictionRequest{
				Messages:    tt.messages,
				System:      tt.system,
				Temperature: 0.8,
			}

			// Execute
			resp, err := provider.Predict(context.Background(), req)

			// Validate
			if tt.wantErr {
				require.Error(t, err)
				if tt.errContains != "" {
					assert.Contains(t, err.Error(), tt.errContains)
				}
				return
			}

			require.NoError(t, err)
			assert.NotEmpty(t, resp.Content)
			assert.NotNil(t, resp.CostInfo)
			assert.Greater(t, resp.Latency, time.Duration(0))
		})
	}
}

// TestPredictStream_Integration tests the PredictStream method
func TestPredictStream_Integration(t *testing.T) {
	tests := []struct {
		name         string
		messages     []types.Message
		serverChunks []geminiResponse
		wantErr      bool
		errContains  string
	}{
		{
			name: "Successful streaming",
			messages: []types.Message{
				{Role: "user", Content: "Hello"},
			},
			serverChunks: []geminiResponse{
				{
					Candidates: []geminiCandidate{
						{
							Content: geminiContent{
								Parts: []geminiPart{{Text: "Hello"}},
							},
						},
					},
				},
				{
					Candidates: []geminiCandidate{
						{
							Content: geminiContent{
								Parts: []geminiPart{{Text: " there"}},
							},
						},
					},
				},
				{
					Candidates: []geminiCandidate{
						{
							Content: geminiContent{
								Parts: []geminiPart{{Text: "!"}},
							},
							FinishReason: "STOP",
						},
					},
					UsageMetadata: &geminiUsage{
						PromptTokenCount:     10,
						CandidatesTokenCount: 5,
					},
				},
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create test server
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(tt.serverChunks)
			}))
			defer server.Close()

			// Create provider
			provider := NewProvider(
				"test",
				"gemini-2.0-flash",
				server.URL,
				providers.ProviderDefaults{Temperature: 0.7},
				false,
			)

			// Create request
			req := providers.PredictionRequest{
				Messages: tt.messages,
			}

			// Execute
			streamChan, err := provider.PredictStream(context.Background(), req)

			if tt.wantErr {
				require.Error(t, err)
				if tt.errContains != "" {
					assert.Contains(t, err.Error(), tt.errContains)
				}
				return
			}

			require.NoError(t, err)
			require.NotNil(t, streamChan)

			// Collect chunks
			var chunks []providers.StreamChunk
			for chunk := range streamChan {
				chunks = append(chunks, chunk)
			}

			// Should have received multiple chunks
			assert.NotEmpty(t, chunks)

			// Last chunk should have finish reason
			lastChunk := chunks[len(chunks)-1]
			assert.NotNil(t, lastChunk.FinishReason)
			assert.Equal(t, types.FinishReasonStop, *lastChunk.FinishReason)
			assert.NotNil(t, lastChunk.CostInfo)
		})
	}
}

// TestHelperFunctions tests the extracted helper functions
func TestMakeGeminiHTTPRequest(t *testing.T) {
	tests := []struct {
		name         string
		serverStatus int
		serverBody   interface{}
		wantErr      bool
		errContains  string
	}{
		{
			name:         "Successful request",
			serverStatus: http.StatusOK,
			serverBody:   geminiResponse{Candidates: []geminiCandidate{{Content: geminiContent{Parts: []geminiPart{{Text: "ok"}}}}}},
			wantErr:      false,
		},
		{
			name:         "HTTP error",
			serverStatus: http.StatusInternalServerError,
			serverBody:   map[string]string{"error": "Internal error"},
			wantErr:      true,
			errContains:  "500",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.serverStatus)
				json.NewEncoder(w).Encode(tt.serverBody)
			}))
			defer server.Close()

			provider := NewProvider("test", "gemini-2.0-flash", server.URL, providers.ProviderDefaults{}, false)

			geminiReq := geminiRequest{
				Contents: contentMaps(t, []geminiContent{{Parts: []geminiPart{{Text: "test"}}}}),
				GenerationConfig: geminiGenConfig{
					Temperature:     genF32(0.7),
					TopP:            genF32(0.9),
					MaxOutputTokens: 1000,
				},
			}

			initialResp := providers.PredictionResponse{}
			start := time.Now()

			respBody, _, err := provider.makeGeminiHTTPRequest(context.Background(), geminiReq, initialResp, start)

			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.errContains)
				return
			}

			require.NoError(t, err)
			assert.NotEmpty(t, respBody)
		})
	}
}

// TestParseAndValidateGeminiResponse tests response parsing
func TestParseAndValidateGeminiResponse(t *testing.T) {
	tests := []struct {
		name        string
		respBody    string
		wantErr     bool
		errContains string
	}{
		{
			name:     "Valid response",
			respBody: `{"candidates":[{"content":{"parts":[{"text":"Hello"}],"role":"model"},"finishReason":"STOP"}]}`,
			wantErr:  false,
		},
		{
			name:        "Invalid JSON",
			respBody:    `{invalid json`,
			wantErr:     true,
			errContains: "unmarshal",
		},
		{
			name:        "Empty candidates",
			respBody:    `{"candidates":[]}`,
			wantErr:     true,
			errContains: "no candidates",
		},
		{
			name:        "Safety blocked",
			respBody:    `{"candidates":[{"content":{"parts":[{"text":""}]},"finishReason":"SAFETY"}]}`,
			wantErr:     true,
			errContains: "safety filters",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := NewProvider("test", "gemini-2.0-flash", "https://api.test", providers.ProviderDefaults{}, false)

			predictResp := providers.PredictionResponse{}
			start := time.Now()

			_, candidate, _, err := provider.parseAndValidateGeminiResponse([]byte(tt.respBody), predictResp, start)

			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.errContains)
				return
			}

			require.NoError(t, err)
			assert.NotEmpty(t, candidate.Content.Parts)
		})
	}
}

// TestHandleNoCandidatesError tests error handling for blocked prompts
func TestHandleNoCandidatesError(t *testing.T) {
	provider := NewProvider("test", "gemini-2.0-flash", "https://api.test", providers.ProviderDefaults{}, false)

	tests := []struct {
		name        string
		response    geminiResponse
		errContains string
	}{
		{
			name: "Prompt blocked with safety ratings",
			response: geminiResponse{
				PromptFeedback: &geminiPromptFeedback{
					BlockReason: "SAFETY",
					SafetyRatings: []geminiSafetyRating{
						{Category: "HARM_CATEGORY_HARASSMENT", Probability: "HIGH"},
					},
				},
			},
			errContains: "prompt blocked: SAFETY",
		},
		{
			name: "No explicit block reason",
			response: geminiResponse{
				UsageMetadata: &geminiUsage{
					PromptTokenCount: 100,
				},
			},
			errContains: "used 100 prompt tokens",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			predictResp := providers.PredictionResponse{}
			start := time.Now()

			_, err := provider.handleNoCandidatesError(tt.response, predictResp, []byte("{}"), start)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.errContains)
		})
	}
}

// TestHandleGeminiFinishReason tests finish reason error handling
func TestHandleGeminiFinishReason(t *testing.T) {
	provider := NewProvider("test", "gemini-2.0-flash", "https://api.test", providers.ProviderDefaults{}, false)

	tests := []struct {
		name         string
		finishReason string
		errContains  string
	}{
		{
			name:         "MAX_TOKENS",
			finishReason: "MAX_TOKENS",
			errContains:  "output-token limit",
		},
		{
			name:         "SAFETY",
			finishReason: "SAFETY",
			errContains:  "safety filters",
		},
		{
			name:         "RECITATION",
			finishReason: "RECITATION",
			errContains:  "recitation",
		},
		{
			name:         "Unknown reason",
			finishReason: "UNKNOWN",
			errContains:  "UNKNOWN",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			predictResp := providers.PredictionResponse{}
			start := time.Now()

			_, err := provider.handleGeminiFinishReason(tt.finishReason, predictResp, []byte("{}"), start)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.errContains)
		})
	}
}

// TestProcessGeminiStreamChunk tests stream chunk processing. Regression
// coverage for finding I: TokenCount on the emitted StreamChunk must come
// only from real usageMetadata (the finish-chunk case), never from a
// per-part-incremented approximation (the old totalTokens fabrication) —
// interim chunks emit TokenCount 0.
func TestProcessGeminiStreamChunk(t *testing.T) {
	provider := NewProvider("test", "gemini-2.0-flash", "https://api.test", providers.ProviderDefaults{}, false)

	tests := []struct {
		name           string
		chunk          geminiResponse
		accumulated    string
		wantFinished   bool
		wantContent    string
		wantEmit       bool
		wantTokenCount int
	}{
		{
			name: "Regular chunk with text",
			chunk: geminiResponse{
				Candidates: []geminiCandidate{
					{
						Content: geminiContent{
							Parts: []geminiPart{{Text: "Hello"}},
						},
					},
				},
			},
			accumulated:    "Previous ",
			wantFinished:   false,
			wantContent:    "Previous Hello",
			wantEmit:       true,
			wantTokenCount: 0,
		},
		{
			name: "Finish chunk with usage",
			chunk: geminiResponse{
				Candidates: []geminiCandidate{
					{
						Content: geminiContent{
							Parts: []geminiPart{{Text: "!"}},
						},
						FinishReason: "STOP",
					},
				},
				UsageMetadata: &geminiUsage{
					PromptTokenCount:     10,
					CandidatesTokenCount: 5,
				},
			},
			accumulated:    "Hello",
			wantFinished:   true,
			wantContent:    "Hello!",
			wantEmit:       true,
			wantTokenCount: 5, // real usageMetadata.CandidatesTokenCount
		},
		{
			name: "Empty chunk",
			chunk: geminiResponse{
				Candidates: []geminiCandidate{},
			},
			accumulated:  "Hello",
			wantFinished: false,
			wantContent:  "Hello",
			wantEmit:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			outChan := make(chan providers.StreamChunk, 10)
			defer close(outChan)

			var sb strings.Builder
			sb.WriteString(tt.accumulated)
			_, finished := provider.processGeminiStreamChunk(tt.chunk, &sb, nil, outChan)

			assert.Equal(t, tt.wantContent, sb.String())
			assert.Equal(t, tt.wantFinished, finished)

			// A finish-chunk that also carries a text part emits two
			// StreamChunks: the interim text delta first, then the terminal
			// chunk with the real TokenCount. Drain all of them and check the
			// last (the terminal one when finished, the only one otherwise).
			var emitted []providers.StreamChunk
		drain:
			for {
				select {
				case sc := <-outChan:
					emitted = append(emitted, sc)
				default:
					break drain
				}
			}

			if !tt.wantEmit {
				if len(emitted) != 0 {
					t.Fatalf("did not expect a chunk to be emitted, got %+v", emitted)
				}
				return
			}
			if len(emitted) == 0 {
				t.Fatal("expected a chunk to be emitted")
			}
			assert.Equal(t, tt.wantTokenCount, emitted[len(emitted)-1].TokenCount)
		})
	}
}
