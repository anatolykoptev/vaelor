package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/forge"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/anatolykoptev/vaelor/internal/parser"
	"github.com/anatolykoptev/vaelor/internal/research"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
)

const (
	researchCommandName = "research"
	researchTimeout     = 45 * time.Second
)

func newResearchCommand() *cobra.Command {
	var in CodeResearchInput
	cmd := &cobra.Command{
		Use: researchCommandName, Short: "Find public GitHub implementations and optionally compare local code",
		Long: "Describe the task with --github-query. Optionally supply --repo to compare local code. No clone or external code execution. " +
			"GitHub is read anonymously unless RESEARCH_GITHUB_TOKEN is set. Private repositories are read only " +
			"for owners in RESEARCH_GITHUB_PRIVATE_OWNERS and are marked private. " +
			"RESEARCH_GITHUB_HELPER can name an executable that prints both settings for each request. " +
			"A model is asked only when RESEARCH_LLM_BASE and RESEARCH_LLM_MODEL are set, and receives only --github-query. " +
			"Only --github-* fields select external sources. Keep --github-query public. Output is JSON. " +
			"Missing examples are inconclusive. Check project issues, file counts and warnings.",
		Args: cobra.NoArgs, SilenceUsage: true, SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runResearch(cmd.Context(), cmd.OutOrStdout(), in, researchGitHub(cmd.Context(), in))
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&in.Repo, "repo", "", "trusted local checkout for comparison")
	flags.StringVar(&in.Query, "query", "", "private local terms, defaults to the public phrase for comparison")
	flags.StringVar(&in.Language, "language", "", "optional local language filter")
	flags.StringVar(&in.FileGlob, "file-glob", "", "optional file glob for local code")
	flags.StringVar(&in.GitHubQuery, "github-query", "", "public search phrase")
	flags.StringArrayVar(&in.GitHubRepos, "github-repo", nil, "owner/repo or owner/repo@commit instead of discovery (repeat up to three times)")
	flags.StringVar(&in.GitHubLanguage, "github-language", "", "optional language of external implementations")
	flags.StringVar(&in.GitHubPath, "github-path", "", "exact source path within one public repository")
	flags.StringVar(&in.GitHubSymbol, "github-symbol", "", "require this exact function or method in the external sample")
	flags.IntVar(&in.GitHubLimit, "github-limit", 0, "maximum examples (1-3, default 3)")
	flags.BoolVar(&in.GitHubSkipPrivate, "github-skip-private", false, "leave the configured private owners out of this request")
	flags.IntVar(&in.MaxTokens, "max-tokens", 0, "approximate output budget in tokens")
	return cmd
}

func runResearch(ctx context.Context, out io.Writer, in CodeResearchInput, client *forge.GitHubForge) error {
	data, err := researchJSON(ctx, in, client)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, string(data))
	return err
}

func (in CodeResearchInput) githubMode() bool {
	return in.GitHubQuery != "" || len(in.GitHubRepos) > 0 || in.GitHubSymbol != "" || in.GitHubPath != "" || in.GitHubLanguage != "" || in.GitHubLimit != 0 || in.GitHubSkipPrivate
}

// Keep the local root on the ordinary MCP validation and path-mapping path.
// Never turn a local slug into a clone, or inherit the server's GitHub
// credentials: only the RESEARCH_GITHUB_* settings reach the research client.
func githubResearchResult(ctx context.Context, in CodeResearchInput, deps analyze.Deps, client *forge.GitHubForge) *mcp.CallToolResult {
	limits := research.LocalReadLimits{
		MaxFileBytes: deps.MaxFileBytes,
		MaxRepoBytes: deps.MaxRepoBytes,
	}
	return researchDocument(ctx, in, deps, func(in CodeResearchInput) ([]byte, error) {
		return researchJSONWithLimits(ctx, in, client, limits)
	})
}

func researchDocument(ctx context.Context, in CodeResearchInput, deps analyze.Deps, produce func(CodeResearchInput) ([]byte, error)) *mcp.CallToolResult {
	if in.Repo != "" {
		if !filepath.IsAbs(in.Repo) {
			return errResult("GitHub research requires an absolute local checkout path")
		}
		root, cleanup, err := resolveRoot(ctx, in.Repo, "", deps)
		if err != nil {
			return errResult(err.Error())
		}
		defer cleanup()
		in.Repo = root
	}
	data, err := produce(in)
	if err != nil {
		return errResult(err.Error())
	}
	declareJSONDocument(ctx)
	return textResult(string(data))
}

func (in CodeResearchInput) checkResearchOptions() error {
	if in.Repo == "" && (in.Query != "" || in.Language != "" || in.FileGlob != "" || in.FindReuse) {
		return errors.New("local search options require a repo, or supply only github_query for public research")
	}
	if err := in.checkResearchBudget(); err != nil {
		return err
	}
	if in.IncludeBody || in.IncludeCallGraph || in.IncludeTests || in.FromFile != "" || in.ExpandHops != 0 {
		return errors.New("GitHub research supports a local language and file glob, without graph or body options")
	}
	return nil
}

func researchJSON(ctx context.Context, in CodeResearchInput, client *forge.GitHubForge) ([]byte, error) {
	return researchJSONWithLimits(ctx, in, client, research.LocalReadLimits{})
}

func researchJSONWithLimits(ctx context.Context, in CodeResearchInput, client *forge.GitHubForge, limits research.LocalReadLimits) ([]byte, error) {
	report, err := collectResearch(ctx, in, client, limits)
	if err != nil {
		return nil, err
	}
	return fitGitHubReport(report, researchBudget(in.MaxTokens, mcpmeta.DefaultBudget))
}

func collectResearch(ctx context.Context, in CodeResearchInput, client *forge.GitHubForge, limits research.LocalReadLimits) (*research.GitHubReport, error) {
	if err := in.checkResearchOptions(); err != nil {
		return nil, err
	}
	var local research.Input
	if in.Repo != "" {
		// This is the only permitted direction. Never construct a public
		// query from local terms, code, paths or history.
		if in.Query == "" && in.GitHubQuery != "" {
			in.Query = in.GitHubQuery
		}
		in.Language = strings.ToLower(strings.TrimSpace(in.Language))
		root, lookupErr := validateLocalLookup(in.Repo, in.Query, in.Language)
		if lookupErr != nil {
			return nil, lookupErr
		}
		local = research.Input{Root: root, Query: in.Query, Language: in.Language, FileGlob: in.FileGlob, LocalReadLimits: limits}
	}
	public := research.GitHubQuery{Query: in.GitHubQuery, Language: in.GitHubLanguage, Repos: in.GitHubRepos, Symbol: in.GitHubSymbol, Path: in.GitHubPath, Limit: in.GitHubLimit, Phrases: researchPhrases(), SkipPrivate: in.GitHubSkipPrivate}
	ctx, cancel := context.WithTimeout(ctx, researchTimeout)
	defer cancel()
	report, err := research.GitHubReuse(ctx, local, public, client)
	if err != nil {
		return nil, err
	}
	hintResearchToken(report, client)
	// Cancellation of the whole research request must reach its caller.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return report, nil
}

func (in CodeResearchInput) checkResearchBudget() error {
	if in.MaxTokens != 0 && in.MaxTokens < 256 {
		return errors.New("use at least 256 tokens for research")
	}
	return nil
}

func researchBudget(tokens, limit int) int {
	const bytesPerToken = 4
	if tokens > 0 && tokens < limit/bytesPerToken {
		return tokens * bytesPerToken
	}
	return limit
}

// Drop lower-ranked examples as whole records. Never truncate a permalink
// or present an incomplete JSON value to the agent.
func fitGitHubReport(r *research.GitHubReport, limit int) ([]byte, error) {
	for {
		b, err := json.Marshal(r)
		if err != nil || len(b) <= limit {
			return b, err
		}
		r.Truncated = true
		if !shrinkResearchReport(r) {
			return nil, errors.New("GitHub evidence exceeds the output budget, increase max_tokens or narrow the request")
		}
	}
}

// Keep the primary public evidence together. Discard a
// secondary row before losing the test or the call that connects them.
func shrinkResearchReport(r *research.GitHubReport) bool {
	switch {
	case len(r.PrivateExamples) > 1:
		r.PrivateExamples = r.PrivateExamples[:len(r.PrivateExamples)-1]
	case len(r.Examples) > 1:
		r.Examples = r.Examples[:len(r.Examples)-1]
	case dropUnlinkedMatch(r):
		return true
	case len(r.Queries) > 0:
		r.Queries, r.ModelQueries = nil, nil
		for i := range r.Projects {
			r.Projects[i].FoundBy = nil
		}
	case dropExtraProjects(r):
		return true
	case len(r.Examples) == 1 && trimExample(&r.Examples[0], r.Local):
		return true
	case len(r.PrivateExamples) == 1 && trimExample(&r.PrivateExamples[0], r.Local):
		return true
	default:
		return trimLocalEvidence(r)
	}
	return true
}

func trimLocalEvidence(r *research.GitHubReport) bool {
	for i := range r.Local {
		if trimLocalMatch(&r.Local[i]) {
			return true
		}
	}
	return false
}

func trimLocalMatch(m *research.LocalMatch) bool {
	if m.Caller != "" && m.TestLink != research.ViaCallerByName {
		m.Caller = ""
		return true
	}
	if m.Test != "" {
		m.Test, m.TestLink = "", ""
		return true
	}
	return false
}

// The top public and the top private example, whose rows stay.
func topExamples(r *research.GitHubReport) []research.Example {
	return slices.Concat(r.Examples[:min(len(r.Examples), 1)], r.PrivateExamples[:min(len(r.PrivateExamples), 1)])
}

// The highest-ranked example may belong to the last project.
func dropExtraProjects(r *research.GitHubReport) bool {
	top := topExamples(r)
	if len(top) == 0 {
		return false
	}
	before := len(r.Projects)
	r.Projects = slices.DeleteFunc(r.Projects, func(p research.ProjectScan) bool {
		return !slices.ContainsFunc(top, func(e research.Example) bool { return e.Repo == p.Repo })
	})
	return len(r.Projects) < before
}

// Keep the comparison target visible.
func dropUnlinkedMatch(r *research.GitHubReport) bool {
	if len(r.Local) < 2 {
		return false
	}
	for i := len(r.Local) - 1; i >= 0; i-- {
		name := r.Local[i].Location()
		if slices.ContainsFunc(topExamples(r), func(e research.Example) bool { return e.CompareWith == name }) {
			continue
		}
		r.Local = slices.Delete(r.Local, i, i+1)
		return true
	}
	return false
}

func trimExample(e *research.Example, local []research.LocalMatch) bool {
	switch {
	case e.NextCheck != "" || len(e.SharedTerms) > 0:
		e.NextCheck, e.SharedTerms = "", nil
	case len(e.CallsToInspect) > 0:
		e.CallsToInspect = e.CallsToInspect[:len(e.CallsToInspect)-1]
	case len(e.SharedCalls) > 1:
		e.SharedCalls = e.SharedCalls[:len(e.SharedCalls)-1]
	case e.RelatedTest != nil:
		e.RelatedTest = nil
	case e.Signature != "" || len(e.Calls) > 0:
		e.Signature, e.Calls = "", nil
	case e.Caller != nil || e.Test != nil:
		trimExampleReference(e)
	case len(e.SharedCalls) == 1:
		e.SharedCalls = nil
	case len(local) == 1 && e.CompareWith == local[0].Location() && e.CompareWith != "":
		// The one remaining local row already names this target.
		e.CompareWith = ""
	default:
		return false
	}
	return true
}

// Keep both hops of indirect test evidence together.
func trimExampleReference(e *research.Example) {
	if e.Caller != nil && (e.Test == nil || e.Test.Evidence != research.ViaCallerByName) {
		e.Caller = nil
	} else {
		e.Test = nil
	}
}

func validateLocalLookup(repo, query, language string) (string, error) {
	if strings.TrimSpace(repo) == "" || strings.TrimSpace(query) == "" {
		return "", errors.New("--repo and --query are required")
	}
	if language != "" && !slices.Contains(parser.SupportedLanguages(), strings.ToLower(language)) {
		return "", fmt.Errorf("unsupported --language %q", language)
	}
	root, err := filepath.Abs(repo)
	if err != nil {
		return "", fmt.Errorf("--repo: %w", err)
	}
	// The walk does not follow a symlink, so a linked root would look empty.
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("--repo: %w", err)
	}
	info, err := os.Stat(root)
	if err != nil {
		return "", fmt.Errorf("--repo: %w", err)
	}
	if !info.IsDir() {
		return "", errors.New("--repo must be a directory")
	}
	return root, nil
}
