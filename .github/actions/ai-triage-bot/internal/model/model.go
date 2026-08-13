// Package model contains data structures shared across the bot's packages.
package model

// LabelDef describes one label from .github/ai-triage/labels.json.
type LabelDef struct {
	Name        string   `json:"name"`
	Color       string   `json:"color"`       // hex without "#", e.g. "d73a4a"
	Description string   `json:"description"` // shown to the AI and in the GitHub UI
	AppliesTo   []string `json:"applies_to"`  // "issue" and/or "pull_request"
}

// LabelsConfig is the root of labels.json.
type LabelsConfig struct {
	Labels []LabelDef `json:"labels"`
}

// AIVerdict is exactly what the model must return as JSON.
type AIVerdict struct {
	Verdict    string          `json:"verdict"`              // "trash" | "valid"
	Label      string          `json:"label"`                // a label name from the allowed list (or "trash")
	Comment    string          `json:"comment"`              // short comment for the issue/PR
	Moderation *ModerationFlag `json:"moderation,omitempty"` // doxxing/abuse verdict, independent of the above
	Duplicate  *DuplicateFlag  `json:"duplicate,omitempty"`  // duplicate-of verdict, independent of the above — see internal/duplicate
}

// DuplicateFlag is the model's judgment on whether this issue/PR duplicates
// an existing one, made ONLY by actually comparing the two texts — never
// from a candidate's keyword-overlap score alone, which is a
// candidate-selection heuristic (see internal/duplicate), not evidence of a
// match. Independent of Verdict/Label/Comment: a well-formed, substantive
// report can still be a duplicate.
type DuplicateFlag struct {
	IsDuplicate bool `json:"is_duplicate"`
	// OfNumber is the ORIGINAL issue/PR's number this duplicates. Must be
	// one of the candidate numbers actually shown to the model — the
	// caller (internal/triage) validates that independently before acting
	// on this, so a hallucinated or misread number is never trusted.
	// 0 when IsDuplicate is false.
	OfNumber int `json:"of_number"`
	// Reason is one factual English sentence naming the specific shared
	// substance (the same bug / same root cause / same concrete request) —
	// not a restatement of the candidate's overlap score.
	Reason string `json:"reason"`
}

// ModerationFlag is the model's judgment on whether the issue/PR content
// ITSELF is a moderation violation (personal-data exposure or severe
// targeted abuse) — as opposed to "trash", which is a quality verdict. The
// two are independent: a well-formed, substantive bug report can still doxx
// someone. See internal/triage/moderation.go for what happens when
// Violation is true.
type ModerationFlag struct {
	Violation bool   `json:"violation"`
	Kind      string `json:"kind"`   // "doxxing" | "abuse" | "both" | "" (empty when Violation is false)
	Reason    string `json:"reason"` // one factual sentence, English, without repeating the exposed data/slurs verbatim
}

// DiscussionVerdict is exactly what the model must return as JSON for the
// discussions Q&A flow (internal/triage/discussion.go). Deliberately a
// different, smaller schema than AIVerdict: there's no "label"
// (discussions aren't classified/gatekept, they're answered) and no "trash"
// verdict (an authorized maintainer explicitly asked a question; the
// response is either an answer or an honest "can't determine", never a
// rejection of the discussion itself).
type DiscussionVerdict struct {
	// Answer is the actual response to the maintainer's question, in
	// English. Same evidence-bar rules as AIVerdict.Comment apply: a
	// technical claim can only be confirmed by citing a specific file/line
	// that was actually read.
	Answer string `json:"answer"`

	// Confidence states how well-grounded Answer is, so a reader can tell
	// "verified against the code" from "best guess from the discussion
	// text alone" at a glance:
	//   - "confirmed": grounded in a specific file/line actually read
	//   - "likely": consistent with what was read, but not a direct citation
	//   - "uncertain": the available context doesn't clearly settle it
	//   - "cannot_determine": nothing fetched (files/references/attachments)
	//     bears on the question at all
	Confidence string `json:"confidence"`

	// Moderation mirrors AIVerdict.Moderation, but scoped ONLY to the
	// discussion's own opening post — never to other users' comments read
	// in as context. The scope limit is deliberate, not an oversight —
	// see internal/triage/discussion.go.
	Moderation *ModerationFlag `json:"moderation,omitempty"`
}

// ---------------------------------------------------------------------
// Agent-command flow (internal/triage/agent.go, off by default — see
// Config.AgentEnabled). An authorized maintainer @-mentions AgentTrigger in
// a comment on an issue, a PR, or a discussion, pointing the bot at a
// target issue/PR ("...to fix this issue: #31", "...read this PR: #51,
// and make a better version"), and the bot either opens a new PR with a
// proposed code change or files a new issue related to the target. Three
// small, separate schemas below, one per step of that pipeline — kept
// separate because each step's failure mode and validation differ (see
// internal/triage/agent.go's doc comment on why the model's structural
// claims are never trusted outright).
// ---------------------------------------------------------------------

// AgentIntent is the model's classification of an authorized maintainer's
// command — the FIRST, small AI call in the pipeline, before any repo code
// is even read. This exists mainly so the trigger phrase can accept
// natural language in any language ("make me a PR to fix this issue" works
// in any language) instead of a brittle hand-rolled English keyword regex.
type AgentIntent struct {
	// Action is "create_pr" (the maintainer wants a code change proposed
	// as a new pull request), "create_issue" (the maintainer wants a new,
	// related issue filed), or "unclear" (the command doesn't map to
	// either — the caller replies asking for clarification and stops,
	// never guesses).
	Action string `json:"action"`
	// Task restates the maintainer's request as one imperative English
	// sentence, derived ONLY from their own comment (never from the
	// target issue/PR's content) — used in logs and as a fallback PR/issue
	// title, not as the primary directive fed to later steps (see
	// promptbuilder/agent.go).
	Task string `json:"task"`
}

// AgentFileSelection is the model's choice of which repository files (from
// a plain path listing, no content) it needs to read in full before it can
// propose a code change — used ONLY as a fallback when a "create_pr"
// command's target issue doesn't cite any specific file path itself (see
// internal/triage/agent.go).
type AgentFileSelection struct {
	Paths []string `json:"paths"`
}

// AgentFileChange is one file a "create_pr" command proposes to create,
// modify, or delete. Content is the file's FULL new content (not a diff/
// patch) for "create"/"update"; ignored for "delete". Full-content rather
// than a unified diff is a deliberate choice — see internal/triage/agent.go's
// package doc comment for why.
type AgentFileChange struct {
	Path    string `json:"path"`
	Action  string `json:"action"` // "create" | "update" | "delete"
	Content string `json:"content"`
}

// AgentPatch is the model's full proposed code change for a "create_pr"
// agent command. NOTHING in here is applied to the repository as-is —
// internal/triage/agent.go independently validates every path (no
// traversal, no absolute paths, never inside a denylisted directory like
// .github/workflows/) and enforces the configured file-count/byte-count
// caps before committing anything — a model's structural claim about its
// own output is never trusted outright.
type AgentPatch struct {
	// Title is a short PR title (<= ~70 chars is the convention, not enforced).
	Title string `json:"title"`
	// Summary is a short (1 paragraph) English explanation of the change,
	// used in the PR body.
	Summary string `json:"summary"`
	// CommitMessage is the git commit message used for the file writes.
	CommitMessage string            `json:"commit_message"`
	Files         []AgentFileChange `json:"files"`
	// Unable is true when the model could NOT produce a safe/sufficient
	// change from what it was given (missing context, task too vague, task
	// requires something outside what a single-pass file-level edit can
	// do, ...). UnableReason is the (English) explanation shown back to
	// the maintainer instead of a PR link. Preferred over the model
	// silently inventing a low-quality or partial change.
	Unable       bool   `json:"unable"`
	UnableReason string `json:"unable_reason"`
	// Moderation is scoped ONLY to the TARGET issue/PR's content (title,
	// body, diff) — never to the maintainer's own trusted command, same
	// scoping rule as DiscussionVerdict.Moderation. When this fires, the
	// PR is never created (see internal/triage/agent.go).
	Moderation *ModerationFlag `json:"moderation,omitempty"`
}

// ---------------------------------------------------------------------
// Commit review (internal/triage/commitcomment.go, off by default — see
// Config.CommitReviewEnabled). The repo OWNER @-mentions
// CommitReviewTrigger in a comment on a commit, and the bot rates that one
// commit's message + diff.
// ---------------------------------------------------------------------

// CommitReviewVerdict is exactly what the model must return as JSON for the
// commit-review flow.
type CommitReviewVerdict struct {
	// Score is an overall quality rating, 1 (serious problems) to 10
	// (exemplary) — a quick-scan number, not the substance itself.
	Score int `json:"score"`
	// Summary is a short (1 paragraph), English overall verdict.
	Summary string `json:"summary"`
	// Strengths is what the commit does well — can be empty if genuinely none.
	Strengths string `json:"strengths"`
	// Concerns is problems, risks, or open questions — can be empty if
	// genuinely none; an empty Concerns with a high Score is normal for a
	// clean commit, not something to pad out.
	Concerns string `json:"concerns"`
	// Moderation mirrors AIVerdict.Moderation, scoped to the commit's own
	// message/diff content.
	Moderation *ModerationFlag `json:"moderation,omitempty"`
}

// AgentIssueDraft is the model's proposal for a new, related issue (a
// "create_issue" agent command).
type AgentIssueDraft struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	// Unable/UnableReason mirror AgentPatch's fields, same rationale.
	Unable       bool   `json:"unable"`
	UnableReason string `json:"unable_reason"`
	// Moderation is scoped ONLY to the TARGET issue/PR's content — same
	// rule as AgentPatch.Moderation.
	Moderation *ModerationFlag `json:"moderation,omitempty"`
}
