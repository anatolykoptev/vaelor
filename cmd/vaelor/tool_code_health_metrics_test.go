package main

import (
	"cmp"
	"encoding/xml"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/codegraph"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// callCodeHealth calls the registered code_health tool as a client would, with
// no database or embeddings, and checks that nothing was spilled to disk.
func callCodeHealth(t *testing.T, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	return callCodeHealthWith(t, analyze.Deps{}, args)
}

// callCodeHealthWith is callCodeHealth with the given dependencies.
func callCodeHealthWith(t *testing.T, deps analyze.Deps, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	return callCodeHealthWithGraphStore(t, deps, nil, args)
}

// callCodeHealthWithGraphStore is callCodeHealthWith with the given graph store.
func callCodeHealthWithGraphStore(t *testing.T, deps analyze.Deps, graphStore *codegraph.Store, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	saved := registeredToolInputs
	defer func() { registeredToolInputs = saved }()

	outputDir := t.TempDir()
	server := newTestServer(t)
	registerCodeHealth(server, Config{OutputDir: outputDir}, deps, nil, graphStore)

	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	ss, err := server.Connect(t.Context(), serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "0"}, nil).Connect(t.Context(), clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "code_health", Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	if spilled, err := os.ReadDir(outputDir); err != nil || len(spilled) != 0 {
		t.Errorf("output dir must stay empty: entries=%v err=%v", spilled, err)
	}
	return res
}

func exactDupReport(t *testing.T, args map[string]any) (xmlExactDupReport, string) {
	t.Helper()
	res := callCodeHealth(t, args)
	text := textContentOf(t, res)
	if res.IsError {
		t.Fatalf("unexpected error result: %s", text)
	}
	var exact xmlExactDupResponse
	var similar xmlSimilarResponse
	if err := cmp.Or(xml.Unmarshal([]byte(text), &exact), xml.Unmarshal([]byte(text), &similar)); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, text)
	}
	if focus, _ := args["focus"].(string); strings.HasPrefix(focus, similarFocus) {
		return similar.Report, text
	}
	return exact.Report, text
}

func writeRepoFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// goSum returns a Go function whose text varies only by name and literal.
func goSum(name, literal string) string {
	return fmt.Sprintf("func %s(xs []int) (int, string) {\n\ttotal := 0\n\tfor _, x := range xs {\n"+
		"\t\ttotal += x\n\t}\n\treturn total, %q\n}\n\n", name, literal)
}

func TestCodeHealth_ExactDuplicates(t *testing.T) {
	const (
		getter = "func Name() string {\n\treturn \"n\"\n}\n"
		pySum  = "def %s(xs):\n    total = 0\n    for x in xs:\n        total += x\n    return total\n"
	)
	root := writeRepoFiles(t, map[string]string{
		"a/a.go":        "package a\n\n" + goSum("SumA", "ok") + goSum("LitA", "left") + goSum("Same", "one") + getter,
		"b/b.go":        "package b\n\n" + goSum("SumB", "ok") + goSum("LitB", "right") + goSum("Same", "two") + getter,
		"bb/bb.go":      "package bb\n\n" + goSum("SumBB", "ok"),
		"a/a_test.go":   "package a\n\n" + goSum("SumTest", "ok"),
		"tests/help.go": "package tests\n\n" + goSum("SumHelp", "ok"),
		"vendor/v/v.go": "package v\n\n" + goSum("SumVendor", "ok"),
		"py/one.py":     fmt.Sprintf(pySum, "sum_one"),
		"py/two.py":     fmt.Sprintf(pySum, "sum_two"),
	})

	t.Run("groups renamed copies and nothing else", func(t *testing.T) {
		report, text := exactDupReport(t, map[string]any{"repo": root, "focus": "duplicates", "language": "go"})
		if len(report.Groups) != 1 || report.TotalGroups != 1 || report.OmittedGroups != 0 {
			t.Fatalf("want exactly one group:\n%s", text)
		}
		want := []xmlDupSymbol{
			{Name: "SumA", File: "a/a.go", Line: 3, Kind: "function"},
			{Name: "SumB", File: "b/b.go", Line: 3, Kind: "function"},
			{Name: "SumBB", File: "bb/bb.go", Line: 3, Kind: "function"},
		}
		if got := report.Groups[0].Symbols; !slices.Equal(got, want) {
			t.Errorf("members = %+v, want %+v", got, want)
		}
	})

	t.Run("covers other languages without a filter", func(t *testing.T) {
		report, text := exactDupReport(t, map[string]any{"repo": root, "focus": "duplicates"})
		if report.TotalGroups != 2 || !strings.Contains(text, "sum_one") || !strings.Contains(text, "sum_two") {
			t.Errorf("want the Go and the Python group:\n%s", text)
		}
	})

	t.Run("path scope stops at the directory boundary", func(t *testing.T) {
		report, text := exactDupReport(t, map[string]any{"repo": root, "focus": "duplicates:b"})
		if report.Files != 1 || report.TotalGroups != 0 {
			t.Errorf("want only b/b.go scanned and no groups:\n%s", text)
		}
	})

	t.Run("unknown path is an error, not a clean result", func(t *testing.T) {
		res := callCodeHealth(t, map[string]any{"repo": root, "focus": "duplicates:missing"})
		if !res.IsError {
			t.Errorf("want an error result, got %s", textContentOf(t, res))
		}
	})
}

func TestCodeHealth_ExactDuplicatesBudget(t *testing.T) {
	const (
		pairs  = 200
		copies = exactDupMaxShownCopies + 5
	)
	var left, right strings.Builder
	left.WriteString("package p\n\n")
	right.WriteString("package p\n\n")
	for i := range pairs {
		literal := fmt.Sprintf("literal-%d", i)
		left.WriteString(goSum(fmt.Sprintf("LeftFunction%d", i), literal))
		right.WriteString(goSum(fmt.Sprintf("RightFunction%d", i), literal))
	}
	for i := range copies {
		left.WriteString(goSum(fmt.Sprintf("Copied%d", i), "copied"))
	}
	root := writeRepoFiles(t, map[string]string{"left.go": left.String(), "right.go": right.String()})
	args := map[string]any{"repo": root, "focus": "duplicates"}

	report, text := exactDupReport(t, args)
	if len(text) > mcpmeta.DefaultBudget {
		t.Errorf("response is %d bytes, budget is %d", len(text), mcpmeta.DefaultBudget)
	}
	if report.TotalGroups != pairs+1 || report.OmittedGroups == 0 ||
		len(report.Groups)+report.OmittedGroups != report.TotalGroups {
		t.Errorf("shown=%d omitted=%d total=%d, want them to add up to %d with some omitted",
			len(report.Groups), report.OmittedGroups, report.TotalGroups, pairs+1)
	}
	if len(report.Groups) == 0 {
		t.Fatal("no groups shown")
	}
	first := report.Groups[0]
	if first.Copies != copies || len(first.Symbols) != exactDupMaxShownCopies || first.OmittedCopies != copies-exactDupMaxShownCopies {
		t.Errorf("largest group: copies=%d shown=%d omitted=%d", first.Copies, len(first.Symbols), first.OmittedCopies)
	}
	if _, again := exactDupReport(t, args); again != text {
		t.Error("repeated call returned different output")
	}
	checkDuplicatePages(t, args, report)
}

func checkDuplicatePages(t *testing.T, args map[string]any, report xmlExactDupReport) {
	t.Helper()
	seen := make(map[string]bool)
	for {
		for _, group := range report.Groups {
			key := group.Symbols[0].Name
			if seen[key] {
				t.Fatalf("duplicate group %s on another page", key)
			}
			seen[key] = true
		}
		if report.NextOffset == 0 {
			break
		}
		if report.NextOffset != len(seen) || report.NextOffset <= report.Offset {
			t.Fatalf("noncontiguous duplicate page at %d, next %d", report.Offset, report.NextOffset)
		}
		args["offset"] = report.NextOffset
		report, _ = exactDupReport(t, args)
	}
	if len(seen) != report.TotalGroups {
		t.Errorf("got %d groups across pages, want %d", len(seen), report.TotalGroups)
	}
}

const goLoad = `func LoadUsers(ctx context.Context, path string, limit int) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read list: %w", err)
	}
	var names []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		names = append(names, line)
		if len(names) >= limit {
			break
		}
	}
	return names, nil
}

`

// goLoadEdited renames every local of goLoad and changes one literal.
func goLoadEdited(name string) string {
	return strings.NewReplacer("LoadUsers", name, "path", "file", "limit", "most", "data", "raw",
		"names", "hosts", "line", "entry", `"#"`, `";"`).Replace(goLoad)
}

func TestCodeHealth_Similar(t *testing.T) {
	const (
		getter = "func (s *Store) Name() string {\n\ts.mu.Lock()\n\tdefer s.mu.Unlock()\n\treturn s.name\n}\n\n"
		// sameShape has the control flow of goLoad but calls other APIs.
		sameShape = `func FetchRows(ctx context.Context, url string, limit int) ([]string, error) {
	resp, err := client.Fetch(url)
	if err != nil {
		return nil, errors.Join(errFetch, err)
	}
	var rows []string
	for _, row := range bytes.Fields(resp) {
		row = bytes.ToLower(row)
		if cap(row) < 3 && !bytes.Contains(row, sep) {
			return nil, errRow
		}
		rows = append(rows, decode(row))
		if len(rows) > limit*2 {
			continue
		}
	}
	return rows, nil
}
`
	)
	root := writeRepoFiles(t, map[string]string{
		"a/a.go":           "package a\n\n" + goLoad + getter,
		"b/b.go":           "package b\n\n" + goLoadEdited("ReadHosts") + strings.ReplaceAll(getter, "name", "title"),
		"c/copy.go":        "package c\n\n" + strings.Replace(goLoad, "LoadUsers", "LoadCopy", 1),
		"c/shape.go":       "package c\n\n" + sameShape,
		"c/c_generated.go": "package c\n\n" + goLoadEdited("Generated"),
		"c/c_test.go":      "package c\n\n" + goLoadEdited("InTest"),
		"py/one.py":        "def one():\n    return 1\n",
	})

	t.Run("pairs edited copies and nothing else", func(t *testing.T) {
		report, text := exactDupReport(t, map[string]any{"repo": root, "focus": "similar"})
		if report.TotalGroups != 1 || len(report.Groups) != 1 || report.Files != 4 {
			t.Fatalf("want one pair from four files:\n%s", text)
		}
		want := []xmlDupSymbol{
			{Name: "LoadUsers", File: "a/a.go", Line: 3, Kind: "function"},
			{Name: "ReadHosts", File: "b/b.go", Line: 3, Kind: "function"},
		}
		pair := report.Groups[0]
		if !slices.Equal(pair.Symbols, want) {
			t.Errorf("pair = %+v, want %+v", pair.Symbols, want)
		}
		if pair.Similarity < similarMinPercent || pair.Similarity >= 100 {
			t.Errorf("similarity = %d, want below 100 because a literal differs", pair.Similarity)
		}
	})

	t.Run("path scope", func(t *testing.T) {
		report, text := exactDupReport(t, map[string]any{"repo": root, "focus": "similar:b"})
		if report.Files != 1 || report.TotalGroups != 0 {
			t.Errorf("want only b/b.go scanned and no pairs:\n%s", text)
		}
	})

	t.Run("rejects what it cannot do", func(t *testing.T) {
		for _, args := range []map[string]any{
			{"focus": "similar", "language": "python"},
			{"focus": "similar:py"},
			{"focus": "similar", "format": "sarif"},
			{"focus": "similar", "offset": -1},
			{"focus": "similar_all", "language": "python"},
			{"focus": "similar_all", "format": "sarif"},
			{"focus": "families", "language": "python"},
			{"focus": "families:py"},
			{"focus": "families", "format": "sarif"},
			{"focus": "families", "offset": -1},
			{"focus": "priorities", "language": "python"},
			{"focus": "priorities:py"},
			{"focus": "priorities", "format": "sarif"},
			{"focus": "priorities", "offset": -1},
			{"focus": "a", "offset": 1},
		} {
			args["repo"] = root
			if res := callCodeHealth(t, args); !res.IsError {
				t.Errorf("%v: want an error result, got %s", args, textContentOf(t, res))
			}
		}
	})

	t.Run("families", func(t *testing.T) { checkSmallFamilies(t, root) })
}

// checkSmallFamilies expects a repo with one similar pair and none under b.
func checkSmallFamilies(t *testing.T, root string) {
	t.Helper()
	_, pairText := exactDupReport(t, map[string]any{"repo": root, "focus": "similar"})
	report, text := familyReport(t, map[string]any{"repo": root, "focus": "families"})
	if report.TotalFamilies != 1 || report.Functions != 2 || report.Pairs != 1 || report.Files != 4 {
		t.Errorf("want one family of two from four files:\n%s", text)
	}
	if len(text) >= len(pairText) {
		t.Errorf("one pair takes %d bytes as a family, %d as a pair", len(text), len(pairText))
	}
	report, text = familyReport(t, map[string]any{"repo": root, "focus": "families:b"})
	if report.Files != 1 || report.TotalFamilies != 0 || len(report.Families) != 0 {
		t.Errorf("want only b/b.go scanned and no families:\n%s", text)
	}
}

func familyReport(t *testing.T, args map[string]any) (xmlFamilyReport, string) {
	t.Helper()
	res := callCodeHealth(t, args)
	text := textContentOf(t, res)
	if res.IsError {
		t.Fatalf("unexpected error result: %s", text)
	}
	var response xmlFamilyResponse
	if err := xml.Unmarshal([]byte(text), &response); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, text)
	}
	if len(text) > mcpmeta.DefaultBudget {
		t.Errorf("response is %d bytes, budget is %d", len(text), mcpmeta.DefaultBudget)
	}
	return response.Report, text
}

// pairScores maps the locations of two functions, in order, to their similarity.
type pairScores map[[2]string]int

func (s pairScores) add(a, b string, percent int) {
	if a > b {
		a, b = b, a
	}
	s[[2]string{a, b}] = percent
}

func location(name, file string, line int) string {
	return fmt.Sprintf("%s:%d %s", file, line, name)
}

// allSimilarPairs reads every page of focus=similar and returns its pairs and
// the bytes and pages it took.
func allSimilarPairs(t *testing.T, root string) (scores pairScores, size, pages int) {
	t.Helper()
	scores = make(pairScores)
	args := map[string]any{"repo": root, "focus": "similar"}
	for {
		report, text := exactDupReport(t, args)
		size += len(text)
		pages++
		for _, g := range report.Groups {
			a, b := g.Symbols[0], g.Symbols[1]
			scores.add(location(a.Name, a.File, a.Line), location(b.Name, b.File, b.Line), g.Similarity)
		}
		if report.NextOffset == 0 {
			return scores, size, pages
		}
		args["offset"] = report.NextOffset
	}
}

// familyReader resolves the compact ids of focus=families across pages.
type familyReader struct {
	byID   map[[2]int]string // family and member id to location
	seen   map[string]bool   // locations
	scores pairScores
}

func (r familyReader) read(t *testing.T, family int, m xmlFamilyMember) {
	t.Helper()
	self := [2]int{family, m.ID}
	if m.Name != "" {
		at := location(m.Name, m.File, m.Line)
		if r.seen[at] {
			t.Errorf("%s is listed twice", at)
		}
		r.seen[at] = true
		r.byID[self] = at
	}
	for _, edge := range strings.Fields(m.Similar) {
		var other, percent int
		if _, err := fmt.Sscanf(edge, "%d:%d", &other, &percent); err != nil {
			t.Fatalf("pair %q: %v", edge, err)
		}
		r.scores.add(r.byID[self], r.byID[[2]int{family, other}], percent)
	}
}

// allFamilyPairs is allSimilarPairs for focus=families. It also checks that
// every function is listed exactly once.
func allFamilyPairs(t *testing.T, root string) (scores pairScores, size, pages int) {
	t.Helper()
	r := familyReader{byID: make(map[[2]int]string), seen: make(map[string]bool), scores: make(pairScores)}
	args := map[string]any{"repo": root, "focus": "families"}
	for {
		report, text := familyReport(t, args)
		size += len(text)
		pages++
		for _, family := range report.Families {
			for _, m := range family.Members {
				r.read(t, family.ID, m)
			}
		}
		if report.NextOffset == 0 {
			if len(r.seen) != report.Functions || len(r.scores) != report.Pairs {
				t.Errorf("read %d functions and %d pairs, want %d and %d",
					len(r.seen), len(r.scores), report.Functions, report.Pairs)
			}
			return r.scores, size, pages
		}
		if report.NextOffset <= report.Offset {
			t.Fatalf("page at %d does not advance: next %d", report.Offset, report.NextOffset)
		}
		args["offset"] = report.NextOffset
	}
}

// stepsFunc returns a function that calls step<from> to step<to-1>.
func stepsFunc(name string, from, to int, literal string) string {
	var steps strings.Builder
	for i := from; i < to; i++ {
		fmt.Fprintf(&steps, "\ttotal += step%d(x)\n", i)
	}
	return fmt.Sprintf("func %s(x int) (int, string) {\n\ttotal := 0\n%s\treturn total, %q\n}\n", name, steps.String(), literal)
}

// TestCodeHealth_FamiliesChain proves that a family joined by a chain does not
// claim a pair between its ends, and that paths survive XML escaping.
func TestCodeHealth_FamiliesChain(t *testing.T) {
	const steps, shift = 40, 10
	odd := `r&d/<it's>.go`
	root := writeRepoFiles(t, map[string]string{
		"a.go": "package p\n\n" + stepsFunc("First", 0, steps, "s"),
		"b.go": "package p\n\n" + stepsFunc("Middle", shift, shift+steps, "s"),
		odd:    "package p\n\n" + stepsFunc("Last", 2*shift, 2*shift+steps, "s"),
	})
	report, text := familyReport(t, map[string]any{"repo": root, "focus": "families"})
	if report.TotalFamilies != 1 || report.Pairs != 2 || len(report.Families) != 1 {
		t.Fatalf("want one family with two pairs:\n%s", text)
	}
	members := report.Families[0].Members
	if len(members) != 3 || members[0].Name != "Middle" || members[0].Similar != "" {
		t.Fatalf("want the function with two pairs first:\n%s", text)
	}
	for i, want := range []string{"a.go", odd} {
		m := members[i+1]
		if m.File != want || !strings.HasPrefix(m.Similar, "1:") || strings.Contains(m.Similar, " ") {
			t.Errorf("member %d = %+v, want %s paired only with Middle", m.ID, m, want)
		}
	}
	got, _, _ := allFamilyPairs(t, root)
	if want, _, _ := allSimilarPairs(t, root); !maps.Equal(got, want) {
		t.Errorf("pairs = %v, want %v", got, want)
	}
}

// TestCodeHealth_FamiliesPages proves that paging loses nothing, both within one
// large family and across many small ones, and stays below focus=similar in size.
func TestCodeHealth_FamiliesPages(t *testing.T) {
	const members, steps = 120, 80
	large := make(map[string]string)
	for i := range members {
		large[fmt.Sprintf("m%d/m.go", i)] = "package m\n\n" +
			stepsFunc(fmt.Sprintf("Member%d", i), 0, steps, fmt.Sprintf("m%d", i))
	}
	for name, root := range map[string]string{
		"large family":        writeRepoFiles(t, large),
		"two-member families": writeSimilarPairs(t, 60),
	} {
		t.Run(name, func(t *testing.T) {
			got, size, pages := allFamilyPairs(t, root)
			want, pairSize, _ := allSimilarPairs(t, root)
			if !maps.Equal(got, want) {
				t.Errorf("families hold %d pairs that differ from the %d of focus=similar", len(got), len(want))
			}
			if pages < 2 {
				t.Errorf("got %d page, want several", pages)
			}
			if size >= pairSize {
				t.Errorf("families take %d bytes, pairs %d", size, pairSize)
			}
			args := map[string]any{"repo": root, "focus": "families"}
			_, first := familyReport(t, args)
			if _, again := familyReport(t, args); again != first {
				t.Error("repeated call returned different output")
			}
		})
	}
}

func numberedFuncs(n int) []similarFunc {
	funcs := make([]similarFunc, n)
	for i := range funcs {
		funcs[i].decl = xmlDupSymbol{Name: fmt.Sprintf("F%d", i), File: "f.go", Line: i + 1}
	}
	return funcs
}

// TestFamilyRows_Order proves that families follow the rank of their best pair
// and that the first function with the most pairs represents the family.
func TestFamilyRows_Order(t *testing.T) {
	funcs := numberedFuncs(9)
	pairs := []similarPair{ // ranked, F4 is in none
		{a: 7, b: 8, percent: 95},
		{a: 0, b: 1, percent: 90},
		{a: 5, b: 6, percent: 85},
		{a: 1, b: 2, percent: 80},
		{a: 2, b: 3, percent: 75},
	}
	var got []string
	for i, family := range pairFamilies(len(funcs), pairs) {
		for _, row := range familyRows(i+1, funcs, family) {
			m := row.Members[0]
			got = append(got, fmt.Sprintf("%d/%d %d %s %s", row.ID, row.Size, m.ID, m.Name, m.Similar))
		}
	}
	want := []string{
		"1/2 1 F7 ", "1/2 2 F8 1:95",
		"2/4 1 F1 ", "2/4 2 F2 1:80", "2/4 3 F0 1:90", "2/4 4 F3 2:75",
		"3/2 1 F5 ", "3/2 2 F6 1:85",
	}
	if !slices.Equal(got, want) {
		t.Errorf("rows = %q\nwant   %q", got, want)
	}
}

// TestFamilyRows_ManyPairs proves that a function with more pairs than one row
// holds continues in rows without a name.
func TestFamilyRows_ManyPairs(t *testing.T) {
	const size = 2*familyRowEdges + 2
	var pairs []similarPair
	for a := range size {
		for b := a + 1; b < size; b++ {
			pairs = append(pairs, similarPair{a: a, b: b, percent: similarMinPercent})
		}
	}
	named, edges := 0, make(map[string]bool)
	for _, row := range familyRows(1, numberedFuncs(size), pairs) {
		m := row.Members[0]
		if m.Name != "" {
			named++
		}
		fields := strings.Fields(m.Similar)
		if len(fields) > familyRowEdges {
			t.Errorf("row of %d has %d pairs, limit is %d", m.ID, len(fields), familyRowEdges)
		}
		for _, edge := range fields {
			edges[fmt.Sprintf("%d-%s", m.ID, edge)] = true
		}
	}
	if named != size || len(edges) != len(pairs) {
		t.Errorf("got %d functions and %d pairs, want %d and %d", named, len(edges), size, len(pairs))
	}
}

func TestPageFamilies_Preview(t *testing.T) {
	funcs := numberedFuncs(2)
	funcs[0].decl.Name = strings.Repeat("A", familyFieldBytes)
	pair := []similarPair{{a: 0, b: 1, percent: similarMinPercent}}
	var rows []xmlFamily
	for i := range 20 {
		rows = append(rows, familyRows(i+1, funcs, pair)...)
	}
	first, err := pageFamilies(xmlFamilyReport{}, rows)
	if err != nil || first.NextOffset == 0 || first.NextOffset != 2*len(first.Families) {
		t.Fatalf("preview split a pair: offset %d, err %v", first.NextOffset, err)
	}
	// One additional pair fits in the normal budget. If that is the end,
	// it should not cost a second call.
	single, err := pageFamilies(xmlFamilyReport{}, rows[:first.NextOffset+2])
	if err != nil || single.NextOffset != 0 || len(single.Families) != len(first.Families)+1 {
		t.Fatalf("single-page report was split: offset %d, err %v", single.NextOffset, err)
	}
}

// A long escaped name must not leave an unresolved ID on the next page.
func TestPageFamilies_Oversized(t *testing.T) {
	funcs := numberedFuncs(2)
	funcs[0].decl.Name = strings.Repeat("אב界", mcpmeta.DefaultBudget/2)
	funcs[0].decl.File = strings.Repeat("&", mcpmeta.DefaultBudget)
	rows := familyRows(1, funcs, []similarPair{{a: 0, b: 1, percent: similarMinPercent}})
	var name, file strings.Builder
	var offset, count int
	for {
		page, err := pageFamilies(xmlFamilyReport{Offset: offset}, rows)
		if err != nil {
			t.Fatal(err)
		}
		data, err := xml.Marshal(page)
		if err != nil || len(data) > mcpmeta.DefaultBudget {
			t.Fatalf("page size %d, err %v", len(data), err)
		}
		var decoded xmlFamilyReport
		if err := xml.Unmarshal(data, &decoded); err != nil {
			t.Fatal(err)
		}
		for _, m := range decoded.Families[0].Members {
			if m.ID == 1 {
				name.WriteString(m.Name)
				file.WriteString(m.File)
			} else if m.Similar == fmt.Sprintf("1:%d", similarMinPercent) {
				count++
			}
		}
		if page.NextOffset == 0 {
			break
		}
		if page.NextOffset <= offset {
			t.Fatal("pagination stalled")
		}
		offset = page.NextOffset
	}
	if offset == 0 || name.String() != funcs[0].decl.Name || file.String() != funcs[0].decl.File || count != 1 {
		t.Fatal("long member or link did not survive pagination")
	}
}

func priorityReport(t *testing.T, args map[string]any) (xmlPriorityReport, string) {
	t.Helper()
	res := callCodeHealth(t, args)
	text := textContentOf(t, res)
	if res.IsError {
		t.Fatalf("unexpected error result: %s", text)
	}
	var response xmlPriorityResponse
	if err := xml.Unmarshal([]byte(text), &response); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, text)
	}
	if len(text) > mcpmeta.DefaultBudget {
		t.Errorf("response is %d bytes, budget is %d", len(text), mcpmeta.DefaultBudget)
	}
	return response.Report, text
}

// checkPriorityDetail follows the offset of one summary into focus=families.
func checkPriorityDetail(t *testing.T, root, focus string, row xmlPriority) xmlFamily {
	t.Helper()
	report, text := familyReport(t, map[string]any{"repo": root, "focus": focus, "offset": row.Detail})
	if len(report.Families) == 0 {
		t.Fatalf("no family at offset %d:\n%s", row.Detail, text)
	}
	family := report.Families[0]
	first := family.Members[0]
	if family.ID != row.ID || family.Size != row.Size || first.ID != 1 ||
		location(first.Name, first.File, first.Line) != location(row.Name, row.File, row.Line) {
		t.Errorf("offset %d leads to family %d of %d, first %+v; want %+v", row.Detail, family.ID, family.Size, first, row)
	}
	return family
}

// TestCodeHealth_PrioritiesChain proves that a chain saves only what its middle
// shares with each end, that its risks are named, and that the scope applies.
func TestCodeHealth_PrioritiesChain(t *testing.T) {
	const steps, shift = 40, 10
	const lines = steps + 3 // signature, total and return
	root := writeRepoFiles(t, map[string]string{
		"a/a.go": "package p\n\n" + stepsFunc("First", 0, steps, "s"),
		"a/b.go": "package p\n\n" + stepsFunc("Middle", shift, shift+steps, "s"),
		"b/c.go": "package p\n\n" + stepsFunc("Last", 2*shift, 2*shift+steps, "s"),
	})
	report, text := priorityReport(t, map[string]any{"repo": root, "focus": "priorities", "language": "go"})
	if report.TotalFamilies != 1 || len(report.Families) != 1 || report.Files != 3 || report.NextOffset != 0 {
		t.Fatalf("want one family from three files:\n%s", text)
	}
	row := report.Families[0]
	want, weakest := -priorityWrapperLines, similarIdentical
	for _, m := range checkPriorityDetail(t, root, "families", row).Members[1:] {
		var lead, percent int
		if _, err := fmt.Sscanf(m.Similar, "%d:%d", &lead, &percent); err != nil || lead != 1 {
			t.Fatalf("link %q does not lead to the first function: %v", m.Similar, err)
		}
		want += lines*percent/100 - priorityWrapperLines
		weakest = min(weakest, percent)
	}
	if row.Name != "Middle" || row.Size != 3 || row.Saves != want {
		t.Errorf("got %+v, want Middle of 3 saving %d", row, want)
	}
	reasons := fmt.Sprintf("spans 2 directories; 3 exported; weakest link %d%%", weakest)
	if row.Risk != "high" || row.Reasons != reasons {
		t.Errorf("risk = %s (%s), want high (%s)", row.Risk, row.Reasons, reasons)
	}

	report, text = priorityReport(t, map[string]any{"repo": root, "focus": "priorities:a"})
	if report.Files != 2 || len(report.Families) != 1 || report.Families[0].Size != 2 {
		t.Fatalf("want one pair from the two files under a:\n%s", text)
	}
	checkPriorityDetail(t, root, "families:a", report.Families[0])
}

// TestCodeHealth_PrioritiesPages proves that every family is summarized once
// across pages, best first, and that each summary leads to its own family.
func TestCodeHealth_PrioritiesPages(t *testing.T) {
	const pairs = 60
	root := writeSimilarPairs(t, pairs)
	var steps strings.Builder
	steps.WriteString("package p\n\n")
	for _, name := range []string{"longA", "longB"} { // the best pair
		steps.WriteString(stepsFunc(name, 0, 60, name))
	}
	for _, name := range []string{"wideA", "wideB", "wideC", "wideD"} { // the most to save
		steps.WriteString(stepsFunc(name, 100, 145, name))
	}
	if err := os.WriteFile(filepath.Join(root, "steps.go"), []byte(steps.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	args := map[string]any{"repo": root, "focus": "priorities"}
	report, text := priorityReport(t, args)
	if _, again := priorityReport(t, args); again != text {
		t.Error("repeated call returned different output")
	}
	if report.TotalFamilies != pairs+2 || report.NextOffset != priorityPreview {
		t.Fatalf("total=%d next=%d, want %d families on several pages", report.TotalFamilies, report.NextOffset, pairs+2)
	}
	for i, want := range []string{"2 wideA low", "1 longA low"} {
		row := report.Families[i]
		if got := fmt.Sprintf("%d %s %s", row.ID, row.Name, row.Risk); got != want {
			t.Errorf("rank %d = %s, want %s", i+1, got, want)
		}
	}
	seen := make(map[int]bool)
	for {
		for _, row := range report.Families {
			seen[row.ID] = true
			checkPriorityDetail(t, root, "families", row)
		}
		if report.NextOffset == 0 {
			break
		}
		if report.NextOffset != len(seen) || report.NextOffset <= report.Offset {
			t.Fatalf("page at %d with %d families seen has next %d", report.Offset, len(seen), report.NextOffset)
		}
		args["offset"] = report.NextOffset
		report, _ = priorityReport(t, args)
	}
	if len(seen) != report.TotalFamilies {
		t.Errorf("got %d families across pages, want %d", len(seen), report.TotalFamilies)
	}
}

func TestRankFamilies(t *testing.T) {
	var funcs []similarFunc
	add := func(count, lines int) {
		for range count {
			i := len(funcs)
			funcs = append(funcs, similarFunc{
				decl: xmlDupSymbol{Name: fmt.Sprintf("f%d", i), File: "p/f.go", Line: i + 1},
				body: strings.Repeat("x\n", lines),
			})
		}
	}
	add(2, 100) // 0-1: the most to save, but risky
	add(2, 40)  // 2-3: safe pair
	add(4, 20)  // 4-7: chain, one end has no link to the representative
	add(3, 20)  // 8-10: triangle, the third link saves nothing more
	add(4, 5)   // 11-12, 13-14: nothing to save, tied
	funcs[0].decl.Name = "Exported"
	funcs[1].decl.File = "q/f.go"
	pairs := []similarPair{
		{a: 0, b: 1, percent: 75},
		{a: 2, b: 3, percent: 100},
		{a: 4, b: 5, percent: 100}, {a: 5, b: 6, percent: 100}, {a: 6, b: 7, percent: 100},
		{a: 8, b: 9, percent: 100}, {a: 8, b: 10, percent: 100}, {a: 9, b: 10, percent: 100},
		{a: 11, b: 12, percent: 70},
		{a: 13, b: 14, percent: 70},
	}
	var got []string
	for _, r := range rankFamilies(funcs, pairFamilies(len(funcs), pairs)) {
		got = append(got, fmt.Sprintf("%d@%d %s/%d saves %d, %s: %s", r.ID, r.Detail, r.Name, r.Size, r.Saves, r.Risk, r.Reasons))
	}
	want := []string{
		"2@2 f2/2 saves 34, low: " + priorityNoRisk,
		"4@8 f8/3 saves 31, low: " + priorityNoRisk,
		"1@0 Exported/2 saves 69, high: spans 2 directories; 1 exported; weakest link 75%",
		"3@4 f5/4 saves 31, medium: 1 without a direct link",
		"5@11 f11/2 saves 0, medium: weakest link 70%",
		"6@13 f13/2 saves 0, medium: weakest link 70%",
	}
	if !slices.Equal(got, want) {
		t.Errorf("ranking = %q\nwant      %q", got, want)
	}
}

// A long chain may have more estimated savings but little direct coverage.
func TestRankFamiliesSparse(t *testing.T) {
	funcs := numberedFuncs(8)
	for i := range funcs {
		funcs[i].decl.Name = "local"
		funcs[i].decl.File = "p.go"
		funcs[i].body = strings.Repeat("x\n", 20)
	}
	pairs := []similarPair{
		{a: 0, b: 1, percent: 100}, {a: 1, b: 2, percent: 100}, {a: 2, b: 3, percent: 100},
		{a: 3, b: 4, percent: 100}, {a: 4, b: 5, percent: 100}, {a: 6, b: 7, percent: 100},
	}
	rows := rankFamilies(funcs, pairFamilies(len(funcs), pairs))
	if rows[0].ID != 2 || rows[1].Saves != 31 || rows[1].Risk != "high" {
		t.Errorf("expected the direct pair ahead of the sparse chain, got %+v", rows)
	}
}

// Long escaped labels are cut in the index, so every row still fits a page.
func TestPagePriorities_LongLabels(t *testing.T) {
	const families = 3
	funcs := numberedFuncs(2 * families)
	var pairs []similarPair
	for i := range families {
		funcs[2*i].decl.Name = strings.Repeat("&", mcpmeta.DefaultBudget)
		funcs[2*i].decl.File = strings.Repeat("\"", mcpmeta.DefaultBudget)
		pairs = append(pairs, similarPair{a: 2 * i, b: 2*i + 1, percent: similarMinPercent})
	}
	rows := rankFamilies(funcs, pairFamilies(len(funcs), pairs))
	for offset := range families {
		page, err := pagePriorities(xmlPriorityReport{Offset: offset}, rows)
		if err != nil {
			t.Fatal(err)
		}
		data, err := xml.Marshal(page)
		if err != nil || len(data) > mcpmeta.DefaultBudget-exactDupReserve/2 {
			t.Fatalf("page size %d, err %v", len(data), err)
		}
		if len(page.Families) != 1 || !strings.HasSuffix(page.Families[0].Name, "&…") {
			t.Errorf("offset %d: want one family with a visibly cut name, got %d", offset, len(page.Families))
		}
		if want := (offset + 1) % families; page.NextOffset != want {
			t.Errorf("offset %d: next = %d, want %d", offset, page.NextOffset, want)
		}
	}
}

// writeSimilarPairs writes a repo with the given number of unrelated pairs.
func writeSimilarPairs(t *testing.T, pairs int) string {
	t.Helper()
	var left, right strings.Builder
	left.WriteString("package p\n\n")
	right.WriteString("package p\n\n")
	for i := range pairs {
		// Different APIs per pair keep the pairs from matching each other.
		var renames []string
		for _, word := range []string{"context", "Context", "ReadFile", "Errorf", "read list", "strings",
			"string", "Split", "TrimSpace", "HasPrefix", "append", "len"} {
			renames = append(renames, word, fmt.Sprintf("%s%d", word, i))
		}
		apis := strings.NewReplacer(renames...)
		left.WriteString(apis.Replace(strings.Replace(goLoad, "LoadUsers", fmt.Sprintf("Left%d", i), 1)))
		right.WriteString(apis.Replace(goLoadEdited(fmt.Sprintf("Right%d", i))))
	}
	return writeRepoFiles(t, map[string]string{"left.go": left.String(), "right.go": right.String()})
}

func TestCodeHealth_SimilarBudget(t *testing.T) {
	const pairs = 60
	args := map[string]any{"repo": writeSimilarPairs(t, pairs), "focus": "similar"}

	report, text := exactDupReport(t, args)
	if len(text) > mcpmeta.DefaultBudget {
		t.Errorf("response is %d bytes, budget is %d", len(text), mcpmeta.DefaultBudget)
	}
	if report.TotalGroups != pairs || report.NextOffset == 0 {
		t.Fatalf("total=%d next=%d, want %d pairs on several pages", report.TotalGroups, report.NextOffset, pairs)
	}
	if _, again := exactDupReport(t, args); again != text {
		t.Error("repeated call returned different output")
	}
	checkDuplicatePages(t, args, report)
}

// TestCodeHealth_SimilarFamilies proves that only a large family of short
// functions counts as a template.
func TestCodeHealth_SimilarFamilies(t *testing.T) {
	const shortSteps, longSteps = 25, 80
	for _, tc := range []struct {
		name           string
		members, steps int
		suppressed     bool
	}{
		{"small family", similarFamilySize - 1, shortSteps, false},
		{"template family", similarFamilySize, shortSteps, true},
		{"family of long functions", similarFamilySize, longSteps, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var steps strings.Builder
			for i := range tc.steps {
				fmt.Fprintf(&steps, "\ttotal += step%d(x)\n", i)
			}
			files := make(map[string]string)
			for i := range tc.members {
				files[fmt.Sprintf("m%d/m.go", i)] = fmt.Sprintf(
					"package m\n\nfunc Member%d(x int) (int, string) {\n\ttotal := 0\n%s\treturn total, \"m%d\"\n}\n",
					i, steps.String(), i)
			}
			report, text := exactDupReport(t, map[string]any{"repo": writeRepoFiles(t, files), "focus": "similar"})

			listed, suppressed := tc.members*(tc.members-1)/2, 0
			if tc.suppressed {
				listed, suppressed = suppressed, listed
			}
			if report.TotalGroups != listed || report.SuppressedPairs != suppressed {
				t.Errorf("listed=%d suppressed=%d, want %d and %d:\n%s",
					report.TotalGroups, report.SuppressedPairs, listed, suppressed, text)
			}
		})
	}
}

// TestCodeHealth_SimilarTemplateRecall proves that suppressing a template keeps
// the informative pairs among its members, and that similar_all lists the rest.
func TestCodeHealth_SimilarTemplateRecall(t *testing.T) {
	const distinctive = `	if info, err := os.Stat(path); err == nil && info.Size() > maxListBytes {
		log.Printf("list %s is over %d bytes", path, maxListBytes)
		metrics.Truncated.WithLabelValues(path).Inc()
	}
`
	member := func(name, literal string) string {
		return strings.NewReplacer("LoadUsers", name, `"#"`, fmt.Sprintf("%q", literal)).Replace(goLoad)
	}
	files := map[string]string{
		"fam/renamed.go": "package fam\n\n" + strings.ReplaceAll(member("Renamed", "#1"), "limit", "most"),
		"other/other.go": "package other\n\n" + goSum("Sum", "ok"),
	}
	for i := range similarFamilySize {
		files[fmt.Sprintf("fam/m%d.go", i)] = "package fam\n\n" + member(fmt.Sprintf("Member%d", i), fmt.Sprintf("#%d", i))
	}
	files["fam/m4.go"] += member("Sibling", "sibling")
	for _, name := range []string{"StatA", "StatB"} {
		files["fam/"+name+".go"] = "package fam\n\n" +
			strings.Replace(member(name, name), "\tvar names", distinctive+"\tvar names", 1)
	}
	root := writeRepoFiles(t, files)

	report, text := exactDupReport(t, map[string]any{"repo": root, "focus": "similar"})
	var got []string
	for _, pair := range report.Groups {
		got = append(got, pair.Symbols[0].Name+" "+pair.Symbols[1].Name)
	}
	slices.Sort(got)
	want := []string{
		"Member1 Renamed", // identical after normalization
		"Member4 Sibling", // same file
		"StatA StatB",     // share code the template does not have
	}
	if !slices.Equal(got, want) || report.TotalGroups != len(want) {
		t.Errorf("pairs = %q, want %q:\n%s", got, want, text)
	}
	if report.SuppressedPairs == 0 || !strings.Contains(text, "focus="+similarAllFocus) {
		t.Errorf("want a suppressed count and the way to list those pairs:\n%s", text)
	}

	for _, focus := range []string{"similar_all", "similar_all:fam"} {
		args := map[string]any{"repo": root, "focus": focus}
		all, allText := exactDupReport(t, args)
		if all.TotalGroups != report.TotalGroups+report.SuppressedPairs || all.SuppressedPairs != 0 {
			t.Errorf("%s: total=%d suppressed=%d, want all %d+%d pairs", focus,
				all.TotalGroups, all.SuppressedPairs, report.TotalGroups, report.SuppressedPairs)
		}
		if len(allText) > mcpmeta.DefaultBudget {
			t.Errorf("%s: response is %d bytes, budget is %d", focus, len(allText), mcpmeta.DefaultBudget)
		}
		if _, again := exactDupReport(t, args); again != allText {
			t.Errorf("%s: repeated call returned different output", focus)
		}
	}
	scoped, scopedText := exactDupReport(t, map[string]any{"repo": root, "focus": "similar_all:fam/m4.go"})
	if scoped.Files != 1 || scoped.TotalGroups != 1 {
		t.Errorf("want only the pair inside fam/m4.go:\n%s", scopedText)
	}
}

// TestGoTokens proves that only local names are masked: a field, selector or
// package-level name spelled like a parameter stays informative.
func TestGoTokens(t *testing.T) {
	got := strings.Join(goTokens("func a(name T) T {\n\treturn T{name: b(name.name, a, 1)} // note\n}"), " ")
	if want := "func $ ( $ T ) T { return T { name : b ( $ . name $ 1 ) } }"; got != want {
		t.Errorf("tokens = %s\nwant     %s", got, want)
	}
}

// TestMaskDeclaredName proves that only a pure rename compares equal: a name
// reused in the body is kept, so a function that calls itself never matches a
// differently named function that calls it.
func TestMaskDeclaredName(t *testing.T) {
	if maskDeclaredName("func a(n int) { b(n) }", "a") != maskDeclaredName("func c(n int) { b(n) }", "c") {
		t.Error("renamed copies must compare equal")
	}
	if maskDeclaredName("func a(n int) { a(n) }", "a") == maskDeclaredName("func b(n int) { a(n) }", "b") {
		t.Error("recursive function must not match a wrapper that calls it")
	}
	if body := "func \xff() {}"; maskDeclaredName(body, "\xff") != body {
		t.Error("a name that is not valid UTF-8 must leave the text unchanged")
	}
}

// TestRecordSnapshotDrops_Counters proves the drop counters move by reason and
// that clone-missing fires only when the surviving file count collapses below
// the threshold — the observability that makes a future race visible instead of
// silently wrong.
func TestRecordSnapshotDrops_Counters(t *testing.T) {
	readBefore := testutil.ToFloat64(healthSnapshotFilesDropped.WithLabelValues(healthDropReasonReadError))
	ctxBefore := testutil.ToFloat64(healthSnapshotFilesDropped.WithLabelValues(healthDropReasonCtxCancel))
	missBefore := testutil.ToFloat64(healthCloneMissing)

	// 8 read drops + 3 ctx drops; 2 of 155 files survived → clone-missing fires.
	recordSnapshotDrops(8, 3, 155, 2)

	if got := testutil.ToFloat64(healthSnapshotFilesDropped.WithLabelValues(healthDropReasonReadError)); got != readBefore+8 {
		t.Errorf("read_error counter = %v, want %v", got, readBefore+8)
	}
	if got := testutil.ToFloat64(healthSnapshotFilesDropped.WithLabelValues(healthDropReasonCtxCancel)); got != ctxBefore+3 {
		t.Errorf("ctx_cancel counter = %v, want %v", got, ctxBefore+3)
	}
	if got := testutil.ToFloat64(healthCloneMissing); got != missBefore+1 {
		t.Errorf("clone_missing counter = %v, want %v", got, missBefore+1)
	}
}

// TestRecordSnapshotDrops_CompleteNoFire proves a complete snapshot (no drops,
// all files survived) does not move any counter — guards against a false-alarm
// clone-missing on healthy reports and against an empty-repo trip.
func TestRecordSnapshotDrops_CompleteNoFire(t *testing.T) {
	readBefore := testutil.ToFloat64(healthSnapshotFilesDropped.WithLabelValues(healthDropReasonReadError))
	missBefore := testutil.ToFloat64(healthCloneMissing)

	recordSnapshotDrops(0, 0, 155, 155) // all files survived
	recordSnapshotDrops(0, 0, 0, 0)     // empty repo (e.g. private clone, no token)

	if got := testutil.ToFloat64(healthSnapshotFilesDropped.WithLabelValues(healthDropReasonReadError)); got != readBefore {
		t.Errorf("read_error counter moved on a complete snapshot: %v != %v", got, readBefore)
	}
	if got := testutil.ToFloat64(healthCloneMissing); got != missBefore {
		t.Errorf("clone_missing fired on a complete/empty snapshot: %v != %v", got, missBefore)
	}
}
