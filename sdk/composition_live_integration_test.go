//go:build integration

package sdk_test

// Compositions that fan out over a list (RFC 0018) and wait (RFC 0019), with real
// models doing the steps. The mock tests and the spec's fixtures script what a model
// does. Here it is only asked, on every provider the SDK's live tests use.
//
// A run killed at any moment, durable: true, is shown by sdk/examples/step-executor,
// which has a live test too.
//
// Run:
//
//	ANTHROPIC_API_KEY=... OPENAI_API_KEY=... GEMINI_API_KEY=... \
//	  go -C sdk test -tags integration . -run TestLive_Composition -v

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/sdk/v2"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

const compositionLivePack = `{
	"id": "live-composition", "name": "live-composition", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "{{variable}}"},
	"prompts": {
		"investigator": {"id": "investigator", "name": "Investigator", "version": "1.0.0", "tools": ["find_usage"],
			"system_template": "You are given one security alert. Call find_usage with its id to learn whether the vulnerable function is called. Then report the alert's id and whether it is reachable, which means the function is called."},
		"repeater": {"id": "repeater", "name": "Repeater", "version": "1.0.0",
			"system_template": "Reply with exactly the text you are given and nothing else."},
		"publisher": {"id": "publisher", "name": "Publisher", "version": "1.0.0", "tools": ["publish_advisory"],
			"system_template": "You are given verdicts on security alerts. Call publish_advisory once, with the ids of the alerts that are reachable and no others. Then say in one sentence what you published."},
		"slogans": {"id": "slogans", "name": "Slogans", "version": "1.0.0",
			"system_template": "Reply with one short slogan and nothing else. When a check of your slogan does not pass, reply with a better one."},
		"greeter": {"id": "greeter", "name": "Greeter", "version": "1.0.0",
			"variables": [{"name": "name", "type": "string", "required": true}, {"name": "facts", "type": "object", "required": true}],
			"system_template": "Write one sentence that greets {{name}} and names the city in these facts: {{facts}}"},
		"essayist": {"id": "essayist", "name": "Essayist", "version": "1.0.0",
			"system_template": "Write an essay of at least 3000 words on the subject you are given."}
	},
	"tools": {
		"find_usage": {"name": "find_usage", "description": "Says whether the vulnerable function of an alert is called.",
			"parameters": {"type": "object", "properties": {"alert_id": {"type": "string"}}, "required": ["alert_id"]}},
		"publish_advisory": {"name": "publish_advisory", "description": "Publishes an advisory for the alerts.",
			"parameters": {"type": "object", "properties": {"alert_ids": {"type": "array", "items": {"type": "string"}}}, "required": ["alert_ids"]}},
		"check_slogan": {"name": "check_slogan", "description": "Checks a slogan."},
		"record": {"name": "record", "description": "Keeps what the run came to.", "parameters": {"type": "object", "properties": {}}}
	},
	"compositions": {
		"triage": {"version": 1, "steps": [
			{"id": "investigate", "kind": "foreach", "items": "${input.alerts}", "as": "alert", "key": "${alert.id}",
			 "step": {"kind": "agent", "prompt_task": "investigator", "input": "${alert}", "output_schema": "verdict.json"},
			 "reduce": {"strategy": "append", "into": "verdicts"}},
			{"id": "notes", "kind": "foreach", "items": "${input.alerts}", "as": "alert", "key": "${alert.id}",
			 "step": {"kind": "parallel", "branches": [
				{"id": "package", "kind": "prompt", "prompt_task": "repeater", "input": "${alert.package}"},
				{"id": "ident", "kind": "prompt", "prompt_task": "repeater", "input": "${alert.id}"}],
				"reduce": {"strategy": "barrier", "into": "of"}},
			 "reduce": {"strategy": "barrier", "into": "by_alert"}},
			{"id": "signoffs", "kind": "foreach", "items": "${input.alerts}", "as": "alert", "key": "${alert.id}",
			 "step": {"kind": "await_event", "event": "signed_off", "payload_schema": "signoff.json"},
			 "reduce": {"strategy": "barrier", "into": "by_alert"}},
			{"id": "publish", "kind": "agent", "prompt_task": "publisher", "depends_on": ["investigate", "signoffs"],
			 "input": "${investigate.output.verdicts}"},
			{"id": "record", "kind": "tool", "tool": "record", "depends_on": ["notes", "publish"], "args": {
				"verdicts": "${investigate.output.verdicts}", "notes": "${notes.output.by_alert}",
				"signoffs": "${signoffs.output.by_alert}", "published": "${publish.output}"}}]},
		"slow": {"version": 1, "steps": [
			{"id": "essay", "kind": "prompt", "prompt_task": "essayist", "input": "the history of the bridge",
			 "modifiers": {"retry": {}, "timeout": {"seconds": 1, "on_timeout": "short"}}},
			{"id": "short", "kind": "prompt", "prompt_task": "repeater", "input": "no essay in time"},
			{"id": "after", "kind": "tool", "tool": "find_usage", "depends_on": ["essay"], "args": {"alert_id": "none"}},
			{"id": "record", "kind": "tool", "tool": "record", "depends_on": ["essay", "short"],
			 "args": {"short": "${short.output}"}}]},
		"gated": {"version": 1, "steps": [
			{"id": "slogan", "kind": "agent", "prompt_task": "slogans", "input": "A slogan for a museum by the sea.",
			 "termination": {"gate": {"tool": "check_slogan", "args": {"slogan": "${candidate}"},
				"pass": {"path": "${gate.output.missing_words}", "op": "equals", "value": 0}}}},
			{"id": "record", "kind": "tool", "tool": "record", "args": {"slogan": "${slogan.output}"}}]},
		"filled": {"version": 1, "steps": [
			{"id": "greet", "kind": "prompt", "prompt_task": "greeter", "input": {"name": "${input.name}", "facts": "${input.facts}"}},
			{"id": "record", "kind": "tool", "tool": "record", "args": {"greeting": "${greet.output}"}}]}
	}
}`

const compositionLiveInput = `{"alerts": [
	{"id": "ALERT-7", "package": "yamlite"},
	{"id": "ALERT-2", "package": "imagekit"},
	{"id": "ALERT-5", "package": "tarball"}]}`

// compositionLiveCases are small models of the current generations.
func compositionLiveCases() []liveSDKCase {
	spec := func(kind string) func(string) providers.ProviderSpec {
		return func(model string) providers.ProviderSpec {
			return providers.ProviderSpec{ID: kind + "-live", Type: kind, Model: model,
				Defaults: providers.ProviderDefaults{MaxTokens: 4096}}
		}
	}
	return []liveSDKCase{
		{"claude", []string{"ANTHROPIC_API_KEY", "CLAUDE_API_KEY"}, spec("claude"),
			envOrLive("COMPOSITION_CLAUDE_MODEL", "claude-haiku-5-5")},
		{"openai", []string{"OPENAI_API_KEY"}, spec("openai"),
			envOrLive("COMPOSITION_OPENAI_MODEL", "gpt-6-luna")},
		{"gemini", []string{"GEMINI_API_KEY", "GOOGLE_API_KEY"}, spec("gemini"),
			envOrLive("COMPOSITION_GEMINI_MODEL", "gemini-3.8-flash")},
	}
}

// compositionHost is what outlives the conversations of a run: the stores, and the
// systems the tools reach.
type compositionHost struct {
	t       *testing.T
	pack    string
	spec    providers.ProviderSpec
	states  statestore.Store
	pending sdktools.PendingStore

	mu       sync.Mutex
	usage    []sdk.ToolCall // the find_usage calls
	held     []sdk.ToolCall // publish_advisory as the check saw it
	released []sdk.ToolCall // and as it ran
	record   map[string]any
}

func newCompositionHost(t *testing.T, c liveSDKCase) *compositionHost {
	t.Helper()
	requireLiveKey(t, c)
	dir := t.TempDir()
	for name, content := range map[string]string{
		"live.pack.json": compositionLivePack,
		"verdict.json": `{"type": "object", "additionalProperties": false, "required": ["alert_id", "reachable"],
			"properties": {"alert_id": {"type": "string"}, "reachable": {"type": "boolean"}}}`,
		"signoff.json": `{"$schema": "https://json-schema.org/draft/2020-12/schema", "type": "object",
			"required": ["owner"], "properties": {"owner": {"type": "string"}}}`,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}
	return &compositionHost{t: t, pack: filepath.Join(dir, "live.pack.json"), spec: c.spec(c.model),
		states: statestore.NewMemoryStore(), pending: sdktools.NewMemoryPendingStore()}
}

// open opens the conversation as a newly started process does: nothing is left of the
// one before but what the stores have.
func (h *compositionHost) open(name string) *sdk.Conversation {
	h.t.Helper()
	provider, err := providers.CreateProviderFromSpec(h.spec)
	require.NoError(h.t, err)
	conv, err := sdk.OpenComposition(h.pack, name, sdk.WithProvider(provider), sdk.WithConversationID("live"),
		sdk.WithStateStore(h.states), sdk.WithPendingStore(h.pending))
	require.NoError(h.t, err)
	h.t.Cleanup(func() { _ = conv.Close() })
	conv.OnToolCall("find_usage", func(_ context.Context, call sdk.ToolCall) (any, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.usage = append(h.usage, call)
		return map[string]any{"function_is_called": call.Args["alert_id"] != "ALERT-2"}, nil
	})
	conv.OnToolAsyncCall("publish_advisory", func(_ context.Context, call sdk.ToolCall) sdktools.PendingResult {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.held = append(h.held, call)
		return sdktools.PendingResult{Reason: "a person decides"}
	}, func(_ context.Context, call sdk.ToolCall) (any, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.released = append(h.released, call)
		return "published", nil
	})
	conv.OnToolCall("record", func(_ context.Context, call sdk.ToolCall) (any, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.record = call.Args
		return "recorded", nil
	})
	return conv
}

// One agent for each alert, a wait for three people, and a call a person approves, with
// a new process after each wait.
func TestLive_CompositionFansOutAndWaits(t *testing.T) {
	for _, c := range compositionLiveCases() {
		t.Run(c.name, func(t *testing.T) {
			h := newCompositionHost(t, c)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()

			first := h.open("triage")
			resp, err := first.Send(ctx, compositionLiveInput, sdk.WithCompositionRunID("run"))
			require.NoError(t, err)
			var waiting []string
			for _, step := range resp.PendingSteps() {
				waiting = append(waiting, step.StepID+" "+step.Event)
			}
			assert.ElementsMatch(t, []string{"signoffs[ALERT-7] signed_off", "signoffs[ALERT-2] signed_off",
				"signoffs[ALERT-5] signed_off"}, waiting)
			assert.Positive(t, resp.Cost())
			require.NoError(t, first.Close())
			investigated := len(h.usage)
			h.checkInvestigations()

			second := h.open("triage")
			for i, id := range []string{"ALERT-5", "ALERT-2", "ALERT-7"} { // not the order of the list
				delivery := sdk.EventDelivery{ID: id, Event: "signed_off", Run: "run", Step: "signoffs[" + id + "]"}
				if i == 0 {
					delivery.Payload = map[string]any{"owner": 7}
					require.ErrorIs(t, second.DeliverEvent(ctx, delivery), sdk.ErrEventRejected)
				}
				delivery.Payload = map[string]any{"owner": "owner of " + id}
				require.NoError(t, second.DeliverEvent(ctx, delivery))
				require.NoError(t, second.DeliverEvent(ctx, delivery), "a repeat is accepted")
			}
			resp, err = second.Resume(ctx)
			require.NoError(t, err)
			require.Len(t, resp.PendingTools(), 1)
			assert.Empty(t, h.released, "it ran before it was approved")
			require.NoError(t, second.Close())

			third := h.open("triage")
			calls, err := third.PendingTools(ctx)
			require.NoError(t, err)
			require.Len(t, calls, 1)
			_, err = third.ResolveTool(ctx, calls[0].ID)
			require.NoError(t, err)
			resp, err = third.Continue(ctx)
			require.NoError(t, err)
			assert.Empty(t, resp.PendingSteps())
			assert.Empty(t, resp.PendingTools())
			assert.Equal(t, `"recorded"`, string(resp.CompositionOutput()))

			assert.Len(t, h.usage, investigated, "an investigation was repeated after a restart")
			require.Len(t, h.released, 1)
			assert.ElementsMatch(t, []any{"ALERT-7", "ALERT-5"}, h.released[0].Args["alert_ids"])
			assert.Equal(t, "run/publish#1", h.released[0].StepAttempt)
			assert.Equal(t, calls[0].CallKey, h.released[0].CallKey, "the approved call has the key it was held under")
			h.checkRecord()
		})
	}
}

// checkInvestigations checks that each alert had an agent of its own, whose calls carry
// that attempt's key, and keys of their own.
func (h *compositionHost) checkInvestigations() {
	h.t.Helper()
	seen, keys := map[string]bool{}, map[string]bool{}
	for _, call := range h.usage {
		id, _ := call.Args["alert_id"].(string)
		seen[id] = true
		assert.Equal(h.t, "run/investigate["+id+"]#1", call.StepAttempt)
		assert.True(h.t, strings.HasPrefix(call.CallKey, call.StepAttempt+"/call-"), call.CallKey)
		assert.False(h.t, keys[call.CallKey], "%s is the key of two calls", call.CallKey)
		keys[call.CallKey] = true
	}
	assert.Equal(h.t, map[string]bool{"ALERT-7": true, "ALERT-2": true, "ALERT-5": true}, seen)
}

// checkRecord checks what the last step was given of the others' outputs.
func (h *compositionHost) checkRecord() {
	h.t.Helper()
	assert.Equal(h.t, []any{ // in the order of the list
		map[string]any{"alert_id": "ALERT-7", "reachable": true},
		map[string]any{"alert_id": "ALERT-2", "reachable": false},
		map[string]any{"alert_id": "ALERT-5", "reachable": true},
	}, h.record["verdicts"])
	note := func(id, pkg string) any {
		return map[string]any{"of": map[string]any{"package": pkg, "ident": id}}
	}
	assert.Equal(h.t, map[string]any{"ALERT-7": note("ALERT-7", "yamlite"), "ALERT-2": note("ALERT-2", "imagekit"),
		"ALERT-5": note("ALERT-5", "tarball")}, h.record["notes"])
	assert.Equal(h.t, map[string]any{
		"ALERT-7": map[string]any{"owner": "owner of ALERT-7"},
		"ALERT-2": map[string]any{"owner": "owner of ALERT-2"},
		"ALERT-5": map[string]any{"owner": "owner of ALERT-5"}}, h.record["signoffs"])
	assert.NotEmpty(h.t, h.record["published"])
}

// A model that is still writing when its step's time is up is given up. The step's
// on_timeout runs, and what follows only the step does not.
func TestLive_CompositionTimesOut(t *testing.T) {
	for _, c := range compositionLiveCases() {
		t.Run(c.name, func(t *testing.T) {
			h := newCompositionHost(t, c)
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			resp, err := h.open("slow").Send(ctx, "{}")
			require.NoError(t, err)
			assert.Equal(t, `"recorded"`, string(resp.CompositionOutput()))
			assert.Equal(t, map[string]any{"short": "no essay in time"}, h.record)
			assert.Empty(t, h.usage, "a step that follows only the one that timed out ran")
		})
	}
}

// A step all of whose input fills its prompt (RFC 0023) has no message of its own, and
// the model still answers.
func TestLive_CompositionFillsAPrompt(t *testing.T) {
	for _, c := range compositionLiveCases() {
		t.Run(c.name, func(t *testing.T) {
			h := newCompositionHost(t, c)
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			_, err := h.open("filled").Send(ctx, `{"name": "Ana", "facts": {"city": "Lisbon", "guests": 3}}`)
			require.NoError(t, err)
			assert.Contains(t, h.record["greeting"], "Ana")
			assert.Contains(t, h.record["greeting"], "Lisbon")
		})
	}
}

// A step with an exit gate (RFC 0021) ends only when the gate passes. The model learns
// what is wrong with its reply from the gate alone.
func TestLive_CompositionExitGate(t *testing.T) {
	for _, c := range compositionLiveCases() {
		t.Run(c.name, func(t *testing.T) {
			h := newCompositionHost(t, c)
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			conv := h.open("gated")
			checks := 0
			conv.OnTool("check_slogan", func(args map[string]any) (any, error) {
				checks++
				if strings.Contains(strings.ToLower(args["slogan"].(string)), "zanzibar") {
					return map[string]any{"missing_words": 0}, nil
				}
				return map[string]any{"missing_words": 1, "detail": "the slogan has to have the word Zanzibar"}, nil
			})
			_, err := conv.Send(ctx, "{}")
			require.NoError(t, err)
			assert.Contains(t, h.record["slogan"], "Zanzibar")
			assert.Equal(t, 2, checks)
		})
	}
}
