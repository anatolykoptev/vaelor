# Research public implementations before writing code

Start with a public description. You can omit the checkout, project name,
path and function name.

```sh
vaelor research --github-query 'How do I retry failed requests with exponential backoff?'
```

Use the same request with the `code_research` MCP tool.

```json
{"github_query":"How do I retry failed requests with exponential backoff?"}
```

Read `examples` for commit links and the evidence behind each suggestion.
In public-only mode, `calls_to_inspect` lists calls whose names match the
question. Follow `next_check` to the relevant assertion or helper.
Vaelor ranks the sample using words in declarations and direct calls in
their bodies. It checks calls beyond the five shown in `calls` before
shortlisting examples. Repeating a call adds no extra weight. A function
passed as an argument does not count as a call to that function.
Verify that the code handles your case, especially on a partial match.

To compare the public code with a local checkout, add `--repo`. A separate
`--query` can name a private local symbol. If omitted, the public description
also serves as the local query. Only the explicitly public GitHub options
select external sources. Keep private code, names and paths out of them.

```sh
vaelor research --repo . --query 'merge sorted intervals' --language go \
  --github-query 'interval merging' --github-language go
```

Discovery uses up to two [repository searches](https://docs.github.com/en/search-github/searching-on-github/searching-for-repositories)
and inspects up to three public projects. Check `queries` to see the phrases
and filters used. A description can yield a shorter subject and a second
search based on context, project names or topics. Quoted phrases and
explicit search qualifiers stay together. For a question that mixes
scripts, use technical terms in the vocabulary of the code. Vaelor can
isolate Latin terms but does not translate the question.

Limit the search to known
projects with up to three repeated `--github-repo owner/repo` flags. Append
`@<full-commit-SHA>` for a reproducible snapshot. When repositories are given,
there is no repository search request. Use `--github-symbol` to require a
particular function or method in the sampled files. Use `--github-limit`
for one to three examples. Use `--github-path` with one repository for an
exact repo-relative file you found on GitHub. A missing or ineligible file
returns no example. The local and external languages can differ.

For an MCP comparison, supply an absolute local `repo` and optionally
`query`. Public filters are `github_repos`, `github_language`, `github_path`,
`github_symbol` and `github_limit`. An ordinary local query never triggers
public research.

Name the operation and the object you want to work on. For example,
`read packet headers` helps distinguish a reader from a writer. Vaelor
looks for the requested terms in declarations, direct calls and fields
before narrowing the sample. For Python it treats the first line of a
docstring as documentation and excludes quoted examples from the code
identifiers. A high rank indicates relevance to the question. Check
failure handling, compatibility and tests before adopting an approach.

For comparisons, read `local` first. Each candidate includes its declaration and, when found,
a caller and a possible local test. The local `test_evidence` field distinguishes
direct references from references through the linked caller. An example links to the upstream function
at a commit. Compare its signature and calls with `compare_with`. The suggested
`action` and `next_check` are based on source evidence. Inspect `link_basis`
to understand the comparison.

- A unique local name anchors the comparison. An identical source match
  points to the existing copy.
- `shared_terms` shows which words matched. The basis distinguishes names
  (`shared_name_terms`), operations (`shared_call_terms`) and additional
  identifiers in the bodies (`shared_source_terms`).
- For `shared_call_names`, check `shared_calls` for the call name and
  the line in each file. If both methods have a relevant receiver,
  two distinct calls in the same source order on a matching receiver
  name can reinforce an existing link. These are static clues. Check
  receiver types and actual behavior before adapting the code.
- The first example's local comparison target leads the displayed local
  list when available. A named target retains priority. With no clear
  link, the list keeps its local search order.
- If the public function or its callers indicate the opposite operation
  on the requested subject, Vaelor avoids inferring a local link from
  fields alone. It keeps the example available for inspection.
- A unique scope and function pair in the private query, such as
  `cache load`, can break a tie between supported matches. Vaelor applies
  this hint locally after the public requests finish. A remaining tie
  yields `ambiguous_local_target`. If evidence is missing or tied,
  Vaelor leaves `compare_with` unset. Try
  `Receiver.Method` or narrow the files with `--file-glob` (`file_glob` in MCP).

Exact copies collapse within the sample. Different languages suggest
porting the test scenario.
