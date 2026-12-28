package stage

import (
	"context"
	"encoding/json"
	"reflect"
	"sync"
	"testing"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/engine"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// schemaNameProvider records, per composition step id, the schema name of the
// response format it was asked for.
type schemaNameProvider struct {
	*mock.Provider
	mu    sync.Mutex
	names map[string]string
}

func (p *schemaNameProvider) Predict(
	ctx context.Context, req providers.PredictionRequest,
) (providers.PredictionResponse, error) {
	p.record(req)
	return p.Provider.Predict(ctx, req)
}

func (p *schemaNameProvider) PredictStream(
	ctx context.Context, req providers.PredictionRequest,
) (<-chan providers.StreamChunk, error) {
	p.record(req)
	return p.Provider.PredictStream(ctx, req)
}

func (p *schemaNameProvider) record(req providers.PredictionRequest) {
	p.mu.Lock()
	defer p.mu.Unlock()
	id, _ := req.Metadata[compositionStepIDKey].(string)
	p.names[id] = req.ResponseFormat.SchemaName
}

// A provider accepts only letters, digits, "_" and "-" in a schema's name, so
// an iteration sends its foreach's id, not its own identity. The name is the
// same for every element, as the schema is.
func TestCompositionExecutor_ForeachSchemaName(t *testing.T) {
	reg := prompt.NewRegistryWithRepository(newMockRepo())
	registerSimplePrompt(t, reg, "p")
	prov := &schemaNameProvider{Provider: mock.NewProvider("m", "m", false), names: map[string]string{}}
	eng := engine.New(NewCompositionStepExecutor(CompositionExecutorDeps{
		PromptRegistry: reg, Provider: prov, ToolRegistry: tools.NewRegistry(),
		SchemaResolver: func(string) (json.RawMessage, error) { return json.RawMessage(`{"type":"object"}`), nil },
	}))
	var comp composition.Composition
	if err := json.Unmarshal([]byte(`{"version":1,"steps":[
		{"id":"plain","kind":"prompt","prompt_task":"p","input":"x","output_schema":"s.json"},
		{"id":"each","kind":"foreach","items":"${input}","as":"d","key":"${d}",
		 "step":{"kind":"prompt","prompt_task":"p","input":"${d}","output_schema":"s.json"},
		 "reduce":{"strategy":"append","into":"o"}}]}`), &comp); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Execute(context.Background(), &comp, json.RawMessage(`["a b","c"]`)); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"plain": "plain", "each[a b]": "each", "each[c]": "each"}
	if !reflect.DeepEqual(prov.names, want) {
		t.Errorf("schema names = %v, want %v", prov.names, want)
	}
}
