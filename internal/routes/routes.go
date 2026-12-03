package routes

import (
	"bytes"
	"regexp"
	"strings"
	"sync"
)

// Route represents an HTTP route extracted from source code.
type Route struct {
	Method    string // "GET", "POST", "*"
	Path      string // normalized path
	RawPath   string // original path from source
	Handler   string // symbol name
	Framework string // "net/http", "chi", "express", etc.
	File      string
	Line      uint32
	Side      string // "server" or "client"
}

// RouteMatcher extracts routes from source code for a specific language.
type RouteMatcher interface {
	Language() string
	Match(source []byte) []Route
}

var (
	registryMu sync.RWMutex
	matchers   = make(map[string][]RouteMatcher)
)

// Register adds a matcher to the global registry.
func Register(m RouteMatcher) {
	registryMu.Lock()
	defer registryMu.Unlock()

	lang := m.Language()
	matchers[lang] = append(matchers[lang], m)
}

// lineAt returns the 1-based line number of the byte at offset within source.
// It counts the number of newlines before offset and adds 1.
func lineAt(source []byte, offset int) uint32 {
	if offset <= 0 {
		return 1
	}
	if offset > len(source) {
		offset = len(source)
	}
	return uint32(bytes.Count(source[:offset], []byte{'\n'})) + 1
}

// ExtractAll runs all registered matchers for the given language and returns
// the combined set of discovered routes.
func ExtractAll(language string, source []byte) []Route {
	registryMu.RLock()
	ms := matchers[language]
	registryMu.RUnlock()

	var all []Route
	for _, m := range ms {
		all = append(all, m.Match(source)...)
	}

	return all
}

// paramColonRe matches colon-style path parameters like :id, :userId.
// The trailing \?? also consumes the optional-marker used by Express/NestJS/
// path-to-regexp so that :id? normalizes to * (not *?) and is not classified
// as a query-string fragment by IsJunkPath rule 1.
var paramColonRe = regexp.MustCompile(`/:([A-Za-z_][A-Za-z0-9_]*)\??`)

// paramBraceRe matches brace-style path parameters like {id}, {userId}.
var paramBraceRe = regexp.MustCompile(`/\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// doubleSlashRe matches consecutive slashes.
var doubleSlashRe = regexp.MustCompile(`//+`)

// NormalizePath normalizes a route path:
//   - Strips URL scheme and host (if the path contains "://")
//   - Ensures a leading slash
//   - Replaces path parameters (:id, {id}) with *
//   - Cleans double slashes
func NormalizePath(raw string) string {
	p := raw

	// Strip scheme + host.
	if idx := strings.Index(p, "://"); idx >= 0 {
		// Find the first slash after the host.
		rest := p[idx+len("://"):]
		if slashIdx := strings.Index(rest, "/"); slashIdx >= 0 {
			p = rest[slashIdx:]
		} else {
			p = "/"
		}
	}

	// Ensure leading slash.
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}

	// Replace :param with *.
	p = paramColonRe.ReplaceAllString(p, "/*")

	// Replace {param} with *.
	p = paramBraceRe.ReplaceAllString(p, "/*")

	// Clean double slashes.
	p = doubleSlashRe.ReplaceAllString(p, "/")

	// Remove trailing slash (except root).
	if len(p) > 1 {
		p = strings.TrimRight(p, "/")
	}

	return p
}

// RouteKey returns the canonical method + normalized path key used when
// matching routes.
func RouteKey(r Route) string {
	return r.Method + " " + NormalizePath(r.Path)
}
