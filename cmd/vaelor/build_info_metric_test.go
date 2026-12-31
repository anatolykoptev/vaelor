package main

import (
	"os"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

// TestResolveBuildSHAFrom pins the resolution order for vaelor_build_info's
// git_sha label:
//
//	ldflags-injected SHA (Docker path) → vcs.revision (local go build/test)
//	→ release version var → "unknown"
//
// Row "ldflags wins over vcs.revision" is the discriminating row: against the
// PRE-fix precedence (vcs.revision first) it returns the vcs value, so the
// assertion fails and the test proves the reorder rather than merely
// describing it.
func TestResolveBuildSHAFrom(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		ldflagsSHA  string
		vcsRevision string
		version     string
		want        string
	}{
		{
			name:        "ldflags wins over vcs.revision (Docker path, .git excluded)",
			ldflagsSHA:  "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
			vcsRevision: "cafebabecafebabecafebabecafebabecafebabe",
			version:     "v1.61.0",
			want:        "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
		},
		{
			name:        "ldflags unknown placeholder falls through to vcs.revision",
			ldflagsSHA:  "unknown",
			vcsRevision: "cafebabecafebabecafebabecafebabecafebabe",
			version:     "v1.61.0",
			want:        "cafebabecafebabecafebabecafebabecafebabe",
		},
		{
			name:        "empty ldflags falls through to vcs.revision (local go build)",
			ldflagsSHA:  "",
			vcsRevision: "cafebabecafebabecafebabecafebabecafebabe",
			version:     "v1.61.0",
			want:        "cafebabecafebabecafebabecafebabecafebabe",
		},
		{
			name:        "ldflags set, no vcs, no version (Docker path, .git excluded)",
			ldflagsSHA:  "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
			vcsRevision: "",
			version:     "",
			want:        "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
		},
		{
			name:        "no ldflags, no vcs, release version present",
			ldflagsSHA:  "",
			vcsRevision: "",
			version:     "v1.61.0",
			want:        "v1.61.0",
		},
		{
			name:        "no ldflags, no vcs, version=dev rejected",
			ldflagsSHA:  "",
			vcsRevision: "",
			version:     "dev",
			want:        "unknown",
		},
		{
			name:        "all empty",
			ldflagsSHA:  "",
			vcsRevision: "",
			version:     "",
			want:        "unknown",
		},
		{
			name:        "ldflags unknown + no vcs + version dev",
			ldflagsSHA:  "unknown",
			vcsRevision: "",
			version:     "dev",
			want:        "unknown",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := resolveBuildSHAFrom(tc.ldflagsSHA, tc.vcsRevision, tc.version)
			if got != tc.want {
				t.Fatalf("resolveBuildSHAFrom(%q, %q, %q) = %q, want %q",
					tc.ldflagsSHA, tc.vcsRevision, tc.version, got, tc.want)
			}
		})
	}
}

// TestBuildInfoMetricCarriesInjectedSHA guards the init() wiring that carries
// the ldflags-injected buildSHA into both buildInfoGitSHA and the registered
// vaelor_build_info{git_sha} label. It is armed only by `make
// test-build-info-ldflags`: a plain `go test` has no injected SHA, so the two
// wiring paths are indistinguishable by construction. The env var carries the
// expected sentinel independently of the linker, so a malformed ldflags path
// fails here instead of skipping into a synthetic green.
func TestBuildInfoMetricCarriesInjectedSHA(t *testing.T) {
	injected := os.Getenv("VAELOR_BUILD_INFO_TEST_SHA")
	if injected == "" {
		t.Skip("VAELOR_BUILD_INFO_TEST_SHA is set only by make test-build-info-ldflags")
	}
	if buildSHA != injected {
		t.Fatalf("ldflags injection did not reach buildSHA: got %q, want %q; test binaries require -X github.com/anatolykoptev/vaelor/cmd/vaelor.buildSHA=<sha>, not -X main.buildSHA=<sha>", buildSHA, injected)
	}
	if buildInfoGitSHA != injected {
		t.Fatalf("init() wiring did not carry injected SHA into buildInfoGitSHA: got %q, want %q", buildInfoGitSHA, injected)
	}

	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("DefaultGatherer.Gather: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() != "vaelor_build_info" {
			continue
		}
		for _, m := range mf.GetMetric() {
			gitSHA := ""
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "git_sha" {
					gitSHA = lp.GetValue()
				}
			}
			if gitSHA == injected && m.GetGauge() != nil && m.GetGauge().GetValue() == 1 {
				return
			}
		}
	}
	t.Fatalf("registered vaelor_build_info{git_sha} gauge does not carry injected SHA %q", injected)
}
