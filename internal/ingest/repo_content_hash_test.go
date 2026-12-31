package ingest

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestRepoContentHash_SizeSensitive verifies that two files identical in their
// first 4KB but differing in SIZE produce different repo content hashes.
// This is the #592 review MAJOR (correctness) fix: the old hash folded only
// {relpath, first-4KB-sha} — an in-place edit past byte 4096, or a
// truncate/append leaving the first 4KB intact, yielded the SAME hash, so a
// stale graph was judged fresh. Folding size catches append/truncate/tail-edits
// cheaply (size comes from DirEntry.Info, no extra content read).
//
// RED before the fix: RepoContentHash folds only the first-4KB digest; two
// files with identical first 4KB but different sizes produce the same hash →
// test fails. GREEN after: size is folded into each entry's digest.
func TestRepoContentHash_SizeSensitive(t *testing.T) {
	t.Parallel()

	// Build a 8KB payload whose first 4KB are identical across both files;
	// only the tail differs (simulates an append/edit past byte 4096).
	head := make([]byte, 4096)
	for i := range head {
		head[i] = byte(i % 256)
	}

	dirA := t.TempDir()
	if err := os.WriteFile(filepath.Join(dirA, "big.go"), append(append([]byte{}, head...), []byte("AAAA-tail")...), 0o644); err != nil {
		t.Fatalf("write A: %v", err)
	}

	dirB := t.TempDir()
	if err := os.WriteFile(filepath.Join(dirB, "big.go"), append(append([]byte{}, head...), []byte("BBBB-longer-tail")...), 0o644); err != nil {
		t.Fatalf("write B: %v", err)
	}

	hA := RepoContentHash(dirA)
	hB := RepoContentHash(dirB)
	if hA == hB {
		t.Fatalf("RepoContentHash not size-sensitive: two files identical in first 4KB but different sizes produced the same hash %q", hA)
	}
}

// TestRepoContentHash_TruncateDetected verifies that truncating a file (leaving
// the first 4KB intact) changes the hash — the append/truncate half of the
// MAJOR (correctness) fix.
func TestRepoContentHash_TruncateDetected(t *testing.T) {
	t.Parallel()

	head := make([]byte, 4096)
	for i := range head {
		head[i] = byte(i % 256)
	}

	dir := t.TempDir()
	fpath := filepath.Join(dir, "big.go")
	if err := os.WriteFile(fpath, append(append([]byte{}, head...), []byte("tail-bytes-that-make-it-8KB-ish-extra-content")...), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	hBefore := RepoContentHash(dir)

	// Truncate to 4KB — first 4KB (the only chunk the old hash read) are
	// unchanged, but the size drops.
	if err := os.Truncate(fpath, 4096); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	hAfter := RepoContentHash(dir)

	if hBefore == hAfter {
		t.Fatalf("RepoContentHash did not detect truncate: hash unchanged %q after truncating a file whose first 4KB were preserved", hBefore)
	}
}

// TestRepoContentHash_IgnoresIgnoreDirs verifies that files under an
// ignore-dir (node_modules) do NOT affect the repo content hash. This is the
// #592 review MAJOR (perf+correctness) fix: the old walk skipped only
// dotfiles, so vendored/node_modules files drove source-graph freshness and
// were opened+read on every AGE tool call. Reusing ingest's defaultIgnoreDirs
// means vendored files no longer drive freshness.
//
// RED before the fix: RepoContentHash descends into node_modules, so adding a
// file there changes the hash → test fails. GREEN after: node_modules is
// skipped, hash is stable.
func TestRepoContentHash_IgnoresIgnoreDirs(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	hBefore := RepoContentHash(dir)

	// Add a file under node_modules — must not change the hash.
	if err := os.MkdirAll(filepath.Join(dir, "node_modules", "pkg"), 0o755); err != nil {
		t.Fatalf("mkdir node_modules: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "node_modules", "pkg", "index.js"), []byte("module.exports = 1\n"), 0o644); err != nil {
		t.Fatalf("write node_modules file: %v", err)
	}
	// Also add under vendor — another defaultIgnoreDirs entry.
	if err := os.MkdirAll(filepath.Join(dir, "vendor"), 0o755); err != nil {
		t.Fatalf("mkdir vendor: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "vendor", "v.go"), []byte("package vendor\n"), 0o644); err != nil {
		t.Fatalf("write vendor file: %v", err)
	}

	hAfter := RepoContentHash(dir)
	if hBefore != hAfter {
		t.Fatalf("RepoContentHash changed when files were added under ignore-dirs (node_modules/vendor): %q -> %q — ignore-dirs must not drive source-graph freshness", hBefore, hAfter)
	}
}

// TestRepoContentHash_StableAcrossCalls verifies the hash is deterministic for
// an unchanged tree (regression guard for the size/ignore-dir changes — a
// stable repo must still produce a stable hash).
func TestRepoContentHash_StableAcrossCalls(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package main\nfunc a() {}\n"), 0o644); err != nil {
		t.Fatalf("write a.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.go"), []byte("package main\nfunc b() {}\n"), 0o644); err != nil {
		t.Fatalf("write b.go: %v", err)
	}

	h1 := RepoContentHash(dir)
	h2 := RepoContentHash(dir)
	if h1 != h2 {
		t.Fatalf("RepoContentHash not deterministic for unchanged tree: %q vs %q", h1, h2)
	}
}

// serialContentHashOracle recomputes the documented RepoContentHash fold with a
// plain serial walk and the standard library only: the independent oracle for
// the digest, so a change to HOW the chunks are read cannot change WHAT is
// hashed.
func serialContentHashOracle(t *testing.T, root string) string {
	t.Helper()
	type entry struct {
		rel    string
		digest [sha256.Size]byte
		size   int64
	}
	var entries []entry
	var walk func(dir string)
	walk = func(dir string) {
		des, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("readdir: %v", err)
		}
		for _, de := range des {
			if strings.HasPrefix(de.Name(), ".") {
				continue
			}
			full := filepath.Join(dir, de.Name())
			if de.IsDir() {
				if defaultIgnoreDirs[de.Name()] {
					continue
				}
				walk(full)
				continue
			}
			data, err := os.ReadFile(full)
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			head := data
			if len(head) > 4096 {
				head = head[:4096]
			}
			rel, _ := filepath.Rel(root, full)
			entries = append(entries, entry{rel: rel, digest: sha256.Sum256(head), size: int64(len(data))})
		}
	}
	walk(root)
	sort.Slice(entries, func(i, j int) bool { return entries[i].rel < entries[j].rel })
	h := sha256.New()
	for _, e := range entries {
		h.Write([]byte(e.rel))
		h.Write([]byte{':'})
		h.Write(e.digest[:])
		h.Write([]byte{':'})
		var sz [8]byte
		binary.LittleEndian.PutUint64(sz[:], uint64(e.size))
		h.Write(sz[:])
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

func writeHashFixture(t *testing.T, n int) string {
	t.Helper()
	dir := t.TempDir()
	for i := 0; i < n; i++ {
		sub := filepath.Join(dir, fmt.Sprintf("pkg%d", i%5))
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		body := bytes.Repeat([]byte(fmt.Sprintf("package p%d // %d\n", i, i)), 1+i*40)
		if err := os.WriteFile(filepath.Join(sub, fmt.Sprintf("f%02d.go", i)), body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// TestRepoContentHash_MatchesSerialOracle pins the digest to the documented
// fold: files hashed by a concurrent pool must produce exactly the value a
// serial walk does, whatever order the workers finish in.
func TestRepoContentHash_MatchesSerialOracle(t *testing.T) {
	t.Parallel()
	dir := writeHashFixture(t, 40)
	want := serialContentHashOracle(t, dir)
	for i := 0; i < 5; i++ {
		if got := RepoContentHash(dir); got != want {
			t.Fatalf("RepoContentHash = %q, serial oracle = %q", got, want)
		}
	}
}

// TestRepoContentHash_HashesFilesConcurrently asserts the first-chunk reads
// overlap. Every chunk read is an open+read on a path that can be slow, and the
// hash runs on every cold ingest, every freshness validation and every L2 hit,
// so reading the files one at a time put the whole walk on the request's
// critical path. The hasher below blocks each call until a second one has
// started: a serial implementation never starts the second and times out.
func TestRepoContentHash_HashesFilesConcurrently(t *testing.T) {
	t.Parallel()
	dir := writeHashFixture(t, 16)

	var (
		mu      sync.Mutex
		arrived int
		overlap = make(chan struct{})
	)
	hasher := func(root, rel string, n int64) [sha256.Size]byte {
		mu.Lock()
		arrived++
		if arrived == 2 {
			close(overlap)
		}
		mu.Unlock()
		select {
		case <-overlap:
		case <-time.After(3 * time.Second):
			t.Error("chunk reads never overlapped: files are hashed one at a time")
		}
		return hashFileChunk(root, rel, n)
	}

	got := repoContentHash(dir, hasher)
	if want := serialContentHashOracle(t, dir); got != want {
		t.Fatalf("concurrent hash = %q, serial oracle = %q", got, want)
	}
}
