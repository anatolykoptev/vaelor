package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/anatolykoptev/go-kit/env"
	"github.com/anatolykoptev/vaelor/internal/forge"
)

const (
	researchHelperEnv       = "RESEARCH_GITHUB_HELPER"
	researchTokenEnv        = "RESEARCH_GITHUB_TOKEN" //nolint:gosec // G101: a variable name
	researchOwnersEnv       = "RESEARCH_GITHUB_PRIVATE_OWNERS"
	maxResearchHelperOutput = 64 << 10
	// How long to wait for the output of a helper that has exited or was
	// killed while a process it started still holds the pipe.
	researchHelperWaitDelay = time.Second
)

// A variable so that a test need not wait for it.
var researchHelperTimeout = 10 * time.Second

// researchHelperCredentials runs RESEARCH_GITHUB_HELPER, unless either
// credential variable is set, even to an empty value. A failure yields no
// credentials and a reason. The reason never holds the helper's output.
func researchHelperCredentials(ctx context.Context) (token string, owners []forge.ResearchOwner, failure string) {
	path := env.Str(researchHelperEnv, "")
	_, hasToken := os.LookupEnv(researchTokenEnv)
	_, hasOwners := os.LookupEnv(researchOwnersEnv)
	if path == "" || hasToken || hasOwners {
		return "", nil, ""
	}
	out, err := runResearchHelper(ctx, path)
	if err == nil {
		token, owners, err = parseResearchHelperOutput(out)
	}
	if err != nil {
		slog.Warn("research credential helper failed", slog.String("reason", err.Error()))
		return "", nil, researchHelperEnv + " failed, research is anonymous: " + err.Error()
	}
	return token, owners, ""
}

// runResearchHelper returns the helper's stdout. Its errors are fixed texts:
// they carry neither output nor the path. Stdin and stderr are the null device.
func runResearchHelper(ctx context.Context, path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("the path is not absolute")
	}
	ctx, cancel := context.WithTimeout(ctx, researchHelperTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path) //nolint:gosec // G204: an absolute path set by the operator. No shell.
	cmd.WaitDelay = researchHelperWaitDelay
	stdout := cappedOutput{limit: maxResearchHelperOutput}
	cmd.Stdout = &stdout
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "", errors.New("timed out")
	case ctx.Err() != nil:
		return "", errors.New("cancelled")
	case errors.As(err, &exit):
		return "", errors.New("exited with an error")
	case errors.Is(err, exec.ErrWaitDelay):
		return "", errors.New("left its output open")
	case err != nil:
		return "", errors.New("cannot be run")
	case stdout.overflow:
		return "", errors.New("output exceeds 64 KiB")
	}
	return stdout.data.String(), nil
}

// parseResearchHelperOutput reads the two optional NAME=value lines.
func parseResearchHelperOutput(out string) (string, []forge.ResearchOwner, error) {
	values := make(map[string]string)
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		_, repeated := values[name]
		if !ok || repeated || name != researchTokenEnv && name != researchOwnersEnv {
			return "", nil, errors.New("unexpected output line")
		}
		values[name] = strings.TrimSpace(value)
	}
	owners, err := forge.ParseResearchOwners(values[researchOwnersEnv])
	if err != nil {
		return "", nil, errors.New("malformed private owner list")
	}
	return values[researchTokenEnv], owners, nil
}
