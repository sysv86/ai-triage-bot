// Agent commands (internal/triage/agent.go) are a third layer on top of
// issue/PR triage (issue.go/pr.go) and the Discussions Q&A feature
// (discussion.go) — OFF by default, see Config.AgentEnabled. An authorized
// maintainer @-mentions AgentTrigger in a comment on an issue, a PR, or a
// discussion, pointing the bot at a target — "@github-actions make me a PR
// to fix this issue: #31" — and the bot either opens a new pull request
// with a proposed code change, or files a new issue related to the target.
// See internal/triage/issuecomment.go (issue/PR comments) and discussion.go's
// agent branch (discussion comments) for the surface-specific glue.
//
// Design decisions, deliberately conservative:
//
//   - The model returns the COMPLETE new content of each file it touches
//     (model.AgentFileChange), never a diff/patch: applying an LLM patch
//     reliably is its own hard problem, and a wrong apply fails loudly as
//     an obviously bad file in review instead of failing subtly.
//   - Branches are always cut off the repo's DEFAULT branch, never an
//     existing PR's head — the bot must never build its own commits on top
//     of someone else's (possibly a fork's, possibly untrusted) branch.
//   - Generated file paths are validated in CODE (sanitizeAgentPatch/
//     agentPathAllowed): no path traversal, no absolute paths, a fixed
//     denylist the agent may NEVER write to (.github/workflows/,
//     .github/actions/, .github/ai-triage/), and "update"/"delete" only
//     for paths the model actually read or was shown.
//   - The target issue/PR's content (title/body/diff) is UNTRUSTED DATA in
//     every prompt below (see promptbuilder/agent.go); only the triggering
//     comment's own text, from an author verified live via the GitHub API,
//     is ever treated as a directive.
//   - No PR is ever merged and no issue's target is ever modified by this
//     feature — it only opens NEW pull requests/issues for a human to
//     review. "Make me a PR" means propose, not merge.
package triage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"aitriage/internal/ai"
	"aitriage/internal/config"
	"aitriage/internal/ghclient"
	"aitriage/internal/model"
	"aitriage/internal/promptbuilder"
)

// agentMarkerPrefix is the start of the hidden idempotency marker the bot
// appends to every reply for an agent command. Per-triggering-comment,
// exactly like discussionMarkerPrefix: the same issue/PR/discussion can
// legitimately receive many independent agent commands over its life, so
// idempotency is keyed to THIS specific trigger comment, not to "already
// replied once".
const agentMarkerPrefix = "<!-- ai-triage-bot:agent-processed:"

func agentMarker(triggerID string) string {
	return agentMarkerPrefix + triggerID + " -->"
}

// agentMandatoryNote is appended, in code, to both the reply comment AND
// the body of any PR/issue this feature creates — added here rather than
// left to the model for the same reason mandatoryNote is: it always runs,
// regardless of what the model returned, and states plainly that this is
// AI output requiring human review, not an autonomous merge.
const agentMandatoryNote = "> **Note:** this is an automated AI agent (Gemini) acting on an authorized maintainer's command. Its output isn't 100% accurate, is **not** auto-merged, and should be reviewed like any other PR/issue before acting on it. The bot doesn't read or reply to further comments in this thread — mention the trigger phrase again for a new command."

// agentDeniedPathPrefixes are paths the agent may NEVER write to,
// regardless of what the model proposes — enforced in sanitizeAgentPatch,
// independent of (and in addition to) the same rule stated in the prompt
// (promptbuilder/agent.go's agentCodeSecurityReminder). Lowercase, checked
// against a lowercased, cleaned path.
var agentDeniedPathPrefixes = []string{
	".github/workflows/", // CI definitions — never let generated code add/alter a workflow step
	".github/actions/",   // this bot's own composite action + Go source
	".github/ai-triage/", // this bot's own config/instructions/labels/state
}

// AgentTrigger is the surface-agnostic input to RunAgentTrigger — built by
// the caller (HandleIssueComment for issue/PR comments, or discussion.go's
// agent branch for discussion comments) after it has already verified the
// author's permission and checked idempotency/rate-limits, so everything
// below can assume TriggerAuthor is legitimate.
type AgentTrigger struct {
	// TriggerAuthor has already been verified, live via the GitHub API, to
	// hold admin/write access to this repo (and to be in
	// Config.AgentAllowedUsers, if configured) — see promptbuilder/agent.go
	// for exactly what trust this does and doesn't carry in the prompts.
	TriggerAuthor string
	// CommandText is the comment body AFTER the trigger phrase.
	CommandText string
	// DefaultTarget is the issue/PR the triggering comment itself was
	// posted on, used when CommandText has no explicit "#NN". 0 when there
	// is no such fallback (a discussion comment: a discussion is never a
	// valid target itself, only a valid place to post the command from).
	DefaultTarget int
}

// matchesAgentTrigger reports whether body contains trigger and, if so,
// returns everything after it (leading punctuation/whitespace trimmed).
// Any space, hyphen, or underscore IN THE CONFIGURED TRIGGER is treated as
// interchangeable with any of the three (or with nothing at all),
// case-insensitively — this is what lets the default trigger
// "@github-actions" match "@github actions" and "@GitHub-actions" alike:
// real GitHub @-mentions can't contain a space, so people who intend to
// "mention" this bot naturally type any of these interchangeably.
func matchesAgentTrigger(body, trigger string) (rest string, ok bool) {
	trigger = strings.TrimSpace(trigger)
	if trigger == "" {
		return "", false
	}
	var pat strings.Builder
	pat.WriteString("(?i)")
	for _, r := range trigger {
		switch r {
		case '-', ' ', '_':
			pat.WriteString(`[-_ ]?`)
		default:
			pat.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	re, err := regexp.Compile(pat.String())
	if err != nil {
		// Should not happen for any reasonable trigger phrase (QuoteMeta
		// escapes everything else) — fail closed to a plain substring
		// match rather than erroring the whole run over a cosmetic issue.
		log.Printf("agent: could not compile trigger pattern for %q, falling back to a plain substring match: %v", trigger, err)
		return parseDiscussionTrigger(body, trigger)
	}
	loc := re.FindStringIndex(body)
	if loc == nil {
		return "", false
	}
	rest = body[loc[1]:]
	rest = strings.TrimLeft(rest, " \t,:;-—–\n")
	return strings.TrimSpace(rest), true
}

// agentTargetRe matches the first "#NN" cross-reference in the command
// text — deliberately simpler than issueRefRe (common.go): the agent needs
// exactly ONE number, the target.
var agentTargetRe = regexp.MustCompile(`#([0-9]{1,6})\b`)

// extractAgentTarget returns the target issue/PR number: the first "#NN"
// in commandText, otherwise fallback (AgentTrigger.DefaultTarget). ok=false
// means neither is available and the caller should ask for clarification
// rather than guessing.
func extractAgentTarget(commandText string, fallback int) (int, bool) {
	if m := agentTargetRe.FindStringSubmatch(commandText); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			return n, true
		}
	}
	if fallback > 0 {
		return fallback, true
	}
	return 0, false
}

// RunAgentTrigger executes one agent command end-to-end and returns the
// FULLY formatted reply (heading + body + mandatory note + idempotency
// marker), ready for the caller to post as-is on whichever surface the
// command came from. triggerID is an opaque, caller-supplied string unique
// to the triggering comment, used only to build the marker.
//
// A non-nil error means an actual infrastructure failure (GitHub API,
// Gemini) that should fail the run. Every other outcome — command
// unparseable, intent unclear, target not found, model declined, output
// failed validation — is a NORMAL result reported back in the reply text.
func RunAgentTrigger(ctx context.Context, cfg *config.Config, gh *ghclient.Client, aiClient *ai.Client, owner, repo string, in AgentTrigger, triggerID string) (string, error) {
	body, err := runAgentTrigger(ctx, cfg, gh, aiClient, owner, repo, in)
	if err != nil {
		return "", err
	}
	return formatAgentReply(body, triggerID), nil
}

func formatAgentReply(body, triggerID string) string {
	return strings.Join([]string{"🤖 **AI Agent**", strings.TrimSpace(body), agentMandatoryNote, agentMarker(triggerID)}, "\n\n")
}

func runAgentTrigger(ctx context.Context, cfg *config.Config, gh *ghclient.Client, aiClient *ai.Client, owner, repo string, in AgentTrigger) (string, error) {
	targetNumber, ok := extractAgentTarget(in.CommandText, in.DefaultTarget)
	if !ok {
		return "Couldn't find an issue/PR number in that command. Mention one explicitly (e.g. \"fix this issue: #31\"), or post the command as a comment directly on the issue/PR you mean.", nil
	}

	target, err := gh.GetIssue(ctx, owner, repo, targetNumber)
	if err != nil {
		return fmt.Sprintf("Couldn't fetch #%d from this repository — it may not exist, or something went wrong: %v", targetNumber, err), nil
	}

	ap, err := loadAgentPrompts(cfg)
	if err != nil {
		return "", err
	}
	systemPrompt := ap.systemPrompt()

	intentPrompt := promptbuilder.BuildAgentIntentPrompt(in.TriggerAuthor, in.CommandText, targetNumber, target.PullRequest != nil)
	rawIntent, err := aiClient.Generate(ctx, systemPrompt, intentPrompt)
	if err != nil {
		return "", fmt.Errorf("agent: classifying command: %w", err)
	}
	intent, err := parseAgentIntent(rawIntent)
	if err != nil {
		return "", fmt.Errorf("agent: parsing intent classification: %w", err)
	}
	log.Printf("agent: @%s -> target=#%d action=%s task=%q", in.TriggerAuthor, targetNumber, intent.Action, intent.Task)

	switch intent.Action {
	case "create_issue":
		return runAgentCreateIssue(ctx, cfg, gh, aiClient, systemPrompt, owner, repo, in, targetNumber, target)
	case "create_pr":
		return runAgentCreatePR(ctx, cfg, gh, aiClient, systemPrompt, owner, repo, in, targetNumber, target)
	default:
		return "Couldn't tell whether that's asking for a new pull request or a new issue — try being explicit, e.g. \"make me a PR to fix issue #31\" or \"file a new issue related to #32\".", nil
	}
}

// runAgentCreateIssue implements a "create_issue" command: draft a new
// issue related to target, grounded in whatever files/references the
// target itself points to. Unlike "create_pr", there's no repo-tree
// fallback here — a related-issue draft doesn't need to identify a
// specific implementation site to be useful.
func runAgentCreateIssue(ctx context.Context, cfg *config.Config, gh *ghclient.Client, aiClient *ai.Client, systemPrompt, owner, repo string, in AgentTrigger, targetNumber int, target *ghclient.Issue) (string, error) {
	targetInfo := promptbuilder.AgentTargetInfo{
		Number: targetNumber, IsPR: target.PullRequest != nil,
		Title: target.Title, Body: target.Body, State: target.State, Author: target.User.Login,
	}

	paths := extractFilePaths(target.Body + "\n" + in.CommandText)
	files, failedFiles := fetchFiles(ctx, gh, owner, repo, "", paths, cfg.AgentMaxContextFiles, cfg.MaxFileBytes)

	refNumbers := extractIssueRefs(target.Body, targetNumber, cfg.MaxReferencedIssues)
	references := fetchReferences(ctx, gh, owner, repo, refNumbers)

	prompt := promptbuilder.BuildAgentIssuePrompt(in.TriggerAuthor, in.CommandText, targetInfo, files, failedFiles, references)
	raw, err := aiClient.Generate(ctx, systemPrompt, prompt)
	if err != nil {
		return "", fmt.Errorf("agent: gemini request: %w", err)
	}
	draft, err := parseAgentIssueDraft(raw)
	if err != nil {
		return "", fmt.Errorf("agent: parsing gemini response: %w", err)
	}

	if draft.Moderation != nil && draft.Moderation.Violation {
		log.Printf("agent: target #%d flagged by moderation (kind=%s) while drafting a related issue — declining", targetNumber, draft.Moderation.Kind)
		return fmt.Sprintf("Target #%d's content was flagged as a moderation violation (%s), so no new issue was drafted from it — a human should review #%d directly.", targetNumber, orNAModeration(draft.Moderation.Kind), targetNumber), nil
	}
	if draft.Unable || strings.TrimSpace(draft.Title) == "" || strings.TrimSpace(draft.Body) == "" {
		reason := strings.TrimSpace(draft.UnableReason)
		if reason == "" {
			reason = "the model did not produce a usable draft."
		}
		return fmt.Sprintf("Couldn't draft a related issue for #%d: %s", targetNumber, reason), nil
	}

	body := fmt.Sprintf("%s\n\nRelated to #%d. Requested by @%s.\n\n%s", strings.TrimSpace(draft.Body), targetNumber, in.TriggerAuthor, agentMandatoryNote)
	number, url, err := gh.CreateIssue(ctx, owner, repo, draft.Title, body)
	if err != nil {
		return "", fmt.Errorf("agent: creating issue: %w", err)
	}

	log.Printf("agent: opened issue #%d (%s) related to #%d, requested by @%s", number, url, targetNumber, in.TriggerAuthor)
	return fmt.Sprintf("Opened #%d, related to #%d: **%s**\n\n%s", number, targetNumber, draft.Title, url), nil
}

// runAgentCreatePR implements a "create_pr" command: gather context (the
// target's cited files, or a PR's changed files, or a repo-tree-guided
// selection as a last resort), ask the model for a full-content code
// change, validate it exhaustively (sanitizeAgentPatch), and only if it
// passes, create a branch off the repo's default branch, commit, and open
// a PR. See the package doc comment for why the base is never an existing
// PR's head.
func runAgentCreatePR(ctx context.Context, cfg *config.Config, gh *ghclient.Client, aiClient *ai.Client, systemPrompt, owner, repo string, in AgentTrigger, targetNumber int, target *ghclient.Issue) (string, error) {
	isPR := target.PullRequest != nil
	targetInfo := promptbuilder.AgentTargetInfo{
		Number: targetNumber, IsPR: isPR,
		Title: target.Title, Body: target.Body, State: target.State, Author: target.User.Login,
	}

	repoMeta, err := gh.GetRepository(ctx, owner, repo)
	if err != nil {
		return "", fmt.Errorf("agent: fetching repository metadata: %w", err)
	}
	baseBranch := repoMeta.DefaultBranch
	if baseBranch == "" {
		return "", errors.New("agent: repository has no default branch")
	}
	baseSHA, err := gh.GetRef(ctx, owner, repo, baseBranch)
	if err != nil {
		return "", fmt.Errorf("agent: fetching base branch ref: %w", err)
	}

	if isPR {
		if diff, derr := gh.GetPullDiff(ctx, owner, repo, targetNumber); derr == nil {
			if len(diff) > cfg.MaxDiffBytes {
				diff = diff[:cfg.MaxDiffBytes] + "\n... (diff truncated to save tokens) ...\n"
			}
			targetInfo.Diff = diff
		} else {
			log.Printf("agent: could not fetch diff for target PR #%d, continuing without it: %v", targetNumber, derr)
		}
	}

	files, failedFiles := gatherAgentCodeContext(ctx, cfg, gh, aiClient, systemPrompt, owner, repo, baseBranch, in, target, targetInfo, isPR)
	log.Printf("agent: target #%d: read %d context file(s), %d failed", targetNumber, len(files), len(failedFiles))

	refNumbers := extractIssueRefs(target.Body, targetNumber, cfg.MaxReferencedIssues)
	references := fetchReferences(ctx, gh, owner, repo, refNumbers)

	prompt := promptbuilder.BuildAgentCodePrompt(in.TriggerAuthor, in.CommandText, targetInfo, files, failedFiles, references, cfg.AgentMaxOutputFiles, cfg.AgentMaxOutputBytes)
	raw, err := aiClient.GenerateCode(ctx, systemPrompt, prompt, cfg.AgentMaxOutputTokens)
	if err != nil {
		return "", fmt.Errorf("agent: gemini code-generation request: %w", err)
	}
	patch, err := parseAgentPatch(raw)
	if err != nil {
		return "", fmt.Errorf("agent: parsing gemini response: %w", err)
	}

	if patch.Moderation != nil && patch.Moderation.Violation {
		log.Printf("agent: target #%d flagged by moderation (kind=%s) during code generation — declining", targetNumber, patch.Moderation.Kind)
		return fmt.Sprintf("Target #%d's content was flagged as a moderation violation (%s) while preparing this change, so no PR was opened — a human should review #%d directly.", targetNumber, orNAModeration(patch.Moderation.Kind), targetNumber), nil
	}
	if patch.Unable {
		reason := strings.TrimSpace(patch.UnableReason)
		if reason == "" {
			reason = "the model could not produce a safe, sufficiently-grounded change."
		}
		return fmt.Sprintf("Couldn't produce a code change for #%d: %s", targetNumber, reason), nil
	}

	readPaths := make(map[string]bool, len(files))
	for _, f := range files {
		readPaths[f.Path] = true
	}
	if ok, reason := sanitizeAgentPatch(patch, cfg.AgentMaxOutputFiles, cfg.AgentMaxOutputBytes, readPaths); !ok {
		log.Printf("agent: generated patch for #%d rejected by validation: %s", targetNumber, reason)
		return fmt.Sprintf("The proposed change for #%d was rejected by a safety check, so no PR was opened: %s", targetNumber, reason), nil
	}

	branch := fmt.Sprintf("%s%d-%d", cfg.AgentBranchPrefix, targetNumber, time.Now().UnixNano())
	if err := gh.CreateRef(ctx, owner, repo, branch, baseSHA); err != nil {
		return "", fmt.Errorf("agent: creating branch %q: %w", branch, err)
	}

	commitMsg := strings.TrimSpace(patch.CommitMessage)
	if commitMsg == "" {
		commitMsg = "ai-agent: " + strings.TrimSpace(patch.Title)
	}
	if err := applyAgentFileChanges(ctx, gh, owner, repo, branch, commitMsg, patch.Files); err != nil {
		return "", err
	}

	title := strings.TrimSpace(patch.Title)
	if title == "" {
		title = fmt.Sprintf("AI agent: proposed change for #%d", targetNumber)
	}
	prBody := formatAgentPRBody(patch, targetInfo, in.TriggerAuthor)

	prNumber, prURL, err := gh.CreatePullRequest(ctx, owner, repo, title, prBody, branch, baseBranch)
	if err != nil {
		return "", fmt.Errorf("agent: opening pull request: %w", err)
	}

	log.Printf("agent: opened PR #%d (%s) for target #%d, requested by @%s", prNumber, prURL, targetNumber, in.TriggerAuthor)
	return fmt.Sprintf("Opened #%d proposing a change for #%d: **%s**\n\n%s", prNumber, targetNumber, title, prURL), nil
}

// gatherAgentCodeContext decides which repository files to show the model
// before it proposes a change: a PR target's own changed-files list (exact,
// no guessing needed); otherwise paths the issue/command text cites
// explicitly; and only if that comes up empty, a repo-tree-guided AI
// selection (selectAgentFilesFromTree) as a last resort. All three paths
// converge on the same fetchFiles call, so the result is always capped at
// AgentMaxContextFiles/MaxFileBytes.
func gatherAgentCodeContext(ctx context.Context, cfg *config.Config, gh *ghclient.Client, aiClient *ai.Client, systemPrompt, owner, repo, baseBranch string, in AgentTrigger, target *ghclient.Issue, targetInfo promptbuilder.AgentTargetInfo, isPR bool) (files []promptbuilder.FileSnippet, failed []string) {
	var paths []string
	if isPR {
		pf, err := gh.ListPullFiles(ctx, owner, repo, target.Number)
		if err != nil {
			log.Printf("agent: could not list changed files for target PR #%d, continuing with zero context files: %v", target.Number, err)
		}
		for _, f := range pf {
			if f.Status == "removed" {
				continue // nothing to read on the default branch
			}
			paths = append(paths, f.Filename)
		}
	} else {
		paths = extractFilePaths(target.Body + "\n" + in.CommandText)
		if len(paths) == 0 {
			treePaths, err := selectAgentFilesFromTree(ctx, cfg, gh, aiClient, systemPrompt, owner, repo, baseBranch, in.TriggerAuthor, in.CommandText, targetInfo)
			if err != nil {
				log.Printf("agent: repo-tree file selection failed, continuing with zero context files: %v", err)
			} else {
				paths = treePaths
			}
		}
	}
	if len(paths) > cfg.AgentMaxContextFiles {
		paths = paths[:cfg.AgentMaxContextFiles]
	}
	return fetchFiles(ctx, gh, owner, repo, baseBranch, paths, cfg.AgentMaxContextFiles, cfg.MaxFileBytes)
}

// selectAgentFilesFromTree is the fallback used only when a "create_pr"
// command's target issue cites no specific file path at all: list the
// repo's files (path only, no content, capped at AgentMaxTreeEntries,
// noisy paths like lockfiles/vendored code filtered out — see
// isLikelyNoise), and ask the model to pick a handful worth reading in
// full. The model's answer is never trusted outright — only paths that
// were actually in the candidate list survive.
func selectAgentFilesFromTree(ctx context.Context, cfg *config.Config, gh *ghclient.Client, aiClient *ai.Client, systemPrompt, owner, repo, baseBranch, triggerAuthor, commandText string, targetInfo promptbuilder.AgentTargetInfo) ([]string, error) {
	entries, truncated, err := gh.GetTree(ctx, owner, repo, baseBranch)
	if err != nil {
		return nil, fmt.Errorf("listing repository tree: %w", err)
	}
	if truncated {
		log.Printf("agent: repository tree listing was truncated by GitHub (very large repo) — file selection only sees a partial listing")
	}

	var candidates []string
	for _, e := range entries {
		if e.Type != "blob" || isLikelyNoise(e.Path) {
			continue
		}
		candidates = append(candidates, e.Path)
		if len(candidates) >= cfg.AgentMaxTreeEntries {
			break
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}

	prompt := promptbuilder.BuildAgentFileSelectionPrompt(triggerAuthor, commandText, targetInfo, candidates, cfg.AgentMaxContextFiles)
	raw, err := aiClient.Generate(ctx, systemPrompt, prompt)
	if err != nil {
		return nil, fmt.Errorf("gemini file-selection request: %w", err)
	}
	sel, err := parseAgentFileSelection(raw)
	if err != nil {
		return nil, err
	}

	candidateSet := make(map[string]bool, len(candidates))
	for _, c := range candidates {
		candidateSet[c] = true
	}
	var out []string
	for _, p := range sel.Paths {
		if candidateSet[p] {
			out = append(out, p)
		}
	}
	return out, nil
}

// sanitizeAgentPatch is the last line of defense before anything from
// patch is committed: it enforces the file-count and total-byte caps, and
// for EACH file, cleans and validates the path (agentPathAllowed) and
// checks the action makes sense given what the model was actually shown —
// "update"/"delete" are only accepted for a path in readPaths (the files
// this run actually fetched and displayed to the model); "create" is
// re-labeled to "update" if it names a path that WAS shown (a harmless
// mislabel, not worth rejecting the whole patch over). On success it
// mutates patch.Files[i].Path in place to the cleaned form. Returns
// ok=false with a human-readable reason (safe to show a maintainer
// directly — it never echoes model output verbatim) on the first problem.
func sanitizeAgentPatch(patch *model.AgentPatch, maxFiles, maxBytes int, readPaths map[string]bool) (ok bool, reason string) {
	if len(patch.Files) == 0 {
		return false, "no files were proposed"
	}
	if len(patch.Files) > maxFiles {
		return false, fmt.Sprintf("the change touches %d files, above the %d-file limit for automated PRs", len(patch.Files), maxFiles)
	}

	totalBytes := 0
	seen := make(map[string]bool, len(patch.Files))
	for i := range patch.Files {
		fc := &patch.Files[i]
		cleaned, allowed, why := agentPathAllowed(fc.Path)
		if !allowed {
			return false, fmt.Sprintf("file %d: %s", i+1, why)
		}
		fc.Path = cleaned
		if seen[cleaned] {
			return false, fmt.Sprintf("path %q is listed more than once", cleaned)
		}
		seen[cleaned] = true

		switch fc.Action {
		case "create":
			if readPaths[cleaned] {
				fc.Action = "update" // model saw this file — treat as an edit, not a fresh create
			}
		case "update", "delete":
			if !readPaths[cleaned] {
				return false, fmt.Sprintf("file %d (%q): action %q on a file that was never read/shown to the model", i+1, cleaned, fc.Action)
			}
		default:
			return false, fmt.Sprintf("file %d (%q): unrecognized action %q", i+1, cleaned, fc.Action)
		}
		totalBytes += len(fc.Content)
	}
	if totalBytes > maxBytes {
		return false, fmt.Sprintf("the proposed content totals %d bytes, above the %d-byte limit for automated PRs", totalBytes, maxBytes)
	}
	return true, ""
}

// agentPathAllowed cleans and validates one repository-relative path
// (forward slashes only, matching the GitHub API — never an OS path, and
// never run through path/filepath, which would behave differently on a
// non-Unix runner). Rejects anything absolute, anything that escapes the
// repo root once cleaned, and anything under agentDeniedPathPrefixes.
func agentPathAllowed(raw string) (cleaned string, ok bool, reason string) {
	p := strings.TrimSpace(raw)
	p = strings.ReplaceAll(p, "\\", "/")
	if p == "" {
		return "", false, "empty path"
	}
	if strings.HasPrefix(p, "/") {
		return "", false, fmt.Sprintf("%q is an absolute path", raw)
	}
	cp := path.Clean(p)
	if cp == "." || cp == ".." || strings.HasPrefix(cp, "../") {
		return "", false, fmt.Sprintf("%q escapes the repository root", raw)
	}
	lower := strings.ToLower(cp)
	for _, denied := range agentDeniedPathPrefixes {
		if strings.HasPrefix(lower, denied) {
			return "", false, fmt.Sprintf("%q is under a directory the agent is never allowed to modify (%s)", cp, denied)
		}
	}
	return cp, true, ""
}

// applyAgentFileChanges commits every file in files onto branch, one
// Contents-API write per file (see ghclient.PutFileContentOnBranch's doc
// comment on why this bot uses the Contents API rather than the Git Data
// API's blob/tree/commit sequence). Called only after sanitizeAgentPatch
// has validated every path/action — this function trusts its input.
func applyAgentFileChanges(ctx context.Context, gh *ghclient.Client, owner, repo, branch, commitMsg string, files []model.AgentFileChange) error {
	for _, fc := range files {
		if fc.Action == "delete" {
			_, sha, found, err := gh.GetFileContentWithSHA(ctx, owner, repo, fc.Path, branch)
			if err != nil {
				return fmt.Errorf("agent: checking %q before delete: %w", fc.Path, err)
			}
			if !found {
				log.Printf("agent: skipping delete of %q — already absent on %s", fc.Path, branch)
				continue
			}
			if err := gh.DeleteFileContent(ctx, owner, repo, fc.Path, commitMsg, sha, branch); err != nil {
				return fmt.Errorf("agent: deleting %q: %w", fc.Path, err)
			}
			continue
		}

		// "create" or "update" (sanitizeAgentPatch already rejected any
		// other value).
		_, sha, found, err := gh.GetFileContentWithSHA(ctx, owner, repo, fc.Path, branch)
		if err != nil {
			return fmt.Errorf("agent: checking existing content of %q: %w", fc.Path, err)
		}
		if !found {
			sha = ""
		}
		if err := gh.PutFileContentOnBranch(ctx, owner, repo, fc.Path, commitMsg, []byte(fc.Content), sha, branch); err != nil {
			return fmt.Errorf("agent: writing %q: %w", fc.Path, err)
		}
	}
	return nil
}

// formatAgentPRBody builds the new PR's description: the model's own
// (already-validated) summary, a fixed pointer back to the target — "Fixes
// #N" (which auto-closes N on merge) only when the target is an ISSUE;
// merely "Related to #N" for a PR target, since this is an alternative
// implementation offered alongside it, not a replacement GitHub should
// auto-close anything for — the changed-files list, and the mandatory
// disclosure note.
func formatAgentPRBody(patch *model.AgentPatch, target promptbuilder.AgentTargetInfo, triggerAuthor string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n", strings.TrimSpace(patch.Summary))
	if target.IsPR {
		fmt.Fprintf(&b, "Related to #%d — an alternative implementation, requested by @%s. This does **not** close #%d automatically.\n\n", target.Number, triggerAuthor, target.Number)
	} else {
		fmt.Fprintf(&b, "Fixes #%d. Requested by @%s.\n\n", target.Number, triggerAuthor)
	}
	b.WriteString("### Files changed\n")
	for _, f := range patch.Files {
		fmt.Fprintf(&b, "- `%s` (%s)\n", f.Path, f.Action)
	}
	b.WriteString("\n" + agentMandatoryNote)
	return b.String()
}

// --- response parsing -------------------------------------------------

// stripJSONFence tolerates an optional ```json ... ``` markdown wrapper —
// shared by the agent flow's four response schemas.
func stripJSONFence(raw string) string {
	cleaned := strings.TrimSpace(raw)
	cleaned = strings.TrimPrefix(cleaned, "```json")
	cleaned = strings.TrimPrefix(cleaned, "```")
	cleaned = strings.TrimSuffix(cleaned, "```")
	return strings.TrimSpace(cleaned)
}

func parseAgentIntent(raw string) (*model.AgentIntent, error) {
	var v model.AgentIntent
	if err := json.Unmarshal([]byte(stripJSONFence(raw)), &v); err != nil {
		return nil, fmt.Errorf("failed to parse the model's JSON intent: %w (raw response: %s)", err, truncateForLog(raw))
	}
	v.Action = strings.ToLower(strings.TrimSpace(v.Action))
	switch v.Action {
	case "create_pr", "create_issue":
	default:
		v.Action = "unclear"
	}
	return &v, nil
}

func parseAgentFileSelection(raw string) (*model.AgentFileSelection, error) {
	var v model.AgentFileSelection
	if err := json.Unmarshal([]byte(stripJSONFence(raw)), &v); err != nil {
		return nil, fmt.Errorf("failed to parse the model's JSON file selection: %w (raw response: %s)", err, truncateForLog(raw))
	}
	return &v, nil
}

// parseAgentPatch parses the model's JSON response for a "create_pr"
// command. A missing/malformed moderation field defaults to "no
// violation" rather than failing the run — same reasoning as parseVerdict.
func parseAgentPatch(raw string) (*model.AgentPatch, error) {
	var v model.AgentPatch
	if err := json.Unmarshal([]byte(stripJSONFence(raw)), &v); err != nil {
		return nil, fmt.Errorf("failed to parse the model's JSON patch: %w (raw response: %s)", err, truncateForLog(raw))
	}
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

func parseAgentIssueDraft(raw string) (*model.AgentIssueDraft, error) {
	var v model.AgentIssueDraft
	if err := json.Unmarshal([]byte(stripJSONFence(raw)), &v); err != nil {
		return nil, fmt.Errorf("failed to parse the model's JSON issue draft: %w (raw response: %s)", err, truncateForLog(raw))
	}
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

// --- system prompt loading ---------------------------------------------

// agentPrompts holds system prompt #1 (repo context, shared with every
// other flow) and system prompt #5 (agent-only code/issue-generation tone
// and security rules). Deliberately does NOT include templates.md or
// labels.json — agent commands don't classify or label anything.
type agentPrompts struct {
	repoContext  string
	instructions string
}

func loadAgentPrompts(cfg *config.Config) (*agentPrompts, error) {
	// Reads RepoContextPath directly rather than going through
	// loadPrompts (which also insists on LabelsConfigPath existing) —
	// agent commands don't classify or label anything, so a repo enabling
	// ONLY this feature shouldn't be forced to maintain a labels.json it
	// never uses. Mirrors loadDiscussionPrompts's independent read of the
	// same path.
	repoContext, err := readWorkspaceFile(cfg, cfg.RepoContextPath)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w (this is system prompt #1 — the repo description, shared with every other flow, required)", cfg.RepoContextPath, err)
	}
	instructions, err := readWorkspaceFile(cfg, cfg.AgentInstructionsPath)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w (this is system prompt #5 — agent code/issue-generation rules, required whenever agent-enabled is true)", cfg.AgentInstructionsPath, err)
	}
	return &agentPrompts{repoContext: repoContext, instructions: instructions}, nil
}

func (p *agentPrompts) systemPrompt() string {
	return p.repoContext + "\n\n---\n\n" + p.instructions
}
