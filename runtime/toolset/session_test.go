package toolset_test

import (
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/toolset"
)

func TestSessionToolset_RecomputeFollowsSessionEvents(t *testing.T) {
	f := newFixture(t, toolset.Sources{})
	in, _ := f.inputs("triage")
	s := toolset.NewSessionToolset(f.catalog, in)
	assert.Same(t, f.catalog, s.Catalog())
	assert.True(t, s.Allows("workflow__transition"))
	assert.False(t, s.Allows("refund"))

	in.Skills = []toolset.SkillActivation{refunds}
	s.Recompute(in)
	assert.True(t, s.Allows("refund"))
	refund, ok := s.Lookup("refund")
	require.True(t, ok)
	assert.Equal(t, toolset.SourceSkill, refund.Source)
	assert.Equal(t, "refunds", refund.Skill)

	in.Skills = []toolset.SkillActivation{revoked(refunds)}
	s.Recompute(in)
	assert.False(t, s.Allows("refund"), "a revoked skill's tool may not be called")
	_, ok = s.Lookup("refund")
	assert.True(t, ok, "a revoked skill's tool stays in the array")

	human, _ := f.inputs("human")
	s.Recompute(human)
	assert.Equal(t, []string{"lookup_order", "mcp__crm__get", "mcp__crm__put", "search_kb"}, s.Active())
	assert.Equal(t, []string{"lookup_order", "mcp__crm__get", "mcp__crm__put", "search_kb"}, names(s.Array()))
	_, ok = s.Lookup("workflow__transition")
	assert.False(t, ok)
}

func TestSessionToolset_ArrayIsACopy(t *testing.T) {
	f := newFixture(t, toolset.Sources{})
	in, _ := f.inputs("human")
	s := toolset.NewSessionToolset(f.catalog, in)
	got := s.Array()
	got[0] = toolset.Entry{}
	assert.Equal(t, "lookup_order", s.Array()[0].Descriptor.Name)
	active := s.Active()
	active[0] = "x"
	assert.Equal(t, "lookup_order", s.Active()[0])
}

func TestSessionToolset_ConcurrentRecomputeAndReadsSeeWholeResults(t *testing.T) {
	f := newFixture(t, toolset.Sources{})
	triage, _ := f.inputs("triage")
	human, _ := f.inputs("human")
	s := toolset.NewSessionToolset(f.catalog, triage)

	triageNames := []string{
		"lookup_order", "mcp__crm__get", "mcp__crm__put", "search_kb",
		"workflow__set_artifact", "workflow__transition",
	}
	humanNames := []string{"lookup_order", "mcp__crm__get", "mcp__crm__put", "search_kb"}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if (i+j)%2 == 0 {
					s.Recompute(triage)
				} else {
					s.Recompute(human)
				}
			}
		}(i)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				got := names(s.Array())
				if !slices.Equal(got, triageNames) && !slices.Equal(got, humanNames) {
					t.Errorf("read a partial array: %v", got)
					return
				}
			}
		}()
	}
	wg.Wait()
	s.Recompute(human)
	assert.Equal(t, humanNames, s.Active())
}

// Snapshot returns the array and active set of one computation, as copies.
func TestSessionToolset_SnapshotIsOneComputation(t *testing.T) {
	f := newFixture(t, toolset.Sources{})
	in, _ := f.inputs("triage")
	in.Skills = []toolset.SkillActivation{revoked(refunds)}
	s := toolset.NewSessionToolset(f.catalog, in)

	array, active := s.Snapshot()

	assert.Equal(t, names(s.Array()), names(array))
	assert.Equal(t, s.Active(), active)
	assert.Contains(t, names(array), "refund")
	assert.NotContains(t, active, "refund", "a revoked skill's tool is in the array only")
	active[0] = "changed"
	assert.NotEqual(t, "changed", s.Active()[0], "the active set returned is a copy")
}
