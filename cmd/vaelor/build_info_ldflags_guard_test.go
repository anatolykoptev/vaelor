package main

import (
	"os"
	"os/exec"
	"path/filepath"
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
for arg in "$@"; do
	if [ "$arg" = "-json" ]; then
		has_json=1
	fi
done
if [ "$has_json" -ne 1 ]; then
	printf 'PASS\nok\tgithub.com/anatolykoptev/vaelor/cmd/vaelor\t0.001s\n'
	exit "${FAKE_GO_EXIT:-0}"
fi
case "${FAKE_GO_MODE}" in
pass)
	printf '%s\n' '{"Time":"2026-01-01T00:00:00Z","Action":"pass","Package":"github.com/anatolykoptev/vaelor/cmd/vaelor","Test":"TestBuildInfoMetricCarriesInjectedSHA","Elapsed":0}'
	printf '%s\n' '{"Time":"2026-01-01T00:00:00Z","Action":"pass","Package":"github.com/anatolykoptev/vaelor/cmd/vaelor","Elapsed":0}'
	;;
skip)
	printf '%s\n' '{"Time":"2026-01-01T00:00:00Z","Action":"skip","Package":"github.com/anatolykoptev/vaelor/cmd/vaelor","Test":"TestBuildInfoMetricCarriesInjectedSHA","Elapsed":0}'
	printf '%s\n' '{"Time":"2026-01-01T00:00:00Z","Action":"pass","Package":"github.com/anatolykoptev/vaelor/cmd/vaelor","Elapsed":0}'
	;;
otherpass)
	printf '%s\n' '{"Time":"2026-01-01T00:00:00Z","Action":"pass","Package":"github.com/anatolykoptev/vaelor/cmd/vaelor","Test":"TestSomeOtherBuildInfoTest","Elapsed":0}'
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
		cmd := exec.Command("make", "-C", root, "test-build-info-ldflags")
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
