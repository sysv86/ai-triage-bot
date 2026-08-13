package duplicate

import (
	"context"
	"testing"
)

func TestJaccard(t *testing.T) {
	set := func(ws ...string) map[string]struct{} {
		m := make(map[string]struct{}, len(ws))
		for _, w := range ws {
			m[w] = struct{}{}
		}
		return m
	}

	if got := jaccard(set("a", "b"), set("a", "b")); got != 1 {
		t.Errorf("identical sets: got %v, want 1", got)
	}
	if got := jaccard(set("a"), set("b")); got != 0 {
		t.Errorf("disjoint sets: got %v, want 0", got)
	}
	if got := jaccard(nil, set("a")); got != 0 {
		t.Errorf("empty first set: got %v, want 0", got)
	}
	if got := jaccard(set("a"), nil); got != 0 {
		t.Errorf("empty second set: got %v, want 0", got)
	}
	if got := jaccard(set("a", "b", "c"), set("a", "b", "d")); got != 0.5 {
		t.Errorf("2/3 overlap: got %v, want 0.5", got)
	}
}

func TestWeightedScore(t *testing.T) {
	set := func(ws ...string) map[string]struct{} {
		m := make(map[string]struct{}, len(ws))
		for _, w := range ws {
			m[w] = struct{}{}
		}
		return m
	}
	// Same title, different body: dominated by the title term.
	got := weightedScore(set("crash"), set("a", "b"), set("crash"), set("x", "y"))
	if got != 0.6 {
		t.Errorf("title-only match: got %v, want 0.6", got)
	}
}

func TestTokenSet(t *testing.T) {
	s := tokenSet("Crash  On  Startup — doesn't work! ошибка")
	if _, ok := s["crash"]; !ok {
		t.Errorf("expected lowercase token 'crash', got %v", s)
	}
	if _, ok := s["on"]; ok {
		t.Errorf("stopword 'on' should be filtered, got %v", s)
	}
	if _, ok := s["doesn"]; ok {
		t.Errorf("split contraction stem 'doesn' is a stopword and must be filtered, got %v", s)
	}
	if _, ok := s["a"]; ok {
		t.Errorf("single-character token should be filtered, got %v", s)
	}
	if _, ok := s["ошибка"]; !ok {
		t.Errorf("non-English tokens should be kept, got %v", s)
	}
}

func TestSignificantTokens(t *testing.T) {
	got := significantTokens("the quick brown fox jumps over", 2)
	if len(got) != 2 {
		t.Fatalf("want 2 tokens, got %v", got)
	}
	if got[0] != "quick" || got[1] != "brown" {
		t.Errorf("longest-first, ties keep left-to-right order: got %v", got)
	}

	dup := significantTokens("fix fix fix the bug", 5)
	if len(dup) != 2 || dup[0] != "fix" || dup[1] != "bug" {
		t.Errorf("expected dedup of 'fix' plus 'bug', got %v", dup)
	}

	if got := significantTokens("a an the", 5); len(got) != 0 {
		t.Errorf("all-stopword input should yield nothing, got %v", got)
	}
}

func TestWithDefaults(t *testing.T) {
	o := (Options{}).withDefaults()
	if o.Kind != "issue" || o.MaxCandidates != 5 || o.SearchKeywords != 6 ||
		o.SearchPerPage != 20 || o.MinSimilarity != 0.12 || o.MaxBodyChars != 1500 {
		t.Errorf("unexpected defaults: %+v", o)
	}

	pr := Options{Kind: "pull_request"}.withDefaults()
	if pr.Kind != "pull_request" {
		t.Errorf("pull_request kind must be preserved, got %q", pr.Kind)
	}

	big := Options{SearchPerPage: 500}.withDefaults()
	if big.SearchPerPage != 100 {
		t.Errorf("SearchPerPage must be capped at 100, got %d", big.SearchPerPage)
	}
}

func TestFindCandidatesNoKeywords(t *testing.T) {
	// A title made of stopwords yields no search keywords: the function must
	// return nil,nil without ever touching the GitHub client.
	got, err := FindCandidates(context.Background(), nil, "owner", "repo", 42, "the and or", "body", Options{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != nil {
		t.Errorf("want nil candidates, got %v", got)
	}
}
