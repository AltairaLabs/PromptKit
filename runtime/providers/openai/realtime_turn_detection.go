package openai

import "encoding/json"

// turnDetectionWire is the turn_detection object on the wire. A nil field is
// omitted, so the server's default applies; a set one is sent, 0 and false
// included (#3066).
type turnDetectionWire struct {
	Type              string   `json:"type"`
	Threshold         *float64 `json:"threshold,omitempty"`
	PrefixPaddingMs   *int     `json:"prefix_padding_ms,omitempty"`
	SilenceDurationMs *int     `json:"silence_duration_ms,omitempty"`
	CreateResponse    *bool    `json:"create_response,omitempty"`
}

// turnDetectionSemanticVAD is the VAD type that takes none of Threshold,
// PrefixPaddingMs and SilenceDurationMs: the API documents them as used only
// for server_vad.
const turnDetectionSemanticVAD = "semantic_vad"

// MarshalJSON sends each field that is non-zero or marked set by its Set
// flag, and omits the rest so the server's default applies. For semantic_vad
// it omits Threshold, PrefixPaddingMs and SilenceDurationMs whatever their
// values, since that type does not take them.
func (c TurnDetectionConfig) MarshalJSON() ([]byte, error) {
	w := turnDetectionWire{Type: c.Type}
	if c.Type != turnDetectionSemanticVAD {
		if c.Threshold != 0 || c.ThresholdSet {
			w.Threshold = &c.Threshold
		}
		if c.PrefixPaddingMs != 0 || c.PrefixPaddingMsSet {
			w.PrefixPaddingMs = &c.PrefixPaddingMs
		}
		if c.SilenceDurationMs != 0 || c.SilenceDurationMsSet {
			w.SilenceDurationMs = &c.SilenceDurationMs
		}
	}
	if c.CreateResponse || c.CreateResponseSet {
		w.CreateResponse = &c.CreateResponse
	}
	return json.Marshal(w)
}

// UnmarshalJSON decodes a turn_detection object and marks set each field it
// carries, so a decoded config marshals back to the same object.
func (c *TurnDetectionConfig) UnmarshalJSON(data []byte) error {
	var w turnDetectionWire
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	*c = TurnDetectionConfig{Type: w.Type}
	if w.Threshold != nil {
		c.Threshold, c.ThresholdSet = *w.Threshold, true
	}
	if w.PrefixPaddingMs != nil {
		c.PrefixPaddingMs, c.PrefixPaddingMsSet = *w.PrefixPaddingMs, true
	}
	if w.SilenceDurationMs != nil {
		c.SilenceDurationMs, c.SilenceDurationMsSet = *w.SilenceDurationMs, true
	}
	if w.CreateResponse != nil {
		c.CreateResponse, c.CreateResponseSet = *w.CreateResponse, true
	}
	return nil
}

// createsResponse reports whether the server starts a response when the
// caller's speech ends: create_response as configured, or the server's
// default (true) when the config leaves it unset and so does not send it.
func (c *TurnDetectionConfig) createsResponse() bool {
	return c.CreateResponse || !c.CreateResponseSet
}
