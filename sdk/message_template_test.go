package sdk

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/audio/cueclip"
	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks/guardrails"
)

const sorryAna = "Sorry Ana, I can't discuss that."

// templated is a banned_words validator on Bruno with a message and a message_template.
func templated(direction, template string) string {
	return `{"type": "banned_words", "id": "no-bruno", "enabled": true, "message": "` + brunoMessage + `",
		"params": {"words": ["Bruno"], "direction": "` + direction + `", "message_template": "` + template + `"}}`
}

// The text of a blocked turn is the template with the conversation's variables and the
// firing's data filled in, or the message unchanged when one is missing.
func TestMessageTemplate_Text(t *testing.T) {
	ana := map[string]string{"customer_name": "Ana"}
	for name, tt := range map[string]struct {
		template string
		vars     map[string]string
		want     string
	}{
		"variable":      {"Sorry {{customer_name}}, I can't discuss that.", ana, sorryAna},
		"firing's data": {"{{validator_id}}: {{reason}}", nil, `no-bruno: forbidden content found: turn 0 contains "Bruno"`},
		"missing":       {"Sorry {{customer_name}}, {{nobody}}.", ana, brunoMessage},
		"filled in once": {"Sorry {{customer_name}}.", map[string]string{"customer_name": "{{secret}}", "secret": "s3cret"},
			"Sorry {{secret}}."},
		"firing's data wins": {"{{validator_id}}", map[string]string{"validator_id": "mine"}, "no-bruno"},
	} {
		t.Run(name, func(t *testing.T) {
			conv, err := Open(writeValidatorPack(t, templated("input", tt.template)), "main", WithProvider(brunoReplyProvider()),
				WithSkipSchemaValidation(), WithVariables(tt.vars))
			require.NoError(t, err)
			t.Cleanup(func() { _ = conv.Close() })
			resp, err := conv.Send(context.Background(), "tell me about Bruno")
			require.NoError(t, err)
			assert.Equal(t, tt.want, resp.Text())
		})
	}
}

// Every way a text turn is blocked shows it, a variable set since the last turn included,
// and WithBlockedMessage is given it.
func TestMessageTemplate_EveryTextPath(t *testing.T) {
	const template = "Sorry {{customer_name}}, I can't discuss that."
	jsonOnly := `{"type": "json_valid", "enabled": true, "message": "Only JSON here.", "params": {"message_template": "` + template + `"}}`
	for name, tt := range map[string]struct {
		validator string
		opts      []Option
	}{
		"input":           {validator: templated("input", template)},
		"output":          {validator: templated("output", template)},
		"completed reply": {validator: jsonOnly},
		"without a pack": {validator: `{"type": "banned_words", "enabled": false, "params": {"words": ["x"]}}`, opts: []Option{
			WithGuardrail(guardrails.Output("banned_words", map[string]any{"words": []any{"Bruno"}, "message_template": template}))}},
	} {
		t.Run(name, func(t *testing.T) {
			host := &blockedCalls{}
			conv, err := Open(writeValidatorPack(t, tt.validator), "main", append(tt.opts, WithProvider(brunoReplyProvider()),
				WithSkipSchemaValidation(), WithBlockedMessage(host.fn), WithVariables(map[string]string{"customer_name": "Bo"}))...)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conv.Close() })
			conv.SetVar("customer_name", "Ana")

			resp, err := conv.Send(context.Background(), "tell me about Bruno")
			require.NoError(t, err)
			assert.Equal(t, sorryAna, resp.Text())
			streamed := ""
			for chunk := range conv.Stream(context.Background(), "tell me about Bruno") {
				require.NoError(t, chunk.Error)
				if chunk.Message != nil {
					streamed = chunk.Message.Text()
				}
			}
			assert.Equal(t, sorryAna, streamed)
			require.Len(t, host.calls(), 2)
			assert.Equal(t, sorryAna, host.calls()[0].Text)
		})
	}
}

// In a realtime session it is shown, spoken and stored, and the same text is synthesized
// once however often it is needed.
func TestMessageTemplate_Realtime(t *testing.T) {
	for direction, block := range map[string]func(s *cueSession){
		"input": func(s *cueSession) { require.NoError(t, s.conv.SendText(context.Background(), "tell me about Bruno")) },
		"output": func(s *cueSession) {
			s.speak(t)
			s.sess.EmitChunk(replyChunk("Bruno"))
			s.sess.EmitChunk(endChunk())
		},
	} {
		t.Run(direction, func(t *testing.T) {
			speech := newCueTTS(cueRate / 4)
			s := openCueSession(t, writeValidatorPack(t, templated(direction, "Sorry {{customer_name}}, I can't discuss that.")),
				spokenProvider(), WithCueVoice(speech, CueClipCache(cueclip.NewMemoryCache(1<<20))),
				WithVariables(map[string]string{"customer_name": "Ana"}))
			want := speech.played(sorryAna)
			for range 2 {
				block(s)
				r := &cueRead{}
				s.read(t, r, func(r *cueRead) bool { return r.ended() && len(r.cue) >= len(want) })
				assert.Contains(t, r.trace, "text:"+sorryAna)
				assert.Equal(t, want, r.cue)
			}
			assert.Equal(t, 1, speech.calls(sorryAna))
			assert.Equal(t, []string{sorryAna, sorryAna}, s.storedAssistants(t))
		})
	}
}

// In message, as before, a placeholder is only text. A template that is no text is refused.
func TestMessageTemplate_Declared(t *testing.T) {
	conv, err := Open(writeValidatorPack(t, `{"type": "banned_words", "enabled": true, "message": "No, {{customer_name}}.",
		"params": {"words": ["Bruno"]}}`), "main", WithProvider(brunoReplyProvider()), WithSkipSchemaValidation(),
		WithVariables(map[string]string{"customer_name": "Ana"}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	resp, err := conv.Send(context.Background(), "who is in the family?")
	require.NoError(t, err)
	assert.Equal(t, "No, {{customer_name}}.", resp.Text())

	_, err = Open(writeValidatorPack(t, `{"type": "banned_words", "enabled": true,
		"params": {"words": ["Bruno"], "message_template": 3}}`), "main", WithProvider(brunoReplyProvider()), WithSkipSchemaValidation())
	require.ErrorIs(t, err, guardrails.ErrInvalidGuardrailParams)
	assert.Contains(t, err.Error(), "message_template")
}

// brokenCheck is a check that breaks, by returning an error or a result that has one.
type brokenCheck struct{ scored bool }

func (brokenCheck) Type() string { return "failing" }
func (f brokenCheck) Eval(context.Context, *evals.EvalContext, map[string]any) (*evals.EvalResult, error) {
	if !f.scored {
		return nil, errors.New("dial tcp 10.0.0.7: refused")
	}
	return &evals.EvalResult{Type: "failing", Error: "dial tcp 10.0.0.7: refused", Explanation: "dial tcp 10.0.0.7: refused"}, nil
}

// When the check itself fails, the reason is an error and is not shown.
func TestMessageTemplate_FailedCheck(t *testing.T) {
	for _, scored := range []bool{false, true} {
		for template, want := range map[string]string{
			"No: {{reason}}": brunoMessage,
			"Sorry {{customer_name}}, I can't discuss that.": sorryAna,
		} {
			registry := evals.NewEvalTypeRegistry()
			registry.Register(brokenCheck{scored})
			for _, direction := range []string{"input", "output"} {
				conv, err := Open(writeValidatorPack(t, `{"type": "failing", "enabled": true, "message": "`+brunoMessage+`",
					"params": {"direction": "`+direction+`", "message_template": "`+template+`"}}`), "main",
					WithProvider(brunoReplyProvider()), WithSkipSchemaValidation(), WithEvalRegistry(registry),
					WithVariables(map[string]string{"customer_name": "Ana"}))
				require.NoError(t, err)
				resp, err := conv.Send(context.Background(), "hello")
				require.NoError(t, err)
				assert.Equal(t, want, resp.Text(), "%s scored %t", direction, scored)
				require.NoError(t, conv.Close())
			}
		}
	}
}

func TestMessageTemplate_CompositionStep(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flow.pack.json")
	require.NoError(t, os.WriteFile(path, []byte(`{
		"name": "flow", "version": "v1",
		"prompts": {"main": {"system_template": "You work for {{brand}}.",
			"variables": [{"name": "brand", "type": "string", "required": false, "default": "Acme"}], "validators": [`+
		templated("output", "Sorry {{customer_name}}, I can't discuss that with {{brand}}.")+`]}},
		"compositions": {"flow": {"version": 1, "output": "s",
			"steps": [{"id": "s", "kind": "prompt", "prompt_task": "main", "input": "${input}"}]}}
	}`), 0o600))
	conv, err := OpenComposition(path, "flow", WithProvider(brunoReplyProvider()), WithSkipSchemaValidation(),
		WithVariables(map[string]string{"customer_name": "Ana"}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	resp, err := conv.Send(context.Background(), "who is in the family?")
	require.NoError(t, err)
	assert.Equal(t, `"Sorry Ana, I can't discuss that with Acme."`, resp.Text())
}

// A check that asks a service says so when it could not, so its error is not shown either.
func TestMessageTemplate_ServiceDown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "stack trace", http.StatusInternalServerError)
	}))
	broken := srv.URL
	down := httptest.NewServer(nil)
	down.Close()
	t.Cleanup(srv.Close)
	for _, check := range []string{
		`"rest_eval", "params": {"url": "` + down.URL + `"`, `"rest_eval", "params": {"url": "` + broken + `"`,
		`"a2a_eval", "params": {"agent_url": "` + down.URL + `"`,
	} {
		conv, err := Open(writeValidatorPack(t, `{"enabled": true, "message": "`+brunoMessage+`", "type": `+check+
			`, "direction": "input", "message_template": "No: {{reason}}"}}`), "main",
			WithProvider(brunoReplyProvider()), WithSkipSchemaValidation())
		require.NoError(t, err)
		resp, err := conv.Send(context.Background(), "hello")
		require.NoError(t, err)
		assert.Equal(t, brunoMessage, resp.Text(), check)
		require.NoError(t, conv.Close())
	}
}
