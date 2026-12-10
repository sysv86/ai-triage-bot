// Commit review (internal/triage/commitcomment.go) is a fourth, separate
// layer from issue/PR triage, Discussions Q&A, and the AI Agent — OFF by
// default, see Config.CommitReviewEnabled. The bot does nothing on its own,
// ever: it only reacts when the repo OWNER (not any collaborator — see
// Config.CommitReviewEnabled's doc comment for why "admin" permission
// specifically is the check) comments directly on a commit and @-mentions
// CommitReviewTrigger —
//
//	"@github-discussions, rate my commit fix"
//	"@github-discussions, review this — did I miss an edge case?"
//
// — and the bot fetches that one commit's message/diff/stats fresh from
// the API, asks Gemini to rate it, and posts one reply on the commit. Each
// mention is independent, exactly like the Discussions Q&A feature: a
// commit can be @-mentioned again for a fresh, independent review.
package triage

import (
	"context"
	"encoding/hex"
	"encoding/json"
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
	"aitriage/internal/model"
	"aitriage/internal/promptbuilder"
)

// commitReviewMarkerPrefix is the start of the hidden idempotency marker
// the bot appends to every reply it posts for a commit review. Per
// TRIGGERING COMMENT, like discussionMarkerPrefix/agentMarkerPrefix — the
// same commit can legitimately be reviewed more than once over its life.
const commitReviewMarkerPrefix = "<!-- ai-triage-bot:commit-review-processed:"

func commitReviewMarker(triggerCommentID string) string {
	return commitReviewMarkerPrefix + triggerCommentID + " -->"
}

// commitReviewMandatoryNote is appended, in code, to every reply this
// feature posts — same disclosure rationale as mandatoryNote/
// discussionMandatoryNote/agentMandatoryNote.
const commitReviewMandatoryNote = "> **Note:** this is an automated AI review (Gemini) requested by this repository's owner. It isn't 100% accurate and can be wrong. Request another review from the Actions tab for a fresh analysis."

// HandleCommitReviewDispatch reviews a commit requested from the Actions tab.
func HandleCommitReviewDispatch(ctx context.Context, cfg *config.Config, gh *ghclient.Client, aiClient *ai.Client, event *githubevent.Event, runID string) error {
	if !cfg.CommitReviewEnabled {
		return errors.New("commit review is disabled; enable commit-review-enabled")
	}
	sha := strings.TrimSpace(event.Inputs.CommitSHA)
	if _, err := hex.DecodeString(sha); err != nil || len(sha) != 40 {
		return errors.New("enter the full 40-character commit SHA")
	}
	if event.Sender.Login == "" || runID == "" {
		return errors.New("manual review must include a GitHub sender and run ID")
	}
	return runCommitReview(ctx, cfg, gh, aiClient, sha, event.Sender.Login, event.Inputs.Question, "run-"+runID)
}

// HandleCommitComment is the entry point for "commit_comment" events.
// modGH is accepted for signature symmetry with the other handlers but
// unused: a commit review never deletes or blocks anything — see the
// moderation handling below for why.
func HandleCommitComment(ctx context.Context, cfg *config.Config, gh, modGH *ghclient.Client, aiClient *ai.Client, event *githubevent.Event) error {
	// 0. Off unless explicitly enabled — the cheapest possible check,
	// before any API/AI call.
	if !cfg.CommitReviewEnabled {
		log.Printf("commit_comment: COMMIT_REVIEW_ENABLED is false, ignoring commit_comment event")
		return nil
	}
	if event.Comment == nil {
		return fmt.Errorf("commit_comment event payload is missing the comment field")
	}
	if event.Action != "created" {
		log.Printf("commit_comment: action=%q, the bot only reacts to a newly 'created' comment — exiting", event.Action)
		return nil
	}
	sha := event.Comment.CommitID
	if sha == "" {
		return errors.New("commit_comment event's comment is missing commit_id")
	}
	if event.Comment.ID == 0 {
		return errors.New("commit_comment event's comment is missing an id — cannot build an idempotency marker without it")
	}

	commentBody := event.Comment.Body

	// 1. Self-comment guard: never react to the bot's own past replies.
	if strings.Contains(commentBody, commitReviewMarkerPrefix) {
		log.Printf("commit %s: comment is one of the bot's own replies — ignoring", shortSHALog(sha))
		return nil
	}

	// 2. Is this comment actually a trigger?
	instruction, triggered := parseDiscussionTrigger(commentBody, cfg.CommitReviewTrigger)
	if !triggered {
		return nil
	}
	return runCommitReview(ctx, cfg, gh, aiClient, sha, event.Comment.User.Login, instruction, strconv.FormatInt(event.Comment.ID, 10))
}

func runCommitReview(ctx context.Context, cfg *config.Config, gh *ghclient.Client, aiClient *ai.Client, sha, triggerAuthor, instruction, triggerCommentID string) error {
	owner, repo := cfg.RepoOwner, cfg.RepoName

	// 3. Authorization — live, via the Collaborator Permission API,
	// requiring OWNER-level (admin) permission specifically, not merely
	// "write" — see Config.CommitReviewEnabled's doc comment for why. An
	// unauthorized mention gets NO reply at all, like an unauthorized
	// DiscussionTrigger/AgentTrigger mention — replying would confirm to
	// any reader that the trigger phrase works.
	authorized, err := commitReviewAuthorAllowed(ctx, cfg, gh, owner, repo, triggerAuthor)
	if err != nil {
		return fmt.Errorf("checking @%s's permission on %s/%s: %w", triggerAuthor, owner, repo, err)
	}
	if !authorized {
		log.Printf("commit %s: @%s mentioned the commit-review trigger phrase but isn't authorized (owner-only) — ignoring silently, no reply posted", shortSHALog(sha), triggerAuthor)
		return nil
	}

	// 4. Idempotency — per TRIGGERING COMMENT, not per commit: the same
	// commit can legitimately receive several independent reviews over its
	// life.
	already, err := commitCommentsContainMarker(ctx, gh, cfg.BotLogin, owner, repo, sha, commitReviewMarker(triggerCommentID))
	if err != nil {
		return fmt.Errorf("checking prior commit comments: %w", err)
	}
	if already {
		log.Printf("commit %s: trigger comment %s was already answered — exiting", shortSHALog(sha), triggerCommentID)
		return nil
	}

	// 5. Rate limit — protects against a compromised/careless owner
	// account triggering reviews in a tight loop, not against random
	// users (already filtered out in step 3).
	rateCount, err := discussionstate.RecordTrigger(ctx, gh, owner, repo, cfg.CommitReviewStatePath, triggerAuthor, cfg.CommitReviewSpamWindow, time.Now())
	if err != nil {
		log.Printf("commit %s: commit-review trigger rate could not be persisted, failing open (allowing this trigger through): %v", shortSHALog(sha), err)
	} else if rateCount > cfg.CommitReviewSpamThreshold {
		log.Printf("commit %s: @%s has triggered a commit review %d times in the last %s (threshold %d) — rate-limited, skipping AI", shortSHALog(sha), triggerAuthor, rateCount, cfg.CommitReviewSpamWindow, cfg.CommitReviewSpamThreshold)
		reply := formatCommitReviewReply(
			fmt.Sprintf("@%s has triggered commit review more than %d times in the last %s — rate-limited to protect the run's AI/API budget. Try again once the window rolls over, or adjust `commit-review-spam-threshold`/`commit-review-spam-window-minutes` in the workflow config if this is a false positive.", triggerAuthor, cfg.CommitReviewSpamThreshold, humanizeDuration(cfg.CommitReviewSpamWindow)),
			triggerCommentID,
		)
		_, err := gh.CreateCommitComment(ctx, owner, repo, sha, reply)
		return err
	}

	// 6. Fetch the commit fresh — never trust the webhook payload for
	// content, same rule as GetIssue/GetPullRequest/GetDiscussion.
	commit, err := gh.GetCommit(ctx, owner, repo, sha)
	if err != nil {
		reply := formatCommitReviewReply(fmt.Sprintf("Couldn't fetch commit `%s` from this repository: %v", shortSHALog(sha), err), triggerCommentID)
		if postErr := postCommitReviewReply(ctx, gh, owner, repo, sha, reply); postErr != nil {
			return fmt.Errorf("posting fetch-failure reply on commit %s: %w", shortSHALog(sha), postErr)
		}
		return nil
	}
	diff, err := gh.GetCommitDiff(ctx, owner, repo, sha)
	if err != nil {
		log.Printf("commit %s: could not fetch diff, continuing without it: %v", shortSHALog(sha), err)
	}
	if len(diff) > cfg.MaxDiffBytes {
		diff = diff[:cfg.MaxDiffBytes] + "\n... (diff truncated to save tokens) ...\n"
	}

	commitAuthorLogin := ""
	if commit.Author != nil {
		commitAuthorLogin = commit.Author.Login
	}
	var changedFiles []string
	for _, f := range commit.Files {
		changedFiles = append(changedFiles, f.Filename)
	}

	// 7. Load prompts (system prompt #1, shared, + #6, commit-review-only)
	// and ask the AI.
	cp, err := loadCommitReviewPrompts(cfg)
	if err != nil {
		return err
	}
	userPrompt := promptbuilder.BuildCommitReviewPrompt(promptbuilder.CommitReviewInput{
		SHA:           sha,
		Message:       commit.Commit.Message,
		CommitAuthor:  commitAuthorLogin,
		Additions:     commit.Stats.Additions,
		Deletions:     commit.Stats.Deletions,
		ChangedFiles:  changedFiles,
		Diff:          diff,
		TriggerAuthor: triggerAuthor,
		Instruction:   instruction,
	})
	raw, err := aiClient.Generate(ctx, cp.systemPrompt(), userPrompt)
	if err != nil {
		return fmt.Errorf("gemini request: %w", err)
	}
	verdict, err := parseCommitReviewVerdict(raw)
	if err != nil {
		return fmt.Errorf("parsing gemini response: %w", err)
	}

	// 8. Moderation takes priority over posting a review. Unlike issues/
	// PRs/discussions, there is nothing to quarantine here — a commit is
	// an immutable git object this bot cannot delete or redact, and the
	// trigger author is already the repo's owner, who can see the commit
	// directly regardless. So a violation just means: decline to post a
	// review that would restate/analyze the flagged content, and say why.
	if verdict.Moderation != nil && verdict.Moderation.Violation {
		log.Printf("commit %s: MODERATION violation flagged (kind=%s) in the commit's own content — declining to post a review", shortSHALog(sha), verdict.Moderation.Kind)
		reply := formatCommitReviewReply(
			fmt.Sprintf("This commit's message/diff was flagged as a moderation violation (%s), so no automated review was posted — please look at it directly. (A commit's content can't be redacted or removed by this bot; only the repository's own history-rewrite tools can do that.)", orNAModeration(verdict.Moderation.Kind)),
			triggerCommentID,
		)
		return postCommitReviewReply(ctx, gh, owner, repo, sha, reply)
	}

	// 9. Post the review.
	reply := formatCommitReviewReply(formatCommitReviewBody(verdict), triggerCommentID)
	if err := postCommitReviewReply(ctx, gh, owner, repo, sha, reply); err != nil {
		return fmt.Errorf("posting review on commit %s: %w", shortSHALog(sha), err)
	}

	log.Printf("commit %s processed: score=%d requested by @%s", shortSHALog(sha), verdict.Score, triggerAuthor)
	return nil
}

func postCommitReviewReply(ctx context.Context, gh *ghclient.Client, owner, repo, sha, body string) error {
	_, err := gh.CreateCommitComment(ctx, owner, repo, sha, body)
	return err
}

// commitReviewAuthorAllowed reports whether author may trigger a commit
// review: verified live as the repo OWNER (permission "admin" — see
// Config.CommitReviewEnabled's doc comment for why this, not "write",
// is the bar for this feature), AND — only when cfg.CommitReviewAllowedUsers
// is non-empty — also present in that explicit allowlist.
func commitReviewAuthorAllowed(ctx context.Context, cfg *config.Config, gh *ghclient.Client, owner, repo, author string) (bool, error) {
	perm, err := gh.GetUserPermission(ctx, owner, repo, author)
	if err != nil {
		return false, err
	}
	if perm != "admin" {
		return false, nil
	}
	if len(cfg.CommitReviewAllowedUsers) == 0 {
		return true, nil
	}
	for _, u := range cfg.CommitReviewAllowedUsers {
		if strings.EqualFold(u, author) {
			return true, nil
		}
	}
	return false, nil
}

// commitCommentsContainMarker reports whether any comment on commit sha
// already contains target — the commit-comment analog of
// commentsContainMarker/discussionHasMarker, used for this feature's
// per-trigger idempotency check.
func commitCommentsContainMarker(ctx context.Context, gh *ghclient.Client, botLogin, owner, repo, sha, target string) (bool, error) {
	comments, err := gh.ListCommitComments(ctx, owner, repo, sha)
	if err != nil {
		return false, err
	}
	for _, c := range comments {
		if hasBotMarker(c.User.Login, botLogin, c.Body, target) {
			return true, nil
		}
	}
	return false, nil
}

func formatCommitReviewReply(body, triggerCommentID string) string {
	return strings.Join([]string{"🤖 **AI Commit Review**", strings.TrimSpace(body), commitReviewMandatoryNote, commitReviewMarker(triggerCommentID)}, "\n\n")
}

func formatCommitReviewBody(v *model.CommitReviewVerdict) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**Score: %d/10**\n\n%s", clampScore(v.Score), strings.TrimSpace(v.Summary))
	if s := strings.TrimSpace(v.Strengths); s != "" {
		fmt.Fprintf(&b, "\n\n**Strengths:** %s", s)
	}
	if c := strings.TrimSpace(v.Concerns); c != "" {
		fmt.Fprintf(&b, "\n\n**Concerns:** %s", c)
	}
	return b.String()
}

func clampScore(n int) int {
	if n < 1 {
		return 1
	}
	if n > 10 {
		return 10
	}
	return n
}

func shortSHALog(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// commitReviewPrompts holds system prompt #1 (repo context, shared with
// every other flow) and system prompt #6 (commit-review-only rubric/tone).
type commitReviewPrompts struct {
	repoContext  string
	instructions string
}

func loadCommitReviewPrompts(cfg *config.Config) (*commitReviewPrompts, error) {
	repoContext, err := readWorkspaceFile(cfg, cfg.RepoContextPath)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w (this is system prompt #1 — the repo description, shared with every other flow, required)", cfg.RepoContextPath, err)
	}
	instructions, err := readWorkspaceFile(cfg, cfg.CommitReviewInstructionsPath)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w (this is system prompt #6 — commit-review tone/rubric, required whenever commit-review-enabled is true)", cfg.CommitReviewInstructionsPath, err)
	}
	return &commitReviewPrompts{repoContext: repoContext, instructions: instructions}, nil
}

func (p *commitReviewPrompts) systemPrompt() string {
	return p.repoContext + "\n\n---\n\n" + p.instructions
}

// parseCommitReviewVerdict parses the model's JSON response for the
// commit-review flow — model.CommitReviewVerdict's schema, not
// model.AIVerdict's or model.DiscussionVerdict's.
func parseCommitReviewVerdict(raw string) (*model.CommitReviewVerdict, error) {
	cleaned := strings.TrimSpace(raw)
	cleaned = strings.TrimPrefix(cleaned, "```json")
	cleaned = strings.TrimPrefix(cleaned, "```")
	cleaned = strings.TrimSuffix(cleaned, "```")
	cleaned = strings.TrimSpace(cleaned)

	var v model.CommitReviewVerdict
	if err := json.Unmarshal([]byte(cleaned), &v); err != nil {
		return nil, fmt.Errorf("failed to parse the model's JSON verdict: %w", err)
	}
	if strings.TrimSpace(v.Summary) == "" {
		return nil, errors.New("model returned an empty summary")
	}
	if v.Score == 0 {
		// A genuinely-intended score of 0 isn't part of the 1-10 schema we
		// asked for; treat unset the same as an out-of-range value below.
		v.Score = 5
	}
	v.Score = clampScore(v.Score)
	return &v, nil
}
