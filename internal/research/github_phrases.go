package research

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/anatolykoptev/go-kit/llm"
)

const (
	// The limit includes a cold model load. It is a ceiling: discovery
	// waits for the model only after its own searches have returned.
	phraseTimeout     = 5 * time.Second
	maxModelPhrases   = 2
	maxPhraseWords    = 4
	maxPhraseRunes    = 40
	phraseMaxTokens   = 120
	phraseTemperature = 0.1
)

// PhraseSource asks a model for repository search phrases. The argument is
// the public GitHubQuery.Query and nothing else. It returns the raw answer.
type PhraseSource func(ctx context.Context, public string) (string, error)

// NewPhraseSource returns nil, which disables model phrases, unless both an
// OpenAI-compatible base URL and a model name are configured.
func NewPhraseSource(baseURL, apiKey, model string) PhraseSource {
	if baseURL == "" || model == "" {
		return nil
	}
	if apiKey == "" {
		// The client refuses an empty key. A local server ignores this one.
		apiKey = "no-key"
	}
	// One attempt: a slow endpoint must not be asked twice. The default
	// transport never sends a loopback address to an environment proxy.
	client := llm.NewClient(baseURL, apiKey, model, llm.WithMaxRetries(1),
		llm.WithMaxTokens(phraseMaxTokens), llm.WithTemperature(phraseTemperature))
	return func(ctx context.Context, public string) (string, error) {
		return client.CompleteRaw(ctx, phraseMessages(public))
	}
}

func phraseMessages(public string) []llm.Message {
	const system = "You write GitHub repository search queries. Reply with only a JSON array of 4 different strings, best first. " +
		"Each string is 1 to 3 English words. Name the kind of library that solves the task, with the established technical " +
		"term its README would use. Never repeat the wording of the task and never add the programming language."
	messages := []llm.Message{{Role: "system", Content: system}}
	for _, shot := range [][2]string{
		{"show progress while a long command runs in the terminal", `["progress bar", "terminal spinner", "cli progress", "tui progress"]`},
		{"send emails from my program", `["smtp client", "email library", "mail sender", "email"]`},
		{"прочитать таблицу excel", `["excel", "xlsx reader", "spreadsheet parser", "xlsx"]`},
		{"make sure only one copy of a job runs across several servers", `["distributed lock", "leader election", "redis lock", "job lock"]`},
		{"convert markdown files to web pages", `["markdown parser", "static site generator", "markdown html", "markdown"]`},
	} {
		messages = append(messages, llm.Message{Role: "user", Content: "Task: " + shot[0]},
			llm.Message{Role: "assistant", Content: shot[1]})
	}
	return append(messages, llm.Message{Role: "user", Content: "Task: " + public})
}

type modelAnswer struct {
	raw string
	err error
}

// askPhrases starts the request beside the first repository searches. The
// returned function waits for it and yields validated phrases, or a warning.
func askPhrases(ctx context.Context, source PhraseSource, public string) func() ([]string, string) {
	if source == nil {
		return func() ([]string, string) { return nil, "" }
	}
	ctx, cancel := context.WithTimeout(ctx, phraseTimeout)
	done := make(chan modelAnswer, 1)
	go func() {
		defer cancel()
		raw, err := source(ctx, public)
		done <- modelAnswer{raw, err}
	}()
	return func() ([]string, string) {
		var answer modelAnswer
		select {
		case answer = <-done:
		case <-ctx.Done():
			// The answer may have arrived while the searches were running.
			select {
			case answer = <-done:
			default:
				answer.err = ctx.Err()
			}
		}
		if errors.Is(answer.err, context.DeadlineExceeded) {
			return nil, "model search phrases skipped: the model timed out"
		}
		if llm.ClassifyErrorType(answer.err) == "empty_completion" {
			return nil, "model search phrases skipped: the answer was unusable (empty, check that model reasoning is off)"
		}
		if answer.err != nil {
			return nil, "model search phrases skipped: the model is unavailable"
		}
		phrases := parsePhrases(answer.raw)
		if len(phrases) == 0 {
			return nil, "model search phrases skipped: the answer was unusable"
		}
		return phrases, ""
	}
}

// Model output is untrusted. Accept a JSON array of strings, and from it
// only short plain phrases that cannot act as GitHub search syntax.
func parsePhrases(raw string) []string {
	var items []string
	if err := json.Unmarshal([]byte(llm.ExtractJSON(raw)), &items); err != nil {
		return nil
	}
	var out []string
	for _, item := range items {
		if phrase := plainPhrase(item); phrase != "" && !slices.Contains(out, phrase) {
			out = append(out, phrase)
		}
	}
	return out
}

// Lower case also disarms the NOT, AND and OR operators. A leading "-"
// would exclude a word, and ":" or quotes would add or swallow a filter.
func plainPhrase(text string) string {
	words := strings.Fields(strings.ToLower(text))
	phrase := strings.Join(words, " ")
	if len(words) == 0 || len(words) > maxPhraseWords || utf8.RuneCountInString(phrase) > maxPhraseRunes {
		return ""
	}
	for _, word := range words {
		if strings.HasPrefix(word, "-") || !strings.ContainsFunc(word, unicode.IsLetter) {
			return ""
		}
		if strings.ContainsFunc(word, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune(".+#-", r)
		}) {
			return ""
		}
	}
	return phrase
}
