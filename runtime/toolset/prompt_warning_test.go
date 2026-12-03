package toolset_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/a2a/agenttools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/memory"
	"github.com/AltairaLabs/PromptKit/runtime/v2/skills"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/toolset"
	"github.com/AltairaLabs/PromptKit/runtime/v2/workflow"
)

const unknownPromptToolWarning = "toolset: prompt names a tool the session does not have"

// capabilitiesFixture is a catalog with every capability that owns tools a
// prompt may list: workflow, skills, memory, and a2a with one agent member
// and one remote-agent bridge.
func capabilitiesFixture(t *testing.T) *fixture {
	t.Helper()
	a2a := agenttools.NewCapability(agenttools.Config{
		Members: map[string][]*tools.ToolDescriptor{
			"summarizer": {tool("a2a__summarizer", agenttools.ToolMode)},
		},
		Bridges:  []*tools.ToolDescriptor{tool("a2a__research_agent__search_papers", agenttools.ToolMode)},
		Executor: &stubExecutor{name: agenttools.ToolMode},
	})
	return newFixture(t, toolset.Sources{Capabilities: []capability.Capability{
		skills.NewCapability(skills.NewExecutor(skills.ExecutorConfig{Registry: skills.NewRegistry()})),
		memory.NewCapability(memory.CapabilityConfig{Store: memory.NewInMemoryStore()}),
		a2a,
	}})
}

// warnedTools returns the tool of each unknown-prompt-tool warning logged.
func warnedTools(log string) []string {
	var out []string
	for _, line := range strings.Split(log, "\n") {
		if !strings.Contains(line, unknownPromptToolWarning) {
			continue
		}
		_, after, ok := strings.Cut(line, "tool=")
		if ok {
			out = append(out, strings.Fields(after)[0])
		}
	}
	return out
}

func TestCompute_PromptListedCapabilityToolIsNotWarnedAbout(t *testing.T) {
	cases := []struct {
		name  string
		state string
		entry string
	}{
		{"workflow transition offered at the state", "triage", workflow.TransitionToolName},
		{"workflow transition the state withholds", "human", workflow.TransitionToolName},
		{"workflow artifact tool the state withholds", "human", workflow.ArtifactToolName},
		{"skill activate", "triage", skills.SkillActivateTool},
		{"skill deactivate", "triage", skills.SkillDeactivateTool},
		{"skill read resource", "triage", skills.SkillReadResourceTool},
		{"memory recall", "triage", memory.RecallToolName},
		{"memory remember", "triage", memory.RememberToolName},
		{"a2a remote-agent bridge tool", "triage", "a2a__research_agent__search_papers"},
		{"a2a agent member, qualified", "triage", "a2a__summarizer"},
		{"a2a agent member, bare key", "triage", "summarizer"},
	}
	f := capabilitiesFixture(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := captureLog(t)
			in, _ := f.inputs(tc.state)
			in.View.PromptTools = []string{tc.entry, "nope"}
			toolset.Compute(f.catalog, in)
			assert.Equal(t, []string{"nope"}, warnedTools(buf.String()),
				"only the name nothing in the session supplies is warned about")
		})
	}
}

func TestCompute_PromptListedCapabilityToolsDoNotChangeTheOffer(t *testing.T) {
	f := capabilitiesFixture(t)
	in, _ := f.inputs("triage")
	in.View.PromptTools = []string{"search_kb", "summarizer"}
	array, active := toolset.Compute(f.catalog, in)
	want := []string{
		"a2a__research_agent__search_papers", "a2a__summarizer",
		memory.ForgetToolName, memory.ListToolName, memory.RecallToolName, memory.RememberToolName,
		"search_kb", skills.SkillActivateTool, skills.SkillDeactivateTool, skills.SkillReadResourceTool,
		workflow.ArtifactToolName, workflow.TransitionToolName,
	}
	assert.Equal(t, want, names(array))
	assert.Equal(t, want, active)
}

func TestCompute_UnknownPromptToolWarningNamesTheTool(t *testing.T) {
	buf := captureLog(t)
	f := capabilitiesFixture(t)
	in, _ := f.inputs("triage")
	in.View.PromptTools = []string{"ghost_tool", workflow.TransitionToolName, "search_kb", "summarize"}
	array, _ := toolset.Compute(f.catalog, in)
	require.Contains(t, names(array), "search_kb")
	assert.Equal(t, []string{"ghost_tool", "summarize"}, warnedTools(buf.String()))
}

func TestCompute_PromptListedClientToolIsNotWarnedAbout(t *testing.T) {
	buf := captureLog(t)
	f := newFixture(t, toolset.Sources{})
	in, _ := f.inputs("triage")
	in.View.PromptTools = []string{"client_gps", "nope"}
	in.ClientTools = []*tools.ToolDescriptor{tool("client_gps", "client")}
	array, _ := toolset.Compute(f.catalog, in)
	assert.Equal(t, toolset.SourceClient, entryNamed(t, array, "client_gps").Source)
	assert.Equal(t, []string{"nope"}, warnedTools(buf.String()))
}
