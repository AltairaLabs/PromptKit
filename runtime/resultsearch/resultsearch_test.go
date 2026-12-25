package resultsearch

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

func TestSearch(t *testing.T) {
	long := strings.Repeat("x", 500)
	results := []tools.ShortenedResult{
		{Tool: "read", Args: json.RawMessage(`{"n":1}`), Text: long + "The Zebra (1)" + long + "zebra" + long},
		{Tool: "list", Text: "ZEBRA, zebra"},
		{Tool: "read", Text: "a horse"},
	}
	assert.Equal(t, Found{Total: 4, Matches: []Match{
		{Tool: "read", Args: json.RawMessage(`{"n":1}`), Text: strings.Repeat("x", 96) + "The Zebra (1)" + strings.Repeat("x", 96)},
		{Tool: "read", Args: json.RawMessage(`{"n":1}`), Text: strings.Repeat("x", 100) + "zebra" + strings.Repeat("x", 100)},
		{Tool: "list", Text: "ZEBRA, zebra"}, // both
	}}, Search(results, "zebra"))
	assert.Equal(t, 1, Search(results, "zebra (1)").Total, "the text is no pattern")
	assert.Equal(t, Found{Matches: []Match{}}, Search(results, "lion"))
}

// Arguments that are long are left out: they would come with each match.
func TestSearch_LongArguments(t *testing.T) {
	long := json.RawMessage(`"` + strings.Repeat("x", 500) + `"`)
	found := Search([]tools.ShortenedResult{{Tool: "write", Args: long, Text: "an error"}}, "error")
	assert.Equal(t, []Match{{Tool: "write", Text: "an error"}}, found.Matches)
}

// It says how many places there are, and returns the latest of them, in order.
func TestSearch_Many(t *testing.T) {
	var results []tools.ShortenedResult
	for i := range 25 {
		results = append(results, tools.ShortenedResult{Text: fmt.Sprintf("balance: %d", i)})
	}
	found := Search(results, "balance")
	assert.Equal(t, 25, found.Total)
	require.Len(t, found.Matches, 20)
	assert.Equal(t, "balance: 5", found.Matches[0].Text)
	assert.Equal(t, "balance: 24", found.Matches[19].Text)

	found = Search([]tools.ShortenedResult{{Text: strings.Repeat("here"+strings.Repeat(".", 300), 50)}}, "here")
	assert.Equal(t, 50, found.Total)
	assert.Len(t, found.Matches, 20)
}

// A call whose arguments were no JSON does not spoil the search.
func TestSearch_BrokenArguments(t *testing.T) {
	found := Search([]tools.ShortenedResult{{Tool: "read", Args: json.RawMessage(`{"page":`), Text: "a zebra"}}, "zebra")
	_, err := json.Marshal(found)
	require.NoError(t, err)
	assert.Equal(t, []Match{{Tool: "read", Text: "a zebra"}}, found.Matches)
}

// What is around a match is never cut inside a character.
func TestSearch_WholeCharacters(t *testing.T) {
	found := Search([]tools.ShortenedResult{{Text: strings.Repeat("é", 200) + "k" + strings.Repeat("世", 200)}}, "K")
	require.Len(t, found.Matches, 1)
	assert.Equal(t, strings.Repeat("é", 50)+"k"+strings.Repeat("世", 34), found.Matches[0].Text)
}

func TestCapability(t *testing.T) {
	c := Capability{}
	assert.Equal(t, "result_search", c.Name())
	catalog, err := c.Tools(capability.CatalogConfig{})
	require.NoError(t, err)
	names := func(ds []*tools.ToolDescriptor) (out []string) {
		for _, d := range ds {
			out = append(out, d.Name)
		}
		return out
	}
	templates := func(name string) *tools.ToolDescriptor { return capability.Template(nil, catalog, name) }
	assert.Equal(t, []string{"result__search"}, names(c.Offer(capability.SessionView{Templates: templates})))
	assert.Empty(t, names(c.OfferInStep(capability.StepView{Templates: templates, StepTools: []string{"read"}})))
	assert.Equal(t, []string{"result__search"}, names(c.OfferInStep(capability.StepView{Templates: templates, StepTools: []string{"result__search"}})))

	execs, err := c.Bind(capability.SessionView{})
	require.NoError(t, err)
	exec := execs[0].(tools.CallExecutor)
	assert.Equal(t, catalog[0].Mode, exec.Name())
	_, err = exec.Execute(context.Background(), catalog[0], nil)
	require.ErrorIs(t, err, errNeedsCall)

	shortened := func() []tools.ShortenedResult { return []tools.ShortenedResult{{Tool: "read", Text: "a zebra"}} }
	for args, want := range map[string]string{
		`{"find":"zebra"}`: `{"matches":[{"tool":"read","text":"a zebra"}],"total":1}`, `{"find":""}`: "", `{"find":1}`: "",
	} {
		out, _, err := exec.ExecuteCall(t.Context(), catalog[0], tools.ToolCall{Args: json.RawMessage(args), Shortened: shortened})
		assert.Equal(t, want == "", err != nil, args)
		assert.Equal(t, want, string(out))
	}
	_, _, err = exec.ExecuteCall(t.Context(), catalog[0], tools.ToolCall{Args: json.RawMessage(`{"find":"a"}`)})
	assert.ErrorIs(t, err, errNeedsCall)
}
