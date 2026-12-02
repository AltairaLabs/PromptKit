package provider

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	providersmock "github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// RequestMessages rewrites what each round sends the model, on the unary and
// the streaming path, and leaves the turn's own messages as they were.
func TestProviderStage_RequestMessagesRewritesWhatIsSent(t *testing.T) {
	for name, streaming := range map[string]bool{"unary": false, "streaming": true} {
		t.Run(name, func(t *testing.T) {
			prov := &requestRecordingProvider{Provider: providersmock.NewProvider("p", "m", false)}
			var p providers.Provider = prov
			if !streaming {
				p = &nonStreamingProvider{Provider: prov}
			}
			var calls int
			stage := NewProviderStageWithHooks(p, nil, nil, &ProviderConfig{
				MaxTokens: 100,
				RequestMessages: func(msgs []types.Message) []types.Message {
					calls++
					out := make([]types.Message, len(msgs))
					for i, m := range msgs {
						m.Content = strings.ToUpper(m.Content)
						out[i] = m
					}
					return out
				},
			}, nil, nil)
			history := []types.Message{
				{Role: core.RoleUser, Content: "hello"},
				{Role: core.RoleAssistant, Content: "Hi!"},
				{Role: core.RoleUser, Content: "what time is it"},
			}
			elems := make([]core.StreamElement, len(history))
			for i := range history {
				elems[i] = core.NewMessageElement(&history[i])
			}
			runTestStage(t, stage, elems)

			require.Len(t, prov.seen, 1)
			assert.Equal(t, []string{"user:HELLO", "assistant:HI!", "user:WHAT TIME IS IT"}, roleLines(prov.seen[0]))
			assert.Equal(t, 1, calls)
			assert.Equal(t, "hello", history[0].Content, "the turn's messages are not rewritten")
		})
	}
}

// The structured-output re-ask is a request to the model too: RequestMessages
// rewrites what it sends, as it does every round's.
func TestFinalTurn_ReaskSendsRequestMessages(t *testing.T) {
	p := &reaskHistorySpy{schemaSpyProvider: &schemaSpyProvider{toolRounds: 1}}
	reg := registryWithTools(t, "probe")
	reg.RegisterExecutor(staticExecutor{})
	turnState := core.NewTurnState()
	turnState.SystemPrompt = "sys"
	turnState.AllowedTools = []string{"probe"}
	stage := NewProviderStageWithTurnState(p, reg, nil, &ProviderConfig{
		MaxTokens: 100, ResponseFormat: jsonSchemaFormat(),
		RequestMessages: func(msgs []types.Message) []types.Message {
			out := make([]types.Message, len(msgs))
			for i, m := range msgs {
				m.Content = strings.ToUpper(m.Content)
				out[i] = m
			}
			return out
		},
	}, nil, nil, turnState)
	userMsg := types.Message{Role: core.RoleUser, Content: "go"}
	runTestStage(t, stage, []core.StreamElement{core.NewMessageElement(&userMsg)})

	require.Len(t, p.seen, 3, "a tool round, the round that ends the loop, and the re-ask")
	for i, msgs := range p.seen {
		require.NotEmpty(t, msgs, "call %d", i+1)
		assert.Equal(t, "user:GO", roleLines(msgs)[0], "call %d sends the rewritten messages", i+1)
	}
}
