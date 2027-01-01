package research

import (
	"cmp"
	"context"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/forge"
	"github.com/anatolykoptev/vaelor/internal/ingest"
	"github.com/anatolykoptev/vaelor/internal/langutil"
	"github.com/anatolykoptev/vaelor/internal/parser"
	"golang.org/x/sync/errgroup"
)

const (
	sourceTermLead  = "source_term_overlap_only"
	sourceSample    = 6
	testSample      = 3
	sampleFileBytes = 256 << 10
	sampleWorkers   = 2
	dirMatch        = 2
	exactTermMatch  = 12
)

type sourcePath struct {
	name  string
	score int
}

// Scores of files that code search matched, above any path score.
const (
	matchedScore    = 2000
	minMatchedScore = matchedScore / 2
)

// promoteMatched moves files that code search matched to the front, in its
// order. A search result only reorders paths that passed the tree checks.
func promoteMatched(sources []sourcePath, matched []string) {
	for i := range sources {
		if rank := slices.Index(matched, sources[i].name); rank >= 0 {
			sources[i].score = matchedScore - min(rank, minMatchedScore)
		}
	}
	sortPaths(sources)
}

// openedProject is a candidate whose identity and revision are confirmed, or
// the reason why they are not.
type openedProject struct {
	scan    ProjectScan
	tree    forge.SourceTree
	ok      bool
	matched []string // see githubTarget
	found   []string // files of a public repository that code search matched
}

func (o openedProject) inspect(ctx context.Context, client githubSource, q GitHubQuery) (ProjectScan, []Example) {
	p := o.scan
	if !o.ok {
		return p, nil
	}
	examples := p.scanTree(ctx, client, o.tree, q, o.matched, o.found)
	for i := range examples {
		examples[i].Private = p.Private
	}
	return p, examples
}

func openProject(ctx context.Context, client githubSource, t githubTarget) openedProject {
	p := ProjectScan{Repo: t.repo}
	closed := func() openedProject {
		if ctx.Err() != nil {
			p.Issue = "not inspected: GitHub did not answer within the time budget"
		}
		return openedProject{scan: p}
	}
	if ctx.Err() != nil {
		return closed()
	}
	// Explicitly named repositories and incomplete search records need
	// a separate lookup. Both paths use the same identity checks below.
	meta := t.public
	access, _ := client.(researchClient)
	// With a token, search data may be stale for a repository that has just
	// become private. Only a fresh lookup says what may be read.
	if meta == nil || access != nil && access.Authenticated() {
		var err error
		meta, err = client.FetchRepoMeta(ctx, t.repo)
		if err != nil {
			p.Issue = sourceIssue(err)
			return closed()
		}
	}
	if meta != nil && hidden(access, meta) {
		// Say what a missing repository says.
		p.Issue = sourceIssue(errMissing)
		return closed()
	}
	if meta == nil || !strings.EqualFold(meta.FullName, t.repo) {
		p.Issue = "public repository identity not confirmed"
		return closed()
	}
	if meta.Archived {
		p.Issue = "archived repository"
		return closed()
	}
	p.Private = meta.Private || meta.Visibility == "private" || meta.Visibility == "internal"
	p.License = meta.License.SPDXID
	p.PushedAt = meta.PushedAt
	tree, err := client.SourceTree(ctx, t.repo, t.pin)
	if err != nil {
		p.Issue = sourceIssue(err)
		return closed()
	}
	if !forge.IsCommitSHA(tree.Commit) || (t.pin != "" && t.pin != tree.Commit) {
		p.Issue = "unverified revision"
		return closed()
	}
	p.Commit = tree.Commit
	return openedProject{scan: p, tree: tree, ok: true, matched: t.matched}
}

func (p *ProjectScan) scanTree(ctx context.Context, client githubSource, tree forge.SourceTree, q GitHubQuery, matched, found []string) []Example {
	sources, tests := sourcePaths(q, tree.Files)
	promoteMatched(sources, matched)
	p.Eligible = len(sources) + len(tests)
	if q.Path != "" {
		sources = slices.DeleteFunc(sources, func(f sourcePath) bool { return f.name != q.Path })
		if len(sources) == 0 {
			p.Truncated = tree.Truncated || p.Eligible != 0
			p.Issue = "requested source path missing or ineligible in this tree"
			return nil
		}
	}
	data := &analyze.ResearchData{FileSymbols: map[string][]*parser.Symbol{}, FileCalls: map[string][]parser.CallSite{}}
	read := p.readSources(ctx, client, sources, q, data)
	p.readSample(ctx, client, unreadMatches(sources, read, found), data)
	query, direct, sourceOnly := implementationMatches(q, data)
	if len(direct) != 0 {
		// Spend the test budget on files paired with actual matches.
		p.readSample(ctx, client, selectTestPaths(tests, direct), data)
	}
	p.Truncated = p.Truncated || tree.Truncated || p.Files < p.Eligible
	examples := p.examples(query, direct, data)
	if sourceOnly {
		for i := range examples {
			examples[i].Limitations = append(examples[i].Limitations, sourceTermLead)
		}
	}
	switch {
	case len(examples) != 0:
	case ctx.Err() != nil:
		p.Issue = "time budget ended: " + missCount(p.Files, p.Eligible)
	case p.Issue == "":
		// A miss says only how much was read.
		p.Issue = missCount(p.Files, p.Eligible)
		if len(sources) == 0 {
			p.Issue = "no eligible source files in scope"
		}
	default:
		p.Issue += "; " + missCount(p.Files, p.Eligible)
	}
	return examples
}

func missCount(files, eligible int) string {
	if files == 0 && eligible == 0 {
		return "no files were read"
	}
	return fmt.Sprintf("not found in %d of %d eligible files", files, eligible)
}

// Keep the strongest literal paths first. When they repeat the same
// filename in several directories, give the last slot to a different
// matching filename. An explicit symbol or path retains the exact ranking.
func sourceSelection(paths []sourcePath, q GitHubQuery) []sourcePath {
	top := paths[:min(len(paths), sourceSample)]
	if len(paths) <= sourceSample || q.Symbol != "" || q.Path != "" {
		return top
	}
	first := top[:len(top)-1]
	seen := make(map[string]bool)
	for _, f := range first {
		seen[path.Base(f.name)] = true
	}
	if last := top[len(top)-1]; last.score >= minMatchedScore || !seen[path.Base(last.name)] {
		return top
	}
	for _, f := range paths[len(top):] {
		if f.score > 0 && !seen[path.Base(f.name)] {
			return append(slices.Clone(first), f)
		}
	}
	return top
}

// Use the first two batches to inform a weak final path choice. A literal
// filename hit, explicit path or symbol keeps its slot. The number of file
// reads and concurrent batches stays the same.
// It returns the paths it chose.
func (p *ProjectScan) readSources(ctx context.Context, c githubSource, paths []sourcePath, q GitHubQuery, data *analyze.ResearchData) []sourcePath {
	top := sourceSelection(paths, q)
	if len(paths) <= sourceSample || q.Path != "" || q.Symbol != "" || (q.Language != "" && q.Language != "go") ||
		top[sourceSample-1].score > dirMatch {
		p.readSample(ctx, c, top, data)
		return top
	}
	const first = sourceSample - sampleWorkers
	p.readSample(ctx, c, top[:first], data)
	last := slices.Clone(top[first:])
	hints := siblingHints(data, parseReuseQuery(q.Query))
	for _, f := range paths[sourceSample:] {
		if hints[f.name] && f.score >= 0 && !slices.Contains(top, f) {
			last[len(last)-1] = f
			break
		}
	}
	p.readSample(ctx, c, last, data)
	return append(slices.Clone(top[:first]), last...)
}

// unreadMatches lists, in the order of found, the files that code search
// matched and the path ranking did not choose. They are read on top of its
// choice, so that neither way of choosing pushes out the other. A result only
// selects among paths that passed the tree checks.
func unreadMatches(sources, read []sourcePath, found []string) []sourcePath {
	var out []sourcePath
	for _, name := range found {
		named := func(f sourcePath) bool { return f.name == name }
		at := slices.IndexFunc(sources, named)
		if at >= 0 && !slices.ContainsFunc(read, named) && len(out) < sourceSample {
			out = append(out, sources[at])
		}
	}
	return out
}

// A format-specific package can contain generically named files. Only
// use literal extensions in the public question for this path hint.
func (q GitHubQuery) formatDirs() map[string]bool {
	if q.Symbol != "" || q.Path != "" || !strings.Contains(q.Query, ".") {
		return nil
	}
	formats := make(map[string]bool)
	for _, word := range strings.Fields(strings.ToLower(q.Query)) {
		word = strings.Trim(word, "`'\",;:().?!")
		if ext := path.Ext(word); len(ext) > minReuseTermLen && ext != word {
			formats[ext[1:]] = true
		}
	}
	return formats
}

func sourcePaths(q GitHubQuery, files []forge.SourceFile) (sources, tests []sourcePath) {
	terms := parseReuseQuery(q.Symbol + " " + q.Query)
	formats := q.formatDirs()
	preferReal := q.Symbol == "" && q.Path == "" && len(overlapTerms(terms, "mock")) == 0
	for _, f := range files {
		if !eligibleSource(f, q.Language) {
			continue
		}
		candidate := sourcePath{name: f.Path, score: pathScore(terms, f.Path)}
		if formats != nil && formats[strings.ToLower(path.Base(path.Dir(f.Path)))] {
			candidate.score += exactTermMatch
		}
		if sampleTestFile(f.Path) {
			tests = append(tests, candidate)
		} else {
			base := strings.ToLower(path.Base(f.Path))
			if preferReal && (strings.HasPrefix(base, "mock_") || strings.HasSuffix(strings.TrimSuffix(base, path.Ext(base)), "_mock")) {
				const mockPenalty = 15
				candidate.score -= mockPenalty
			}
			sources = append(sources, candidate)
		}
	}
	sortPaths(sources)
	return sources, tests
}

func eligibleSource(f forge.SourceFile, language string) bool {
	if f.Type != "blob" || (f.Mode != "100644" && f.Mode != "100755") || f.Size <= 0 || f.Size > sampleFileBytes ||
		!fs.ValidPath(f.Path) || strings.ContainsAny(f.Path, "\\\x00\r\n") || ingest.IgnoredSourcePath(f.Path) || langutil.IsGeneratedFile(f.Path) {
		return false
	}
	lang := parser.DetectLanguageFromPath(f.Path)
	return lang != "" && (language == "" || language == lang)
}

func selectTestPaths(tests []sourcePath, direct []*reuseEntry) []sourcePath {
	for i := range tests {
		for rank, e := range direct {
			if pairedTest(e.rel, tests[i].name) {
				tests[i].score += 100 - rank
				break
			}
		}
	}
	sortPaths(tests)
	return tests[:min(len(tests), testSample)]
}

func sampleTestFile(file string) bool {
	if strings.HasSuffix(file, ".go") {
		return strings.HasSuffix(file, "_test.go")
	}
	return langutil.IsTestFile("/"+file) || strings.HasSuffix(file, "Test.java") || strings.HasSuffix(file, "Test.kt")
}

func pairedTest(file, test string) bool {
	if slices.Contains(testCandidates(file), test) {
		return true
	}
	base := strings.TrimSuffix(path.Base(file), path.Ext(file))
	stem := strings.TrimSuffix(path.Base(test), path.Ext(test))
	return path.Ext(file) == path.Ext(test) && (stem == base+"Test" || stem == "test_"+strings.TrimPrefix(base, "_"))
}

// Paths decide which blobs are worth reading. Only parsed declarations can
// become examples. Keep partial token matches below full word matches.
func pathScore(q reuseQuery, file string) int {
	base := strings.ToLower(strings.TrimSuffix(path.Base(file), path.Ext(file)))
	if path.Ext(file) == ".py" {
		base = strings.TrimPrefix(base, "_")
	}
	dir := strings.ToLower(path.Dir(file))
	score := 0
	for _, term := range q.terms {
		switch {
		case base == term.stem:
			score += exactTermMatch
		case strings.Contains(base, term.stem):
			score += 7
		case len(term.stem) >= 7 && strings.Contains(base, term.stem[:6]):
			score += 4
		case strings.Contains(dir, term.stem):
			score += dirMatch
		}
	}
	for _, d := range strings.Split(dir, "/") {
		switch d {
		case "examples", "example", "benchmarks", "benchmark", "samples", "demo", "fixtures", "docs":
			score -= 15
		case "src", "internal":
			score++
		}
	}
	return score
}

func sortPaths(files []sourcePath) {
	slices.SortFunc(files, func(a, b sourcePath) int {
		return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(len(a.name), len(b.name)), strings.Compare(a.name, b.name))
	})
}

// Fetch concurrently into fixed slots. Parsing and ranking follow path
// order, independent of response order. No file is written to the checkout.
func (p *ProjectScan) readSample(ctx context.Context, c githubSource, paths []sourcePath, data *analyze.ResearchData) {
	type blob struct {
		text string
		err  error
	}
	bodies := make([]blob, len(paths))
	var group errgroup.Group
	group.SetLimit(sampleWorkers)
	for i, file := range paths {
		group.Go(func() error {
			if ctx.Err() != nil {
				return nil
			}
			bodies[i].text, bodies[i].err = c.FileAtCommit(ctx, p.Repo, p.Commit, file.name)
			return nil
		})
	}
	_ = group.Wait()
	for i, b := range bodies {
		if ctx.Err() != nil && (b.err != nil || b.text == "") {
			p.Truncated = true
			continue
		}
		name := paths[i].name
		if b.err != nil || b.text == "" || len(b.text) > sampleFileBytes || !utf8.ValidString(b.text) || strings.IndexByte(b.text, 0) >= 0 {
			p.Failed++
			if p.Issue == "" {
				p.Issue = "unreadable or oversized source"
				if b.err != nil {
					p.Issue = sourceIssue(b.err)
				}
			}
			continue
		}
		parsed, calls, err := parser.ParseFileWithCalls(name, []byte(b.text), parser.ParseOpts{Ctx: context.WithoutCancel(ctx), IncludeBody: true})
		if err != nil || parsed == nil || parsed.Error != nil {
			p.Failed++
			p.Issue = "incomplete parse"
			continue
		}
		p.Files++
		data.Files = append(data.Files, &ingest.File{Path: name, RelPath: name, Language: parsed.Language})
		data.FileSymbols[name] = parsed.Symbols
		data.FileCalls[name] = calls
	}
}
