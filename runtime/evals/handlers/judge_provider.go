// Package handlers provides eval type handler implementations.
package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

const (
	// defaultJudgeSystemPrompt is the system prompt used when no custom prompt is provided.
	defaultJudgeSystemPrompt = "You are an evaluation judge. Evaluate the following content " +
		"and respond with a JSON object containing: " +
		"\"passed\" (boolean), \"score\" (float 0-1), and \"reasoning\" (string)."

	// judgeMaxTokens is the maximum token limit for judge LLM calls.
	judgeMaxTokens = 1024

	// defaultPassThreshold is the score threshold used as the fallback
	// when the judge model didn't include an explicit `passed` field in
	// its response. Threshold judgment proper lives on the
	// `type: assertion` wrapper, not here.
	defaultPassThreshold = 0.5
)

// JudgeProvider abstracts LLM access for judge-based evaluations.
// Arena, SDK, and eval workers each provide their own implementation
// wiring their respective provider infrastructure.
type JudgeProvider interface {
	// Judge sends the evaluation prompt to an LLM and returns
	// the parsed verdict. Implementations handle provider selection,
	// prompt formatting, and response parsing.
	Judge(ctx context.Context, opts JudgeOpts) (*JudgeResult, error)
}

// parseJudgeResponse parses the LLM judge response into a JudgeResult.
// The handler emits Score = jr.Score as a pure eval primitive; threshold
// judgment lives on the `type: assertion` wrapper, not here. We still
// record jr.Passed when the model returned it so consumers that inspect
// Details can see the model's own opinion alongside the score.
//
// A response that cannot be read is an ERROR, not a measurement. It used to
// return Score 0.5 (the pass threshold), Passed true and a nil error, so the
// runner recorded a judge that could not be read as one that scored exactly
// half — a fabricated number that reached gauges and anything gating on score,
// with only a Reasoning string as evidence and nothing acting on it (#1882).
//
// The likeliest trigger is a rubric: Score is a float64, so a judge asked for
// per-dimension scores answers with an object and the unmarshal fails outright.
func parseJudgeResponse(raw string) (*JudgeResult, error) {
	var parsed struct {
		Passed    *bool   `json:"passed"`
		Score     float64 `json:"score"`
		Reasoning string  `json:"reasoning"`
	}

	// Extract JSON from response (might be wrapped in markdown)
	jsonStr := raw
	if idx := strings.Index(raw, "{"); idx >= 0 {
		if end := strings.LastIndex(raw, "}"); end >= idx {
			jsonStr = raw[idx : end+1]
		}
	}

	if err := json.Unmarshal([]byte(jsonStr), &parsed); err != nil {
		return nil, fmt.Errorf("judge response could not be parsed: %w (raw: %s)",
			err, truncateForError(raw))
	}

	result := &JudgeResult{
		Score:     parsed.Score,
		Reasoning: parsed.Reasoning,
		Raw:       raw,
		Metrics:   judgeDimensions(jsonStr),
	}

	// Honor the model's explicit verdict when present; otherwise fall
	// back to the default pass threshold (kept for reporting only —
	// EvalResult.Score carries the raw signal to the wrapper).
	if parsed.Passed != nil {
		result.Passed = *parsed.Passed
	} else {
		result.Passed = parsed.Score >= defaultPassThreshold
	}

	return result, nil
}

// judgeDimensions collects the top-level numeric fields of a judge response
// other than score, so a rubric judged once yields every dimension. Anything
// that is not a number (passed, reasoning, nested objects) is not a dimension.
// The names are the model's own and untrusted; the metrics collector bounds
// them on export.
func judgeDimensions(jsonStr string) map[string]float64 {
	var fields map[string]any
	if err := json.Unmarshal([]byte(jsonStr), &fields); err != nil {
		return nil
	}
	var dims map[string]float64
	for name, v := range fields {
		n, ok := v.(float64)
		if !ok || name == resultFieldScore {
			continue
		}
		if dims == nil {
			dims = make(map[string]float64)
		}
		dims[name] = n
	}
	return dims
}

// JudgeOpts configures a judge evaluation request.
type JudgeOpts struct {
	// Content is the text being evaluated (assistant response or full conversation).
	Content string

	// Criteria describes what the judge should evaluate (e.g. "Is the response helpful?").
	Criteria string

	// Rubric provides detailed scoring guidance (optional).
	Rubric string

	// Model is not read: a provider takes no per-call model, so a judge grades
	// with the model of the provider it is bound to. The judge handlers reject
	// a `model` param rather than ignore it. Bind a different provider to
	// change the judge's model.
	Model string

	// SystemPrompt overrides the default judge system prompt (optional).
	SystemPrompt string

	// Extra holds additional parameters for provider-specific features: the
	// check's `extra` param. The built-in judges send it as the prediction
	// request's Metadata.
	Extra map[string]any

	// Emitter is an optional event emitter for provider call telemetry.
	Emitter *events.Emitter
}

// JudgeResult captures the output of an LLM judge evaluation.
type JudgeResult struct {
	// Passed indicates whether the content met the evaluation criteria.
	Passed bool

	// Score is the numerical score assigned by the judge (typically 0.0-1.0).
	Score float64

	// Reasoning explains the judge's evaluation.
	Reasoning string

	// Raw is the unprocessed LLM response text.
	Raw string

	// Metrics are the numeric fields the judge returned besides score — a
	// rubric's per-dimension scores from the same single judgement.
	Metrics map[string]float64
}

// SpecJudgeProvider implements JudgeProvider by creating a provider
// from a ProviderSpec. This is the standard implementation used by
// Arena and any caller that has judge targets as ProviderSpecs.
type SpecJudgeProvider struct {
	spec *providers.ProviderSpec
}

// NewSpecJudgeProvider creates a JudgeProvider from a provider spec.
func NewSpecJudgeProvider(spec *providers.ProviderSpec) *SpecJudgeProvider {
	return &SpecJudgeProvider{spec: spec}
}

// Judge creates a provider from the spec, sends the evaluation prompt,
// and parses the verdict. Emits ProviderCallStarted/Completed/Failed
// events if an emitter is set on opts. JudgeOpts is passed by value
// intentionally for simplicity.
func (sp *SpecJudgeProvider) Judge(ctx context.Context, opts JudgeOpts) (*JudgeResult, error) {
	provider, err := providers.CreateProviderFromSpec(*sp.spec)
	if err != nil {
		return nil, fmt.Errorf("create judge provider: %w", err)
	}
	defer provider.Close()

	return judgeWithProvider(ctx, provider, opts)
}

// ProviderJudge implements JudgeProvider over a provider the HOST already
// supplied and owns — the conversation's judge from a pack `requires` entry,
// say. Unlike SpecJudgeProvider it builds nothing and closes nothing: the
// caller's provider outlives any one evaluation.
//
// This is the piece judge-backed guardrails were missing. A pack declares the
// judge it needs, the host resolves it to a concrete provider, and this carries
// that provider into the eval path (#1996).
type ProviderJudge struct {
	provider providers.Provider
}

// NewProviderJudge wraps a live provider as a JudgeProvider. A nil provider
// yields nil so callers can pass a lookup result straight through.
func NewProviderJudge(p providers.Provider) *ProviderJudge {
	if p == nil {
		return nil
	}
	return &ProviderJudge{provider: p}
}

// Judge sends the evaluation prompt to the host's provider and parses the
// verdict.
func (pj *ProviderJudge) Judge(ctx context.Context, opts JudgeOpts) (*JudgeResult, error) {
	if pj == nil || pj.provider == nil {
		return nil, fmt.Errorf("judge provider is not configured")
	}
	return judgeWithProvider(ctx, pj.provider, opts)
}

// ID reports the id of the provider grading with this judge, for callers that
// log or attribute the judging cost to something other than the agent.
func (pj *ProviderJudge) ID() string {
	if pj == nil || pj.provider == nil {
		return ""
	}
	return pj.provider.ID()
}

// Model reports the model this judge grades with.
func (pj *ProviderJudge) Model() string {
	if pj == nil || pj.provider == nil {
		return ""
	}
	return pj.provider.Model()
}

// Batched reports whether the judge's calls are sent in batches (providers.Batched).
func (pj *ProviderJudge) Batched() bool {
	if pj == nil {
		return false
	}
	_, batched := pj.provider.(providers.Batched)
	return batched
}

// Ensure ProviderJudge implements JudgeProvider.
var _ JudgeProvider = (*ProviderJudge)(nil)

// judgeWithProvider runs one judging call against an already-built provider.
// Shared by both implementations so a spec-built judge and a host-supplied one
// send the same prompt, at the same temperature, and emit the same events —
// otherwise the two paths could disagree about what a score means.
func judgeWithProvider(
	ctx context.Context, provider providers.Provider, opts JudgeOpts,
) (*JudgeResult, error) {
	systemPrompt := opts.SystemPrompt
	if systemPrompt == "" {
		systemPrompt = defaultJudgeSystemPrompt
	}

	userContent := fmt.Sprintf(
		"Content to evaluate:\n%s\n\nCriteria: %s",
		opts.Content, opts.Criteria,
	)
	if opts.Rubric != "" {
		userContent += fmt.Sprintf("\n\nRubric: %s", opts.Rubric)
	}

	userMsg := types.Message{Role: "user"}
	userMsg.AddTextPart(userContent)

	// Checks run at the same time, so a call's events carry its ID.
	callID := uuid.NewString()

	// Emit provider call started
	if opts.Emitter != nil {
		opts.Emitter.ProviderCallStartedCtx(ctx, &events.ProviderCallStartedData{
			Provider: provider.ID(), Model: provider.Model(), MessageCount: 1,
			Source: events.SourceJudge, CallID: callID,
		})
	}

	startTime := time.Now()
	resp, err := provider.Predict(ctx, providers.PredictionRequest{
		System:         systemPrompt,
		Messages:       []types.Message{userMsg},
		Temperature:    0.0,
		TemperatureSet: true, // deterministic grading: 0, not the provider's default
		MaxTokens:      judgeMaxTokens,
		Metadata:       opts.Extra,
	})
	duration := time.Since(startTime)

	if err != nil {
		if opts.Emitter != nil {
			opts.Emitter.ProviderCallFailedCtx(ctx, &events.ProviderCallFailedData{
				Provider: provider.ID(),
				Model:    provider.Model(),
				Error:    err,
				Duration: duration,
				Source:   events.SourceJudge,
				CallID:   callID,
			})
		}
		return nil, fmt.Errorf("judge predict failed: %w", err)
	}

	// Emit provider call completed
	if opts.Emitter != nil {
		completedData := &events.ProviderCallCompletedData{
			Provider: provider.ID(),
			Model:    provider.Model(),
			Duration: duration,
			Source:   events.SourceJudge,
			CallID:   callID,
		}
		if resp.CostInfo != nil {
			completedData.InputTokens = resp.CostInfo.InputTokens
			completedData.OutputTokens = resp.CostInfo.OutputTokens
			completedData.CachedTokens = resp.CostInfo.CachedTokens
			completedData.CacheWriteTokens = resp.CostInfo.CacheWriteTokens()
			completedData.Cost = resp.CostInfo.TotalCost
		}
		opts.Emitter.ProviderCallCompletedCtx(ctx, completedData)
	}

	return parseJudgeResponse(resp.Content)
}

// Ensure SpecJudgeProvider implements JudgeProvider.
var _ JudgeProvider = (*SpecJudgeProvider)(nil)

// truncateForError bounds a raw judge response so a parse failure names what
// came back without pasting an entire model reply into a log line.
func truncateForError(raw string) string {
	const maxRawInError = 200
	if len(raw) <= maxRawInError {
		return raw
	}
	return raw[:maxRawInError] + "…"
}
