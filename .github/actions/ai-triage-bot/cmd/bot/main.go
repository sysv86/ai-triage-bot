// Command bot is the entry point for the AI triage bot in GitHub Actions.
// One run = one event (issue opened / pull_request opened / an authorized
// discussion_comment mention — see internal/triage/discussion.go).
package main

import (
	"context"
	"log"
	"os"
	"time"

	"aitriage/internal/ai"
	"aitriage/internal/config"
	"aitriage/internal/ghclient"
	"aitriage/internal/githubevent"
	"aitriage/internal/triage"
)

func main() {
	log.SetFlags(log.Ltime)

	// 10 minutes is a ceiling, not a target: the agent-command feature
	// (internal/triage/agent.go) can chain two Gemini calls (the
	// code-generation one alone allows up to 180s per attempt — see
	// ai.Client.GenerateCode) plus several sequential GitHub API calls in
	// a single run. A run that doesn't use it still finishes in seconds.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	event, err := githubevent.Load(cfg.EventPath)
	if err != nil {
		log.Fatalf("event: %v", err)
	}

	if cfg.RepoOwner == "" {
		cfg.RepoOwner = event.Repository.Owner.Login
	}
	if cfg.RepoName == "" {
		cfg.RepoName = event.Repository.Name
	}
	if cfg.RepoOwner == "" || cfg.RepoName == "" {
		log.Fatalf("could not determine the repository owner/name from the event")
	}

	gh := ghclient.New(cfg.GitHubToken, cfg.MaxAPICalls)
	aiClient := ai.NewWithRetry(cfg.GeminiAPIKeys, cfg.GeminiModel, cfg.GeminiMaxRetries, cfg.GeminiRetryBaseDelay, cfg.GeminiRetryMaxDelay)

	agentAI := aiClient.WithModel(cfg.GeminiAgentModel)
	reviewAI := aiClient.WithModel(cfg.GeminiReviewModel)

	// modGH is the elevated-permission client for real issue deletion and
	// user blocking (see internal/triage/moderation.go for exactly why a
	// second, separate token is needed for this and GITHUB_TOKEN never
	// suffices). Left nil when unconfigured — every moderation code path
	// treats that as "degrade to redact+close+lock, skip the block", not
	// as an error.
	var modGH *ghclient.Client
	if cfg.ModerationToken != "" {
		modGH = ghclient.New(cfg.ModerationToken, cfg.MaxAPICalls)
	}

	log.Printf("event=%s repo=%s/%s model=%s keys=%d maxAPICalls=%d moderationToken=%v geminiMaxRetries=%d geminiRetryBaseDelay=%s geminiRetryMaxDelay=%s discussionsEnabled=%v agentEnabled=%v commitReviewEnabled=%v workflowDispatchEnabled=%v",
		cfg.EventName, cfg.RepoOwner, cfg.RepoName, cfg.GeminiModel, len(cfg.GeminiAPIKeys), cfg.MaxAPICalls, modGH != nil,
		cfg.GeminiMaxRetries, cfg.GeminiRetryBaseDelay, cfg.GeminiRetryMaxDelay, cfg.DiscussionsEnabled, cfg.AgentEnabled,
		cfg.CommitReviewEnabled, cfg.WorkflowDispatchEnabled)

	var handleErr error
	switch cfg.EventName {
	case "issues":
		handleErr = triage.HandleIssue(ctx, cfg, gh, modGH, aiClient, event)
	case "pull_request", "pull_request_target":
		handleErr = triage.HandlePullRequest(ctx, cfg, gh, modGH, reviewAI, event)
	case "discussion_comment":
		handleErr = triage.HandleDiscussionComment(ctx, cfg, gh, modGH, reviewAI, agentAI, event)
	case "issue_comment":
		// Agent-command and workflow-dispatch handlers (see
		// HandleIssueComment's doc comment). modGH is threaded through
		// only for signature symmetry with the other handlers — neither
		// feature ever deletes/blocks anything, so the elevated
		// moderation token is unused here.
		handleErr = triage.HandleIssueComment(ctx, cfg, gh, modGH, agentAI, event)
	case "workflow_dispatch":
		handleErr = triage.HandleCommitReviewDispatch(ctx, cfg, gh, reviewAI, event, os.Getenv("GITHUB_RUN_ID"))
	case "commit_comment":
		// The commit-review feature (internal/triage/commitcomment.go) —
		// off unless cfg.CommitReviewEnabled. modGH is threaded through
		// only for signature symmetry with the other handlers: a commit
		// review never deletes/blocks anything.
		handleErr = triage.HandleCommitComment(ctx, cfg, gh, modGH, reviewAI, event)
	default:
		log.Printf("event %q is not supported, nothing to do", cfg.EventName)
		return
	}

	if handleErr != nil {
		log.Fatalf("triage error: %v", handleErr)
	}
	log.Println("done")
}
