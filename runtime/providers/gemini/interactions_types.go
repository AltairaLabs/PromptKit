package gemini

import (
	"encoding/json"
	"slices"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Wire types for the v1beta/interactions API.
//
// This API is shaped differently from generateContent throughout: a flat list
// of typed steps rather than candidates/parts, tools declared flat rather than
// under functionDeclarations, and a response_format in place of
// responseMimeType/responseJsonSchema.
//
// It is used statelessly here — the full transcript is replayed as input on
// every call, with no previous_interaction_id — so the runtime keeps ownership
// of the transcript and the existing tool loop is unchanged. Verified live.

const interactionsPath = "/interactions"

// Step types seen on both the request (as replayed input) and the response.
const (
	stepTypeText           = "text"
	stepTypeThought        = "thought"
	stepTypeModelOutput    = "model_output"
	stepTypeUserInput      = "user_input"
	stepTypeFunctionCall   = "function_call"
	stepTypeFunctionResult = "function_result"
)

// kindInteractionsThought marks an OpaqueReasoning entry as an Interactions API
// thought signature, so it can be replayed as a thought step on later rounds.
const kindInteractionsThought = "interactions_thought_signature"

// interactionsRequest is one call to the Interactions API.
type interactionsRequest struct {
	Model string `json:"model"`
	// Input is the replayed transcript. A plain string is accepted for the
	// simplest case, but this provider always sends the typed list.
	Input []any `json:"input"`
	// SystemInstruction is the system prompt, a plain string on this API.
	SystemInstruction string                 `json:"system_instruction,omitempty"`
	Tools             []interactionsTool     `json:"tools,omitempty"`
	SafetySettings    []interactionsSafety   `json:"safety_settings,omitempty"`
	ResponseFormat    *interactionsRespFmt   `json:"response_format,omitempty"`
	Stream            bool                   `json:"stream,omitempty"`
	Generation        map[string]any         `json:"generation_config,omitempty"`
	Extra             map[string]interface{} `json:"-"`
}

// interactionsSafety is one safety setting: {"type":"harassment","threshold":"off"}.
type interactionsSafety struct {
	Type      string `json:"type"`
	Threshold string `json:"threshold"`
}

// interactionsTool is a flat function declaration, unlike generateContent's
// nested functionDeclarations.
type interactionsTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// interactionsRespFmt carries the caller's schema. Like generateContent's
// responseJsonSchema it cannot share a round with tools (#2771), so it is sent
// only on rounds without them; see schema_with_tools.go.
type interactionsRespFmt struct {
	Type     string          `json:"type"`
	MIMEType string          `json:"mime_type,omitempty"`
	Schema   json.RawMessage `json:"schema,omitempty"`
}

// interactionsThoughtStep replays the model's reasoning.
//
// A thought step is an OPAQUE SIGNATURE, not text: the API returns
// {"type":"thought","signature":"…"} and rejects a `content` field. Replaying
// it is mandatory — a history containing a function_call without its preceding
// thought is refused with "Request contains an invalid argument", and an empty
// thought is refused too. The signature is therefore round-tripped through
// ReasoningTrace.Opaque, which exists for exactly this.
type interactionsThoughtStep struct {
	Type      string `json:"type"`
	Signature string `json:"signature"`
}

// interactionsTurnStep is a replayed turn: the user's (user_input) or the
// model's reply (model_output), holding its text and media content items.
type interactionsTurnStep struct {
	Type    string `json:"type"`
	Content []any  `json:"content"`
}

// interactionsTextStep is a text content item.
type interactionsTextStep struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// interactionsMediaContent is an image, audio, video or document content item,
// sent inline: {"type":"image","data":"<base64>","mime_type":"image/png"}. It
// sits in the input list beside text items, and an image one can also be an
// entry in a function_result's result list.
type interactionsMediaContent struct {
	Type     string `json:"type"`
	Data     string `json:"data"`
	MIMEType string `json:"mime_type"`
}

// interactionsMIMETypes are the MIME types the Interactions API accepts for
// each content type, from its API reference (ImageContent, AudioContent,
// VideoContent and DocumentContent). They differ from what the adapter sends on
// generateContent: BMP and TIFF images are accepted, documents are PDF, CSV,
// Office and OpenDocument only (no other text/*, no JSON, XML or RTF), and FLV
// only as "video/x-flv".
var interactionsMIMETypes = map[string][]string{
	types.ContentTypeImage: slices.Concat(geminiImageFormats, []string{"image/bmp", "image/tiff"}),
	types.ContentTypeAudio: geminiAudioFormats,
	types.ContentTypeVideo: geminiDocumentedVideoFormats,
	types.ContentTypeDocument: slices.Concat(
		[]string{types.MIMETypePDF, "text/csv"}, geminiOfficeDocumentFormats),
}

// interactionsFunctionCall is the model asking for a tool. On replay it is sent
// back verbatim, which carries any signature through without special handling —
// the requirement that makes hand-built Gemini 3 histories fail.
// A function_call carries `id` only. `call_id` is rejected here ("Unknown
// parameter 'call_id'") and belongs on the function_result that answers it.
type interactionsFunctionCall struct {
	Type      string          `json:"type"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Signature string          `json:"signature,omitempty"`
}

// interactionsFunctionResult answers one function_call.
//
// Result is a SINGLE text content item for a text-only result. A list is
// treated as a multimodal response and rejected by Gemini 2.5 with "Multimodal
// function responses are not supported for this model", so the list form, of
// text and image items, is sent only for a result that carries an image: that
// is the one form that can carry it, and failing loudly on 2.5 beats sending
// the result without its image.
type interactionsFunctionResult struct {
	Type   string `json:"type"`
	Name   string `json:"name"`
	CallID string `json:"call_id,omitempty"`
	// Result is an interactionsContent, or a []any of interactionsContent and
	// interactionsMediaContent items.
	Result any `json:"result"`
}

// interactionsContent is a content item inside a step. A model_output step's
// generated image or audio arrives with Data (base64) and MIMEType set, as
// {"type":"image","mime_type":"image/jpeg","data":"…"} (captured live).
type interactionsContent struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MIMEType string `json:"mime_type,omitempty"`
}

// interactionsResponse is a completed (non-streaming) interaction.
type interactionsResponse struct {
	ID     string             `json:"id"`
	Status string             `json:"status"`
	Model  string             `json:"model"`
	Steps  []interactionsStep `json:"steps"`
	Usage  *interactionsUsage `json:"usage,omitempty"`
	Error  *interactionsError `json:"error,omitempty"`
}

// interactionsStep is one step of the model's turn. Which fields are populated
// depends on Type.
type interactionsStep struct {
	Type      string                `json:"type"`
	Content   []interactionsContent `json:"content,omitempty"`
	Text      string                `json:"text,omitempty"`
	Name      string                `json:"name,omitempty"`
	ID        string                `json:"id,omitempty"`
	CallID    string                `json:"call_id,omitempty"`
	Arguments json.RawMessage       `json:"arguments,omitempty"`
	Signature string                `json:"signature,omitempty"`
	// Summary is a thought step's summary, returned only when the request asks
	// for one (generation_config.thinking_summaries "auto").
	Summary []interactionsContent `json:"summary,omitempty"`
}

// summaryText returns a thought step's summary text.
func (s *interactionsStep) summaryText() string {
	var out string
	for i := range s.Summary {
		out += s.Summary[i].Text
	}
	return out
}

// text returns the step's text whether it arrives inline or as content items.
func (s *interactionsStep) text() string {
	if s.Text != "" {
		return s.Text
	}
	var out string
	for i := range s.Content {
		out += s.Content[i].Text
	}
	return out
}

type interactionsUsage struct {
	TotalTokens        int `json:"total_tokens"`
	TotalInputTokens   int `json:"total_input_tokens"`
	TotalOutputTokens  int `json:"total_output_tokens"`
	TotalCachedTokens  int `json:"total_cached_tokens"`
	TotalThoughtTokens int `json:"total_thought_tokens"`
}

// geminiUsage maps the usage onto generateContent's usageMetadata, so a turn
// is priced the same on either API. Verified live: total_input_tokens is
// cache-inclusive, like promptTokenCount, and thought tokens are reported
// apart from total_output_tokens (total_tokens is input + output + thought),
// like thoughtsTokenCount apart from candidatesTokenCount.
func (u *interactionsUsage) geminiUsage() geminiUsage {
	return geminiUsage{
		PromptTokenCount:        u.TotalInputTokens,
		CandidatesTokenCount:    u.TotalOutputTokens,
		CachedContentTokenCount: u.TotalCachedTokens,
		ThoughtsTokenCount:      u.TotalThoughtTokens,
	}
}

type interactionsError struct {
	Message string `json:"message"`
	Status  string `json:"status"`
	Code    int    `json:"code"`
}
