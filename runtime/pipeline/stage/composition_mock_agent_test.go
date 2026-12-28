package stage

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/engine"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// queryRecorder is a tool executor that keeps the arguments of every call.
type queryRecorder struct {
	mu   sync.Mutex
	args []string
}

func (*queryRecorder) Name() string { return "queries" }

func (q *queryRecorder) Execute(
	_ context.Context, _ *tools.ToolDescriptor, args json.RawMessage,
) (json.RawMessage, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.args = append(q.args, string(args))
	return json.RawMessage(`"found"`), nil
}

// Each element of a foreach has its own script in the mock's steps map, and an
// agent works through it a round at a time: the tool calls, then the answer.
func TestCompositionExecutor_MockScriptsEachIterationsToolLoop(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mock.yaml")
	if err := os.WriteFile(path, []byte(`
scenarios:
  s:
    turns: {1: "from turns", 2: "from turns"}
    steps:
      "look[a]":
        - tool_calls: [{name: search, arguments: {q: a1}}]
        - tool_calls: [{name: search, arguments: {q: a2}}]
        - answer a
      "look[b]":
        content: answer b
        tool_calls: [{name: search, arguments: {q: b1}}]
      "look[c]": answer c
`), 0o600); err != nil {
		t.Fatal(err)
	}
	repo, err := mock.NewFileMockRepository(path)
	if err != nil {
		t.Fatal(err)
	}
	queries := &queryRecorder{}
	toolReg := tools.NewRegistry()
	toolReg.RegisterExecutor(queries)
	if err := toolReg.Register(&tools.ToolDescriptor{
		Name: "search", Description: "search", Mode: queries.Name(), InputSchema: json.RawMessage(`{"type":"object"}`),
	}); err != nil {
		t.Fatal(err)
	}
	prompts := prompt.NewRegistryWithRepository(newMockRepo())
	if err := prompts.RegisterConfig("p", &prompt.Config{Spec: prompt.Spec{
		TaskType: "p", SystemTemplate: "Search.", AllowedTools: []string{"search"},
	}}); err != nil {
		t.Fatal(err)
	}
	var comp composition.Composition
	if err := json.Unmarshal([]byte(`{"version":1,"steps":[
		{"id":"look","kind":"foreach","items":"${input}","as":"q","key":"${q}",
		 "step":{"kind":"agent","prompt_task":"p","input":"${q}","tools":["search"]},
		 "reduce":{"strategy":"barrier","into":"found"}}]}`), &comp); err != nil {
		t.Fatal(err)
	}
	eng := engine.New(NewCompositionStepExecutor(CompositionExecutorDeps{
		PromptRegistry: prompts, ToolRegistry: toolReg,
		Provider:     mock.NewToolProviderWithRepository("m", "m", false, repo),
		BaseMetadata: map[string]any{"mock_scenario_id": "s"},
	}))
	out, err := eng.Execute(context.Background(), &comp, json.RawMessage(`["a","b","c"]`))
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"found":{"a":"answer a","b":"answer b","c":"answer c"}}`; string(out) != want {
		t.Errorf("output = %s, want %s", out, want)
	}
	slices.Sort(queries.args)
	if want := []string{`{"q":"a1"}`, `{"q":"a2"}`, `{"q":"b1"}`}; !reflect.DeepEqual(queries.args, want) {
		t.Errorf("searches = %v, want %v", queries.args, want)
	}
}
