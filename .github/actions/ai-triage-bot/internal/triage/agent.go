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
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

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
var agentDeniedPathPrefixes = []string{".github", ".git", ".gitmodules"}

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
	commentID     string
}

// Only a leading, exact mention can start an agent command.
func matchesAgentTrigger(body, trigger string) (rest string, ok bool) {
	trigger = strings.TrimSpace(trigger)
	if trigger == "" {
		return "", false
	}
	body = strings.TrimSpace(body)
	if len(body) < len(trigger) || !strings.EqualFold(body[:len(trigger)], trigger) {
		return "", false
	}
	rest = body[len(trigger):]
	if rest != "" && !strings.ContainsRune(" \t\r\n,:", rune(rest[0])) {
		return "", false
	}
	return strings.TrimSpace(strings.TrimLeft(rest, " \t\r\n,:")), true
}

func agentCommand(text string) (action, request string) {
	verb, rest, found := strings.Cut(text, ":")
	if found {
		switch strings.ToLower(strings.TrimSpace(verb)) {
		case "ask":
			return "comment", strings.TrimSpace(rest)
		case "propose":
			return "create_pr", strings.TrimSpace(rest)
		case "issue":
			return "create_issue", strings.TrimSpace(rest)
		}
	}
	return "comment", text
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
	in.commentID = triggerID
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
	action, request := agentCommand(in.CommandText)
	if request == "" {
		return "Add a question or task to the mention. Use `ask: ...` for analysis or `propose: ...` for a draft PR when enabled.", nil
	}
	if action != "comment" && cfg.AgentMode != "propose" {
		return "This agent is configured to answer with comments. Use `ask: ...` to analyze the code.", nil
	}
	in.CommandText = request
	targetNumber, ok := extractAgentTarget(in.CommandText, in.DefaultTarget)
	if !ok {
		return "Couldn't find an issue/PR number in that command. Mention one explicitly (e.g. \"fix this issue: #31\"), or post the command as a comment directly on the issue/PR you mean.", nil
	}

	target, err := gh.GetIssue(ctx, owner, repo, targetNumber)
	if err != nil {
		return "", fmt.Errorf("agent: fetching #%d: %w", targetNumber, err)
	}

	ap, err := loadAgentPrompts(cfg)
	if err != nil {
		return "", err
	}
	systemPrompt := ap.systemPrompt()

	switch action {
	case "create_issue":
		return runAgentCreateIssue(ctx, cfg, gh, aiClient, systemPrompt, owner, repo, in, targetNumber, target)
	case "create_pr":
		return runAgentCreatePR(ctx, cfg, gh, aiClient, systemPrompt, owner, repo, in, targetNumber, target)
	default:
		return runAgentAnswer(ctx, cfg, gh, aiClient, systemPrompt, owner, repo, in, target)
	}
}

func runAgentAnswer(ctx context.Context, cfg *config.Config, gh *ghclient.Client, aiClient *ai.Client, systemPrompt, owner, repo string, in AgentTrigger, target *ghclient.Issue) (string, error) {
	info := promptbuilder.AgentTargetInfo{Number: target.Number, IsPR: target.PullRequest != nil, Title: target.Title, Body: target.Body, State: target.State, Author: target.User.Login}
	ref := ""
	if info.IsPR {
		pull, err := gh.GetPullRequest(ctx, owner, repo, target.Number)
		if err != nil {
			return "", fmt.Errorf("agent: fetching PR head: %w", err)
		}
		ref = pull.Head.SHA
		if diff, err := gh.GetPullDiff(ctx, owner, repo, target.Number); err == nil {
			info.Diff = limitDiff(diff, cfg.MaxDiffBytes)
		}
	}
	files, failed := gatherAgentCodeContext(ctx, cfg, gh, aiClient, systemPrompt, owner, repo, ref, in, target, info, info.IsPR)
	references := fetchReferences(ctx, gh, owner, repo, extractIssueRefs(target.Body, target.Number, cfg.MaxReferencedIssues))
	raw, err := aiClient.Generate(ctx, systemPrompt, promptbuilder.BuildAgentAnswerPrompt(in.TriggerAuthor, in.CommandText, info, files, failed, references))
	if err != nil {
		return "", fmt.Errorf("agent: answering question: %w", err)
	}
	var answer struct {
		Answer string `json:"answer"`
	}
	if err := json.Unmarshal([]byte(stripJSONFence(raw)), &answer); err != nil {
		return "", fmt.Errorf("agent: parsing answer: %w", err)
	}
	if strings.TrimSpace(answer.Answer) == "" {
		return "", errors.New("agent: model returned an empty answer")
	}
	return answer.Answer, nil
}

func limitDiff(diff string, max int) string {
	if len(diff) <= max {
		return diff
	}
	return diff[:max] + "\n... (diff truncated) ...\n"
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
			targetInfo.Diff = limitDiff(diff, cfg.MaxDiffBytes)
		} else {
			log.Printf("agent: could not fetch diff for target PR #%d, continuing without it: %v", targetNumber, derr)
		}
	}

	files, failedFiles := gatherAgentCodeContext(ctx, cfg, gh, aiClient, systemPrompt, owner, repo, baseSHA, in, target, targetInfo, isPR)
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
		if !f.Truncated {
			readPaths[f.Path] = true
		}
	}
	if ok, reason := sanitizeAgentPatch(patch, cfg.AgentMaxOutputFiles, cfg.AgentMaxOutputBytes, readPaths); !ok {
		log.Printf("agent: generated patch for #%d rejected by validation: %s", targetNumber, reason)
		return fmt.Sprintf("The proposed change for #%d was rejected by a safety check, so no PR was opened: %s", targetNumber, reason), nil
	}

	changes, err := prepareAgentTree(ctx, gh, owner, repo, baseSHA, patch.Files)
	if err != nil {
		return "", err
	}
	// Replaying the same event cannot publish another branch or overwrite this one.
	branchID := sha256.Sum256([]byte(in.commentID))
	branch := fmt.Sprintf("%s%d-%x", cfg.AgentBranchPrefix, targetNumber, branchID[:8])
	commitMsg := strings.TrimSpace(patch.CommitMessage)
	if commitMsg == "" {
		commitMsg = fmt.Sprintf("Propose a change for #%d", targetNumber)
	}
	commitSHA, err := gh.CreateCodeCommit(ctx, owner, repo, baseSHA, commitMsg, changes)
	if err != nil {
		return "", fmt.Errorf("agent: creating proposal commit: %w", err)
	}
	if err := gh.CreateRef(ctx, owner, repo, branch, commitSHA); err != nil {
		return "", fmt.Errorf("agent: creating proposal branch: %w", err)
	}

	title := strings.TrimSpace(patch.Title)
	if title == "" {
		title = fmt.Sprintf("AI agent: proposed change for #%d", targetNumber)
	}
	prBody := formatAgentPRBody(patch, targetInfo, in.TriggerAuthor)

	prNumber, prURL, err := gh.CreatePullRequest(ctx, owner, repo, title, prBody, branch, baseBranch)
	if err != nil {
		return "", fmt.Errorf("agent: opening draft PR from %s (proposal commit %s): %w", branch, commitSHA, err)
	}

	log.Printf("agent: opened PR #%d (%s) for target #%d, requested by @%s", prNumber, prURL, targetNumber, in.TriggerAuthor)
	return fmt.Sprintf("Opened #%d proposing a change for #%d: **%s**\n\n%s", prNumber, targetNumber, title, prURL), nil
}

// gatherAgentCodeContext combines explicit citations and PR paths, with tree discovery as a fallback.
func gatherAgentCodeContext(ctx context.Context, cfg *config.Config, gh *ghclient.Client, aiClient *ai.Client, systemPrompt, owner, repo, baseBranch string, in AgentTrigger, target *ghclient.Issue, targetInfo promptbuilder.AgentTargetInfo, isPR bool) (files []promptbuilder.FileSnippet, failed []string) {
	paths := extractFilePaths(in.CommandText + "\n" + target.Body)
	if isPR {
		pf, err := gh.ListPullFiles(ctx, owner, repo, target.Number)
		if err != nil {
			log.Printf("agent: could not list changed files for PR #%d: %v", target.Number, err)
		}
		for _, f := range pf {
			if f.Status != "removed" {
				paths = append(paths, f.Filename)
			}
		}
	}
	return discoverCodeContext(ctx, gh, aiClient, systemPrompt, owner, repo, baseBranch, in, targetInfo, paths, cfg.AgentMaxContextFiles, cfg.MaxFileBytes, cfg.AgentMaxTreeEntries)
}

// discoverCodeContext falls back to tree search when explicit paths are absent or all fail.
func discoverCodeContext(ctx context.Context, gh *ghclient.Client, aiClient *ai.Client, systemPrompt, owner, repo, ref string, in AgentTrigger, info promptbuilder.AgentTargetInfo, paths []string, maxFiles, maxBytes, maxEntries int) (files []promptbuilder.FileSnippet, failed []string) {
	files, failed = fetchFiles(ctx, gh, owner, repo, ref, paths, maxFiles, maxBytes)
	if len(files) != 0 {
		return files, failed
	}
	if ref == "" {
		meta, err := gh.GetRepository(ctx, owner, repo)
		if err != nil {
			log.Printf("code discovery: fetching repository: %v", err)
			return files, failed
		}
		ref = meta.DefaultBranch
	}
	selected, err := selectAgentFilesFromTree(ctx, gh, aiClient, systemPrompt, owner, repo, ref, in.TriggerAuthor, in.CommandText, info, maxFiles, maxBytes, maxEntries)
	if err != nil {
		log.Printf("code discovery: %v", err)
		return files, failed
	}
	files, missing := fetchFiles(ctx, gh, owner, repo, ref, selected, maxFiles, maxBytes)
	return files, append(failed, missing...)
}

// selectAgentFilesFromTree lets the model choose from bounded, ranked repository paths.
func selectAgentFilesFromTree(ctx context.Context, gh *ghclient.Client, aiClient *ai.Client, systemPrompt, owner, repo, baseBranch, triggerAuthor, commandText string, targetInfo promptbuilder.AgentTargetInfo, maxFiles, maxBytes, maxEntries int) ([]string, error) {
	entries, truncated, err := gh.GetTree(ctx, owner, repo, baseBranch)
	if err != nil {
		return nil, fmt.Errorf("listing repository tree: %w", err)
	}
	if truncated {
		log.Printf("agent: repository tree listing was truncated by GitHub (very large repo) — file selection only sees a partial listing")
	}

	var candidates []string
	for _, e := range entries {
		if e.Type != "blob" || e.Mode == "120000" || e.Size > maxBytes || !readableCodePath(e.Path) || isLikelyNoise(e.Path) {
			continue
		}
		candidates = append(candidates, e.Path)
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	candidates = rankSourcePaths(candidates, targetInfo.Title+" "+commandText, maxEntries)

	prompt := promptbuilder.BuildAgentFileSelectionPrompt(triggerAuthor, commandText, targetInfo, candidates, maxFiles)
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

func rankSourcePaths(paths []string, query string, limit int) []string {
	words := func(text string) []string {
		return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		})
	}
	terms := make(map[string]bool)
	for _, word := range words(query) {
		if len(word) >= 3 {
			terms[word] = true
		}
	}
	scores := make(map[string]int, len(paths))
	for _, p := range paths {
		for _, word := range words(p) {
			if terms[word] {
				scores[p]++
			}
		}
	}
	slices.SortStableFunc(paths, func(a, b string) int { return cmp.Compare(scores[b], scores[a]) })
	return paths[:min(limit, len(paths))]
}

// sanitizeAgentPatch checks output size, paths and whether edits have full source context.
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
		for other := range seen {
			if strings.HasPrefix(cleaned, other+"/") || strings.HasPrefix(other, cleaned+"/") {
				return false, "the proposed files have conflicting paths"
			}
		}
		seen[cleaned] = true

		switch fc.Action {
		case "create":
			if readPaths[cleaned] {
				return false, fmt.Sprintf("path %q already exists; use update", cleaned)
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

// agentPathAllowed validates one repository-relative path and protects automation files.
func agentPathAllowed(raw string) (cleaned string, ok bool, reason string) {
	lower := strings.ToLower(raw)
	if !readableCodePath(raw) {
		return "", false, "invalid or sensitive repository path"
	}
	for _, denied := range agentDeniedPathPrefixes {
		if lower == denied || strings.HasPrefix(lower, denied+"/") {
			return "", false, "repository configuration paths are protected"
		}
	}
	switch lower {
	case "action.yml", "action.yaml", "jenkinsfile", ".gitlab-ci.yml", ".travis.yml", "azure-pipelines.yml":
		return "", false, "automation entry points are protected"
	}
	return raw, true, ""
}

func readableCodePath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || path.Clean(p) != p ||
		strings.ContainsAny(p, "\\:%") || strings.ContainsFunc(p, unicode.IsControl) {
		return false
	}
	for _, part := range strings.Split(strings.ToLower(p), "/") {
		if part == "." || part == ".." || part == ".git" || part == ".ssh" || part == ".aws" ||
			part == ".env" || strings.HasPrefix(part, ".env.") ||
			strings.HasSuffix(part, ".pem") || strings.HasSuffix(part, ".key") {
			return false
		}
	}
	return true
}

func prepareAgentTree(ctx context.Context, gh *ghclient.Client, owner, repo, baseSHA string, files []model.AgentFileChange) ([]ghclient.TreeChange, error) {
	entries, truncated, err := gh.GetTree(ctx, owner, repo, baseSHA)
	if err != nil {
		return nil, fmt.Errorf("agent: checking the base tree: %w", err)
	}
	if truncated {
		return nil, errors.New("agent: cannot validate changes against a truncated repository tree")
	}
	existing := make(map[string]ghclient.TreeEntry, len(entries))
	for _, entry := range entries {
		existing[entry.Path] = entry
	}
	var changes []ghclient.TreeChange
	for _, file := range files {
		entry, found := existing[file.Path]
		mode := "100644"
		if strings.Contains(file.Content, "\x00") {
			return nil, fmt.Errorf("agent: %q contains binary data", file.Path)
		}
		if file.Action == "create" {
			if found {
				return nil, fmt.Errorf("agent: refusing to create existing path %q", file.Path)
			}
		} else {
			if !found || (entry.Mode != "100644" && entry.Mode != "100755") {
				return nil, fmt.Errorf("agent: %q is not a regular file in the base commit", file.Path)
			}
			mode = entry.Mode
		}
		for parent := path.Dir(file.Path); parent != "."; parent = path.Dir(parent) {
			if entry, found := existing[parent]; found && entry.Type != "tree" {
				return nil, fmt.Errorf("agent: parent %q is not a directory", parent)
			}
		}
		change := ghclient.TreeChange{Path: file.Path, Mode: mode, Content: file.Content, Delete: file.Action == "delete"}
		changes = append(changes, change)
	}
	return changes, nil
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

func parseAgentFileSelection(raw string) (*model.AgentFileSelection, error) {
	var v model.AgentFileSelection
	if err := json.Unmarshal([]byte(stripJSONFence(raw)), &v); err != nil {
		return nil, fmt.Errorf("failed to parse the model's JSON file selection: %w", err)
	}
	return &v, nil
}

// parseAgentPatch parses the model's JSON response for a "create_pr"
// command. A missing/malformed moderation field defaults to "no
// violation" rather than failing the run — same reasoning as parseVerdict.
func parseAgentPatch(raw string) (*model.AgentPatch, error) {
	var v model.AgentPatch
	if err := json.Unmarshal([]byte(stripJSONFence(raw)), &v); err != nil {
		return nil, fmt.Errorf("failed to parse the model's JSON patch: %w", err)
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
		return nil, fmt.Errorf("failed to parse the model's JSON issue draft: %w", err)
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
