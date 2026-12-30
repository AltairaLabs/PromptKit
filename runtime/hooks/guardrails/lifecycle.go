package guardrails

import (
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
)

// funcValidatorType is the reported validator type for guardrails declared from
// a plain function. They have no eval type, but the OTel listener maps this to
// promptkit.eval.type, so reporting "func" is more useful than reporting the
// caller's chosen name twice.
const funcValidatorType = "func"

// lifecycle emits the validation events for one guardrail evaluation.
//
// Both guardrail kinds — eval-backed and func-backed — need the same pair, and
// they need it emitted the same way: started opens the OTel span (the only
// place promptkit.guardrail=true is set), passed closes it and supplies the
// denominator the firing metrics lack. Writing that twice is how the input and
// output directions drifted before, so it lives here once.
//
// Firings are deliberately absent: ProviderStage.recordGuardrailFiring emits
// validation.failed for every guardrail, and a second emission would
// double-count every one.
type lifecycle struct {
	id        string // ValidationEventData.ValidationID
	emitter   *events.Emitter
	name      string
	valType   string
	direction string
	turnIndex int
	validator *packspec.Validator
	// segmentIndex and segmentEnd place a partial-reply judgment in the
	// streamed reply (ValidationEventData.SegmentIndex); zero for a whole
	// message.
	segmentIndex int
	segmentEnd   int
}

// start emits validation.started and returns the instant to measure from.
// Safe with no emitter, in which case nothing is published.
//
// GuardrailStarted rather than ValidationStarted: the two-string form cannot
// carry TurnIndex, and a started event that cannot be placed against a turn is
// the half of the pair that leaves a firing rate uncomputable.
func (l lifecycle) start() time.Time {
	if l.emitter != nil {
		l.emitter.GuardrailStarted(&events.ValidationEventData{
			ValidationID:  l.id,
			ValidatorName: l.name,
			ValidatorType: l.valType,
			Direction:     l.direction,
			TurnIndex:     l.turnIndex,
			Validator:     l.validator,
			SegmentIndex:  l.segmentIndex,
			SegmentEnd:    l.segmentEnd,
		})
	}
	return time.Now()
}

// pass emits validation.passed for an evaluation that did not trigger. score is
// nil for guardrails that produce no score, such as func-backed ones.
func (l lifecycle) pass(since time.Time, score *float64) {
	if l.emitter == nil {
		return
	}
	data := &events.ValidationEventData{
		ValidationID:  l.id,
		ValidatorName: l.name,
		ValidatorType: l.valType,
		Direction:     l.direction,
		Duration:      time.Since(since),
		TurnIndex:     l.turnIndex,
		Validator:     l.validator,
		SegmentIndex:  l.segmentIndex,
		SegmentEnd:    l.segmentEnd,
	}
	if score != nil {
		data.Score = *score
	}
	l.emitter.GuardrailResult(data)
}

// cancel emits validation.canceled for an evaluation whose result was not used.
func (l lifecycle) cancel(since time.Time) {
	if l.emitter == nil {
		return
	}
	l.emitter.GuardrailCanceled(&events.ValidationEventData{
		ValidationID:  l.id,
		ValidatorName: l.name,
		ValidatorType: l.valType,
		Direction:     l.direction,
		Duration:      time.Since(since),
		TurnIndex:     l.turnIndex,
		Validator:     l.validator,
		SegmentIndex:  l.segmentIndex,
		SegmentEnd:    l.segmentEnd,
	})
}
