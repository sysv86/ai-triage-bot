// Workflow dispatch (internal/triage/workflowdispatch.go) is a fifth,
// separate layer — OFF by default, see Config.WorkflowDispatchEnabled; Load()
// refuses to enable it without at least one configured target. When on, the
// repo OWNER can @-mention WorkflowDispatchTrigger in a comment on an issue
// or PR to run a pre-configured GitHub Actions workflow the owner already
// wrote and vetted:
//
//	"@github-discussions, compile this pr for verification and run the tests"
//	"@github-discussions, start the release APK build (no debug)"
//
// This bot never generates, edits, or infers the content of the workflow
// that runs — it only calls GitHub's own `workflow_dispatch` REST endpoint
// against a workflow file the owner named in WorkflowDispatchTargets ahead
// of time. Two deliberate simplifications keep this feature auditable and
// hard to misuse even by a partially-compromised owner account:
//
//   - Which configured target runs is decided by matching the trigger
//     comment's OWN text against each target's Keywords, in plain Go code —
//     never by asking the model. The rest of the issue/PR (title, body,
//     other comments — all untrusted, third-party-authored content) is
//     never even read for this decision, so there's no prompt-injection
//     path to influence which workflow ends up running.
//   - The dispatch ref is either the repo's default branch or (for a PR)
//     that PR's own head branch — and GitHub's dispatches endpoint can only
//     target a ref that exists in THIS repository, so a fork PR's branch is
//     never reachable through it regardless of what this bot does; see
//     resolveWorkflowDispatchRef.
package triage

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"aitriage/internal/config"
	"aitriage/internal/discussionstate"
	"aitriage/internal/ghclient"
	"aitriage/internal/githubevent"
)

// workflowDispatchMarkerPrefix is the start of the hidden idempotency
// marker the bot appends to every reply it posts for a workflow-dispatch
// command. Per TRIGGERING COMMENT, like agentMarkerPrefix — the same
// issue/PR can legitimately dispatch a workflow more than once over its
// life (e.g. "run the tests" after pushing a fix, again).
const workflowDispatchMarkerPrefix = "<!-- ai-triage-bot:workflow-dispatch-processed:"

func workflowDispatchMarker(triggerCommentID string) string {
	return workflowDispatchMarkerPrefix + triggerCommentID + " -->"
}

// workflowDispatchMandatoryNote is appended, in code, to every reply this
// feature posts — same disclosure rationale as mandatoryNote/
// agentMandatoryNote/commitReviewMandatoryNote.
const workflowDispatchMandatoryNote = "> **Note:** this triggered a pre-configured GitHub Actions workflow on this repository owner's behalf. This bot did not write, edit, or choose the contents of that workflow — it only started a run of it. No AI model was involved in deciding which workflow to run: that choice comes entirely from matching this comment's own text against the maintainer's configured target list."

// handleWorkflowDispatchCommentTrigger runs the workflow-dispatch
// feature's steps 3+ (authorization, idempotency, rate-limiting, target
// selection, dispatch) once HandleIssueComment (issuecomment.go) has
// already confirmed the comment matched WorkflowDispatchTrigger.
func handleWorkflowDispatchCommentTrigger(ctx context.Context, cfg *config.Config, gh *ghclient.Client, owner, repo string, number int, issue *githubevent.IssuePayload, triggerAuthor, commandText, triggerCommentID string) error {
	// 3. Authorization — live, via the Collaborator Permission API,
	// requiring OWNER-level (admin) permission specifically, not merely
	// "write" — same bar, and same reasoning, as the commit-review
	// feature. An unauthorized mention gets NO reply at all: replying
	// would confirm to any reader that the trigger phrase works.
	authorized, err := workflowDispatchAuthorAllowed(ctx, cfg, gh, owner, repo, triggerAuthor)
	if err != nil {
		return fmt.Errorf("checking @%s's permission on %s/%s: %w", triggerAuthor, owner, repo, err)
	}
	if !authorized {
		log.Printf("issue/PR #%d: @%s mentioned the workflow-dispatch trigger phrase but isn't authorized (owner-only) — ignoring silently, no reply posted", number, triggerAuthor)
		return nil
	}

	// 4. Idempotency — per TRIGGERING COMMENT, not per issue/PR.
	already, err := commentsContainMarker(ctx, gh, cfg.BotLogin, owner, repo, number, workflowDispatchMarker(triggerCommentID))
	if err != nil {
		return fmt.Errorf("checking prior comments: %w", err)
	}
	if already {
		log.Printf("issue/PR #%d: trigger comment %s was already answered — exiting", number, triggerCommentID)
		return nil
	}

	// 5. Rate limit — protects against a compromised/careless owner
	// account flooding the Actions tab with runs, not against random
	// users (already filtered out in step 3).
	rateCount, err := discussionstate.RecordTrigger(ctx, gh, owner, repo, cfg.WorkflowDispatchStatePath, triggerAuthor, cfg.WorkflowDispatchSpamWindow, time.Now())
	if err != nil {
		log.Printf("issue/PR #%d: workflow-dispatch trigger rate could not be persisted, failing open (allowing this trigger through): %v", number, err)
	} else if rateCount > cfg.WorkflowDispatchSpamThreshold {
		log.Printf("issue/PR #%d: @%s has triggered a workflow dispatch %d times in the last %s (threshold %d) — rate-limited, skipping dispatch", number, triggerAuthor, rateCount, cfg.WorkflowDispatchSpamWindow, cfg.WorkflowDispatchSpamThreshold)
		reply := formatWorkflowDispatchReply(
			fmt.Sprintf("@%s has triggered a workflow dispatch more than %d times in the last %s — rate-limited to protect the Actions budget. Try again once the window rolls over, or adjust `workflow-dispatch-spam-threshold`/`workflow-dispatch-spam-window-minutes` in the workflow config if this is a false positive.", triggerAuthor, cfg.WorkflowDispatchSpamThreshold, humanizeDuration(cfg.WorkflowDispatchSpamWindow)),
			triggerCommentID,
		)
		return gh.CreateComment(ctx, owner, repo, number, reply)
	}

	// 6. Select target — deterministic keyword match on the trigger
	// author's OWN comment text, never AI-assisted; see this file's
	// package doc comment for why.
	target, names := selectWorkflowDispatchTarget(cfg.WorkflowDispatchTargets, commandText)
	if target == nil {
		reply := formatWorkflowDispatchReply(
			fmt.Sprintf("Couldn't tell which configured workflow you meant. Configured targets: %s. Mention one target's name, or one of its configured keywords, after the trigger phrase.", strings.Join(names, ", ")),
			triggerCommentID,
		)
		return gh.CreateComment(ctx, owner, repo, number, reply)
	}

	// 7. Resolve which branch to actually dispatch against.
	ref, fallbackNote, err := resolveWorkflowDispatchRef(ctx, gh, owner, repo, issue, *target)
	if err != nil {
		reply := formatWorkflowDispatchReply(
			fmt.Sprintf("Couldn't resolve which branch to dispatch target %q against: %v", target.Name, err),
			triggerCommentID,
		)
		return gh.CreateComment(ctx, owner, repo, number, reply)
	}

	// 8. Dispatch. inputs come ENTIRELY from the owner's own config
	// (target.Inputs), with only the placeholder substrings substituted —
	// never a new key this bot invented itself.
	inputs := resolveWorkflowDispatchInputs(*target, number, ref, triggerAuthor)
	if err := gh.DispatchWorkflow(ctx, owner, repo, target.Workflow, ref, inputs); err != nil {
		reply := formatWorkflowDispatchReply(
			fmt.Sprintf("Failed to dispatch workflow `%s` (target %q) on ref `%s`: %v", target.Workflow, target.Name, ref, err),
			triggerCommentID,
		)
		return gh.CreateComment(ctx, owner, repo, number, reply)
	}

	// 9. Reply. The dispatches endpoint itself returns no run ID (a bare
	// 204), so this links to the workflow's own Actions page rather than
	// one specific run — see ghclient.Client.DispatchWorkflow's doc
	// comment.
	body := fmt.Sprintf("Triggered workflow `%s` (target: **%s**) on ref `%s`.", target.Workflow, target.Name, ref)
	if fallbackNote != "" {
		body += "\n\n" + fallbackNote
	}
	body += fmt.Sprintf("\n\nTrack it here: https://github.com/%s/%s/actions/workflows/%s", owner, repo, target.Workflow)
	reply := formatWorkflowDispatchReply(body, triggerCommentID)
	if err := gh.CreateComment(ctx, owner, repo, number, reply); err != nil {
		return fmt.Errorf("posting workflow-dispatch reply on #%d: %w", number, err)
	}

	log.Printf("issue/PR #%d processed: workflow dispatch (target=%s workflow=%s ref=%s) requested by @%s", number, target.Name, target.Workflow, ref, triggerAuthor)
	return nil
}

// workflowDispatchAuthorAllowed reports whether author may trigger a
// workflow dispatch: verified live as the repo OWNER (permission "admin" —
// same bar as commitReviewAuthorAllowed), AND — only when
// cfg.WorkflowDispatchAllowedUsers is non-empty — also present in that
// explicit allowlist.
func workflowDispatchAuthorAllowed(ctx context.Context, cfg *config.Config, gh *ghclient.Client, owner, repo, author string) (bool, error) {
	perm, err := gh.GetUserPermission(ctx, owner, repo, author)
	if err != nil {
		return false, err
	}
	if perm != "admin" {
		return false, nil
	}
	if len(cfg.WorkflowDispatchAllowedUsers) == 0 {
		return true, nil
	}
	for _, u := range cfg.WorkflowDispatchAllowedUsers {
		if strings.EqualFold(u, author) {
			return true, nil
		}
	}
	return false, nil
}

// selectWorkflowDispatchTarget picks which configured target commandText
// refers to. With exactly one target configured, that target always wins
// (Keywords is optional in that case — see WorkflowDispatchTarget's doc
// comment). With more than one, the target whose Keywords have the most
// case-insensitive substring matches in commandText wins; a tie, or zero
// matches across every target, returns (nil, allTargetNames) so the caller
// can ask the trigger author to be specific rather than guessing.
func selectWorkflowDispatchTarget(targets []config.WorkflowDispatchTarget, commandText string) (target *config.WorkflowDispatchTarget, names []string) {
	names = make([]string, len(targets))
	for i := range targets {
		names[i] = targets[i].Name
	}
	if len(targets) == 1 {
		return &targets[0], names
	}

	lower := strings.ToLower(commandText)
	bestIdx := -1
	bestScore := 0
	ambiguous := false
	for i, t := range targets {
		score := 0
		for _, kw := range t.Keywords {
			kw = strings.ToLower(strings.TrimSpace(kw))
			if kw == "" {
				continue
			}
			if strings.Contains(lower, kw) {
				score++
			}
		}
		switch {
		case score > bestScore:
			bestScore = score
			bestIdx = i
			ambiguous = false
		case score == bestScore && score > 0:
			ambiguous = true
		}
	}
	if bestIdx == -1 || ambiguous {
		return nil, names
	}
	return &targets[bestIdx], names
}

// resolveWorkflowDispatchRef turns a WorkflowDispatchTarget's Ref setting
// into an actual branch name to dispatch against (see
// WorkflowDispatchTarget's doc comment in internal/config for the full
// semantics of each Ref value). fallbackNote is non-empty only when the
// requested "head" ref could not actually be used and the default branch
// was substituted instead — callers must surface it to the trigger author
// rather than silently dispatching against different code than was asked
// for.
func resolveWorkflowDispatchRef(ctx context.Context, gh *ghclient.Client, owner, repo string, issue *githubevent.IssuePayload, target config.WorkflowDispatchTarget) (ref, fallbackNote string, err error) {
	mode := strings.ToLower(strings.TrimSpace(target.Ref))
	if mode != "head" {
		if mode == "" {
			mode = "default"
		}
		if mode == "default" {
			repoMeta, err := gh.GetRepository(ctx, owner, repo)
			if err != nil {
				return "", "", fmt.Errorf("fetching repository metadata for its default branch: %w", err)
			}
			return repoMeta.DefaultBranch, "", nil
		}
		// Any other value: an explicit, literal branch/tag name the owner chose.
		return target.Ref, "", nil
	}

	// mode == "head"
	if issue.PullRequest == nil {
		repoMeta, err := gh.GetRepository(ctx, owner, repo)
		if err != nil {
			return "", "", fmt.Errorf("fetching repository metadata for its default branch: %w", err)
		}
		return repoMeta.DefaultBranch, fmt.Sprintf("Target %q is configured with `ref: \"head\"`, but this comment is on an issue, not a PR, so there's no PR branch to target — dispatched against the default branch (`%s`) instead.", target.Name, repoMeta.DefaultBranch), nil
	}
	pr, err := gh.GetPullRequest(ctx, owner, repo, issue.Number)
	if err != nil {
		return "", "", fmt.Errorf("fetching PR #%d for its head branch: %w", issue.Number, err)
	}
	baseRepo := owner + "/" + repo
	if pr.Head.Repo.FullName != "" && !strings.EqualFold(pr.Head.Repo.FullName, baseRepo) {
		repoMeta, err := gh.GetRepository(ctx, owner, repo)
		if err != nil {
			return "", "", fmt.Errorf("fetching repository metadata for its default branch: %w", err)
		}
		return repoMeta.DefaultBranch, fmt.Sprintf("PR #%d's branch lives in a fork (`%s`), and GitHub's workflow-dispatch API can only target a branch that exists in this repository — dispatched against the default branch (`%s`) instead, NOT the PR's actual changes. Ask a maintainer to run this some other way (e.g. checking out the PR locally), or have the branch pushed into this repository directly.", issue.Number, pr.Head.Repo.FullName, repoMeta.DefaultBranch), nil
	}
	if pr.Head.Ref == "" {
		return "", "", fmt.Errorf("PR #%d has no head branch (may have been deleted)", issue.Number)
	}
	return pr.Head.Ref, "", nil
}

// resolveWorkflowDispatchInputs substitutes the "{{pr_number}}", "{{ref}}",
// and "{{triggered_by}}" placeholders inside target's own, owner-configured
// Inputs values. Never adds, removes, or renames a key the owner didn't
// list in Inputs themselves — those keys must already match whatever
// `workflow_dispatch: inputs:` the target workflow file declares.
func resolveWorkflowDispatchInputs(target config.WorkflowDispatchTarget, prNumber int, ref, triggeredBy string) map[string]string {
	if len(target.Inputs) == 0 {
		return nil
	}
	prNumberStr := "0"
	if prNumber > 0 {
		prNumberStr = strconv.Itoa(prNumber)
	}
	replacer := strings.NewReplacer(
		"{{pr_number}}", prNumberStr,
		"{{ref}}", ref,
		"{{triggered_by}}", triggeredBy,
	)
	out := make(map[string]string, len(target.Inputs))
	for k, v := range target.Inputs {
		out[k] = replacer.Replace(v)
	}
	return out
}

func formatWorkflowDispatchReply(body, triggerCommentID string) string {
	return strings.Join([]string{"🤖 **Workflow Dispatch**", strings.TrimSpace(body), workflowDispatchMandatoryNote, workflowDispatchMarker(triggerCommentID)}, "\n\n")
}
