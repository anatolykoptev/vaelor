package research

import (
	"cmp"
	"io/fs"
	"math"
	"slices"
	"strings"
	"unicode"

	"github.com/anatolykoptev/go-kit/rerank"
	"github.com/anatolykoptev/vaelor/internal/forge"
	"github.com/anatolykoptev/vaelor/internal/lextoken"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

// A mixed-script question can contain a technical phrase in the language
// of the code. Keep that vocabulary for both discovery and source ranking.
// Never translate, expand a qualifier or synthesize a private search term.
func taskVocabulary(text string) string {
	if strings.ContainsAny(text, "\":") || !strings.ContainsFunc(text, func(r rune) bool {
		return unicode.IsLetter(r) && !unicode.Is(unicode.Latin, r)
	}) {
		return text
	}
	var terms []string
	for _, word := range strings.Fields(text) {
		if strings.ContainsFunc(word, func(r rune) bool { return unicode.Is(unicode.Latin, r) }) {
			terms = append(terms, word)
		}
	}
	if len(terms) < 2 {
		return text
	}
	return strings.Join(terms, " ")
}

// Use the user's literal search for short technical phrases. For prose,
// split on grammatical boundaries so that "how do I ..." cannot consume
// the repository budget. Only the explicitly public text enters this pass.
// An optional model adds phrases afterwards from that same public text.
func discoveryPhrases(text string) []string {
	words := strings.Fields(text)
	if strings.ContainsAny(text, "\":") {
		return []string{text}
	}
	groups := taskPhrases(words)
	if len(groups) == 0 {
		return nil
	}
	if len(groups) == 1 && len(groups[0]) == len(words) && len(words) <= shortPhrase {
		text = strings.Join(groups[0], " ")
		if len(words) <= 2 {
			return []string{text}
		}
		return []string{text, strings.Join(words[:2], " ")}
	}
	// Search repository metadata for the subject. Search indexed README
	// text with extra context as an independent route to less obvious names.
	subject := topicPhrase(groups)
	if extra := contextPhrase(groups, subject); extra != "" {
		return []string{subject, extra}
	}
	return []string{subject}
}

const shortPhrase = 4

func contextPhrase(groups [][]string, subject string) string {
	var other []string
	seen := strings.Fields(subject)
	for i, group := range groups {
		// A complete clause after a connector can describe a different
		// subsystem. Give it an independent route into the sample.
		line := strings.ToLower(strings.Join(group, " "))
		mentions := strings.Contains(line, subject)
		if mentions && len(other) >= shortPhrase {
			return strings.Join(other[:shortPhrase], " ") + " in:readme"
		}
		// A separate two-word subject at the end is easily lost when a
		// README query spends its entire budget on the opening clause.
		lastPair := i == len(groups)-1 && len(group) == 2 && !strings.Contains(subject, ".")
		if i > 0 && !mentions && (len(group) == shortPhrase || lastPair) {
			return line
		}
		for _, word := range group {
			w := strings.ToLower(word)
			if !slices.Contains(seen, w) && !slices.Contains(other, w) {
				other = append(other, w)
			}
		}
	}
	if len(other) == 0 {
		return ""
	}
	seen = append(seen, other...)
	return strings.Join(seen[:min(shortPhrase, len(seen))], " ") + " in:readme"
}

// A technical term may itself be the library name. Use the second request
// for that name when it dominates the first page, or for the exact public
// topic corresponding to a dotted name. GitHub can select among terms the
// user supplied but cannot inject a new search string.
func followupPhrase(subject, fallback string, hits []forge.RepoSearchResult) string {
	if !strings.HasSuffix(fallback, " in:readme") {
		return fallback
	}
	word, _, pair := strings.Cut(subject, " ")
	topic := strings.ReplaceAll(subject, ".", "-")
	seen := make(map[string]bool)
	count, exact := 0, 0
	for _, h := range hits {
		id := strings.ToLower(h.FullName)
		if h.Archived || seen[id] || !validCandidate(h.FullName) {
			continue
		}
		seen[id] = true
		if topic != subject && slices.Contains(h.Topics, topic) {
			return "topic:" + topic
		}
		_, name, _ := strings.Cut(id, "/")
		if strings.Contains(name, word) {
			count++
		}
		if name == word {
			exact++
		}
	}
	// Require two exact names and at least two thirds of distinct hits.
	if pair && exact >= 2 && 3*count >= 2*len(seen) {
		return word
	}
	return fallback
}

func validCandidate(name string) bool {
	slug, err := forge.NormalizeGitHubRepo(name)
	return err == nil && slug == name && fs.ValidPath(slug)
}

func taskPhrases(words []string) [][]string {
	var out [][]string
	var phrase []string
	for _, raw := range words {
		word := strings.TrimFunc(raw, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '+' && r != '#'
		})
		if taskSeparator(strings.ToLower(word)) {
			if len(phrase) > 0 {
				out = append(out, phrase)
				phrase = nil
			}
			continue
		}
		phrase = append(phrase, word)
	}
	if len(phrase) > 0 {
		out = append(out, phrase)
	}
	return out
}

func taskSeparator(word string) bool {
	switch word {
	case "code", "file", "function", "method":
		// Useful compounds include "code search" and "file watcher".
		return false
	case "", "a", "an", "i", "we", "my", "me", "do", "to", "in", "on", "of", "by", "at", "if", "it",
		"or", "as", "is", "be", "should", "would", "could", "please", "while", "during", "after", "before",
		"without", "through", "via", "within", "about", "between", "against", "their", "handle", "until":
		return true
	}
	return reuseStopwords[word] || lextoken.IsStopword(word)
}

func taskVerb(word string) bool {
	switch word {
	case "convert", "validate", "process", "merge":
		return true
	}
	return taskDirection(word) != ""
}

func taskDirection(word string) string {
	switch word {
	case "parse", "read", "load", "extract", "decode", "deserialize":
		return "read"
	case "write", "encode", "generate", "render", "serialize":
		return "write"
	}
	return ""
}

// An imperative often names the object before it describes the output.
// For "decode a Rust syntax tree into JSON", search for "syntax tree".
// Retain the verb and all qualifiers for ranking the actual source.
func operationObject(groups [][]string) string {
	words := groups[0]
	if !taskVerb(strings.ToLower(words[0])) {
		return ""
	}
	words = words[1:]
	separate := len(words) == 0
	if separate && len(groups) > 1 {
		words = groups[1]
	}
	if len(words) < 2 {
		return ""
	}
	if len(words) > 2 {
		switch {
		case slices.Contains(parser.SupportedLanguages(), strings.ToLower(words[0])):
			words = words[1:]
		case separate:
			// A long independent clause has no obvious two-word boundary.
			return ""
		}
	}
	return strings.ToLower(strings.Join(words[:2], " "))
}

// Favor a complete two-word chunk over an arbitrary slice. An acronym
// or dotted technical term is often more specific than surrounding prose.
func topicPhrase(groups [][]string) string {
	best, score := "", -1
	for _, group := range groups {
		for i, word := range group {
			if strings.Contains(word, ".") || (strings.Contains(word, "-") && strings.ToUpper(word) == word) {
				return strings.ToLower(word)
			}
			part := group[i:min(i+2, len(group))]
			n := len(part)
			if len(part) == len(group) {
				n++
			}
			if len(word) >= 2 && strings.ToUpper(word) == word {
				n += 2
			}
			if i == 0 && len(group) > 2 {
				// Requests often start with a verb followed by a noun phrase.
				n--
			}
			if n > score {
				best, score = strings.ToLower(strings.Join(part, " ")), n
			}
		}
	}
	return cmp.Or(operationObject(groups), best)
}

// Fuse ranks only after validating and deduplicating the candidates.
// A result repeated by a provider cannot promote itself by repetition.
func mergeTargets(pages [][]forge.RepoSearchResult, query reuseQuery, suggested ...reuseQuery) []githubTarget {
	repos := make(map[string]forge.RepoSearchResult)
	lists := make([][]string, len(pages))
	for i, hits := range pages {
		for _, h := range hits {
			if h.Archived || !validCandidate(h.FullName) {
				continue
			}
			key := strings.ToLower(h.FullName)
			if _, ok := repos[key]; !ok {
				repos[key] = h
			}
			lists[i] = append(lists[i], key)
		}
	}
	// Each page contributes to just three inspections. With the default
	// smoothing for long lists even the last hit can displace the first
	// simply by appearing twice.
	ranked := rerank.RRF(githubMaxRepos, lists...)
	for i, hit := range ranked {
		// A model phrase names the kind of library in other words than the
		// description. Score it on its own, so it can only raise a project.
		relevance := projectRelevance(query, repos[hit.ID])
		for _, q := range suggested {
			relevance = max(relevance, projectRelevance(q, repos[hit.ID]))
		}
		ranked[i].Score *= relevance
	}
	slices.SortStableFunc(ranked, func(a, b rerank.Fused) int { return cmp.Compare(b.Score, a.Score) })
	includeTopicContext(ranked, repos, query)
	targets := make([]githubTarget, 0, githubMaxRepos)
	for _, hit := range ranked[:min(len(ranked), githubMaxRepos)] {
		repo := repos[hit.ID]
		targets = append(targets, githubTarget{repo: repo.FullName, public: repo.PublicMeta})
	}
	return targets
}

func topicStem(topic string) string {
	return stemWord(strings.ReplaceAll(strings.ToLower(topic), "-", ""))
}

// Give a full phrase more credit than scattered mentions. A tagged
// phrase also disambiguates short qualifiers (e.g. UTF-16). Count the
// strongest evidence once even when the description repeats a topic.
func (q reuseQuery) phraseWeight(h forge.RepoSearchResult) float64 {
	for _, topic := range h.Topics {
		if _, ok := q.joined[topicStem(topic)]; ok {
			return 2
		}
	}
	if len(q.joined) > 0 {
		for phrase := range joinedTerms(h.Description) {
			if _, ok := q.joined[phrase]; ok {
				return 1
			}
		}
	}
	return 0
}

// If every slot would go to the same topic, keep one project that also
// names the requested context. Leave a diverse selection alone.
func includeTopicContext(ranked []rerank.Fused, repos map[string]forge.RepoSearchResult, q reuseQuery) {
	if len(ranked) <= githubMaxRepos {
		return
	}
	for _, topic := range repos[ranked[0].ID].Topics {
		pair, ok := q.joined[topicStem(topic)]
		hasTopic := func(hit rerank.Fused) bool { return slices.Contains(repos[hit.ID].Topics, topic) }
		if !ok || slices.ContainsFunc(ranked[:githubMaxRepos], func(hit rerank.Fused) bool { return !hasTopic(hit) }) {
			continue
		}
		for i, hit := range ranked {
			if !hasTopic(hit) {
				continue
			}
			h := repos[hit.ID]
			_, name, _ := strings.Cut(h.FullName, "/")
			words := make(map[string]bool)
			q.addTerms(words, name+" "+h.Description)
			if slices.ContainsFunc(q.terms, func(t reuseTerm) bool {
				return t.stem != pair[0] && t.stem != pair[1] && words[t.stem]
			}) {
				if i >= githubMaxRepos {
					ranked[githubMaxRepos-1], ranked[i] = hit, ranked[githubMaxRepos-1]
				}
				return
			}
		}
	}
}

// Repository names are stronger than tags and prose. Popularity can
// break a close decision only when the metadata also matches the request.
func projectRelevance(q reuseQuery, h forge.RepoSearchResult) float64 {
	_, name, _ := strings.Cut(h.FullName, "/")
	names, description := map[string]bool{}, map[string]bool{}
	q.addTerms(names, name)
	q.addTerms(description, h.Description+" "+strings.Join(h.Topics, " "))
	var weight float64
	for _, term := range q.terms {
		switch {
		case names[term.stem]:
			weight += 2
		case description[term.stem]:
			weight++
		}
	}
	weight += q.phraseWeight(h)
	if weight == 0 {
		// A README-only hit can fill a gap without outranking a
		// project whose own description identifies the subject.
		const readmeOnlyWeight = 0.5
		return readmeOnlyWeight
	}
	const maxPopularityBonus = 0.5
	bonus := min(maxPopularityBonus, math.Log10(1+float64(max(0, h.Stars)))/10)
	return weight * (1 + bonus)
}
