package freshness

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/anatolykoptev/vaelor/internal/fsutil"
)

// skipDirs contains directory names to skip during manifest discovery.
var skipDirs = map[string]bool{
	"vendor":       true,
	"node_modules": true,
	".git":         true,
	"testdata":     true,
	"target":       true,
}

// manifestMaxBytes bounds a manifest or lockfile read. Real ones are well under
// this; Cargo.lock of a large workspace is the biggest at a few MiB.
const manifestMaxBytes = 8 << 20

// manifestParsers maps manifest filenames to their parsers.
var manifestParsers = map[string]func([]byte) ManifestInfo{
	"go.mod":           ParseGoMod,
	"package.json":     ParsePackageJSON,
	"pyproject.toml":   ParsePyProject,
	"requirements.txt": ParseRequirementsTxt,
	"Cargo.toml":       ParseCargoTomlFreshness,
	"pom.xml":          ParsePomXML,
	"Gemfile":          ParseGemfile,
}

// DiscoverManifests walks a directory tree and parses all recognized manifests.
func DiscoverManifests(root string) []ManifestInfo {
	var manifests []ManifestInfo

	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}

		if d.IsDir() {
			if skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		parser := findParser(d.Name())
		if parser == nil {
			return nil
		}

		info := parseManifestFile(path, root, parser)
		if info != nil {
			manifests = append(manifests, *info)
		}
		return nil
	})

	return manifests
}

// findParser returns the parser for a given filename, or nil if not recognized.
func findParser(name string) func([]byte) ManifestInfo {
	if p, ok := manifestParsers[name]; ok {
		return p
	}
	// Match .csproj files by extension.
	if strings.HasSuffix(name, ".csproj") {
		return ParseCsproj
	}
	return nil
}

// parseManifestFile reads and parses a single manifest file.
func parseManifestFile(path, root string, parser func([]byte) ManifestInfo) *ManifestInfo {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return nil
	}
	data, err := fsutil.ReadRepoFile(root, rel, manifestMaxBytes)
	if err != nil {
		fsutil.ReportRefusal("freshness.manifest", rel, err)
		return nil
	}

	info := parser(data)

	// For Cargo.toml, enrich dependency versions from Cargo.lock if present.
	if filepath.Base(path) == "Cargo.toml" {
		enrichFromCargoLock(root, path, info.Dependencies)
	}

	info.ManifestPath = rel

	return &info
}

// enrichFromCargoLock finds Cargo.lock by walking up from Cargo.toml directory
// (Cargo workspaces place Cargo.lock at the workspace root, not next to members).
func enrichFromCargoLock(root, cargoTomlPath string, deps []Dependency) {
	cloneRoot := cloneRootOf(root)
	lockRel := findCargoLock(root, filepath.Dir(cargoTomlPath))
	if lockRel == "" {
		return
	}
	lockData, err := fsutil.ReadRepoFile(cloneRoot, lockRel, manifestMaxBytes)
	if err != nil {
		fsutil.ReportRefusal("freshness.cargo_lock", lockRel, err)
		return
	}
	resolved := ParseCargoLock(lockData)
	EnrichWithCargoLock(deps, resolved)
}

// realPath returns p with symlinks resolved, or p itself when that fails. The
// clone-root search ascends by path components, which only names the real
// parent directories once no component is a symlink.
func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// cloneRootOf walks up from root (symlinks resolved) for the nearest directory
// containing a .git entry (a directory, or a file for worktrees/submodules) and
// returns it. When no checkout ancestor exists, it returns the resolved root.
func cloneRootOf(root string) string {
	root = realPath(root)
	dir := filepath.Clean(root)
	for {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return root
		}
		dir = parent
	}
}

// findCargoLock walks up from dir looking for Cargo.lock (max 5 levels) and
// returns its path relative to the clone root (see cloneRootOf; it is the
// path ReadRepoFile takes against that root). The walk never leaves the clone
// root: a lockfile above it belongs to something else. Only a regular file
// counts: a Cargo.lock that exists but is a symlink or other non-regular file
// is refused (counted and logged) and ends the search.
func findCargoLock(root, dir string) string {
	cloneRoot := cloneRootOf(root)
	dir = realPath(dir)
	for range 5 {
		rel, err := filepath.Rel(cloneRoot, filepath.Join(dir, "Cargo.lock"))
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return ""
		}
		if fi, err := os.Lstat(filepath.Join(cloneRoot, rel)); err == nil {
			if fi.Mode().IsRegular() {
				return rel
			}
			fsutil.ReportRefusal("freshness.cargo_lock", rel, fmt.Errorf("%w: %s", fsutil.ErrNotRegular, rel))
			return ""
		}
		if filepath.Clean(dir) == filepath.Clean(cloneRoot) {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return ""
}

// CollectDeps flattens all dependencies from multiple manifests into a single slice.
func CollectDeps(manifests []ManifestInfo) []Dependency {
	var deps []Dependency
	for _, m := range manifests {
		deps = append(deps, m.Dependencies...)
	}
	return deps
}
