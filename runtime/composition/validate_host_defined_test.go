package composition

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// With HostDefined, what the schema allows but this runtime cannot run, or
// what the host may supply, is a warning: a vendor-namespaced step kind, a
// reduce strategy outside the v1 set and an undefined tool. Without it they
// are errors. An unnamespaced unknown kind is an error either way, since the
// schema rejects it.
func TestValidate_HostDefinedFindingsAreWarnings(t *testing.T) {
	c := &Composition{Version: 1, Output: "par", Steps: []*Step{
		{ID: "judge", Kind: "acme.judge"},
		{ID: "bogus", Kind: "judge"},
		{ID: "t", Kind: KindTool, Tool: "host_tool"},
		{ID: "par", Kind: KindParallel,
			Branches: []*Step{
				{ID: "b1", Kind: KindPrompt, PromptTask: "p"},
				{ID: "b2", Kind: KindPrompt, PromptTask: "p"},
			},
			Reduce: &Reducer{Strategy: "merge", Into: "out"}},
	}}
	vendor := `compositions["f"].steps["judge"]: unknown kind "acme.judge"`
	bogus := `compositions["f"].steps["bogus"]: unknown kind "judge"`
	tool := `compositions["f"].steps["t"]: tool "host_tool" does not reference a valid tool`
	reduce := `compositions["f"].steps["par"]: reduce.strategy "merge" is not valid (append|replace|barrier)`
	avail := Available{Prompts: []string{"p"}}

	strict := Validate("f", c, avail)
	assert.ElementsMatch(t, []string{vendor, bogus, tool, reduce}, strict.Errors)

	avail.HostDefined = true
	lenient := Validate("f", c, avail)
	assert.Equal(t, []string{bogus}, lenient.Errors)
	assert.ElementsMatch(t, []string{vendor, tool, reduce}, lenient.Warnings)
}
