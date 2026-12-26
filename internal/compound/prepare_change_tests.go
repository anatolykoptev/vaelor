package compound

import (
	"cmp"
	"errors"
	"fmt"
	"go/ast"
	goparser "go/parser"
	"go/token"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/impact"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

const (
	pythonTestLanguage = "python"
	coverFields        = 3
	// maxSelectedTests and maxEvidenceIssues bound the lists of a TestSelection.
	maxSelectedTests  = 12
	maxEvidenceIssues = 12

	// Limits on caller-supplied coverage. Anything past them stays unknown.
	maxTraceLines           = 4096
	maxCoverageEntries      = 64
	maxCoverageProfileBytes = 256 << 10
	maxCoverageTotalBytes   = 2 << 20

	// Limits on caller-supplied names echoed back in evidence issues.
	maxIssueTestBytes = 128
	maxIssueFileBytes = 256

	maxGoModBytes = 1 << 20

	testSelectionNote = "distance counts call-graph hops: a candidate may return before the target. " +
		"execution comes only from the supplied profiles; reaching the target does not show that a test asserts its behaviour."
)

// Execution states of a selected test with respect to the target.
const (
	ExecutionReached    = "reached"
	ExecutionNotReached = "not_reached"
	ExecutionUnknown    = "unknown"
)

// TestCoverage is execution evidence of a run of one top-level test,
// collected and supplied by the caller. Nothing is executed or read for it.
type TestCoverage struct {
	Test          string `json:"test" jsonschema:"Top-level Go or pytest test name, e.g. TestLouvain (no subtest)"`
	File          string `json:"file" jsonschema:"Repo-relative path of the test file declaring the test"`
	Profile       string `json:"profile,omitempty" jsonschema:"Go coverage profile text of a run of this test alone: a mode line, then file.go:line.col,line.col statements count records. Paths are module-qualified or repo-relative. May be filtered to all records of the target's file. Max 256 KiB each, 64 entries, 2 MiB in total"`
	TargetFile    string `json:"target_file,omitempty" jsonschema:"Python only. Exact repo-relative source path of the traced function."`
	TargetStart   int    `json:"target_start,omitempty" jsonschema:"Python only. First source line of the traced function (1-based)."`
	ExecutedLines []int  `json:"executed_lines,omitempty" jsonschema:"Python only. Distinct 1-based line events within the target function during this test. Supply [] only for a complete trace with no events. Maximum 4096."`
}

// TestSelection lists the tests worth running for a change to the target.
type TestSelection struct {
	MaxDepth int `json:"max_depth"`

	// GraphCandidates counts the tests with a call path to the target within
	// MaxDepth. It says nothing about execution.
	GraphCandidates int `json:"graph_candidates"`

	// Reached, NotReached and Unknown count every selected test, listed or not.
	Reached    int `json:"reached"`
	NotReached int `json:"not_reached"`
	Unknown    int `json:"unknown"`

	// Tests holds observed tests first, then unknown ones, then those observed
	// not reaching the target. Each group is ordered by distance, file and name.
	Tests        []SelectedTest `json:"tests"`
	OmittedTests int            `json:"omitted_tests,omitempty"`

	// EvidenceIssues explains supplied coverage that settled nothing.
	EvidenceIssues        []TestEvidenceIssue `json:"evidence_issues,omitempty"`
	OmittedEvidenceIssues int                 `json:"omitted_evidence_issues,omitempty"`

	Note string `json:"note"`
}

// SelectedTest is one top-level test.
type SelectedTest struct {
	Test string `json:"test"`
	File string `json:"file"` // repo-relative
	// Distance is the shortest call path to the target. Zero (omitted) means no
	// path within the depth: only supplied coverage names this test.
	Distance  int    `json:"distance,omitempty"`
	Execution string `json:"execution"`
	// Evidence is "supplied_profile" when a profile settled Execution.
	Evidence string `json:"evidence,omitempty"`
}

// TestEvidenceIssue is a supplied coverage entry that settled nothing.
type TestEvidenceIssue struct {
	Test   string `json:"test"`
	File   string `json:"file"`
	Reason string `json:"reason"`
}

// testID identifies a top-level test by repo-relative file and name.
type testID struct{ file, name string }

func productionTarget(target *parser.Symbol) bool {
	if target.Kind != parser.KindFunction && target.Kind != parser.KindMethod {
		return false
	}
	switch target.Language {
	case "go":
		return !strings.HasSuffix(target.File, "_test.go")
	case pythonTestLanguage:
		return !pytestFile(target.File)
	default:
		return false
	}
}

// selectTests ranks the tests for a Go or Python production function or method. It
// returns nil for any other target.
func selectTests(cg *callgraph.CallGraph, result *impact.Result, opts PrepareChangeOpts) *TestSelection {
	target := result.Target
	if !productionTarget(target) {
		return nil
	}

	selected := graphTests(result, opts.Root, target.Language)
	if target.Language == pythonTestLanguage && len(selected) == 0 && len(opts.TestCoverage) == 0 {
		return nil
	}
	sel := &TestSelection{MaxDepth: opts.MaxDepth, GraphCandidates: len(selected), Note: testSelectionNote}
	if len(opts.TestCoverage) > 0 {
		sel.applyCoverage(cg, target, opts, selected)
	}

	sel.Tests = make([]SelectedTest, 0, len(selected))
	for _, t := range selected {
		switch t.Execution {
		case ExecutionReached:
			sel.Reached++
		case ExecutionNotReached:
			sel.NotReached++
		default:
			sel.Unknown++
		}
		sel.Tests = append(sel.Tests, *t)
	}
	slices.SortFunc(sel.Tests, compareSelectedTests)
	if extra := len(sel.Tests) - maxSelectedTests; extra > 0 {
		sel.Tests = sel.Tests[:maxSelectedTests]
		sel.OmittedTests = extra
	}
	return sel
}

func graphTests(result *impact.Result, root, language string) map[testID]*SelectedTest {
	// Reuse the exact breadth-first traversal already performed by impact.Analyze.
	selected := map[testID]*SelectedTest{}
	for _, callers := range [][]impact.AffectedSymbol{result.DirectCallers, result.TransitiveCallers} {
		for _, caller := range callers {
			sym, distance := caller.Caller, caller.Distance
			if sym == nil {
				continue
			}
			id, ok := selectedTestID(root, language, sym)
			if !ok {
				continue
			}
			if t := selected[id]; t == nil {
				selected[id] = &SelectedTest{Test: id.name, File: id.file, Distance: distance, Execution: ExecutionUnknown}
			} else {
				t.Distance = min(t.Distance, distance)
			}
		}
	}
	return selected
}

func compareSelectedTests(a, b SelectedTest) int {
	order := func(t SelectedTest) int {
		return slices.Index([]string{ExecutionReached, ExecutionUnknown, ExecutionNotReached}, t.Execution)
	}
	distance := func(t SelectedTest) int {
		if t.Distance == 0 {
			return math.MaxInt
		}
		return t.Distance
	}
	return cmp.Or(
		cmp.Compare(order(a), order(b)),
		cmp.Compare(distance(a), distance(b)),
		cmp.Compare(a.File, b.File),
		cmp.Compare(a.Test, b.Test),
	)
}

func pytestFile(file string) bool {
	base := path.Base(filepath.ToSlash(file))
	return (strings.HasPrefix(base, "test_") && strings.HasSuffix(base, ".py")) || strings.HasSuffix(base, "_test.py")
}

func selectedTestID(root, language string, sym *parser.Symbol) (testID, bool) {
	if language == "go" {
		return goTestID(root, sym)
	}
	if sym.Language != pythonTestLanguage || sym.Kind != parser.KindFunction || sym.Receiver != "" || !pytestFile(sym.File) || !strings.HasPrefix(sym.Name, "test_") {
		return testID{}, false
	}
	file, ok := repoRelative(root, sym.File)
	return testID{file: file, name: sym.Name}, ok
}

// goTestID returns the identity of sym when `go test` would run it as a
// top-level test: a plain TestXxx(*testing.T) function in a _test.go file
// outside the directories the go command ignores.
func goTestID(root string, sym *parser.Symbol) (testID, bool) {
	if sym.Language != "go" || sym.Kind != parser.KindFunction || sym.Receiver != "" ||
		!strings.HasSuffix(sym.File, "_test.go") {
		return testID{}, false
	}
	suffix, ok := strings.CutPrefix(sym.Name, "Test")
	if first, _ := utf8.DecodeRuneInString(suffix); !ok || (suffix != "" && unicode.IsLower(first)) {
		return testID{}, false
	}
	if !hasTestSignature(sym.Signature) {
		return testID{}, false
	}
	file, ok := repoRelative(root, sym.File)
	if !ok {
		return testID{}, false
	}
	if !path.IsAbs(file) && ignoredGoTestPath(file) {
		return testID{}, false
	}
	return testID{file: file, name: sym.Name}, true
}

func ignoredGoTestPath(file string) bool {
	for part := range strings.SplitSeq(file, "/") {
		if part == "testdata" || part == "vendor" || strings.HasPrefix(part, "_") || strings.HasPrefix(part, ".") {
			return true
		}
	}
	return false
}

// hasTestSignature reports whether signature is a function taking one *T or
// *pkg.T and returning nothing, the rule the go command applies to tests.
func hasTestSignature(signature string) bool {
	file, err := goparser.ParseFile(token.NewFileSet(), "", "package p\n"+signature+" {}", goparser.SkipObjectResolution)
	if err != nil || len(file.Decls) != 1 {
		return false
	}
	fn, ok := file.Decls[0].(*ast.FuncDecl)
	if !ok || fn.Recv != nil || fn.Type.TypeParams != nil || fn.Type.Results.NumFields() != 0 || fn.Type.Params.NumFields() != 1 {
		return false
	}
	pointer, ok := fn.Type.Params.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	switch param := pointer.X.(type) {
	case *ast.Ident:
		return param.Name == "T"
	case *ast.SelectorExpr:
		return param.Sel.Name == "T"
	}
	return false
}

// repoRelative returns file as a slash path below root. A relative file, or any
// file when root is unknown, is returned as is.
func repoRelative(root, file string) (string, bool) {
	if root == "" || !filepath.IsAbs(file) {
		return filepath.ToSlash(file), true
	}
	rel, err := filepath.Rel(root, file)
	if err != nil || !filepath.IsLocal(rel) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

// applyCoverage records what the supplied profiles say about the target. Tests
// absent from the call graph join selected only when a profile settles them.
func (sel *TestSelection) applyCoverage(cg *callgraph.CallGraph, target *parser.Symbol, opts PrepareChangeOpts, selected map[testID]*SelectedTest) {
	// Validate only the requested names. Parsing the signature of every
	// unrelated test in a large repository would dominate this step.
	entries := opts.TestCoverage
	if len(entries) > maxCoverageEntries {
		sel.addIssue(TestCoverage{}, fmt.Sprintf("%d entries past the limit of %d were ignored", len(entries)-maxCoverageEntries, maxCoverageEntries))
		entries = entries[:maxCoverageEntries]
	}
	known := knownTests(cg, opts.Root, target.Language, entries)
	var paths []string
	if target.Language == "go" {
		paths = profilePaths(opts.Root, target.File)
	}
	shared := sharesLines(cg.Symbols, target)
	total := 0
	for _, entry := range entries {
		id := testID{file: entry.File, name: entry.Test}
		if !known[id] {
			sel.addIssue(entry, "no such top-level test in the graph; file must be its exact repo-relative path")
			continue
		}
		execution, reason := classifyRun(entry, opts.Root, target, paths, shared, &total)
		if execution == ExecutionUnknown {
			sel.addIssue(entry, reason)
			continue
		}
		t := selected[id]
		if t == nil {
			t = &SelectedTest{Test: id.name, File: id.file}
			selected[id] = t
		}
		// With several runs of one test, a run that reached the target decides.
		if t.Execution != ExecutionReached {
			t.Execution = execution
			t.Evidence = "supplied_profile"
		}
	}
}

func knownTests(cg *callgraph.CallGraph, root, language string, entries []TestCoverage) map[testID]bool {
	names := map[string]bool{}
	for _, entry := range entries {
		names[entry.Test] = true
	}
	known := map[testID]bool{}
	for _, sym := range cg.Symbols {
		if names[sym.Name] {
			if id, ok := selectedTestID(root, language, sym); ok {
				known[id] = true
			}
		}
	}
	return known
}

func classifyRun(entry TestCoverage, root string, target *parser.Symbol, paths []string, shared bool, total *int) (string, string) {
	switch {
	case shared:
		return ExecutionUnknown, "the target shares a source line with another function, so records cannot be attributed"
	case len(entry.ExecutedLines) > maxTraceLines:
		return ExecutionUnknown, "too many executed lines"
	case len(entry.Profile) > maxCoverageProfileBytes:
		return ExecutionUnknown, fmt.Sprintf("profile exceeds %d bytes", maxCoverageProfileBytes)
	case *total+len(entry.Profile) > maxCoverageTotalBytes:
		return ExecutionUnknown, fmt.Sprintf("profiles exceed %d bytes in total", maxCoverageTotalBytes)
	case target.Language == pythonTestLanguage:
		return pythonExecution(root, target, entry)
	case entry.TargetFile != "" || entry.TargetStart != 0 || entry.ExecutedLines != nil:
		return ExecutionUnknown, "expected only a Go profile"
	}
	*total += len(entry.Profile)
	return profileExecution(entry.Profile, paths, target)
}

func (sel *TestSelection) addIssue(entry TestCoverage, reason string) {
	if len(sel.EvidenceIssues) == maxEvidenceIssues {
		sel.OmittedEvidenceIssues++
		return
	}
	clip := func(s string, limit int) string {
		if len(s) > limit {
			s = s[:limit] + "…"
		}
		return strings.ToValidUTF8(s, "")
	}
	sel.EvidenceIssues = append(sel.EvidenceIssues, TestEvidenceIssue{
		Test: clip(entry.Test, maxIssueTestBytes), File: clip(entry.File, maxIssueFileBytes), Reason: reason,
	})
}

// sharesLines reports whether another function, or a package variable that may
// hold a function literal, occupies one of target's lines.
func sharesLines(symbols []*parser.Symbol, target *parser.Symbol) bool {
	for _, s := range symbols {
		if s == target || s.File != target.File || s.StartLine > target.EndLine || s.EndLine < target.StartLine {
			continue
		}
		if s.Name == target.Name && s.Receiver == target.Receiver && s.StartLine == target.StartLine {
			continue // the same declaration listed twice
		}
		if s.Kind == parser.KindFunction || s.Kind == parser.KindMethod || s.Kind == parser.KindVar {
			return true
		}
	}
	return false
}

// A Python trace must be scoped to this exact code object. An absent
// collection differs from a completed run with no line events.
func pythonExecution(root string, target *parser.Symbol, entry TestCoverage) (string, string) {
	file, ok := repoRelative(root, target.File)
	if !ok || entry.TargetFile != file || entry.TargetStart != int(target.StartLine) || entry.Profile != "" || entry.ExecutedLines == nil {
		return ExecutionUnknown, "expected a trace for this exact target_file and target_start with executed_lines"
	}
	for _, line := range entry.ExecutedLines {
		if line < int(target.StartLine) || line > int(target.EndLine) {
			return ExecutionUnknown, "trace outside the target span"
		}
	}
	if len(entry.ExecutedLines) == 0 {
		return ExecutionNotReached, ""
	}
	return ExecutionReached, ""
}

// profileExecution reports whether profile shows a run of target. Only records
// whose path equals one of paths count. One malformed line, or a record that
// crosses the target's boundaries, makes the whole profile unusable.
func profileExecution(profile string, paths []string, target *parser.Symbol) (execution, reason string) {
	const malformed = "malformed Go coverage profile"
	start, end := uint64(target.StartLine), uint64(target.EndLine)
	header, body, _ := strings.Cut(strings.TrimLeft(profile, "\r\n"), "\n")
	switch strings.TrimSuffix(header, "\r") {
	case "mode: set", "mode: count", "mode: atomic":
	default:
		return ExecutionUnknown, malformed
	}
	found, reached := false, false
	for line := range strings.SplitSeq(body, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			continue
		}
		rec, ok := parseCoverRecord(line)
		if !ok {
			return ExecutionUnknown, malformed
		}
		if !slices.Contains(paths, rec.file) || rec.startLine > end || rec.endLine < start {
			continue
		}
		if rec.startLine < start || rec.endLine > end {
			return ExecutionUnknown, "records cross the target's current lines; the profile is from another revision"
		}
		found = true
		reached = reached || rec.count > 0
	}
	switch {
	case !found:
		return ExecutionUnknown, "profile has no records for the target; include its package in -coverpkg"
	case reached:
		return ExecutionReached, ""
	default:
		return ExecutionNotReached, ""
	}
}

type coverRecord struct {
	file                      string
	startLine, endLine, count uint64
}

// parseCoverRecord parses "file.go:line.col,line.col statements count".
func parseCoverRecord(line string) (coverRecord, bool) {
	colon := strings.LastIndexByte(line, ':')
	if colon <= 0 {
		return coverRecord{}, false
	}
	fields := strings.Split(line[colon+1:], " ")
	if len(fields) != coverFields {
		return coverRecord{}, false
	}
	from, to, ok := strings.Cut(fields[0], ",")
	if !ok {
		return coverRecord{}, false
	}
	startLine, startCol, okStart := parseCoverPosition(from)
	endLine, endCol, okEnd := parseCoverPosition(to)
	_, errStatements := strconv.ParseUint(fields[1], 10, 32)
	count, errCount := strconv.ParseUint(fields[2], 10, 64)
	if !okStart || !okEnd || errStatements != nil || errCount != nil ||
		endLine < startLine || (endLine == startLine && endCol < startCol) {
		return coverRecord{}, false
	}
	return coverRecord{file: line[:colon], startLine: startLine, endLine: endLine, count: count}, true
}

func parseCoverPosition(s string) (line, col uint64, ok bool) {
	l, c, _ := strings.Cut(s, ".")
	line, errLine := strconv.ParseUint(l, 10, 32)
	col, errCol := strconv.ParseUint(c, 10, 32)
	return line, col, errLine == nil && errCol == nil && line > 0 && col > 0
}

// profilePaths lists the exact paths a profile may use for file: repo-relative,
// and qualified by the module that owns the file. Nil when root is unknown.
func profilePaths(root, file string) []string {
	if root == "" {
		return nil
	}
	rel, ok := repoRelative(root, file)
	if !ok {
		return nil
	}
	paths := []string{rel}
	if qualified := moduleQualified(root, rel); qualified != "" {
		paths = append(paths, qualified)
	}
	return paths
}

// moduleQualified prefixes rel with the module path from the nearest go.mod at
// or above it inside root. It returns "" when that file names no module.
func moduleQualified(root, rel string) string {
	checkout, err := os.OpenRoot(root)
	if err != nil {
		return ""
	}
	defer checkout.Close()
	for dir := path.Dir(rel); ; dir = path.Dir(dir) {
		name := path.Join(dir, "go.mod")
		info, err := checkout.Stat(name)
		if errors.Is(err, fs.ErrNotExist) && dir != "." {
			continue
		}
		if err != nil || !info.Mode().IsRegular() || info.Size() > maxGoModBytes {
			return ""
		}
		data, err := checkout.ReadFile(name)
		if err != nil {
			return ""
		}
		for line := range strings.Lines(string(data)) {
			line, _, _ = strings.Cut(line, "//")
			if fields := strings.Fields(line); len(fields) == 2 && fields[0] == "module" {
				if dir != "." {
					rel = strings.TrimPrefix(rel, dir+"/")
				}
				return strings.Trim(fields[1], "\"`") + "/" + rel
			}
		}
		return ""
	}
}
