package routes

import (
	"bytes"
	"regexp"
)

// PythonMatcher extracts HTTP routes from Python source code.
type PythonMatcher struct{}

func init() {
	Register(&PythonMatcher{})
}

// Language returns the language identifier for this matcher.
func (p *PythonMatcher) Language() string { return "python" }

// Server-side patterns.
var (
	// Flask: @app.route("/path", methods=["GET", "POST"]).
	pyFlaskRouteRe = regexp.MustCompile(
		`@\w+\.route\(\s*["']([^"']+)["']`,
	)

	// FastAPI: @router.get("/path"), @app.post("/path"), etc.
	pyFastAPIRe = regexp.MustCompile(
		`@\w+\.(get|post|put|delete|patch)\(\s*["']([^"']+)["']`,
	)

	// The statement a decorator stack applies to.
	pyDefRe = regexp.MustCompile(`(?m)^[ \t]*(?:async[ \t]+def|def|class)[ \t]`)
)

// Client-side patterns.
var (
	// requests.get("url"), httpx.post("url"), aiohttp.get("url").
	pyHTTPClientRe = regexp.MustCompile(
		`(?:requests|httpx|aiohttp)\.(get|post|put|delete|patch)\(\s*["']([^"']+)["']`,
	)
)

// Match scans Python source and returns all detected routes.
// Each returned Route has its Line field set to a 1-based line number — a hard
// prerequisite for the enclosing-function resolver. For a decorator route it is
// the line of the decorated def (or class); for a client call, of the match.
func (p *PythonMatcher) Match(source []byte) []Route {
	var routes []Route

	// Server: Flask @app.route.
	for _, loc := range pyFlaskRouteRe.FindAllSubmatchIndex(source, -1) {
		// loc layout: [full0,full1, g1s,g1e]
		raw := string(source[loc[2]:loc[3]])
		routes = append(routes, Route{
			Method:    "*",
			Path:      NormalizePath(raw),
			RawPath:   raw,
			Framework: "python",
			Side:      "server",
			Line:      decoratedLine(source, loc[0]),
		})
	}

	// Server: FastAPI @router.get / @app.post.
	for _, loc := range pyFastAPIRe.FindAllSubmatchIndex(source, -1) {
		// loc layout: [full0,full1, g1s,g1e, g2s,g2e]
		method := normalizeMethod(string(source[loc[2]:loc[3]]))
		raw := string(source[loc[4]:loc[5]])
		routes = append(routes, Route{
			Method:    method,
			Path:      NormalizePath(raw),
			RawPath:   raw,
			Framework: "python",
			Side:      "server",
			Line:      decoratedLine(source, loc[0]),
		})
	}

	// Client: requests / httpx / aiohttp.
	for _, loc := range pyHTTPClientRe.FindAllSubmatchIndex(source, -1) {
		// loc layout: [full0,full1, g1s,g1e, g2s,g2e]
		method := normalizeMethod(string(source[loc[2]:loc[3]]))
		raw := string(source[loc[4]:loc[5]])
		routes = append(routes, Route{
			Method:    method,
			Path:      NormalizePath(raw),
			RawPath:   raw,
			Framework: "python",
			Side:      "client",
			Line:      lineAt(source, loc[0]),
		})
	}

	return routes
}

// decoratedLine returns the line of the def or class that the decorator at
// offset applies to: a function symbol starts there, below its decorators. An
// "@..." that does not open its line (a comment, a string) keeps its own line.
func decoratedLine(source []byte, offset int) uint32 {
	lineStart := bytes.LastIndexByte(source[:offset], '\n') + 1
	if len(bytes.TrimSpace(source[lineStart:offset])) == 0 {
		if loc := pyDefRe.FindIndex(source[offset:]); loc != nil {
			return lineAt(source, offset+loc[0])
		}
	}
	return lineAt(source, offset)
}
