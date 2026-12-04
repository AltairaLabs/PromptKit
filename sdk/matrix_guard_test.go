package sdk

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The matrix stays complete as the SDK grows. Every exported option, every
// exported method of a type that runs model rounds, and every exported
// function that opens a conversation is classified in mxCoverage:
//
//   - "feature: <name>": a matrix feature covers it;
//   - "entry: <name>": it is (or is driven by) a matrix entry point;
//   - "none: <reason>": it neither changes what a round does nor runs one;
//   - "gap: <reason>": a round can observe it, but no feature covers it yet.
//
// A gap is debt, not an exemption: the test logs every gap, and a new one
// needs the same review as a missing test.
//
// A new option or method fails TestMatrixCoverage until it is classified, and
// a classification that names a feature or entry point the matrix lacks fails
// too. "none" is for things a round cannot observe (credentials, timeouts of
// the HTTP server, accessors); anything a round's request, tools, results,
// events or persisted state can show is a feature.

// mxSurfaceTypes are the types whose exported methods are classified.
var mxSurfaceTypes = map[string]bool{
	"Conversation": true, "WorkflowConversation": true, "MultiAgentSession": true, "PackTemplate": true,
}

// mxSurfaceResults are the result types that make an exported function part
// of the surface: options, and the functions that open a conversation.
var mxSurfaceResults = map[string]bool{
	"Option": true, "SendOption": true, "Conversation": true, "WorkflowConversation": true,
	"MultiAgentSession": true, "PackTemplate": true,
}

// mxSurface lists the SDK's classified surface: "Func" for a package-level
// function, "Type.Method" for a method.
func mxSurface(t *testing.T) []string {
	t.Helper()
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi os.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	require.NoError(t, err)
	seen := map[string]bool{}
	for _, pkg := range pkgs {
		for _, file := range pkg.Files {
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || !fn.Name.IsExported() {
					continue
				}
				if fn.Recv != nil {
					if recv := mxTypeName(fn.Recv.List[0].Type); mxSurfaceTypes[recv] {
						seen[recv+"."+fn.Name.Name] = true
					}
					continue
				}
				if fn.Type.Results != nil && mxSurfaceResults[mxTypeName(fn.Type.Results.List[0].Type)] {
					seen[fn.Name.Name] = true
				}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func mxTypeName(e ast.Expr) string {
	switch v := e.(type) {
	case *ast.StarExpr:
		return mxTypeName(v.X)
	case *ast.Ident:
		return v.Name
	case *ast.IndexExpr:
		return mxTypeName(v.X)
	}
	return ""
}

func TestMatrixCoverage(t *testing.T) {
	features := map[string]bool{}
	for _, f := range mxFeatures {
		features[f.name] = true
	}
	entries := map[string]bool{}
	for _, e := range mxEntries {
		entries[e.name] = true
	}
	surface := mxSurface(t)
	require.NotEmpty(t, surface)
	inSurface := map[string]bool{}
	var gaps []string
	for _, name := range surface {
		inSurface[name] = true
		class, ok := mxCoverage[name]
		if !assert.True(t, ok, "%s is not classified in mxCoverage (matrix_coverage_test.go): "+
			"add a matrix feature or entry point for it, or say why a round cannot observe it", name) {
			continue
		}
		kind, ref, _ := strings.Cut(class, ": ")
		switch kind {
		case "feature":
			assert.True(t, features[ref], "%s names feature %q, which the matrix lacks", name, ref)
		case "entry":
			assert.True(t, entries[ref], "%s names entry point %q, which the matrix lacks", name, ref)
		case "none", "gap":
			assert.NotEmpty(t, strings.TrimSpace(ref), "%s is classified %s without a reason", name, kind)
			if kind == "gap" {
				gaps = append(gaps, name)
			}
		default:
			assert.Fail(t, "bad classification", "%s: %q is not feature:, entry:, none: or gap:", name, class)
		}
	}
	for name := range mxCoverage {
		assert.True(t, inSurface[name], "mxCoverage classifies %s, which the SDK no longer exports", name)
	}
	t.Logf("%d of %d surface entries are gaps no feature covers yet: %s",
		len(gaps), len(surface), strings.Join(gaps, ", "))
}
