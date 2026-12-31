package main

import (
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func textContentOf(t *testing.T, r *mcp.CallToolResult) string {
	t.Helper()
	if len(r.Content) == 0 {
		return ""
	}
	tc, ok := r.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("Content[0] is %T, want *mcp.TextContent", r.Content[0])
	}
	return tc.Text
}

// TestAppendMetaFooter_EmptyEnvelopeNoOp verifies the helper returns the
// body unchanged when the envelope carries no signal.
func TestAppendMetaFooter_EmptyEnvelopeNoOp(t *testing.T) {
	got := appendMetaFooter("hello", mcpmeta.Envelope{})
	if got != "hello" {
		t.Fatalf("empty envelope must be no-op, got %q", got)
	}
}

// TestAppendMetaFooter_NonEmptyAppends verifies the helper appends the
// HTML-comment footer with a leading blank-line separator.
func TestAppendMetaFooter_NonEmptyAppends(t *testing.T) {
	env := mcpmeta.Wrap(50*time.Millisecond, "next call X")
	got := appendMetaFooter("body", env)
	want := "body\n\n<!-- meta: " + `{"duration_ms":50,"hint":"next call X"}` + " -->"
	if got != want {
		t.Fatalf("appendMetaFooter:\n got %q\nwant %q", got, want)
	}
}

// TestAppendMetaFooter_HyphenRunsStayValidXML verifies hyphen runs in envelope
// strings neither break the XML comment nor change the decoded values.
// RED-on-revert: without the escape the XML decoder rejects "--" in a comment.
func TestAppendMetaFooter_HyphenRunsStayValidXML(t *testing.T) {
	for _, s := range []string{
		"tasks--demo.py", "a---b", "----", `dir\--x`, "ends--", "--> <x>", "single-hyphen -1",
	} {
		t.Run(s, func(t *testing.T) {
			env := mcpmeta.Envelope{DurationMS: -5, Hint: s, SourcePath: "/src/" + s, GraphStaleAgeS: -1.5}
			got := appendMetaFooter("<response></response>", env)

			dec := xml.NewDecoder(strings.NewReader(got))
			for {
				_, err := dec.Token()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatalf("footer is not well-formed XML: %v\n%s", err, got)
				}
			}

			back := parseMetaFooter(t, got)
			if back.Hint != env.Hint || back.SourcePath != env.SourcePath ||
				back.DurationMS != env.DurationMS || back.GraphStaleAgeS != env.GraphStaleAgeS {
				t.Fatalf("round trip:\n got %+v\nwant %+v", back, env)
			}
		})
	}
}

// TestSaveToFile_ReapsStaleSpillFiles verifies that writing a spill file reaps
// our own spill files older than the TTL while keeping fresh ones, the file
// just written, and everything that is not a regular spill file: an unrelated
// file and a spill-named directory, both aged past the TTL. RED-on-revert: removing the reaper leaves the stale spill file behind;
// dropping the name check deletes notes.txt, dropping the regular-file check
// removes the directory.
func TestSaveToFile_ReapsStaleSpillFiles(t *testing.T) {
	dir := t.TempDir()
	stale := filepath.Join(dir, "code_search_1764800000000000000.txt")
	staleXML := filepath.Join(dir, "repo_analyze_1764800000000000001.xml")
	fresh := filepath.Join(dir, "code_search_1764800000000000002.txt")
	unrelated := filepath.Join(dir, "notes.txt")
	spillDir := filepath.Join(dir, "code_search_1764800000000000004.txt")
	for _, path := range []string{stale, staleXML, fresh, unrelated} {
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatalf("write fixture %s: %v", path, err)
		}
	}
	if err := os.Mkdir(spillDir, 0o750); err != nil {
		t.Fatalf("dir fixture: %v", err)
	}

	old := time.Now().Add(-outputEntryTTL - time.Minute)
	for _, path := range []string{stale, staleXML, unrelated, spillDir} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatalf("age fixture %s: %v", path, err)
		}
	}
	young := time.Now().Add(-outputEntryTTL + time.Minute)
	if err := os.Chtimes(fresh, young, young); err != nil {
		t.Fatalf("age fresh fixture: %v", err)
	}

	path, ok := saveToFile("new", "test_tool", dir)
	if !ok {
		t.Fatal("saveToFile failed")
	}
	for _, gone := range []string{stale, staleXML} {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Fatalf("stale spill file %s still exists or lstat failed unexpectedly: %v", filepath.Base(gone), err)
		}
	}
	for _, kept := range []string{fresh, unrelated, spillDir} {
		if _, err := os.Lstat(kept); err != nil {
			t.Fatalf("%s must survive the reap: %v", filepath.Base(kept), err)
		}
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("returned path is not readable: %v", err)
	}
	if string(got) != "new" {
		t.Fatalf("returned file content = %q, want %q", got, "new")
	}
}

// TestReapOutputDir_MissingDirIsSilent: a failed cleanup never fails anything.
func TestReapOutputDir_MissingDirIsSilent(t *testing.T) {
	reapOutputDir(filepath.Join(t.TempDir(), "absent"), time.Now())
}

// TestReapOutputDir_UnrelatedEntriesDoNotStarveTheBatch: unrelated entries,
// however many and in whatever directory order, must not use up the batch cap
// and hide an expired spill file (a batch of 2 against 100 unrelated names).
func TestReapOutputDir_UnrelatedEntriesDoNotStarveTheBatch(t *testing.T) {
	dir := t.TempDir()
	for i := range 100 {
		name := filepath.Join(dir, "keep_"+strconv.Itoa(i)+".log")
		if err := os.WriteFile(name, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stale := filepath.Join(dir, "code_search_1764800000000000000.txt")
	if err := os.WriteFile(stale, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-outputEntryTTL - time.Minute)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	reapOutputDirBatch(dir, time.Now(), 2)
	if _, err := os.Lstat(stale); !os.IsNotExist(err) {
		t.Fatalf("expired spill file survived behind 100 unrelated entries with a batch of 2: %v", err)
	}
}

// TestSpillNameRe_MatchesWhatTheWritersProduce: the reaper's name rule is
// checked against the real writers' output, not a hand-written list.
func TestSpillNameRe_MatchesWhatTheWritersProduce(t *testing.T) {
	dir := t.TempDir()
	var names []string
	if path, ok := saveToFile("x", "code_search", dir); ok {
		names = append(names, filepath.Base(path))
	}
	for _, format := range []string{formatJSON, formatText, formatXML} {
		if path, ok := saveAnalysisFile("x", format, dir); ok {
			names = append(names, filepath.Base(path))
		}
	}
	if len(names) != 4 {
		t.Fatalf("writers produced %d files, want 4", len(names))
	}
	for _, n := range names {
		if !spillNameRe.MatchString(n) {
			t.Errorf("writer output %q is not matched by spillNameRe: the reaper would never remove it", n)
		}
	}
}

// TestReapOutputDir_RunsOncePerInterval: a spill never pays for a second pass
// inside reapInterval. RED when the throttle is removed: the second file is
// reaped at once.
func TestReapOutputDir_RunsOncePerInterval(t *testing.T) {
	dir := t.TempDir()
	aged := func(name string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-outputEntryTTL - time.Minute)
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
		return path
	}
	now := time.Now()
	first := aged("code_search_1764800000000000000.txt")
	reapOutputDir(dir, now)
	if _, err := os.Lstat(first); !os.IsNotExist(err) {
		t.Fatalf("first pass did not reap: %v", err)
	}
	second := aged("code_search_1764800000000000001.txt")
	reapOutputDir(dir, now.Add(reapInterval/2))
	if _, err := os.Lstat(second); err != nil {
		t.Fatalf("a pass inside the interval reaped: %v", err)
	}
	reapOutputDir(dir, now.Add(reapInterval))
	if _, err := os.Lstat(second); !os.IsNotExist(err) {
		t.Fatalf("pass after the interval did not reap: %v", err)
	}
}

// TestReapOutputDir_SpillShapedDirsDoNotStarveTheBatch: persistent entries that
// look like spill files but are not regular files do not use up the cap.
func TestReapOutputDir_SpillShapedDirsDoNotStarveTheBatch(t *testing.T) {
	dir := t.TempDir()
	for i := range 100 {
		d := filepath.Join(dir, "code_search_17648000000000001"+strconv.Itoa(i%10)+strconv.Itoa(i/10)+".txt")
		if err := os.Mkdir(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	stale := filepath.Join(dir, "code_search_1764800000000000000.txt")
	if err := os.WriteFile(stale, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-outputEntryTTL - time.Minute)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	reapOutputDirBatch(dir, time.Now(), 2)
	if _, err := os.Lstat(stale); !os.IsNotExist(err) {
		t.Fatalf("expired spill file survived behind 100 spill-shaped directories with a batch of 2: %v", err)
	}
}
