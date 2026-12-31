package main

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeHelper returns a shell helper with the body, and a count of its runs.
func writeHelper(t *testing.T, body string) (path string, runs func() int) {
	t.Helper()
	dir := t.TempDir()
	path, log := filepath.Join(dir, "helper"), filepath.Join(dir, "runs")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\necho run >>'"+log+"'\n"+body+"\n"), 0o700))
	return path, func() int {
		b, err := os.ReadFile(log)
		if err != nil {
			require.ErrorIs(t, err, os.ErrNotExist)
		}
		return strings.Count(string(b), "run")
	}
}

func helperWarnings(warnings []string) (found []string) {
	for _, w := range warnings {
		if strings.Contains(w, "RESEARCH_GITHUB_HELPER") {
			found = append(found, w)
		}
	}
	return found
}

func TestResearchHelperSuppliesTheCredentialsOfEachRequest(t *testing.T) {
	for name, mcp := range map[string]bool{"cli": false, "mcp": true} {
		t.Run(name, func(t *testing.T) {
			current := filepath.Join(t.TempDir(), "output")
			helper, runs := writeHelper(t, "cat '"+current+"'")
			f := &fakeGitHub{mcp: mcp}
			env := map[string]string{"RESEARCH_GITHUB_HELPER": helper}
			for i, token := range []string{sharedToken, ownerToken} {
				require.NoError(t, os.WriteFile(current, []byte("RESEARCH_GITHUB_PRIVATE_OWNERS=mine\nRESEARCH_GITHUB_TOKEN="+token+"\n"), 0o600))
				r, out := f.research(t, env)
				f.authorization(t, apiOnly(token))
				require.Len(t, r.PrivateExamples, 1, out)
				assert.Equal(t, "mine/secret", r.PrivateExamples[0].Repo)
				assert.Empty(t, helperWarnings(r.Warnings))
				assert.Equal(t, i+1, runs())
			}
		})
	}
}

func apiOnly(token string) func(*http.Request) string {
	return func(req *http.Request) string {
		if req.URL.Scheme == "https" && req.URL.Host == "api.github.com" {
			return token
		}
		return ""
	}
}

func TestResearchExplicitSettingKeepsTheHelperOff(t *testing.T) {
	helper, runs := writeHelper(t, "echo RESEARCH_GITHUB_TOKEN="+ownerToken)
	for name, c := range map[string]struct{ variable, value, token string }{
		"token":        {"RESEARCH_GITHUB_TOKEN", sharedToken, sharedToken},
		"empty token":  {"RESEARCH_GITHUB_TOKEN", "", ""},
		"empty owners": {"RESEARCH_GITHUB_PRIVATE_OWNERS", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeGitHub{}
			f.research(t, map[string]string{"RESEARCH_GITHUB_HELPER": helper, c.variable: c.value})
			f.authorization(t, apiOnly(c.token))
			assert.Zero(t, runs())
		})
	}
}

func TestResearchHelperFailureIsAnonymousWithAWarning(t *testing.T) {
	// Output that must reach neither the report nor the logs: the fixture
	// fails on any of its tokens.
	leak := "echo " + sharedToken + " >&2\necho RESEARCH_GITHUB_TOKEN=" + sharedToken + "\n"
	for name, c := range map[string]struct{ body, path, reason string }{
		"exit code":    {body: leak + "exit 3", reason: "exited with an error"},
		"unknown line": {body: leak + "echo " + ownerToken, reason: "unexpected output line"},
		"repeated":     {body: leak + "echo RESEARCH_GITHUB_TOKEN=" + ownerToken, reason: "unexpected output line"},
		"owner list":   {body: leak + "echo 'RESEARCH_GITHUB_PRIVATE_OWNERS=bad owner=" + ownerToken + "'", reason: "malformed private owner list"},
		"too long":     {body: leak + "head -c 70000 /dev/zero", reason: "output exceeds 64 KiB"},
		"open output":  {body: leak + "sleep 3 &", reason: "left its output open"},
		"relative":     {path: "helper", reason: "the path is not absolute"},
		"missing":      {path: "/nonexistent/helper", reason: "cannot be run"},
	} {
		t.Run(name, func(t *testing.T) {
			if c.path == "" {
				c.path, _ = writeHelper(t, c.body)
			}
			// Credentials for other work are never a fallback.
			f := &fakeGitHub{}
			r, out := f.research(t, map[string]string{"RESEARCH_GITHUB_HELPER": c.path, "GITHUB_TOKEN": deadToken, "GH_TOKEN": deadToken})
			f.authorization(t, apiOnly(""))
			assert.Equal(t, []string{"RESEARCH_GITHUB_HELPER failed, research is anonymous: " + c.reason}, helperWarnings(r.Warnings), out)
			assert.Empty(t, r.PrivateExamples)
			assert.True(t, slices.ContainsFunc(f.requests, func(req *http.Request) bool { return req.URL.Path == "/search/repositories" }))
		})
	}
}

func TestResearchHelperTimeoutHoldsWithALingeringChild(t *testing.T) {
	saved := researchHelperTimeout
	researchHelperTimeout = 200 * time.Millisecond
	t.Cleanup(func() { researchHelperTimeout = saved })
	helper, _ := writeHelper(t, "sleep 8 &\nsleep 8")
	f := &fakeGitHub{}
	start := time.Now()
	r, out := f.research(t, map[string]string{"RESEARCH_GITHUB_HELPER": helper})
	assert.Less(t, time.Since(start), 5*time.Second)
	assert.Equal(t, []string{"RESEARCH_GITHUB_HELPER failed, research is anonymous: timed out"}, helperWarnings(r.Warnings), out)
}

func TestLocalResearchDoesNotRunTheHelper(t *testing.T) {
	helper, runs := writeHelper(t, "exit 0")
	(&fakeGitHub{}).research(t, map[string]string{"RESEARCH_GITHUB_HELPER": helper})
	require.Equal(t, 1, runs(), "the helper is live")

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "relay.go"), []byte("package lib\nfunc EventRelay() {}\n"), 0o600))
	cmd := newResearchCommand()
	cmd.SetOut(&strings.Builder{})
	cmd.SetErr(&strings.Builder{})
	cmd.SetArgs([]string{"--repo", dir, "--query", "event relay"})
	require.Error(t, cmd.ExecuteContext(t.Context())) // the command needs a --github-* field
	_, err := handleCodeResearch(t.Context(), CodeResearchInput{Repo: dir, Query: "event relay"}, analyze.Deps{}, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, runs())
}

func TestResearchHelperUserIsNotToldToSetTheToken(t *testing.T) {
	helper, _ := writeHelper(t, "exit 0")
	for path, hints := range map[string]int{"": 1, helper: 0} {
		env := map[string]string{"GITHUB_TOKEN": deadToken}
		if path != "" {
			env["RESEARCH_GITHUB_HELPER"] = path
		}
		f := &fakeGitHub{repoStatus: http.StatusForbidden}
		_, out := f.research(t, env)
		assert.Equal(t, hints, strings.Count(out, "set RESEARCH_GITHUB_TOKEN"), "helper %q: %s", path, out)
	}
}

func TestResearchHelperStderrIsDropped(t *testing.T) {
	const marker = "helper-diagnostic"
	helper, runs := writeHelper(t, "echo "+marker+" >&2")
	captured, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	require.NoError(t, err)
	saved := os.Stderr
	os.Stderr = captured
	t.Cleanup(func() { os.Stderr = saved })
	(&fakeGitHub{}).research(t, map[string]string{"RESEARCH_GITHUB_HELPER": helper})
	written, err := os.ReadFile(captured.Name())
	require.NoError(t, err)
	require.NoError(t, captured.Close())
	require.Equal(t, 1, runs())
	assert.NotContains(t, string(written), marker)
}
