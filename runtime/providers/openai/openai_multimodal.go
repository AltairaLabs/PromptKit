package openai

import (
	"context"
	"fmt"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

const audioPCM16Format = "pcm16"

// mimeAudioXWAV is the non-standard WAV MIME type getAudioFormat also accepts.
const mimeAudioXWAV = "audio/x-wav"

// openAIMaxImageSizeMB is OpenAI's image size limit.
const openAIMaxImageSizeMB = 20

// GetMultimodalCapabilities returns OpenAI's multimodal capabilities
func (p *Provider) GetMultimodalCapabilities() providers.MultimodalCapabilities {
	caps := p.SendableMultimodalCapabilities()
	// When the provider declares its capabilities, they are authoritative for
	// images/vision too; otherwise images stay on by default.
	if p.capabilities != nil {
		caps.SupportsImages = p.capabilities[providers.CapabilityVision]
	}
	return caps
}

// SendableMultimodalCapabilities returns what the adapter sends: images
// always, whatever the config declares, and audio only where
// convertContentPartToOpenAI accepts it (an audio model on the Chat
// Completions API). Audio is gated by the adapter itself, so a config that
// leaves audio out of its capabilities makes the adapter refuse it too.
func (p *Provider) SendableMultimodalCapabilities() providers.MultimodalCapabilities {
	caps := providers.MultimodalCapabilities{
		SupportsImages: true,
		SupportsAudio:  false,
		SupportsVideo:  false,
		ImageFormats: []string{
			types.MIMETypeImageJPEG,
			types.MIMETypeImagePNG,
			types.MIMETypeImageGIF,
			types.MIMETypeImageWebP,
		},
		AudioFormats:   []string{},
		VideoFormats:   []string{},
		MaxImageSizeMB: openAIMaxImageSizeMB,
		MaxAudioSizeMB: 0,
		MaxVideoSizeMB: 0,
	}

	// Audio input is sent only on the Chat Completions API, as an input_audio
	// part (wav or mp3, see getAudioFormat). The Responses API path refuses an
	// audio part (convertContentPartToOpenAI), so audio is not declared there.
	if p.currentAPIMode() == APIModeCompletions && p.supportsAudioInput() {
		caps.SupportsAudio = true
		caps.AudioFormats = []string{
			types.MIMETypeAudioWAV,
			mimeAudioXWAV,
			types.MIMETypeAudioMP3,
		}
		caps.MaxAudioSizeMB = 25 // OpenAI audio limit
	}

	return caps
}

// isAudioModel is the fallback heuristic used when a provider config does not
// declare its capabilities. Prefer the declared `capabilities` list; this only
// recognizes models by name for callers (e.g. some SDK usages) that omit it.
func isAudioModel(model string) bool {
	// Current family: the bare "gpt-audio", plus everything hyphen-suffixed off
	// it — size variants (gpt-audio-mini), point releases (gpt-audio-1.5) and
	// dated snapshots (gpt-audio-2025-08-28, gpt-audio-mini-2025-12-15). Matched
	// by shape rather than enumerated, because an exact list silently disables
	// audio for every model released after it was written — which is how
	// "gpt-audio" itself came to be unrecognized (#1739). Requiring the hyphen
	// keeps neighboring names like "gpt-audiofoo" out.
	//
	// Realtime models are deliberately excluded: they are a separate WebSocket
	// surface, not the chat-completions audio path this gates.
	if model == "gpt-audio" || strings.HasPrefix(model, "gpt-audio-") {
		return true
	}
	// Retired 4o-era previews. They 404 at the API now, but stay recognized so
	// a config still naming one keeps today's behavior instead of silently
	// changing shape on upgrade.
	switch model {
	case "gpt-4o-audio-preview", "gpt-4o-mini-audio-preview":
		return true
	default:
		return false
	}
}

// convertMessageToOpenAI converts a single PromptKit message to OpenAI format
func (p *Provider) convertMessageToOpenAI(ctx context.Context, msg types.Message) (openAIMessage, error) {
	// Neither API takes audio on an assistant message, even for an audio
	// model: a spoken reply is sent as its transcript.
	msg = providers.WithoutAssistantAudio(msg)
	// Handle legacy text-only messages
	if !msg.IsMultimodal() {
		return openAIMessage{
			Role:    msg.Role,
			Content: msg.GetContent(),
		}, nil
	}

	// Handle multimodal messages - OpenAI uses a different structure
	// Content becomes an array of content parts. The parts share one
	// MediaLoader, so the message's media is held to providers.MaxMediaItems
	// and providers.MaxAggregateMediaSize.
	var contentParts []interface{}
	loader := p.MediaLoader()
	for _, part := range msg.Parts {
		element, err := p.convertContentPartToOpenAI(ctx, loader, part)
		if err != nil {
			return openAIMessage{}, err
		}
		if element != nil {
			contentParts = append(contentParts, element)
		}
	}

	// One text says the same as a string. Google's server for the open models cuts its reply
	// short when it is a list.
	if p.platform == vertexPlatform && len(contentParts) == 1 {
		if text := getTextFromPart(contentParts[0]); text != "" {
			return openAIMessage{Role: msg.Role, Content: text}, nil
		}
	}
	return openAIMessage{
		Role:    msg.Role,
		Content: contentParts,
	}, nil
}

// convertContentPartToOpenAI converts a single multimodal content part to its
// OpenAI representation, loading its media through loader, which the caller
// shares across one message's parts. It returns (nil, nil) for parts that
// produce no output (e.g. empty text) so callers skip them.
func (p *Provider) convertContentPartToOpenAI(
	ctx context.Context, loader *providers.MediaLoader, part types.ContentPart,
) (interface{}, error) {
	switch part.Type {
	case types.ContentTypeText:
		if part.Text == nil || *part.Text == "" {
			return nil, nil
		}
		return map[string]interface{}{keyType: partTypeText, partTypeText: *part.Text}, nil

	case types.ContentTypeImage:
		if part.Media == nil {
			return nil, fmt.Errorf("image part missing media content")
		}
		return p.convertImagePartToOpenAI(ctx, loader, part)

	case types.ContentTypeAudio:
		// Audio is only supported for audio models using Chat Completions API
		if p.currentAPIMode() != APIModeCompletions || !p.supportsAudioInput() {
			return nil, fmt.Errorf("audio content requires audio model with Chat Completions API")
		}
		if part.Media == nil {
			return nil, fmt.Errorf("audio part missing media content")
		}
		return p.convertAudioPartToOpenAI(ctx, loader, part)

	case types.ContentTypeVideo:
		return nil, fmt.Errorf("video content not supported by OpenAI API")

	default:
		return nil, fmt.Errorf("unknown content type: %s", part.Type)
	}
}

// convertImagePartToOpenAI converts an image ContentPart to OpenAI's format
func (p *Provider) convertImagePartToOpenAI(
	ctx context.Context, loader *providers.MediaLoader, part types.ContentPart,
) (map[string]interface{}, error) {
	if part.Media == nil {
		return nil, fmt.Errorf("image part missing media content")
	}

	imagePart := map[string]interface{}{
		keyType: partTypeImageURL,
	}

	imageURL := make(map[string]interface{})

	// Prefer a model-fetchable URL (external URL or storage reference resolved via
	// the injected store); otherwise fall back to inline base64 bytes.
	if url, ok, err := loader.ResolveURL(ctx, part.Media); err != nil {
		return nil, fmt.Errorf("failed to resolve image: %w", err)
	} else if ok {
		imageURL["url"] = url
	} else {
		data, err := loader.GetBase64Data(ctx, part.Media)
		if err != nil {
			return nil, fmt.Errorf("failed to load image data: %w", err)
		}
		imageURL["url"] = fmt.Sprintf("data:%s;base64,%s", part.Media.MIMEType, data)
	}

	// Add detail level if specified
	if part.Media.Detail != nil {
		imageURL["detail"] = *part.Media.Detail
	}

	imagePart[keyImageURL] = imageURL

	return imagePart, nil
}

// convertAudioPartToOpenAI converts an audio ContentPart to OpenAI's input_audio format
// OpenAI audio input format: { "type": "input_audio", "input_audio": { "data": base64, "format": "wav"|"mp3" } }
func (p *Provider) convertAudioPartToOpenAI(
	ctx context.Context, loader *providers.MediaLoader, part types.ContentPart,
) (map[string]interface{}, error) {
	if part.Media == nil {
		return nil, fmt.Errorf("audio part missing media content")
	}

	// Get base64-encoded audio data. The store-aware loader already returns inline
	// Data first, then resolves a StorageReference via the injected store.
	audioData, err := loader.GetBase64Data(ctx, part.Media)
	if err != nil {
		return nil, fmt.Errorf("failed to load audio data: %w", err)
	}

	// Determine audio format from MIME type
	format := getAudioFormat(part.Media.MIMEType)
	if format == "" {
		return nil, fmt.Errorf("unsupported audio format for OpenAI: %s (supported: wav, mp3)", part.Media.MIMEType)
	}

	return map[string]interface{}{
		keyType: partTypeInputAudio,
		keyInputAudio: map[string]interface{}{
			"data":    audioData,
			keyFormat: format,
		},
	}, nil
}

// getAudioFormat converts MIME type to OpenAI audio format string
func getAudioFormat(mimeType string) string {
	switch mimeType {
	case types.MIMETypeAudioWAV, mimeAudioXWAV:
		return audioFormatWAV
	case types.MIMETypeAudioMP3: // "audio/mpeg"
		return audioFormatMP3
	default:
		return ""
	}
}

// audioFormatToMIME maps an OpenAI audio format string (from the audio.format
// request parameter or response) to a MIME type.
func audioFormatToMIME(format string) string {
	switch format {
	case audioFormatWAV:
		return types.MIMETypeAudioWAV
	case audioFormatMP3:
		return types.MIMETypeAudioMP3
	case audioPCM16Format:
		return mimeAudioPCM
	case "aac":
		return "audio/aac"
	case "flac":
		return "audio/flac"
	case "opus":
		return "audio/opus"
	default:
		return "application/octet-stream"
	}
}

// requestContainsAudio checks if any message in the request contains audio content
func requestContainsAudio(req *providers.PredictionRequest) bool {
	for i := range req.Messages {
		for j := range req.Messages[i].Parts {
			if req.Messages[i].Parts[j].Type == types.ContentTypeAudio {
				return true
			}
		}
	}
	return false
}
