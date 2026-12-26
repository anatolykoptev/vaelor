package review

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/anatolykoptev/vaelor/internal/ingest"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

const (
	revisionFileMaxBytes = 2 << 20 // largest source blob parsed for a comparison
	lsTreeBatch          = 200     // paths per git ls-tree call, keeps argv small
	maxNamedFailures     = 5       // unreadable files named in the warning
	gitSymlinkMode       = "120000"
)

// blobRef is one regular file recorded in a revision's tree.
type blobRef struct {
	sha  string
	size int
}

// resolveRevision pins ref to an object ID, so the diff and the file reads see
// the same tree even if the ref moves during the review.
func resolveRevision(ctx context.Context, input DeltaInput, ref string) (string, error) {
	if strings.HasPrefix(ref, "-") {
		return "", fmt.Errorf("invalid ref %q", ref)
	}
	out, err := GitExecRewrite(ctx, input.Root, input.PathRewrite, "rev-parse", "--verify", ref)
	if err != nil {
		return "", fmt.Errorf("resolve ref %q: %w", ref, err)
	}
	return strings.TrimSpace(out), nil
}

// compareRevisions parses every changed source file at input.Base and
// input.Head (both already resolved) and returns the declarations that differ.
// A file that cannot be read or parsed at either revision is left out and named
// in the warning: a one-sided comparison would report false additions or
// removals.
func compareRevisions(ctx context.Context, input DeltaInput, analysisRoot string, diffs []FileDiff) ([]ChangedSymbol, []string, error) {
	files := comparableFiles(diffs, input.Language)
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = f.Path
	}
	base, err := listBlobs(ctx, input, input.Base, paths)
	if err != nil {
		return nil, nil, err
	}
	head, err := listBlobs(ctx, input, input.Head, paths)
	if err != nil {
		return nil, nil, err
	}

	var changed []ChangedSymbol
	var failed []string
	for _, f := range files {
		file := filepath.Join(analysisRoot, filepath.FromSlash(f.Path))
		before, err := revisionSymbols(ctx, input, base, f.Path, file)
		var after []*parser.Symbol
		if err == nil {
			after, err = revisionSymbols(ctx, input, head, f.Path, file)
		}
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s (%s)", f.Path, strings.TrimSpace(err.Error())))
			continue
		}
		changed = append(changed, diffFileSymbols(before, after, f)...)
	}
	return collapseGoMoves(changed), unreadWarning(failed), nil
}

// comparableFiles keeps changed files the indexer would parse: a known
// language, matching the optional filter, outside the ignored directories.
func comparableFiles(diffs []FileDiff, language string) []FileDiff {
	ignored := ingest.IgnoredDirNames()
	var out []FileDiff
	for _, d := range diffs {
		lang := parser.DetectLanguageFromPath(d.Path)
		if lang == "" || (language != "" && lang != language) || ingest.ShouldIgnoreFile(filepath.Base(d.Path)) {
			continue
		}
		segments := strings.Split(d.Path, "/")
		if slices.ContainsFunc(segments[:len(segments)-1], func(dir string) bool {
			return slices.Contains(ignored, dir)
		}) {
			continue
		}
		out = append(out, d)
	}
	return out
}

// listBlobs maps each path that is a regular file at rev to its blob. A path
// missing from the result does not exist there, which is distinct from a
// failed read.
func listBlobs(ctx context.Context, input DeltaInput, rev string, paths []string) (map[string]blobRef, error) {
	blobs := make(map[string]blobRef, len(paths))
	for batch := range slices.Chunk(paths, lsTreeBatch) {
		args := append([]string{"--literal-pathspecs", "ls-tree", "-l", "-z", "--full-tree", rev, "--"}, batch...)
		out, err := GitExecRewrite(ctx, input.Root, input.PathRewrite, args...)
		if err != nil {
			return nil, fmt.Errorf("list files at %s: %w", rev, err)
		}
		for _, entry := range strings.Split(out, "\x00") {
			// Entry: "<mode> <type> <sha> <size>\t<path>".
			meta, path, ok := strings.Cut(entry, "\t")
			var mode, kind, sha, size string
			if !ok || !cutFields(meta, &mode, &kind, &sha, &size) || kind != "blob" || mode == gitSymlinkMode {
				continue
			}
			n, err := strconv.Atoi(size)
			if err != nil {
				return nil, fmt.Errorf("size of %s at %s: %w", path, rev, err)
			}
			blobs[path] = blobRef{sha: sha, size: n}
		}
	}
	return blobs, nil
}

// cutFields stores the whitespace-separated fields of s, reporting whether
// their number matches dst.
func cutFields(s string, dst ...*string) bool {
	fields := strings.Fields(s)
	if len(fields) != len(dst) {
		return false
	}
	for i, f := range fields {
		*dst[i] = f
	}
	return true
}

// revisionSymbols parses path from one revision. A path absent there has no
// symbols. file is the absolute path recorded on them.
func revisionSymbols(ctx context.Context, input DeltaInput, blobs map[string]blobRef, path, file string) ([]*parser.Symbol, error) {
	blob, ok := blobs[path]
	if !ok {
		return nil, nil
	}
	if blob.size > revisionFileMaxBytes {
		return nil, fmt.Errorf("%d bytes exceeds the %d byte limit", blob.size, revisionFileMaxBytes)
	}
	src, err := GitExecRewrite(ctx, input.Root, input.PathRewrite, "cat-file", "blob", blob.sha)
	if err != nil {
		return nil, fmt.Errorf("read blob: %w", err)
	}
	parsed, err := parser.ParseFile(file, []byte(src), parser.ParseOpts{Ctx: ctx, IncludeBody: true})
	if err != nil {
		return nil, err
	}
	return parsed.Symbols, nil
}

func unreadWarning(failed []string) []string {
	if len(failed) == 0 {
		return nil
	}
	named := failed[:min(len(failed), maxNamedFailures)]
	return []string{fmt.Sprintf("changed_symbols omits %d changed file(s) that could not be compared: %s",
		len(failed), strings.Join(named, "; "))}
}
