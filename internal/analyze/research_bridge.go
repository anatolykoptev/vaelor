package analyze

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/anatolykoptev/vaelor/internal/codesearch"
	"github.com/anatolykoptev/vaelor/internal/goutil"
	"github.com/anatolykoptev/vaelor/internal/ingest"
	"github.com/anatolykoptev/vaelor/internal/langutil"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

// ResearchData is the raw analysis output consumed by the research package.
// All fields use exported types so the research package can use them directly.
type ResearchData struct {
	// Root is the resolved repository root path.
	Root string

	// Files is the full list of ingested files.
	Files []*ingest.File

	// FileSymbols maps relPath → symbols for each file.
	FileSymbols map[string][]*parser.Symbol

	// FileCalls maps relPath → call sites found by the same parse, unresolved.
	FileCalls map[string][]parser.CallSite

	// FilesOverCap counts matching files dropped by the ingest file cap.
	FilesOverCap int

	// FilesOverSize and FilesOverRepoCap count source files omitted by byte limits.
	FilesOverSize    int
	FilesOverRepoCap int

	// FileImports maps relPath → relPaths of local files it imports.
	// Built from the package-level import graph lifted to file level.
	FileImports map[string][]string

	// PkgFiles maps package dir → relPaths of files in that package.
	PkgFiles map[string][]string

	// FusedScores maps relPath → multi-signal fused score
	// (BM25F 0.5 + Personalized PageRank 0.3 + exact-match 0.2)
	// produced by prioritizeFilesWithScores. NOT raw BM25.
	FusedScores map[string]float64

	// QueryTerms are the extracted terms used for BM25F matching.
	QueryTerms []string
}

// AnalyzeForResearch ingests and parses a repository, returning the raw data
// needed by the research pipeline (symbols, import graph, BM25 scores).
// It is analogous to AnalyzeRepo but returns structured data instead of a
// rendered result, so the research package can apply its own ranking/pruning.
func AnalyzeForResearch(ctx context.Context, root, query, language, fileGlob string, includeTests, includeBody bool, deps Deps) (*ResearchData, error) {
	t0 := time.Now()
	data, parseResults, err := researchSources(ctx, root, language, fileGlob, includeTests, includeBody, deps)
	if err != nil {
		return nil, err
	}
	data.FileImports, data.PkgFiles = researchImports(root, parseResults)

	// Fused scores (BM25F + Personalized PageRank + exact-match).
	t_rank := time.Now()
	queryTerms := extractQueryTerms(query)
	_, fusedScores := prioritizeFilesWithScores(root, data.Files, parseResults, queryTerms)

	// Boost via pg_trgm symbol name matching when available.
	if deps.SymbolBooster != nil && deps.RepoKeyFunc != nil {
		repoKey := deps.RepoKeyFunc(root)
		fusedScores = BoostBySymbolNames(ctx, fusedScores, deps.SymbolBooster, repoKey, query, language)
	}
	slog.Info("research.analyze: ranking done",
		slog.String("root", root),
		slog.Int("scored_files", len(fusedScores)),
		slog.Duration("elapsed", time.Since(t_rank)))

	slog.Info("research.analyze: complete",
		slog.String("root", root),
		slog.Duration("total", time.Since(t0)))

	data.FusedScores = fusedScores
	data.QueryTerms = queryTerms
	return data, nil
}

// AnalyzeForReuse collects bodies for local comparison. Only build the
// package-to-file expansion when a caller asks about a specific origin.
// Reuse ranks declarations directly, so file ranking and boosts are unnecessary.
func AnalyzeForReuse(ctx context.Context, root, language, fileGlob string, includeTests, needImports bool, deps Deps) (*ResearchData, error) {
	data, results, err := researchSources(ctx, root, language, fileGlob, includeTests, true, deps)
	if err != nil {
		return nil, err
	}
	if needImports {
		data.FileImports, data.PkgFiles = researchImports(root, results)
	}
	return data, nil
}

func researchSources(ctx context.Context, root, language, fileGlob string, includeTests, includeBody bool, deps Deps) (*ResearchData, []fileParseResult, error) {
	var langs []string
	if language != "" {
		langs = []string{language}
	}

	t_ingest := time.Now()
	// One-shot comparison has a hard read budget. Preserve the existing
	// broad-analysis ingestion policy outside this isolated static path.
	var maxRepoBytes int64
	if deps.OneShotResearch {
		maxRepoBytes = deps.MaxRepoBytes
	}
	ir, err := ingest.IngestRepo(ctx, ingest.IngestOpts{
		Root:         root,
		Languages:    langs,
		MaxFileBytes: deps.maxFileBytes(),
		MaxRepoBytes: maxRepoBytes,
		NoCache:      deps.OneShotResearch,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("ingest: %w", err)
	}
	// IngestRepo collects file metadata and its legacy cap accepts one
	// file that crosses the total. Static comparison must not parse it.
	for maxRepoBytes > 0 && ir.TotalBytes > maxRepoBytes && len(ir.Files) > 0 {
		last := len(ir.Files) - 1
		ir.TotalBytes -= ir.Files[last].Size
		ir.Files = ir.Files[:last]
		ir.SkippedCount++
		ir.SkippedReasons["repo_oversize"]++
	}
	slog.Info("research.analyze: ingest done",
		slog.String("root", root),
		slog.Int("files", len(ir.Files)),
		slog.Duration("elapsed", time.Since(t_ingest)))

	if !includeTests {
		filtered := ir.Files[:0]
		for _, f := range ir.Files {
			if langutil.IsTestFile(f.RelPath) {
				continue
			}
			filtered = append(filtered, f)
		}
		ir.Files = filtered
	}

	if fileGlob != "" {
		filtered := ir.Files[:0]
		for _, f := range ir.Files {
			if codesearch.MatchFileGlob(f.RelPath, fileGlob) {
				filtered = append(filtered, f)
			}
		}
		ir.Files = filtered
	}

	t_parse := time.Now()
	parseResults := parseFilesParallel(ctx, ir.Files, includeBody, deps.ParseCache)
	// Cancelled workers leave unfilled slots. Never hand them to the graph or ranking stages.
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	slog.Info("research.analyze: parse done",
		slog.String("root", root),
		slog.Int("files", len(ir.Files)),
		slog.Duration("elapsed", time.Since(t_parse)))

	// File → symbols map.
	t_syms := time.Now()
	fileSymbols := make(map[string][]*parser.Symbol, len(parseResults))
	var fileCalls map[string][]parser.CallSite
	if deps.OneShotResearch {
		fileCalls = make(map[string][]parser.CallSite, len(parseResults))
	}
	for _, pr := range parseResults {
		if pr.result != nil {
			fileSymbols[pr.file.RelPath] = pr.result.Symbols
			if fileCalls != nil {
				fileCalls[pr.file.RelPath] = pr.calls
			}
		}
	}
	slog.Info("research.analyze: symbol map done",
		slog.String("root", root),
		slog.Int("files_with_symbols", len(fileSymbols)),
		slog.Duration("elapsed", time.Since(t_syms)))

	return &ResearchData{
		Root: root, Files: ir.Files, FileSymbols: fileSymbols, FileCalls: fileCalls,
		FilesOverCap:     ir.SkippedReasons["max_files"],
		FilesOverSize:    ir.SkippedReasons["oversize"],
		FilesOverRepoCap: ir.SkippedReasons["repo_oversize"],
	}, parseResults, nil
}

func researchImports(root string, parseResults []fileParseResult) (map[string][]string, map[string][]string) {
	// Package-level import graph (local packages only).
	t_graph := time.Now()
	pkgGraph := buildImportGraph(root, parseResults, false)

	// Map package dir → file relPaths.
	pkgFiles := make(map[string][]string, len(parseResults))
	filePkg := make(map[string]string, len(parseResults))
	for _, pr := range parseResults {
		pkg := goutil.PackageDir(root, pr.file.Path)
		pkgFiles[pkg] = append(pkgFiles[pkg], pr.file.RelPath)
		filePkg[pr.file.RelPath] = pkg
	}

	// Lift package graph to file-level graph.
	fileImports := make(map[string][]string, len(parseResults))
	for pkg, imports := range pkgGraph {
		for _, srcRelPath := range pkgFiles[pkg] {
			for dep := range imports {
				dstFiles := resolveToFiles(dep, pkgFiles)
				for _, dstRelPath := range dstFiles {
					if filePkg[dstRelPath] != pkg {
						fileImports[srcRelPath] = append(fileImports[srcRelPath], dstRelPath)
					}
				}
			}
		}
	}
	slog.Info("research.analyze: import graph done",
		slog.String("root", root),
		slog.Int("packages", len(pkgFiles)),
		slog.Duration("elapsed", time.Since(t_graph)))

	return fileImports, pkgFiles
}

// resolveToFiles uses the longest complete package suffix, independent of map order.
func resolveToFiles(importPath string, pkgFiles map[string][]string) []string {
	for importPath != "" {
		if files, ok := pkgFiles[importPath]; ok {
			return files
		}
		_, importPath, _ = strings.Cut(importPath, "/")
	}
	return nil
}
