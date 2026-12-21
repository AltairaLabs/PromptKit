package skills

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// linkedSkillsDir makes real/hello/SKILL.md (with a resource) under a temp
// dir, and a symlink "skills" to real beside it, and returns the link.
func linkedSkillsDir(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	real := filepath.Join(root, "real")
	skillDir := writeTestSkill(t, real, "hello", "Says hello", "Greet the user.")
	if err := os.WriteFile(filepath.Join(skillDir, "notes.txt"), []byte("resource body"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "skills")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	return link
}

// A skills source whose path is a symlink to a directory finds the skills in
// it (#3100). filepath.Walk lstats its root, so the link was taken for a file
// and nothing under it was found.
func TestDiscover_SymlinkedSourceDirectoryFindsItsSkills(t *testing.T) {
	link := linkedSkillsDir(t)

	reg := NewRegistry()
	if err := reg.Discover([]SkillSource{{Dir: link}}); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	list := reg.List()
	if len(list) != 1 || list[0].Name != "hello" || list[0].Description != "Says hello" {
		t.Fatalf("List() = %+v, want the one skill under the link", list)
	}
	skill, err := reg.Load("hello")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if skill.Instructions != "Greet the user." {
		t.Errorf("Instructions = %q", skill.Instructions)
	}
	// The skill is presented under the path the source named, so workflow
	// filters written against it (skills/...) still match.
	if want := filepath.Join(link, "hello"); skill.Path != want {
		t.Errorf("Path = %q, want %q", skill.Path, want)
	}
	if got := reg.ListForDir(link); len(got) != 1 || got[0].Name != "hello" {
		t.Errorf("ListForDir(%q) = %+v, want hello", link, got)
	}
	body, err := reg.ReadResource("hello", "notes.txt")
	if err != nil || string(body) != "resource body" {
		t.Errorf("ReadResource = %q, %v; want the resource", body, err)
	}
}

// A directory source that yields no skills is reported, naming its path: a
// wrong path or an empty directory otherwise left only "count=0".
func TestDiscover_DirectoryWithNoSkillsWarnsNamingIt(t *testing.T) {
	logs := captureSkillWarnLogs(t)
	empty := t.TempDir()
	full := t.TempDir()
	writeTestSkill(t, full, "hello", "Says hello", "Greet the user.")

	reg := NewRegistry()
	if err := reg.Discover([]SkillSource{{Dir: empty}, {Dir: full}}); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	out := logs.String()
	if !strings.Contains(out, "no skills found") || !strings.Contains(out, empty) {
		t.Errorf("want a warning naming %q; got:\n%s", empty, out)
	}
	if strings.Contains(out, full) {
		t.Errorf("a source that found skills must not be reported; got:\n%s", out)
	}
}

// A source that names a SKILL.md through a symlink, whatever the target's
// file name, still registers the skill.
func TestDiscover_SymlinkedSkillFileStillRegisters(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "greet.md")
	content := "---\nname: greet\ndescription: Greets\n---\n\nSay hi."
	if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "SKILL.md")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	reg := NewRegistry()
	if err := reg.Discover([]SkillSource{{Dir: link}}); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	if list := reg.List(); len(list) != 1 || list[0].Name != "greet" {
		t.Fatalf("List() = %+v, want greet", list)
	}
}

// A source that is a dangling symlink does not fail discovery, as before; it
// finds no skills and says so.
func TestDiscover_DanglingSymlinkSourceWarnsAndFindsNothing(t *testing.T) {
	logs := captureSkillWarnLogs(t)
	root := t.TempDir()
	link := filepath.Join(root, "skills")
	if err := os.Symlink(filepath.Join(root, "gone"), link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	reg := NewRegistry()
	if err := reg.Discover([]SkillSource{{Dir: link}}); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	if list := reg.List(); len(list) != 0 {
		t.Errorf("List() = %+v, want none", list)
	}
	if out := logs.String(); !strings.Contains(out, "no skills found") || !strings.Contains(out, link) {
		t.Errorf("want a warning naming %q; got:\n%s", link, out)
	}
}
