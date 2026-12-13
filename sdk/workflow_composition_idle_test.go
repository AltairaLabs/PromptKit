package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A composition state whose steps are working is not idle (#3047).

// idleWindow is the conversation's idle timeout in these tests; each slow
// step takes several of them.
const idleWindow = 200 * time.Millisecond

// composeIdlePackJSON: the entry state is a composition of a prompt step
// followed by a tool step.
const composeIdlePackJSON = `{
	"id": "composition-idle-pack", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "handlebars", "features": []},
	"prompts": {
		"draft_prompt": {"id": "draft_prompt", "name": "Draft", "version": "1.0.0", "system_template": "You draft."},
		"done_prompt": {"id": "done_prompt", "name": "Done", "version": "1.0.0", "system_template": "Done."}
	},
	"tools": {
		"publish": {"name": "publish", "description": "publish a draft",
			"parameters": {"type": "object", "properties": {"text": {"type": "string"}}}}
	},
	"workflow": {
		"version": 1, "entry": "compose",
		"states": {
			"compose": {"orchestration": "composition", "composition": "flow", "on_event": {"Finish": "done"}},
			"done": {"prompt_task": "done_prompt"}
		}
	},
	"compositions": {"flow": {"version": 1, "output": "pub",
		"steps": [
			{"id": "draft", "kind": "prompt", "prompt_task": "draft_prompt", "input": "${input}"},
			{"id": "pub", "kind": "tool", "tool": "publish", "args": {"text": "${draft.output}"}, "depends_on": ["draft"]}
		]}}
}`

// dripProvider streams "abc...", one letter per gap; with no letters it
// streams nothing and holds the stream open until the call ends.
type dripProvider struct {
	*mock.Provider
	letters string
	gap     time.Duration
}

func (p *dripProvider) SupportsStreaming() bool { return true }

func (p *dripProvider) PredictStream(ctx context.Context, _ providers.PredictionRequest) (<-chan providers.StreamChunk, error) {
	out := make(chan providers.StreamChunk)
	go func() {
		defer close(out)
		sent := ""
		for _, r := range p.letters {
			select {
			case <-ctx.Done():
				return
			case <-time.After(p.gap):
			}
			sent += string(r)
			select {
			case <-ctx.Done():
				return
			case out <- providers.StreamChunk{Delta: string(r), Content: sent}:
			}
		}
		if sent == "" {
			<-ctx.Done()
			return
		}
		finish := "stop"
		select {
		case <-ctx.Done():
		case out <- providers.StreamChunk{Content: sent, FinishReason: &finish,
			FinalResult: &providers.PredictionResponse{Content: sent}}:
		}
	}()
	return out, nil
}

// slowPublishExecutor publishes after delay, echoing the text it was given.
type slowPublishExecutor struct{ delay time.Duration }

func (slowPublishExecutor) Name() string { return "local" }

func (e slowPublishExecutor) Execute(ctx context.Context, _ *tools.ToolDescriptor, args json.RawMessage) (json.RawMessage, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(e.delay):
	}
	var in struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]string{"published": in.Text})
}

// sendComposeIdle opens the pack on prov with the idle timeout idleWindow,
// runs publish on a slowPublishExecutor, and sends one message. The caller's
// context gives up after five seconds, so a step no bound catches fails the
// test quickly instead of hanging.
func sendComposeIdle(t *testing.T, prov providers.Provider, publishDelay time.Duration) (*Response, error) {
	t.Helper()
	wc, err := OpenWorkflow(createTestPackFile(t, composeIdlePackJSON),
		WithSkipSchemaValidation(), WithProvider(prov), WithIdleTimeout(idleWindow))
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })
	wc.ActiveConversation().ToolRegistry().RegisterExecutor(slowPublishExecutor{delay: publishDelay})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return wc.Send(ctx, "go")
}

// A composition whose prompt step streams, and whose tool step works, for over
// three idle windows each completes.
func TestWorkflow_CompositionSlowerThanIdleTimeoutCompletes(t *testing.T) {
	prov := &dripProvider{Provider: mock.NewProvider("drip", "drip-model", false),
		letters: "abcdefgh", gap: idleWindow * 2 / 5}

	resp, err := sendComposeIdle(t, prov, 3*idleWindow)

	require.NoError(t, err)
	assert.JSONEq(t, `{"published":"abcdefgh"}`, resp.Text())
}

// A prompt step whose provider goes silent is still cut off, after the
// conversation's idle timeout.
func TestWorkflow_CompositionStalledStepHitsTheIdleTimeout(t *testing.T) {
	prov := &dripProvider{Provider: mock.NewProvider("drip", "drip-model", false)}

	_, err := sendComposeIdle(t, prov, 0)

	require.Error(t, err)
	assert.True(t, errors.Is(err, stage.ErrIdleTimeout), "got %v", err)
	assert.False(t, errors.Is(err, context.DeadlineExceeded), "got %v", err)
}
