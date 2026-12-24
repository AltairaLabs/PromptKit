package claude

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Streaming finish reason constants
const (
	finishReasonStop = "stop"
)

// PredictStream runs predictStreamOnce, retrying without any sampling
// parameter the API rejects for this model, and with the other thinking type
// if the model rejects the one sent.
func (p *Provider) PredictStream(
	ctx context.Context, req providers.PredictionRequest,
) (<-chan providers.StreamChunk, error) {
	var ch <-chan providers.StreamChunk
	err := p.withThinkingFallback(func() (err error) {
		ch, err = providers.RetryCall(&p.BaseProvider, req,
			func(r providers.PredictionRequest) (<-chan providers.StreamChunk, error) {
				return p.predictStreamOnce(ctx, r)
			})
		return err
	})
	return ch, err
}

// predictStreamOnce performs a streaming prediction request to Claude.
// On Bedrock, falls back to non-streaming Predict since Bedrock uses
// binary event-stream encoding that requires AWS-specific parsing.
func (p *Provider) predictStreamOnce(
	ctx context.Context, req providers.PredictionRequest,
) (<-chan providers.StreamChunk, error) {
	// Enrich context with provider and model info for logging
	ctx = p.LoggingContext(ctx, p.model)

	// Build the canonical request via the shared base builder, then layer on the
	// streaming deltas. PredictStream is the no-tools path; the tool paths
	// honor output_config too, since structured outputs and tool use do not
	// conflict (#1848).
	messages, err := p.convertPlainMessages(ctx, req.Messages)
	if err != nil {
		return nil, err
	}
	claudeReq := p.buildBaseRequest(req, messages)
	claudeReq.OutputConfig = outputConfigFor(req.ResponseFormat)
	claudeReq.Stream = true

	// Bedrock: binary event-stream, wired through the same RunStreamingRequest
	// path as the direct API so Bedrock gets retry, budget, semaphore, and
	// metrics for free.
	if p.isBedrock() {
		return p.streamPartnerRequest(ctx, &claudeReq, "application/vnd.amazon.eventstream",
			providers.BedrockEventStreamFrameDetector{},
			func(r io.Reader) providers.StreamScanner { return providers.NewBedrockEventScanner(r) })
	}

	// Vertex: SSE via :streamRawPredict. Body uses the partner shape (no
	// model, no stream flag, anthropic_version=vertex-2023-10-16); auth via
	// GCP credential Bearer token; no anthropic-version header (in body).
	if p.isVertex() {
		return p.streamPartnerRequest(ctx, &claudeReq, "text/event-stream", nil,
			func(r io.Reader) providers.StreamScanner { return providers.NewSSEScanner(r) })
	}

	// Direct Anthropic API path. Azure shares this path because its body
	// format is identical (model in body, stream:true) — only the URL
	// differs (handled by messagesStreamURL) and the anthropic-version
	// header must be skipped (Azure pins the contract via the api-version
	// query parameter on the URL).
	reqBody, err := json.Marshal(claudeReq)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	// Each retry re-constructs the HTTP request with fresh headers
	// (auth tokens may have rotated between attempts) and a fresh body
	// reader. The request factory is called once per attempt by the
	// retry driver.
	url := p.messagesStreamURL()
	requestFn := func(ctx context.Context) (*http.Request, error) {
		httpReq, reqErr := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(reqBody))
		if reqErr != nil {
			return nil, fmt.Errorf("failed to create request: %w", reqErr)
		}
		httpReq.Header.Set(contentTypeHeader, applicationJSON)
		if !p.isAzure() {
			httpReq.Header.Set(anthropicVersionKey, anthropicVersionValue)
		}
		httpReq.Header.Set("Accept", "text/event-stream")
		if authErr := p.AuthorizeRequest(ctx, httpReq); authErr != nil {
			return nil, fmt.Errorf("failed to apply authentication: %w", authErr)
		}
		if hdrErr := p.ApplyCustomHeaders(httpReq); hdrErr != nil {
			return nil, hdrErr
		}
		return httpReq, nil
	}

	return p.RunStreamingRequest(ctx, &providers.StreamRetryRequest{
		Policy:       p.StreamRetryPolicy(),
		Budget:       p.StreamRetryBudget(),
		ProviderName: p.ID(),
		Host:         providers.HostFromURL(url),
		IdleTimeout:  p.StreamIdleTimeout(),
		RequestFn:    requestFn,
		Client:       p.GetStreamingHTTPClient(),
	}, func(ctx context.Context, body io.ReadCloser, outChan chan<- providers.StreamChunk) {
		idleBody := providers.NewIdleTimeoutReader(body, p.StreamIdleTimeout())
		scanner := providers.NewSSEScanner(idleBody)
		p.streamResponse(ctx, idleBody, scanner, outChan)
	})
}

// processClaudeContentDeltaInternal handles content_block_delta events with pre-parsed delta
func (p *Provider) processClaudeContentDeltaInternal(
	delta *struct {
		Type string `json:"type"`
		Text string `json:"text"`
	},
	sb *strings.Builder,
	totalTokens int,
	outChan chan<- providers.StreamChunk,
) int {
	if delta == nil || delta.Type != textDeltaType {
		return totalTokens
	}

	sb.WriteString(delta.Text)
	totalTokens++

	outChan <- providers.StreamChunk{
		Content:     sb.String(),
		Delta:       delta.Text,
		TokenCount:  totalTokens,
		DeltaTokens: 1,
	}

	return totalTokens
}

// processClaudeContentDelta handles content_block_delta events from Claude stream
// Used by integration tests to validate streaming behavior
//
//nolint:unused // Used by integration tests in claude_integration_test.go
func (p *Provider) processClaudeContentDelta(
	event struct {
		Type  string `json:"type"`
		Delta *struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"delta,omitempty"`
		Message *struct {
			StopReason string       `json:"stop_reason"`
			Usage      *claudeUsage `json:"usage,omitempty"`
		} `json:"message,omitempty"`
	},
	sb *strings.Builder,
	totalTokens int,
	outChan chan<- providers.StreamChunk,
) int {
	if event.Delta == nil || event.Delta.Type != textDeltaType {
		return totalTokens
	}

	delta := event.Delta.Text
	sb.WriteString(delta)
	totalTokens++ // Approximate

	outChan <- providers.StreamChunk{
		Content:     sb.String(),
		Delta:       delta,
		TokenCount:  totalTokens,
		DeltaTokens: 1,
	}

	return totalTokens
}

// processClaudeMessageStop handles message_stop events from Claude stream
// Used by integration tests to validate streaming behavior
//
//nolint:unused // Used by integration tests in claude_integration_test.go
func (p *Provider) processClaudeMessageStop(
	event struct {
		Type  string `json:"type"`
		Delta *struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"delta,omitempty"`
		Message *struct {
			StopReason string       `json:"stop_reason"`
			Usage      *claudeUsage `json:"usage,omitempty"`
		} `json:"message,omitempty"`
	},
	accumulated string,
	totalTokens int,
	outChan chan<- providers.StreamChunk,
) {
	finishReason := finishReasonStop
	finalChunk := providers.StreamChunk{
		Content:      accumulated,
		TokenCount:   totalTokens,
		FinishReason: &finishReason,
	}

	if event.Message != nil {
		if event.Message.StopReason != "" {
			finishReason = normalizeFinishReason(event.Message.StopReason)
			finalChunk.FinishReason = &finishReason
		}

		// Extract cost from usage if available. event.Message.Usage already
		// carries CacheCreationInputTokens (cache WRITE), so route it through
		// costFromUsage directly rather than the CalculateCost wrapper (which
		// only accepts cache reads).
		if event.Message.Usage != nil {
			costBreakdown := p.costFromUsage(*event.Message.Usage)
			finalChunk.CostInfo = &costBreakdown
		}
	}

	outChan <- finalChunk
}

// streamEventError is the SSE event type Anthropic sends when a stream fails.
const streamEventError = "error"

// finishReasonError is the finish reason on a stream that ended in an error.
const finishReasonError = "error"

// ErrClaudeStreamError marks a failure Anthropic reported mid-stream through
// an error event. The wrapping error carries the error type and message.
var ErrClaudeStreamError = errors.New("claude stream error")

// parseClaudeStreamError turns an Anthropic stream error event into an error
// that names the server's error type and message.
func parseClaudeStreamError(data []byte) error {
	var ev struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &ev); err != nil || ev.Error.Type == "" {
		return fmt.Errorf("%w: %s", ErrClaudeStreamError, data)
	}
	return fmt.Errorf("%w (%s): %s", ErrClaudeStreamError, ev.Error.Type, ev.Error.Message)
}

// streamPartnerRequest streams claudeReq to a partner platform (Bedrock or
// Vertex) in its body shape, accepting accept and reading the response with
// newScanner. A nil detector uses the driver's default.
func (p *Provider) streamPartnerRequest(
	ctx context.Context, claudeReq *claudeRequest, accept string,
	detector providers.FrameDetector, newScanner func(io.Reader) providers.StreamScanner,
) (<-chan providers.StreamChunk, error) {
	reqBody, err := p.marshalPartnerRequest(claudeReq)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}
	url := p.messagesStreamURL()
	requestFn := func(ctx context.Context) (*http.Request, error) {
		httpReq, reqErr := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(reqBody))
		if reqErr != nil {
			return nil, fmt.Errorf("failed to create request: %w", reqErr)
		}
		httpReq.Header.Set(contentTypeHeader, applicationJSON)
		httpReq.Header.Set("Accept", accept)
		if authErr := p.AuthorizeRequest(ctx, httpReq); authErr != nil {
			return nil, fmt.Errorf("failed to apply authentication: %w", authErr)
		}
		if hdrErr := p.ApplyCustomHeaders(httpReq); hdrErr != nil {
			return nil, hdrErr
		}
		return httpReq, nil
	}
	return p.RunStreamingRequest(ctx, &providers.StreamRetryRequest{
		Policy:        p.StreamRetryPolicy(),
		Budget:        p.StreamRetryBudget(),
		ProviderName:  p.ID(),
		Host:          providers.HostFromURL(url),
		IdleTimeout:   p.StreamIdleTimeout(),
		RequestFn:     requestFn,
		Client:        p.GetStreamingHTTPClient(),
		FrameDetector: detector,
	}, func(ctx context.Context, body io.ReadCloser, outChan chan<- providers.StreamChunk) {
		idleBody := providers.NewIdleTimeoutReader(body, p.StreamIdleTimeout())
		p.streamResponse(ctx, idleBody, newScanner(idleBody), outChan)
	})
}

// streamResponse is streamBoundResponse for a request whose thinking is never
// sent back.
func (p *Provider) streamResponse(
	ctx context.Context, body io.ReadCloser, scanner providers.StreamScanner, outChan chan<- providers.StreamChunk,
) {
	p.streamBoundResponse(ctx, body, scanner, outChan, "")
}

// streamBoundResponse reads a stream from Claude and sends chunks. prefix is the
// request's requestPrefix, recorded on the thinking it returns.
// The scanner parameter abstracts the underlying transport format (SSE or binary event-stream).
//
//nolint:gocognit // complexity is inherent in event handling
func (p *Provider) streamBoundResponse(
	ctx context.Context, body io.ReadCloser, scanner providers.StreamScanner, outChan chan<- providers.StreamChunk,
	prefix string,
) {
	defer close(outChan)

	defer body.Close()

	// Close the response body when context is canceled to unblock scanner.Scan()
	go func() {
		<-ctx.Done()
		_ = body.Close()
	}()
	var sb strings.Builder
	totalTokens := 0

	// Track usage from message_start and message_delta events
	var inputTokens, outputTokens, cachedTokens, cacheWriteTokens int
	var cacheCreation *claudeCacheCreation
	var stopReason string

	// Track tool calls from content_block_start and content_block_delta events
	var accumulatedToolCalls []types.MessageToolCall
	var currentToolCallIndex = -1
	var currentToolCallJSON strings.Builder

	var searches searchStream
	searched := false // thinking after a search is not sent back: serverToolUse

	for scanner.Scan() {
		select {
		case <-ctx.Done():
			outChan <- providers.StreamChunk{
				Content:      sb.String(),
				ToolCalls:    accumulatedToolCalls,
				Error:        ctx.Err(),
				FinishReason: providers.StringPtr("canceled"),
			}
			return
		default:
		}

		data := scanner.Data()

		// Parse the event to determine its type
		var baseEvent struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(data), &baseEvent); err != nil {
			continue // Skip malformed chunks
		}

		switch baseEvent.Type {
		case "message_start":
			// message_start contains input tokens
			var startEvent struct {
				Message *struct {
					Usage *claudeUsage `json:"usage,omitempty"`
				} `json:"message,omitempty"`
			}
			if err := json.Unmarshal([]byte(data), &startEvent); err == nil {
				if startEvent.Message != nil && startEvent.Message.Usage != nil {
					inputTokens = startEvent.Message.Usage.InputTokens
					cachedTokens = startEvent.Message.Usage.CacheReadInputTokens
					cacheWriteTokens = startEvent.Message.Usage.CacheCreationInputTokens
					cacheCreation = startEvent.Message.Usage.CacheCreation
				}
			}

		case "content_block_start":
			// content_block_start can indicate a new tool_use block
			var blockStartEvent struct {
				Index        int `json:"index"`
				ContentBlock *struct {
					Type string `json:"type"`
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"content_block,omitempty"`
			}
			if err := json.Unmarshal([]byte(data), &blockStartEvent); err == nil {
				searched = searches.start(data) || searched
				if blockStartEvent.ContentBlock != nil && blockStartEvent.ContentBlock.Type == contentTypeToolUse {
					// Start a new tool call
					currentToolCallIndex = len(accumulatedToolCalls)
					currentToolCallJSON.Reset()
					accumulatedToolCalls = append(accumulatedToolCalls, types.MessageToolCall{
						ID:   blockStartEvent.ContentBlock.ID,
						Name: blockStartEvent.ContentBlock.Name,
						Args: json.RawMessage("{}"),
					})
				}
			}

		case "content_block_delta":
			var deltaEvent struct {
				Index int `json:"index"`
				Delta *struct {
					Type        string `json:"type"`
					Text        string `json:"text"`
					PartialJSON string `json:"partial_json"`
					Thinking    string `json:"thinking"`
					Signature   string `json:"signature"`
				} `json:"delta,omitempty"`
			}
			if err := json.Unmarshal([]byte(data), &deltaEvent); err == nil {
				if deltaEvent.Delta != nil {
					switch deltaEvent.Delta.Type {
					case "thinking_delta":
						// Extended-thinking text streams on Reasoning, never content.
						if deltaEvent.Delta.Thinking != "" && !searched {
							outChan <- providers.StreamChunk{Reasoning: deltaEvent.Delta.Thinking}
						}
					case "signature_delta":
						// Opaque round-trip token for the thinking block; never displayed.
						if deltaEvent.Delta.Signature != "" && !searched {
							outChan <- providers.StreamChunk{OpaqueReasoning: []types.OpaqueReasoning{{
								Provider: providerClaude, Kind: thinkingSignatureKind, Data: deltaEvent.Delta.Signature,
								Ref: prefix,
							}}}
						}
					case textDeltaType:
						// Handle text delta - create a compatible struct for processClaudeContentDeltaInternal
						textDelta := &struct {
							Type string `json:"type"`
							Text string `json:"text"`
						}{
							Type: deltaEvent.Delta.Type,
							Text: deltaEvent.Delta.Text,
						}
						totalTokens = p.processClaudeContentDeltaInternal(textDelta, &sb, totalTokens, outChan)
					case "input_json_delta":
						searches.delta(deltaEvent.Delta.PartialJSON)
						// Handle tool call input JSON delta
						if currentToolCallIndex >= 0 && currentToolCallIndex < len(accumulatedToolCalls) {
							currentToolCallJSON.WriteString(deltaEvent.Delta.PartialJSON)
							// Update the tool call args with accumulated JSON. A call
							// without arguments has only an empty delta, and keeps
							// its {}.
							if currentToolCallJSON.Len() > 0 {
								accumulatedToolCalls[currentToolCallIndex].Args = json.RawMessage(currentToolCallJSON.String())
							}
							// Emit chunk with updated tool calls
							outChan <- providers.StreamChunk{
								Content:    sb.String(),
								ToolCalls:  accumulatedToolCalls,
								TokenCount: totalTokens,
							}
						}
					}
				}
			}

		case "content_block_stop":
			searches.stop()
			// Reset current tool call tracking when block ends
			currentToolCallIndex = -1
			currentToolCallJSON.Reset()

		case "message_delta":
			// message_delta contains output tokens and stop reason
			var messageDeltaEvent struct {
				Delta *struct {
					StopReason string `json:"stop_reason,omitempty"`
				} `json:"delta,omitempty"`
				Usage *claudeUsage `json:"usage,omitempty"`
			}
			if err := json.Unmarshal([]byte(data), &messageDeltaEvent); err == nil {
				if messageDeltaEvent.Delta != nil && messageDeltaEvent.Delta.StopReason != "" {
					stopReason = messageDeltaEvent.Delta.StopReason
				}
				if messageDeltaEvent.Usage != nil {
					outputTokens = messageDeltaEvent.Usage.OutputTokens
					// A tool search has the model read its input again, which
					// only this later count includes.
					inputTokens = max(inputTokens, messageDeltaEvent.Usage.InputTokens)
					cachedTokens = max(cachedTokens, messageDeltaEvent.Usage.CacheReadInputTokens)
					cacheWriteTokens = max(cacheWriteTokens, messageDeltaEvent.Usage.CacheCreationInputTokens)
					cacheCreation = cmp.Or(messageDeltaEvent.Usage.CacheCreation, cacheCreation)
				}
			}

		case "message_stop":
			// Send final chunk with accumulated usage
			finishReason := normalizeFinishReason(stopReason)
			if finishReason == "" {
				finishReason = finishReasonStop
			}
			finalChunk := providers.StreamChunk{
				Content:      sb.String(),
				ToolCalls:    accumulatedToolCalls,
				TokenCount:   totalTokens,
				FinishReason: &finishReason,
				ToolSearch:   encodeSearches(searches.blocks),
			}
			if stopReason == stopReasonPause && len(searches.blocks) > 0 {
				finalChunk.Error = errSearchPaused
				finalChunk.FinishReason = providers.StringPtr(finishReasonError)
			}

			// Calculate cost from accumulated usage, including cache writes
			// (cache_creation_input_tokens from message_start) alongside the
			// cache-read/input/output counts tracked across the stream.
			if inputTokens > 0 || outputTokens > 0 {
				costBreakdown := p.costFromUsage(claudeUsage{
					InputTokens: inputTokens, OutputTokens: outputTokens,
					CacheReadInputTokens: cachedTokens, CacheCreationInputTokens: cacheWriteTokens, CacheCreation: cacheCreation,
				})
				finalChunk.CostInfo = &costBreakdown
			}

			outChan <- finalChunk
			return

		case streamEventError:
			// Anthropic reports a failure after the 200 (overloaded_error,
			// api_error) as an error event, then ends the stream. Surface the
			// server's reason, with what was produced before it.
			outChan <- providers.StreamChunk{
				Content:      sb.String(),
				ToolCalls:    accumulatedToolCalls,
				Error:        parseClaudeStreamError([]byte(data)),
				FinishReason: providers.StringPtr(finishReasonError),
			}
			return
		}
	}

	// The loop only returns on message_stop, so reaching here means the stream
	// never completed: a cancellation (the body closed by the goroutine above),
	// a read error, or a clean EOF from a server that dropped the stream.
	err := scanner.Err()
	finishReason := finishReasonError
	switch {
	case ctx.Err() != nil:
		err = ctx.Err()
		finishReason = "canceled"
	case err == nil:
		err = fmt.Errorf("claude stream ended before message_stop: %w", io.ErrUnexpectedEOF)
	}
	outChan <- providers.StreamChunk{
		Content:      sb.String(),
		ToolCalls:    accumulatedToolCalls,
		Error:        err,
		FinishReason: providers.StringPtr(finishReason),
	}
}
