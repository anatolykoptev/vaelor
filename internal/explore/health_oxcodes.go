package explore

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"path"
	"path/filepath"
	"strings"

	"github.com/anatolykoptev/vaelor/internal/httputil"
	"github.com/anatolykoptev/vaelor/internal/oxcodes"
)

// oxCodesHealthMaxResults caps how many search hits each whole-repository
// health probe collects. Large enough to detect density patterns across typical
// repos without flooding the aggregation layer with individual matches we never
// inspect one-by-one.
const oxCodesHealthMaxResults = 200

// oxCodesHealthFocusMaxResults raises the cap for focused reports. Their match
// list is filtered client-side, so a low cap can end before the focused files
// in path order and make a non-zero count look like zero.
const oxCodesHealthFocusMaxResults = 2000

// oxCodesHealthIncompleteZeroReason explains why a capped search with no
// focused matches is unknown rather than clean.
const oxCodesHealthIncompleteZeroReason = "search cap reached before the focused files"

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
// focusFiles is nil for a whole-repository report. When it is non-nil, the
// search is narrowed to their common directory where glob syntax can represent
// it, counts include only matches in those repo-relative files, and a capped
// match list is reported as incomplete instead of a false exact count.
// Returns nil when client is nil.
func RunOxCodesHealthChecks(ctx context.Context, client *oxcodes.Client, root, language string, focusFiles []string) *OxCodesHealthChecks {
	if client == nil {
		return nil
	}

	checks := &OxCodesHealthChecks{}
	var files map[string]struct{}
	fileGlob := ""
	maxResults := oxCodesHealthMaxResults
	if focusFiles != nil {
		checks.Scope = "focus"
		fileGlob = healthFocusFileGlob(focusFiles)
		maxResults = oxCodesHealthFocusMaxResults
		files = make(map[string]struct{}, len(focusFiles))
		for _, file := range focusFiles {
			files[file] = struct{}{}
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
		p.input.Root, p.input.Language, p.input.MaxResults = root, language, maxResults
		p.input.FileGlob = fileGlob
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
		count, incomplete := countHealthMatchesInFiles(result, files)
		if incomplete && count == 0 {
			checks.NotRun = append(checks.NotRun, OxCodesCheckNotRun{Check: p.check, Reason: oxCodesHealthIncompleteZeroReason})
			continue
		}
		*p.count = count
		if incomplete {
			checks.LowerBound = append(checks.LowerBound, p.check)
		}
	}

	return checks
}

// healthFocusFileGlob returns a glob covering the deepest directory shared by
// all focused files. The glob is a search narrowing hint only; callers still
// filter the returned matches to the exact file list. Characters that are
// glob metacharacters cannot be written literally in the glob, so their
// presence suppresses the hint.
func healthFocusFileGlob(focusFiles []string) string {
	var common []string
	for i, file := range focusFiles {
		dir := path.Dir(filepath.ToSlash(file))
		if dir == "." {
			return ""
		}
		parts := strings.Split(dir, "/")
		if i == 0 {
			common = parts
			continue
		}
		keep := 0
		for keep < len(common) && keep < len(parts) && common[keep] == parts[keep] {
			keep++
		}
		common = common[:keep]
		if len(common) == 0 {
			return ""
		}
	}
	if len(common) == 0 {
		return ""
	}
	dir := strings.Join(common, "/")
	if strings.ContainsAny(dir, ",{}[]*?\\") {
		return ""
	}
	return dir + "/**"
}

// countHealthMatchesInFiles counts returned matches whose file belongs to the
// report's file list. incomplete is true when the ox-codes cap can hide further
// matches inside that list.
func countHealthMatchesInFiles(result *oxcodes.SearchResponse, files map[string]struct{}) (count int, incomplete bool) {
	incomplete = result.Truncated || result.TotalMatches > len(result.Matches)
	for _, match := range result.Matches {
		if _, inReport := files[match.File]; inReport {
			count++
		}
	}
	return count, incomplete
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
