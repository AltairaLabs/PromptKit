package skills

import (
	"path/filepath"
	"slices"
	"testing"
)

// A skill's allowed-tools are exact names (#2958): an entry with a "*" is
// rejected when the skill is parsed, and the error names the skill.
func TestParseSkillContent_GlobAllowedToolsEntryIsAnError(t *testing.T) {
	content := "---\nname: mcp-search\ndescription: Search\nallowed-tools:\n  - refund\n  - mcp__docs__*\n---\nSearch.\n"

	_, _, err := ParseSkillContent([]byte(content))

	want := `skill "mcp-search": allowed-tools entry "mcp__docs__*" is a pattern; ` +
		`a skill grants tools by exact name`
	if err == nil || err.Error() != want {
		t.Fatalf("ParseSkillContent error = %v, want %q", err, want)
	}
}

// Discovery fails on such a skill, with the skill's name in the error.
func TestRegistryDiscover_GlobAllowedToolsEntryFailsDiscovery(t *testing.T) {
	dir := t.TempDir()
	writeSkillWithTools(t, dir, "mcp-search", "Search", "Search.", []string{"mcp__docs__*"})

	err := NewRegistry().Discover([]SkillSource{{Dir: dir}})

	path := filepath.Join(dir, "mcp-search", skillMDFile)
	want := "discovering skills in " + dir + ": parsing " + path + ": parsing skill metadata " + path +
		`: skill "mcp-search": allowed-tools entry "mcp__docs__*" is a pattern; a skill grants tools by exact name`
	if err == nil || err.Error() != want {
		t.Fatalf("Discover error = %v, want %q", err, want)
	}
}

// A skill may grant an MCP tool by exact name whatever the pack declares
// (#2958): the session checks it against its MCP servers' tools. A non-MCP
// name the pack does not declare is still dropped, and a pack with no tools
// no longer drops every grant.
func TestExecutor_GrantsKeepMCPNames(t *testing.T) {
	dir := t.TempDir()
	writeSkillWithTools(t, dir, "docs", "Docs", "Read docs.",
		[]string{"mcp__docs__search", "not_in_pack", "mcp__docs__fetch"})
	writeSkillWithTools(t, dir, "refunds", "Refunds", "Refund.", []string{"refund", "mcp__pay__refund"})

	for _, pack := range [][]string{nil, {"refund"}} {
		exec := newTestExecutor(t, dir, pack, 0)
		_, added, err := exec.Activate("docs")
		if err != nil {
			t.Fatalf("pack %v: Activate: %v", pack, err)
		}
		if want := []string{"mcp__docs__fetch", "mcp__docs__search"}; !slices.Equal(added, want) {
			t.Fatalf("pack %v: Activate added %v, want %v", pack, added, want)
		}
		grants := exec.GrantsIn(nil)
		if len(grants) != 1 || !slices.Equal(grants[0].Tools, added) {
			t.Fatalf("pack %v: GrantsIn = %+v, want docs granting %v", pack, grants, added)
		}
	}

	exec := newTestExecutor(t, dir, []string{"refund"}, 0)
	got := exec.RegisteredGrants()
	want := []SkillGrant{
		{Name: "docs", Tools: []string{"mcp__docs__fetch", "mcp__docs__search"}},
		{Name: "refunds", Tools: []string{"mcp__pay__refund", "refund"}},
	}
	if len(got) != len(want) {
		t.Fatalf("RegisteredGrants = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i].Name != want[i].Name || !slices.Equal(got[i].Tools, want[i].Tools) || got[i].Revoked {
			t.Fatalf("RegisteredGrants[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
	if g := exec.GrantableTools(); !slices.Equal(g, []string{"mcp__docs__fetch", "mcp__docs__search",
		"mcp__pay__refund", "refund"}) {
		t.Fatalf("GrantableTools = %v", g)
	}
}
