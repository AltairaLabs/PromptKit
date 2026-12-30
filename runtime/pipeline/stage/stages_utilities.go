package stage

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/compaction"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/history"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/template"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tokenizer"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/PromptKit/runtime/v2/variables"
)

// DebugStage logs StreamElements for debugging pipeline state.
// Useful for development and troubleshooting.
type DebugStage struct {
	BaseStage
	stageName string
}

// NewDebugStage creates a debug stage that logs elements at a specific pipeline location.
func NewDebugStage(stageName string) *DebugStage {
	return &DebugStage{
		BaseStage: NewBaseStage("debug_"+stageName, StageTypeTransform),
		stageName: stageName,
	}
}

// Process logs each element as it passes through (passthrough transform).
func (s *DebugStage) Process(
	ctx context.Context,
	input <-chan StreamElement,
	output chan<- StreamElement,
) error {
	defer close(output)

	logger.Warn("Debug stage active in pipeline", "stage", s.stageName)

	for elem := range input {
		// Log element snapshot
		s.logElement(&elem, "processing")

		// Forward element
		select {
		case output <- elem:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	return nil
}

const (
	// debugTextPreviewLen caps the text preview DebugStage logs.
	debugTextPreviewLen = 100
	// bytesPerKiB converts byte counts to KiB.
	bytesPerKiB = 1024
)

// logElement creates a JSON snapshot of the element and logs it.
func (s *DebugStage) logElement(elem *StreamElement, timing string) {
	snapshot := map[string]interface{}{
		"stage":  s.stageName,
		"timing": timing,
	}

	if elem.Text != nil {
		preview := *elem.Text
		if len(preview) > debugTextPreviewLen {
			preview = preview[:debugTextPreviewLen] + "..."
		}
		snapshot["text"] = preview
	}

	if elem.Message != nil {
		snapshot["message"] = map[string]interface{}{
			"role":        elem.Message.Role,
			"content_len": len(elem.Message.Content),
			"tool_calls":  len(elem.Message.ToolCalls),
			"source":      elem.Message.Source,
		}
	}

	if elem.Audio != nil {
		snapshot["audio"] = map[string]interface{}{
			core.MetaKeySampleRate: elem.Audio.SampleRate,
			"samples_len":          len(elem.Audio.Samples),
			"format":               elem.Audio.Format,
		}
	}

	if elem.Error != nil {
		snapshot["error"] = elem.Error.Error()
	}

	data, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		logger.Debug("Failed to marshal element", "error", err)
		return
	}

	logger.Debug("StreamElement snapshot", "stage", s.stageName, "timing", timing, "element", string(data))
}

// TemplateStage renders the system prompt template.
//
// When TurnState holds a template with a raw template string (set by
// PromptAssemblyStage), this stage is the single render point: it merges
// variable maps with the priority template.DefaultVars < template.FragmentVars <
// TurnState.Variables, calls the template.Renderer for recursive substitution,
// stores the result in TurnState.SystemPrompt, and emits lifecycle events. It
// renders once per turn. Elements pass through unchanged, and message content is
// never substituted.
//
// If the template references a variable nothing supplied, or a required
// variable (Template.RequiredVars) has no non-empty value once every source is
// merged, the stage returns an error that matches ErrTemplateUnresolved, which
// ends the turn.
//
// This is a Transform stage: each input element produces one output element.
type TemplateStage struct {
	BaseStage
	emitter  *events.Emitter
	renderer *template.Renderer

	// turnState provides the template, merged variables, and the per-Turn
	// render cache: render fires exactly once per Send (the first
	// non-history element) and the rendered SystemPrompt is reused for
	// every subsequent element. Required: PipelineBuilder.Build rejects a
	// TemplateStage without one (ErrTurnStateRequired).
	turnState *TurnState

	// systemPromptSuffix, when set, returns text appended to the rendered system
	// prompt on every render. See WithSystemPromptSuffix.
	systemPromptSuffix func() string
}

// WithSystemPromptSuffix makes the stage append fn's text to every system
// prompt it renders, separated by a blank line. fn runs once per render (once
// per Send), so it may read state that changes between turns. An empty result
// appends nothing. The suffix is added after variable substitution, so it is
// not itself a template.
//
// The ProviderStage reads fn again before each provider round of the turn
// and sends the round the suffix fn returns then in place of the rendered
// one, so a change made by an earlier round's tool calls reaches the next
// round. A suffix that was empty at the render is added only by the next
// render. Under a workflow state resolver the resolver's prompt is used as
// it is: it renders the state's prompt, suffix included, every round.
func (s *TemplateStage) WithSystemPromptSuffix(fn func() string) *TemplateStage {
	s.systemPromptSuffix = fn
	return s
}

// NewTemplateStage creates a template substitution stage with no TurnState.
// It has no template to render, so PipelineBuilder.Build rejects it with
// ErrTurnStateRequired; use NewTemplateStageWithTurnState in a pipeline.
func NewTemplateStage() *TemplateStage {
	return &TemplateStage{
		BaseStage: NewBaseStage("template", StageTypeTransform),
		renderer:  template.NewRenderer(),
	}
}

// NewTemplateStageWithEmitter creates a template stage that emits lifecycle
// events. Like NewTemplateStage it has no TurnState, so Build rejects it; use
// NewTemplateStageWithTurnState.
func NewTemplateStageWithEmitter(emitter *events.Emitter) *TemplateStage {
	return &TemplateStage{
		BaseStage: NewBaseStage("template", StageTypeTransform),
		emitter:   emitter,
		renderer:  template.NewRenderer(),
	}
}

// NewTemplateStageWithTurnState creates a template stage that uses a shared
// *TurnState as a per-Turn render cache. The system_template is rendered
// once per Send regardless of how many elements flow through (history
// loaders fan-out N elements per turn but this stage does a single render).
func NewTemplateStageWithTurnState(emitter *events.Emitter, turnState *TurnState) *TemplateStage {
	return &TemplateStage{
		BaseStage: NewBaseStage("template", StageTypeTransform),
		emitter:   emitter,
		renderer:  template.NewRenderer(),
		turnState: turnState,
	}
}

// validateBuild rejects a stage with no TurnState: it would render nothing and
// the provider would get an empty system prompt.
func (s *TemplateStage) validateBuild() error {
	if s.turnState == nil {
		return ErrTurnStateRequired
	}
	return nil
}

// Process renders the system prompt on the first element and forwards every
// element unchanged. It forwards an upstream failure's error element without
// rendering.
func (s *TemplateStage) Process(
	ctx context.Context,
	input <-chan StreamElement,
	output chan<- StreamElement,
) error {
	defer close(output)

	for elem := range input {
		// An upstream failure's error element passes through: rendering for a
		// turn that already failed would only report a second, derived error.
		if !core.IsTurnFailureSignal(&elem) {
			if err := s.renderTurnPrompt(); err != nil {
				return err
			}
		}

		select {
		case output <- elem:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	return nil
}

// renderTurnPrompt renders this turn's system prompt, once. The cache on
// TurnState.SystemPrompt makes every later element a no-op.
//
// Elements pass through untouched. Variables apply to the system template and
// nothing else: the pipeline cannot distinguish text a host templated from an
// end user's own words (they arrive as one string), so substituting message
// content let a user read any variable in scope by typing its placeholder.
func (s *TemplateStage) renderTurnPrompt() error {
	if s.turnState == nil || s.turnState.Template == nil {
		return nil
	}
	tmpl := s.turnState.Template

	mergedVars := core.PromptVariables(s.turnState)

	// Required variables are checked here, where every source has been merged:
	// static variables, SetVar and VariableProvider values, per-request input.
	if missing := missingRequiredVars(tmpl.RequiredVars, mergedVars, core.InputVariables(s.turnState)); len(missing) > 0 {
		err := fmt.Errorf("%w: %s: missing required variables: %s",
			ErrTemplateUnresolved, tmpl.TaskType, strings.Join(missing, ", "))
		logger.Error("Template rendering failed in pipeline", "task_type", tmpl.TaskType, "error", err)
		if s.emitter != nil && s.turnState.SystemPrompt == "" {
			s.emitter.TemplateFailed(tmpl.TaskType, err.Error(), nil)
		}
		return err
	}

	if tmpl.RawTemplate != "" {
		return s.renderSystemTemplate(tmpl, mergedVars)
	}
	return nil
}

// missingRequiredVars returns the required names with no non-empty value in
// vars, in declaration order. One in given has its value, empty or not.
func missingRequiredVars(required []string, vars, given map[string]string) []string {
	var missing []string
	for _, name := range required {
		if _, ok := given[name]; !ok && vars[name] == "" {
			missing = append(missing, name)
		}
	}
	return missing
}

// renderSystemTemplate renders the raw template using the full Renderer
// and caches the result on TurnState.SystemPrompt. The first call per
// Send performs the render and emits events; subsequent calls reuse
// the cached value without re-rendering. This is the per-Send dedup
// that keeps a render from running per element: without it, every element flowing through the
// stage triggers a full render and a new pair of started/rendered events.
func (s *TemplateStage) renderSystemTemplate(
	tmpl *prompt.Template, vars map[string]string,
) error {
	if s.turnState.SystemPrompt != "" {
		return nil
	}

	rawTemplate := tmpl.RawTemplate
	taskType := tmpl.TaskType
	modelOverride := tmpl.ModelOverride

	if s.emitter != nil {
		s.emitter.TemplateStarted(taskType, rawTemplate, len(vars), modelOverride)
	}

	result, err := s.renderer.RenderDetailedLiteral(rawTemplate, vars, core.InputVariables(s.turnState))
	if err != nil {
		wrapped := fmt.Errorf("%w: %s: %w (variables available: %s)",
			ErrTemplateUnresolved, taskType, err, strings.Join(sortedVarNames(vars), ", "))
		logger.Error("Template rendering failed in pipeline", "task_type", taskType, "error", wrapped)
		if s.emitter != nil {
			s.emitter.TemplateFailed(taskType, wrapped.Error(), nil)
		}
		// The turn ends here. Sending the unrendered template instead would put
		// literal {{...}} in front of the model — and because the render aborts
		// on the first missing name, every other variable in the prompt would go
		// unrendered with it, which reads as the model ignoring its instructions.
		return wrapped
	}

	text := result.Text
	var suffix string
	if s.systemPromptSuffix != nil {
		if suffix = s.systemPromptSuffix(); suffix != "" {
			text += "\n\n" + suffix
		}
	}
	// The provider stage re-reads the suffix before each later round of the
	// turn (core.RoundSystemPrompt).
	core.SetSystemPromptSuffix(s.turnState, text, suffix, s.systemPromptSuffix)

	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(text)))
	s.turnState.SystemPrompt = text

	if s.emitter != nil {
		s.emitter.TemplateRendered(&events.TemplateRenderedData{
			TaskType:        taskType,
			SystemPrompt:    text,
			PromptHash:      hash,
			VariablesUsed:   result.UsedVars,
			UnusedVariables: result.UnusedVars,
			FragmentsUsed:   sortedFragmentNames(tmpl.FragmentVars, result.UsedVars),
			RenderPasses:    result.Passes,
		})
	}
	return nil
}

// sortedVarNames lists the variable NAMES available to a render, for an error
// message. Names only: a value may be a secret, and this string reaches logs.
func sortedVarNames(vars map[string]string) []string {
	names := make([]string, 0, len(vars))
	for k := range vars {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// sortedFragmentNames returns, sorted, the template's fragments the render
// substituted. A prompt built from a pack can reference any of the pack's
// fragments, so a fragment it does not use is not reported as used.
func sortedFragmentNames(fragmentVars, usedVars map[string]string) []string {
	var names []string
	for k := range fragmentVars {
		if _, used := usedVars[k]; used {
			names = append(names, k)
		}
	}
	if len(names) == 0 {
		return nil
	}
	sort.Strings(names)
	return names
}

// VariableProviderStage resolves variables from dynamic providers and publishes them for TemplateStage.
//
// This stage calls each registered variable provider to fetch dynamic variables
// (e.g., from environment, external services, databases) and merges them into
// TurnState.Variables.
//
// Provider resolution order:
//  1. The static variables the stage was constructed with
//  2. Each provider is called in sequence; later providers override earlier values
//
// Error handling:
//   - If any provider fails, the stage returns an error and the turn ends with it
//
// Example providers:
//   - Environment variable provider: reads from OS environment
//   - Config provider: reads from configuration files
//   - External API provider: fetches user context from external services
//
// This is a Transform stage: each input element is forwarded unchanged.
type VariableProviderStage struct {
	BaseStage
	staticVars map[string]string
	providers  []variables.Provider
	turnState  *TurnState
}

// NewVariableProviderStageWithVars creates a variable provider stage with static variables and dynamic providers.
// Static variables are injected first; dynamic providers can override them.
func NewVariableProviderStageWithVars(
	staticVars map[string]string,
	variableProviders []variables.Provider,
) *VariableProviderStage {
	return NewVariableProviderStageWithVarsAndTurnState(staticVars, variableProviders, nil)
}

// NewVariableProviderStageWithVarsAndTurnState creates a stage that publishes
// the resolved variables onto the supplied TurnState.Variables.
func NewVariableProviderStageWithVarsAndTurnState(
	staticVars map[string]string,
	variableProviders []variables.Provider,
	turnState *TurnState,
) *VariableProviderStage {
	return &VariableProviderStage{
		BaseStage:  NewBaseStage("variable_provider", StageTypeTransform),
		staticVars: staticVars,
		providers:  variableProviders,
		turnState:  turnState,
	}
}

// NewVariableProviderStage creates a variable provider stage.
func NewVariableProviderStage(variableProviders ...variables.Provider) *VariableProviderStage {
	return NewVariableProviderStageWithVars(nil, variableProviders)
}

// Process resolves variables from all providers, publishes them onto
// TurnState.Variables, and forwards elements unchanged.
func (s *VariableProviderStage) Process(
	ctx context.Context,
	input <-chan StreamElement,
	output chan<- StreamElement,
) error {
	defer close(output)

	allVars := make(map[string]string)
	for k, v := range s.staticVars {
		allVars[k] = v
	}
	for _, provider := range s.providers {
		vars, err := provider.Provide(ctx)
		if err != nil {
			logger.Error("Variable provider failed", "provider", provider.Name(), "error", err)
			return fmt.Errorf("variable provider %s failed: %w", provider.Name(), err)
		}
		for k, v := range vars {
			allVars[k] = v
		}
	}

	if s.turnState != nil {
		if s.turnState.Variables == nil {
			s.turnState.Variables = make(map[string]string, len(allVars))
		}
		for k, v := range allVars {
			s.turnState.Variables[k] = v
		}
	}

	for elem := range input {
		select {
		case output <- elem:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	return nil
}

// MediaExternalizerConfig configures media externalization behavior.
type MediaExternalizerConfig struct {
	Enabled         bool
	StorageService  storage.MediaStorageService
	SizeThresholdKB int64
	DefaultPolicy   string
	RunID           string
	SessionID       string
	ConversationID  string
}

// MediaExternalizerStage externalizes large media content to external storage.
//
// When messages contain large inline media (images, audio, video), this stage
// moves the data to external storage and replaces it with a storage reference.
// This reduces memory usage and allows for media lifecycle management.
//
// Behavior:
//   - Skipped if Enabled=false or no StorageService configured
//   - Only externalizes media exceeding SizeThresholdKB (base64 size)
//   - Preserves media.StorageReference if already externalized
//   - Clears media.Data after successful externalization
//
// Configuration:
//   - Enabled: master switch for externalization
//   - SizeThresholdKB: minimum size to externalize (0 = externalize all)
//   - StorageService: where to store media (S3, GCS, local filesystem, etc.)
//   - DefaultPolicy: retention policy name for stored media
//
// This is a Transform stage: each input element produces one output element.
type MediaExternalizerStage struct {
	BaseStage
	config *MediaExternalizerConfig
}

// NewMediaExternalizerStage creates a media externalizer stage.
func NewMediaExternalizerStage(config *MediaExternalizerConfig) *MediaExternalizerStage {
	return &MediaExternalizerStage{
		BaseStage: NewBaseStage("media_externalizer", StageTypeTransform),
		config:    config,
	}
}

// Process externalizes media from messages if they exceed size threshold.
func (s *MediaExternalizerStage) Process(
	ctx context.Context,
	input <-chan StreamElement,
	output chan<- StreamElement,
) error {
	defer close(output)

	// Skip if disabled or no storage service
	if !s.config.Enabled || s.config.StorageService == nil {
		// Pass through without modification
		for elem := range input {
			select {
			case output <- elem:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}

	messageIdx := 0
	for elem := range input {
		// Externalize media in message if present
		if elem.Message != nil {
			if err := s.externalizeMessageMedia(ctx, elem.Message, messageIdx); err != nil {
				logger.Error("Failed to externalize media", "error", err)
				elem.Error = err
			}
			messageIdx++
		}

		// Forward element
		select {
		case output <- elem:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	return nil
}

// externalizeMessageMedia externalizes media from message parts.
func (s *MediaExternalizerStage) externalizeMessageMedia(
	ctx context.Context,
	msg *types.Message,
	messageIdx int,
) error {
	for partIdx := range msg.Parts {
		part := &msg.Parts[partIdx]

		// Skip non-media parts
		if part.Media == nil {
			continue
		}

		// Externalize this media
		if err := s.externalizeMedia(ctx, part.Media, messageIdx, partIdx); err != nil {
			return fmt.Errorf("failed to externalize media at message %d, part %d: %w", messageIdx, partIdx, err)
		}
	}

	return nil
}

// externalizeMedia moves media content to external storage if it exceeds threshold.
//
// Handles two source shapes:
//   - Inline base64 in media.Data — typical of provider responses
//   - On-disk file at media.FilePath — produced by streaming consumers
//     that mirror media into a temp file (e.g. arena's turnAudioMirror)
//     and rely on this stage to copy it into managed storage before the
//     temp file is deleted by the producer's cleanup defer.
//
// In both cases the storage service receives the MediaContent as-is and
// is responsible for reading from whichever source is set; on success
// we replace the source with a StorageReference and clear the inline
// data and FilePath.
func (s *MediaExternalizerStage) externalizeMedia(
	ctx context.Context,
	media *types.MediaContent,
	messageIdx, partIdx int,
) error {
	// Skip if already externalized
	if media.StorageReference != nil {
		return nil
	}

	// Skip if there's no source to externalize
	hasInline := media.Data != nil && *media.Data != ""
	hasFilePath := media.FilePath != nil && *media.FilePath != ""
	if !hasInline && !hasFilePath {
		return nil
	}

	// Check size threshold (inline only — FilePath payloads are
	// typically large by construction, and stat'ing the file just to
	// re-confirm we want to externalize it is unnecessary).
	if hasInline && s.config.SizeThresholdKB > 0 {
		// Estimate size from base64 data (base64 is ~4/3 original size)
		estimatedSizeKB := int64(len(*media.Data) * 3 / 4 / bytesPerKiB)
		if estimatedSizeKB < s.config.SizeThresholdKB {
			// Too small, keep inline
			return nil
		}
	}

	// Build metadata for storage
	metadata := &storage.MediaMetadata{
		RunID:          s.config.RunID,
		SessionID:      s.config.SessionID,
		ConversationID: s.config.ConversationID,
		MessageIdx:     messageIdx,
		PartIdx:        partIdx,
		MIMEType:       media.MIMEType,
		Timestamp:      time.Now(),
		PolicyName:     s.config.DefaultPolicy,
	}

	// Store media
	ref, err := s.config.StorageService.StoreMedia(ctx, media, metadata)
	if err != nil {
		return fmt.Errorf("failed to store media: %w", err)
	}

	// Update media content to reference storage
	refStr := string(ref)
	media.StorageReference = &refStr

	// Clear the original sources — StorageReference is canonical from
	// here on. Clearing FilePath is what makes it safe for the producer
	// to delete its temp file once externalization has run (the typical
	// arena path is: TTS → temp file → externalize → producer cleanup).
	media.Data = nil
	media.FilePath = nil

	// Set size if not already set
	if media.SizeKB == nil && metadata.SizeBytes > 0 {
		sizeKB := metadata.SizeBytes / bytesPerKiB
		media.SizeKB = &sizeKB
	}

	logger.Debug("Externalized media", "message_idx", messageIdx, "part_idx", partIdx, "ref", refStr)

	return nil
}

// TruncationStrategy defines how to handle messages when over token budget.
type TruncationStrategy string

const (
	// TruncateOldest drops oldest messages first
	TruncateOldest TruncationStrategy = "oldest"
	// TruncateLeastRelevant drops least relevant messages (requires embeddings)
	TruncateLeastRelevant TruncationStrategy = "relevance"
	// TruncateSummarize compresses old messages into summaries
	TruncateSummarize TruncationStrategy = "summarize"
	// TruncateFail returns error if over budget
	TruncateFail TruncationStrategy = "fail"
)

// QuerySourceType defines how to construct the relevance query.
type QuerySourceType string

const (
	// QuerySourceLastUser uses the last user message as the query
	QuerySourceLastUser QuerySourceType = "last_user"
	// QuerySourceLastN concatenates the last N messages as the query
	QuerySourceLastN QuerySourceType = "last_n"
	// QuerySourceCustom uses a custom query string
	QuerySourceCustom QuerySourceType = "custom"
)

// RelevanceConfig configures embedding-based relevance truncation.
// Used when TruncationStrategy is TruncateLeastRelevant.
type RelevanceConfig struct {
	// EmbeddingProvider generates embeddings for similarity scoring.
	// Required for relevance-based truncation. With none, truncation fails with an
	// error. If the embedding call fails, truncation falls back to TruncateOldest.
	EmbeddingProvider providers.EmbeddingProvider

	// MinRecentMessages always keeps the N most recent messages
	// regardless of relevance score. Zero or negative means 3.
	MinRecentMessages int

	// AlwaysKeepSystemRole keeps all system role messages regardless of score.
	AlwaysKeepSystemRole bool

	// SimilarityThreshold is the minimum score to consider a message relevant (0.0-1.0).
	// Messages that are not protected and score below it are dropped. Zero disables
	// the threshold.
	SimilarityThreshold float64

	// QuerySource determines what text to compare messages against. Empty
	// means QuerySourceLastUser.
	QuerySource QuerySourceType

	// LastNCount is the number of messages to use when QuerySource is QuerySourceLastN.
	// Zero or negative means 3.
	LastNCount int

	// CustomQuery is the query text when QuerySource is QuerySourceCustom.
	CustomQuery string

	// CacheEmbeddings reuses message embeddings across truncation calls, so a
	// message whose text has not changed is not embedded again. Each call
	// embeds only the texts (messages and query) it has no vector for.
	//
	// Vectors are keyed on a hash of the embedded text plus the embedding
	// provider's ID and model, never on position: an edited message is
	// re-embedded, and a reordered one is not. The cache belongs to the
	// ContextBuilderStage, so it lasts as long as the stage (one conversation in
	// the SDK), and after each call it keeps only that call's vectors, so it
	// never holds more than one truncation's worth. It is safe for concurrent
	// use. False (the zero value) embeds every message on every truncation.
	CacheEmbeddings bool
}

// ContextBuilderPolicy defines token budget and truncation behavior.
type ContextBuilderPolicy struct {
	TokenBudget      int
	ReserveForOutput int
	Strategy         TruncationStrategy
	CacheBreakpoints bool

	// RelevanceConfig for TruncateLeastRelevant strategy.
	// Required when using TruncateLeastRelevant; must include EmbeddingProvider.
	RelevanceConfig *RelevanceConfig

	// Summarizer for TruncateSummarize strategy.
	// When set, messages that exceed the budget are compressed into summaries
	// rather than dropped. Required when using TruncateSummarize.
	Summarizer statestore.Summarizer

	// TokenCounter provides token counting for budget management.
	// If nil, a default heuristic counter is used with ModelFamilyDefault ratio (1.35).
	// Use tokenizer.NewTokenCounterForModel(modelName) to create a model-aware counter.
	TokenCounter tokenizer.TokenCounter
}

// ContextBuilderStage manages token budget and truncates messages if needed.
//
// This stage ensures the conversation context fits within the LLM's token budget
// by applying truncation strategies when messages exceed the limit.
//
// Token budget calculation:
//
//	available = TokenBudget - ReserveForOutput - systemPromptTokens
//
// Truncation strategies (TruncationStrategy):
//   - TruncateOldest: removes oldest messages first (keeps most recent context)
//   - TruncateLeastRelevant: removes least relevant messages (requires RelevanceConfig with EmbeddingProvider)
//   - TruncateSummarize: replaces older messages with a summary from the policy's Summarizer
//     (falls back to TruncateOldest without one)
//   - TruncateFail: returns error if budget exceeded (strict mode)
//
// Whatever the strategy, the truncated history starts at a user message and
// keeps a tool call only with all of its results. When the budget cannot fit
// any user message (the current turn does not fit), the stage returns an
// error rather than send a request with no question in it.
//
// Configuration (ContextBuilderPolicy):
//   - TokenBudget: total tokens allowed (0 = unlimited, pass-through mode)
//   - ReserveForOutput: tokens reserved for LLM response
//   - Strategy: truncation strategy to apply
//   - CacheBreakpoints: enable prompt caching hints
//
// Metadata set on the emitted elements:
//   - Meta.ContextTruncated: true if truncation was applied
//   - Meta.EnableCacheBreakpoints: true if policy.CacheBreakpoints is set
//
// An unrecognized Strategy truncates like TruncateOldest.
//
// This is an Accumulate stage: N input elements produce N (possibly fewer) output elements.
type ContextBuilderStage struct {
	BaseStage
	policy       *ContextBuilderPolicy
	tokenCounter tokenizer.TokenCounter
	// turnState provides the system prompt used for token-budget
	// accounting. Nil-safe (the stage assumes an empty system prompt).
	turnState *TurnState
	// embedCache holds relevance-truncation embeddings between calls when
	// RelevanceConfig.CacheEmbeddings is set.
	embedCache compaction.EmbeddingCache
}

// NewContextBuilderStage creates a context builder stage with no TurnState
// wired. Useful for tests; production callers should use
// NewContextBuilderStageWithTurnState so the system prompt is available
// for token-budget accounting.
func NewContextBuilderStage(policy *ContextBuilderPolicy) *ContextBuilderStage {
	return NewContextBuilderStageWithTurnState(policy, nil)
}

// NewContextBuilderStageWithTurnState creates a context builder stage that
// reads the system prompt from the shared *TurnState.
func NewContextBuilderStageWithTurnState(policy *ContextBuilderPolicy, turnState *TurnState) *ContextBuilderStage {
	// Use provided TokenCounter or default to heuristic counter
	var tc tokenizer.TokenCounter = tokenizer.DefaultTokenCounter
	if policy != nil && policy.TokenCounter != nil {
		tc = policy.TokenCounter
	}

	return &ContextBuilderStage{
		BaseStage:    NewBaseStage("context_builder", StageTypeAccumulate),
		policy:       policy,
		tokenCounter: tc,
		turnState:    turnState,
	}
}

// Process enforces token budget and truncates messages if needed.
func (s *ContextBuilderStage) Process(
	ctx context.Context,
	input <-chan StreamElement,
	output chan<- StreamElement,
) error {
	defer close(output)

	// No policy or unlimited budget - pass through
	if s.policy == nil || s.policy.TokenBudget <= 0 {
		return passThroughElements(ctx, input, output)
	}

	// What tells a composition to go on follows the history it goes on from.
	var resume []StreamElement
	messagesIn := make(chan StreamElement)
	go func() {
		defer close(messagesIn)
		for elem := range input {
			if elem.Meta.ResumeComposition {
				resume = append(resume, elem)
				continue
			}
			messagesIn <- elem
		}
	}()
	if err := s.buildContext(ctx, messagesIn, output); err != nil {
		return err
	}
	for i := range resume {
		if err := core.SendStreamElement(ctx, resume[i], output); err != nil {
			return err
		}
	}
	return nil
}

// buildContext passes on the input's messages, truncated to the token budget.
func (s *ContextBuilderStage) buildContext(
	ctx context.Context, input <-chan StreamElement, output chan<- StreamElement,
) error {
	messages, fromHistory, firstElem, errorSignals := collectContextMessages(input)

	// An upstream stage failed: pass the turn and its error on untouched, with
	// no truncation (which may summarize with a model call).
	if len(errorSignals) > 0 {
		if err := s.emitMessages(ctx, messages, fromHistory, firstElem, output, false); err != nil {
			return err
		}
		return core.ForwardUpstreamErrors(ctx, errorSignals, output)
	}

	systemPrompt := ""
	if s.turnState != nil {
		systemPrompt = s.turnState.SystemPrompt
	}

	// Calculate available budget
	available := s.policy.TokenBudget - s.policy.ReserveForOutput
	systemTokens := s.countTokens(systemPrompt)
	available -= systemTokens

	if available <= 0 {
		return fmt.Errorf("token budget too small: need at least %d for system prompt", systemTokens)
	}

	// Calculate current token usage
	currentTokens := s.countMessagesTokens(messages)

	// If under budget, emit all messages
	if currentTokens <= available {
		logger.Debug("Context under budget", "current", currentTokens, "available", available)
		return s.emitMessages(ctx, messages, fromHistory, firstElem, output, false)
	}

	// Apply truncation strategy. It works on the history without blocked input
	// turns: a strategy that keeps messages one by one (relevance) could keep a
	// blocked user message and drop the canned reply that marks it, and the
	// model would then be sent the blocked request. A summary is model context
	// too, so it is never built from one either.
	truncated, err := s.truncateMessages(ctx, history.ExcludeBlockedInputTurns(messages), available)
	if err != nil {
		return fmt.Errorf("context builder: %w", err)
	}

	logger.Warn("Context truncated", "original", len(messages), "truncated", len(truncated), "strategy", s.policy.Strategy)

	// Emit truncated messages with metadata
	// Truncation drops, reorders and (when summarizing) synthesizes messages, so
	// the collected flags no longer align by index. nil tells emitMessages to read
	// each message's own Source instead.
	return s.emitMessages(ctx, truncated, nil, firstElem, output, true)
}

// passThroughElements forwards every input element unchanged, honoring
// cancellation.
func passThroughElements(ctx context.Context, input <-chan StreamElement, output chan<- StreamElement) error {
	for elem := range input {
		select {
		case output <- elem:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// collectContextMessages drains input, accumulating all messages and keeping
// each one's FromHistory flag. The flag is per-message: history replayed
// upstream carries it, this turn's new messages do not. firstElem is the
// first element seen (nil when input was empty).
func collectContextMessages(
	input <-chan StreamElement,
) (messages []types.Message, fromHistory []bool, firstElem *StreamElement, errorSignals []StreamElement) {
	for elem := range input {
		if core.IsTurnFailureSignal(&elem) {
			errorSignals = append(errorSignals, elem)
			continue
		}
		if firstElem == nil {
			firstElem = &elem
		}

		if elem.Message != nil {
			messages = append(messages, *elem.Message)
			fromHistory = append(fromHistory, elem.Meta.FromHistory)
		}
	}
	return messages, fromHistory, firstElem, errorSignals
}

// emitMessages emits accumulated messages as elements.
//
// fromHistory is index-aligned with messages, or nil when truncation has made
// alignment impossible — see historyFlagAt.
func (s *ContextBuilderStage) emitMessages(
	ctx context.Context,
	messages []types.Message,
	fromHistory []bool,
	metaTemplate *StreamElement,
	output chan<- StreamElement,
	truncated bool,
) error {
	for i := range messages {
		elem := StreamElement{
			Message: &messages[i],
		}
		if metaTemplate != nil {
			elem.Meta = metaTemplate.Meta
		}
		// FromHistory is PER-MESSAGE and must be set AFTER the template copy.
		// The template is the first element seen, which on any conversation
		// with history is a history message — copying its Meta wholesale marked
		// this turn's live messages as history too. CompositionStage skips
		// FromHistory elements, so composition silently stopped executing from
		// turn 2 onward whenever a token budget was configured.
		elem.Meta.FromHistory = s.historyFlagAt(i, messages, fromHistory)

		if truncated {
			elem.Meta.ContextTruncated = true
		}
		if s.policy.CacheBreakpoints {
			elem.Meta.EnableCacheBreakpoints = true
		}

		select {
		case output <- elem:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	return nil
}

// historyFlagAt reports whether the message at i came from persisted history.
//
// Prefers the flag collected from the incoming element, which is exact. When
// flags is nil the messages have been through truncation — which drops,
// reorders and, when summarizing, synthesizes messages — so index alignment is
// gone and the only surviving provenance is the message's own Source. That is
// the same question, and the same predicate, IncrementalSaveStage uses to
// decide which messages are new.
func (s *ContextBuilderStage) historyFlagAt(i int, messages []types.Message, flags []bool) bool {
	if flags != nil {
		return flags[i]
	}
	return !core.IsNewMessage(&messages[i])
}

// countTokens estimates token count using the configured TokenCounter.
// If no counter was configured, uses the default heuristic counter.
func (s *ContextBuilderStage) countTokens(text string) int {
	return s.tokenCounter.CountTokens(text)
}

// countMessagesTokens estimates total tokens for messages.
func (s *ContextBuilderStage) countMessagesTokens(messages []types.Message) int {
	total := 0
	for i := range messages {
		total += s.countMessageTokens(&messages[i])
	}
	return total
}

// truncateMessages applies truncation strategy, then trims the result to a
// history every provider accepts (see wellFormedHistory).
func (s *ContextBuilderStage) truncateMessages(
	ctx context.Context,
	messages []types.Message,
	budget int,
) ([]types.Message, error) {
	var (
		kept []types.Message
		err  error
	)
	switch s.policy.Strategy {
	case TruncateLeastRelevant:
		kept, err = s.truncateByRelevance(ctx, messages, budget)
	case TruncateSummarize:
		kept = s.truncateBySummarization(ctx, messages, budget)
	case TruncateFail:
		return nil, fmt.Errorf("token budget exceeded: have %d, budget %d", s.countMessagesTokens(messages), budget)
	case TruncateOldest:
		kept = s.truncateOldest(messages, budget)
	default: // unrecognized strategies truncate like TruncateOldest
		kept = s.truncateOldest(messages, budget)
	}
	if err != nil {
		return nil, err
	}
	return turnBoundedHistory(messages, kept, budget)
}

// turnBoundedHistory finishes a truncation: it trims kept, the messages a
// strategy chose from messages, to a history every provider accepts (see
// wellFormedHistory). Truncation drops history, never the current turn: a
// request with no user message is rejected by every provider (or, with only
// a summary, asks the model nothing), so when none survives it returns an
// error saying the budget is too small instead.
//
// A history with no user message at all (one that opens on the assistant)
// has no turn to open on, so only its tool exchanges are paired; it fails
// when nothing but system messages would be left.
func turnBoundedHistory(messages, kept []types.Message, budget int) ([]types.Message, error) {
	if !hasUserMessage(messages) {
		out := pairToolExchanges(kept)
		if hasConversationMessage(messages) && !hasConversationMessage(out) {
			return nil, budgetTooSmallForTurn(budget)
		}
		return out, nil
	}
	out := wellFormedHistory(kept)
	if !hasUserMessage(out) {
		return nil, budgetTooSmallForTurn(budget)
	}
	return out, nil
}

// budgetTooSmallForTurn is the error for a budget that fits none of the
// current turn.
func budgetTooSmallForTurn(budget int) error {
	return fmt.Errorf("token budget exceeded: budget %d is too small for the current turn "+
		"(its user message and the tool calls and results that follow it)", budget)
}

// hasConversationMessage reports whether any message is not a system message.
func hasConversationMessage(messages []types.Message) bool {
	for i := range messages {
		if messages[i].Role != core.RoleSystem {
			return true
		}
	}
	return false
}

// hasUserMessage reports whether any message is a user message.
func hasUserMessage(messages []types.Message) bool {
	for i := range messages {
		if isUserTurn(&messages[i]) {
			return true
		}
	}
	return false
}

// wellFormedHistory removes what truncation can leave behind that providers
// reject:
//
//   - a tool result whose tool call was dropped (Claude, OpenAI, Gemini and
//     Bedrock all 400 on it), and an assistant tool call missing any of its
//     results (Claude and OpenAI 400 on that too);
//   - non-system messages ahead of the first user turn. A history that opens
//     on an assistant tool call is rejected by Gemini ("function call turn
//     comes immediately after a user turn"), and one that opens on an
//     assistant reply puts words in the model's mouth with no question.
//
// It only ever drops messages, so the result stays within the budget the
// strategy chose for.
func wellFormedHistory(messages []types.Message) []types.Message {
	// Open on a user turn first, so a call dropped here cannot vouch for a
	// later result that reuses its ID.
	opened := make([]types.Message, 0, len(messages))
	seenUser := false
	for i := range messages {
		m := &messages[i]
		if !seenUser && m.Role != core.RoleSystem && !isUserTurn(m) {
			continue
		}
		seenUser = seenUser || isUserTurn(m)
		opened = append(opened, *m)
	}
	return pairToolExchanges(opened)
}

// pairToolExchanges drops each assistant tool call missing any of its
// results, then each tool result whose call is not kept.
func pairToolExchanges(messages []types.Message) []types.Message {
	paired, callIDs := dropUnansweredCalls(messages)
	out := make([]types.Message, 0, len(paired))
	for i := range paired {
		if paired[i].ToolResult != nil && !callIDs[paired[i].ToolResult.ID] {
			continue
		}
		out = append(out, paired[i])
	}
	return out
}

// dropUnansweredCalls drops each assistant message with a tool call that has
// no result among messages, and returns the rest with the IDs of the calls
// they make. One that holds a paused composition is kept: its run goes on with
// the answers there are.
func dropUnansweredCalls(messages []types.Message) (kept []types.Message, callIDs map[string]bool) {
	resultIDs := make(map[string]bool)
	for i := range messages {
		if messages[i].ToolResult != nil {
			resultIDs[messages[i].ToolResult.ID] = true
		}
	}
	callIDs = make(map[string]bool)
	kept = make([]types.Message, 0, len(messages))
	for i := range messages {
		if messages[i].Meta[types.MetaCompositionRun] == nil && !allCallsAnswered(messages[i].ToolCalls, resultIDs) {
			continue
		}
		for _, tc := range messages[i].ToolCalls {
			callIDs[tc.ID] = true
		}
		kept = append(kept, messages[i])
	}
	return kept, callIDs
}

// isUserTurn reports whether m opens a turn. Tool results carry the "tool"
// role, so a user message is always the start of one.
func isUserTurn(m *types.Message) bool {
	return m.Role == core.RoleUser
}

// allCallsAnswered reports whether every call has a result in resultIDs.
func allCallsAnswered(calls []types.MessageToolCall, resultIDs map[string]bool) bool {
	for _, tc := range calls {
		if !resultIDs[tc.ID] {
			return false
		}
	}
	return true
}

// truncateOldest keeps most recent messages that fit budget.
func (s *ContextBuilderStage) truncateOldest(messages []types.Message, budget int) []types.Message {
	var result []types.Message
	used := 0

	// Start from most recent, work backwards, collecting in reverse order
	for i := len(messages) - 1; i >= 0; i-- {
		msg := messages[i]
		msgTokens := s.countMessageTokens(&msg)
		if used+msgTokens > budget {
			break
		}

		result = append(result, msg)
		used += msgTokens
	}

	// Reverse to restore original order (oldest first)
	for i, j := 0, len(result)-1; i < j; i, j = i+1, j-1 {
		result[i], result[j] = result[j], result[i]
	}

	return result
}

// truncateBySummarization compresses old messages into a summary to fit within budget.
// Keeps the most recent messages and replaces older ones with a summary message.
// Falls back to truncateOldest if no Summarizer is configured.
func (s *ContextBuilderStage) truncateBySummarization(
	ctx context.Context,
	messages []types.Message,
	budget int,
) []types.Message {
	if s.policy.Summarizer == nil {
		logger.Warn("TruncateSummarize requires a Summarizer; falling back to TruncateOldest")
		return s.truncateOldest(messages, budget)
	}

	// Keep as many recent messages as fit in half the budget (leave room for summary)
	halfBudget := budget / 2 //nolint:mnd // split budget evenly between summary and recent messages
	var kept []types.Message
	keptTokens := 0
	splitIdx := len(messages) // index where we start keeping messages

	for i := len(messages) - 1; i >= 0; i-- {
		msgTokens := s.countMessageTokens(&messages[i])
		if keptTokens+msgTokens > halfBudget {
			splitIdx = i + 1
			break
		}
		kept = append([]types.Message{messages[i]}, kept...)
		keptTokens += msgTokens
		if i == 0 {
			splitIdx = 0
		}
	}

	// If all messages fit in half budget, no summarization needed
	if splitIdx == 0 {
		return messages
	}

	// Keep whole turns: fold the replies and tool messages that open the kept
	// tail into the summary, so the kept messages start on a user turn.
	for splitIdx < len(messages) && !isUserTurn(&messages[splitIdx]) {
		splitIdx++
	}
	kept = messages[splitIdx:]

	// Summarize older messages
	toSummarize := messages[:splitIdx]
	summaryContent, err := s.policy.Summarizer.Summarize(ctx, toSummarize)
	if err != nil {
		// Fall back to truncation on summarization failure
		logger.Warn("Summarization failed, falling back to TruncateOldest", "error", err)
		return s.truncateOldest(messages, budget)
	}

	// Build result: summary message + kept recent messages
	summaryMsg := types.Message{
		Role:    core.RoleSystem,
		Content: fmt.Sprintf("[Summary of %d earlier messages]: %s", len(toSummarize), summaryContent),
		Source:  core.SourceSummary,
	}

	result := make([]types.Message, 0, 1+len(kept))
	result = append(result, summaryMsg)
	result = append(result, kept...)

	// Verify result fits budget; if not, truncate further
	resultTokens := s.countMessagesTokens(result)
	if resultTokens > budget {
		return s.truncateOldest(result, budget)
	}

	return result
}

// truncateByRelevance removes least relevant messages based on embedding similarity.
// It returns an error if no EmbeddingProvider is configured; with one, it
// falls back to truncateOldest when there is no query or embedding fails.
func (s *ContextBuilderStage) truncateByRelevance(
	ctx context.Context,
	messages []types.Message,
	budget int,
) ([]types.Message, error) {
	cfg := s.policy.RelevanceConfig

	// Require embedding provider for relevance-based truncation
	if cfg == nil || cfg.EmbeddingProvider == nil {
		return nil, fmt.Errorf(
			"strategy %q requires RelevanceConfig with EmbeddingProvider; use %q instead",
			TruncateLeastRelevant, TruncateOldest)
	}

	// Default configuration values
	minRecent := cfg.MinRecentMessages
	if minRecent <= 0 {
		minRecent = 3
	}

	// Build the query text based on QuerySource
	queryText := s.buildRelevanceQuery(messages, cfg)
	if queryText == "" {
		logger.Warn("Empty relevance query, falling back to oldest strategy")
		return s.truncateOldest(messages, budget), nil
	}

	// Build scored messages with token counts and protection flags
	scored := s.buildScoredMessages(messages, minRecent, cfg.AlwaysKeepSystemRole)

	// Get embeddings for all message texts plus the query
	texts := make([]string, 0, len(messages)+1)
	texts = append(texts, queryText) // Query at index 0
	for i := range scored {
		texts = append(texts, s.extractMessageText(&scored[i].Message))
	}

	// Generate embeddings (reusing cached ones when CacheEmbeddings is set)
	embeddings, err := s.embedTexts(ctx, cfg, texts)
	if err != nil {
		logger.Error("Embedding failed, falling back to oldest", "error", err)
		return s.truncateOldest(messages, budget), nil
	}

	// Compute similarity scores (query embedding is at index 0)
	queryEmbedding := embeddings[0]
	for i := range scored {
		messageEmbedding := embeddings[i+1] // +1 to skip query
		scored[i].Score = CosineSimilarity(queryEmbedding, messageEmbedding)
	}

	// Select messages to keep based on relevance and budget
	return s.selectByRelevance(scored, budget, cfg.SimilarityThreshold), nil
}

// embedTexts returns one vector per text, in order. Without caching it makes a
// single Embed call for every text. With caching it embeds only the texts
// whose vectors the previous call did not already hold, then keeps this
// call's vectors for the next one.
func (s *ContextBuilderStage) embedTexts(
	ctx context.Context,
	cfg *RelevanceConfig,
	texts []string,
) ([][]float32, error) {
	if !cfg.CacheEmbeddings {
		return compaction.EmbedAll(ctx, cfg.EmbeddingProvider, texts)
	}
	return s.embedCache.Embed(ctx, cfg.EmbeddingProvider, texts)
}

// buildRelevanceQuery constructs the query text for relevance comparison.
func (s *ContextBuilderStage) buildRelevanceQuery(
	messages []types.Message,
	cfg *RelevanceConfig,
) string {
	switch cfg.QuerySource {
	case QuerySourceCustom:
		return cfg.CustomQuery

	case QuerySourceLastN:
		lastN := cfg.LastNCount
		if lastN <= 0 {
			lastN = 3
		}
		start := len(messages) - lastN
		if start < 0 {
			start = 0
		}
		var parts []string
		for i := start; i < len(messages); i++ {
			parts = append(parts, s.extractMessageText(&messages[i]))
		}
		return strings.Join(parts, " ")

	case QuerySourceLastUser, "":
		// Use last user message as query (the default)
		for i := len(messages) - 1; i >= 0; i-- {
			if messages[i].Role == core.RoleUser {
				return s.extractMessageText(&messages[i])
			}
		}
		// No user message found, use last message
		if len(messages) > 0 {
			return s.extractMessageText(&messages[len(messages)-1])
		}
	}
	return ""
}

// buildScoredMessages creates ScoredMessage entries with protection flags.
func (s *ContextBuilderStage) buildScoredMessages(
	messages []types.Message,
	minRecent int,
	keepSystemRole bool,
) []ScoredMessage {
	scored := make([]ScoredMessage, len(messages))

	for i := range messages {
		scored[i] = ScoredMessage{
			Index:      i,
			Message:    messages[i],
			TokenCount: s.countMessageTokens(&messages[i]),
		}

		// Mark as protected if system role and keepSystemRole is true
		if keepSystemRole && messages[i].Role == core.RoleSystem {
			scored[i].IsProtected = true
		}

		// Mark most recent messages as protected
		if i >= len(messages)-minRecent {
			scored[i].IsProtected = true
		}
	}

	return scored
}

// mediaCounter is a TokenCounter that counts images, documents, audio and video too, as
// tokenizer.HeuristicTokenCounter does.
type mediaCounter interface {
	CountMedia(msg *types.Message) int
}

// countMessageTokens counts tokens for a single message.
func (s *ContextBuilderStage) countMessageTokens(msg *types.Message) int {
	tokens := s.countTokens(msg.GetContent())
	if counter, ok := s.tokenCounter.(mediaCounter); ok {
		tokens += counter.CountMedia(msg)
	}
	for _, tc := range msg.ToolCalls {
		tokens += s.countTokens(string(tc.Args))
	}
	return tokens
}

// extractMessageText gets the text content from a message for embedding.
func (s *ContextBuilderStage) extractMessageText(msg *types.Message) string {
	if msg.Content != "" {
		return msg.Content
	}

	// Try parts if Content is empty
	var parts []string
	for _, part := range msg.Parts {
		if part.Text != nil && *part.Text != "" {
			parts = append(parts, *part.Text)
		}
	}
	return strings.Join(parts, " ")
}

// selectByRelevance selects messages to keep based on relevance scores and budget.
// Protected messages are always kept. Remaining budget is filled by highest-scoring messages.
func (s *ContextBuilderStage) selectByRelevance(
	scored []ScoredMessage,
	budget int,
	threshold float64,
) []types.Message {
	protected, candidates := s.separateProtectedMessages(scored)
	protectedTokens := s.sumTokens(protected)

	// If protected messages already exceed budget, fall back to keeping most recent
	if protectedTokens > budget {
		return s.selectMostRecentProtected(protected, budget)
	}

	// Select candidates by score within remaining budget
	remainingBudget := budget - protectedTokens
	selected := s.selectCandidatesByScore(candidates, remainingBudget, threshold)

	// Combine and sort by original index
	return s.combineAndSort(protected, selected)
}

// separateProtectedMessages splits scored messages into protected and candidate slices.
func (s *ContextBuilderStage) separateProtectedMessages(
	scored []ScoredMessage,
) (protected, candidates []ScoredMessage) {
	for i := range scored {
		if scored[i].IsProtected {
			protected = append(protected, scored[i])
		} else {
			candidates = append(candidates, scored[i])
		}
	}
	return protected, candidates
}

// sumTokens calculates total tokens for a slice of scored messages.
func (s *ContextBuilderStage) sumTokens(messages []ScoredMessage) int {
	total := 0
	for i := range messages {
		total += messages[i].TokenCount
	}
	return total
}

// selectMostRecentProtected handles edge case where protected messages exceed budget.
func (s *ContextBuilderStage) selectMostRecentProtected(
	protected []ScoredMessage,
	budget int,
) []types.Message {
	logger.Warn("Protected messages exceed budget, keeping most recent only")

	// Sort by index descending (most recent first)
	sort.Sort(sort.Reverse(ByOriginalIndex(protected)))

	var result []types.Message
	used := 0
	for i := range protected {
		if used+protected[i].TokenCount <= budget {
			result = append(result, protected[i].Message)
			used += protected[i].TokenCount
		}
	}
	return result
}

// selectCandidatesByScore selects highest-scoring candidates within budget.
func (s *ContextBuilderStage) selectCandidatesByScore(
	candidates []ScoredMessage,
	budget int,
	threshold float64,
) []ScoredMessage {
	sort.Sort(ScoredMessages(candidates))

	var selected []ScoredMessage
	usedTokens := 0
	for i := range candidates {
		if threshold > 0 && candidates[i].Score < threshold {
			continue
		}
		if usedTokens+candidates[i].TokenCount <= budget {
			selected = append(selected, candidates[i])
			usedTokens += candidates[i].TokenCount
		}
	}
	return selected
}

// combineAndSort merges protected and selected messages, sorts by original index.
func (s *ContextBuilderStage) combineAndSort(
	protected, selected []ScoredMessage,
) []types.Message {
	allSelected := make([]ScoredMessage, 0, len(protected)+len(selected))
	allSelected = append(allSelected, protected...)
	allSelected = append(allSelected, selected...)
	sort.Sort(ByOriginalIndex(allSelected))

	result := make([]types.Message, len(allSelected))
	for i := range allSelected {
		result[i] = allSelected[i].Message
	}

	logger.Debug("Relevance truncation complete",
		"protected", len(protected),
		"selected", len(selected),
		"total", len(result),
	)
	return result
}
