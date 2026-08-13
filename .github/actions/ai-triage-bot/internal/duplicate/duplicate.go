// Package duplicate implements a cheap, deterministic pre-filter that
// shortlists issues/PRs in the same repository which MIGHT describe the
// same problem or request as the one currently being triaged — before the
// AI ever sees any of them.
//
// This is deliberately NOT a duplicate detector by itself, and it never
// decides anything on its own. Keyword overlap is a blunt instrument, so
// FindCandidates only narrows "every issue in the repo" down to a short,
// score-ranked shortlist; the score (Candidate.Score) is a ranking hint
// for that shortlist, labeled exactly that way in the prompt and never
// treated as a verdict anywhere. The actual duplicate call is made by the
// model, reading both texts side by side, and validated again in code
// before anything is closed (see the "duplicate" step in
// internal/triage.HandleIssue / HandlePullRequest).
package duplicate

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"aitriage/internal/ghclient"
)

// Candidate is an existing issue/PR shortlisted as a possible duplicate of
// the one currently being triaged, fetched in full (not just the search
// snippet) so the model can actually compare the two texts.
type Candidate struct {
	Number    int
	Title     string
	Body      string
	State     string
	Score     float64 // weighted title/body keyword-overlap score, 0..1 — a ranking hint, see the package doc comment
	Truncated bool
}

// Options bounds the cost, precision, and recall of the search.
type Options struct {
	// Kind selects which side of the repo's issue tracker to search:
	// "issue" (the default) excludes pull requests, and vice versa for
	// "pull_request". Any other value behaves like "issue".
	Kind string

	// MaxCandidates is the hard cap on how many scored candidates are kept
	// (and thus how many reach the model's prompt).
	MaxCandidates int

	// SearchKeywords caps how many significant keywords, extracted from the
	// new issue/PR's title, go into the GitHub search query.
	SearchKeywords int

	// SearchPerPage is how many raw search hits are fetched and scored
	// before ranking down to MaxCandidates. Kept separate from
	// MaxCandidates because GitHub's relevance ranking is coarser than the
	// local score — a slightly wider net before re-ranking locally finds
	// better matches than GitHub's own top-N alone.
	SearchPerPage int

	// MinSimilarity is the minimum local score (0..1) a candidate needs to
	// be kept at all — filters the loosely-related noise a broad keyword
	// search returns, keeping "found by search" and "worth showing the
	// model" distinct thresholds.
	MinSimilarity float64

	// MaxBodyChars truncates a candidate's body before it's scored and
	// shown to the model.
	MaxBodyChars int
}

func (o Options) withDefaults() Options {
	if o.Kind != "pull_request" {
		o.Kind = "issue"
	}
	if o.MaxCandidates <= 0 {
		o.MaxCandidates = 5
	}
	if o.SearchKeywords <= 0 {
		o.SearchKeywords = 6
	}
	if o.SearchPerPage <= 0 {
		o.SearchPerPage = 4 * o.MaxCandidates
	}
	if o.SearchPerPage > 100 {
		o.SearchPerPage = 100
	}
	if o.MinSimilarity <= 0 {
		o.MinSimilarity = 0.12
	}
	if o.MaxBodyChars <= 0 {
		o.MaxBodyChars = 1500
	}
	return o
}

// titleWeight is how much more a title-to-title match counts than a
// body-to-body match. Duplicate issues very often reuse near-identical
// titles while bodies diverge in length and detail, so title similarity is
// the stronger signal.
const titleWeight = 0.6

// FindCandidates searches the repo for issues/PRs that might duplicate the
// one at `number`, scores each raw search hit by weighted keyword overlap,
// and returns up to opts.MaxCandidates survivors of opts.MinSimilarity,
// sorted by descending score.
//
// A nil slice with a nil error is the normal outcome when the title has no
// usable keywords or nothing scores high enough — treat it as "no
// candidates found", not a partial failure. A non-nil error means the
// search/fetch failed (network, API budget, auth): log and continue
// without candidates — this is deliberately a best-effort heuristic.
func FindCandidates(ctx context.Context, gh *ghclient.Client, owner, repo string, number int, title, body string, opts Options) ([]Candidate, error) {
	opts = opts.withDefaults()

	keywords := significantTokens(title, opts.SearchKeywords)
	if len(keywords) == 0 {
		log.Printf("duplicate check for #%d: title has no significant keywords to search on — skipping", number)
		return nil, nil
	}

	typeQualifier := "type:issue"
	if opts.Kind == "pull_request" {
		typeQualifier = "type:pr"
	}
	query := typeQualifier + " " + strings.Join(keywords, " ")

	res, err := gh.SearchIssues(ctx, owner, repo, query, opts.SearchPerPage)
	if err != nil {
		return nil, fmt.Errorf("searching for possible duplicates of #%d: %w", number, err)
	}

	newTitleTokens := tokenSet(title)
	newBodyTokens := tokenSet(body)

	var scored []Candidate
	for _, item := range res.Items {
		if item.Number == number {
			continue
		}
		isPR := item.PullRequest != nil
		if opts.Kind == "issue" && isPR {
			continue
		}
		if opts.Kind == "pull_request" && !isPR {
			continue
		}

		issue, err := gh.GetIssue(ctx, owner, repo, item.Number)
		if err != nil {
			log.Printf("duplicate check for #%d: skipping candidate #%d, couldn't fetch it: %v", number, item.Number, err)
			continue
		}

		candBody := issue.Body
		truncated := false
		if len(candBody) > opts.MaxBodyChars {
			candBody = candBody[:opts.MaxBodyChars]
			truncated = true
		}

		s := weightedScore(newTitleTokens, newBodyTokens, tokenSet(issue.Title), tokenSet(candBody))
		if s < opts.MinSimilarity {
			continue
		}

		scored = append(scored, Candidate{
			Number:    issue.Number,
			Title:     issue.Title,
			Body:      candBody,
			State:     issue.State,
			Score:     s,
			Truncated: truncated,
		})
	}

	sort.SliceStable(scored, func(i, j int) bool { return scored[i].Score > scored[j].Score })
	if len(scored) > opts.MaxCandidates {
		scored = scored[:opts.MaxCandidates]
	}
	return scored, nil
}

// weightedScore combines title-to-title and body-to-body Jaccard
// similarity into a single 0..1 score weighted by titleWeight.
func weightedScore(newTitle, newBody, candTitle, candBody map[string]struct{}) float64 {
	return titleWeight*jaccard(newTitle, candTitle) + (1-titleWeight)*jaccard(newBody, candBody)
}

// jaccard is the size of the intersection over the union of two token
// sets — 0 when they share nothing (or either is empty), 1 when identical.
func jaccard(a, b map[string]struct{}) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	inter := 0
	for t := range a {
		if _, ok := b[t]; ok {
			inter++
		}
	}
	union := len(a) + len(b) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

// wordRe extracts runs of Unicode letters/digits as tokens. \p{L}/\p{N}
// (not [a-zA-Z0-9]) so this works on non-English issue text too — the
// repo's issues aren't guaranteed to be in English.
var wordRe = regexp.MustCompile(`[\p{L}\p{N}]+`)

// stopwords are common English function words filtered out of both the
// search query and the scoring token sets — determiners, prepositions,
// pronouns, conjunctions, and auxiliary verbs only, NOT domain words like
// "bug"/"error"/"crash", which are exactly the signal worth keeping.
// Non-English function words aren't filtered; they're harmless noise since
// they still must appear in both issues to contribute to the score.
//
// Contractions are listed by their SPLIT stems: wordRe tokenizes on
// \p{L}/\p{N} only, so "doesn't" comes out as "doesn" and "t" — a literal
// "doesn't" entry would never match either. "t" itself is caught by the
// length>=2 filter in tokenSet/significantTokens, not listed here.
var stopwords = buildStopwordSet(
	"a", "an", "the", "is", "are", "was", "were", "be", "been", "being",
	"to", "of", "in", "on", "at", "for", "and", "or", "but", "nor", "so",
	"with", "without", "this", "that", "these", "those", "it", "its",
	"as", "by", "from", "into", "onto", "than", "then", "when", "while",
	"how", "what", "why", "which", "who", "whom", "does", "did", "do",
	"don", "doesn", "didn", "isn", "aren", "wasn", "weren", "won",
	"wouldn", "couldn", "shouldn", "hasn", "haven", "hadn",
	"not", "no", "if", "i", "my", "me", "ll", "ve", "re",
	"we", "our", "you", "your", "he", "she", "they", "them", "their",
	"there", "here", "have", "has", "had", "can", "could", "should",
	"would", "will", "shall", "may", "might", "must", "also", "just",
	"about", "up", "out", "over", "under", "again", "all", "any", "some",
)

func buildStopwordSet(words ...string) map[string]struct{} {
	m := make(map[string]struct{}, len(words))
	for _, w := range words {
		m[w] = struct{}{}
	}
	return m
}

// tokenSet normalizes s into a set of unique tokens for Jaccard scoring
// (lowercase, stopwords and single-character noise dropped).
func tokenSet(s string) map[string]struct{} {
	set := make(map[string]struct{})
	for _, m := range wordRe.FindAllString(strings.ToLower(s), -1) {
		if utf8.RuneCountInString(m) < 2 {
			continue
		}
		if _, stop := stopwords[m]; stop {
			continue
		}
		set[m] = struct{}{}
	}
	return set
}

// significantTokens returns up to max deduplicated, non-stopword tokens
// from s, longer first (a cheap, corpus-free proxy for informativeness —
// real IDF weighting would need a term-frequency index over the repo's
// issues). Ties keep their original left-to-right order.
func significantTokens(s string, max int) []string {
	seen := make(map[string]bool)
	var out []string
	for _, m := range wordRe.FindAllString(strings.ToLower(s), -1) {
		if utf8.RuneCountInString(m) < 2 || seen[m] {
			continue
		}
		if _, stop := stopwords[m]; stop {
			continue
		}
		seen[m] = true
		out = append(out, m)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return utf8.RuneCountInString(out[i]) > utf8.RuneCountInString(out[j])
	})
	if len(out) > max {
		out = out[:max]
	}
	return out
}
