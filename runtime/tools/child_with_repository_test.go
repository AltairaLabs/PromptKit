package tools

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// childRepo is a ToolRepository holding the descriptors it is given.
type childRepo map[string]*ToolDescriptor

func (r childRepo) LoadTool(name string) (*ToolDescriptor, error) { return r[name], nil }
func (r childRepo) SaveTool(d *ToolDescriptor) error              { r[d.Name] = d; return nil }
func (r childRepo) ListTools() ([]string, error) {
	names := make([]string, 0, len(r))
	for n := range r {
		names = append(names, n)
	}
	return names, nil
}

func childDesc(name, desc string) *ToolDescriptor {
	return &ToolDescriptor{Name: name, Description: desc, Mode: "local", InputSchema: json.RawMessage(`{"type":"object"}`)}
}

// A child made with ChildWithRepository holds the repository's descriptors as
// its own: Get, GetTool, List and GetTools see them, the parent and its other
// children never do, and a descriptor of the same name the parent holds, even
// one registered after the child was made, wins over the repository's.
func TestChildWithRepository_HoldsTheRepositoryBeneathTheParent(t *testing.T) {
	parent := NewRegistry()
	require.NoError(t, parent.Register(childDesc("host_tool", "the host's")))
	require.NoError(t, parent.Register(childDesc("shadowed", "the host's shadowed")))
	repo := childRepo{
		"pack_tool": childDesc("pack_tool", "the pack's"),
		"shadowed":  childDesc("shadowed", "the pack's shadowed"),
		"late":      childDesc("late", "the pack's late"),
	}

	child := parent.ChildWithRepository(repo)
	sibling := parent.Child()

	got, err := child.GetTool("pack_tool")
	require.NoError(t, err)
	assert.Equal(t, "the pack's", got.Description)
	assert.Equal(t, "the host's shadowed", child.Get("shadowed").Description, "the parent's descriptor wins")
	assert.Equal(t, []string{"host_tool", "late", "pack_tool", "shadowed"}, child.List())
	assert.Equal(t, "the host's shadowed", child.GetTools()["shadowed"].Description)

	assert.Nil(t, parent.Get("pack_tool"), "the parent never holds the repository's descriptors")
	assert.Nil(t, sibling.Get("pack_tool"), "nor does another child of it")
	assert.Equal(t, []string{"host_tool", "shadowed"}, parent.List())

	require.NoError(t, parent.Register(childDesc("late", "the host's late")))
	assert.Equal(t, "the host's late", child.Get("late").Description,
		"a descriptor the parent gets later wins too")

	require.NoError(t, parent.Register(childDesc("added_later", "the host's later")))
	assert.Equal(t, "the host's later", child.Get("added_later").Description, "the parent stays live")

	require.NoError(t, child.Register(childDesc("via_child", "registered on the child")))
	assert.Equal(t, "registered on the child", parent.Get("via_child").Description,
		"Register still writes through to the parent")
}

// A nil parent's ChildWithRepository is a standalone registry holding the
// repository's descriptors.
func TestChildWithRepository_NilParent(t *testing.T) {
	var parent *Registry
	child := parent.ChildWithRepository(childRepo{"pack_tool": childDesc("pack_tool", "the pack's")})
	assert.Equal(t, []string{"pack_tool"}, child.List())
	assert.Equal(t, "the pack's", child.Get("pack_tool").Description)
}
