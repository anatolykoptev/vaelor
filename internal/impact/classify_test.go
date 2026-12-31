package impact

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/oxcodes"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

// Each fixture line ends in a tag: want:<confidence> for a match that must be
// listed, drop:<reason> for one that must be counted and left out.
var tagRe = regexp.MustCompile(`(?:#|//|<!--) (want|drop):([\w.]+)`)

func TestAnalyze_HiddenCallerEvidence(t *testing.T) {
	t.Parallel()
	sym := func(name, file string, kind parser.NodeKind, line uint32, sig string) *parser.Symbol {
		return &parser.Symbol{Name: name, File: file, Kind: kind, StartLine: line, Signature: sig}
	}

	for _, tc := range []struct {
		name    string
		files   map[string]string
		symbols []*parser.Symbol // symbols[0] is the target; File is relative
	}{
		{
			name: "python method",
			files: map[string]string{
				"stt.py": `class Engine:
    def transcribe(self, path):  # drop:definition
        """Transcribe: call transcribe on the file."""  # drop:string
        return path

    def again(self):
        return self.transcribe("a")  # want:0.9
`,
				"use.py": `from stt import transcribe  # drop:import


class Turbo(Engine):
    def run(self):
        self.transcribe("a")  # want:0.8


class Other:
    def run(self):
        self.transcribe("a")  # drop:other_receiver


def main(engine: Engine, mystery, proto: Speaker):
    # transcribe the audio                                     # drop:comment
    log("failed to transcribe")  # drop:string
    benchmark_transcribe = None  # drop:substring
    model = WhisperModel("base")
    model.transcribe("a")  # drop:other_receiver
    built = Engine()
    built.transcribe("a")  # want:0.9
    turbo = Turbo()
    turbo.transcribe("a")  # want:0.9
    engine.transcribe("a")  # want:0.9
    mystery.transcribe("a")  # want:0.3
    proto.transcribe("a")  # want:0.2
    register(mystery.transcribe)  # want:0.3
    hook(engine.transcribe)  # want:0.9
    table = {"transcribe": main}  # want:0.4
    getattr(engine, 'transcribe')  # want:0.4
    print(f"{engine.transcribe('a')}")  # want:0.9
    transcribe("a")  # drop:other_receiver
`,
				"README.md": "Call \"transcribe\" to start. <!-- drop:string -->\n",
				"jobs.yaml": "handler: transcribe  # want:0.2\n",
				"web.ts":    "client.transcribe() // drop:other_language\n",
			},
			symbols: []*parser.Symbol{
				sym("transcribe", "stt.py", parser.KindMethod, 2, "def transcribe(self, path)"),
				sym("Engine", "stt.py", parser.KindClass, 1, "class Engine:"),
				sym("Turbo", "use.py", parser.KindClass, 4, "class Turbo(Engine):"),
				sym("Other", "use.py", parser.KindClass, 9, "class Other:"),
			},
		},
		{
			name: "go function",
			files: map[string]string{
				"audio/render.go": `package audio

// render draws the frame. // drop:comment
func render() {} // drop:definition
`,
				"main.go": `package main

func main() {
	register(render)            // want:0.5
	routes := map[string]any{
		"render": nil, // want:0.4
	}
	log.Print("cannot render the page") // drop:string
	/* render(x) */                     // drop:comment
	renderAll()                         // drop:substring
	render()                            // want:0.6
	audio.render()                      // want:0.8
	page.render()                       // want:0.3
	b := &bytes.Buffer{}
	b.render() // drop:other_receiver
}
`,
			},
			symbols: []*parser.Symbol{sym("render", "audio/render.go", parser.KindFunction, 4, "func render()")},
		},
		{
			name: "typescript method",
			files: map[string]string{
				"player.ts": `export class Player {
  play() {} // drop:definition
  start() {
    this.play(); // want:0.9
  }
}
`,
				"app.ts": `import { play } from "./other"; // drop:import
/** call play when ready */ // drop:comment
const help = "press play to start"; // drop:string
const autoplay = true; // drop:substring
const p = new Player();
p.play(); // want:0.9
button.onClick(p.play); // want:0.9
const a = new Audio();
a.play(); // drop:other_receiver
deck.play(); // want:0.3
dispatch("play"); // want:0.4
const handlers = { play: onPlay }; // want:0.4
const tpl = ` + "`${p.play()}`" + `; // want:0.9
`,
			},
			symbols: []*parser.Symbol{
				sym("play", "player.ts", parser.KindMethod, 2, "play()"),
				sym("Player", "player.ts", parser.KindClass, 1, "export class Player"),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			target := tc.symbols[0]
			var matches []oxcodes.SearchMatch
			want, wantDropped := map[string]string{}, map[string]int{}
			for file, content := range tc.files {
				path := filepath.Join(root, file)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
				for i, line := range strings.Split(content, "\n") {
					tag := tagRe.FindStringSubmatch(line)
					if tag == nil {
						continue
					}
					matches = append(matches, oxcodes.SearchMatch{File: file, Line: i + 1, Text: line})
					// The tag itself is a comment and must not count as a use.
					if tag[1] == "want" {
						want[strings.TrimSpace(line)] = tag[2]
					} else {
						wantDropped[tag[2]]++
					}
				}
			}
			for _, s := range tc.symbols {
				s.File = filepath.Join(root, s.File)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/search" {
					t.Errorf("unexpected request %s", r.URL.Path)
				}
				_ = json.NewEncoder(w).Encode(oxcodes.SearchResponse{Matches: matches})
			}))
			defer srv.Close()

			got := Analyze(context.Background(), &callgraph.CallGraph{Symbols: tc.symbols}, target.Name,
				Options{Target: target, OxCodes: oxcodes.NewClient(srv.URL), Root: root})

			listed := map[string]string{}
			for _, h := range got.HiddenCallers {
				listed[strings.TrimSpace(h.Text)] = formatConfidence(h.Confidence)
			}
			for text, confidence := range want {
				if listed[text] != confidence {
					t.Errorf("%q: confidence %q, want %s", text, listed[text], confidence)
				}
			}
			for text, confidence := range listed {
				if _, ok := want[text]; !ok {
					t.Errorf("%q listed with confidence %s, want it dropped", text, confidence)
				}
			}
			if !maps.Equal(got.HiddenDropped, wantDropped) {
				t.Errorf("dropped = %v, want %v", got.HiddenDropped, wantDropped)
			}
		})
	}
}

func formatConfidence(c float64) string { return strconv.FormatFloat(c, 'f', 1, 64) }

func TestAnalyze_HiddenCallersLimit(t *testing.T) {
	t.Parallel()
	var matches []oxcodes.SearchMatch
	for i := range maxHiddenCallers + 3 {
		matches = append(matches, oxcodes.SearchMatch{File: "gone.go", Line: i + 1, Text: "render()"})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(oxcodes.SearchResponse{Matches: matches, Truncated: true})
	}))
	defer srv.Close()
	target := &parser.Symbol{Name: "render", Kind: parser.KindFunction, File: "/repo/render.go"}

	got := Analyze(context.Background(), &callgraph.CallGraph{Symbols: []*parser.Symbol{target}}, "render",
		Options{Target: target, OxCodes: oxcodes.NewClient(srv.URL), Root: "/repo"})

	if len(got.HiddenCallers) != maxHiddenCallers || got.HiddenDropped["over_limit"] != 3 || !got.HiddenTruncated {
		t.Errorf("listed=%d dropped=%v truncated=%v", len(got.HiddenCallers), got.HiddenDropped, got.HiddenTruncated)
	}
}
