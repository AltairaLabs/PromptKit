package sdk

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/AltairaLabs/PromptKit/runtime/v2/a2a"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A workflow opens a conversation per state; the remote agent's card is
// fetched once for the whole workflow, and the agent's tools are still
// offered in the later states (#2962).
func TestWorkflow_A2AAgentCardIsFetchedOncePerWorkflow(t *testing.T) {
	var gets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gets.Add(1)
		_ = json.NewEncoder(w).Encode(a2a.AgentCard{
			Name:   "remote",
			Skills: []a2a.AgentSkill{{ID: "lookup", Name: "Lookup"}},
		})
	}))
	defer srv.Close()

	wc, err := OpenWorkflow(writeWorkflowTestPack(t, workflowPackJSON),
		WithSkipSchemaValidation(),
		WithProvider(mock.NewProvider("mock", "mock-model", false)),
		WithA2AAgent(NewA2AAgent(srv.URL)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })

	first := agentToolNames(wc.ActiveConversation().ToolRegistry().List())
	require.Equal(t, []string{"a2a__remote__lookup"}, first, "the agent's skill is a tool in the first state")

	state, err := wc.Transition("InfoComplete")
	require.NoError(t, err)
	require.Equal(t, "processing", state)

	assert.Equal(t, first, agentToolNames(wc.ActiveConversation().ToolRegistry().List()),
		"the second state offers the same agent tools")
	assert.Equal(t, int32(1), gets.Load(), "one card fetch for the workflow, not one per state")
}

// agentToolNames returns the sorted registry names that belong to the remote
// agent, leaving out the SDK's own tools.
func agentToolNames(names []string) []string {
	var out []string
	for _, n := range names {
		if strings.Contains(n, "a2a__remote__") {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}

// Two workflows opened with the same options share no discovery state: each
// fetches the card once for itself.
func TestWorkflow_A2AAgentDiscoveryIsNotSharedBetweenWorkflows(t *testing.T) {
	var gets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gets.Add(1)
		_ = json.NewEncoder(w).Encode(a2a.AgentCard{
			Name:   "remote",
			Skills: []a2a.AgentSkill{{ID: "lookup", Name: "Lookup"}},
		})
	}))
	defer srv.Close()

	packPath := writeWorkflowTestPack(t, workflowPackJSON)
	for i := 1; i <= 2; i++ {
		wc, err := OpenWorkflow(packPath,
			WithSkipSchemaValidation(),
			WithProvider(mock.NewProvider("mock", "mock-model", false)),
			WithA2AAgent(NewA2AAgent(srv.URL)),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = wc.Close() })
		_, err = wc.Transition("InfoComplete")
		require.NoError(t, err)
		assert.Equal(t, int32(i), gets.Load(), "each workflow discovers once, independently")
	}
}

// A Required agent whose card cannot be fetched fails OpenWorkflow with the
// agent's error, through the discovery shared by the workflow's states.
func TestWorkflow_RequiredA2AAgentDiscoveryFailureFailsOpen(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	defer srv.Close()

	_, err := OpenWorkflow(writeWorkflowTestPack(t, workflowPackJSON),
		WithSkipSchemaValidation(),
		WithProvider(mock.NewProvider("mock", "mock-model", false)),
		WithA2AAgent(NewA2AAgent(srv.URL).Required()),
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "a2a agent "+srv.URL)
	assert.Contains(t, err.Error(), "discover")
}
