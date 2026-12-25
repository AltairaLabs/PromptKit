package pipeline

import (
	"context"
	"fmt"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// withNamePrefix delegates to stage.WithNamePrefix.
//
// The wrapper used to be defined here, which put it behind Go's internal-package
// rule: examples and downstream consumers building multi-track graphs could not
// import it and re-derived the same ~15 lines. It now lives in
// runtime/pipeline/stage alongside the Stage interface it wraps.
func withNamePrefix(prefix string, s stage.Stage) stage.Stage {
	return stage.WithNamePrefix(prefix, s)
}

// BuildAudioTrackStages returns the ordered stages for one named audio track:
// [Resample→]AudioTurn(VAD)→STT. namePrefix uniquifies stage names (e.g. "caller")
// so multiple tracks can be wired into the same pipeline graph without name
// collisions; pass "" to keep the constructors' natural names (single-track case).
// Reused by both the VAD front (buildVADPipelineStages, includeResample=false to
// keep that topology byte-for-byte unchanged) and custom ingestion sub-graphs that
// need to feed one or more raw audio tracks — possibly at an arbitrary sample
// rate — into the standard agent chain (includeResample=true).
//
// When includeResample is true, the AudioResampleStage normalizes the track to
// vad.SampleRate (falling back to the package default when unset) before
// VAD/turn-detection runs, and is a no-op passthrough when the source is already
// at that rate — see runtime/pipeline/stage/internal/voice/stages_resample.go.
func BuildAudioTrackStages(
	namePrefix string,
	includeResample bool,
	vad stage.AudioTurnConfig,
	stt stage.STTStageConfig,
	sttSvc base.STTProvider,
) ([]stage.Stage, error) {
	audioTurnStage, err := stage.NewAudioTurnStage(vad)
	if err != nil {
		return nil, fmt.Errorf("failed to create AudioTurnStage: %w", err)
	}

	sttStage := stage.NewSTTStage(sttSvc, stt)

	// Resample + AudioTurn + STT is the maximum size (Resample is opt-in).
	const maxAudioTrackStages = 3
	stages := make([]stage.Stage, 0, maxAudioTrackStages)
	if includeResample {
		resampleConfig := stage.DefaultAudioResampleConfig()
		if vad.SampleRate > 0 {
			resampleConfig.TargetSampleRate = vad.SampleRate
		}
		stages = append(stages, withNamePrefix(namePrefix, stage.NewAudioResampleStage(resampleConfig)))
	}
	stages = append(stages,
		withNamePrefix(namePrefix, audioTurnStage),
		withNamePrefix(namePrefix, sttStage),
	)

	return stages, nil
}

// buildVADPipelineStages creates the VAD mode pipeline stages.
// VAD mode: Audio → VAD → STT → LLM → TTS
// This is integration-tested through the voice-interview example.
//
// turnState is shared with the rest of the pipeline so the provider stage reads
// the same per-Turn data every other topology does.
func buildVADPipelineStages(cfg *Config, turnState *stage.TurnState) ([]stage.Stage, error) {
	var stages []stage.Stage

	logger.Debug("Using VAD pipeline stages")

	// 5a-b. AudioTurnStage → STTStage - the single-track audio front. No resample:
	// this preserves the pre-existing VAD topology exactly (see BuildAudioTrackStages).
	sttConfig := stage.DefaultSTTStageConfig()
	if cfg.STTConfig != nil {
		sttConfig = *cfg.STTConfig
	}

	// VAD mode is turn-based by construction — the AudioTurnStage closes a turn
	// on silence — so it must emit that boundary for the ProviderStage's
	// continuous multi-turn loop to fire on (see the Streaming flag below). The
	// two are a pair: with neither, the model runs only when the input channel
	// closes, so a caller hears nothing until they hang up (#1644). This is the
	// same coupling the WithIngestion path got in #1612.
	vadConfig := *cfg.VADConfig
	vadConfig.EmitEndOfTurn = true

	trackStages, err := BuildAudioTrackStages("", false, vadConfig, sttConfig, cfg.STTService)
	if err != nil {
		return nil, fmt.Errorf("failed to create AudioTurnStage: %w", err)
	}
	stages = append(stages, trackStages...)

	// The TTS stage reports to the provider stage what the caller heard of a
	// reply they cut off, so the model's next turn goes on from it.
	heard := stage.NewHeardReplies()

	// 5d. ProviderStage - LLM call
	if cfg.Provider != nil {
		providerConfig := vadProviderConfig(cfg)
		providerConfig.HeardReplies = heard
		// The hook registry reaches the stage here, as it does in the
		// streaming sibling. Passing nil is what made a pack's validators:
		// silently do nothing in a voice session (#1944): guardrails are
		// provider hooks, and every hook path early-returns on a nil
		// registry, so voice ran ungated while the docs said otherwise.
		// A voice turn starts without a Send, so the conversation's tools are
		// brought up to date as each turn's message reaches the provider
		// stage: host tools and executors registered since are offered.
		if cfg.RefreshTools != nil || cfg.UserTurn != nil {
			stages = append(stages, turnInputStage(cfg.RefreshTools, cfg.UserTurn))
		}
		stages = append(stages, stage.NewProviderStageWithTurnState(
			cfg.Provider,
			cfg.ToolRegistry,
			cfg.ToolPolicy,
			providerConfig,
			cfg.EventEmitter,
			cfg.HookRegistry,
			turnState,
		))
	}

	// 5e. TTSStage - synthesize text to audio
	ttsConfig := stage.DefaultTTSStageWithInterruptionConfig()
	if cfg.TTSConfig != nil {
		ttsConfig = *cfg.TTSConfig
	}
	ttsConfig.HeardReplies = heard
	stages = append(stages, stage.NewTTSStageWithInterruption(cfg.TTSService, ttsConfig))

	return stages, nil
}

// turnInputStage passes every element on. For each one that carries a
// message it first runs refresh (a voice turn's message, before the provider
// stage builds the turn's tools), and for a user message it first runs
// userTurn with it (Config.UserTurn). Either may be nil.
func turnInputStage(refresh func(), userTurn func(context.Context, *types.Message)) stage.Stage {
	return &turnInput{BaseStage: stage.NewBaseStage("turn_input", stage.StageTypeTransform),
		refresh: refresh, userTurn: userTurn}
}

// turnInput is the stage turnInputStage returns.
type turnInput struct {
	stage.BaseStage
	refresh  func()
	userTurn func(context.Context, *types.Message)
}

// roleUser is the role of the user's turn messages.
const roleUser = "user"

// Process runs the stage's functions for each message element, then forwards
// it.
func (s *turnInput) Process(
	ctx context.Context, input <-chan stage.StreamElement, output chan<- stage.StreamElement,
) error {
	defer close(output)
	for e := range input {
		if e.Message != nil {
			if s.refresh != nil {
				s.refresh()
			}
			if s.userTurn != nil && e.Message.Role == roleUser {
				s.userTurn(ctx, e.Message)
			}
		}
		select {
		case output <- e:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// vadProviderConfig builds the ProviderConfig for VAD mode's LLM stage.
//
// Extracted so the wiring is assertable: the fields below are easy to omit and
// the omission is silent. MessageLog/MessageLogConvID were missing here for the
// life of VAD mode, so a voice session persisted nothing per turn while the
// sibling streaming topology in builder.go (which sets both) did; ToolGrants,
// ToolSelector and the compactor were missing for the same reason, so a voice
// session ignored skill grants, ignored per-turn tool selection, and grew its
// context until the provider refused the turn (#2011).
//
// Deliberately absent, rather than forgotten: ResponseFormat and
// StructuredOutputMode. VAD output is spoken, so there is no JSON to shape.
// Add a field here only alongside an assertion in builder_vad_wiring_test.go.
func vadProviderConfig(cfg *Config) *stage.ProviderConfig {
	pc := &stage.ProviderConfig{
		// A held reply in a voice session is silence, so each partial-reply
		// judgment gets a shorter default bound than text.
		StreamHold:       voiceStreamHold(cfg.StreamHold),
		MaxTokens:        cfg.MaxTokens,
		Temperature:      cfg.Temperature,
		TemperatureSet:   cfg.TemperatureSet,
		TopP:             cfg.TopP,
		TopPSet:          cfg.TopPSet,
		FrequencyPenalty: cfg.FrequencyPenalty,
		PresencePenalty:  cfg.PresencePenalty,
		TopK:             cfg.TopK,
		// No MessageLog write-through: the provider stage writes the reply
		// as the model wrote it, before the TTS stage knows how much of it
		// the caller heard. The save stage after the TTS stage persists each
		// turn as it completes (FlushEachTurn), as heard, as a realtime
		// session's does (stateStoreSaveStage).
		ApprovalGate:    cfg.ApprovalGate,
		ApprovalChecker: cfg.ApprovalChecker,
		// The conversation's call-rate window, so voice counts calls for
		// ToolPolicy.MaxCallsPerMinute where text does, and a held call
		// ResolveTool approves is admitted in the same window.
		CallRate: cfg.CallRate,
		// The conversation's tool offer history, as text's.
		ToolOfferHistory: cfg.ToolOfferHistory,
		// Voice offers and runs tools from the conversation's toolset, as
		// text does.
		Toolset: cfg.Toolset,
		// What each round sends the model is rewritten as on text, for
		// skills.deactivate revoke_and_forget.
		RequestMessages: cfg.RequestMessages,
		// Voice tool calls act for the conversation's caller, as text ones do.
		Caller: cfg.Caller,
		// and are made in its conversation, as text ones are.
		CallOrigin: callOrigin(cfg),
		// A blocked turn's text is the host's choice, as on text.
		BlockedMessage: cfg.BlockedMessage,
		// Selection narrows what the model may call per turn, as on text
		// (#1980). A skill activated mid-conversation extends the toolset,
		// whose skill__activate index follows the workflow state's skills
		// filter (#1957, #2326).
		ToolSelector: cfg.ToolSelector,
		// Voice looks tools up as text does.
		ToolSearch:       cfg.ToolSearch,
		ResultSearchLine: cfg.ResultSearchLine,
		// Run the continuous multi-turn loop: fire the tool loop per
		// EndOfTurn, thread history across turns, and stay open for the next
		// utterance — rather than the unary default that drains the whole
		// input channel and fires once at session close (#1644).
		Streaming: true,
		// WithExecutionTimeout bounds each voice turn, as it bounds a text
		// turn; the session itself has no ceiling (#3094).
		TurnTimeout: turnTimeout(cfg),
		// The same opt-out from media-part validation as text.
		SkipContentValidation: cfg.SkipContentValidation,
		// Provider hooks read the pack's declaration of the prompt the model
		// is invoked for (RFC 0016); without this a voice turn's hooks see
		// nil (#2574).
		PromptDeclarations: cfg.PromptDeclarations,
	}
	// A voice session is the longest-lived topology there is; without this it
	// never compacts. Default-on, matching the streaming sibling.
	if cfg.CompactionEnabled == nil || *cfg.CompactionEnabled {
		pc.Compactor = buildCompactionStrategy(cfg)
	}
	return pc
}

// voiceSegmentTimeout is the default bound on a stream_hold guardrail's
// partial-reply judgment in a voice session: the caller hears nothing while a
// segment waits for its verdict.
const voiceSegmentTimeout = 2 * time.Second

// voiceStreamHold is the conversation's stream hold settings for a voice
// session: a judgment bound the host did not set is voiceSegmentTimeout.
func voiceStreamHold(c stage.StreamHoldConfig) stage.StreamHoldConfig {
	if c.SegmentTimeout <= 0 {
		c.SegmentTimeout = voiceSegmentTimeout
	}
	return c
}
