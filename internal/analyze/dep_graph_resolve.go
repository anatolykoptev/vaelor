package analyze

import (
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/anatolykoptev/vaelor/internal/goutil"
	"github.com/anatolykoptev/vaelor/internal/importresolve"
	"github.com/anatolykoptev/vaelor/internal/ingest"
)

// parsedImportGraph is one freshly parsed level of the dependency walk.
// localEdges names only the edges proven to stay inside the repository. The
// walk must use this proof rather than pkgFiles[dep]: an external bare import
// can have the same spelling as a local directory ("react" beside react/).
type parsedImportGraph struct {
	graph      importGraph
	localEdges map[string]map[string]struct{}
}

// depGraphImportResolver resolves package imports with language-specific
// rules. importresolve.Resolver remains the shared implementation for relative
// JS/TS imports and package.json/$lib aliases; Python and Rust have different
// local-module syntaxes and are resolved here against the repository tree.
type depGraphImportResolver struct {
	root       string
	rootPkg    string
	pkgDirs    map[string]struct{}
	fileSet    map[string]struct{}
	extsByDir  map[string]map[string]bool
	modules    map[string]string
	probeDisk  bool
	jsResolver *importresolve.Resolver

	fileCache   map[string]bool
	dirCache    map[string]bool
	dirExtCache map[string]bool
}

func newDepGraphImportResolver(root string, files []*ingest.File, probeDisk bool) *depGraphImportResolver {
	pkgDirs := make(map[string]struct{})
	fileSet := make(map[string]struct{}, len(files))
	extsByDir := make(map[string]map[string]bool)
	for _, f := range files {
		dir := filepath.Dir(f.RelPath)
		pkgDirs[dir] = struct{}{}
		fileSet[filepath.Clean(f.RelPath)] = struct{}{}
		if extsByDir[dir] == nil {
			extsByDir[dir] = make(map[string]bool)
		}
		extsByDir[dir][filepath.Ext(f.RelPath)] = true
	}
	modules := goModuleDirs(root, pkgDirs)
	aliasCfg := importresolve.BuildConfig(root)
	resolver := &depGraphImportResolver{
		root:        root,
		rootPkg:     goutil.PackageDir(root, filepath.Join(root, "file")),
		pkgDirs:     pkgDirs,
		fileSet:     fileSet,
		extsByDir:   extsByDir,
		modules:     modules,
		probeDisk:   probeDisk,
		fileCache:   make(map[string]bool),
		dirCache:    make(map[string]bool),
		dirExtCache: make(map[string]bool),
	}
	// The shared resolver normally sees every indexed file. dep_graph can still
	// prove a local relative import when the capped walk omitted that file.
	aliasCfg.FileExists = resolver.repoFile
	resolver.jsResolver = importresolve.New(pkgDirs, fileSet, aliasCfg)
	return resolver
}

// resolveGraph renames local imports to the directory that keys the target
// package in the graph. External imports keep their spelling, and only the
// proven-local edge set may feed the focused walk.
func (r *depGraphImportResolver) resolveGraph(graph importGraph, imports importMetadata) parsedImportGraph {
	out := make(importGraph, len(graph))
	local := make(map[string]map[string]struct{}, len(graph))
	for pkg, deps := range graph {
		out[pkg] = make(map[string]struct{}, len(deps))
		for dep := range deps {
			dirs, resolved := r.localDirs(dep, pkg, imports[pkg][dep])
			if !resolved {
				if dep != pkg {
					out[pkg][dep] = struct{}{}
				}
				continue
			}
			for _, dir := range dirs {
				if dir == "." {
					dir = r.rootPkg
				}
				if local[pkg] == nil {
					local[pkg] = make(map[string]struct{})
				}
				local[pkg][dir] = struct{}{}
				if dir != pkg {
					out[pkg][dir] = struct{}{}
				}
			}
		}
	}
	return parsedImportGraph{graph: out, localEdges: local}
}

func (r *depGraphImportResolver) localDirs(dep, pkg string, info *importInfo) ([]string, bool) {
	actualPkg := r.actualPkgDir(pkg)
	handled := false
	seen := make(map[string]struct{})
	var dirs []string
	add := func(dir string, ok bool) {
		if !ok {
			return
		}
		if _, dup := seen[dir]; dup {
			return
		}
		seen[dir] = struct{}{}
		dirs = append(dirs, dir)
	}

	var languages map[string]struct{}
	if info != nil {
		languages = info.languages
	}
	if _, ok := languages["python"]; ok {
		handled = true
		add(r.localPythonImport(dep, actualPkg))
	}
	if _, ok := languages["rust"]; ok {
		handled = true
		if strings.HasPrefix(dep, "super::") && info != nil && len(info.rustSuperBases) > 0 {
			for base := range info.rustSuperBases {
				add(r.localRustSuperImport(dep, base))
			}
		} else {
			add(r.localRustImport(dep, actualPkg))
		}
	}
	if isJSImportLanguage(languages) {
		handled = true
		add(r.localJSImport(dep, actualPkg))
	}
	if handled {
		return dirs, len(dirs) > 0
	}

	// Go and the remaining languages keep the historical conservative rule:
	// relative imports resolved by the shared resolver, or imports proven local
	// by a go.mod module path. Bare non-Go imports do not use suffix matching.
	if strings.HasPrefix(dep, "./") || strings.HasPrefix(dep, "../") {
		add(r.jsResolver.Resolve(dep, actualPkg))
		return dirs, len(dirs) > 0
	}
	add(resolveGoModuleImport(dep, r.modules))
	return dirs, len(dirs) > 0
}

func isJSImportLanguage(langs map[string]struct{}) bool {
	for _, lang := range []string{"typescript", "javascript", "svelte", "astro", "vue"} {
		if _, ok := langs[lang]; ok {
			return true
		}
	}
	return false
}

func (r *depGraphImportResolver) actualPkgDir(pkg string) string {
	if pkg == r.rootPkg {
		return "."
	}
	return pkg
}

// localJSImport resolves only imports whose syntax or configuration proves
// them local. A bare JS/TS package name stays external even when a same-named
// top-level directory exists; tsconfig paths are not parsed anywhere in this
// repository and therefore remain unresolved.
func (r *depGraphImportResolver) localJSImport(dep, pkg string) (string, bool) {
	if strings.HasPrefix(dep, "./") || strings.HasPrefix(dep, "../") ||
		dep == "$lib" || strings.HasPrefix(dep, "$lib/") ||
		strings.HasPrefix(dep, "@") || strings.HasPrefix(dep, "virtual:") {
		return r.jsResolver.Resolve(dep, pkg)
	}
	return "", false
}

// localPythonImport resolves dotted and relative Python module imports. A
// top-level Python package imported by its bare name is local when that
// package exists in the repository.
func (r *depGraphImportResolver) localPythonImport(dep, pkg string) (string, bool) {
	if dep == "" {
		return "", false
	}
	var rel string
	if strings.HasPrefix(dep, ".") {
		dots := len(dep) - len(strings.TrimLeft(dep, "."))
		rest := strings.TrimLeft(dep, ".")
		base := filepath.Clean(pkg)
		for range dots - 1 {
			base = filepath.Dir(base)
		}
		if rest == "" {
			rel = base
		} else {
			rel = filepath.Join(base, pythonModulePath(rest))
		}
	} else {
		rel = pythonModulePath(dep)
	}
	return r.pythonModuleDir(rel)
}

func pythonModulePath(module string) string {
	return filepath.FromSlash(strings.ReplaceAll(module, ".", "/"))
}

// pythonModuleDir maps a module path to the graph's package directory: the
// directory itself for a package, or the containing directory for a module
// file. Directory probing is confined to root, so it can also name packages
// whose files were not listed because the ingest walk hit its cap.
func (r *depGraphImportResolver) pythonModuleDir(rel string) (string, bool) {
	rel = filepath.Clean(rel)
	if !filepath.IsLocal(rel) {
		return "", false
	}
	if r.repoDir(rel) && r.dirHasExt(rel, ".py") {
		return rel, true
	}
	if r.repoFile(rel + ".py") {
		return filepath.Dir(rel), true
	}
	return "", false
}

// localRustImport resolves crate:: and super:: module paths. Bare Rust use
// paths name external crates in current Rust, so a same-named local directory
// is not proof of a local dependency.
func (r *depGraphImportResolver) localRustImport(dep, pkg string) (string, bool) {
	if strings.HasPrefix(dep, "super::") {
		return r.localRustSuperImport(dep, filepath.Dir(pkg))
	}
	if !strings.HasPrefix(dep, "crate::") {
		return "", false
	}
	crateRoot, ok := r.rustCrateRoot(pkg)
	if !ok {
		return "", false
	}
	return r.rustModuleDir(crateRoot, strings.TrimPrefix(dep, "crate::"))
}

// localRustSuperImport resolves a super:: path from base, the directory the
// first super names for the file that declared the import.
func (r *depGraphImportResolver) localRustSuperImport(dep, base string) (string, bool) {
	rest := strings.TrimPrefix(dep, "super::")
	for strings.HasPrefix(rest, "super::") {
		base = filepath.Dir(base)
		rest = strings.TrimPrefix(rest, "super::")
	}
	return r.rustModuleDir(base, rest)
}

// rustCrateRoot finds the nearest ancestor containing lib.rs or main.rs. This
// covers the conventional src/lib.rs layout and nested workspace crates
// without parsing Cargo.toml target overrides.
func (r *depGraphImportResolver) rustCrateRoot(pkg string) (string, bool) {
	for dir := filepath.Clean(pkg); ; dir = filepath.Dir(dir) {
		if r.repoFile(filepath.Join(dir, "lib.rs")) || r.repoFile(filepath.Join(dir, "main.rs")) {
			return dir, true
		}
		if dir == "." {
			break
		}
	}
	return "", false
}

// rustModuleDir resolves the longest existing module prefix. use paths often
// continue past the module into a type or function (crate::db::Store), which
// filesystem probing cannot distinguish from a module by syntax alone.
func (r *depGraphImportResolver) rustModuleDir(base, module string) (string, bool) {
	parts := strings.Split(module, "::")
	for length := len(parts); length > 0; length-- {
		cand := filepath.Clean(base)
		valid := true
		for _, part := range parts[:length] {
			if part == "" || part == "." || part == ".." {
				valid = false
				break
			}
			cand = filepath.Join(cand, part)
		}
		if !valid {
			continue
		}
		if r.repoFile(cand + ".rs") {
			return filepath.Dir(cand), true
		}
		if r.repoFile(filepath.Join(cand, "mod.rs")) {
			return cand, true
		}
		if r.repoDir(cand) && r.dirHasExt(cand, ".rs") {
			return cand, true
		}
	}
	return "", false
}

func (r *depGraphImportResolver) repoFile(rel string) bool {
	rel = filepath.Clean(rel)
	if _, ok := r.fileSet[rel]; ok {
		return true
	}
	if !r.probeDisk {
		return false
	}
	if ok, cached := r.fileCache[rel]; cached {
		return ok
	}
	info, ok := r.lstat(rel)
	ok = ok && info.Mode().IsRegular()
	r.fileCache[rel] = ok
	return ok
}

func (r *depGraphImportResolver) repoDir(rel string) bool {
	rel = filepath.Clean(rel)
	if _, ok := r.pkgDirs[rel]; ok {
		return true
	}
	if !r.probeDisk {
		return false
	}
	if ok, cached := r.dirCache[rel]; cached {
		return ok
	}
	info, ok := r.lstat(rel)
	ok = ok && info.IsDir()
	r.dirCache[rel] = ok
	return ok
}

func (r *depGraphImportResolver) lstat(rel string) (os.FileInfo, bool) {
	if !filepath.IsLocal(rel) {
		return nil, false
	}
	root, err := os.OpenRoot(r.root)
	if err != nil {
		return nil, false
	}
	defer root.Close()
	info, err := root.Lstat(rel)
	return info, err == nil
}

// dirHasExt reports whether a repository directory directly contains a regular
// source file with ext. Ingested files answer first; the disk fallback is what
// lets a capped walk still prove that the directory is a source package.
func (r *depGraphImportResolver) dirHasExt(dir, ext string) bool {
	dir = filepath.Clean(dir)
	if exts := r.extsByDir[dir]; exts[ext] {
		return true
	}
	if !r.probeDisk {
		return false
	}
	key := dir + "\x00" + ext
	if ok, cached := r.dirExtCache[key]; cached {
		return ok
	}
	ok := r.scanDirForExt(dir, ext)
	r.dirExtCache[key] = ok
	return ok
}

func (r *depGraphImportResolver) scanDirForExt(dir, ext string) bool {
	if !filepath.IsLocal(dir) {
		return false
	}
	root, err := os.OpenRoot(r.root)
	if err != nil {
		return false
	}
	defer root.Close()
	d, err := root.Open(dir)
	if err != nil {
		return false
	}
	defer d.Close()

	// A package directory is small in practice; cap the scan so a hostile huge
	// directory cannot make import resolution unbounded.
	for read := 0; read < 1024; {
		entries, err := d.ReadDir(128)
		for _, entry := range entries {
			read++
			if entry.Type().IsRegular() && filepath.Ext(entry.Name()) == ext {
				return true
			}
		}
		if err == io.EOF {
			return false
		}
		if err != nil {
			return false
		}
	}
	return false
}
