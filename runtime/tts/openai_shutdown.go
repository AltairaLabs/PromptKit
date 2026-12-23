package tts

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
)

// openAISpeechShutdown is the day OpenAI stops serving every speech model it
// has on /v1/audio/speech. It offers no replacement on that API.
// https://developers.openai.com/api/docs/deprecations
const openAISpeechShutdown = "2027-01-06"

// shutdownNotice explains why model stops working, or is "" for a model or a
// server the shutdown does not reach. Other servers of the same API, Azure
// included, keep their own schedule.
func (s *OpenAIService) shutdownNotice(model string) string {
	if !base.IsVendorHost(s.BaseURL, "openai.com") {
		return ""
	}
	if model != ModelTTS1 && model != ModelTTS1HD && !strings.HasPrefix(model, ModelGPT4oMiniTTS) {
		return ""
	}
	return fmt.Sprintf("OpenAI shuts down %s on %s and has no replacement on its speech API: "+
		"use the model %s, or an elevenlabs, cartesia or gemini TTS provider",
		model, openAISpeechShutdown, ModelGPTRealtime21Mini)
}

// warnShutdown logs the notice for the service's own model, if it has one.
func (s *OpenAIService) warnShutdown() {
	if notice := s.shutdownNotice(s.Model); notice != "" {
		logger.Warn(notice, "provider", providerOpenAI, "model", s.Model, "role", "tts")
	}
}

// explainShutdown adds the notice to the error for a model OpenAI refused.
func (s *OpenAIService) explainShutdown(err error, status int, model string) error {
	notice := s.shutdownNotice(model)
	var se *SynthesisError
	if status != http.StatusNotFound || notice == "" || !errors.As(err, &se) {
		return err
	}
	se.Message += ". " + notice
	return err
}
