// Package ingest handles repository ingestion: cloning remote repos, walking
// the local filesystem, filtering files by language/size/gitignore rules,
// and producing a normalized file list for downstream parsing.
package ingest

import (
	"context"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/anatolykoptev/vaelor/internal/fsutil"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

// File represents a single source file ready for parsing.
type File struct {
	// Path is the absolute path to the file on disk.
	Path string

	// RelPath is the path relative to the repository root.
	RelPath string

	// Language is the detected programming language (e.g. "go", "python").
	Language string

	// Size is the file size in bytes.
	Size int64

	// ModTime is the file modification time.
	ModTime time.Time
}

// IngestOpts controls how a repository is ingested.
type IngestOpts struct {
	// Root is the repository root directory (must already be on disk).
	Root string

	// Focus limits ingestion to files matching this glob pattern, subdirectory
	// prefix, or space-separated keywords (matched case-insensitively against
	// the relative path). Empty means ingest everything.
	Focus string

	// Languages limits ingestion to files of these languages.
	// Empty means accept all supported languages.
	Languages []string

	// MaxFileBytes skips files larger than this size. 0 means no limit.
	MaxFileBytes int64

	// MaxRepoBytes caps the total ingested source size (sum of accepted file
	// sizes). Once the cumulative total exceeds this cap, further files are
	// skipped with reason "repo_oversize" and counted in SkippedReasons. 0
	// means no limit (byte-identical to pre-cap behavior). Wired from the
	// MAX_REPO_MB env var via analyze.Deps.MaxRepoBytes.
	MaxRepoBytes int64

	// MaxFiles is the maximum number of files to keep from the walk.
	// 0 means use the walk cap (see walkFilesFromEnv).
	MaxFiles int

	// FollowSymlinks controls whether symlinks are followed.
	FollowSymlinks bool

	// ExcludeTests skips test files (*_test.go) when true.
	ExcludeTests bool

	// NoCache walks the tree without reading or filling the process cache. A
	// one-shot process never reuses an entry, and storing one hashes every file.
	NoCache bool
}

// IngestResult contains all files found after filtering.
type IngestResult struct {
	// Files is the ordered list of source files.
	Files []*File

	// Root is the repository root used for ingestion.
	Root string

	// TotalBytes is the total size of all ingested files.
	TotalBytes int64

	// SkippedCount is the number of files skipped (too large, ignored, binary).
	SkippedCount int

	// SkippedReasons tallies the number of silently-dropped files per reason.
	// Reasons: "gitignored", "test_excluded", "language_filter",
	// "oversize", "focus_excluded", "unknown_extension".
	// A file may be silently excluded (not counted in SkippedCount) for some
	// of these reasons — SkippedReasons captures all of them.
	SkippedReasons map[string]int
}

// maxWalkDepth is the maximum directory depth before descending is stopped.
const maxWalkDepth = 20

// defaultMaxWalkFiles is the default maximum number of files collected in one
// walk. Override with the MAX_WALK_FILES env var.
const defaultMaxWalkFiles = 10_000

// walkFilesFromEnv returns the walk cap: MAX_WALK_FILES when set to a positive
// integer, else defaultMaxWalkFiles (with a WARN for malformed values). Large
// monorepos exceed the default: files past the cap, in directory order, are
// dropped, so a file_glob that only matches them returns zero files.
func walkFilesFromEnv() int {
	val := strings.TrimSpace(os.Getenv("MAX_WALK_FILES"))
	if val == "" {
		return defaultMaxWalkFiles
	}
	n, err := strconv.Atoi(val)
	if err != nil || n <= 0 {
		slog.Warn("ingest: ignoring invalid MAX_WALK_FILES",
			slog.String("value", val), slog.Int("default", defaultMaxWalkFiles))
		return defaultMaxWalkFiles
	}
	return n
}

// effectiveMaxFiles returns the file cap for a walk. optsMaxFiles<=0 means
// use the walk cap; otherwise it caps to the requested value (not
// exceeding the safe default when the caller asks for more).
func effectiveMaxFiles(optsMaxFiles int) int {
	walkCap := walkFilesFromEnv()
	if optsMaxFiles > 0 && optsMaxFiles < walkCap {
		return optsMaxFiles
	}
	return walkCap
}

// LiveWorktree enables request-time discovery of saved edits and new files.
// A local editor session has no external indexer to invalidate its caches.
func LiveWorktree() bool { return fsutil.LiveWorktree() }

// IngestRepo walks a local repository directory and returns all source files
// that match the given options.
//
// It does NOT read file contents — content loading happens at the parse stage.
//
// Results are cached at the process level (5-min TTL + content-hash
// invalidation) so that multiple tool calls against the same repo in one
// session don't re-walk the filesystem. The cache key includes root + all
// IngestOpts fields that affect the result (Focus, Languages, MaxFileBytes,
// MaxFiles, FollowSymlinks, ExcludeTests). See issue #464.
func IngestRepo(ctx context.Context, opts IngestOpts) (*IngestResult, error) {
	root := filepath.Clean(opts.Root)

	if opts.NoCache || LiveWorktree() {
		return walkRepo(ctx, root, opts)
	}
	key := cacheKey(root, opts)
	if cached := ingestCache.get(key, root); cached != nil {
		slog.Debug("ingest: cache hit", slog.String("root", root), slog.Int("files", len(cached.Files)))
		return cached, nil
	}
	result, err := walkRepo(ctx, root, opts)
	if err == nil {
		ingestCache.put(key, result, root)
	}
	return result, err
}

func walkRepo(ctx context.Context, root string, opts IngestOpts) (*IngestResult, error) {
	slog.Info("ingest: starting repo walk",
		slog.String("root", root),
		slog.String("skip_dirs", strings.Join(IgnoredDirNames(), ",")),
	)
	gitignorePatterns := parseGitignore(root)

	result := &IngestResult{Root: root, SkippedReasons: make(map[string]int)}
	maxFiles := effectiveMaxFiles(opts.MaxFiles)

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // skip inaccessible entries without aborting
		}

		if ctx.Err() != nil {
			return ctx.Err()
		}

		relPath, _ := filepath.Rel(root, path)

		if d.IsDir() {
			return handleDir(relPath, gitignorePatterns)
		}

		// Skip symlinks unless explicitly requested.
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}

		skipped, reason, file := handleFile(relPath, path, d, opts, gitignorePatterns)
		if reason != "" {
			result.SkippedReasons[reason]++
		}
		if skipped {
			result.SkippedCount++
			return nil
		}
		if file == nil {
			return nil
		}

		result.addFile(file, maxFiles, opts.MaxRepoBytes)
		return nil
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}

func (result *IngestResult) addFile(file *File, maxFiles int, maxBytes int64) {
	if maxBytes > 0 && result.TotalBytes > maxBytes {
		result.SkippedReasons["repo_oversize"]++
		result.SkippedCount++
		return
	}
	if len(result.Files) < maxFiles {
		result.Files = append(result.Files, file)
		result.TotalBytes += file.Size
	} else {
		result.SkippedReasons["max_files"]++
	}
}

// handleDir decides whether a directory should be skipped entirely.
func handleDir(relPath string, patterns []string) error {
	if relPath == "." {
		return nil
	}
	if shouldIgnoreDir(relPath) || matchGitignore(relPath, true, patterns) {
		return filepath.SkipDir
	}
	depth := strings.Count(relPath, string(filepath.Separator))
	if depth >= maxWalkDepth {
		return filepath.SkipDir
	}
	return nil
}

// handleFile processes a single regular file entry.
// Returns (skipped bool, reason string, f *File):
//   - skipped=true when the file should be counted in SkippedCount (gitignored, oversize)
//   - reason is always non-empty when the file is dropped for any reason
//   - (false, "", *File) when the file is accepted for ingestion
func handleFile(relPath, absPath string, d fs.DirEntry, opts IngestOpts, patterns []string) (skipped bool, reason string, f *File) {
	name := d.Name()

	if ShouldIgnoreFile(name) || matchGitignore(relPath, false, patterns) {
		slog.Debug("ingest: file skipped", slog.String("path", relPath), slog.String("reason", "gitignored"))
		return true, "gitignored", nil
	}

	if opts.ExcludeTests && strings.HasSuffix(name, "_test.go") {
		slog.Debug("ingest: file skipped", slog.String("path", relPath), slog.String("reason", "test_excluded"))
		return false, "test_excluded", nil
	}

	lang := DetectLanguage(name)
	if lang == "" {
		slog.Debug("ingest: file skipped", slog.String("path", relPath), slog.String("reason", "unknown_extension"))
		return false, "unknown_extension", nil
	}
	if len(opts.Languages) > 0 && !containsString(opts.Languages, lang) {
		slog.Debug("ingest: file skipped", slog.String("path", relPath), slog.String("reason", "language_filter"))
		return false, "language_filter", nil
	}

	info, _ := d.Info()
	size := int64(0)
	modTime := time.Time{}
	if info != nil {
		size = info.Size()
		modTime = info.ModTime()
	}

	if opts.MaxFileBytes > 0 && size > opts.MaxFileBytes {
		slog.Debug("ingest: file skipped", slog.String("path", relPath), slog.String("reason", "oversize"),
			slog.Int64("size", size), slog.Int64("max", opts.MaxFileBytes))
		return true, "oversize", nil
	}

	if opts.Focus != "" && !MatchFocus(opts.Focus, relPath) {
		slog.Debug("ingest: file skipped", slog.String("path", relPath), slog.String("reason", "focus_excluded"))
		return false, "focus_excluded", nil
	}

	return false, "", &File{
		Path:     absPath,
		RelPath:  relPath,
		Language: lang,
		Size:     size,
		ModTime:  modTime,
	}
}

// MatchFocus reports whether relPath is selected by focus: every keyword of a
// keyword focus, otherwise a glob match or a path prefix.
func MatchFocus(focus, relPath string) bool {
	if IsKeywordFocus(focus) {
		return MatchKeywords(focus, relPath)
	}
	matched, _ := filepath.Match(focus, relPath)
	return matched || strings.HasPrefix(relPath, focus)
}

// IsKeywordFocus returns true when focus looks like a keyword query
// rather than a path or glob pattern. Heuristic: contains multiple keywords
// separated by spaces or commas.
func IsKeywordFocus(focus string) bool {
	return len(splitFocus(focus)) > 1
}

// splitFocus normalizes commas to spaces and returns whitespace-separated keywords.
func splitFocus(focus string) []string {
	normalized := strings.ReplaceAll(focus, ",", " ")
	return strings.Fields(normalized)
}

// MatchKeywords checks whether ALL keywords (space- or comma-separated) appear
// somewhere in the relPath (case-insensitive). Keywords match against
// directory names and file name components.
func MatchKeywords(focus, relPath string) bool {
	keywords := splitFocus(focus)
	if len(keywords) == 0 {
		return false
	}
	lower := strings.ToLower(relPath)
	for _, kw := range keywords {
		if !strings.Contains(lower, strings.ToLower(kw)) {
			return false
		}
	}
	return true
}

// containsString reports whether slice contains s (case-sensitive).
func containsString(slice []string, s string) bool {
	for _, v := range slice {
		if v == s {
			return true
		}
	}
	return false
}

// DetectLanguage returns the programming language for the given filename
// based on its extension. Delegates to parser.DetectLanguageFromPath so
// there is a single source of truth — the handler registry.
func DetectLanguage(filename string) string {
	return parser.DetectLanguageFromPath(filename)
}

// CountSourceFiles returns the number of files with a detected language.
func CountSourceFiles(files []*File) int {
	n := 0
	for _, f := range files {
		if f.Language != "" {
			n++
		}
	}
	return n
}
