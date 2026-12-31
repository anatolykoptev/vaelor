package freshness

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/anatolykoptev/vaelor/internal/fsutil/fsutiltest"
)

func TestDiscoverManifests_RefusesSymlinkedManifests(t *testing.T) {
	outside := fsutiltest.WriteOutside(t,
		fmt.Sprintf(`{"name":"%s","dependencies":{"%s":"1.0.0"}}`, fsutiltest.Marker, fsutiltest.Marker))
	root := t.TempDir()
	fsutiltest.Symlink(t, root, "package.json", fsutiltest.EndlessDevice)
	fsutiltest.Symlink(t, root, "sub/package.json", outside)
	fsutiltest.Symlink(t, root, "Cargo.toml", fsutiltest.EndlessDevice)

	var got []ManifestInfo
	fsutiltest.Within(t, func() { got = DiscoverManifests(root) })
	if len(got) != 0 || strings.Contains(fmt.Sprintf("%+v", got), fsutiltest.Marker) {
		t.Fatalf("symlinked manifests must be ignored, got %+v", got)
	}
}

// TestParseManifestFile_RefusesSymlink pins the read site itself.
func TestParseManifestFile_RefusesSymlink(t *testing.T) {
	root := t.TempDir()
	fsutiltest.Symlink(t, root, "package.json", fsutiltest.EndlessDevice)
	var info *ManifestInfo
	fsutiltest.Within(t, func() {
		info = parseManifestFile(root+"/package.json", root, ParsePackageJSON)
	})
	if info != nil {
		t.Fatalf("manifest read through a symlink: %+v", info)
	}
}

func TestFindCargoLock_StaysInsideRoot(t *testing.T) {
	parent := t.TempDir()
	fsutiltest.WriteFile(t, parent, "Cargo.lock", "# above the repo\n")
	root := parent + "/repo"
	fsutiltest.WriteFile(t, root, "crates/a/Cargo.toml", "[package]\n")
	if got := findCargoLock(root, root+"/crates/a"); got != "" {
		t.Fatalf("found a lockfile above the repo root: %q", got)
	}
	fsutiltest.WriteFile(t, root, "Cargo.lock", "# in repo\n")
	if got := findCargoLock(root, root+"/crates/a"); got != "Cargo.lock" {
		t.Fatalf("workspace-root lockfile not found: %q", got)
	}
}

func TestFindCargoLock_IgnoresSymlinkedLock(t *testing.T) {
	root := t.TempDir()
	fsutiltest.Symlink(t, root, "Cargo.lock", fsutiltest.EndlessDevice)
	if got := findCargoLock(root, root); got != "" {
		t.Fatalf("symlinked Cargo.lock accepted: %q", got)
	}
}

func TestFindCargoLock_ReachesCloneRoot(t *testing.T) {
	clone := t.TempDir()
	if err := os.MkdirAll(filepath.Join(clone, ".git"), 0o750); err != nil {
		t.Fatal(err)
	}
	fsutiltest.WriteFile(t, clone, "Cargo.lock", "# workspace lock\n")
	root := filepath.Join(clone, "crates", "a")

	if got := findCargoLock(root, root); got != "Cargo.lock" {
		t.Fatalf("lock at the clone root not found from a sub-directory root: %q", got)
	}

	// A symlinked Cargo.lock at the scanned root is refused even though the
	// clone root holds a regular lockfile.
	before := refusedCount(t, "freshness.cargo_lock", "not_regular")
	fsutiltest.Symlink(t, root, "Cargo.lock", filepath.Join(clone, "Cargo.lock"))
	if got := findCargoLock(root, root); got != "" {
		t.Fatalf("symlinked Cargo.lock accepted: %q", got)
	}
	// The refusal is counted, not silent: without it the scan quietly falls
	// back to the manifest versions. Mutation: drop the ReportRefusal call in
	// findCargoLock -> this assertion goes RED.
	if got := refusedCount(t, "freshness.cargo_lock", "not_regular"); got != before+1 {
		t.Fatalf("refusal counter for the symlinked lock = %v, want %v", got, before+1)
	}
}

// refusedCount reads vaelor_repo_file_refused_total{site,reason} from the
// default registry (the counter itself is private to fsutil).
func refusedCount(t *testing.T, site, reason string) float64 {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != "vaelor_repo_file_refused_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["site"] == site && labels["reason"] == reason {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

// The lockfile read goes through the clone root: findCargoLock returns a path
// relative to it, so reading it relative to the scanned sub-directory would
// refuse silently and leave the manifest versions un-enriched.
//
// Mutation: enrichFromCargoLock, ReadRepoFile(root, ...) instead of
// ReadRepoFile(cloneRoot, ...) -> the version stays "1.0" and this test goes RED.
func TestEnrichFromCargoLock_ReadsLockAtCloneRoot(t *testing.T) {
	clone := t.TempDir()
	if err := os.MkdirAll(filepath.Join(clone, ".git"), 0o750); err != nil {
		t.Fatal(err)
	}
	fsutiltest.WriteFile(t, clone, "Cargo.lock",
		"[[package]]\nname = \"serde\"\nversion = \"1.0.200\"\nsource = \"registry+https://github.com/rust-lang/crates.io-index\"\n\n")
	root := filepath.Join(clone, "crates", "a")
	fsutiltest.WriteFile(t, root, "Cargo.toml", "[package]\n")

	deps := []Dependency{{Name: "serde", Version: "1.0", Language: langRust}}
	enrichFromCargoLock(root, filepath.Join(root, "Cargo.toml"), deps)
	if deps[0].Version != "1.0.200" {
		t.Fatalf("version = %q, want 1.0.200 from the clone-root Cargo.lock", deps[0].Version)
	}
}

// A scan path that enters another checkout through a symlink must resolve to
// the checkout it really lives in: ascending the lexical path would find the
// symlink's own parent checkout and read that checkout's lockfile.
//
// Mutation: realPath returns p unchanged -> the version is 1.0.1 (the wrong
// checkout's lock) and this test goes RED.
func TestEnrichFromCargoLock_SymlinkedScanPathUsesRealCheckout(t *testing.T) {
	lock := func(v string) string {
		return "[[package]]\nname = \"serde\"\nversion = \"" + v + "\"\nsource = \"registry+https://github.com/rust-lang/crates.io-index\"\n\n"
	}
	base := t.TempDir()
	outer := filepath.Join(base, "outer") // the checkout the symlink sits in
	inner := filepath.Join(base, "real")  // the checkout the scan path really enters
	for _, d := range []string{filepath.Join(outer, ".git"), filepath.Join(inner, ".git"), filepath.Join(inner, "pkg")} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	fsutiltest.WriteFile(t, outer, "Cargo.lock", lock("1.0.1"))
	fsutiltest.WriteFile(t, inner, "Cargo.lock", lock("2.0.0"))
	if err := os.Symlink(filepath.Join(inner, "pkg"), filepath.Join(outer, "link")); err != nil {
		t.Fatal(err)
	}

	root := filepath.Join(outer, "link")
	deps := []Dependency{{Name: "serde", Version: "1.0", Language: langRust}}
	enrichFromCargoLock(root, filepath.Join(root, "Cargo.toml"), deps)
	if deps[0].Version != "2.0.0" {
		t.Fatalf("version = %q, want 2.0.0 from the checkout the scan path really enters", deps[0].Version)
	}
}
