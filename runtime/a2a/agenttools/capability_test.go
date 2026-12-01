package agenttools

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/capability/capabilitytest"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

var members = map[string]bool{"summarizer": true, "translator": true}

func isMember(name string) bool { return members[name] }

// The one rule for what names an agent member (#1952): the bare member key,
// or that key qualified with the a2a namespace.
func TestResolveMember(t *testing.T) {
	cases := []struct {
		name       string
		wantMember string
		wantOK     bool
		wantTypo   bool
	}{
		{"summarizer", "summarizer", true, false},
		{"a2a__summarizer", "summarizer", true, false},
		{"a2a__sumariser", "", false, true},
		// A bridge tool is a2a__{agent}__{skill}: not a member reference.
		{"a2a__remote__lookup", "", false, false},
		{"search", "", false, false},
		{"mcp__summarizer", "", false, false},
		{"", "", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			member, ok := ResolveMember(tc.name, isMember)
			assert.Equal(t, tc.wantMember, member)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.wantTypo, IsUnknownMemberReference(tc.name, isMember))
		})
	}
}

func memberTool(name string) *tools.ToolDescriptor {
	return &tools.ToolDescriptor{Name: "a2a__" + name, Description: name, Mode: ToolMode}
}

func testCapability() *Capability {
	return NewCapability(Config{
		Members: map[string][]*tools.ToolDescriptor{
			"summarizer": {memberTool("summarizer")},
			"translator": {memberTool("translator")},
		},
		Bridges: []*tools.ToolDescriptor{{Name: "a2a__remote__lookup", Mode: ToolMode}},
	})
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	logger.SetOutput(&buf)
	t.Cleanup(func() { logger.SetOutput(nil) })
	return &buf
}

func strp(s string) *string { return &s }

func TestCapability_Offer(t *testing.T) {
	c := testCapability()
	cases := []struct {
		name        string
		promptTools []string
		want        []string
	}{
		{"bare member", []string{"summarizer"}, []string{"a2a__summarizer", "a2a__remote__lookup"}},
		{"qualified member", []string{"a2a__translator"}, []string{"a2a__translator", "a2a__remote__lookup"}},
		{"both spellings once", []string{"a2a__summarizer", "summarizer"},
			[]string{"a2a__summarizer", "a2a__remote__lookup"}},
		{"prompt order", []string{"translator", "search", "summarizer"},
			[]string{"a2a__translator", "a2a__summarizer", "a2a__remote__lookup"}},
		{"no members listed", nil, []string{"a2a__remote__lookup"}},
		{"typo", []string{"a2a__sumariser"}, []string{"a2a__remote__lookup"}},
	}
	states := map[string]*packspec.WorkflowState{
		"no workflow": nil,
		"internal":    {},
		"external":    {Orchestration: strp("external")},
		"composition": {Orchestration: strp("composition")},
		"terminal":    {Terminal: new(bool)},
	}
	var views []capability.SessionView
	for _, tc := range cases {
		for stateName, state := range states {
			t.Run(tc.name+"/"+stateName, func(t *testing.T) {
				view := capability.SessionView{PromptTools: tc.promptTools, State: state}
				views = append(views, view)
				assert.Equal(t, tc.want, capability.Names(c.Offer(view)))
			})
		}
	}
	capabilitytest.Contract(t, c, views, []capability.StepView{{StepTools: []string{"summarizer"}}})
}

func TestCapability_OfferWarnsOnceAboutAMisspelledMember(t *testing.T) {
	logs := captureLogs(t)
	c := testCapability()
	view := capability.SessionView{PromptTools: []string{"a2a__sumariser"}}
	c.Offer(view)
	c.Offer(view)

	assert.Equal(t, 1, strings.Count(logs.String(), "a2a__sumariser"), logs.String())
	assert.Contains(t, logs.String(), "no agent member matches the name")
	assert.Contains(t, logs.String(), "WARN")
}

func TestCapability_OfferInStep(t *testing.T) {
	c := testCapability()
	cases := []struct {
		name      string
		stepTools []string
		want      []string
	}{
		{"member only, no bridge", []string{"translator"}, []string{"a2a__translator"}},
		{"bridge named", []string{"a2a__remote__lookup", "a2a__summarizer"},
			[]string{"a2a__summarizer", "a2a__remote__lookup"}},
		{"nothing named", []string{"search"}, []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, capability.Names(c.OfferInStep(capability.StepView{StepTools: tc.stepTools})))
		})
	}
}

func TestCapability_ToolsAndBind(t *testing.T) {
	c := testCapability()
	assert.Equal(t, "a2a", c.Name())
	own, err := c.Tools(capability.CatalogConfig{})
	require.NoError(t, err)
	assert.Equal(t, []string{"a2a__summarizer", "a2a__translator", "a2a__remote__lookup"}, capability.Names(own))

	none, err := c.Bind(capability.SessionView{})
	require.NoError(t, err)
	assert.Nil(t, none, "no executor configured")
	exec := &namedExec{}
	bound, err := NewCapability(Config{Executor: exec}).Bind(capability.SessionView{})
	require.NoError(t, err)
	require.Len(t, bound, 1)
	assert.Same(t, exec, bound[0])
}

type namedExec struct{}

func (*namedExec) Name() string { return ToolMode }
func (*namedExec) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return nil, nil
}

// Inside a step a misspelled member is skipped silently: the warning belongs
// to the prompt's tools list.
func TestCapability_OfferInStepDoesNotWarn(t *testing.T) {
	logs := captureLogs(t)
	got := testCapability().OfferInStep(capability.StepView{StepTools: []string{"a2a__sumariser"}})
	assert.Empty(t, got)
	assert.NotContains(t, logs.String(), "a2a__sumariser")
}
