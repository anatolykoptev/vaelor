package main

import (
	"bytes"
	"encoding/xml"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/anatolykoptev/go-kit/env"
)

// TestCLI_AllSubcommandsRegistered guards against the regression introduced
// in PR #543 where the "search" subcommand registration was accidentally
// replaced by the "wipe" subcommand instead of being added alongside it.
// The INTEGRATION_VERIFICATION.md smoke test confirmed "search" worked in
// PR #541, but no automated test caught the removal.
//
// This test enumerates the subcommands that MUST be registered on the vaelor
// root command and verifies each is present. Adding a new subcommand?
// Append its name to expectedSubcommands.
func TestCLI_AllSubcommandsRegistered(t *testing.T) {
	t.Parallel()

	cfg := Config{
		DatabaseURL: env.Str("DATABASE_URL", ""),
		EmbedURL:    env.Str("EMBED_URL", ""),
	}
	root := newRootCmd(cfg)

	expectedSubcommands := []string{
		"research",
		"index-designs",
		"review-delta",
		"status",
		"init",
		"search",
		"wipe",
		"stdio",
	}

	for _, name := range expectedSubcommands {
		cmd, _, err := root.Find([]string{name})
		if err != nil {
			t.Errorf("subcommand %q not found on root: %v", name, err)
			continue
		}
		if cmd == nil {
			t.Errorf("subcommand %q returned nil command", name)
			continue
		}
		if cmd.Name() != name {
			t.Errorf("subcommand %q resolved to %q", name, cmd.Name())
		}
	}
}

// TestCLI_SearchHelp verifies the search subcommand renders help without
// "unknown command" — the exact symptom of the PR #543 regression.
func TestCLI_SearchHelp(t *testing.T) {
	t.Parallel()

	cfg := Config{}
	root := newRootCmd(cfg)

	cmd, _, err := root.Find([]string{"search"})
	if err != nil {
		t.Fatalf("search subcommand not found: %v", err)
	}
	if cmd == nil {
		t.Fatal("search subcommand is nil")
	}

	// The search subcommand's Long help must mention "semantic" — it's the
	// semantic_search CLI path. If the subcommand is missing, Find returns
	// the root command whose Long help does NOT mention "semantic".
	if !strings.Contains(cmd.Long, "semantic") {
		t.Errorf("search subcommand Long help does not mention 'semantic'; got: %s", cmd.Long)
	}
}

// TestCLI_StdioFlagAccepted guards #857: the cobra root command must declare
// --stdio and the parsed value must propagate to mcpserver.Config.Transport.
// Removing the declaration silently breaks `./vaelor --stdio` with
// "unknown flag"; dropping the propagation leaves the flag decorative and
// silently starts the HTTP server instead.
func TestCLI_StdioFlagAccepted(t *testing.T) {
	t.Parallel()

	root := newRootCmd(Config{})

	f := root.Flags().Lookup("stdio")
	if f == nil {
		t.Fatal("--stdio flag not declared on root command — cobra rejects it before the server sees it")
	}
	if f.Value.Type() != "bool" {
		t.Errorf("--stdio flag type = %q, want bool", f.Value.Type())
	}
	if err := root.ParseFlags([]string{"--stdio"}); err != nil {
		t.Fatalf("ParseFlags(--stdio) = %v, want nil", err)
	}
	stdio, err := root.Flags().GetBool("stdio")
	if err != nil || !stdio {
		t.Fatalf("GetBool(stdio) = %v, %v — want true", stdio, err)
	}
	if got := mcpTransport(stdio); got != "stdio" {
		t.Errorf("mcpTransport(true) = %q, want stdio", got)
	}
	if got := mcpTransport(false); got != "" {
		t.Errorf("mcpTransport(false) = %q, want empty (HTTP default)", got)
	}
}

// Exercise the production command with a deterministic CLI double. A cold
// graph, subsequent report import and ordinary static review must not rerun it.
func TestCLI_ReviewDeltaOxRed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX test executable")
	}
	repo := deltaTestGitRepo(t)
	bin := t.TempDir()
	report := filepath.Join(bin, "report.json")
	marker := filepath.Join(bin, "invocations")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("OXRED_TEST_MARKER", marker)
	script := `#!/bin/sh
set -eu
test "$OXRED_TEST_COVERAGE" = 1
echo attempt >> "$OXRED_TEST_MARKER"
test "$1" = "--repo" && test "$3" = "--base" && test "$5" = "--head" && test "$7" = "--no-history" || exit 2
test "$(git -C "$2" rev-parse main)" = "$4" || exit 2
test "$(git -C "$2" rev-parse feature)" = "$6" || exit 2
printf '{"tool":"oxred","repo":"%s","base_ref":"%s","merge_base":"%s","head":"%s","verdict":"PARTIAL","exit_code":11,"sandbox":"on","gates":"on","coverage":{"supported":true,"covered":1,"total":1,"per_test":{"eligible":2,"measured":1}},"tests":[{"name":"TestGuard","unit":".","adapter":"go","executed":[{"file":"feature_only.go","lines":[2]}],"verdict":"RED","decided_by":"fine_revert"},{"name":"TestGap","verdict":"NOT_RED","decided_by":"fine_revert"}]}' "$2" "$4" "$4" "$6"
exit 11
`
	exe := filepath.Join(bin, "oxred")
	if err := os.WriteFile(exe, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	run := func(wantErr bool, extra ...string) string {
		t.Helper()
		root := newRootCmd(Config{})
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetArgs(append([]string{"review-delta", "--repo", repo, "--base", "main", "--head", "feature", "--language", "go"}, extra...))
		err := root.ExecuteContext(t.Context())
		if (err != nil) != wantErr {
			t.Fatalf("%v: err=%v, result=%s", extra, err, out.String())
		}
		if !wantErr {
			var doc xmlDeltaResponse
			if e := xml.Unmarshal(out.Bytes(), &doc); e != nil || !strings.Contains(out.String(), "FeatureOnly") {
				t.Fatalf("missing static review, err=%v: %s", e, out.String())
			}
		}
		return out.String()
	}
	if s := run(false); strings.Contains(s, "<oxred") {
		t.Fatal(s)
	}
	run(true, "--oxred", "--oxred-report", report)
	run(true, "--oxred", "--head", "--help")
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("ran OxRed without a valid explicit request")
	}
	summary := run(false, "--oxred", "--save-oxred", report)
	if !strings.Contains(summary, "PARTIAL") || !strings.Contains(summary, "TestGap") || !strings.Contains(summary, `source="local"`) {
		t.Fatal(summary)
	}
	local := parseDelta(t, summary)
	if len(local.Untested) != 0 || local.Risk.Level != "low" || local.OxRed.PerTest == nil || len(local.OxRed.PerTest.Hits) != 1 {
		t.Fatalf("local execution failed to reconcile static review: %s", summary)
	}
	hit := local.OxRed.PerTest.Hits[0]
	if hit.Symbol != "FeatureOnly" || hit.Test != "TestGuard" || hit.Lines != "2" || !hit.Applied || hit.Static {
		t.Fatalf("wrong link: %+v", hit)
	}
	if info, err := os.Stat(report); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("report permission %v %v", info, err)
	}
	supplied := run(false, "--oxred-report", report)
	imported := parseDelta(t, supplied)
	if !strings.Contains(supplied, "PARTIAL") || imported.OxRed.Source != "supplied" ||
		len(imported.Untested) != 1 || imported.Risk.Level != "medium" ||
		imported.OxRed.PerTest == nil || len(imported.OxRed.PerTest.Hits) != 1 || imported.OxRed.PerTest.Hits[0].Applied {
		t.Fatalf("unverified evidence changed static review or lost the hit: %s", supplied)
	}
	run(true, "--oxred", "--save-oxred", report)
	if got, err := os.ReadFile(marker); err != nil || string(got) != "attempt\n" {
		t.Fatalf("expected one execution, got %q, %v", got, err)
	}
	if err := os.WriteFile(exe, []byte("#!/bin/sh\necho '{\"tool\":\"oxred\",\"exit_code\":0}'\nexit 11\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	run(true, "--oxred")
}
