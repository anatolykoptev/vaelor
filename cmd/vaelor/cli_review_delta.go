package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/anatolykoptev/vaelor/internal/review"
	"github.com/spf13/cobra"
)

const (
	privateReportMode   = 0o600
	deltaCommandTimeout = 15 * time.Minute
	// OxRed terminates test process groups and allows a 30s grace period.
	oxRedShutdownGrace = 35 * time.Second
)

type deltaCommand struct {
	input        ReviewDeltaInput
	run          bool
	report, save string
}

func newDeltaCommand() *cobra.Command {
	var d deltaCommand
	cmd := &cobra.Command{
		Use: "review-delta", Aliases: []string{deltaToolName},
		Short: "Review two local commits, optionally checking the change with OxRed",
		Long:  "Run review_delta on a local Git checkout. Only --oxred executes repository tests. Use a trusted repository. The review describes committed changes, excluding uncommitted edits. The XML describes the verdict. A successful review command does not imply every test guards the change.",
		Args:  cobra.NoArgs, SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error { return d.execute(cmd.Context(), cmd.OutOrStdout()) },
	}
	f := cmd.Flags()
	f.StringVar(&d.input.Repo, "repo", ".", "local Git repository root")
	f.StringVar(&d.input.Base, "base", "HEAD~1", "base commit or ref")
	f.StringVar(&d.input.Head, "head", "HEAD", "head commit or ref")
	f.StringVar(&d.input.Language, "language", "", "language for static analysis")
	f.BoolVar(&d.input.ExcludeSnippets, "exclude-snippets", false, "omit source snippets")
	f.BoolVar(&d.run, "oxred", false, "run OxRed once in its isolated checkout")
	f.StringVar(&d.report, "oxred-report", "", "reuse a local OxRed JSON file without executing tests")
	f.StringVar(&d.save, "save-oxred", "", "save the raw report to a new private file with --oxred")
	cmd.MarkFlagsMutuallyExclusive("oxred", "oxred-report")
	return cmd
}

// Execution lives in the explicit CLI command only. The MCP handler only
// receives evidence and cannot start a runner or read a report from disk.
func (d deltaCommand) execute(parent context.Context, out io.Writer) error {
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, deltaCommandTimeout)
	defer cancel()
	if err := d.pin(ctx); err != nil {
		return err
	}
	mode := deltaCLI
	var err error
	switch {
	case d.run:
		mode = deltaOxRedCLI
		d.input.OxRedReport, err = runLocalOxRed(ctx, d.input)
		if err == nil && d.save != "" {
			err = saveOxRed(d.save, d.input.OxRedReport)
		}
	case d.report != "":
		d.input.OxRedReport, err = loadOxRed(d.report)
	}
	if err != nil {
		return err
	}
	// CLI calls have no long-running server to finish a cold graph after exit.
	result, err := runReviewDelta(ctx, d.input, analyze.Deps{}, nil, "", mode)
	if err != nil {
		return err
	}
	text := mcpmeta.StripBudgetMarker(callToolResultText(result))
	if result.IsError {
		return errors.New(text)
	}
	_, err = fmt.Fprintln(out, text)
	return err
}

func (d *deltaCommand) pin(ctx context.Context) error {
	if d.save != "" {
		if !d.run {
			return errors.New("--save-oxred requires --oxred")
		}
		if _, err := os.Lstat(d.save); !os.IsNotExist(err) {
			return errors.New("--save-oxred needs a new file")
		}
	}
	root, err := filepath.Abs(d.input.Repo)
	if err != nil {
		return err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	top, err := review.GitExec(ctx, root, "rev-parse", "--show-toplevel")
	if err != nil || strings.TrimSpace(top) != root {
		return errors.New("--repo must be the root of a local Git checkout")
	}
	base, head, mb, err := resolveOxRedRange(ctx, root, d.input.Base, d.input.Head)
	if err != nil {
		return fmt.Errorf("resolve local revisions: %w", err)
	}
	if d.run && base != mb {
		return fmt.Errorf("different review ranges: OxRed compares against the merge base. Use --base %s for the same diff", mb)
	}
	d.input.Repo, d.input.Base, d.input.Head = root, base, head
	return nil
}

// cappedOutput holds at most limit bytes of a child's output. It keeps draining
// after the cap so that OxRed can clean up its clone.
type cappedOutput struct {
	limit    int
	data     bytes.Buffer
	overflow bool
}

func (w *cappedOutput) Write(p []byte) (int, error) {
	if w.data.Len()+len(p) > w.limit {
		w.overflow = true
	}
	if !w.overflow {
		w.data.Write(p)
	}
	return len(p), nil
}

func runLocalOxRed(ctx context.Context, in ReviewDeltaInput) (string, error) {
	cmd := exec.CommandContext(ctx, "oxred", "--repo", in.Repo, "--base", in.Base, "--head", in.Head, "--no-history", "--timeout", "180s") //nolint:gosec // G204: pin checked the absolute root and resolved both refs to commit IDs. No shell.
	// Opt in on this command only. Older OxRed versions ignore the variable.
	cmd.Env = append(os.Environ(), "OXRED_TEST_COVERAGE=1")
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = oxRedShutdownGrace
	stdout := cappedOutput{limit: maxOxRedReportBytes}
	cmd.Stdout = &stdout
	err := cmd.Run()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return "", fmt.Errorf("start oxred: %w", err)
	}
	if stdout.overflow {
		return "", errors.New("oxred report exceeds 4 MiB")
	}
	// A nonzero exit can be valid review evidence, including PARTIAL.
	report, parseErr := parseOxRedReport(stdout.data.String())
	code := cmd.ProcessState.ExitCode()
	if parseErr != nil || *report.ExitCode != code {
		return "", fmt.Errorf("oxred failed or returned inconsistent JSON (exit %d)", code)
	}
	return stdout.data.String(), nil
}

func loadOxRed(name string) (string, error) {
	info, err := os.Stat(name)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("expected a regular OxRed report file")
	}
	f, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxOxRedReportBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) == 0 || len(data) > maxOxRedReportBytes {
		return "", errors.New("empty or oversized OxRed report")
	}
	return string(data), nil
}

func saveOxRed(name, report string) error {
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, privateReportMode)
	if err != nil {
		return err
	}
	_, err = f.WriteString(report)
	return errors.Join(err, f.Close())
}
