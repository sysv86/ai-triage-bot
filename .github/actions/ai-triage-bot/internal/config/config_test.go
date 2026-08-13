package config

import (
	"strings"
	"testing"
)

// baseEnv sets the minimum valid environment for Load to succeed.
func baseEnv(t *testing.T) {
	t.Helper()
	t.Setenv("GITHUB_TOKEN", "gh-token")
	t.Setenv("GEMINI_API_KEYS", "key1,key2")
	t.Setenv("GITHUB_EVENT_NAME", "issues")
	t.Setenv("GITHUB_EVENT_PATH", "/tmp/event.json")
}

func TestLoadRequiresGitHubToken(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "") // explicitly empty: a host shell may carry one
	t.Setenv("GEMINI_API_KEYS", "key1")
	t.Setenv("GITHUB_EVENT_NAME", "issues")
	t.Setenv("GITHUB_EVENT_PATH", "/tmp/event.json")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "GITHUB_TOKEN") {
		t.Errorf("want missing-GITHUB_TOKEN error, got %v", err)
	}
}

func TestLoadRequiresGeminiKeys(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "gh-token")
	t.Setenv("GEMINI_API_KEYS", "") // explicitly empty: a host shell may carry keys
	t.Setenv("GITHUB_EVENT_NAME", "issues")
	t.Setenv("GITHUB_EVENT_PATH", "/tmp/event.json")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "GEMINI_API_KEYS") {
		t.Errorf("want missing-GEMINI_API_KEYS error, got %v", err)
	}
}

func TestLoadRequiresEventContext(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "gh-token")
	t.Setenv("GEMINI_API_KEYS", "key1")
	// Explicitly empty: on a GitHub Actions runner these are always set, and
	// Load() must still refuse to start without a real event context.
	t.Setenv("GITHUB_EVENT_NAME", "")
	t.Setenv("GITHUB_EVENT_PATH", "")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "GITHUB_EVENT_NAME") {
		t.Errorf("want missing-event-context error, got %v", err)
	}
}

func TestLoadDefaults(t *testing.T) {
	baseEnv(t)
	c, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.GeminiModel != "gemini-3.5-flash-lite" {
		t.Errorf("default model: got %q", c.GeminiModel)
	}
	if c.GeminiMaxRetries != 3 || c.GeminiRetryBaseDelay.String() != "2s" || c.GeminiRetryMaxDelay.String() != "20s" {
		t.Errorf("default retry config: %+v", c)
	}
	if c.SpamWindow.String() != "1h0m0s" || c.SpamThreshold != 5 {
		t.Errorf("default spam config: %+v", c)
	}
	if c.MaxFiles != 4 || c.MaxFileBytes != 20000 || c.MaxDiffBytes != 30000 {
		t.Errorf("default read budgets: %+v", c)
	}
	if !c.DuplicateDetectionEnabled || c.MaxDuplicateCandidates != 5 {
		t.Errorf("default duplicate config: %+v", c)
	}
	if c.MaxAPICalls != 60 {
		t.Errorf("default API call budget: got %d", c.MaxAPICalls)
	}
	if c.DiscussionsEnabled || c.AgentEnabled || c.CommitReviewEnabled || c.WorkflowDispatchEnabled {
		t.Error("all optional features must default to disabled")
	}
	if c.DiscussionTrigger != "@github-discussions" || c.AgentTrigger != "@github-actions" {
		t.Errorf("default triggers: %q / %q", c.DiscussionTrigger, c.AgentTrigger)
	}
	if c.ModerationToken != "" {
		t.Errorf("moderation token must default to empty, got %q", c.ModerationToken)
	}
}

func TestLoadSplitsAndDedupsKeys(t *testing.T) {
	baseEnv(t)
	t.Setenv("GEMINI_API_KEYS", "k1,k1\nk2; k3\r\n k1")
	c, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(c.GeminiAPIKeys) != 3 {
		t.Errorf("want 3 deduped keys, got %v", c.GeminiAPIKeys)
	}
}

func TestLoadCapsKeysAt100(t *testing.T) {
	baseEnv(t)
	keys := make([]string, 150)
	for i := range keys {
		keys[i] = "k" + string(rune('a'+i%26))
	}
	t.Setenv("GEMINI_API_KEYS", strings.Join(keys, ","))
	c, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(c.GeminiAPIKeys) != 26 {
		t.Errorf("keys must be deduped and capped, got %d", len(c.GeminiAPIKeys))
	}
}

func TestLoadRejectsEmptyTriggers(t *testing.T) {
	baseEnv(t)
	t.Setenv("DISCUSSION_TRIGGER", "   ")
	if _, err := Load(); err == nil {
		t.Error("empty DISCUSSION_TRIGGER must be rejected")
	}
}

func TestLoadWorkflowDispatchValidation(t *testing.T) {
	baseEnv(t)

	// Enabled with no targets: hard error.
	t.Setenv("WORKFLOW_DISPATCH_ENABLED", "true")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "WORKFLOW_DISPATCH_TARGETS") {
		t.Errorf("enabled with no targets must fail, got %v", err)
	}

	// Duplicate target names: hard error.
	t.Setenv("WORKFLOW_DISPATCH_TARGETS", `[{"name":"test","workflow":"ci.yml"},{"name":"test","workflow":"release.yml"}]`)
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "duplicate target name") {
		t.Errorf("duplicate target names must fail, got %v", err)
	}

	// Missing workflow file name: hard error.
	t.Setenv("WORKFLOW_DISPATCH_TARGETS", `[{"name":"test"}]`)
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "workflow") {
		t.Errorf("missing workflow must fail, got %v", err)
	}

	// Valid targets parse.
	t.Setenv("WORKFLOW_DISPATCH_TARGETS", `[{"name":"test","keywords":["test"],"workflow":"ci.yml","ref":"head","inputs":{"pr_number":"{{pr_number}}"}}]`)
	c, err := Load()
	if err != nil {
		t.Fatalf("valid targets must load, got %v", err)
	}
	if len(c.WorkflowDispatchTargets) != 1 || c.WorkflowDispatchTargets[0].Ref != "head" {
		t.Errorf("unexpected targets: %+v", c.WorkflowDispatchTargets)
	}

	// Invalid JSON: hard error, even with the feature disabled (the targets
	// are parsed unconditionally; only the validation of their contents is
	// gated on the enabled flag).
	t.Setenv("WORKFLOW_DISPATCH_ENABLED", "false")
	t.Setenv("WORKFLOW_DISPATCH_TARGETS", `not-json`)
	if _, err := Load(); err == nil {
		t.Error("invalid JSON must fail regardless of the enabled flag")
	}

	// Disabled feature: unvalidated targets parse fine.
	t.Setenv("WORKFLOW_DISPATCH_TARGETS", `[{"name":"test"}]`)
	c, err = Load()
	if err != nil {
		t.Errorf("disabled feature must tolerate unvalidated targets, got %v", err)
	}
	if len(c.WorkflowDispatchTargets) != 1 {
		t.Errorf("targets must still be parsed, got %+v", c.WorkflowDispatchTargets)
	}
}

func TestLoadRejectsInvalidNumbers(t *testing.T) {
	baseEnv(t)
	t.Setenv("SPAM_THRESHOLD", "abc")
	if _, err := Load(); err == nil {
		t.Error("non-numeric SPAM_THRESHOLD must fail")
	}
}

func TestLoadRepoOverrides(t *testing.T) {
	baseEnv(t)
	t.Setenv("REPO_OWNER_OVERRIDE", "acme")
	t.Setenv("REPO_NAME_OVERRIDE", "widget")
	c, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.RepoOwner != "acme" || c.RepoName != "widget" {
		t.Errorf("overrides not applied: %+v", c)
	}
}

func TestSplitKeys(t *testing.T) {
	got := splitKeys(" a , b;\nc \n d\td  a ")
	if len(got) != 4 {
		t.Fatalf("want 4 unique keys, got %v", got)
	}
}
