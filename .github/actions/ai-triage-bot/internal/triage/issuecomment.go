package triage

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"aitriage/internal/ai"
	"aitriage/internal/config"
	"aitriage/internal/discussionstate"
	"aitriage/internal/ghclient"
	"aitriage/internal/githubevent"
)

// HandleIssueComment is the entry point for "issue_comment" events —
// GitHub fires this for a new comment on EITHER an issue or a pull
// request (event.Issue.PullRequest is non-nil in the latter case; see
// githubevent.IssuePayload's doc comment). Two independent, separately
// toggled features live on this one event: the agent-command feature
// (agent.go, its "under issues/PRs" half — the "under discussions" half is
// discussion.go's own agent branch) and the workflow-dispatch feature
// (workflowdispatch.go). Off entirely unless at least one of
// cfg.AgentEnabled/cfg.WorkflowDispatchEnabled is true — every other run
// exits in the first few lines below without an API call.
func HandleIssueComment(ctx context.Context, cfg *config.Config, gh, modGH *ghclient.Client, aiClient *ai.Client, event *githubevent.Event) error {
	if !cfg.AgentEnabled && !cfg.WorkflowDispatchEnabled {
		log.Printf("issue_comment: both AGENT_ENABLED and WORKFLOW_DISPATCH_ENABLED are false, ignoring issue_comment event")
		return nil
	}
	if event.Issue == nil || event.Comment == nil {
		return fmt.Errorf("issue_comment event payload is missing the issue or comment field")
	}
	if event.Action != "created" {
		log.Printf("issue/PR #%d: comment action=%q, the bot only reacts to a newly 'created' comment — exiting", event.Issue.Number, event.Action)
		return nil
	}
	if event.Comment.ID == 0 {
		return errors.New("issue_comment event's comment is missing an id — cannot build an idempotency marker without it")
	}

	owner, repo := cfg.RepoOwner, cfg.RepoName
	number := event.Issue.Number
	commentBody := event.Comment.Body
	triggerCommentID := strconv.FormatInt(event.Comment.ID, 10)
	triggerAuthor := event.Comment.User.Login

	// 1. Self-comment guard: never react to the bot's own past comments —
	// on any of its FOUR flows (normal triage's `marker`, the Discussions
	// feature's `discussionMarkerPrefix`, the agent feature's
	// `agentMarkerPrefix`, or the workflow-dispatch feature's own
	// `workflowDispatchMarkerPrefix`), all of which can appear on an
	// issue/PR thread.
	if strings.Contains(commentBody, marker) || strings.Contains(commentBody, discussionMarkerPrefix) ||
		strings.Contains(commentBody, agentMarkerPrefix) || strings.Contains(commentBody, workflowDispatchMarkerPrefix) {
		log.Printf("issue/PR #%d: comment is one of the bot's own — ignoring", number)
		return nil
	}

	// 2. Which of the two features (if either) does this comment actually
	// trigger? Checked in this fixed order — agent first, then workflow
	// dispatch — so a comment that happens to contain both trigger phrases
	// has one deterministic outcome rather than depending on config
	// iteration order. The defaults ("@github-actions" vs
	// "@github-discussions") avoid this ambiguity in the common case.
	if cfg.AgentEnabled {
		if commandText, triggered := matchesAgentTrigger(commentBody, cfg.AgentTrigger); triggered {
			return handleAgentCommentTrigger(ctx, cfg, gh, aiClient, owner, repo, number, triggerAuthor, commandText, triggerCommentID)
		}
	}
	if cfg.WorkflowDispatchEnabled {
		if commandText, triggered := parseDiscussionTrigger(commentBody, cfg.WorkflowDispatchTrigger); triggered {
			return handleWorkflowDispatchCommentTrigger(ctx, cfg, gh, owner, repo, number, event.Issue, triggerAuthor, commandText, triggerCommentID)
		}
	}
	return nil
}

// handleAgentCommentTrigger runs the agent-command feature's steps 3-6
// (authorization, idempotency, rate-limiting, execution) once
// HandleIssueComment has already confirmed the comment matched
// AgentTrigger. Split out from HandleIssueComment so that function's own
// job — deciding WHICH of the two features (if either) a comment triggers
// — stays readable.
func handleAgentCommentTrigger(ctx context.Context, cfg *config.Config, gh *ghclient.Client, aiClient *ai.Client, owner, repo string, number int, triggerAuthor, commandText, triggerCommentID string) error {
	// 3. Authorization — live, via the Collaborator Permission API (see
	// ghclient.GetUserPermission's doc comment for why this, and never the
	// webhook's author_association, is the source of truth), AND, if
	// Config.AgentAllowedUsers is non-empty, also in that explicit
	// allowlist. Exactly like an unauthorized DiscussionTrigger mention,
	// an unauthorized agent mention gets NO reply at all — replying would
	// confirm to any reader that the trigger phrase works, inviting
	// exactly the probing this gate exists to prevent.
	authorized, err := agentAuthorAllowed(ctx, cfg, gh, owner, repo, triggerAuthor)
	if err != nil {
		return fmt.Errorf("checking @%s's permission on %s/%s: %w", triggerAuthor, owner, repo, err)
	}
	if !authorized {
		log.Printf("issue/PR #%d: @%s mentioned the agent trigger phrase but isn't authorized — ignoring silently, no reply posted", number, triggerAuthor)
		return nil
	}

	// 4. Idempotency — per TRIGGERING COMMENT, not per issue/PR: the same
	// thread can legitimately receive several independent agent commands
	// over its life (see agentMarkerPrefix's doc comment in agent.go).
	already, err := commentsContainMarker(ctx, gh, cfg.BotLogin, owner, repo, number, agentMarker(triggerCommentID))
	if err != nil {
		return fmt.Errorf("checking prior comments: %w", err)
	}
	if already {
		log.Printf("issue/PR #%d: trigger comment %s was already answered — exiting", number, triggerCommentID)
		return nil
	}

	// 5. Rate limit — protects against a compromised/careless
	// admin-or-write account triggering the agent in a tight loop (and
	// flooding the repo with branches/PRs/issues), not against random
	// users, who were already filtered out in step 3. Shares
	// internal/discussionstate's implementation (generic over its state
	// file path) with the Discussions feature, but its own state file
	// (Config.AgentStatePath) and its own threshold, since "how often has
	// this person asked the agent to write code" is a different question.
	if action, _ := agentCommand(commandText); cfg.AgentMode == "propose" && action != "comment" && cfg.AgentStatePath != "" {
		rateCount, err := discussionstate.RecordTrigger(ctx, gh, owner, repo, cfg.AgentStatePath, triggerAuthor, cfg.AgentSpamWindow, time.Now())
		if err != nil {
			log.Printf("issue/PR #%d: agent trigger rate could not be persisted, failing open (allowing this trigger through): %v", number, err)
		} else if rateCount > cfg.AgentSpamThreshold {
			log.Printf("issue/PR #%d: @%s has triggered the agent %d times in the last %s (threshold %d) — rate-limited, skipping AI", number, triggerAuthor, rateCount, cfg.AgentSpamWindow, cfg.AgentSpamThreshold)
			reply := formatAgentReply(
				fmt.Sprintf("@%s has triggered this agent more than %d times in the last %s — rate-limited to protect the run's AI/API budget. Try again once the window rolls over, or adjust `agent-spam-threshold`/`agent-spam-window-minutes` in the workflow config if this is a false positive.", triggerAuthor, cfg.AgentSpamThreshold, humanizeDuration(cfg.AgentSpamWindow)),
				triggerCommentID,
			)
			return gh.CreateComment(ctx, owner, repo, number, reply)
		}
	}

	// 6. Run the actual command and post whatever it returns.
	reply, err := RunAgentTrigger(ctx, cfg, gh, aiClient, owner, repo, AgentTrigger{
		TriggerAuthor: triggerAuthor,
		CommandText:   commandText,
		DefaultTarget: number,
	}, triggerCommentID)
	if err != nil {
		return err
	}
	if err := gh.CreateComment(ctx, owner, repo, number, reply); err != nil {
		return fmt.Errorf("posting agent reply on #%d: %w", number, err)
	}

	log.Printf("issue/PR #%d processed: agent command from @%s", number, triggerAuthor)
	return nil
}

// agentAuthorAllowed reports whether author may trigger an agent command:
// verified live as admin/write on the repo, AND — only when
// cfg.AgentAllowedUsers is non-empty — also present in that explicit
// allowlist. An empty AgentAllowedUsers (the default) means "trust the
// live permission check alone", like the Discussions feature.
func agentAuthorAllowed(ctx context.Context, cfg *config.Config, gh *ghclient.Client, owner, repo, author string) (bool, error) {
	perm, err := gh.GetUserPermission(ctx, owner, repo, author)
	if err != nil {
		return false, err
	}
	if perm != "admin" && perm != "write" {
		return false, nil
	}
	if len(cfg.AgentAllowedUsers) == 0 {
		return true, nil
	}
	for _, u := range cfg.AgentAllowedUsers {
		if strings.EqualFold(u, author) {
			return true, nil
		}
	}
	return false, nil
}

// commentsContainMarker reports whether any comment on issue/PR number
// already contains target — the issue/PR-comment analog of
// discussionAlreadyAnswered, used for the agent feature's per-trigger
// idempotency check.
func commentsContainMarker(ctx context.Context, gh *ghclient.Client, botLogin, owner, repo string, number int, target string) (bool, error) {
	return gh.MatchIssueComment(ctx, owner, repo, number, func(c ghclient.Comment) bool {
		return hasBotMarker(c.User.Login, botLogin, c.Body, target)
	})
}
