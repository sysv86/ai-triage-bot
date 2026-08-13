package triage

import (
	"context"
	"fmt"
	"log"

	"aitriage/internal/ai"
	"aitriage/internal/config"
	"aitriage/internal/duplicate"
	"aitriage/internal/ghclient"
	"aitriage/internal/githubevent"
	"aitriage/internal/laplace"
	"aitriage/internal/promptbuilder"
)

// HandlePullRequest is the entry point for "pull_request"/"pull_request_target"
// events. modGH is the (optional, may be nil) elevated-permission client
// used only for user blocking when the AI flags a moderation violation —
// PRs themselves can never be truly deleted via any GitHub API, so modGH
// only affects whether a repeat offender gets blocked, never the PR's
// content. See internal/triage/moderation.go.
func HandlePullRequest(ctx context.Context, cfg *config.Config, gh, modGH *ghclient.Client, aiClient *ai.Client, event *githubevent.Event) error {
	if event.PullRequest == nil {
		return fmt.Errorf("pull_request event payload is missing the pull_request field")
	}
	if event.Action != "opened" {
		log.Printf("PR #%d: action=%q, the bot only reacts to 'opened' — exiting", event.PullRequest.Number, event.Action)
		return nil
	}

	owner, repo := cfg.RepoOwner, cfg.RepoName
	number := event.PullRequest.Number
	author := event.PullRequest.User.Login

	// Idempotency: one comment, and the bot never touches this PR again.
	done, err := alreadyProcessed(ctx, gh, owner, repo, number)
	if err != nil {
		return fmt.Errorf("checking prior comments: %w", err)
	}
	if done {
		log.Printf("PR #%d was already processed by the bot — exiting", number)
		return nil
	}

	p, err := loadPrompts(cfg)
	if err != nil {
		return err
	}
	prLabels := filterLabels(p.labels, "pull_request")

	pr, err := gh.GetPullRequest(ctx, owner, repo, number)
	if err != nil {
		return fmt.Errorf("fetching PR #%d: %w", number, err)
	}

	// The diff is the main source of context for a PR, read in one request.
	diff, err := gh.GetPullDiff(ctx, owner, repo, number)
	if err != nil {
		return fmt.Errorf("fetching diff for PR #%d: %w", number, err)
	}
	if len(diff) > cfg.MaxDiffBytes {
		diff = diff[:cfg.MaxDiffBytes] + "\n... (diff truncated to save tokens) ...\n"
	}

	// Plus the full versions of a few changed files — the diff alone doesn't
	// always show the surrounding context. Shares its budget with the issue
	// flow (cfg.MaxFiles); noisy files (lockfiles, binaries, vendored code)
	// are skipped since they don't add useful context.
	files, err := gh.ListPullFiles(ctx, owner, repo, number)
	if err != nil {
		return fmt.Errorf("fetching file list for PR #%d: %w", number, err)
	}
	var extraFiles []promptbuilder.FileSnippet
	budget := cfg.MaxFiles
	for _, f := range files {
		if budget <= 0 {
			break
		}
		if isLikelyNoise(f.Filename) {
			continue
		}
		content, err := gh.GetFileContent(ctx, owner, repo, f.Filename, pr.Head.SHA)
		if err != nil {
			log.Printf("PR #%d: skipping file %q: %v", number, f.Filename, err)
			continue
		}
		truncated := false
		if len(content) > cfg.MaxFileBytes {
			content = content[:cfg.MaxFileBytes]
			truncated = true
		}
		extraFiles = append(extraFiles, promptbuilder.FileSnippet{Path: f.Filename, Content: content, Truncated: truncated})
		budget--
	}
	log.Printf("PR #%d: diff %d bytes, %d files changed, %d full versions read", number, len(diff), len(files), len(extraFiles))

	// Cross-referenced issues/PRs (e.g. "fixes #42") — resolved so the model
	// can check the claim against what #42 actually says.
	refNumbers := extractIssueRefs(pr.Body, number, cfg.MaxReferencedIssues)
	references := fetchReferences(ctx, gh, owner, repo, refNumbers)
	if len(references) > 0 {
		log.Printf("PR #%d: resolved %d referenced issue(s)/PR(s)", number, len(references))
	}

	// Duplicate candidates — same keyword-overlap shortlist as for issues
	// (internal/duplicate), scoped to other pull requests in this repo.
	// Never authoritative by itself; a search failure is logged and
	// swallowed rather than failing the run.
	var dupCandidates []duplicate.Candidate
	if cfg.DuplicateDetectionEnabled {
		dupCandidates, err = duplicate.FindCandidates(ctx, gh, owner, repo, number, pr.Title, pr.Body, duplicate.Options{
			Kind:           "pull_request",
			MaxCandidates:  cfg.MaxDuplicateCandidates,
			SearchKeywords: cfg.DuplicateSearchKeywords,
			MinSimilarity:  cfg.DuplicateMinSimilarity,
			MaxBodyChars:   cfg.DuplicateMaxBodyChars,
		})
		if err != nil {
			log.Printf("PR #%d: duplicate candidate search failed, continuing without it: %v", number, err)
			dupCandidates = nil
		} else if len(dupCandidates) > 0 {
			log.Printf("PR #%d: found %d possible duplicate candidate(s), top score %.2f", number, len(dupCandidates), dupCandidates[0].Score)
		}
	}

	// Author attachments (screenshots/logs in the PR description).
	// Anything that fails automatic screening is NOT read; rejectedAtts
	// carries why, so the model judges by text alone.
	imageAtts, textAtts, rejectedAtts := fetchBodyAttachments(ctx, cfg, pr.Body)

	// Laplace factor: for PRs, also checks commit git metadata (author/
	// committer email/name — noreply/actions/codex/copilot/claude patterns
	// suggest an automated pipeline rather than a human).
	factor := laplace.Compute(ctx, gh, laplace.Input{
		Owner: owner, Repo: repo, Author: author,
		AuthorType: event.PullRequest.User.Type, Body: pr.Body,
		IsPR: true, PRNumber: number,
	})
	log.Printf("PR #%d: laplace factor = %d/100 (%s), %d signals", number, factor.Score, factor.Level(), len(factor.Signals))

	userPrompt := promptbuilder.BuildPRPrompt(promptbuilder.PRInput{
		Number:              number,
		Title:               pr.Title,
		Body:                pr.Body,
		Author:              author,
		Diff:                diff,
		Files:               extraFiles,
		References:          references,
		DuplicateCandidates: toPromptCandidates(dupCandidates),
		AllowedLabels:       prLabels,
		LaplaceFactor:       factor.PromptBlock(),
		AttachedImages:      len(imageAtts),
		AttachedTexts:       textAtts,
		RejectedAttachments: rejectedAtts,
	})
	raw, err := aiClient.GenerateWithImages(ctx, p.systemPrompt(), userPrompt, imageAtts)
	if err != nil {
		return fmt.Errorf("gemini request: %w", err)
	}
	verdict, err := parseVerdict(raw)
	if err != nil {
		return fmt.Errorf("parsing gemini response: %w", err)
	}

	// Moderation takes priority over the normal label/comment flow: see
	// internal/triage/moderation.go. Note PRs can never truly be deleted
	// (no such GitHub API exists) — this redacts/closes/locks instead.
	if verdict.Moderation != nil && verdict.Moderation.Violation {
		return handleModerationViolation(ctx, cfg, gh, modGH, owner, repo, number, author, pr.Title, "", true, verdict.Moderation)
	}

	// Duplicate — closes the PR instead of running the normal label/comment
	// flow below, but ONLY if the model named a candidate number that was
	// actually shown to it. See closeIssueAsDuplicate's twin in issue.go
	// for why an unvalidated number is never trusted.
	if verdict.Duplicate != nil && verdict.Duplicate.IsDuplicate {
		if validDuplicateTarget(dupCandidates, verdict.Duplicate.OfNumber) {
			return closePRAsDuplicate(ctx, gh, p, owner, repo, number, verdict.Duplicate.OfNumber, verdict.Duplicate.Reason)
		}
		log.Printf("PR #%d: model flagged a duplicate of #%d, but that number wasn't among the %d candidate(s) shown to it — ignoring the duplicate flag and continuing normal triage",
			number, verdict.Duplicate.OfNumber, len(dupCandidates))
	}

	finalLabel := resolveLabel(verdict, prLabels)
	labelDef := findLabelDef(p.labels, finalLabel)
	if err := gh.EnsureLabel(ctx, owner, repo, labelDef.Name, labelDef.Color, labelDef.Description); err != nil {
		return fmt.Errorf("creating label %q: %w", labelDef.Name, err)
	}
	if err := gh.AddLabels(ctx, owner, repo, number, []string{finalLabel}); err != nil {
		return fmt.Errorf("applying label %q to PR #%d: %w", finalLabel, number, err)
	}
	comment := formatComment(verdict.Comment, verdict.Verdict, attachmentScreeningNote(rejectedAtts))
	if err := gh.CreateComment(ctx, owner, repo, number, comment); err != nil {
		return fmt.Errorf("posting comment on PR #%d: %w", number, err)
	}

	log.Printf("PR #%d processed: verdict=%s label=%s", number, verdict.Verdict, finalLabel)
	return nil
}

// closePRAsDuplicate applies the "duplicate" label, posts the model's
// (already-validated) explanation linking back to the original, and closes
// the PR without merging it. Reached only after HandlePullRequest has
// confirmed ofNumber was one of the candidates shown to the model — see
// validDuplicateTarget in internal/triage/common.go.
func closePRAsDuplicate(ctx context.Context, gh *ghclient.Client, p *prompts, owner, repo string, number, ofNumber int, reason string) error {
	labelDef := findLabelDef(p.labels, "duplicate")
	if err := gh.EnsureLabel(ctx, owner, repo, labelDef.Name, labelDef.Color, labelDef.Description); err != nil {
		log.Printf("warning: failed to create the duplicate label: %v", err)
	}
	if err := gh.AddLabels(ctx, owner, repo, number, []string{"duplicate"}); err != nil {
		return fmt.Errorf("applying duplicate label to PR #%d: %w", number, err)
	}

	comment := formatComment(duplicateComment(ofNumber, reason), "duplicate")
	if err := gh.CreateComment(ctx, owner, repo, number, comment); err != nil {
		return fmt.Errorf("posting duplicate comment on PR #%d: %w", number, err)
	}
	if err := gh.ClosePullRequest(ctx, owner, repo, number); err != nil {
		return fmt.Errorf("closing PR #%d as duplicate: %w", number, err)
	}

	log.Printf("PR #%d closed as duplicate of #%d", number, ofNumber)
	return nil
}
