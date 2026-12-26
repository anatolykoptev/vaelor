package main

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/anatolykoptev/go-kit/llm"
	"github.com/anatolykoptev/vaelor/internal/fsutil"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/anatolykoptev/vaelor/internal/policy"
	"github.com/anatolykoptev/vaelor/internal/review"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// xmlCDATA wraps content in a CDATA section to prevent XML escaping of
// source code, tree diagrams, and other content with special characters.
// Use with `xml:",innerxml"` tag on struct fields.
type xmlCDATA struct {
	Inner string `xml:",innerxml"`
}

// wrapCDATA wraps a string in an XML CDATA section, escaping embedded "]]>" sequences.
func wrapCDATA(s string) string {
	s = strings.ReplaceAll(s, "]]>", "]]]]><![CDATA[>")
	return "<![CDATA[" + s + "]]>"
}

// maxInlineCharsDefault is the threshold above which output is saved to a file.
const maxInlineCharsDefault = 50_000

// errResult returns a CallToolResult representing a tool-level error.
func errResult(msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: msg}},
		IsError: true,
	}
}

// textResult returns a CallToolResult with text content.
func textResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: text}},
	}
}

// appendMetaFooter returns `body` with an `<!-- meta: <json> -->` footer only
// when `env` carries something actionable (see mcpmeta.Envelope.HasSignal) — a
// bare duration_ms is pure telemetry with zero analytic value to the consumer,
// so it is suppressed to cut response token footprint. Returns body unchanged
// otherwise.
//
// This is the SINGLE render site for the provenance envelope — called once by
// applyBudgetAndTook after budget shaping, from the merged envelope recorded
// by resolveRoot (path signals) and the tool (freshness/hint). No per-tool
// footer-folding helpers remain; the code knows whether provenance was
// recorded, it does not sniff the body for a sentinel.
func appendMetaFooter(body string, env mcpmeta.Envelope) string {
	if !env.HasSignal() {
		return body
	}
	js, err := json.Marshal(env)
	if err != nil {
		return body
	}
	// XML forbids "--" inside a comment. In marshaled JSON adjacent hyphens occur
	// only within strings (a number never has two in a row), so escaping the
	// second one keeps the decoded values identical.
	safe := strings.ReplaceAll(string(js), "--", `-\u002d`)
	return body + "\n\n<!-- meta: " + safe + " -->"
}

// spillFetchHint renders the retrieval instructions appended to every spill
// notice. The spilled file lives on the MCP SERVER host — a remote client
// cannot Read that path, so the notice must name the read_output tool (which
// pages the file over MCP) alongside the same-host Read fallback. A bare
// server-local path is exactly the silent data loss of #796.
func spillFetchHint(path string) string {
	return fmt.Sprintf("File is on the MCP server host — remote clients: call "+
		"read_output(name=%q, offset=0) to page through it; same-host agents: use Read.",
		filepath.Base(path))
}

// largeTextResult returns a text result, saving to file if content exceeds maxInlineCharsDefault.
// When outputDir is empty or content is small, returns inline text.
// When saved to file, returns a short summary with the file path.
func largeTextResult(text, toolName, outputDir string) *mcp.CallToolResult {
	if outputDir == "" || len(text) <= maxInlineCharsDefault {
		return textResult(text)
	}
	path, ok := saveToFile(text, toolName, outputDir)
	if !ok {
		return textResult(text)
	}
	summary := fmt.Sprintf("%s: output %d chars saved to: %s\n\n%s",
		toolName, len(text), path, spillFetchHint(path))
	return textResult(summary)
}

// outputEntryTTL bounds how long spill files remain in outputDir. The pointer
// is consumed within one agent turn, so an hour is generous.
const outputEntryTTL = time.Hour

// saveToFile writes content to a timestamped file in outputDir.
// Returns the file path and true on success, or empty string and false on error.
func saveToFile(content, toolName, outputDir string) (string, bool) {
	if err := os.MkdirAll(outputDir, 0o750); err != nil { //nolint:mnd
		return "", false
	}

	filename := fmt.Sprintf("%s_%d.txt", toolName, time.Now().UnixNano())
	path := filepath.Join(outputDir, filename)

	// File must be world-readable so the consuming agent (running as a different user) can access it.
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil { //nolint:mnd,gosec
		return "", false
	}
	reapOutputDir(outputDir, time.Now())

	return path, true
}

// spillNameRe matches the names our writers give spill files:
// <tool>_<UnixNano>.<ext> from saveToFile (.txt) and saveAnalysisFile
// (.xml, .json, .txt). Anything else in outputDir is not ours to delete.
var spillNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]*_[0-9]{15,20}\.(?:txt|xml|json)$`)

// reapBatch caps how many of our own regular spill files one reap pass
// examines. The directory is listed by name and filtered by spillNameRe before
// any stat, and only regular files count against the cap, so unrelated entries
// and spill-shaped directories or symlinks never starve the pass; the fresh
// spill files that can fill the cap expire within outputEntryTTL.
const reapBatch = 256

// reapInterval is the least time between two reap passes over one directory.
// A pass lists the whole directory, so a spill pays that cost at most once per
// interval however many spills a minute the server writes.
const reapInterval = time.Minute

// reapLast records when each directory was last reaped (dir -> time.Time).
var reapLast sync.Map

// reapDue reports whether dir may be reaped at now, and claims the slot when
// it may, so concurrent spills run at most one pass per interval.
func reapDue(dir string, now time.Time) bool {
	for {
		prev, loaded := reapLast.Load(dir)
		if !loaded {
			if _, raced := reapLast.LoadOrStore(dir, now); !raced {
				return true
			}
			continue
		}
		if now.Sub(prev.(time.Time)) < reapInterval { //nolint:forcetypeassert // only reapDue stores here
			return false
		}
		if reapLast.CompareAndSwap(dir, prev, now) {
			return true
		}
	}
}

// reapOutputDir deletes our own spill files in outputDir that are older than
// outputEntryTTL: regular files (never a symlink or directory) whose name
// matches spillNameRe. outputDir is the dedicated spill directory (read_output
// serves it), so an aged file with a spill name in it is ours. At most one
// pass per reapInterval per directory. Cleanup is best-effort: a missing
// directory, unreadable entry, or concurrent delete must never fail the save
// that triggered it.
func reapOutputDir(outputDir string, now time.Time) {
	if reapDue(outputDir, now) {
		reapOutputDirBatch(outputDir, now, reapBatch)
	}
}

// reapOutputDirBatch is one unthrottled reap pass with the batch cap as a
// parameter.
func reapOutputDirBatch(outputDir string, now time.Time, batch int) {
	dir, err := os.Open(outputDir) //nolint:gosec // operator-configured spill directory
	if err != nil {
		return
	}
	names, _ := dir.Readdirnames(-1) // a partial listing still reaps what it got
	_ = dir.Close()
	cutoff := now.Add(-outputEntryTTL)
	examined := 0
	for _, name := range names {
		if !spillNameRe.MatchString(name) {
			continue
		}
		path := filepath.Join(outputDir, name)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if examined++; examined > batch {
			return
		}
		if info.ModTime().Before(cutoff) {
			_ = os.Remove(path)
		}
	}
}

// xmlMarshalFileResult marshals v as compact XML and always saves to file.
// Falls back to inline when outputDir is empty.
func xmlMarshalFileResult(v any, toolName, outputDir string) *mcp.CallToolResult {
	data, err := xml.Marshal(v)
	if err != nil {
		return errResult(fmt.Sprintf("marshal: %s", err))
	}
	text := xml.Header + string(data)
	if outputDir == "" {
		return textResult(text)
	}
	path, ok := saveToFile(text, toolName, outputDir)
	if !ok {
		return textResult(text)
	}
	summary := fmt.Sprintf("%s: output %d chars saved to: %s\n\n%s",
		toolName, len(text), path, spillFetchHint(path))
	return textResult(summary)
}

// xmlMarshalResult marshals v as compact XML and returns it via largeTextResult.
func xmlMarshalResult(v any, toolName, outputDir string) *mcp.CallToolResult {
	data, err := xml.Marshal(v)
	if err != nil {
		return errResult(fmt.Sprintf("marshal: %s", err))
	}
	return largeTextResult(xml.Header+string(data), toolName, outputDir)
}

// xmlMarshalErrorFragment renders the fallback a string-returning XML formatter
// emits when xml.Marshal fails on its response struct: a bare, properly-escaped
// <error> fragment (no xml.Header prolog), matching the marshalSiteAnalyze
// idiom. Marshal of the all-string response structs in this package effectively
// never fails, but errcheck requires the branch, and a hand-rolled raw-%s
// fallback here would reintroduce the exact manual-XML-string-concatenation
// class this migration removes.
func xmlMarshalErrorFragment(err error) string {
	return fmt.Sprintf("<error>%s</error>", escapeXML(err.Error()))
}

// marshalXMLDocument renders a complete XML document for response ladders.
// If encoding fails, keep the standard error fragment without a prolog.
func marshalXMLDocument(v any) string {
	data, err := xml.Marshal(v)
	if err != nil {
		return xmlMarshalErrorFragment(err)
	}
	return xml.Header + string(data)
}

// xmlMarshalFragment marshals v as a bare XML fragment (no xml.Header prolog),
// falling back to a well-formed <error> fragment on the effectively-impossible
// marshal error (see xmlMarshalErrorFragment). This is the single wrapper for
// the all-string XML response formatters in this package: it collapses the
// repeated `b, err := xml.Marshal(v); if err != nil { return
// xmlMarshalErrorFragment(err) }; return string(b)` boilerplate into one place.
// The header-prefixed variants stay separate (formatAnalysisXML emits
// xml.Header; xmlMarshalResult / xmlMarshalFileResult return *CallToolResult).
func xmlMarshalFragment(v any) string {
	b, err := xml.Marshal(v)
	if err != nil {
		return xmlMarshalErrorFragment(err)
	}
	return string(b)
}

// jsonMarshalResult marshals v as compact JSON and returns it via textResult.
// Mirrors xmlMarshalResult's error idiom for the (much more common) plain-JSON
// response path: small/medium tool outputs that don't need the file-overflow
// handling largeTextResult provides.
func jsonMarshalResult(v any) *mcp.CallToolResult {
	data, err := json.Marshal(v)
	if err != nil {
		return errResult(fmt.Sprintf("marshal: %s", err))
	}
	return textResult(string(data))
}

// generateNarrative produces an LLM narrative from structured data.
// Returns empty string on any error (non-fatal, including ErrLLMUnavailable from NoOp).
// client must be non-nil; pass llm.NoOp{} when LLM is not configured.
// narrativeTimeout caps the LLM narrative generation in generateNarrative.
// Matches the codegraph package's narrativeTimeout — narrative is best-effort
// and must not eat the tool's remaining timeout budget.
const helpersNarrativeTimeout = 15 * time.Second

func generateNarrative(ctx context.Context, client llm.Completer, systemPrompt string, data any, promptPrefix string) string {
	dataJSON, err := json.Marshal(data)
	if err != nil {
		return ""
	}
	// Detach from the tool's context: narrative is best-effort. A slow LLM
	// must not consume the remaining tool timeout budget — the caller's
	// primary data is already assembled; narrative is enrichment.
	narrCtx, cancel := context.WithTimeout(context.Background(), helpersNarrativeTimeout)
	defer cancel()
	narrative, err := client.Complete(narrCtx, systemPrompt, promptPrefix+string(dataJSON))
	if err != nil {
		return ""
	}
	return narrative
}

// escapeXML escapes special XML characters in a string.
func escapeXML(s string) string {
	var b strings.Builder
	if err := xml.EscapeText(&b, []byte(s)); err != nil {
		return s // fallback to raw string on error
	}
	return b.String()
}

// capitalizeFirst returns s with the first Unicode letter uppercased.
func capitalizeFirst(s string) string {
	if s == "" {
		return s
	}
	r := []rune(s)
	r[0] = unicode.ToUpper(r[0])
	return string(r)
}

// policyFileMaxBytes bounds a source file read for policy evaluation.
const policyFileMaxBytes = 2 << 20

func applyPolicy(_ context.Context, root string, r *review.DeltaResult) []policy.Finding {
	p, err := policy.LoadWithDefaults(root, os.Getenv("GOCODE_DEFAULT_POLICY"))
	if err != nil || p == nil {
		return nil
	}
	return p.Apply(r, policySourceReader(root))
}

// policySourceReader returns the source-file callback for policy evaluation.
// Paths come from the reviewed diff, so reads refuse symlinks, special files
// and escapes from root and are bounded.
func policySourceReader(root string) func(path string) string {
	return func(path string) string {
		b, err := fsutil.ReadRepoFile(root, path, policyFileMaxBytes)
		if err != nil {
			fsutil.ReportRefusal("review.policy_file", path, err)
			return ""
		}
		return string(b)
	}
}
