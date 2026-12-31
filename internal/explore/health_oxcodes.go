package explore

import (
	"context"
	"errors"
	"log/slog"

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

var errNoLanguage = errors.New("no language given and none detected")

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
			checks.NotRun = append(checks.NotRun, OxCodesCheckNotRun{Check: p.check, Reason: err.Error()})
			continue
		}
		*p.count = result.TotalMatches
	}

	return checks
}
