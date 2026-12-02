package sdk

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/printer"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The SDK is configuration over the runtime (#2956): no SDK code edits a tool
// registry. The forbidigo rule in .golangci.yml flags such an edit in the
// editor and in CI's lint job; this guard runs the same rule through go/types,
// for a run without golangci-lint. Both read a call as forbidigo does with
// analyze-types: the receiver's or package's name and the type, so
// providers.Register or an eval registry's Register is not a match and an
// aliased import is.

// configOnlyRule is one forbidigo pattern of the SDK rule.
type configOnlyRule struct {
	pattern string // matched against "<pkg name>.<Type>.<Method>" or "<pkg name>.<Func>"
	pkg     string // matched against the declaring package's path
}

// configOnlyRules are the SDK rule's patterns, as .golangci.yml states them
// (TestConfigOnlyGuard_RulesMatchGolangciConfig keeps the two in step).
var configOnlyRules = []configOnlyRule{
	{`^tools\.Registry\.(Register|Unregister|RegisterLocal|UnregisterLocal|RegisterExecutor|LoadToolFromBytes|AdoptExecutors)$`,
		`^github\.com/AltairaLabs/PromptKit/runtime/v2/tools$`},
	{`^workflow\.(RegisterTransitionTool|RegisterArtifactTool|TransitionExecutor\.RegisterForState)$`,
		`^github\.com/AltairaLabs/PromptKit/runtime/v2/workflow$`},
	{`^memory\.(RegisterMemoryTools|ToolProvider\.RegisterTools)$`,
		`^github\.com/AltairaLabs/PromptKit/runtime/v2/memory$`},
	{`^sdk\.[A-Za-z]*Capability\.(RegisterTools|RefreshTools|RegisterToolsForState|RefreshSkillIndex)$`,
		`^github\.com/AltairaLabs/PromptKit/sdk/v2$`},
}

// configOnlyAllowed reports whether a forbidden use is on the rule's
// allowlist, as the .golangci.yml exclusions state it: the rule covers sdk/
// but not sdk/examples/ (host code); capability_adapter.go may make any use,
// and conversation_executors.go only RegisterExecutor and AdoptExecutors.
func configOnlyAllowed(relPath, srcText string) bool {
	switch {
	case !strings.HasPrefix(relPath, "sdk/"), strings.HasPrefix(relPath, "sdk/examples/"):
		return true
	case relPath == "sdk/capability_adapter.go":
		return true
	case relPath == "sdk/conversation_executors.go":
		return conversationExecutorsAllowed.MatchString(srcText)
	default:
		return false
	}
}

// conversationExecutorsAllowed is the text the executors file's allowlist
// entry admits, as .golangci.yml's exclusion matches it.
var conversationExecutorsAllowed = regexp.MustCompile(`RegisterExecutor|AdoptExecutors`)

// forbidigoName is the name forbidigo with analyze-types matches a selector
// against, and the path of the package that declares what it selects: for a
// package's function, "<name>.<Func>"; for a method of a named type (pointer
// stripped), "<name>.<Type>.<Method>". ok is false for anything else.
func forbidigoName(info *types.Info, sel *ast.SelectorExpr) (name, pkgPath string, ok bool) {
	if id, isIdent := sel.X.(*ast.Ident); isIdent {
		if pn, isPkg := info.Uses[id].(*types.PkgName); isPkg {
			return pn.Imported().Name() + "." + sel.Sel.Name, pn.Imported().Path(), true
		}
	}
	tv, known := info.Types[sel.X]
	if !known {
		return "", "", false
	}
	t := tv.Type
	if p, isPtr := t.(*types.Pointer); isPtr {
		t = p.Elem()
	}
	t = types.Unalias(t)
	named, isNamed := t.(*types.Named)
	if !isNamed || named.Obj().Pkg() == nil {
		return "", "", false
	}
	pkg := named.Obj().Pkg()
	return pkg.Name() + "." + named.Obj().Name() + "." + sel.Sel.Name, pkg.Path(), true
}

// configOnlyViolations returns, as "<relPath>:<line>: <source>", every use in
// files that the SDK rule forbids and its allowlist does not admit. relPath
// maps a file name to its path from the repository root.
func configOnlyViolations(fset *token.FileSet, files []*ast.File, info *types.Info,
	relPath func(string) string,
) []string {
	compiled := make([][2]*regexp.Regexp, len(configOnlyRules))
	for i, r := range configOnlyRules {
		compiled[i] = [2]*regexp.Regexp{regexp.MustCompile(r.pattern), regexp.MustCompile(r.pkg)}
	}
	var out []string
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			sel, isSel := n.(*ast.SelectorExpr)
			if !isSel {
				return true
			}
			name, pkgPath, ok := forbidigoName(info, sel)
			if !ok {
				return true
			}
			for _, re := range compiled {
				if !re[0].MatchString(name) || !re[1].MatchString(pkgPath) {
					continue
				}
				pos := fset.Position(sel.Pos())
				var src bytes.Buffer
				_ = printer.Fprint(&src, fset, sel)
				rel := relPath(pos.Filename)
				if !configOnlyAllowed(rel, src.String()) {
					out = append(out, fmt.Sprintf("%s:%d: %s", rel, pos.Line, src.String()))
				}
			}
			return true
		})
	}
	return out
}

// goListPackage is what the guard reads of `go list -export -deps -json`.
type goListPackage struct {
	ImportPath string
	Dir        string
	Export     string
	GoFiles    []string
	Module     *struct{ Path string }
}

// sdkModulePath is the module this test is in.
const sdkModulePath = "github.com/AltairaLabs/PromptKit/sdk/v2"

// TestConfigOnlyGuard_SDKEditsNoToolRegistry type-checks every non-test file
// of every package of the sdk module and fails on each use the SDK rule
// forbids outside its allowlist.
func TestConfigOnlyGuard_SDKEditsNoToolRegistry(t *testing.T) {
	skipUnderMutationRun(t)
	pkgs := goListExport(t)
	exports := map[string]string{}
	for _, p := range pkgs {
		exports[p.ImportPath] = p.Export
	}
	fset := token.NewFileSet()
	imp := importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		file := exports[path]
		if file == "" {
			return nil, fmt.Errorf("no export data for %s", path)
		}
		return os.Open(file) //nolint:gosec // a path the go command just printed
	})
	moduleDir, err := filepath.Abs(".")
	require.NoError(t, err)
	relPath := func(name string) string {
		rel, relErr := filepath.Rel(moduleDir, name)
		if relErr != nil {
			return name
		}
		return "sdk/" + filepath.ToSlash(rel)
	}

	var violations []string
	checked := 0
	for _, p := range pkgs {
		if p.Module == nil || p.Module.Path != sdkModulePath || len(p.GoFiles) == 0 {
			continue
		}
		files := make([]*ast.File, 0, len(p.GoFiles))
		for _, name := range p.GoFiles {
			f, parseErr := parser.ParseFile(fset, filepath.Join(p.Dir, name), nil, parser.SkipObjectResolution)
			require.NoError(t, parseErr)
			files = append(files, f)
		}
		info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Uses: map[*ast.Ident]types.Object{}}
		conf := types.Config{Importer: imp}
		_, checkErr := conf.Check(p.ImportPath, fset, files, info)
		require.NoError(t, checkErr, "type-check %s", p.ImportPath)
		violations = append(violations, configOnlyViolations(fset, files, info, relPath)...)
		checked++
	}
	require.Greater(t, checked, 1, "the sdk package and its internal packages are checked")
	assert.Empty(t, violations, "the SDK edits no tool registry (#2956): configure the runtime catalog "+
		"or session toolset instead, or, if this is the adapter, put it in capability_adapter.go:\n  %s",
		strings.Join(violations, "\n  "))
}

// goListExport lists the sdk module's packages and their dependencies, with
// export data for each.
func goListExport(t *testing.T) []goListPackage {
	t.Helper()
	cmd := exec.Command("go", "list", "-export", "-deps",
		"-json=ImportPath,Dir,Export,GoFiles,Module", "./...")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	require.NoError(t, err, "go list: %s", stderr.String())
	var pkgs []goListPackage
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var p goListPackage
		if decErr := dec.Decode(&p); errors.Is(decErr, io.EOF) {
			break
		} else {
			require.NoError(t, decErr)
		}
		pkgs = append(pkgs, p)
	}
	return pkgs
}

// skipUnderMutationRun skips a guard no mutant of a condition or an operator
// can change, which the Mutation Gate would otherwise rerun per mutant
// (scripts/check-mutation-diff.sh sets PROMPTKIT_MUTATION_RUN).
func skipUnderMutationRun(t *testing.T) {
	t.Helper()
	if os.Getenv("PROMPTKIT_MUTATION_RUN") != "" {
		t.Skip("source guard: no mutant can change its result")
	}
}

// TestConfigOnlyGuard_FlagsAReintroducedEdit drives the checker over files
// that make each kind of forbidden use, so a checker that stops looking
// cannot leave the guard above passing on its own.
func TestConfigOnlyGuard_FlagsAReintroducedEdit(t *testing.T) {
	const src = `package sdk

import (
	reg "github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/workflow"
	"github.com/AltairaLabs/PromptKit/runtime/v2/memory"
)

type Capability interface{ RegisterTools(r *reg.Registry) }
type SkillsCapability struct{}
func (*SkillsCapability) RefreshSkillIndex(r *reg.Registry) {}

type evalRegistry struct{}
func (evalRegistry) Register(any) {}

func edits(r *reg.Registry, te *workflow.TransitionExecutor, c Capability, s *SkillsCapability, e evalRegistry) {
	_ = r.Register(nil)
	r.RegisterExecutor(nil)
	workflow.RegisterTransitionTool(r, nil)
	te.RegisterForState(r, nil)
	memory.RegisterMemoryTools(r)
	c.RegisterTools(r)
	s.RefreshSkillIndex(r)
	e.Register(nil)
	_ = r.Get("x")
}
`
	cases := []struct {
		file string
		want []string
	}{
		{"sdk/conversation.go", []string{
			"sdk/conversation.go:17: r.Register",
			"sdk/conversation.go:18: r.RegisterExecutor",
			"sdk/conversation.go:19: workflow.RegisterTransitionTool",
			"sdk/conversation.go:20: te.RegisterForState",
			"sdk/conversation.go:21: memory.RegisterMemoryTools",
			"sdk/conversation.go:22: c.RegisterTools",
			"sdk/conversation.go:23: s.RefreshSkillIndex",
		}},
		{"sdk/internal/pipeline/builder.go", []string{
			"sdk/internal/pipeline/builder.go:17: r.Register",
			"sdk/internal/pipeline/builder.go:18: r.RegisterExecutor",
			"sdk/internal/pipeline/builder.go:19: workflow.RegisterTransitionTool",
			"sdk/internal/pipeline/builder.go:20: te.RegisterForState",
			"sdk/internal/pipeline/builder.go:21: memory.RegisterMemoryTools",
			"sdk/internal/pipeline/builder.go:22: c.RegisterTools",
			"sdk/internal/pipeline/builder.go:23: s.RefreshSkillIndex",
		}},
		{"sdk/conversation_executors.go", []string{
			"sdk/conversation_executors.go:17: r.Register",
			"sdk/conversation_executors.go:19: workflow.RegisterTransitionTool",
			"sdk/conversation_executors.go:20: te.RegisterForState",
			"sdk/conversation_executors.go:21: memory.RegisterMemoryTools",
			"sdk/conversation_executors.go:22: c.RegisterTools",
			"sdk/conversation_executors.go:23: s.RefreshSkillIndex",
		}},
		{"sdk/capability_adapter.go", nil},
		{"sdk/examples/tools/main.go", nil},
	}
	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			fset, files, info := typeCheckSnippet(t, tc.file, src)
			got := configOnlyViolations(fset, files, info, func(name string) string { return name })
			assert.Equal(t, tc.want, got)
		})
	}
}

// typeCheckSnippet type-checks src as the file name of package sdk/v2
// against the real runtime packages' export data.
func typeCheckSnippet(t *testing.T, name, src string) (*token.FileSet, []*ast.File, *types.Info) {
	t.Helper()
	exports := map[string]string{}
	for _, p := range goListExport(t) {
		exports[p.ImportPath] = p.Export
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
	require.NoError(t, err)
	imp := importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		file := exports[path]
		if file == "" {
			return nil, fmt.Errorf("no export data for %s", path)
		}
		return os.Open(file) //nolint:gosec // a path the go command just printed
	})
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Uses: map[*ast.Ident]types.Object{}}
	_, err = (&types.Config{Importer: imp}).Check(sdkModulePath, fset, []*ast.File{f}, info)
	require.NoError(t, err)
	return fset, []*ast.File{f}, info
}

// TestConfigOnlyGuard_RulesMatchGolangciConfig keeps this guard's rule and the
// forbidigo rule in .golangci.yml the same: each pattern and package, and
// each allowlist entry, appears there as written here.
func TestConfigOnlyGuard_RulesMatchGolangciConfig(t *testing.T) {
	cfg, err := os.ReadFile(filepath.Join("..", ".golangci.yml"))
	require.NoError(t, err)
	text := string(cfg)
	for _, r := range configOnlyRules {
		assert.Contains(t, text, "- pattern: '"+r.pattern+"'")
		assert.Contains(t, text, "pkg: '"+r.pkg+"'")
	}
	for _, want := range []string{
		"analyze-types: true",
		"- path-except: '^sdk/'",
		"- path: '^sdk/examples/'",
		"- path: '^sdk/capability_adapter\\.go$'",
		"- path: '^sdk/conversation_executors\\.go$'\n        text: 'RegisterExecutor|AdoptExecutors'",
	} {
		assert.Contains(t, text, want)
	}
	assert.Equal(t, len(configOnlyRules), strings.Count(text, "msg: '"),
		"the SDK rule is forbidigo's only rule, and each of its patterns is here")
}
