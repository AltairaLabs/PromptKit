package stage

import (
	"encoding/json"
	"maps"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/engine"
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
)

// CompositionStepRecord is one entry in a CompositionSnapshot, capturing the
// completion order, kind, retry attempt, and output of a single step, and,
// for a step that stopped at a resource limit, which one.
type CompositionStepRecord struct {
	ID      string          `json:"id"`
	Kind    string          `json:"kind"`
	Attempt int             `json:"attempt"`
	Output  json.RawMessage `json:"output,omitempty"`
	// ErrorKind is limits.ErrorKind of the step's error: "budget_exhausted"
	// when the step stopped at a resource limit, "timed_out" when its timeout
	// modifier ran out, empty otherwise.
	ErrorKind string `json:"error_kind,omitempty"`
	// Limit is limits.ExhaustedLimit of the step's error: the name of the
	// limit the step stopped at, empty otherwise.
	Limit string `json:"limit,omitempty"`
}

// CompositionSnapshot is an ordered, richer per-turn view of composition
// execution for report rendering. It is attached to the assistant message Meta
// by CompositionStage so that JSON (and future HTML) reports can surface the
// step-graph trace without touching the assertion-bridge maps.
type CompositionSnapshot struct {
	Steps    []CompositionStepRecord `json:"steps"`
	Branches map[string]string       `json:"branches,omitempty"`
	Parallel map[string]string       `json:"parallel,omitempty"`
	// Teams are the records of the steps that are teams, by step ID.
	Teams map[string]TeamRecord `json:"teams,omitempty"`
}

// CompositionRecorder captures per-step composition execution data for Arena
// observability. Populated during a single engine.Execute (RecordStepStarted and
// RecordStepCompleted may fire from parallel-branch goroutines, hence the mutex)
// and read afterward via CompositionMetadata. Reset() is called at the start of
// each turn. An optional Emitter (set via SetEmitter) receives composition.*
// events; all map mutations occur under the mutex but the emitter is called
// outside the lock to avoid holding it across emit from concurrent branches.
type CompositionRecorder struct {
	mu          sync.Mutex
	steps       map[string]json.RawMessage
	branches    map[string]string
	parallel    map[string]string
	teams       map[string]TeamRecord
	emitter     *events.Emitter
	stepRecords []CompositionStepRecord
	// run is the run being executed: events it has emitted before are not
	// emitted again. Nil emits every event.
	run *compositionRun
}

var (
	_ engine.Recorder               = (*CompositionRecorder)(nil)
	_ engine.ParallelOutputRecorder = (*CompositionRecorder)(nil)
)

// parallelStatusComplete is the value written to the parallel-status map when a
// parallel step finishes. Named to satisfy the goconst linter.
const parallelStatusComplete = "complete"

// NewCompositionRecorder returns an empty recorder.
func NewCompositionRecorder() *CompositionRecorder {
	return &CompositionRecorder{
		steps:    map[string]json.RawMessage{},
		branches: map[string]string{},
		parallel: map[string]string{},
	}
}

// SetEmitter wires an Emitter so the recorder publishes composition.* events.
// Safe to call concurrently; replaces any emitter already set.
func (r *CompositionRecorder) SetEmitter(em *events.Emitter) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.emitter = em
}

// newEvent returns the emitter to report an event of the step id with, or nil:
// without one, and for an event the run emitted before it was paused. Call it
// without holding r.mu.
func (r *CompositionRecorder) newEvent(event, id string) *events.Emitter {
	r.mu.Lock()
	em, run := r.emitter, r.run
	r.mu.Unlock()
	if run != nil && !run.firstReport(event, id) {
		return nil
	}
	return em
}

// setRun sets the run the next events belong to.
func (r *CompositionRecorder) setRun(run *compositionRun) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.run = run
	r.teams = maps.Clone(run.Teams) // of steps that ended before it was paused
}

// Reset clears all recorded data (called per turn). Does NOT clear the emitter.
func (r *CompositionRecorder) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.steps = map[string]json.RawMessage{}
	r.branches = map[string]string{}
	r.parallel = map[string]string{}
	r.stepRecords, r.teams = nil, nil
}

// recordTeam keeps what a team step came to, or is at when it waits.
func (r *CompositionRecorder) recordTeam(step string, record *TeamRecord) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.teams == nil {
		r.teams = map[string]TeamRecord{}
	}
	r.teams[step] = *record
}

// RecordStepStarted implements engine.Recorder.
func (r *CompositionRecorder) RecordStepStarted(id, kind string, input json.RawMessage) {
	if em := r.newEvent("started", id); em != nil {
		em.CompositionStepStarted(id, kind, input)
	}
}

// RecordStepCompleted implements engine.Recorder.
func (r *CompositionRecorder) RecordStepCompleted(id, kind string, input, output json.RawMessage, attempt int, err error) { //nolint:lll
	r.mu.Lock()
	r.steps[id] = output
	r.stepRecords = append(r.stepRecords, CompositionStepRecord{
		ID: id, Kind: kind, Attempt: attempt, Output: output,
		ErrorKind: limits.ErrorKind(err), Limit: limits.ExhaustedLimit(err),
	})
	run := r.run
	r.mu.Unlock()
	if run.cutShort(err) {
		return // it is still to come out, when the run is resumed
	}
	if em := r.newEvent("completed", id); em != nil {
		em.CompositionStepCompleted(id, kind, input, output, attempt, err)
	}
}

// Snapshot returns an ordered, richer per-turn view of the composition
// execution for report rendering. The returned value is a deep copy safe to
// read after the next Reset(). Returns nil when no steps, branches, or parallel
// entries have been recorded (e.g. immediately after Reset).
func (r *CompositionRecorder) Snapshot() *CompositionSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.stepRecords) == 0 && len(r.branches) == 0 && len(r.parallel) == 0 && len(r.teams) == 0 {
		return nil
	}
	steps := make([]CompositionStepRecord, len(r.stepRecords))
	copy(steps, r.stepRecords)
	var branches map[string]string
	if len(r.branches) > 0 {
		branches = make(map[string]string, len(r.branches))
		for k, v := range r.branches {
			branches[k] = v
		}
	}
	var parallel map[string]string
	if len(r.parallel) > 0 {
		parallel = make(map[string]string, len(r.parallel))
		for k, v := range r.parallel {
			parallel[k] = v
		}
	}
	return &CompositionSnapshot{Steps: steps, Branches: branches, Parallel: parallel, Teams: maps.Clone(r.teams)}
}

// RecordBranch implements engine.Recorder.
func (r *CompositionRecorder) RecordBranch(id, taken string) {
	r.mu.Lock()
	r.branches[id] = taken
	r.mu.Unlock()
	if em := r.newEvent("branch", id); em != nil {
		em.CompositionBranchEvaluated(id, taken)
	}
}

// RecordParallel implements engine.Recorder.
func (r *CompositionRecorder) RecordParallel(id string, branches []engine.NamedOutput) {
	r.mu.Lock()
	r.parallel[id] = parallelStatusComplete
	r.mu.Unlock()
	if em := r.newEvent("parallel", id); em != nil {
		evBranches := make([]events.CompositionParallelBranch, len(branches))
		for i, o := range branches {
			evBranches[i] = events.CompositionParallelBranch{ID: o.ID, Status: parallelStatusComplete}
		}
		em.CompositionParallelCompleted(id, evBranches)
	}
}

// RecordParallelOutput implements engine.ParallelOutputRecorder.
func (r *CompositionRecorder) RecordParallelOutput(id string, output json.RawMessage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.steps[id] = output
}

// CompositionMetadata returns a flat snapshot for the eval metadata bridge.
// The returned maps are copies safe to read after the next Reset().
func (r *CompositionRecorder) CompositionMetadata() map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	steps := make(map[string]json.RawMessage, len(r.steps))
	for k, v := range r.steps {
		steps[k] = v
	}
	branches := make(map[string]string, len(r.branches))
	for k, v := range r.branches {
		branches[k] = v
	}
	parallel := make(map[string]string, len(r.parallel))
	for k, v := range r.parallel {
		parallel[k] = v
	}
	errorKinds := map[string]string{}
	for i := range r.stepRecords {
		if kind := r.stepRecords[i].ErrorKind; kind != "" {
			errorKinds[r.stepRecords[i].ID] = kind
		}
	}
	return map[string]any{
		"composition_step_outputs":    steps,
		"composition_step_errors":     errorKinds,
		"composition_branch_taken":    branches,
		"composition_parallel_status": parallel,
		"composition_teams":           maps.Clone(r.teams),
	}
}
