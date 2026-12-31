package ingest

import (
	"bufio"
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/anatolykoptev/vaelor/internal/fsutil"
	"github.com/anatolykoptev/vaelor/internal/metricsns"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// ingestSkippedDirsTotal counts directory subtrees skipped during the walk.
// Label "dir" is the directory base name (e.g. "vendor", "node_modules").
// Cardinality: bounded by the skip-dir set (≤50 series in practice).
var ingestSkippedDirsTotal = promauto.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: metricsns.Namespace,
		Name:      "ingest_skipped_dirs_total",
		Help:      "Directory subtrees skipped during repo walk, by directory name.",
	},
	[]string{"dir"},
)

// defaultIgnoreDirs lists the directory exclusions before source-root exceptions.
// Populated at package init; may be extended via INDEX_SKIP_DIRS env.
var defaultIgnoreDirs = map[string]bool{
	".git":          true,
	".worktrees":    true, // Avoid counting other checkouts as implementations in this one.
	".claude":       true,
	"node_modules":  true,
	"vendor":        true,
	"__pycache__":   true,
	".venv":         true,
	"venv":          true,
	".env":          true,
	"dist":          true,
	"build":         true,
	".next":         true,
	".nuxt":         true,
	".svelte-kit":   true,
	".output":       true,
	".cache":        true,
	".idea":         true,
	".vscode":       true,
	".vs":           true,
	".terraform":    true,
	"Pods":          true,
	".gradle":       true,
	"target":        true,
	".tox":          true,
	".mypy_cache":   true,
	".pytest_cache": true,
	".cargo":        true,
	"zig-cache":     true,
	"zig-out":       true,
	"testdata":      true,
}

// An explicit exclusion always takes precedence over a package name.
var explicitIgnoreDirs = make(map[string]bool)

// INDEX_SKIP_DIRS is additive. Naming an output directory explicitly also
// excludes same-named packages under JVM source sets.
func init() {
	val := strings.TrimSpace(os.Getenv("INDEX_SKIP_DIRS"))
	if val == "" {
		return
	}
	for _, entry := range strings.Split(val, ",") {
		name := strings.TrimSpace(entry)
		if name != "" {
			defaultIgnoreDirs[name] = true
			explicitIgnoreDirs[name] = true
		}
	}
}

// binaryExtensions lists file extensions that are always skipped.
var binaryExtensions = map[string]bool{
	".exe":   true,
	".dll":   true,
	".so":    true,
	".dylib": true,
	".a":     true,
	".jar":   true,
	".war":   true,
	// images
	".png":  true,
	".jpg":  true,
	".jpeg": true,
	".gif":  true,
	".bmp":  true,
	".ico":  true,
	".svg":  true,
	".webp": true,
	".tiff": true,
	// audio/video
	".mp3": true,
	".mp4": true,
	".avi": true,
	".mov": true,
	".wav": true,
	// archives
	".zip": true,
	".tar": true,
	".gz":  true,
	".bz2": true,
	".xz":  true,
	".rar": true,
	".7z":  true,
	// fonts
	".woff":  true,
	".woff2": true,
	".ttf":   true,
	".eot":   true,
	// documents
	".pdf":  true,
	".doc":  true,
	".docx": true,
	".xls":  true,
	".xlsx": true,
	// databases
	".sqlite": true,
	".db":     true,
	// wasm and minified assets
	".wasm":    true,
	".min.js":  true,
	".min.css": true,
}

// generatedSuffixes lists file suffixes that indicate auto-generated code.
// These files are skipped because they add noise without useful signal.
var generatedSuffixes = []string{
	".pb.go",
	".pb.gw.go",
	"_generated.go",
	"_gen.go",
	".gen.go",
	".generated.go",
}

// generatedDirs lists directory names that contain generated/migration files
// which are typically not useful for code analysis.
var generatedDirs = map[string]bool{
	"migrations": true,
	"migration":  true,
}

// ignoreFiles lists filenames that are always skipped regardless of extension.
var ignoreFiles = map[string]bool{
	// lock files
	"package-lock.json": true,
	"yarn.lock":         true,
	"pnpm-lock.yaml":    true,
	"go.sum":            true,
	"Cargo.lock":        true,
	"Gemfile.lock":      true,
	"poetry.lock":       true,
	"composer.lock":     true,
	// dot files
	".gitignore":     true,
	".gitattributes": true,
	".editorconfig":  true,
}

// IsInertArtifact is the small subset of skipped files that cannot supply
// declarations, policy, or dependency metadata to a review. Accept basenames only.
func IsInertArtifact(name string) bool {
	switch name {
	case ".DS_Store", "Thumbs.db":
		return true
	}
	switch filepath.Ext(name) {
	case ".o", ".class", ".pyc", ".pyo":
		return true
	}
	return false
}

// binarySniffLen is how many bytes we read to detect binary content.
const binarySniffLen = 512

// IgnoredDirNames returns the alphabetically sorted list of directory names
// that the indexer skips. Used by tool handlers to surface a hint to callers
// when a symbol search returns zero results — the symbol may live in an
// excluded path on disk.
func IgnoredDirNames() []string {
	names := make([]string, 0, len(defaultIgnoreDirs)+len(generatedDirs))
	for name := range defaultIgnoreDirs {
		names = append(names, name)
	}
	for name := range generatedDirs {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// JVM source sets allow package names such as org.example.build. Only
// disambiguate output names below a source root, never a build tree that
// happens to contain a generated src/main/java directory.
func ignoredDirectory(rel string) bool {
	name := filepath.Base(rel)
	if !defaultIgnoreDirs[name] && !generatedDirs[name] {
		return false
	}
	if explicitIgnoreDirs[name] || (name != "build" && name != "target" && name != "dist") {
		return true
	}
	return !inJVMSourceSet(rel)
}

func inJVMSourceSet(rel string) bool {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	for i := 0; i+2 < len(parts); i++ {
		if parts[i] != "src" || parts[i+1] == "" {
			continue
		}
		switch parts[i+2] {
		case "java", "kotlin", "scala", "groovy":
			return true
		}
	}
	return false
}

// IgnoredSourcePath applies the walker's directory policy to a repo-relative
// file path from a Git tree without incrementing live walk metrics.
func IgnoredSourcePath(file string) bool {
	file = filepath.ToSlash(file)
	for i, ch := range file {
		if ch == '/' && ignoredDirectory(file[:i]) {
			return true
		}
	}
	return ShouldIgnoreFile(filepath.Base(file))
}

func shouldIgnoreDir(rel string) bool {
	if ignoredDirectory(rel) {
		name := filepath.Base(rel)
		ingestSkippedDirsTotal.WithLabelValues(name).Inc()
		return true
	}
	return false
}

// ShouldIgnoreFile returns true when the file should be skipped based on its
// name (exact match) or extension (binary extension list).
// It also handles compound extensions like ".min.js".
func ShouldIgnoreFile(name string) bool {
	if ignoreFiles[name] || IsInertArtifact(name) {
		return true
	}
	// Check compound extensions (.min.js, .min.css) first.
	for ext := range binaryExtensions {
		if strings.HasSuffix(name, ext) {
			return true
		}
	}
	// Skip generated code files (protobuf, codegen, etc.).
	for _, suffix := range generatedSuffixes {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}

// isBinaryData returns true when the byte slice looks like binary content.
// It inspects only the first binarySniffLen bytes for null bytes.
func isBinaryData(data []byte) bool {
	limit := len(data)
	if limit > binarySniffLen {
		limit = binarySniffLen
	}
	for _, b := range data[:limit] {
		if b == 0 {
			return true
		}
	}
	return false
}

// parseGitignore reads the .gitignore in root and returns its non-empty,
// non-comment lines as patterns.
// gitignoreMaxBytes bounds a .gitignore read.
const gitignoreMaxBytes = 1 << 20

func parseGitignore(root string) []string {
	const rel = ".gitignore"
	// The file is chosen by the checkout: read it as a bounded regular file.
	data, err := fsutil.ReadRepoFile(root, rel, gitignoreMaxBytes)
	if err != nil {
		fsutil.ReportRefusal("ingest.gitignore", rel, err)
		return nil
	}
	path := filepath.Join(root, rel)

	var patterns []string
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		patterns = append(patterns, line)
	}
	if err := scanner.Err(); err != nil {
		slog.Debug("gitignore: scanner error", slog.String("path", path), slog.Any("error", err))
	}
	return patterns
}

// matchGitignore reports whether relPath (relative to repo root) matches any
// of the given gitignore patterns.
// It uses filepath.Match for glob patterns and also tries a prefix match for
// directory-style patterns ending in "/".
func matchGitignore(relPath string, isDir bool, patterns []string) bool {
	name := filepath.Base(relPath)
	for _, pattern := range patterns {
		// Negation patterns are not supported — we only ignore.
		if strings.HasPrefix(pattern, "!") {
			continue
		}

		dirOnly := strings.HasSuffix(pattern, "/")
		if dirOnly && !isDir {
			continue
		}
		p := strings.TrimSuffix(pattern, "/")

		// Leading "/" means anchored to repo root — match only at top level.
		anchored := strings.HasPrefix(p, "/")
		if anchored {
			p = strings.TrimPrefix(p, "/")
			if ok, _ := filepath.Match(p, relPath); ok {
				return true
			}
			if isDir && strings.HasPrefix(relPath+"/", p+"/") {
				return true
			}
			continue
		}

		// Pattern with slash inside → match against full relative path.
		if strings.ContainsRune(p, '/') {
			if ok, _ := filepath.Match(p, relPath); ok {
				return true
			}
			// Also check as prefix (directory match).
			if isDir && strings.HasPrefix(relPath+"/", p+"/") {
				return true
			}
			continue
		}

		// No slash → match against the base name only.
		if ok, _ := filepath.Match(p, name); ok {
			return true
		}
	}
	return false
}
