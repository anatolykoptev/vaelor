package callgraph

import (
	"fmt"
	"testing"
	"time"

	"github.com/anatolykoptev/vaelor/internal/parser"
)

func TestPythonRepositoryModuleIndexMatchesEvidence(t *testing.T) {
	files := []string{
		"/repo/src/pkg/mod.py",
		"/repo/src/pkg/sub/__init__.py",
		"/repo/src/pkg/sub/deep/tool.py",
		"/repo/src/other.py",
	}
	repoFiles := pythonRepositoryFiles(nil, files)
	index := newPythonRepositoryModuleIndex(repoFiles)

	tests := []struct {
		module string
		want   bool
	}{
		{module: "mod", want: true},
		{module: "pkg.mod", want: true},
		{module: "src.pkg.mod", want: true},
		{module: "repo.src.pkg.mod", want: true},
		{module: "repo", want: true},
		{module: "pkg", want: true},
		{module: "sub", want: true},
		{module: "pkg.sub", want: true},
		{module: "deep", want: true},
		{module: "deep.tool", want: true},
		{module: "pkg.sub.deep.tool", want: true},
		{module: "other", want: true},
		{module: " mod", want: true},
		{module: " pkg", want: false},
		{module: "pkg.", want: true},
		{module: ".", want: true},
		{module: ".mod", want: true},
		{module: "..pkg.mod", want: true},
		{module: "", want: false},
		{module: "*", want: false},
		{module: "repo.pkg", want: false},
		{module: "pkg.deep", want: false},
		{module: "pkg..mod", want: false},
		{module: "django.db.models", want: false},
		{module: "missing", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.module, func(t *testing.T) {
			if got := pythonRepositoryModule(tc.module, index); got != tc.want {
				t.Errorf("pythonRepositoryModule(%q) = %v, want %v", tc.module, got, tc.want)
			}
			if scan := pythonRepositoryModuleScan("/repo/src/pkg/sub/deep/caller.py", tc.module, repoFiles); scan != tc.want {
				t.Errorf("scan reference(%q) = %v, want %v", tc.module, scan, tc.want)
			}
		})
	}
}

// pythonRepositoryModuleScan is the pre-index linear scan, kept here as the
// independent oracle for the indexed lookup above.
func pythonRepositoryModuleScan(callerFile, module string, repoFiles map[string]bool) bool {
	if module == "" {
		return false
	}
	if module[0] == '.' {
		return true
	}
	for file := range repoFiles {
		if pythonModuleEvidenceMatches(callerFile, module, file) || pythonPackageContains(callerFile, module, file) {
			return true
		}
	}
	return false
}

func TestPythonRepositoryModuleIndexCost(t *testing.T) {
	const classCount = 5000
	const fileCount = 10000

	files := make([]string, 0, fileCount)
	for i := 0; i < fileCount-classCount-1; i++ {
		files = append(files, fmt.Sprintf("/repo/pkg/mod%05d.py", i))
	}
	for i := 0; i < classCount; i++ {
		files = append(files, fmt.Sprintf("/repo/derived/c%05d.py", i))
	}
	files = append(files, "/repo/external.py")
	if len(files) != fileCount {
		t.Fatalf("fixture has %d files, want %d", len(files), fileCount)
	}

	symbols := make([]*parser.Symbol, 0, classCount+1)
	rels := make([]parser.TypeRelationship, 0, classCount)
	for i := 0; i < classCount; i++ {
		file := fmt.Sprintf("/repo/derived/c%05d.py", i)
		name := fmt.Sprintf("C%d", i)
		symbols = append(symbols, &parser.Symbol{Name: name, Kind: parser.KindClass, File: file, Language: langPython})
		rels = append(rels, parser.TypeRelationship{
			Subject:      name,
			Target:       "Missing",
			TargetModule: fmt.Sprintf("pkg.mod%05d", i%(fileCount-classCount-1)),
			Kind:         parser.RelExtends,
			File:         file,
		})
	}
	symbols = append(symbols, &parser.Symbol{Name: "Missing", Kind: parser.KindClass, File: "/repo/external.py", Language: langPython})

	type result struct {
		hierarchy PythonHierarchy
	}
	done := make(chan result, 1)
	start := time.Now()
	go func() {
		done <- result{hierarchy: NewPythonHierarchy(symbols, rels, files, false)}
	}()

	var h PythonHierarchy
	var elapsed time.Duration
	select {
	case got := <-done:
		elapsed = time.Since(start)
		h = got.hierarchy
	case <-time.After(time.Second):
		t.Fatalf("python hierarchy with %d classes and %d files did not finish within 1s", classCount, fileCount)
	}
	if len(h.parents) != classCount {
		t.Fatalf("hierarchy parents = %d, want %d", len(h.parents), classCount)
	}
	t.Logf("python hierarchy with %d classes and %d files took %s", classCount, fileCount, elapsed)
}

func TestBuildCallGraph_Issue971UnknownReceiverProximityHeuristic(t *testing.T) {
	sym := func(name, file string, kind parser.NodeKind, receiver, language string) *parser.Symbol {
		return &parser.Symbol{Name: name, Kind: kind, File: file, Receiver: receiver, StartLine: 1, EndLine: 8, Language: language}
	}
	caller := func(file, language string) *parser.Symbol {
		return sym("main", file, parser.KindFunction, "", language)
	}
	call := func(name, receiver, file string) parser.CallSite {
		return parser.CallSite{Name: name, Receiver: receiver, File: file, Line: 4}
	}

	t.Run("same_file_candidate", func(t *testing.T) {
		file := "/r/packages/payload/src/index.ts"
		cg := BuildCallGraph([]*parser.Symbol{
			caller(file, langTypeScript),
			sym("init", file, parser.KindMethod, "BasePayload", langTypeScript),
			sym("init", "/r/test/mock.ts", parser.KindMethod, "MockPayload", langTypeScript),
		}, []parser.CallSite{call("init", "new BasePayload()", file)})
		edge := cg.Edges[0]
		if edge.Callee == nil || edge.Callee.File != file {
			t.Fatalf("same-file init did not resolve: %+v", edge)
		}
		if !edge.Heuristic {
			t.Error("same-file unknown-receiver edge must be heuristic")
		}
	})

	t.Run("single_same_directory_candidate", func(t *testing.T) {
		file := "/r/pkg/index.ts"
		want := "/r/pkg/authSessionRequests.ts"
		cg := BuildCallGraph([]*parser.Symbol{
			caller(file, langTypeScript),
			sym("refresh", want, parser.KindFunction, "", langTypeScript),
			sym("refresh", "/r/dist/authSessionRequests.js", parser.KindFunction, "", langJavaScript),
		}, []parser.CallSite{call("refresh", "authRequests", file)})
		edge := cg.Edges[0]
		if edge.Callee == nil || edge.Callee.File != want {
			t.Fatalf("single same-directory refresh did not resolve: %+v", edge)
		}
		if !edge.Heuristic {
			t.Error("same-directory unknown-receiver edge must be heuristic")
		}
	})

	t.Run("ambiguous_same_directory", func(t *testing.T) {
		file := "/r/pkg/index.ts"
		cg := BuildCallGraph([]*parser.Symbol{
			caller(file, langTypeScript),
			sym("refresh", "/r/pkg/a.ts", parser.KindFunction, "", langTypeScript),
			sym("refresh", "/r/pkg/b.ts", parser.KindFunction, "", langTypeScript),
			sym("refresh", "/r/dist/refresh.js", parser.KindFunction, "", langJavaScript),
		}, []parser.CallSite{call("refresh", "authRequests", file)})
		if edge := cg.Edges[0]; edge.Callee != nil {
			t.Fatalf("two same-directory candidates must stay unresolved, got %s", edge.Callee.File)
		}
	})

	t.Run("known_builtin_method", func(t *testing.T) {
		file := "/r/pkg/index.ts"
		cg := BuildCallGraph([]*parser.Symbol{
			caller(file, langTypeScript),
			sym("append", "/r/pkg/list.ts", parser.KindMethod, "List", langTypeScript),
			sym("append", "/r/dist/list.js", parser.KindMethod, "List", langJavaScript),
		}, []parser.CallSite{call("append", "items", file)})
		if edge := cg.Edges[0]; edge.Callee != nil {
			t.Fatalf("builtin-like append must stay unresolved, got %s", edge.Callee.File)
		}
	})

	t.Run("production_test_boundary", func(t *testing.T) {
		file := "/r/pkg/app.ts"
		cg := BuildCallGraph([]*parser.Symbol{
			caller(file, langTypeScript),
			sym("refresh", "/r/pkg/app.spec.ts", parser.KindFunction, "", langTypeScript),
			sym("refresh", "/r/dist/app.js", parser.KindFunction, "", langJavaScript),
		}, []parser.CallSite{call("refresh", "authRequests", file)})
		if edge := cg.Edges[0]; edge.Callee != nil {
			t.Fatalf("production file bound an unimported test candidate: %s", edge.Callee.File)
		}
	})

	t.Run("python_same_directory_method", func(t *testing.T) {
		file := "/r/pkg/app.py"
		want := "/r/pkg/service.py"
		cg := BuildCallGraph([]*parser.Symbol{
			caller(file, langPython),
			sym("hook", want, parser.KindMethod, "Service", langPython),
			sym("hook", "/r/tests/service.py", parser.KindMethod, "Double", langPython),
		}, []parser.CallSite{call("hook", "other", file)})
		edge := cg.Edges[0]
		if edge.Callee == nil || edge.Callee.File != want {
			t.Fatalf("single same-directory Python method did not resolve: %+v", edge)
		}
		if !edge.Heuristic {
			t.Error("Python same-directory unknown-receiver edge must be heuristic")
		}
	})
}
