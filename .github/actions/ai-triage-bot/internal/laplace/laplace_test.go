package laplace

import (
	"strings"
	"testing"
)

func TestFactorLevel(t *testing.T) {
	cases := []struct {
		score int
		want  string
	}{
		{0, "low"},
		{29, "low"},
		{30, "medium"},
		{59, "medium"},
		{60, "high"},
		{100, "high"},
	}
	for _, c := range cases {
		f := Factor{Score: c.score}
		if got := f.Level(); got != c.want {
			t.Errorf("score %d: got level %q, want %q", c.score, got, c.want)
		}
	}
}

func TestPromptBlock(t *testing.T) {
	f := Factor{Score: 55, Signals: []string{"s1"}}
	block := f.PromptBlock()
	if !strings.Contains(block, "55/100") || !strings.Contains(block, "s1") {
		t.Errorf("prompt block missing score/signals: %q", block)
	}
	if !strings.Contains(block, "not by itself grounds") {
		t.Errorf("prompt block must carry the heuristic caveat: %q", block)
	}

	empty := Factor{}
	if block := empty.PromptBlock(); !strings.Contains(block, "No signals triggered") {
		t.Errorf("empty factor should say no signals: %q", block)
	}
}

func TestCheckTextPatterns(t *testing.T) {
	// Empty body: no signals.
	f := &Factor{}
	checkTextPatterns("   ", f)
	if len(f.Signals) != 0 {
		t.Errorf("empty body must not trigger signals, got %v", f.Signals)
	}

	// Leaked AI boilerplate phrase.
	f = &Factor{}
	checkTextPatterns("As an AI language model, I cannot browse the internet.", f)
	found := false
	for _, s := range f.Signals {
		if strings.Contains(s, "leaked AI-response boilerplate") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected leak-phrase signal, got %v", f.Signals)
	}

	// Structured bullet formatting.
	f = &Factor{}
	body := "- **A**: one\n- **B**: two\n- **C**: three\n- **D**: four"
	checkTextPatterns(body, f)
	if len(f.Signals) == 0 {
		t.Error("expected structured-bullet signal")
	}

	// High emoji density.
	f = &Factor{}
	checkTextPatterns("crash 🚨🚨🚨🚨🚨🚨🚨🚨 boom 💥💥💥💥💥💥💥💥", f)
	found = false
	for _, s := range f.Signals {
		if strings.Contains(s, "emoji density") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected emoji-density signal, got %v", f.Signals)
	}
}
