package codegraph

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/ingest"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

// routeEdges runs one source file through the real parser, route matchers and
// cross-language builder, and returns "Label handler path" for every
// HANDLES/FETCHES edge.
func routeEdges(t *testing.T, name, lang, src string) []string {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, name)
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatalf("write source: %v", err)
	}
	parsed, err := parser.ParseFile(path, []byte(src), parser.ParseOpts{Language: lang})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	files := []*ingest.File{{Path: path, RelPath: name, Language: lang}}
	_, edges := buildCrossLanguageData(root, files, parsed.Symbols)

	var got []string
	for _, e := range edges {
		if e.EdgeLabel != "HANDLES" && e.EdgeLabel != "FETCHES" {
			continue
		}
		fn, _, _ := strings.Cut(e.FromKey, compositeKeyDelim)
		route := strings.Split(e.ToKey, compositeKeyDelim)
		got = append(got, e.EdgeLabel+" "+fn+" "+route[1])
	}
	slices.Sort(got)
	return got
}

func TestRouteHandlerResolution(t *testing.T) {
	tests := []struct {
		name, file, lang, src string
		want                  []string
	}{
		{
			name: "flask one decorator", file: "app.py", lang: "python",
			src: `@app.route("/items")
def list_items():
    return []
`,
			want: []string{"HANDLES list_items /items"},
		},
		{
			name: "fastapi stacked decorators", file: "app.py", lang: "python",
			src: `@router.get("/items")
@login_required
async def list_items():
    return []
`,
			want: []string{"HANDLES list_items /items"},
		},
		{
			name: "two routes on one handler, multi-line decorator", file: "app.py", lang: "python",
			src: `@app.route("/alpha")
@app.route(
    "/beta",
    methods=["GET"],
)
# comment between decorator and def
def both():
    return ""
`,
			want: []string{"HANDLES both /alpha", "HANDLES both /beta"},
		},
		{
			name: "decorated class is not the next method's route", file: "app.py", lang: "python",
			src: `@ns.route("/res")
class Resource:
    def get(self):
        return ""
`,
			want: nil,
		},
		{
			name: "commented-out route", file: "app.py", lang: "python",
			src: `# @app.route("/old")
def unrelated():
    return ""
`,
			want: nil,
		},
		{
			name: "go client", file: "client.go", lang: "go",
			src: `package c

import "net/http"

func Fetch() {
	_, _ = http.Get("http://svc/api/items")
}
`,
			want: []string{"FETCHES Fetch /api/items"},
		},
		{
			name: "java annotations", file: "C.java", lang: "java",
			src: `class C {
    @GetMapping("/items")
    @ResponseBody
    public String list() {
        return "";
    }
}
`,
			want: []string{"HANDLES list /items"},
		},
		{
			name: "csharp attributes", file: "C.cs", lang: "csharp",
			src: `class C {
    [HttpGet("/items")]
    [Authorize]
    public string List() {
        return "";
    }
}
`,
			want: []string{"HANDLES List /items"},
		},
		{
			name: "ruby route inside a method", file: "app.rb", lang: "ruby",
			src: `def register
  get '/items' do
    ''
  end
end
`,
			want: []string{"HANDLES register /items"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := routeEdges(t, tt.file, tt.lang, tt.src)
			if !slices.Equal(got, tt.want) {
				t.Errorf("edges = %q, want %q", got, tt.want)
			}
		})
	}
}
