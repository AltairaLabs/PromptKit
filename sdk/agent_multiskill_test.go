package sdk

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/a2a"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/sdk/v2/internal/pack"
)

// multiSkillMemberCapability builds the capability a pack with one agent
// member produces, then gives that member a card with the given skills.
func multiSkillMemberCapability(t *testing.T, baseURL string, skills []a2a.AgentSkill) *A2ACapability {
	t.Helper()
	cap := NewA2ACapability()
	cap.endpointResolver = &StaticEndpointResolver{BaseURL: baseURL}
	p := &pack.Pack{Pack: packspec.Pack{
		ID:      "test",
		Prompts: map[string]*pack.Prompt{"orchestrator": {ID: "orchestrator", Tools: []string{"worker"}}},
		Agents: &pack.AgentsConfig{
			Entry:   "orchestrator",
			Members: map[string]*pack.AgentDef{"worker": {Description: "A worker agent"}},
		},
	}}
	require.NoError(t, cap.Init(CapabilityContext{Pack: p, PromptName: "orchestrator"}))
	cap.agentResolver.cards["worker"].Skills = skills
	return cap
}

// A member whose card lists several skills is one tool: the model sees every
// skill in its description, and the call names no skill, so the remote agent
// routes (#2961). Before, each skill registered as a2a__worker and only the
// last survived.
func TestAgentMember_SeveralCardSkillsAreOneToolWithNoSkillID(t *testing.T) {
	var mu sync.Mutex
	var sent []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.NotFound(w, r)
			return
		}
		var req a2a.JSONRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		var params map[string]any
		_ = json.Unmarshal(req.Params, &params)
		mu.Lock()
		sent = append(sent, params)
		mu.Unlock()
		text := "done"
		result, _ := json.Marshal(a2a.SendMessageResponse{Task: &a2a.Task{
			ID: "t",
			Status: a2a.TaskStatus{State: a2a.TaskStateCompleted, Message: &a2a.Message{
				Role: a2a.RoleAgent, Parts: []a2a.Part{{Text: &text}},
			}},
		}})
		_ = json.NewEncoder(w).Encode(a2a.JSONRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: result})
	}))
	defer srv.Close()

	cap := multiSkillMemberCapability(t, srv.URL, []a2a.AgentSkill{
		{ID: "translate", Name: "Translate", Description: "Translates text"},
		{ID: "summarize", Name: "Summarize", Description: "Summarizes text"},
	})
	registry := tools.NewRegistry()
	cap.RegisterTools(registry)

	offered := registry.List()
	require.Equal(t, []string{"a2a__worker"}, offered)
	desc := registry.Get("a2a__worker")
	require.NotNil(t, desc)
	assert.Contains(t, desc.Description, "Translate: Translates text")
	assert.Contains(t, desc.Description, "Summarize: Summarizes text")
	assert.Empty(t, desc.A2AConfig.SkillID)

	_, err := registry.Execute(context.Background(), "a2a__worker", json.RawMessage(`{"query":"hi"}`))
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, sent, 1)
	msg, _ := sent[0]["message"].(map[string]any)
	require.NotNil(t, msg)
	assert.NotContains(t, msg, "metadata", "the call named a skill although the card lists several")
}

// A member with one skill keeps that skill's description and ID.
func TestAgentMember_SingleCardSkillKeepsItsIDAndDescription(t *testing.T) {
	cap := multiSkillMemberCapability(t, "http://localhost:9000", []a2a.AgentSkill{
		{ID: "translate", Name: "Translate", Description: "Translates text"},
	})
	registry := tools.NewRegistry()
	cap.RegisterTools(registry)

	desc := registry.Get("a2a__worker")
	require.NotNil(t, desc)
	assert.Equal(t, "Translates text", desc.Description)
	assert.Equal(t, "translate", desc.A2AConfig.SkillID)
}
