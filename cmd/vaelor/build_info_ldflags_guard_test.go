package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestBuildInfoLdflagsGuardRequiresNamedTestPass(t *testing.T) {
	root := filepath.Clean(filepath.Join("..", ".."))
	if _, err := os.Stat(filepath.Join(root, "Makefile")); err != nil {
		t.Fatalf("repo Makefile: %v", err)
	}

	bin := t.TempDir()
	fakeGo := filepath.Join(bin, "go")
	script := `#!/bin/sh
has_json=0
name=
prev=
for arg in "$@"; do
	if [ "$arg" = "-json" ]; then
		has_json=1
	fi
	if [ "$prev" = "-run" ]; then
		sel="$arg"
		sel="${sel#^}"
		sel="${sel%$}"
		name="$sel"
	fi
	prev="$arg"
done
if [ -z "$name" ]; then
	echo "fake go: no -run selector" >&2
	exit 97
fi
if [ "$has_json" -ne 1 ]; then
	printf 'PASS\nok\tgithub.com/anatolykoptev/vaelor/cmd/vaelor\t0.001s\n'
	exit "${FAKE_GO_EXIT:-0}"
fi
case "${FAKE_GO_MODE}" in
pass)
	printf '%s\n' '{"Time":"2026-01-01T00:00:00Z","Action":"pass","Package":"github.com/anatolykoptev/vaelor/cmd/vaelor","Test":"'"$name"'","Elapsed":0}'
	printf '%s\n' '{"Time":"2026-01-01T00:00:00Z","Action":"pass","Package":"github.com/anatolykoptev/vaelor/cmd/vaelor","Elapsed":0}'
	;;
skip)
	printf '%s\n' '{"Time":"2026-01-01T00:00:00Z","Action":"skip","Package":"github.com/anatolykoptev/vaelor/cmd/vaelor","Test":"'"$name"'","Elapsed":0}'
	printf '%s\n' '{"Time":"2026-01-01T00:00:00Z","Action":"pass","Package":"github.com/anatolykoptev/vaelor/cmd/vaelor","Elapsed":0}'
	;;
otherpass)
	printf '%s\n' '{"Time":"2026-01-01T00:00:00Z","Action":"pass","Package":"github.com/anatolykoptev/vaelor/cmd/vaelor","Test":"'"${name}Other"'","Elapsed":0}'
	printf '%s\n' '{"Time":"2026-01-01T00:00:00Z","Action":"pass","Package":"github.com/anatolykoptev/vaelor/cmd/vaelor","Elapsed":0}'
	;;
none)
	printf '%s\n' '{"Time":"2026-01-01T00:00:00Z","Action":"pass","Package":"github.com/anatolykoptev/vaelor/cmd/vaelor","Elapsed":0}'
	;;
esac
exit "${FAKE_GO_EXIT:-0}"
`
	if err := os.WriteFile(fakeGo, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake go: %v", err)
	}
	path := bin + string(os.PathListSeparator) + os.Getenv("PATH")

	runTarget := func(mode, exitCode string) (string, error) {
		cmd := exec.CommandContext(t.Context(), "make", "-C", root, "test-build-info-ldflags")
		cmd.Env = append(os.Environ(),
			"PATH="+path,
			"FAKE_GO_MODE="+mode,
			"FAKE_GO_EXIT="+exitCode,
		)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	out, err := runTarget("pass", "0")
	if err != nil {
		t.Fatalf("named PASS event should satisfy the guard: %v\n%s", err, out)
	}
	// "otherpass" is the zero-exit negative case for a loosened matcher: a
	// PASS event naming a DIFFERENT test must still be rejected, otherwise
	// the grep could degrade to accepting any named test PASS unnoticed.
	for _, mode := range []string{"skip", "none", "otherpass"} {
		out, err := runTarget(mode, "0")
		if err == nil {
			t.Fatalf("guard accepted output without a PASS event for the named test (mode %s):\n%s", mode, out)
		}
	}
	out, err = runTarget("pass", "7")
	if err == nil {
		t.Fatalf("guard ignored a failing go test exit status:\n%s", out)
	}
}

// TestPreflightRunsBuildInfoLdflagsGuard closes the wiring gap the direct
// guard test leaves open: it runs `make test-build-info-ldflags` itself, so a
// Makefile edit that drops the $(MAKE) call from the `preflight` recipe would
// keep it green while the CI gate (`make preflight`) silently stops running
// the linker-to-metric check. The dry run (`make -n preflight`) prints the
// recipe without executing anything, so the full gate is never run here.
func TestPreflightRunsBuildInfoLdflagsGuard(t *testing.T) {
	root := filepath.Clean(filepath.Join("..", ".."))
	if _, err := os.Stat(filepath.Join(root, "Makefile")); err != nil {
		t.Fatalf("repo Makefile: %v", err)
	}

	cmd := exec.CommandContext(t.Context(), "make", "-n", "-C", root, "preflight")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("make -n preflight dry run: %v\n%s", err, out)
	}
	text := string(out)

	// The recursive $(MAKE) line is unindented; make prints its own binary
	// path (e.g. /Applications/Xcode.app/.../make on the Mac, plain `make`
	// on Linux), so accept any leading path ending in `make`. Recipe echo
	// text inside the target is tab-indented and does not match this shape.
	callRe := regexp.MustCompile(`(?m)^\S*make\S* test-build-info-ldflags$`)
	if !callRe.MatchString(text) {
		t.Fatalf("preflight does not invoke test-build-info-ldflags:\n%s", text)
	}

	// The dry run must also carry the guard's real command, so preflight
	// reaching the target actually means running the named-test check.
	if !strings.Contains(text, `-run '^TestBuildInfoMetricCarriesInjectedSHA$'`) {
		t.Fatalf("preflight does not invoke test-build-info-ldflags (guarded -run selector missing from dry run):\n%s", text)
	}
}
