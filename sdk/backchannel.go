package sdk

import "github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"

// BackchannelConfig configures [WithBackchannel]. A zero field takes its
// default. Give at least one phrase or clip.
type BackchannelConfig = stage.BackchannelConfig

// BackchannelClip is a ready sound for [WithBackchannel].
type BackchannelClip = stage.BackchannelClip

// WithBackchannel plays a short sound of listening, such as "mm-hm", when the
// caller pauses in the middle of a turn, so that a long turn is not met with
// silence. It applies to a realtime session run by [Conversation.Start]
// ([OpenVoice] on a provider that takes streaming input, such as OpenAI
// Realtime or Gemini Live); opening any other with it is an error.
//
// The model is not involved: it never receives the sound, and the sound is in
// no message. A phrase is said by the session's own voice where the session
// can speak outside the conversation (OpenAI Realtime), else by the service
// given to [WithCueVoice]; one that neither can say is not played. A reply that
// starts while the sound plays takes its place.
//
// The microphone hears the sound unless the caller wears headphones or the
// device cancels echo, and the provider may then take it for speech.
//
//	sdk.WithBackchannel(sdk.BackchannelConfig{Phrases: []string{"mm-hm", "uh-huh"}})
func WithBackchannel(cfg BackchannelConfig) Option {
	return func(c *config) error {
		// Each session builds its own; this one only checks cfg.
		if _, err := stage.NewBackchannel(cfg); err != nil {
			return err
		}
		c.backchannel = &cfg
		return nil
	}
}
