package tts

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"github.com/AltairaLabs/PromptKit/runtime/v2/audio"
)

// wsDialHeader builds the websocket handshake headers: the API key plus any
// custom headers, which may not replace the key.
func (s *CartesiaService) wsDialHeader() (http.Header, error) {
	header := http.Header{}
	if s.APIKey != "" {
		header.Set(cartesiaAPIKeyHeader, s.APIKey)
	}
	for k, v := range s.wsHeaders {
		if header.Get(k) != "" {
			return nil, fmt.Errorf("custom header %q collides with built-in header set by provider", k)
		}
		header.Set(k, v)
	}
	return header, nil
}

// streamURL is where SynthesizeStream connects: the configured WebSocket URL,
// else the endpoint under BaseURL, so streaming and Synthesize use one server.
func (s *CartesiaService) streamURL() (string, error) {
	if s.wsURL != "" {
		return s.wsURL, nil
	}
	u, err := url.Parse(s.BaseURL)
	if err != nil {
		return "", err
	}
	u.Scheme = "ws" + strings.TrimPrefix(u.Scheme, "http")
	return u.JoinPath(cartesiaWSPath).String(), nil
}

// SynthesizeStream converts text to audio with streaming output via WebSocket.
// Audio chunks arrive on the returned channel as they are generated.
func (s *CartesiaService) SynthesizeStream(
	ctx context.Context, text string, config SynthesisConfig,
) (<-chan audio.Chunk, error) {
	if text == "" {
		return nil, ErrEmptyText
	}

	// Use config voice or default
	voice := config.Voice
	if voice == "" {
		voice = cartesiaDefaultVoice
	}

	// Use config model or service default
	model := config.Model
	if model == "" {
		model = s.Model
	}

	// Connect to WebSocket.
	//
	// The key travels in the X-API-Key header, not a ?api_key= query parameter.
	// A credential in a URL ends up inside *url.Error on any dial failure, and
	// that error is wrapped into a SynthesisError and logged. This endpoint
	// accepts the header, with the version left in the query where it is harmless.
	endpoint, err := s.streamURL()
	if err != nil {
		return nil, NewSynthesisError("cartesia", "", "invalid base URL", err, false)
	}
	wsURL := fmt.Sprintf("%s?cartesia_version=%s", endpoint, cartesiaAPIVersion)

	header, err := s.wsDialHeader()
	if err != nil {
		return nil, NewSynthesisError("cartesia", "", "invalid custom header", err, false)
	}

	dialer := websocket.DefaultDialer
	conn, resp, err := dialer.DialContext(ctx, wsURL, header)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return nil, NewSynthesisError("cartesia", "", "websocket connection failed", err, true)
	}

	outputFormat := s.mapFormat(config.Format)

	// Send synthesis request
	reqBody := map[string]interface{}{
		"model_id":   model,
		"transcript": text,
		"voice": map[string]string{
			"mode": "id",
			"id":   voice,
		},
		"output_format": outputFormat,
		"context_id":    fmt.Sprintf("ctx_%d", time.Now().UnixNano()),
	}

	if err := conn.WriteJSON(reqBody); err != nil {
		_ = conn.Close()
		return nil, NewSynthesisError("cartesia", "", "failed to send request", err, true)
	}

	// Create output channel
	chunks := make(chan audio.Chunk, streamChannelBuffer)

	// Start goroutine to read responses
	go s.readStreamResponses(ctx, conn, chunks, voice)

	return chunks, nil
}

// wsReadErrorChunk maps a WebSocket read failure to the error chunk to emit,
// or nil when nothing should be reported: a canceled context means the close
// goroutine killed the connection, and a normal closure is not an error.
func wsReadErrorChunk(ctx context.Context, err error) *audio.Chunk {
	if ctx.Err() != nil {
		return nil
	}
	if !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
		return &audio.Chunk{Error: NewSynthesisError(
			providerCartesia, "", "websocket read failed", err, true,
		)}
	}
	return nil
}

// readStreamResponses reads audio chunks from the WebSocket connection.
// Closes the connection when the context is canceled so ReadJSON
// unblocks immediately instead of hanging indefinitely on a stale
// connection. Sets a read deadline on each iteration so a silent
// server doesn't block forever.
func (s *CartesiaService) readStreamResponses(
	ctx context.Context, conn *websocket.Conn, chunks chan<- audio.Chunk, voice string,
) {
	defer close(chunks)
	defer conn.Close()

	// Close the WebSocket when the context is canceled so ReadJSON
	// unblocks immediately. Without this, a stale connection holds
	// the goroutine forever.
	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()

	const readTimeout = 30 * time.Second
	index := 0

	for {
		if ctx.Err() != nil {
			chunks <- audio.Chunk{Error: ctx.Err()}
			return
		}

		// Set a read deadline so a silent server doesn't block forever.
		_ = conn.SetReadDeadline(time.Now().Add(readTimeout))

		var resp cartesiaWSResponse
		if err := conn.ReadJSON(&resp); err != nil {
			if errChunk := wsReadErrorChunk(ctx, err); errChunk != nil {
				chunks <- *errChunk
			}
			return
		}

		chunk, err := s.processWSResponse(&resp, index, voice)
		if err != nil {
			chunks <- audio.Chunk{Error: err}
			return
		}

		if chunk != nil {
			index++
			chunks <- *chunk
		}

		if resp.Done {
			return
		}
	}
}
