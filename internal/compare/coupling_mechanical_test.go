package compare_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/compare"
)

func mkCouplingMechanicalRepo(t *testing.T) (string, []string) {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	writeFiles := func(paths []string, rev int) {
		for _, p := range paths {
			full := filepath.Join(dir, p)
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			body := fmt.Sprintf("%s rev %d\n", p, rev)
			if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		args := append([]string{"add"}, paths...)
		run(args...)
		run("commit", "-m", fmt.Sprintf("rev %d", rev))
	}

	run("init", "-b", "main")
	run("config", "user.email", "t@t.t")
	run("config", "user.name", "t")

	mechanical := []string{
		"go.sum",
		"CHANGELOG.md",
		".release-please-manifest.json",
		"vendor/modules.txt",
		"vendor/github.com/acme/foo/foo.go",
		"vendor/github.com/acme/foo/bar.go",
		"vendor/github.com/acme/baz/baz.go",
	}
	for rev := 0; rev < 4; rev++ {
		writeFiles(mechanical, rev)
	}

	source := []string{"internal/handler.go", "internal/service.go"}
	for rev := 0; rev < 3; rev++ {
		writeFiles(source, rev)
	}
	return dir, mechanical
}

func TestCollectCoupling_MechanicalPairsDoNotCrowdOutSourcePairs(t *testing.T) {
	dir, mechanical := mkCouplingMechanicalRepo(t)

	pairs := compare.CollectCoupling(context.Background(), dir, 3)

	if got := partnersOf("internal/handler.go", pairs); len(got) == 0 {
		t.Fatalf("source pair internal/handler.go <-> internal/service.go crowded out; pairs=%+v", pairs)
	}

	mechanicalSet := make(map[string]struct{}, len(mechanical))
	for _, path := range mechanical {
		mechanicalSet[path] = struct{}{}
	}
	for _, p := range pairs {
		if _, ok := mechanicalSet[p.FileA]; ok {
			t.Errorf("mechanical file %q present in coupling pair %+v", p.FileA, p)
		}
		if _, ok := mechanicalSet[p.FileB]; ok {
			t.Errorf("mechanical file %q present in coupling pair %+v", p.FileB, p)
		}
	}
}
