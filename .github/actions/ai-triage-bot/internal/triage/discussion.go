// Discussions support (internal/triage/discussion.go) is a separate layer
// from issue.go/pr.go, not a variant of them: issues/PRs are triaged
// automatically on every "opened" event and the bot's role is gatekeeper
// (classify, label, sometimes reject). Discussions are the opposite shape —
// the bot does nothing on its own, ever, and only answers a specific
// question when an authorized maintainer explicitly asks it one by
// @-mentioning the trigger phrase in a comment. See Config.DiscussionsEnabled
// for why this is off by default, and package promptbuilder's discussion.go
// for the trust boundary between "the maintainer's question (a directive)"
// and "everything else in the discussion (data)".
package triage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"aitriage/internal/ai"
	"aitriage/internal/config"
	"aitriage/internal/discussionstate"
	"aitriage/internal/ghclient"
	"aitriage/internal/githubevent"
	"aitriage/internal/model"
	"aitriage/internal/moderation"
	"aitriage/internal/promptbuilder"
)

// discussionMarkerPrefix is the start of the hidden idempotency marker the
// bot appends to every reply it posts in a discussion (see
// discussionMarker). PER TRIGGERING COMMENT, unlike issues/PRs' single
// package-wide `marker`: a discussion can legitimately be answered many
// times over its life, so "already answered THIS SPECIFIC mention" is the
// idempotency test, not "the bot already commented once".
const discussionMarkerPrefix = "<!-- ai-triage-bot:discussion-processed:"

func discussionMarker(triggerCommentID string) string {
	return discussionMarkerPrefix + triggerCommentID + " -->"
}

// maxRepliesPerComment bounds the second level of the GetDiscussion query
// (replies under each top-level comment). Not exposed as a config knob
// like DiscussionMaxComments — a discussion thread with more than 10 direct
// replies under a single comment is already a very unusual shape.
const maxRepliesPerComment = 10

// HandleDiscussionComment is the entry point for "discussion_comment"
// events. modGH is the same optional elevated-permission client used by
// the issues/PRs moderation path (see moderation.go) — nil unless
// cfg.ModerationToken is set, in which case discussion moderation degrades
// the same way: redact+close+lock instead of a real delete, no block.
func HandleDiscussionComment(ctx context.Context, cfg *config.Config, gh, modGH *ghclient.Client, aiClient *ai.Client, event *githubevent.Event) error {
	// 0. Off unless explicitly enabled — the cheapest possible check, no
	// API calls, before anything else runs at all.
	if !cfg.DiscussionsEnabled {
		log.Printf("discussions: DISCUSSIONS_ENABLED is false, ignoring discussion_comment event")
		return nil
	}
	if event.Discussion == nil || event.Comment == nil {
		return fmt.Errorf("discussion_comment event payload is missing the discussion or comment field")
	}
	if event.Action != "created" {
		log.Printf("discussion #%d: comment action=%q, the bot only reacts to a newly 'created' comment — exiting", event.Discussion.Number, event.Action)
		return nil
	}
	if event.Comment.NodeID == "" {
		return errors.New("discussion_comment event's comment is missing node_id — cannot reply-thread or build an idempotency marker without it")
	}

	owner, repo := cfg.RepoOwner, cfg.RepoName
	discussionNumber := event.Discussion.Number
	triggerCommentID := event.Comment.NodeID
	commentBody := event.Comment.Body

	// 1. Self-comment guard: never react to the bot's own past replies —
	// on EITHER feature that can post into a discussion thread (Q&A,
	// marked discussionMarkerPrefix, and agent commands, marked
	// agentMarkerPrefix). Works regardless of which account identity
	// actually posted the comment (GITHUB_TOKEN's "github-actions[bot]",
	// or a PAT account if configured).
	if strings.Contains(commentBody, discussionMarkerPrefix) || strings.Contains(commentBody, agentMarkerPrefix) {
		log.Printf("discussion #%d: comment is one of the bot's own replies — ignoring", discussionNumber)
		return nil
	}

	// 1b. Agent commands (internal/triage/agent.go) are a separate feature
	// layered on top of discussions, checked BEFORE the Q&A trigger below
	// so a comment matching the agent trigger is never also mistaken for a
	// Q&A question. Requires cfg.AgentEnabled AND DiscussionsEnabled (it
	// reuses this function's discussion-fetching/anchoring machinery
	// rather than duplicating it).
	if cfg.AgentEnabled {
		if commandText, triggered := matchesAgentTrigger(commentBody, cfg.AgentTrigger); triggered {
			return handleDiscussionAgentTrigger(ctx, cfg, gh, aiClient, owner, repo, discussionNumber, triggerCommentID, commandText, event.Comment.User.Login)
		}
	}

	// 2. Is this comment actually a trigger?
	question, triggered := parseDiscussionTrigger(commentBody, cfg.DiscussionTrigger)
	if !triggered {
		return nil
	}
	triggerAuthor := event.Comment.User.Login

	// 3. Authorization — live, via the Collaborator Permission API, NOT
	// the webhook's author_association (see ghclient.GetUserPermission's
	// doc comment for why). An unauthorized mention gets NO reply at all:
	// replying would confirm to anyone reading that the trigger phrase
	// works, inviting exactly the probing/spam this gate exists to
	// prevent. Deliberate — logged for maintainers, invisible to everyone
	// else.
	perm, err := gh.GetUserPermission(ctx, owner, repo, triggerAuthor)
	if err != nil {
		return fmt.Errorf("checking @%s's permission on %s/%s: %w", triggerAuthor, owner, repo, err)
	}
	if perm != "admin" && perm != "write" {
		log.Printf("discussion #%d: @%s mentioned the trigger phrase but has permission=%q (needs admin/write) — ignoring silently, no reply posted", discussionNumber, triggerAuthor, perm)
		return nil
	}

	// 4. Fetch the discussion fresh (GitHub has no REST API for
	// Discussions at all — see ghclient/discussions.go's package doc
	// comment — and the webhook payload is never trusted for content,
	// same rule as GetIssue/GetPullRequest).
	discussion, err := gh.GetDiscussion(ctx, owner, repo, discussionNumber, cfg.DiscussionMaxComments, maxRepliesPerComment)
	if err != nil {
		return fmt.Errorf("fetching discussion #%d: %w", discussionNumber, err)
	}

	// 5. Locate the triggering comment in the freshly fetched tree to
	// find its reply anchor (GitHub only supports one level of reply
	// nesting — a reply to a reply must be anchored at ITS top-level
	// parent) and to check idempotency. In the rare case the comment
	// isn't found (e.g. it landed after this fetch's snapshot, or outside
	// the DiscussionMaxComments/maxRepliesPerComment window), degrade to
	// anchoring directly on the trigger comment's own ID and skip the
	// idempotency check — logged, not silently guessed at.
	anchorID, found := findCommentAnchor(discussion, triggerCommentID)
	if !found {
		log.Printf("discussion #%d: trigger comment %s not found in the fetched comment tree (outside the fetch window?) — anchoring directly on it and skipping the idempotency check", discussionNumber, triggerCommentID)
		anchorID = triggerCommentID
	} else if discussionAlreadyAnswered(discussion, triggerCommentID) {
		log.Printf("discussion #%d: trigger comment %s was already answered — exiting", discussionNumber, triggerCommentID)
		return nil
	}

	// 6. Rate limit — protects against a compromised/careless
	// admin-or-write account triggering the bot in a tight loop, not
	// against random users (who were already filtered out in step 3). See
	// package discussionstate's doc comment for why this needs its own
	// persisted state rather than reusing internal/antispam.
	rateCount, err := discussionstate.RecordTrigger(ctx, gh, owner, repo, cfg.DiscussionStatePath, triggerAuthor, cfg.DiscussionSpamWindow, time.Now())
	if err != nil {
		log.Printf("discussion #%d: trigger rate could not be persisted, failing open (allowing this trigger through): %v", discussionNumber, err)
	} else if rateCount > cfg.DiscussionSpamThreshold {
		log.Printf("discussion #%d: @%s has triggered the bot %d times in the last %s (threshold %d) — rate-limited, skipping AI", discussionNumber, triggerAuthor, rateCount, cfg.DiscussionSpamWindow, cfg.DiscussionSpamThreshold)
		body := formatDiscussionAnswer(
			fmt.Sprintf("@%s has triggered this bot more than %d times in the last %s — rate-limited to protect the run's AI/API budget. Try again once the window rolls over, or adjust `discussion-spam-threshold`/`discussion-spam-window-minutes` in the workflow config if this is a false positive.", triggerAuthor, cfg.DiscussionSpamThreshold, humanizeDuration(cfg.DiscussionSpamWindow)),
			"n/a (rate-limited, no AI call was made)", triggerCommentID)
		if _, err := gh.CreateDiscussionComment(ctx, discussion.ID, body, anchorID); err != nil {
			return fmt.Errorf("posting rate-limit reply on discussion #%d: %w", discussionNumber, err)
		}
		return nil
	}

	// 7. Anti-abuse: same rationale as closeAsTroll — an excessive number
	// of file paths across the discussion+comments+question is much more
	// consistent with trying to exhaust the GitHub Contents API budget
	// than with a genuine question.
	combinedText := flattenDiscussionText(discussion, question)
	paths := extractFilePaths(combinedText)
	if len(paths) > cfg.MaxExtractedPaths {
		log.Printf("discussion #%d: combined text references %d file paths (limit %d) — treating as abuse, skipping AI", discussionNumber, len(paths), cfg.MaxExtractedPaths)
		body := formatDiscussionAnswer(
			fmt.Sprintf("This discussion (including its comments and your question) references %d file paths, well above the %d-path limit for a single Q&A run. That pattern looks like an attempt to make the bot hammer the GitHub API rather than a genuine question, so it's skipped without AI analysis.", len(paths), cfg.MaxExtractedPaths),
			"n/a (skipped, no AI call was made)", triggerCommentID)
		if _, err := gh.CreateDiscussionComment(ctx, discussion.ID, body, anchorID); err != nil {
			return fmt.Errorf("posting abuse-limit reply on discussion #%d: %w", discussionNumber, err)
		}
		return nil
	}

	// 8. Economical code reading, cross-references, attachments — the
	// same helpers the issues/PRs flow uses (internal/triage/common.go),
	// scanning the combined discussion+comments+question text.
	files, failedFiles := fetchFiles(ctx, gh, owner, repo, "", paths, cfg.MaxFiles, cfg.MaxFileBytes)
	log.Printf("discussion #%d: found %d paths in the text, read %d files, %d failed", discussionNumber, len(paths), len(files), len(failedFiles))

	refNumbers := extractIssueRefs(combinedText, 0, cfg.MaxReferencedIssues)
	references := fetchReferences(ctx, gh, owner, repo, refNumbers)
	if len(references) > 0 {
		log.Printf("discussion #%d: resolved %d referenced issue(s)/PR(s)", discussionNumber, len(references))
	}

	imageAtts, textAtts, rejectedAtts := fetchBodyAttachments(ctx, cfg, combinedText)

	// 9. Load prompts (system prompt #1, shared, + #4, discussions-only)
	// and ask the AI.
	dp, err := loadDiscussionPrompts(cfg)
	if err != nil {
		return err
	}
	userPrompt := promptbuilder.BuildDiscussionPrompt(promptbuilder.DiscussionInput{
		Number:              discussionNumber,
		Title:               discussion.Title,
		Body:                discussion.Body,
		Author:              discussion.Author.Login,
		Comments:            toCommentSnippets(discussion.Comments.Nodes),
		TriggerAuthor:       triggerAuthor,
		Question:            question,
		Files:               files,
		FailedFiles:         failedFiles,
		References:          references,
		AttachedImages:      len(imageAtts),
		AttachedTexts:       textAtts,
		RejectedAttachments: rejectedAtts,
	})
	raw, err := aiClient.GenerateWithImages(ctx, dp.systemPrompt(), userPrompt, imageAtts)
	if err != nil {
		return fmt.Errorf("gemini request: %w", err)
	}
	verdict, err := parseDiscussionVerdict(raw)
	if err != nil {
		return fmt.Errorf("parsing gemini response: %w", err)
	}

	// 10. Moderation takes priority over posting an answer — same rule as
	// issues/PRs, scoped ONLY to the discussion's own opening post (see
	// promptbuilder's discussionResponseFormatBlock and model.DiscussionVerdict's
	// doc comment for why comments are excluded from this check).
	if verdict.Moderation != nil && verdict.Moderation.Violation {
		return handleDiscussionModerationViolation(ctx, cfg, gh, modGH, owner, repo, discussionNumber, discussion.Author.Login, discussion.Title, discussion.ID, verdict.Moderation)
	}

	// 11. Post the answer, threaded under the trigger comment's top-level anchor.
	body := formatDiscussionAnswer(verdict.Answer, verdict.Confidence, triggerCommentID, attachmentScreeningNote(rejectedAtts))
	if _, err := gh.CreateDiscussionComment(ctx, discussion.ID, body, anchorID); err != nil {
		return fmt.Errorf("posting answer on discussion #%d: %w", discussionNumber, err)
	}

	log.Printf("discussion #%d processed: confidence=%s", discussionNumber, verdict.Confidence)
	return nil
}

// parseDiscussionTrigger reports whether body contains trigger
// (case-insensitive substring match) and, if so, returns everything after
// it (leading punctuation/whitespace trimmed) as the question. Assumes
// trigger is ASCII — true for the default "@github-discussions" and any
// reasonable custom value.
func parseDiscussionTrigger(body, trigger string) (question string, found bool) {
	trigger = strings.TrimSpace(trigger)
	if trigger == "" {
		return "", false
	}
	lowerBody := strings.ToLower(body)
	lowerTrigger := strings.ToLower(trigger)
	idx := strings.Index(lowerBody, lowerTrigger)
	if idx == -1 {
		return "", false
	}
	rest := body[idx+len(lowerTrigger):]
	rest = strings.TrimLeft(rest, " \t,:;-—–\n")
	return strings.TrimSpace(rest), true
}

// findCommentAnchor finds nodeID within d's fetched comment tree and
// returns the ID to thread a reply under: nodeID itself if it's a
// top-level comment, or its top-level parent's ID if it's a reply (see
// ghclient.CreateDiscussionComment's doc comment on why replies can't be
// nested a second level).
func findCommentAnchor(d *ghclient.Discussion, nodeID string) (anchorID string, found bool) {
	for _, c := range d.Comments.Nodes {
		if c.ID == nodeID {
			return c.ID, true
		}
		for _, r := range c.Replies.Nodes {
			if r.ID == nodeID {
				return c.ID, true
			}
		}
	}
	return "", false
}

// discussionAlreadyAnswered reports whether any comment/reply in d's
// fetched tree already carries the Q&A idempotency marker for
// triggerCommentID — a thin wrapper over discussionHasMarker (see
// handleDiscussionAgentTrigger for the agent-commands analog, which checks
// for agentMarker(triggerCommentID) instead).
func discussionAlreadyAnswered(d *ghclient.Discussion, triggerCommentID string) bool {
	return discussionHasMarker(d, discussionMarker(triggerCommentID))
}

// discussionHasMarker reports whether any comment/reply in d's fetched
// tree contains target verbatim — the shared tree-walk behind both
// discussionAlreadyAnswered (Q&A) and handleDiscussionAgentTrigger's own
// idempotency check (agent commands), which differ only in which marker
// string they look for.
func discussionHasMarker(d *ghclient.Discussion, target string) bool {
	var walk func([]ghclient.DiscussionCommentNode) bool
	walk = func(nodes []ghclient.DiscussionCommentNode) bool {
		for _, n := range nodes {
			if strings.Contains(n.Body, target) {
				return true
			}
			if walk(n.Replies.Nodes) {
				return true
			}
		}
		return false
	}
	return walk(d.Comments.Nodes)
}

// handleDiscussionAgentTrigger is the discussions-flow entry point into the
// agent-command feature (internal/triage/agent.go) — layered on the SAME
// discussion-fetching/anchoring machinery HandleDiscussionComment uses for
// its own Q&A trigger (GetDiscussion, findCommentAnchor), but with a
// different authorization gate (agentAuthorAllowed, defined in
// issuecomment.go — admin/write AND, if configured, Config.AgentAllowedUsers),
// a different rate-limit state file (Config.AgentStatePath), and a
// different per-trigger marker (agentMarker, not discussionMarker). A
// discussion is never a valid TARGET for an agent command — only a valid
// place to post the command FROM — so unlike HandleIssueComment, there is
// no DefaultTarget fallback: the command must name an explicit "#NN".
func handleDiscussionAgentTrigger(ctx context.Context, cfg *config.Config, gh *ghclient.Client, aiClient *ai.Client, owner, repo string, discussionNumber int, triggerCommentID, commandText, triggerAuthor string) error {
	authorized, err := agentAuthorAllowed(ctx, cfg, gh, owner, repo, triggerAuthor)
	if err != nil {
		return fmt.Errorf("checking @%s's permission on %s/%s: %w", triggerAuthor, owner, repo, err)
	}
	if !authorized {
		log.Printf("discussion #%d: @%s mentioned the agent trigger phrase but isn't authorized — ignoring silently, no reply posted", discussionNumber, triggerAuthor)
		return nil
	}

	discussion, err := gh.GetDiscussion(ctx, owner, repo, discussionNumber, cfg.DiscussionMaxComments, maxRepliesPerComment)
	if err != nil {
		return fmt.Errorf("fetching discussion #%d: %w", discussionNumber, err)
	}

	anchorID, found := findCommentAnchor(discussion, triggerCommentID)
	if !found {
		log.Printf("discussion #%d: agent trigger comment %s not found in the fetched comment tree (outside the fetch window?) — anchoring directly on it and skipping the idempotency check", discussionNumber, triggerCommentID)
		anchorID = triggerCommentID
	} else if discussionHasMarker(discussion, agentMarker(triggerCommentID)) {
		log.Printf("discussion #%d: agent trigger comment %s was already answered — exiting", discussionNumber, triggerCommentID)
		return nil
	}

	rateCount, err := discussionstate.RecordTrigger(ctx, gh, owner, repo, cfg.AgentStatePath, triggerAuthor, cfg.AgentSpamWindow, time.Now())
	if err != nil {
		log.Printf("discussion #%d: agent trigger rate could not be persisted, failing open (allowing this trigger through): %v", discussionNumber, err)
	} else if rateCount > cfg.AgentSpamThreshold {
		log.Printf("discussion #%d: @%s has triggered the agent %d times in the last %s (threshold %d) — rate-limited, skipping AI", discussionNumber, triggerAuthor, rateCount, cfg.AgentSpamWindow, cfg.AgentSpamThreshold)
		reply := formatAgentReply(
			fmt.Sprintf("@%s has triggered this agent more than %d times in the last %s — rate-limited to protect the run's AI/API budget.", triggerAuthor, cfg.AgentSpamThreshold, humanizeDuration(cfg.AgentSpamWindow)),
			triggerCommentID,
		)
		_, err := gh.CreateDiscussionComment(ctx, discussion.ID, reply, anchorID)
		return err
	}

	reply, err := RunAgentTrigger(ctx, cfg, gh, aiClient, owner, repo, AgentTrigger{
		TriggerAuthor: triggerAuthor,
		CommandText:   commandText,
		DefaultTarget: 0,
	}, triggerCommentID)
	if err != nil {
		return err
	}
	if _, err := gh.CreateDiscussionComment(ctx, discussion.ID, reply, anchorID); err != nil {
		return fmt.Errorf("posting agent reply on discussion #%d: %w", discussionNumber, err)
	}

	log.Printf("discussion #%d processed: agent command from @%s", discussionNumber, triggerAuthor)
	return nil
}

// flattenDiscussionText joins the discussion body, every comment/reply
// body, and the parsed question into one blob — used only as input to the
// same text-scanning helpers issue.go/pr.go use (extractFilePaths,
// extractIssueRefs, fetchBodyAttachments). The model never sees this
// flattened form: it gets the properly structured, individually wrapped
// version from promptbuilder.BuildDiscussionPrompt.
func flattenDiscussionText(d *ghclient.Discussion, question string) string {
	var b strings.Builder
	b.WriteString(d.Body)
	b.WriteString("\n")
	var walk func([]ghclient.DiscussionCommentNode)
	walk = func(nodes []ghclient.DiscussionCommentNode) {
		for _, n := range nodes {
			b.WriteString(n.Body)
			b.WriteString("\n")
			walk(n.Replies.Nodes)
		}
	}
	walk(d.Comments.Nodes)
	b.WriteString(question)
	return b.String()
}

func toCommentSnippets(nodes []ghclient.DiscussionCommentNode) []promptbuilder.CommentSnippet {
	if len(nodes) == 0 {
		return nil
	}
	out := make([]promptbuilder.CommentSnippet, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, promptbuilder.CommentSnippet{
			Author:   n.Author.Login,
			Body:     n.Body,
			IsAnswer: n.IsAnswer,
			Replies:  toCommentSnippets(n.Replies.Nodes),
		})
	}
	return out
}

// discussionPrompts holds system prompt #1 (repo context, shared with
// issues/PRs) and system prompt #4 (discussions-only Q&A tone/rules).
// Deliberately does NOT include templates.md or labels.json — discussions
// aren't classified or labeled, so neither applies to this flow.
type discussionPrompts struct {
	repoContext  string
	instructions string
}

func loadDiscussionPrompts(cfg *config.Config) (*discussionPrompts, error) {
	repoContext, err := os.ReadFile(filepath.Join(cfg.Workspace, cfg.RepoContextPath))
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w (this is system prompt #1 — the repo description, shared with the issues/PRs flow, required)", cfg.RepoContextPath, err)
	}
	instructions, err := os.ReadFile(filepath.Join(cfg.Workspace, cfg.DiscussionInstructionsPath))
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w (this is system prompt #4 — discussions Q&A tone/rules, required whenever discussions-enabled is true)", cfg.DiscussionInstructionsPath, err)
	}
	return &discussionPrompts{repoContext: string(repoContext), instructions: string(instructions)}, nil
}

func (p *discussionPrompts) systemPrompt() string {
	return p.repoContext + "\n\n---\n\n" + p.instructions
}

// discussionMandatoryNote is the discussions-flow analog of mandatoryNote —
// same "this can be wrong" disclosure, plus one note specific to this
// flow's shape: a discussion can be re-triggered any number of times, but
// each trigger is an independent question, not a remembered conversation.
const discussionMandatoryNote = "> **Note:** this is an automated AI bot (Gemini); its answer isn't 100% accurate and can be wrong. Mention the trigger phrase again with a new question any time — each mention gets a fresh, independent answer, this isn't a back-and-forth conversation the bot remembers from one reply to the next."

// formatDiscussionAnswer builds the final reply text: heading (with
// confidence) + the answer + any extra deterministic notes + the mandatory
// note + the hidden per-trigger-comment idempotency marker.
func formatDiscussionAnswer(answer, confidence, triggerCommentID string, extraNotes ...string) string {
	prefix := fmt.Sprintf("🤖 **AI Discussion Answer** _(confidence: %s)_", confidence)
	parts := []string{prefix, strings.TrimSpace(answer)}
	for _, n := range extraNotes {
		if strings.TrimSpace(n) != "" {
			parts = append(parts, n)
		}
	}
	parts = append(parts, discussionMandatoryNote, discussionMarker(triggerCommentID))
	return strings.Join(parts, "\n\n")
}

// parseDiscussionVerdict parses the model's JSON response for the
// discussions flow — model.DiscussionVerdict's schema, not model.AIVerdict's.
func parseDiscussionVerdict(raw string) (*model.DiscussionVerdict, error) {
	cleaned := strings.TrimSpace(raw)
	cleaned = strings.TrimPrefix(cleaned, "```json")
	cleaned = strings.TrimPrefix(cleaned, "```")
	cleaned = strings.TrimSuffix(cleaned, "```")
	cleaned = strings.TrimSpace(cleaned)

	var v model.DiscussionVerdict
	if err := json.Unmarshal([]byte(cleaned), &v); err != nil {
		return nil, fmt.Errorf("failed to parse the model's JSON verdict: %w (raw response: %s)", err, truncateForLog(raw))
	}
	if strings.TrimSpace(v.Answer) == "" {
		return nil, errors.New("model returned an empty answer")
	}

	v.Confidence = strings.ToLower(strings.TrimSpace(v.Confidence))
	switch v.Confidence {
	case "confirmed", "likely", "uncertain", "cannot_determine":
	default:
		log.Printf("discussion: model returned unexpected confidence %q, defaulting to \"uncertain\"", v.Confidence)
		v.Confidence = "uncertain"
	}

	// Same reasoning as parseVerdict: a missing/malformed moderation field
	// must never fail the whole run.
	if v.Moderation == nil {
		v.Moderation = &model.ModerationFlag{}
	}
	v.Moderation.Kind = strings.ToLower(strings.TrimSpace(v.Moderation.Kind))
	if !v.Moderation.Violation {
		v.Moderation.Kind = ""
		v.Moderation.Reason = ""
	}
	return &v, nil
}

// handleDiscussionModerationViolation is the discussions-flow analog of
// handleModerationViolation (moderation.go) — kept as a SEPARATE function
// rather than a third branch bolted onto the issue/PR one, because the
// underlying API surface is entirely different (GraphQL discussion
// mutations, not REST issue/PR ones; no labels; and a Discussion IS
// Deletable, unlike PullRequest, so the delete attempt is unconditional
// here) — see ghclient.DeleteDiscussion's doc comment for the same
// ADMIN-permission caveat that applies to Client.DeleteIssue.
func handleDiscussionModerationViolation(
	ctx context.Context,
	cfg *config.Config,
	gh, modGH *ghclient.Client,
	owner, repo string,
	number int,
	author, title, discussionID string,
	flag *model.ModerationFlag,
) error {
	kind := flag.Kind
	if kind == "" {
		kind = "policy violation"
	}
	log.Printf("discussion #%d: MODERATION violation flagged (kind=%s) — author=@%s reason=%q", number, kind, author, flag.Reason)

	count, err := moderation.Record(ctx, gh, owner, repo, cfg.ModerationStatePath, author, kind, flag.Reason, number)
	if err != nil {
		log.Printf("discussion #%d: moderation offense count could not be persisted, treating this as a first offense: %v", number, err)
		count = 1
	}

	deleted := false
	switch {
	case modGH == nil:
		log.Printf("discussion #%d: no moderation-token configured, cannot really delete — falling back to quarantine (redact+close+lock)", number)
	case discussionID == "":
		log.Printf("discussion #%d: missing node id, cannot attempt a GraphQL delete — falling back to quarantine", number)
	default:
		if derr := modGH.DeleteDiscussion(ctx, discussionID); derr == nil {
			deleted = true
			log.Printf("discussion #%d: deleted via GraphQL using the moderation token", number)
		} else {
			log.Printf("discussion #%d: GraphQL delete failed (the moderation token most likely lacks ADMIN rights on this repo — see DeleteDiscussion's doc comment), falling back to quarantine: %v", number, derr)
		}
	}

	if !deleted {
		if err := quarantineDiscussion(ctx, gh, discussionID); err != nil {
			return fmt.Errorf("quarantining discussion #%d after a moderation violation: %w", number, err)
		}
	}

	blocked := false
	if count >= 2 {
		if modGH == nil {
			log.Printf("discussion #%d: repeat offender @%s (offense #%d) — no moderation-token configured, cannot block automatically; a maintainer should block this account by hand", number, author, count)
		} else if orgErr := modGH.BlockUserInOrg(ctx, owner, author); orgErr == nil {
			blocked = true
			log.Printf("@%s: blocked from the %s organization (offense #%d)", author, owner, count)
		} else if personalErr := modGH.BlockUserPersonal(ctx, author); personalErr == nil {
			blocked = true
			log.Printf("@%s: blocked account-wide via the personal block list (offense #%d) — NOTE this blocks them from every repo the moderation token's account touches, not just %s/%s", author, count, owner, repo)
		} else {
			log.Printf("@%s: both block attempts failed (org: %v; personal: %v) — the moderation token likely lacks the \"Blocking users\" permission; a maintainer should block this account by hand", author, orgErr, personalErr)
		}
	}

	if cfg.ModerationLogIssue > 0 {
		action := "content redacted, closed, and locked"
		if deleted {
			action = "permanently deleted"
		}
		blockNote := ""
		switch {
		case blocked:
			blockNote = fmt.Sprintf(" @%s was also **blocked** (offense #%d).", author, count)
		case count >= 2:
			blockNote = fmt.Sprintf(" This is offense #%d for @%s — a block was warranted but could not be confirmed automatically; check manually.", count, author)
		}
		note := fmt.Sprintf(
			"🚨 **Moderation action** — Discussion #%d (%q) by @%s\n\nKind: %s\nReason: %s\nAction: %s.%s",
			number, orNAModeration(title), author, kind, orNAModeration(flag.Reason), action, blockNote,
		)
		if err := gh.CreateComment(ctx, owner, repo, cfg.ModerationLogIssue, note); err != nil {
			log.Printf("moderation log: failed to post the audit comment on #%d: %v", cfg.ModerationLogIssue, err)
		}
	}

	log.Printf("discussion #%d processed: MODERATION kind=%s offense=#%d deleted=%v blocked=%v", number, kind, count, deleted, blocked)
	return nil
}

// quarantineDiscussion is the discussions-flow analog of quarantine
// (moderation.go): redact the title/body, close, and lock — reusing the
// SAME redactedTitle/redactedBody constants (same package) so the
// disclosure text people see is identical regardless of which flow
// produced it. Deliberately no "moderation-removed" label step: GitHub
// Discussions on github.com have no labels feature at all, REST or
// GraphQL, so the redacted body is the only marker.
func quarantineDiscussion(ctx context.Context, gh *ghclient.Client, discussionID string) error {
	if err := gh.UpdateDiscussionContent(ctx, discussionID, redactedTitle, redactedBody); err != nil {
		return fmt.Errorf("redacting discussion content: %w", err)
	}
	if err := gh.CloseDiscussion(ctx, discussionID); err != nil {
		log.Printf("discussion: warning, failed to close after redaction: %v", err)
	}
	if err := gh.LockDiscussion(ctx, discussionID); err != nil {
		log.Printf("discussion: warning, failed to lock the conversation: %v", err)
	}
	return nil
}
