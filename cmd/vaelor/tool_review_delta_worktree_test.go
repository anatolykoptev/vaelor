package main

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/anatolykoptev/vaelor/internal/oxcodes"
)

// deltaTestGitRepo builds a temp git repo with a main branch and a feature
// branch that adds a feature-only file, then returns the checkout to main.
// Returns the repo dir (sitting on main).
func deltaTestGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@test.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@test.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s: %s", args, err, out)
		}
	}
	run("init", "-b", "main") // force initial branch (CI git may default to master)
	run("config", "user.email", "test@test.com")
	run("config", "user.name", "test")
	if err := os.WriteFile(filepath.Join(dir, "main.go"),
		[]byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-m", "initial")
	run("checkout", "-b", "feature")
	if err := os.WriteFile(filepath.Join(dir, "feature_only.go"),
		[]byte("package main\nfunc FeatureOnly() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-m", "feature-only")
	run("checkout", "main")
	return dir
}

// reviewFeatureFiles commits n source files to the feature branch and reviews
// main..feature through the handler and the tool wrapper's budget shaping. It
// fails unless the final text is one well-formed document within the budget.
func reviewFeatureFiles(t *testing.T, n int, outputDir string) (string, xmlDeltaResponse) {
	t.Helper()
	orig := reviewDeltaBuildFromRepo
	t.Cleanup(func() { reviewDeltaBuildFromRepo = orig })
	reviewDeltaBuildFromRepo = func(context.Context, callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
		return &callgraph.CallGraph{Tier: "basic"}, nil
	}

	dir := deltaTestGitRepo(t)
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s: %s", args, err, out)
		}
	}
	git("checkout", "feature")
	body := strings.Repeat("\tprintln(\"<a & 'b'> ]]>\")\n", 25)
	for i := range n {
		src := fmt.Sprintf("package main\n\n// \x1b\nfunc Generated%03d() {\n%s}\n", i, body)
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("part&%03d.go", i)), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("add", ".")
	git("commit", "-m", "many files")
	git("checkout", "main")

	res, err := handleReviewDelta(context.Background(), ReviewDeltaInput{Repo: dir, Base: "main", Head: "feature"},
		analyze.Deps{}, nil, outputDir)
	if err != nil {
		t.Fatalf("handleReviewDelta: %v", err)
	}
	if res.IsError {
		t.Fatalf("tool error: %s", textContentOf(t, res))
	}
	applyBudgetAndTook(res, time.Millisecond, mcpmeta.Envelope{})
	text := textContentOf(t, res)
	if len(text) > mcpmeta.DefaultBudget {
		t.Errorf("response is %d bytes, budget %d", len(text), mcpmeta.DefaultBudget)
	}
	return text, parseDelta(t, text)
}

// parseDelta decodes text to EOF, so a cut anywhere or trailing prose fails.
func parseDelta(t *testing.T, text string) xmlDeltaResponse {
	t.Helper()
	var resp xmlDeltaResponse
	dec := xml.NewDecoder(strings.NewReader(text))
	if err := dec.Decode(&resp); err != nil {
		t.Fatalf("response is not valid XML: %v\n%s", err, firstN(text, 400))
	}
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return resp
		}
		if err != nil {
			t.Fatalf("invalid XML after the document: %v", err)
		}
		if data, ok := tok.(xml.CharData); ok && strings.TrimSpace(string(data)) != "" {
			t.Fatalf("text after the document: %q", data)
		}
	}
}

func TestHandleReviewDelta_SevenFilesKeepEveryChange(t *testing.T) {
	_, resp := reviewFeatureFiles(t, 6, t.TempDir()) // plus feature_only.go
	if len(resp.ChangedFiles) != 7 || len(resp.ChangedSymbols) != 7 {
		t.Errorf("inline files=%d symbols=%d, want all 7 of each", len(resp.ChangedFiles), len(resp.ChangedSymbols))
	}
	if resp.Summary == nil || resp.Summary.Snippets == 0 {
		t.Errorf("summary = %+v, want the dropped snippets counted", resp.Summary)
	}
}

func TestHandleReviewDelta_LargeReportIsCondensedAndRetrievable(t *testing.T) {
	outputDir := t.TempDir()
	const files = 301 // 300 generated plus feature_only.go
	text, resp := reviewFeatureFiles(t, files-1, outputDir)
	if resp.Summary == nil || resp.Summary.Files != files || resp.Summary.Added != files {
		t.Errorf("summary = %+v, want %d files and additions", resp.Summary, files)
	}

	spills, err := filepath.Glob(filepath.Join(outputDir, "review_delta_*.txt"))
	if err != nil || len(spills) != 1 {
		t.Fatalf("spill files = %v (err %v), want one", spills, err)
	}
	if !strings.Contains(text, filepath.Base(spills[0])) || !strings.Contains(text, "read_output") {
		t.Errorf("response does not point at the saved report: %s", text)
	}
	full, err := os.ReadFile(spills[0])
	if err != nil {
		t.Fatal(err)
	}
	saved := parseDelta(t, string(full))
	if len(saved.ChangedFiles) != files || len(saved.ChangedSymbols) != files || len(saved.Snippets) != files {
		t.Errorf("saved report has files=%d symbols=%d snippets=%d, want %d of each",
			len(saved.ChangedFiles), len(saved.ChangedSymbols), len(saved.Snippets), files)
	}
}

// TestTryHeadWorktree_CreatesAndCleans verifies that for a head ref pointing
// at a different tree than the checkout, tryHeadWorktree creates a worktree
// carrying head's tree and that the caller's Cleanup removes it (no leak).
func TestTryHeadWorktree_CreatesAndCleans(t *testing.T) {
	t.Parallel()
	dir := deltaTestGitRepo(t)

	// Precondition: main checkout has no feature_only.go.
	if _, err := os.Stat(filepath.Join(dir, "feature_only.go")); !os.IsNotExist(err) {
		t.Fatalf("precondition: main checkout must not have feature_only.go")
	}

	wt, ok, note := tryHeadWorktree(context.Background(), dir, "feature")
	if !ok {
		t.Fatalf("expected worktree creation; note=%q", note)
	}
	if wt == nil {
		t.Fatal("ok=true but wt is nil")
	}
	defer wt.Cleanup()

	// The worktree must carry the feature-only file (head's tree).
	if _, err := os.Stat(filepath.Join(wt.Path, "feature_only.go")); err != nil {
		t.Fatalf("worktree missing feature_only.go: %v", err)
	}
	// The main checkout must remain undisturbed.
	if _, err := os.Stat(filepath.Join(dir, "feature_only.go")); !os.IsNotExist(err) {
		t.Fatalf("main checkout was disturbed: feature_only.go appeared")
	}

	// Cleanup discipline: explicit Cleanup must remove the worktree path.
	path := wt.Path
	wt.Cleanup()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("cleanup did not remove worktree %s", path)
	}
}

// TestTryHeadWorktree_HeadEqualsCheckout_NoWorktree verifies the fast path:
// when head resolves to the same SHA as the current checkout, no worktree is
// created and no fallback note is emitted (impacted symbols reflect head's
// tree via the live checkout).
func TestTryHeadWorktree_HeadEqualsCheckout_NoWorktree(t *testing.T) {
	t.Parallel()
	dir := deltaTestGitRepo(t)

	wt, ok, note := tryHeadWorktree(context.Background(), dir, "main")
	if ok {
		if wt != nil {
			wt.Cleanup()
		}
		t.Fatal("expected no worktree when head equals checkout, got one")
	}
	if note != "" {
		t.Fatalf("expected empty note on fast path, got %q", note)
	}
	if wt != nil {
		t.Fatal("expected nil worktree on fast path")
	}
}

func TestTryHeadWorktree_ReviewInputs(t *testing.T) {
	t.Parallel()
	dir := deltaTestGitRepo(t)
	tracked := filepath.Join(dir, "tracked.class")
	writeFile(t, tracked, "original")
	deltaGit(t, dir, "add", "-f", "tracked.class")
	deltaGit(t, dir, "commit", "-m", "track an artifact")
	commitDeltaFile(t, dir, ".gitignore", ".DS_Store\n*.o\n*.pyc\n*.pb.go\n.go-code.yaml\ngo.sum\noutput/\n")
	check := func(isolate bool) {
		t.Helper()
		wt, ok, note := tryHeadWorktree(t.Context(), dir, "HEAD")
		if wt != nil {
			defer wt.Cleanup()
		}
		if note != "" || ok != isolate || (wt != nil) != isolate {
			t.Fatalf("want isolation=%v, got created=%v, note=%q", isolate, ok, note)
		}
	}
	for _, file := range []string{".DS_Store", "build output.o", "odd\nname.pyc"} {
		writeFile(t, filepath.Join(dir, file), "artifact")
	}
	check(false)
	writeFile(t, tracked, "changed")
	check(true)
	writeFile(t, tracked, "original")
	check(false)
	alias := filepath.Join(dir, "alias.o")
	if err := os.Symlink("tracked.class", alias); err == nil {
		check(true)
		if err := os.Remove(alias); err != nil {
			t.Fatal(err)
		}
		check(false)
	}
	for _, file := range []string{"generated.pb.go", ".go-code.yaml", "go.sum", "helper.py"} {
		p := filepath.Join(dir, file)
		writeFile(t, p, "input")
		check(true)
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "output"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "output", "hidden_test.go"), "package output")
	check(true)
}

func TestReviewDelta_IgnoredTestCannotHideUntestedSymbol(t *testing.T) {
	dir := deltaTestGitRepo(t)
	deltaGit(t, dir, "checkout", "feature")
	commitDeltaFile(t, dir, ".gitignore", ".DS_Store\ngenerated_test.go\n")
	writeFile(t, filepath.Join(dir, ".DS_Store"), "metadata")
	writeFile(t, filepath.Join(dir, "generated_test.go"), "package main\nfunc TestFeatureOnly() {}\n")
	saved := reviewDeltaBuildFromRepo
	t.Cleanup(func() { reviewDeltaBuildFromRepo = saved })
	var inspected string
	reviewDeltaBuildFromRepo = func(ctx context.Context, input callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
		inspected = input.Root
		return saved(ctx, input)
	}
	res, err := runReviewDelta(t.Context(), ReviewDeltaInput{Repo: dir, Base: "main", Head: "HEAD", Language: "go"}, analyze.Deps{}, nil, "", deltaCLI)
	if err != nil || res.IsError {
		t.Fatalf("review: %v %v", res, err)
	}
	var got xmlDeltaResponse
	if err := xml.Unmarshal([]byte(textContentOf(t, res)), &got); err != nil {
		t.Fatal(err)
	}
	if inspected == "" || inspected == dir || len(got.Untested) != 1 || got.Untested[0] != "FeatureOnly" {
		t.Fatalf("an ignored test affected the review: root=%q untested=%v", inspected, got.Untested)
	}
}

// TestTryHeadWorktree_UnknownRef_FallbackWithNote verifies graceful
// degradation: an unresolvable head ref produces no worktree and an honest
// fallback note, not a panic or hard failure.
func TestTryHeadWorktree_UnknownRef_FallbackWithNote(t *testing.T) {
	t.Parallel()
	dir := deltaTestGitRepo(t)

	wt, ok, note := tryHeadWorktree(context.Background(), dir, "does-not-exist")
	if ok {
		if wt != nil {
			wt.Cleanup()
		}
		t.Fatal("expected no worktree for an unknown ref")
	}
	if wt != nil {
		t.Fatal("expected nil worktree for an unknown ref")
	}
	if note == "" {
		t.Fatal("expected a fallback note for an unknown ref, got empty")
	}
	if !strings.Contains(note, "could not resolve") {
		t.Fatalf("fallback note should mention resolution failure; got %q", note)
	}
	if !strings.Contains(note, "working tree") {
		t.Fatalf("fallback note should mention working-tree fallback; got %q", note)
	}
}

func TestDeltaAnalysisRootExcludesLocalEdits(t *testing.T) {
	dir := deltaTestGitRepo(t)
	for _, name := range []string{"new_test.go", "main.go"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("package main\nfunc TestLocalOnly() {}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		for _, head := range []string{"", "HEAD", "main"} {
			root, note, cleanup := deltaAnalysisRoot(t.Context(), dir, head)
			data, err := os.ReadFile(filepath.Join(root, "main.go"))
			_, testErr := os.Stat(filepath.Join(root, "new_test.go"))
			cleanup()
			if note != "" || err != nil || string(data) != "package main\nfunc main() {}\n" || !os.IsNotExist(testErr) {
				t.Errorf("head=%q after editing %s: note=%q, main=%q err=%v, untracked test err=%v", head, name, note, data, err, testErr)
			}
		}
		if name == "new_test.go" {
			if err := os.Remove(filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestReviewDeltaPolicyAndQualityUseCommittedTree(t *testing.T) {
	dir := deltaTestGitRepo(t)
	deltaGit(t, dir, "checkout", "feature")
	commitDeltaFile(t, dir, ".go-code.yaml", "rules:\n  forbidden_imports:\n    - pattern: unsafe\n      reason: test rule\n")
	const source = "package main\nimport _ \"unsafe\"\nfunc CommittedOnly() {}\n"
	commitDeltaFile(t, dir, "sample.go", source)
	if err := os.WriteFile(filepath.Join(dir, "sample.go"), []byte("package main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOCODE_DEFAULT_POLICY", "")
	saved := reviewDeltaBuildFromRepo
	t.Cleanup(func() { reviewDeltaBuildFromRepo = saved })
	reviewDeltaBuildFromRepo = func(context.Context, callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
		return &callgraph.CallGraph{Tier: "basic"}, nil
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dataflow/analyze" {
			var in oxcodes.DataflowInput
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				t.Error(err)
				http.Error(w, "request", http.StatusBadRequest)
				return
			}
			got, err := os.ReadFile(filepath.Join(in.Root, "sample.go"))
			if err != nil || string(got) != source {
				t.Errorf("quality read %q instead of committed source: %v", got, err)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}"))
	}))
	defer srv.Close()
	res, err := runReviewDelta(t.Context(), ReviewDeltaInput{Repo: dir, Base: "main", Head: "HEAD", Language: "go"}, analyze.Deps{OxCodes: oxcodes.NewClient(srv.URL)}, nil, "", deltaCLI)
	if err != nil || res.IsError {
		t.Fatalf("review: %v %v", res, err)
	}
	out := textContentOf(t, res)
	if !strings.Contains(out, "policy:forbidden_import sample.go:2") || !strings.Contains(out, "<dataflow") {
		t.Fatalf("missing committed policy or dataflow: %s", out)
	}
}
