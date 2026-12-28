// Package enginetest is a contract suite for hosts whose composition runs
// outlive a wait or a process: ones that keep each attempt's outcome and
// resume a run with engine.NewForAttempts. It is an ordinary package, not a
// test file, so a host written outside PromptKit can run it on its own storage:
//
//	func TestHostContract(t *testing.T) {
//		enginetest.RunHostContract(t, func(t *testing.T) enginetest.Open {
//			db := openTestDB(t)
//			return func() (enginetest.Host, error) { return myhost.New(db) }
//		})
//	}
//
// The suite plays the part of the steps' work. It crashes a host by canceling
// the context of its Run and opening another, so it covers an orchestrator and
// its workers dying together. A host whose workers outlive it has more to test:
// that a live attempt is attached to rather than started again.
package enginetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/engine"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
)

// Host runs compositions and keeps what it needs to take a run up again.
type Host interface {
	// Run starts the run runID, or goes on with it when it has been started:
	// after a wait, or after a crash of the Host that ran it before. It returns
	// what engine.Engine.Execute does, a *engine.SuspendedError included.
	//
	// work does the work of one attempt. A Host calls it once for each attempt,
	// and again only for one that answered engine.ErrStepPending.
	Run(
		ctx context.Context, runID string, comp *composition.Composition, input json.RawMessage,
		work engine.AttemptExecutor,
	) (json.RawMessage, error)
}

// Open returns a Host as a newly started process would have it: with the
// storage of the ones opened before it, and nothing they held in memory.
type Open func() (Host, error)

// Check is one clause of the contract. It returns an error describing how the
// host broke it, or nil.
type Check struct {
	Name string
	Run  func(open Open) error
}

// RunHostContract checks that a Host keeps the RFC 0019 run guarantees when a
// run waits or its Host crashes: the result is the one an undisturbed run has,
// and no attempt's work is done twice. newOpen is called once per check, for
// storage of its own.
func RunHostContract(t *testing.T, newOpen func(t *testing.T) Open) {
	t.Helper()
	for _, c := range HostChecks() {
		t.Run(c.Name, func(t *testing.T) {
			if err := c.Run(newOpen(t)); err != nil {
				t.Error(err)
			}
		})
	}
}

// HostChecks returns the checks RunHostContract runs.
func HostChecks() []Check {
	return []Check{
		{"a run that waits resumes where it was", checkWait},
		{"a failed attempt stays failed after a resume", checkFailedAttempt},
		{"a crash during any attempt", func(open Open) error { return checkCrashes(open, false) }},
		{"a crash as any attempt ends", func(open Open) error { return checkCrashes(open, true) }},
		{"an interrupted step without retry fails", checkInterrupted},
		{"a failure that must not be retried stays one", checkNotRetryable},
		{"a failed foreach starts nothing more", checkFailedForeach},
		{"runs do not share outcomes", checkSeparateRuns},
	}
}

// pipeline has a step of every shape a run can be resumed in. Its steps may be
// tried again, so a crash costs an attempt and not the run.
const pipeline = `{"version":1,"steps":[
	{"id":"plan","kind":"tool","tool":"t","args":{"in":"${input.items}"},"modifiers":{"retry":{}}},
	{"id":"each","kind":"foreach","items":"${input.items}","as":"item","key":"${item}",
	 "step":{"kind":"tool","tool":"t","args":{"item":"${item}"},"modifiers":{"retry":{}}},
	 "reduce":{"strategy":"append","into":"all"}},
	{"id":"left","kind":"tool","tool":"t","depends_on":["each"],"modifiers":{"retry":{}}},
	{"id":"both","kind":"parallel","depends_on":["each"],"branches":[
	 {"id":"x","kind":"tool","tool":"t","modifiers":{"retry":{}}},
	 {"id":"y","kind":"tool","tool":"t","modifiers":{"retry":{}}}],
	 "reduce":{"strategy":"barrier","into":"r"}},
	{"id":"join","kind":"tool","tool":"t","depends_on":["left","both"],"modifiers":{"retry":{}},
	 "args":{"plan":"${plan.output}","all":"${each.output.all}","left":"${left.output}","r":"${both.output.r}"}}]}`

const pipelineInput = `{"items":["a","b","c"]}`

// pipelinePaths are the paths of the pipeline's leaf steps.
func pipelinePaths() []string {
	return []string{"plan", "each[a]", "each[b]", "each[c]", "left", "x", "y", "join"}
}

func parse(doc string) (*composition.Composition, error) {
	var c composition.Composition
	if err := json.Unmarshal([]byte(doc), &c); err != nil {
		return nil, fmt.Errorf("enginetest: %w", err)
	}
	return &c, nil
}

// worker is the steps' work: its output is made of the step's path and input,
// so it is the same whichever attempt gives it.
type worker struct {
	waits map[string]bool  // the attempts that answer ErrStepPending
	fails map[string]error // and those that fail
	crash string           // the attempt to crash the host in, once
	ends  bool             // crash as it ends, with its output, not during it
	input string           // the run's input
	begun int              // total, after the last run
	kill  context.CancelFunc

	mu   sync.Mutex
	done map[string]int // times each attempt's work was done or begun, waits aside
}

func newWorker() *worker {
	return &worker{waits: map[string]bool{}, fails: map[string]error{}, done: map[string]int{}, input: pipelineInput}
}

func (w *worker) work(ctx context.Context, a *engine.Attempt) (json.RawMessage, error) {
	key := a.Key()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.waits[key] {
		return nil, engine.ErrStepPending
	}
	w.done[key]++
	if key == w.crash && w.done[key] == 1 {
		w.kill()
		if !w.ends {
			return nil, ctx.Err()
		}
	} else if err := ctx.Err(); err != nil {
		return nil, err // the crash cut this one off too
	}
	if err := w.fails[key]; err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"step": a.Step.ID, "input": a.Input})
}

// times is how often an attempt's work was done or begun.
func (w *worker) times(key string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.done[key]
}

// total is the number of attempts begun.
func (w *worker) total() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.done)
}

// repeated describes the attempts whose work was done more than once.
func (w *worker) repeated() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	var twice []string
	for key, n := range w.done {
		if n > 1 {
			twice = append(twice, fmt.Sprintf("%s (%d times)", key, n))
		}
	}
	if len(twice) == 0 {
		return nil
	}
	slices.Sort(twice)
	return fmt.Errorf("work was done more than once for %s", strings.Join(twice, ", "))
}

// run opens a Host and has it start or go on with a run.
func (w *worker) run(open Open, runID, doc string) (json.RawMessage, error) {
	comp, err := parse(doc)
	if err != nil {
		return nil, err
	}
	h, err := open()
	if err != nil {
		return nil, fmt.Errorf("opening a host: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w.mu.Lock()
	w.kill = cancel
	w.mu.Unlock()
	return h.Run(ctx, runID, comp, json.RawMessage(w.input), w.work)
}

// finish has a new Host go on with the pipeline, and checks that the run ends
// as an undisturbed one does with no work repeated.
func (w *worker) finish(open Open, runID string) error {
	got, err := w.run(open, runID, pipeline)
	if err != nil {
		return fmt.Errorf("the resumed run failed: %w", err)
	}
	if twice := w.repeated(); twice != nil {
		return twice
	}
	comp, err := parse(pipeline)
	if err != nil {
		return err
	}
	want, err := engine.NewForAttempts(newWorker().work, nil).
		Execute(context.Background(), comp, json.RawMessage(pipelineInput))
	if err != nil {
		return fmt.Errorf("enginetest: %w", err)
	}
	if string(got) != string(want) {
		return fmt.Errorf("the resumed run's output is %s, want %s", got, want)
	}
	return nil
}

// suspended has a new Host go on with the pipeline, and checks that it waits on
// want and nothing else.
func (w *worker) suspended(open Open, runID string, want ...string) error {
	out, err := w.run(open, runID, pipeline)
	var s *engine.SuspendedError
	if !errors.As(err, &s) {
		return fmt.Errorf("the run returned %s, error %w; want a suspension waiting on %v", out, err, want)
	}
	var got []string
	for i := range s.Waiting {
		got = append(got, s.Waiting[i].Key())
	}
	if !slices.Equal(got, want) {
		return fmt.Errorf("the run waits on %v, want %v", got, want)
	}
	return nil
}

func checkWait(open Open) error {
	const runID, last = "waits", "left#1"
	w := newWorker()
	w.waits = map[string]bool{"each[a]#1": true, "each[c]#1": true, last: true}
	if err := w.suspended(open, runID, "each[a]#1", "each[c]#1"); err != nil {
		return err
	}
	delete(w.waits, "each[a]#1")
	if err := w.suspended(open, runID, "each[c]#1"); err != nil {
		return err
	}
	delete(w.waits, "each[c]#1")
	if err := w.suspended(open, runID, last); err != nil {
		return err
	}
	if w.times("x#1") != 1 || w.times("y#1") != 1 {
		return errors.New("the run suspended on left with x and y, which do not follow it, not run")
	}
	delete(w.waits, last)
	return w.finish(open, runID)
}

func checkFailedAttempt(open Open) error {
	const runID, last = "fails", "left#1"
	w := newWorker()
	w.fails = map[string]error{"plan#1": errors.New("scripted failure")}
	w.waits = map[string]bool{last: true}
	if err := w.suspended(open, runID, last); err != nil {
		return err
	}
	delete(w.waits, last)
	if err := w.finish(open, runID); err != nil {
		return err
	}
	if n := w.times("plan#2"); n != 1 {
		return fmt.Errorf("plan#2 was done %d times, want once", n)
	}
	return nil
}

func checkCrashes(open Open, ends bool) error {
	for _, path := range pipelinePaths() {
		w := newWorker()
		w.crash, w.ends = path+"#1", ends
		runID := "crash-" + path
		// What a crashed Host returns does not matter: nobody is left to read it.
		_, _ = w.run(open, runID, pipeline)
		if w.times(w.crash) != 1 {
			return fmt.Errorf("the run never reached %s", w.crash)
		}
		if err := w.finish(open, runID); err != nil {
			return fmt.Errorf("after a crash in %s: %w", w.crash, err)
		}
	}
	return nil
}

func checkInterrupted(open Open) error {
	const first = "once#1"
	const doc = `{"version":1,"steps":[{"id":"once","kind":"tool","tool":"t"}]}`
	w := newWorker()
	w.crash = first
	_, _ = w.run(open, "interrupted", doc) // as in checkCrashes
	for range 2 {
		if out, err := w.run(open, "interrupted", doc); !errors.Is(err, engine.ErrInterrupted) {
			return fmt.Errorf("the run returned %s, error %w; want engine.ErrInterrupted", out, err)
		}
	}
	return w.repeated()
}

// final is a step error that another attempt cannot fix.
type final struct{}

func (final) Error() string { return "scripted final failure" }

// NonRetryable implements engine.NonRetryable.
func (final) NonRetryable() bool { return true }

func checkNotRetryable(open Open) error {
	const doc = `{"version":1,"steps":[{"id":"once","kind":"tool","tool":"t","modifiers":{"retry":{}}}]}`
	for runID, cause := range map[string]error{"final": final{}, "budget": limits.ErrBudgetExhausted} {
		w := newWorker()
		w.fails = map[string]error{"once#1": cause}
		for range 2 {
			if out, err := w.run(open, runID, doc); err == nil {
				return fmt.Errorf("the run returned %s, want the step's failure (%w)", out, cause)
			}
		}
		if n := w.times("once#2"); n != 0 {
			return fmt.Errorf("a resumed run tried a step again after: %w", cause)
		}
		if err := w.repeated(); err != nil {
			return err
		}
	}
	return nil
}

// checkFailedForeach goes on with a run whose foreach failed, as a host does
// that crashed before it stored the run's end. It repeats because which
// iterations a careless host starts depends on timing.
func checkFailedForeach(open Open) error {
	const (
		doc = `{"version":1,"steps":[{"id":"each","kind":"foreach","items":"${input.items}","as":"i","key":"${i}",
			"step":{"kind":"tool","tool":"t"},"reduce":{"strategy":"append","into":"all"}}]}`
		repeats = 300
	)
	for n := range repeats {
		runID := fmt.Sprintf("foreach-%d", n)
		w := newWorker()
		w.fails = map[string]error{"each[b]#1": errors.New("scripted failure")}
		w.input = `{"items":["a","c","d","b","e","f","g","h","i","j","k","l"]}`
		for range 2 {
			if out, err := w.run(open, runID, doc); err == nil {
				return fmt.Errorf("the run returned %s, want the failure of each[b]", out)
			}
			if w.begun > 0 && w.total() > w.begun {
				return errors.New("a resumed run started an iteration after the foreach had failed")
			}
			w.begun = w.total()
		}
	}
	return nil
}

func checkSeparateRuns(open Open) error {
	for _, runID := range []string{"one", "two"} {
		w := newWorker()
		if err := w.finish(open, runID); err != nil {
			return err
		}
		for _, path := range pipelinePaths() {
			if n := w.times(path + "#1"); n != 1 {
				return fmt.Errorf("run %s did the work of %s %d times, want once", runID, path, n)
			}
		}
	}
	return nil
}
