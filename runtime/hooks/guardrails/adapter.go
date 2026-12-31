package guardrails

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/AltairaLabs/PromptKit/runtime/v2/inference"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/evals/handlers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Aliases of the canonical direction constants, retained for existing callers.
// See runtime/hooks for what each value means; the vocabulary lives there so
// the pipeline stage need not import a concrete hook implementation to tag a
// firing.
const (
	DirectionInput  = hooks.DirectionInput
	DirectionOutput = hooks.DirectionOutput
	DirectionBoth   = hooks.DirectionBoth
)

// roleUser is the message role an input guardrail gates on.
const roleUser = "user"

// Decision metadata "reason" values for a guardrail that failed closed on a
// raw handler error or timeout rather than a scored result. Shared between
// enforcedFailure (a handler that bubbles its own error) and evaluateMessage
// (a handler, like TopicPolicyHandler, that absorbs the same failure into a
// scored EvalResult instead) so both paths tag a timeout identically.
const (
	reasonTimeout = "timeout"
	reasonError   = "error"
)

// metadataKeyValidatorType is the decision metadata key naming the eval type
// that fired.
const metadataKeyValidatorType = "validator_type"

// lastUserTurn returns the trailing user message an input guardrail gates on.
// ok is false when there is no trailing user message: BeforeCall runs once per
// round inside the tool loop, and rounds after the first end in a tool-result
// (or assistant) message rather than new user input. What the runtime tells a
// model, such as the output of an exit gate, is no user's either. Single-sourced so the
// eval-backed adapter and the func-backed guardrail cannot drift apart.
func lastUserTurn(msgs []types.Message) (types.Message, bool) {
	if len(msgs) == 0 {
		return types.Message{}, false
	}
	last := msgs[len(msgs)-1]
	if last.Role != roleUser || last.FromRuntime() {
		return types.Message{}, false
	}
	return last, true
}

// turnIndexOf reads the turn from an eval context, tolerating a nil one.
// OnChunk and direct test construction both reach evaluate paths without a
// fully built context, and a missing turn must not panic a guardrail.
func turnIndexOf(evalCtx *evals.EvalContext) int {
	if evalCtx == nil {
		return 0
	}
	return evalCtx.TurnIndex
}

// GuardrailHookAdapter wraps an evals.EvalTypeHandler as a hooks.ProviderHook.
// This bridges the unified eval system to the pipeline's hook infrastructure,
// allowing any registered eval handler to be used as a guardrail.
//
// Guardrails always enforce: on a hit the adapter returns an Enforced decision
// carrying the text that replaces the judged text (truncated or replaced) in
// Decision.Content, so the pipeline continues. AfterCall and OnChunk also
// rewrite the response or chunk they were given, for callers that read it.
// If you want observe-only behavior, declare an eval — not a guardrail — and
// assert on it in scenarios.
type GuardrailHookAdapter struct {
	handler   evals.EvalTypeHandler
	evalType  string
	params    map[string]any
	direction string // "input" | "output" | "both"
	message   string // User-facing message when content is blocked

	// messageTemplate is the message_template param: a message that the pipeline fills in
	// when the guardrail fires (hooks.Decision.MessageTemplate).
	messageTemplate string

	// emitter reports the validation lifecycle. Optional: a guardrail built
	// without one behaves exactly as before, silently. Atomic because the
	// branches of a parallel composition step share the adapter: each
	// branch's provider stage sets it while another evaluates.
	emitter atomic.Pointer[events.Emitter]

	// judge is the LLM judge a judge-backed handler evaluates through, seeded
	// into the eval context's metadata on every call. Nil for handlers that do
	// not need one; a handler that DOES need one is refused at construction
	// (ErrGuardrailNeedsJudge), so this is never nil where it is required.
	judge handlers.JudgeProvider

	// evalTimeout bounds handler.Eval (see evaluateMessage). Zero or unset
	// falls back to evals.DefaultEvalTimeout via evalTimeoutOrDefault — set via
	// WithEvalTimeout (construction) or SetEvalTimeout (post-construction, for
	// a hook the SDK built before the host's timeout preference was known).
	evalTimeout time.Duration

	// declaration is the pack's definition of this validator, reported on
	// validation events. Nil for a guardrail not declared in a pack.
	declaration *packspec.Validator

	// mediaStorage is the media storage stored media resolve through, handed
	// to the handler on its eval context. Nil when the host gave none.
	mediaStorage storage.MediaStorageService

	// streamHold is how much of a streamed reply the guardrail holds back
	// (stream_hold), and streamHoldTimeout its stream_hold_timeout: the bound
	// on each partial-reply judgment, zero for the host's.
	streamHold        hooks.StreamHoldMode
	streamHoldTimeout time.Duration

	// defaultMin is the min_score applied when the validator sets neither
	// min_score nor max_score: the check's own default
	// (evals.GuardrailDefaultMin), or nil for 1.0.
	defaultMin *float64
}

// SetEvalTimeout overrides the bound on handler.Eval calls, for a host that
// needs longer than evals.DefaultEvalTimeout (a slow-judge deployment) or
// wants a shorter one (tests exercising the timeout path itself). d <= 0
// restores the default. Mirrors SetEmitter: both exist because the SDK builds
// a guardrail before some of its own configuration is fully known —
// SetEmitter for the conversation's emitter, this for a host-wide guardrail
// timeout applied after WithGuardrail specs are built.
func (a *GuardrailHookAdapter) SetEvalTimeout(d time.Duration) { a.evalTimeout = d }

// SetMediaStorage sets the media storage the guardrail's handlers read stored
// media through, for a guardrail built before the host's media storage was
// known; see WithMediaStorage.
func (a *GuardrailHookAdapter) SetMediaStorage(store storage.MediaStorageService) {
	a.mediaStorage = store
}

// evalContext is the eval context a guardrail judges content in: the
// guardrail form built from msgs (evals.BuildGuardrailEvalContext), with the
// fields the message history cannot give taken from the hook request, when
// there is one, and the guardrail's media storage.
func (a *GuardrailHookAdapter) evalContext(
	req *hooks.ProviderRequest, msgs []types.Message, content string, metadata map[string]any,
) *evals.EvalContext {
	evalCtx := evals.BuildGuardrailEvalContext(msgs, content, metadata)
	if req != nil {
		evalCtx.TurnIndex = req.TurnIndex
		evalCtx.Caller = req.Caller
	}
	evalCtx.MediaStorage = a.mediaStorage
	return evalCtx
}

// TimeoutSettable is implemented by every guardrail hook this package builds —
// eval-backed and func-backed alike — so a host applies one guardrail timeout
// (sdk.WithGuardrailTimeout) to all of them.
type TimeoutSettable interface {
	SetEvalTimeout(d time.Duration)
}

var (
	_ TimeoutSettable = (*GuardrailHookAdapter)(nil)
	_ TimeoutSettable = (*funcGuardrail)(nil)
)

// evalTimeoutOrDefault returns the configured bound on handler.Eval, or
// evals.DefaultEvalTimeout when none was set.
func (a *GuardrailHookAdapter) evalTimeoutOrDefault() time.Duration {
	return timeoutOrDefault(a.evalTimeout)
}

// timeoutOrDefault returns d, or evals.DefaultEvalTimeout when d is unset.
func timeoutOrDefault(d time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return evals.DefaultEvalTimeout
}

// withJudge seeds the host's judge into eval metadata under the key the
// judge-backed handlers read. This is the producer half of #1996: the key was
// set in exactly one place before, the offline Evaluate() path, so the same
// handler declared as a guardrail found nothing there.
func (a *GuardrailHookAdapter) withJudge(metadata map[string]any) map[string]any {
	if a.judge == nil {
		return metadata
	}
	if metadata == nil {
		metadata = map[string]any{}
	}
	metadata["judge_provider"] = a.judge
	return metadata
}

// Compile-time interface checks.
var (
	_ hooks.ProviderHook            = (*GuardrailHookAdapter)(nil)
	_ hooks.ChunkInterceptor        = (*GuardrailHookAdapter)(nil)
	_ hooks.ChunkRequestInterceptor = (*GuardrailHookAdapter)(nil)
	_ hooks.EmitterAware            = (*GuardrailHookAdapter)(nil)
	_ hooks.IndependentHook         = (*GuardrailHookAdapter)(nil)
)

// SetEmitter implements hooks.EmitterAware. The provider stage calls this with
// the conversation's emitter, which is the only path by which a pack-compiled
// guardrail becomes observable — WithEmitter covers direct construction.
func (a *GuardrailHookAdapter) SetEmitter(e *events.Emitter) { a.emitter.Store(e) }

// Independent implements hooks.IndependentHook: a guardrail judges what it is given and
// no other guardrail's outcome, and is slow when its check calls a model or a service
// (evals.GroupLongRunning, evals.GroupExternal) in the direction it judges.
func (a *GuardrailHookAdapter) Independent(direction string) (self hooks.ProviderHook, slow bool) {
	judges := a.direction == direction || a.direction == DirectionBoth
	if a.direction == "" { // as AfterCall takes it
		judges = direction == DirectionOutput
	}
	if !judges {
		return a, false // it allows the call at once
	}
	groups := evals.DefaultGroupsForType(a.evalType)
	return a, slices.Contains(groups, evals.GroupLongRunning) || slices.Contains(groups, evals.GroupExternal)
}

// Name returns the eval type identifier for this guardrail.
func (a *GuardrailHookAdapter) Name() string { return a.evalType }

// BeforeCall checks input when direction is "input" or "both".
//
// It evaluates only when the last message is a user message (see lastUserTurn).
// BeforeCall runs once per round inside the tool loop, where later rounds end in
// a tool-result message rather than user input — evaluating those would score the
// wrong content and rebill LLM-judged checks every round. The gate is
// deliberately content-based rather than round-based: a round check would also
// misfire on a round whose last message is an assistant message, and round
// numbering is per-ProviderStage (it restarts in each composition sub-pipeline),
// so it is not a reliable proxy for "there is new user input".
func (a *GuardrailHookAdapter) BeforeCall(
	ctx context.Context, req *hooks.ProviderRequest,
) hooks.Decision {
	if a.direction != DirectionInput && a.direction != DirectionBoth {
		return hooks.Allow
	}
	if req == nil {
		return hooks.Allow
	}

	lastMsg, ok := lastUserTurn(req.Messages)
	if !ok {
		return hooks.Allow
	}

	// A guardrail judges one message. For the input direction that message is
	// the user's, which a transcript scan filtered to assistant role would
	// never see — hence the explicit content argument rather than
	// BuildEvalContext's last-assistant inference. See
	// evals.BuildGuardrailEvalContext.
	//
	// nil latency: no call has completed, so there is nothing to judge. A
	// latency guardrail is output-only by nature.
	metadata := a.withJudge(evals.SeedBudgetMetadata(req.Metadata, req.Messages, nil))
	// TurnIndex and Caller, which BuildGuardrailEvalContext cannot derive from
	// the message history, come off the hook request, so handlers that read
	// TurnIndex are usable as guardrails.
	evalCtx := a.evalContext(req, req.Messages, lastMsg.GetContent(), metadata)

	d := a.evaluate(ctx, evalCtx)
	if !d.Allow {
		// Supply the user-facing text for the canned assistant turn the
		// pipeline returns in place of the blocked call.
		replacement, _ := d.Metadata[evals.ResultDetailReplacement].(string)
		req.Replacement = a.blockText(replacement)
	}
	return d
}

// AfterCall checks provider output when direction is "output" or "both".
// When the guardrail triggers, it enforces in-place on resp.Message
// (truncating or replacing content) and returns an Enforced decision.
func (a *GuardrailHookAdapter) AfterCall(
	ctx context.Context, req *hooks.ProviderRequest, resp *hooks.ProviderResponse,
) hooks.Decision {
	if a.direction == DirectionInput {
		return hooks.Allow
	}

	// Build messages list: request messages + the response being evaluated.
	var msgs []types.Message
	var reqMetadata map[string]any
	if req != nil {
		msgs = make([]types.Message, len(req.Messages)+1)
		copy(msgs, req.Messages)
		msgs[len(req.Messages)] = resp.Message
		reqMetadata = req.Metadata
	} else {
		msgs = []types.Message{resp.Message}
	}

	// Spend and tokens come off the transcript's CostInfo — including this
	// response, which is why seeding happens after msgs is assembled. Latency is
	// the completed call's, which only exists on this side of the provider.
	metadata := a.withJudge(evals.SeedBudgetMetadata(reqMetadata, msgs, &resp.LatencyMs))

	// Judge this response only. Scanning the whole transcript would make one
	// tripped turn re-block every later turn in the conversation.
	evalCtx := a.evalContext(req, msgs, resp.Message.GetContent(), metadata)

	return a.evaluateMessage(ctx, evalCtx, &resp.Message)
}

// evalParams returns the params the inner handler should see, plus the
// thresholds this adapter applies itself.
//
// Three things are load-bearing. Defaults and legacy-name normalization run
// first, so a threshold declared under an aliased name is still found. The
// threshold keys are stripped before the handler sees them: they are wrapper
// params by design, and several handler families call rejectThresholdParams,
// which returns an error result scoring 0 — read by the guardrail as "block".
// Forwarding a threshold therefore turned the guardrail into an always-block
// instead of merely ignoring the param (#1707).
//
// "direction" is stripped for the same reason. It selects which phase this
// adapter evaluates in, and it is already consumed — a.direction. Once
// guardrail_triggered gained a direction param of its own, meaning "match a
// firing recorded on that side", forwarding the wrapper's copy silently
// re-purposed it and made the guardrail conclude nothing had fired (#1718).
func (a *GuardrailHookAdapter) evalParams() (map[string]any, evals.ScoreThresholds) {
	params := evals.ApplyDefaults(a.evalType, a.params)
	params = evals.NormalizeParams(a.evalType, params)
	thresholds := evals.ExtractScoreThresholds(params).OrDefaultMin(a.defaultMin)
	return stripParams(evals.StripScoreThresholds(params),
		guardrailParamDirection, guardrailParamStreamHold, guardrailParamStreamHoldTimeout,
		guardrailParamMessageTemplate), thresholds
}

// stripParams returns params without the guardrail's own keys: "direction",
// and the stream_hold params, which say how the guardrail holds a streamed
// reply and mean nothing to the handler. The input map is never mutated:
// adapters share their params across turns.
func stripParams(params map[string]any, keys ...string) map[string]any {
	present := false
	for _, k := range keys {
		if _, ok := params[k]; ok {
			present = true
		}
	}
	if !present {
		return params
	}
	stripped := make(map[string]any, len(params))
	for k, v := range params {
		if !slices.Contains(keys, k) {
			stripped[k] = v
		}
	}
	return stripped
}

// evaluate runs the handler and converts the EvalResult to a Decision.
// evaluate runs the handler and maps its result to a hook decision. It is the
// single choke point for both directions, so it is also where the validation
// lifecycle is emitted.
//
// The adapter emits started and passed only; ProviderStage.recordGuardrailFiring
// owns validation.failed, because it alone knows the enforcement outcome and it
// also covers func-backed guardrails, which are not adapters. Emitting the
// failure here as well would double-count every firing.
//
// started matters more than it looks: it is the only place the OTel listener
// creates the validation span and sets promptkit.guardrail=true. Without it an
// end arrives for a span that was never started, is buffered in pendingEnds and
// never exported — so a firing could raise a metric while leaving traces empty
// (#1771).
func (a *GuardrailHookAdapter) evaluate(
	ctx context.Context, evalCtx *evals.EvalContext,
) hooks.Decision {
	// nil target: the input direction judges a message the pipeline replaces
	// wholesale when blocked, so there is nothing to rewrite in place.
	return a.evaluateMessage(ctx, evalCtx, nil)
}

// evaluateMessage is the shared body of both directions. enforceTarget is the
// message to rewrite when the guardrail triggers, or nil when there is none.
//
// AfterCall used to carry its own copy of this logic, which is how the two
// directions could drift; anything added to one — this emission, for a start —
// silently skipped the other.
func (a *GuardrailHookAdapter) evaluateMessage(
	ctx context.Context, evalCtx *evals.EvalContext, enforceTarget *types.Message,
) hooks.Decision {
	return a.evaluateWith(ctx, evalCtx, enforceTarget, evalRun{})
}

// evalRun is what sets one evaluation apart beyond its context: a partial
// reply's own timeout and the segment it judges.
type evalRun struct {
	timeout      time.Duration // zero: the guardrail's eval timeout
	segmentIndex int           // 1-based; zero for a whole message
	segmentEnd   int
}

// evaluateWith is evaluateMessage for one run.
func (a *GuardrailHookAdapter) evaluateWith(
	ctx context.Context, evalCtx *evals.EvalContext, enforceTarget *types.Message, run evalRun,
) hooks.Decision {
	lc := lifecycle{
		id: uuid.NewString(), emitter: a.emitter.Load(), name: a.evalType, valType: a.evalType,
		direction: a.direction, turnIndex: turnIndexOf(evalCtx), validator: a.declaration,
		segmentIndex: run.segmentIndex, segmentEnd: run.segmentEnd,
	}
	start := lc.start()
	d := a.evaluateAs(ctx, &lc, start, evalCtx, enforceTarget, run)
	if !d.Allow {
		if d.Metadata == nil {
			d.Metadata = map[string]any{}
		}
		d.Metadata[hooks.MetadataKeyValidationID] = lc.id
		d.OnDiscard = func() { lc.cancel(start) }
	}
	return d
}

// evaluateAs is evaluateWith for the check lc reports, begun at start.
func (a *GuardrailHookAdapter) evaluateAs(
	ctx context.Context, lc *lifecycle, start time.Time,
	evalCtx *evals.EvalContext, enforceTarget *types.Message, run evalRun,
) hooks.Decision {
	params, thresholds := a.evalParams()

	// Bounded independently of the pipeline's own idle/execution ceilings: a
	// handler that blocks on a slow classifier (e.g. topic_policy's backend)
	// must not hang the turn forever. context.WithTimeout takes the earlier of
	// ctx's existing deadline and this one, so a caller-supplied shorter budget
	// is never extended.
	timeout := run.timeout
	if timeout <= 0 {
		timeout = a.evalTimeoutOrDefault()
	}
	handlerCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Inference providers the guardrail's handler calls report through the
	// adapter's emitter.
	handlerCtx = inference.WithEmitter(handlerCtx, lc.emitter)
	// A guardrail judges the turn in progress, so a turn-level tool check sees
	// only this turn's calls: one call on an earlier turn must not block every
	// later reply (#2927).
	result, err := a.handler.Eval(handlerCtx, evals.ScopeToTurn(a.handler, params, evalCtx), params)
	// Checked whether Eval returned an error or not: TopicPolicyHandler's
	// on_error/timeout outcome absorbs classifier errors (including this
	// context's own timeout) into a *scored result* rather than a Go error, so
	// handlerCtx can be the thing that actually timed out even on the success
	// path below. Read once, used on both branches, so "timeout" is recorded
	// consistently regardless of which one produced the outcome.
	timedOut := errors.Is(handlerCtx.Err(), context.DeadlineExceeded)
	if errors.Is(context.Cause(handlerCtx), hooks.ErrSuperseded) {
		// Another guardrail has blocked the turn: whatever this one came to is not used.
		lc.cancel(start)
		return hooks.Allow
	}
	if err != nil {
		// A handler that converts its own failures into a scored EvalResult
		// (e.g. TopicPolicyHandler's on_error/timeout outcome) never reaches
		// this branch — this is the fallback for one that bubbles a raw Go
		// error instead, most commonly context.DeadlineExceeded from the
		// timeout just above. Guardrails fail closed: a denial-with-no-message
		// here would abort the whole turn via HookDeniedError (see
		// runBeforeCallHooks) instead of substituting the canned response, and
		// drop the validator's message besides (#2064). Enforced carries it
		// exactly like the deny and error-result paths already do.
		if enforceTarget != nil {
			// Nothing was judged, so the replacement is always the validator's
			// configured message — never enforcedContent's length truncation,
			// which assumes a scored result exists to measure. Using it here
			// would fail OPEN on an output guardrail: applyEnforcedResponse
			// copies this content verbatim into the response the caller
			// receives, so leaving it at the model's original, un-judged text
			// would ship exactly what the guardrail exists to catch (#2064
			// round 1).
			enforceTarget.Content = a.failureMessage()
		}
		return withContent(a.enforcedFailure(err), enforceTarget)
	}

	if thresholds.Triggered(result) {
		if enforceTarget != nil {
			a.enforce(enforceTarget, params, evals.ResultReplacement(result))
		}
		d := a.enforced(result)
		if timedOut {
			d.Metadata["reason"] = reasonTimeout
		}
		return withContent(d, enforceTarget)
	}

	var score *float64
	if result != nil {
		score = result.Score
	}
	lc.pass(start, score)
	return hooks.Allow
}

// withContent gives an enforcing decision the text enforcement left in
// target (hooks.Decision.Content), when there is a target.
func withContent(d hooks.Decision, target *types.Message) hooks.Decision {
	if target != nil {
		text := target.Content
		d.Content = &text
	}
	return d
}

// OnChunk evaluates streaming chunks via StreamableEvalHandler.EvalPartial
// (InterceptChunk). When a guardrail triggers, it returns an Enforced decision
// so the provider stage can stop reading but continue the pipeline, and
// rewrites the chunk's content to the decision's Content.
//
// A chunk is assistant output, so this is the streaming half of AfterCall and
// gates on direction identically. Without that gate a guardrail declared
// `direction: input` still scored the model's reply — but only when streaming —
// and the firing was recorded as an "output" one, since the chunk path stamps
// that side unconditionally. So an input-only guardrail could block a response
// it was never meant to judge, under a direction it never declared.
func (a *GuardrailHookAdapter) OnChunk(
	ctx context.Context, chunk *providers.StreamChunk,
) hooks.Decision {
	d := a.InterceptChunk(ctx, hooks.ChunkRequest{Chunk: chunk})
	if d.Content != nil {
		chunk.Content = *d.Content
	}
	return d
}

// InterceptChunk is OnChunk with the caller: a handler that implements
// evals.StreamableRequestEvalHandler judges the chunk through
// EvalPartialRequest, given req.Caller; one that implements only
// evals.StreamableEvalHandler through EvalPartial. It does not rewrite the
// chunk: an Enforced decision carries the text that replaces it in Content.
//
// The judgment is bounded as a completed reply's is (evaluateMessage): the
// guardrail timeout applies, a handler that errors or runs out of time
// without a verdict fails closed with the validator's message, and a verdict
// it returned past the timeout stands (tagged "timeout" when it fires). A
// chunk judged as the caller cancels is held back whole and is not a firing.
// It emits no validation.started or validation.passed: a reply has many
// chunks, and those events would multiply by them. A firing is reported by the stage (validation.failed),
// and the completed reply's check reports the turn's started and passed.
func (a *GuardrailHookAdapter) InterceptChunk(ctx context.Context, req hooks.ChunkRequest) hooks.Decision {
	if a.direction == DirectionInput || !a.judgesPartial() {
		return hooks.Allow
	}
	content := req.Chunk.Content
	params, thresholds := a.evalParams()

	handlerCtx, cancel := context.WithTimeout(ctx, a.evalTimeoutOrDefault())
	defer cancel()
	result, err := a.evalPartial(handlerCtx, content, params, req.Caller)
	if ctx.Err() != nil {
		// The caller ended the stream: nothing was judged, so nothing of the
		// chunk is released, and no guardrail fired.
		return hooks.Decision{Allow: true, Hold: len(content)}
	}
	// A verdict the handler returned stands, as evaluateMessage keeps one;
	// the timeout is the failure only when there is none.
	timedOut := errors.Is(handlerCtx.Err(), context.DeadlineExceeded)
	if timedOut && errors.Is(err, errNoPartialResult) {
		err = handlerCtx.Err()
	}
	if err != nil {
		d := a.enforcedFailure(err)
		msg := a.failureMessage()
		d.Content = &msg
		return d
	}

	if thresholds.Triggered(result) {
		// Substitute the enforced content, exactly as the non-streaming path
		// does. Previously this only truncated for length validators, so a
		// content blocker left the offending text in place and the caller
		// received the very pattern it was configured to block (#1697).
		//
		// The provider stage forwards a chunk only once this has passed it,
		// and holds back the tail PartialHold names, so the caller has had
		// none of the text this replaces.
		d := a.enforced(result)
		if timedOut {
			d.Metadata["reason"] = reasonTimeout
		}
		text := a.enforcedContent(content, params, evals.ResultReplacement(result))
		d.Content = &text
		return d
	}

	if a.streamHold == hooks.StreamHoldNone {
		// stream_hold: none holds no tail back; the chunk check still runs.
		return hooks.Allow
	}
	return hooks.Decision{Allow: true, Hold: a.partialHold(content, params)}
}

// judgesPartial reports whether the handler evaluates partial content.
func (a *GuardrailHookAdapter) judgesPartial() bool {
	switch a.handler.(type) {
	case evals.StreamableRequestEvalHandler, evals.StreamableEvalHandler:
		return true
	}
	return false
}

// partialHold is how much of the end of content the handler has not cleared
// (evals.PartialHolder), or 0 for a handler that judges each chunk whole.
func (a *GuardrailHookAdapter) partialHold(content string, params map[string]any) int {
	if h, ok := a.handler.(evals.PartialHolder); ok {
		return h.PartialHold(content, params)
	}
	return 0
}

// evalPartial runs the handler's streaming entry point on content, the one
// that takes the caller when it implements it (judgesPartial). A nil result
// with no error is an error: there is no verdict to act on.
func (a *GuardrailHookAdapter) evalPartial(
	ctx context.Context, content string, params map[string]any, caller types.Caller,
) (result *evals.EvalResult, err error) {
	switch h := a.handler.(type) {
	case evals.StreamableRequestEvalHandler:
		result, err = h.EvalPartialRequest(ctx, evals.PartialEvalRequest{
			Content: content, Params: params, Caller: caller,
		})
	case evals.StreamableEvalHandler:
		result, err = h.EvalPartial(ctx, content, params)
	}
	if err == nil && result == nil {
		err = errNoPartialResult
	}
	return result, err
}

// errNoPartialResult is the failure of a streaming handler that returned
// neither a result nor an error.
var errNoPartialResult = errors.New("the streaming check returned no result")

// enforce modifies the message content based on the validator type.
// replacement is the check's own replacement text, or "" for none.
func (a *GuardrailHookAdapter) enforce(msg *types.Message, params map[string]any, replacement string) {
	msg.Content = a.enforcedContent(msg.Content, params, replacement)
}

// enforcedContent returns the content that should replace the offending text.
//
// Single-sourced so the streaming and non-streaming paths cannot disagree about
// what enforcement means. They legitimately disagree about *detection* — the
// streaming check matches substrings so a pattern split across chunks is not
// missed, while the final check honors match_mode — but once either has fired,
// the substituted content must be the same.
//
// Getting that wrong leaked the banned text: a chunk check fired on a substring,
// the stream stopped, and the final check then judged the same content clean
// under word_boundary mode and left it in place (#1697).
func (a *GuardrailHookAdapter) enforcedContent(content string, params map[string]any, replacement string) string {
	// Only a length check truncates. Other checks take a `max` too
	// (sentence_count, after max_sentences is normalized), and cutting their
	// reply to that many bytes would ship a fragment instead of blocking it.
	if maxLen := extractMaxLen(params); a.truncates() && maxLen > 0 && len(content) > maxLen {
		logger.Info("Guardrail enforced: truncating content",
			"type", a.evalType, "original_length", len(content), "max_length", maxLen)
		return truncateAtRune(content, maxLen)
	}

	// Content blocker — replace with the user-facing message.
	logger.Info("Guardrail enforced: content blocked", "type", a.evalType)
	return a.blockText(replacement)
}

// truncateAtRune cuts content to at most maxLen bytes, the unit the length
// check counts, backing off to the start of the rune the cut would split so
// the result is never invalid UTF-8.
func truncateAtRune(content string, maxLen int) string {
	cut := maxLen
	for cut > 0 && !utf8.RuneStart(content[cut]) {
		cut--
	}
	return content[:cut]
}

// truncates reports whether this guardrail's check is the length check, the
// one whose enforcement is truncation (registered as max_length, aliased as
// length).
func (a *GuardrailHookAdapter) truncates() bool {
	return a.handler != nil && a.handler.Type() == lengthCheckType
}

// lengthCheckType is the canonical type of the length check.
const lengthCheckType = "max_length"

// blockText is the user-facing text that replaces a blocked turn: the
// validator's message, else the check's own replacement (see
// evals.ResultDetailReplacement), else the default blocked message.
func (a *GuardrailHookAdapter) blockText(replacement string) string {
	if a.message != "" {
		return a.message
	}
	if replacement != "" {
		return replacement
	}
	return prompt.DefaultBlockedMessage
}

// BlockMessages implements hooks.BlockMessager: the message this guardrail
// speaks when it blocks, known in advance (its configured message, else the
// default). A length check with a limit truncates instead and speaks none.
// Without a configured message, whether a check supplies its own
// replacement is known only when it fires, so the default is listed even for
// a check that always supplies one.
func (a *GuardrailHookAdapter) BlockMessages() []string {
	if a.truncates() && extractMaxLen(a.params) > 0 {
		return nil
	}
	return []string{a.blockText("")}
}

// enforced builds an Enforced decision from an EvalResult.
func (a *GuardrailHookAdapter) enforced(result *evals.EvalResult) hooks.Decision {
	metadata := map[string]any{
		metadataKeyValidatorType: a.evalType,
		"score":                  result.Score,
		"value":                  result.Value,
	}
	if r := evals.ResultReplacement(result); r != "" {
		metadata[evals.ResultDetailReplacement] = r
	}
	d := a.withDeclaration(hooks.Enforced(result.Explanation, metadata))
	d.MessageTemplate = a.templateFor(result.Error != "")
	return d
}

// reasonPlaceholder is where a message_template shows the check's reason.
const reasonPlaceholder = "{{reason}}"

// templateFor is the guardrail's message_template, or none when the check failed and it
// shows the reason: that is then an error, which is not for the caller to read.
func (a *GuardrailHookAdapter) templateFor(failed bool) string {
	if failed && strings.Contains(a.messageTemplate, reasonPlaceholder) {
		return ""
	}
	return a.messageTemplate
}

// withDeclaration adds the validator's pack declaration to a firing's
// metadata, for the validation event the stage emits from it.
func (a *GuardrailHookAdapter) withDeclaration(d hooks.Decision) hooks.Decision {
	if a.declaration != nil && d.Metadata != nil {
		d.Metadata[hooks.MetadataKeyValidatorDeclaration] = a.declaration
	}
	return d
}

// enforcedFailure builds an Enforced decision for a handler.Eval call that
// returned a Go error directly instead of converting the failure into a
// scored EvalResult itself. "timeout" is distinguished from a generic "error"
// in the metadata because it is the case an operator most needs to tell apart
// from an ordinary classifier fault — see the timeout wrapped around
// a.handler.Eval above.
func (a *GuardrailHookAdapter) enforcedFailure(err error) hooks.Decision {
	d := a.withDeclaration(failureDecision(a.evalType, err))
	d.MessageTemplate = a.templateFor(true)
	return d
}

// failureDecision is the fail-closed decision for a check that produced no
// verdict — its handler errored, or it ran past the guardrail timeout.
func failureDecision(validatorType string, err error) hooks.Decision {
	reason := reasonError
	if errors.Is(err, context.DeadlineExceeded) {
		reason = reasonTimeout
	}
	return hooks.Enforced("guardrail "+reason+": "+err.Error(), map[string]any{
		metadataKeyValidatorType: validatorType,
		"reason":                 reason,
	})
}

// failureMessage returns the user-facing text substituted when a guardrail
// fails closed on a raw handler error or timeout. Unlike enforcedContent,
// this never applies length truncation: nothing was judged, there is no
// scored result to measure a length against, and truncating unjudged model
// output would still ship it to the caller instead of replacing it.
func (a *GuardrailHookAdapter) failureMessage() string {
	if a.message != "" {
		return a.message
	}
	return prompt.DefaultBlockedMessage
}

// extractMaxLen extracts the max length parameter from params.
func extractMaxLen(params map[string]any) int {
	for _, key := range []string{"max_characters", "max", "max_chars"} {
		if v, ok := params[key]; ok {
			switch val := v.(type) {
			case int:
				return val
			case float64:
				return int(val)
			case int64:
				return int(val)
			}
		}
	}
	return 0
}
