package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt/schema"
)

const (
	// confRepeats is how often a fixture whose result depends on the schedule
	// runs: one run rarely hits a race between a failure and the next start.
	confRepeats = 200
	// confTimeout fails a run whose scripted schedule the engine cannot follow.
	confTimeout = 10 * time.Second
)

// confFixture is one of the spec's behavioral fixtures. The format is the
// spec's: conformance/README.md in AltairaLabs/promptpack-spec.
type confFixture struct {
	Description     string         `yaml:"description"`
	Pack            string         `yaml:"pack"`
	Composition     string         `yaml:"composition"`
	Input           any            `yaml:"input"`
	Outputs         map[string]any `yaml:"outputs"`
	Failures        []string       `yaml:"failures"`
	CompletionOrder []string       `yaml:"completion_order"`
	StartOrder      []string       `yaml:"start_order"`
	Concurrency     int            `yaml:"concurrency"`
	Expect          struct {
		Status     string         `yaml:"status"`
		FailedStep string         `yaml:"failed_step"`
		Started    []string       `yaml:"started"`
		StepOutput map[string]any `yaml:"step_output"`
		StepInput  map[string]any `yaml:"step_input"`
	} `yaml:"expect"`
}

// confRun plays a fixture's script as the engine's executor, and is its recorder
// to learn when a step is done: in order, a step finishes only once the one
// before it has been reported complete.
type confRun struct {
	fx    *confFixture
	order []string
	full  chan struct{} // closed when Concurrency steps have started
	done  map[string]chan struct{}

	mu       sync.Mutex
	started  []string
	inputs   map[string]json.RawMessage
	problems []string
}

func newConfRun(fx *confFixture, order []string) *confRun {
	r := &confRun{fx: fx, order: order, full: make(chan struct{}),
		done: map[string]chan struct{}{}, inputs: map[string]json.RawMessage{}}
	for _, id := range order {
		r.done[id] = make(chan struct{})
	}
	return r
}

func (r *confRun) problem(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.problems = append(r.problems, fmt.Sprintf(format, args...))
}

func (r *confRun) wait(id string, ch <-chan struct{}) {
	select {
	case <-ch:
	case <-time.After(confTimeout):
		r.problem("%s never got its turn", id)
	}
}

func (r *confRun) exec(_ context.Context, s *composition.Step, input json.RawMessage) (json.RawMessage, error) {
	r.mu.Lock()
	r.started = append(r.started, s.ID)
	r.inputs[s.ID] = input
	if len(r.started) == r.fx.Concurrency {
		close(r.full)
	}
	r.mu.Unlock()
	if r.fx.Concurrency > 0 {
		r.wait(s.ID, r.full)
	}
	if i := slices.Index(r.order, s.ID); i > 0 {
		r.wait(s.ID, r.done[r.order[i-1]])
	}
	if slices.Contains(r.fx.Failures, s.ID) {
		return nil, errors.New("scripted failure")
	}
	out, ok := r.fx.Outputs[s.ID]
	if !ok {
		r.problem("%s started without a scripted result", s.ID)
	}
	return json.Marshal(out)
}

func (r *confRun) RecordStepStarted(string, string, json.RawMessage) {}
func (r *confRun) RecordStepCompleted(id, _ string, _, _ json.RawMessage, _ int, _ error) {
	if ch, ok := r.done[id]; ok {
		close(ch)
	}
}
func (r *confRun) RecordBranch(string, string)          {}
func (r *confRun) RecordParallel(string, []NamedOutput) {}

// asJSON is v as decoded JSON, so values from YAML and the engine compare alike.
func asJSON(t *testing.T, v any) any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func sameSet(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

// startedInOrder reports whether got follows want with n running at once. The
// first n start together, so their order among themselves cannot be told.
func startedInOrder(got, want []string, n int) bool {
	if len(got) > len(want) {
		return false
	}
	want = want[:len(got)]
	n = min(n, len(got))
	return sameSet(got[:n], want[:n]) && slices.Equal(got[n:], want[n:])
}

func permutations(ids []string) [][]string {
	if len(ids) == 0 {
		return [][]string{nil}
	}
	var out [][]string
	for i, id := range ids {
		for _, rest := range permutations(slices.Delete(slices.Clone(ids), i, i+1)) {
			out = append(out, append([]string{id}, rest...))
		}
	}
	return out
}

// runConformance runs the fixture with steps finishing in order (nil: as they
// come) and concurrency iterations at once (0: the runtime's default). The
// engine returns one step's output, so it runs once per step whose output the
// fixture gives, with that step as the composition's output. It returns what
// differs from the fixture's expected result.
func runConformance(
	t *testing.T, src *composition.Composition, fx *confFixture, order []string, concurrency int,
) (mismatches []string) {
	t.Helper()
	mismatch := func(format string, args ...any) {
		mismatches = append(mismatches, fmt.Sprintf(format, args...))
	}
	targets := []string{""}
	if fx.Expect.Status == "succeeded" {
		targets = targets[:0]
		for id := range fx.Expect.StepOutput {
			targets = append(targets, id)
		}
	}
	input, err := json.Marshal(fx.Input)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range targets {
		comp := *src
		comp.Output = target
		r := newConfRun(fx, order)
		eng := NewWithRecorder(r.exec, r)
		eng.SetLimits(limits.Limits{ForeachConcurrency: concurrency})
		out, err := eng.Execute(context.Background(), &comp, input)

		mismatches = append(mismatches, r.problems...)
		if !sameSet(r.started, fx.Expect.Started) {
			mismatch("started %v, want %v", r.started, fx.Expect.Started)
		}
		if fx.StartOrder != nil && !startedInOrder(r.started, fx.StartOrder, concurrency) {
			mismatch("started in order %v, want %v", r.started, fx.StartOrder)
		}
		for id, want := range fx.Expect.StepInput {
			if got := asJSON(t, r.inputs[id]); !reflect.DeepEqual(got, asJSON(t, want)) {
				mismatch("%s received %v, want %v", id, got, want)
			}
		}
		if fx.Expect.Status == "failed" {
			if err == nil || !strings.HasPrefix(err.Error(), fmt.Sprintf("step %q: ", fx.Expect.FailedStep)) {
				mismatch("output %s, error %v; want step %q to fail", out, err, fx.Expect.FailedStep)
			}
			continue
		}
		if err != nil {
			mismatch("failed: %v", err)
			continue
		}
		if !reflect.DeepEqual(asJSON(t, out), asJSON(t, fx.Expect.StepOutput[target])) {
			mismatch("output of %s = %s, want %v", target, out, fx.Expect.StepOutput[target])
		}
	}
	return mismatches
}

// loadConformance reads a fixture and its composition. The pack has to pass
// what a pack passes to open: the schema and the composition rules.
func loadConformance(t *testing.T, file string) (*confFixture, *composition.Composition) {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var fx confFixture
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true) // a field this runner does not know is a rule it does not check
	if err := dec.Decode(&fx); err != nil {
		t.Fatal(err)
	}
	if raw, err = os.ReadFile(filepath.Join(filepath.Dir(file), fx.Pack)); err != nil {
		t.Fatal(err)
	}
	var pack map[string]any
	if err := yaml.Unmarshal(raw, &pack); err != nil {
		t.Fatal(err)
	}
	packJSON, err := json.Marshal(pack)
	if err != nil {
		t.Fatal(err)
	}
	loader, err := schema.GetSchemaLoader("")
	if err != nil {
		t.Fatal(err)
	}
	if res, err := schema.ValidateJSONAgainstLoader(packJSON, loader); err != nil || !res.Valid {
		t.Fatalf("pack does not match the schema: %+v, %v", res, err)
	}
	comps, err := composition.ParseConfig(pack["compositions"])
	if err != nil {
		t.Fatal(err)
	}
	var prompts []string
	for id := range pack["prompts"].(map[string]any) {
		prompts = append(prompts, id)
	}
	if res := composition.ValidateAll(comps, composition.Available{Prompts: prompts}); res.HasErrors() {
		t.Fatalf("pack breaks the composition rules: %v", res.Errors)
	}
	comp, ok := comps[fx.Composition]
	if !ok {
		t.Fatalf("pack has no composition %q", fx.Composition)
	}
	return &fx, comp
}

// The PromptPack spec's own behavioral fixtures for foreach (make
// conformance-fixtures; the sdk runs those of durable-compositions), each under every schedule it permits that this engine can be made to take.
func TestSpecConformance(t *testing.T) {
	files, err := filepath.Glob("testdata/conformance/foreach/*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	files = slices.DeleteFunc(files, func(f string) bool { return filepath.Base(f) == "pack.yaml" })
	if len(files) == 0 {
		t.Fatal("no fixtures found")
	}
	for _, file := range files {
		name := strings.TrimSuffix(strings.TrimPrefix(filepath.ToSlash(file), "testdata/conformance/"), ".yaml")
		t.Run(name, func(t *testing.T) {
			fx, comp := loadConformance(t, file)
			check := func(order []string, concurrency int) {
				if diff := runConformance(t, comp, fx, order, concurrency); len(diff) > 0 {
					t.Errorf("finishing in order %v, %d at once:\n%s", order, concurrency, strings.Join(diff, "\n"))
				}
			}
			if fx.StartOrder != nil {
				for i := 0; i < confRepeats && !t.Failed(); i++ {
					check(fx.CompletionOrder, max(fx.Concurrency, 1))
				}
				return
			}
			check(nil, 1)
			check(nil, 0)
			if fx.CompletionOrder != nil {
				check(fx.CompletionOrder, len(fx.CompletionOrder))
			}
			// The steps of a one-step composition all run together, so they can
			// finish in any order; the result has to be the same.
			if fx.Expect.Status == "succeeded" && len(comp.Steps) == 1 {
				for _, order := range permutations(fx.Expect.Started) {
					check(order, len(order))
				}
			}
		})
	}
}
