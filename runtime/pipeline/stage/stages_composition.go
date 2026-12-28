package stage

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/engine"
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// compositionSnapshotMetaKey is the key under which CompositionStage stores
// the per-turn *CompositionSnapshot in the assistant message's Meta map.
const compositionSnapshotMetaKey = "_composition_snapshot"

// CompositionStage runs a composition to completion as a single
// pipeline stage: it reads the turn's input element, executes the composition's
// step DAG via the engine, and emits one assistant element carrying the
// structured output.
type CompositionStage struct {
	name      string
	comp      *composition.Composition
	eng       *engine.Engine
	recorder  *CompositionRecorder
	emitter   *events.Emitter
	collected *turnCollector
}

// NewCompositionStage builds a CompositionStage from a composition spec and the
// runtime collaborators its steps need.
func NewCompositionStage(name string, comp *composition.Composition, deps CompositionExecutorDeps) *CompositionStage {
	deps.collected = &turnCollector{}
	return &CompositionStage{
		name:      name,
		comp:      comp,
		eng:       compositionEngine(engine.New(NewCompositionStepExecutor(deps)), deps),
		emitter:   deps.Emitter,
		collected: deps.collected,
	}
}

// CompositionEngineLimits returns the limits a composition engine runs deps'
// steps under: deps.Limits, with UsePackLimits also set by
// deps.ToolPolicy.UsePackLimits, as it is for the steps' tool loops. Both
// composition stage constructors use it; a host that builds the engine itself
// calls eng.SetLimits(stage.CompositionEngineLimits(deps)).
func CompositionEngineLimits(deps CompositionExecutorDeps) limits.Limits {
	l := deps.Limits
	if deps.ToolPolicy != nil && deps.ToolPolicy.UsePackLimits {
		l.UsePackLimits = true
	}
	return l
}

// compositionEngine puts CompositionEngineLimits(deps) on eng.
func compositionEngine(eng *engine.Engine, deps CompositionExecutorDeps) *engine.Engine {
	eng.SetLimits(CompositionEngineLimits(deps))
	return eng
}

// NewCompositionStageWithRecorder builds a CompositionStage that records
// step-level execution data via rec for Arena observability. rec.Reset() is
// called before each composition execution so that each turn's metadata is
// independent. A nil rec is equivalent to calling NewCompositionStage.
func NewCompositionStageWithRecorder(
	name string, comp *composition.Composition,
	deps CompositionExecutorDeps, rec *CompositionRecorder,
) *CompositionStage {
	if rec == nil {
		// A nil *CompositionRecorder in the engine's Recorder interface is not
		// a nil Recorder: the engine would call it.
		return NewCompositionStage(name, comp, deps)
	}
	deps.collected = &turnCollector{}
	return &CompositionStage{
		name:      name,
		comp:      comp,
		eng:       compositionEngine(engine.NewWithRecorder(NewCompositionStepExecutor(deps), rec), deps),
		recorder:  rec,
		emitter:   deps.Emitter,
		collected: deps.collected,
	}
}

// Name returns the stage name.
func (s *CompositionStage) Name() string { return s.name }

// Type reports this as a transform stage.
func (s *CompositionStage) Type() StageType { return StageTypeTransform }

// Process reads the first non-history message element as the composition input
// (its message Content bytes are the input JSON), runs the composition, and
// forwards the input element followed by one assistant element whose Content
// is the composition's structured output. History elements (elem.Meta.FromHistory == true),
// non-message/EndOfStream elements, and any elements after the first live
// message are forwarded unchanged.
func (s *CompositionStage) Process(ctx context.Context, in <-chan StreamElement, out chan<- StreamElement) error { //nolint:lll // Channel signature cannot be shortened
	defer close(out)
	executed := false
	for elem := range in {
		if executed || elem.Message == nil || elem.EndOfStream || elem.Meta.FromHistory {
			select {
			case out <- elem:
			case <-ctx.Done():
				return ctx.Err()
			}
			continue
		}
		result, err := s.execute(ctx, elem.Message)
		from := s.collected.take()
		if err != nil {
			return err
		}
		executed = true
		// The input is the turn's user message: it is forwarded ahead of the
		// output, so the turn's transcript (the state store, the response's
		// turn messages) holds both, as a provider turn's does.
		turn := []StreamElement{elem, NewMessageElement(s.resultMessage(result, &from))}
		for i := range turn {
			select {
			case out <- turn[i]:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	return nil
}

// resultMessage builds the assistant message carrying the composition output,
// with the recorder's snapshot (when any) under compositionSnapshotMetaKey and
// the files the steps presented (when any) under types.MetaPresentedOutputs, the
// tool calls they made (types.Message.NestedToolCalls), and what their model
// calls cost (nil when there were none).
func (s *CompositionStage) resultMessage(result json.RawMessage, from *stepsRecord) *types.Message {
	assistant := &types.Message{Role: core.RoleAssistant, Content: string(result), CostInfo: from.cost}
	if s.recorder != nil {
		if snap := s.recorder.Snapshot(); snap != nil {
			assistant.Meta = map[string]interface{}{compositionSnapshotMetaKey: snap}
		}
	}
	if len(from.outputs) > 0 {
		if assistant.Meta == nil {
			assistant.Meta = map[string]interface{}{}
		}
		assistant.Meta[types.MetaPresentedOutputs] = from.outputs
	}
	if len(from.calls) > 0 {
		assistant.SetNestedToolCalls(from.calls)
	}
	return assistant
}

// execute runs a single composition turn: prepares the recorder and emitter,
// brackets the engine call with composition.started / composition.completed
// events, and returns the engine output.
func (s *CompositionStage) execute(ctx context.Context, msg *types.Message) (json.RawMessage, error) {
	inputBytes := compositionInput(msg)
	if s.recorder != nil {
		if s.emitter != nil {
			s.recorder.SetEmitter(s.emitter)
		}
		s.recorder.Reset()
	}
	if s.emitter != nil {
		s.emitter.CompositionStartedCtx(ctx, s.name, inputBytes)
	}
	start := time.Now()
	// The steps run as sub-pipelines and tool calls whose activity the
	// enclosing pipeline never sees, so the composition holds its idle timer
	// open while they work (#3047). A stalled step is still bounded: a prompt
	// or agent step by its own sub-pipeline's idle timer, a tool step by its
	// TimeoutMs, and the whole turn by ExecutionTimeout.
	stopKeepAlive := core.KeepIdleAlive(ctx)
	result, execErr := s.eng.Execute(ctx, s.comp, inputBytes)
	stopKeepAlive()
	if s.emitter != nil {
		var outputBytes json.RawMessage
		if result != nil {
			outputBytes = result
		}
		s.emitter.CompositionCompleted(s.name, outputBytes, execErr, time.Since(start).Milliseconds())
	}
	if execErr != nil {
		return nil, fmt.Errorf("composition %q: %w", s.name, execErr)
	}
	return result, nil
}

// compositionInput extracts the engine input JSON from a user message. Content
// that is an explicit JSON object or array ({...} / [...]) is used verbatim as
// the composition input; any other content (including bare scalars like `true`
// or `42` that happen to be valid JSON) is encoded as a JSON string, since a
// user message's Content is always text.
//
// GetContent() is used to unify the Content field with the Parts fallback so
// that SDK messages built via AddTextPart (which set Parts instead of Content)
// are handled correctly.
func compositionInput(msg *types.Message) json.RawMessage {
	text := msg.GetContent()
	c := []byte(strings.TrimSpace(text))
	if len(c) > 0 && (c[0] == '{' || c[0] == '[') && json.Valid(c) {
		return c
	}
	enc, _ := json.Marshal(text)
	return enc
}
