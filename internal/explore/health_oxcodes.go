package explore

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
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
// Returns nil when client is nil.
func RunOxCodesHealthChecks(ctx context.Context, client *oxcodes.Client, root, language string) *OxCodesHealthChecks {
	if client == nil {
		return nil
	}

	checks := &OxCodesHealthChecks{}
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
		*p.count = result.TotalMatches
	}

	return checks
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
