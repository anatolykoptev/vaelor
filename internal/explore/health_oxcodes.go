package explore

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/anatolykoptev/vaelor/internal/httputil"
	"github.com/anatolykoptev/vaelor/internal/oxcodes"
)

// oxCodesHealthMaxResults caps how many search hits each health probe collects.
// Large enough to detect density patterns across typical repos without flooding
// the aggregation layer with individual matches we never inspect one-by-one.
const oxCodesHealthMaxResults = 200

// Names of the ox-codes checks, as they appear in the report.
const (
	CheckTodoCount       = "todoCount"
	CheckUnhandledErrors = "unhandledErrors"
	CheckMagicNumbers    = "magicNumbers"
)

var errNoLanguage = errors.New("no language detected")

// OxCodesHealthChecks holds additional quality indicators from ox-codes scoped search.
type OxCodesHealthChecks struct {
	TodoCount       int `json:"todo_count,omitempty"`
	UnhandledErrors int `json:"unhandled_errors,omitempty"`
	MagicNumbers    int `json:"magic_numbers_in_functions,omitempty"`
	// Scope names the file set the counts cover. Empty means the whole repository;
	// "focus" means the file list of a focused report.
	Scope string `json:"scope,omitempty"`
	// LowerBound names focused counts that can miss matches omitted by the
	// ox-codes result cap. Their counts must not be read as exact.
	LowerBound []string `json:"lower_bound,omitempty"`
	// NotRun lists the checks that did not run. Their counts are unknown, not zero.
	NotRun []OxCodesCheckNotRun `json:"not_run,omitempty"`
}

// OxCodesCheckNotRun names one check that did not run and why.
type OxCodesCheckNotRun struct {
	Check  string `json:"check"`
	Reason string `json:"reason"`
}

// RunOxCodesHealthChecks runs additional quality checks via ox-codes scoped search.
// language is required by ox-codes; a check that cannot run is listed in NotRun.
// focusFiles is nil for a whole-repository report. When it is non-nil, counts
// include only matches in those repo-relative files; a capped match list is
// reported as a lower bound instead of a false exact count.
// Returns nil when client is nil.
func RunOxCodesHealthChecks(ctx context.Context, client *oxcodes.Client, root, language string, focusFiles []string) *OxCodesHealthChecks {
	if client == nil {
		return nil
	}

	checks := &OxCodesHealthChecks{}
	var files map[string]struct{}
	if focusFiles != nil {
		checks.Scope = "focus"
		files = make(map[string]struct{}, len(focusFiles))
		for _, file := range focusFiles {
			if rel, ok := healthRepoRelativePath(root, file); ok {
				files[rel] = struct{}{}
			}
		}
	}
	probes := []struct {
		check string
		count *int
		input oxcodes.ScopedSearchInput
	}{
		// TODO/FIXME/HACK/XXX density in comments.
		{CheckTodoCount, &checks.TodoCount, oxcodes.ScopedSearchInput{
			Pattern: "TODO|FIXME|HACK|XXX", Scope: "comments", IsRegex: true,
		}},
		// Unhandled errors: blank discard "_ =" pattern in function bodies.
		{CheckUnhandledErrors, &checks.UnhandledErrors, oxcodes.ScopedSearchInput{
			Pattern: `_ =`, Scope: "function_bodies", CaseSensitive: true,
		}},
		// Magic numbers in function bodies (2+ digit numbers, not 0 or 1).
		{CheckMagicNumbers, &checks.MagicNumbers, oxcodes.ScopedSearchInput{
			Pattern: `\b[2-9]\d+\b`, Scope: "function_bodies", IsRegex: true, CaseSensitive: true,
		}},
	}

	for _, p := range probes {
		p.input.Root, p.input.Language, p.input.MaxResults = root, language, oxCodesHealthMaxResults
		var result *oxcodes.SearchResponse
		err := errNoLanguage
		if language != "" {
			result, err = client.SearchScoped(ctx, p.input)
		}
		if err != nil {
			slog.Warn("health: ox-codes check did not run", "check", p.check, "err", err)
			checks.NotRun = append(checks.NotRun, OxCodesCheckNotRun{Check: p.check, Reason: notRunReason(err)})
			continue
		}
		if files == nil {
			*p.count = result.TotalMatches
			continue
		}
		count, incomplete := countHealthMatchesInFiles(result, root, files)
		*p.count = count
		if incomplete {
			checks.LowerBound = append(checks.LowerBound, p.check)
		}
	}

	return checks
}

// countHealthMatchesInFiles counts returned matches whose file belongs to the
// report's file list. incomplete is true when the ox-codes cap or a missing
// file path can hide further matches inside that list.
func countHealthMatchesInFiles(result *oxcodes.SearchResponse, root string, files map[string]struct{}) (count int, incomplete bool) {
	incomplete = result.Truncated || result.TotalMatches > len(result.Matches)
	for _, match := range result.Matches {
		rel, ok := healthRepoRelativePath(root, match.File)
		if !ok {
			incomplete = true
			continue
		}
		if _, inReport := files[rel]; inReport {
			count++
		}
	}
	return count, incomplete
}

// healthRepoRelativePath normalizes an ox-codes match path to the slash-form
// repo-relative shape used by snapshot file lists.
func healthRepoRelativePath(root, file string) (string, bool) {
	if file == "" {
		return "", false
	}
	if filepath.IsAbs(file) {
		rel, err := filepath.Rel(root, file)
		if err != nil {
			return "", false
		}
		file = rel
	}
	file = filepath.ToSlash(filepath.Clean(file))
	file = strings.TrimPrefix(file, "./")
	if file == "" || file == "." {
		return "", false
	}
	return file, true
}

// notRunReason says why a check did not run without echoing err, which can carry
// addresses, socket paths and server text. The full error goes to the log.
func notRunReason(err error) string {
	var status *httputil.StatusError
	var netErr net.Error
	switch {
	case errors.Is(err, errNoLanguage):
		return errNoLanguage.Error()
	case errors.As(err, &status):
		// ox-codes answers 400 with this prefix for a language it cannot parse.
		if status.Code == http.StatusBadRequest && strings.HasPrefix(status.Body, "unsupported language:") {
			return "unsupported language"
		}
		return fmt.Sprintf("ox-codes returned HTTP %d", status.Code)
	case errors.Is(err, context.Canceled):
		return "request cancelled"
	case errors.As(err, &netErr) && netErr.Timeout():
		return "ox-codes timed out"
	case errors.As(err, &netErr):
		return "ox-codes unreachable"
	default:
		return "ox-codes request failed"
	}
}
