// Package config reads the bot's configuration from environment variables,
// which action.yml passes in.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// IssueMetadataRule maps a validated triage label to existing GitHub issue metadata.
type IssueMetadataRule struct {
	Type   string                    `json:"type"`
	Fields map[int64]json.RawMessage `json:"fields"`
}

// Config holds everything needed for one bot run (one event = one run).
type Config struct {
	GitHubToken        string
	GeminiAPIKeys      []string
	GeminiModel        string
	GeminiAgentModel   string
	GeminiReviewModel  string
	IssueCodeDiscovery bool
	IssueMetadata      map[string]IssueMetadataRule
	BotLogin           string
	AgentMode          string

	// Retry-with-backoff on Gemini rate-limit/transient errors (429,
	// RESOURCE_EXHAUSTED, 503, etc.): the same key is retried up to
	// GeminiMaxRetries more times with exponential backoff, then the
	// client rotates to the next key in the pool; only after every key
	// has exhausted its retries does the call fail. See internal/ai/gemini.go.
	GeminiMaxRetries     int
	GeminiRetryBaseDelay time.Duration
	GeminiRetryMaxDelay  time.Duration

	Workspace        string // root of the checked-out repo (GITHUB_WORKSPACE)
	RepoContextPath  string // system prompt #1 (repo description)
	InstructionsPath string // system prompt #2 (instructions/tone)
	TemplatesPath    string // system prompt #3 (optional canned patterns for recurring issue/PR shapes)
	LabelsConfigPath string // config of allowed labels

	SpamWindow    time.Duration
	SpamThreshold int

	MaxFiles     int
	MaxFileBytes int
	MaxDiffBytes int

	// MaxExtractedPaths guards against issue bodies that list an excessive
	// number of file paths purely to make the bot hammer the GitHub API
	// (each path is a separate Contents API call). Above this count the
	// issue is treated as abuse and labeled without ever calling the AI.
	MaxExtractedPaths int

	// MaxReferencedIssues caps how many other issues/PRs (referenced as
	// "#123") the bot resolves and passes as context per run, so a body
	// can't force an unbounded number of extra GitHub API calls by listing
	// "#1 #2 #3 ...". 0 disables reference resolution entirely.
	MaxReferencedIssues int

	// Duplicate detection: a local keyword-overlap search (internal/duplicate)
	// shortlists existing issues/PRs that might describe the same problem,
	// which the AI then compares against the new one, full text against
	// full text, and decides for itself. ON by default; a genuine match
	// gets the "duplicate" label and the issue/PR is closed automatically.
	DuplicateDetectionEnabled bool

	// MaxDuplicateCandidates caps how many shortlisted candidates are
	// fetched in full and shown to the model per run — bounds both the
	// extra GitHub API calls and the prompt's token budget.
	MaxDuplicateCandidates int

	// DuplicateSearchKeywords caps how many significant keywords, extracted
	// from the new issue/PR's title, go into the GitHub search query.
	DuplicateSearchKeywords int

	// DuplicateMinSimilarity is the minimum local keyword-overlap score
	// (0.0-1.0) a search hit needs to be shown to the model at all —
	// filters out the loosely-related noise a broad search returns.
	DuplicateMinSimilarity float64

	// DuplicateMaxBodyChars truncates a candidate's body before it's
	// scored and shown to the model, mirroring maxReferenceBodyChars for
	// explicitly cross-referenced issues.
	DuplicateMaxBodyChars int

	// MaxAPICalls is a hard ceiling on GitHub API calls for a single run —
	// a circuit breaker. If something drives the bot into making far more
	// requests than a normal run needs (a bug, a crafted payload, an
	// unbounded retry loop), the client starts refusing further calls and
	// the run aborts without posting anything.
	MaxAPICalls int

	// Attachments from the issue/PR body (screenshots and text files the
	// user drag-and-dropped in). See internal/attachments.
	MaxAttachments         int   // max attachments processed per run
	MaxAttachmentBytes     int64 // max size of a SINGLE attachment
	MaxAttachmentTotal     int64 // total byte budget for all attachments in one run
	AttachmentFetchTimeout time.Duration

	// Moderation: automatic removal of doxxing/severe-abuse content, with
	// escalation to an account block on a repeat offense by the same
	// author. GITHUB_TOKEN alone can only redact+close+lock content (see
	// internal/triage/moderation.go) — ModerationToken (optional) is a
	// separate, more privileged PAT that unlocks real issue deletion and
	// real user blocking. Leaving it empty is a perfectly normal, safe
	// configuration, not a partially-broken one.
	ModerationToken     string
	ModerationStatePath string // where the per-author offense-count JSON file lives in the repo
	ModerationLogIssue  int    // issue number to post an audit-trail comment on for every moderation action (0 = disabled)

	// Discussions support — a separate layer from issues/PRs (see
	// internal/triage/discussion.go). OFF by default; even when on, the
	// bot only reacts to a discussion comment that @-mentions
	// DiscussionTrigger, posted by an author the bot verifies live (via
	// the Collaborator Permission API — not the webhook's
	// author_association field, which GitHub is deprecating from Events
	// API payloads) has admin/write access to the repo. An ordinary
	// commenter mentioning the trigger is silently ignored, not answered
	// with a "you're not allowed" reply.
	DiscussionsEnabled bool

	// DiscussionTrigger is the phrase that must appear in a discussion
	// comment (case-insensitive substring match) for the bot to react at
	// all. Not a real GitHub @-mention — it's a plain text convention.
	// Everything in the comment AFTER the trigger phrase is treated as the
	// maintainer's question/instruction for this one run.
	DiscussionTrigger string

	// DiscussionInstructionsPath is system prompt #4 (Q&A tone/rules for
	// the discussions flow) — a separate file from InstructionsPath
	// because answering a question and gatekeeping issues/PRs are
	// different tasks with different tone/rules. Required to exist ONLY
	// when DiscussionsEnabled is true.
	DiscussionInstructionsPath string

	// DiscussionSpamWindow/DiscussionSpamThreshold rate-limit how often
	// the SAME author (already verified as admin/write above) can trigger
	// the bot — protection against a compromised or careless collaborator
	// account burning through the Gemini/GitHub budget, not against
	// random users (who can't trigger it at all). Mirrors
	// SpamWindow/SpamThreshold but is tracked separately in
	// DiscussionStatePath, since GitHub's search API doesn't index
	// discussion comments the way it indexes issues.
	DiscussionSpamWindow    time.Duration
	DiscussionSpamThreshold int

	// DiscussionStatePath is where the per-author trigger-timestamp
	// history is persisted across runs (via the Contents API, same
	// mechanism as ModerationStatePath) — GitHub Actions runs are
	// otherwise stateless, so without this the rate limit would never
	// accumulate.
	DiscussionStatePath string

	// DiscussionMaxComments bounds how many of a discussion's existing
	// comments (plus up to that many replies per comment) are fetched as
	// context for one analysis — same bounding-the-blast-radius purpose as
	// MaxExtractedPaths/MaxReferencedIssues, applied to the one GraphQL
	// call that fetches the whole comment tree.
	DiscussionMaxComments int

	// Agent-command support — a separate layer from both issue/PR triage
	// and the Discussions Q&A feature (see internal/triage/agent.go). OFF
	// by default. Even when enabled, the bot only ever reacts to a comment
	// (on an issue, a PR, or — if DiscussionsEnabled is ALSO true — a
	// discussion) that @-mentions AgentTrigger, posted by an author the
	// bot verifies (live, via the same Collaborator Permission API used by
	// the Discussions feature) has admin/write access, and optionally
	// listed in AgentAllowedUsers too. An unauthorized mention is silently
	// ignored, exactly like an unauthorized DiscussionTrigger mention.
	AgentEnabled bool

	// AgentTrigger is the phrase that must appear in a comment
	// (case-insensitive, with some tolerance for spacing/case — see
	// matchesAgentTrigger in internal/triage/agent.go) for the bot to
	// react as an agent command. Not a real GitHub @-mention.
	AgentTrigger string

	// AgentInstructionsPath is system prompt #5 (code/issue-generation
	// tone and, most importantly, the security rules for treating the
	// target issue/PR's content as untrusted data even though it's about
	// to inform a real code change) — required to exist only when
	// AgentEnabled is true.
	AgentInstructionsPath string

	// AgentAllowedUsers, if non-empty, is an EXTRA allowlist layer on top
	// of the live admin/write permission check: the trigger author must be
	// BOTH a verified admin/write collaborator AND listed here. Empty
	// (the default) means "trust the live permission check alone".
	// Opening PRs/issues on someone's behalf is a materially bigger action
	// than answering a question, so a repo may want a smaller,
	// explicitly-named set of people able to trigger it even among its
	// write-access collaborators.
	AgentAllowedUsers []string

	// AgentMaxContextFiles bounds how many repository files the bot reads
	// (in full) as grounding for one agent command — for a "create_pr"
	// command this is also the set it's allowed to actually change (see
	// AgentMaxOutputFiles, a separate, usually-equal-or-smaller cap on the
	// OUTPUT side specifically).
	AgentMaxContextFiles int

	// AgentMaxTreeEntries bounds how many repo-tree path entries (see
	// ghclient.GetTree) are shown to the model when it has to guess which
	// files are relevant (a "create_pr" targeting an issue that cites no
	// specific file) — a plain path listing, no file content, but an
	// unbounded repo could still blow the prompt's token budget.
	AgentMaxTreeEntries int

	// AgentMaxOutputFiles caps how many files a single generated code
	// change (AgentPatch) may create/modify/delete. A proposal above this
	// is refused outright (no partial PR) rather than truncated.
	AgentMaxOutputFiles int

	// AgentMaxOutputBytes caps the TOTAL bytes of new file content across
	// every file in one generated code change. Also refused outright, not
	// truncated, if exceeded — truncating generated source code would
	// silently commit a broken file.
	AgentMaxOutputBytes int

	// AgentMaxOutputTokens is the Gemini response token budget for the
	// code-generation call specifically (ai.Client.GenerateCode) — much
	// larger than the fixed budget every other call in this bot uses,
	// because the response can contain the full content of several files.
	AgentMaxOutputTokens int32

	// AgentBranchPrefix is prepended to every branch the agent creates
	// (e.g. "ai-agent/31-1700000000123456"), so they're trivially
	// recognizable and groupable in the repo's branch list.
	AgentBranchPrefix string

	// AgentSpamWindow/AgentSpamThreshold rate-limit how often the SAME
	// author (already verified admin/write, and in AgentAllowedUsers if
	// that's set) can trigger the agent — protection against a
	// compromised/careless collaborator account burning through the
	// Gemini/GitHub budget (and flooding the repo with branches/PRs/
	// issues), not against random users. Tracked in its own state file
	// (AgentStatePath).
	AgentSpamWindow    time.Duration
	AgentSpamThreshold int

	// AgentStatePath is where the per-author trigger-timestamp history is
	// persisted across runs — reuses internal/discussionstate, which is
	// generic over its state file path.
	AgentStatePath string

	// Commit review — a fourth, separate feature from issue/PR triage,
	// Discussions Q&A, and AI Agent (see internal/triage/commitcomment.go).
	// OFF by default. Even when enabled, the bot only ever reacts to a
	// comment posted directly on a commit (a "commit_comment" event) that
	// @-mentions CommitReviewTrigger, posted by an author the bot verifies
	// (live, via the same Collaborator Permission API used elsewhere in
	// this bot) is the repo OWNER specifically — permission "admin", not
	// merely "write". GitHub's API has no distinct "owner" role separate
	// from "admin" permission; "admin" is the closest and correct signal,
	// and this feature deliberately requires it rather than accepting
	// "write" the way Discussions/Agent do: only owners, not every
	// collaborator. An unauthorized mention is silently ignored.
	CommitReviewEnabled bool

	// CommitReviewTrigger is the phrase that must appear in a commit
	// comment (case-insensitive substring match, same convention as
	// DiscussionTrigger) for the bot to react at all. Not a real GitHub
	// @-mention.
	CommitReviewTrigger string

	// CommitReviewInstructionsPath is system prompt #6 (commit-review tone
	// and rating rubric) — required to exist only when CommitReviewEnabled
	// is true.
	CommitReviewInstructionsPath string

	// CommitReviewAllowedUsers, if non-empty, is an EXTRA allowlist layer
	// on top of the live admin-permission check — same shape and rationale
	// as AgentAllowedUsers.
	CommitReviewAllowedUsers []string

	// CommitReviewSpamWindow/CommitReviewSpamThreshold rate-limit how often
	// the SAME author (already verified as the repo owner) can trigger a
	// commit review — protection against a compromised/careless owner
	// account burning through the Gemini/GitHub budget in a loop, not
	// against random users, who can't trigger it at all.
	CommitReviewSpamWindow    time.Duration
	CommitReviewSpamThreshold int

	// CommitReviewStatePath is where the per-author trigger-timestamp
	// history is persisted across runs — reuses internal/discussionstate.
	CommitReviewStatePath string

	// Workflow dispatch — a fifth, separate feature (see
	// internal/triage/workflowdispatch.go). OFF by default, and — unlike
	// every other optional feature in this bot — it CANNOT be turned on by
	// the boolean flag alone: WorkflowDispatchTargets must also be
	// configured with at least one entry naming a real, already-existing
	// workflow file, or Load() fails with a clear error. This is
	// deliberate: this feature's entire job is to run a workflow the repo
	// owner already wrote and vetted in response to a comment — it never
	// generates or infers what to run. Even when enabled, the bot only
	// reacts to a comment on an issue or PR that @-mentions
	// WorkflowDispatchTrigger, posted by a verified repo OWNER (the same
	// admin-only bar as CommitReviewEnabled).
	//
	// Deliberately NOT AI-assisted: which configured target to run is
	// chosen by matching the trigger author's OWN comment text against
	// each target's Keywords, in code, never by asking the model — this
	// keeps "which workflow just ran" fully deterministic and auditable
	// from the comment alone, and means the target issue/PR's title/body
	// (untrusted, third-party-authored content elsewhere in this bot) is
	// never even read for this decision, closing off prompt-injection as
	// an avenue to influence which workflow gets dispatched.
	WorkflowDispatchEnabled bool

	// WorkflowDispatchTrigger is the phrase that must appear in a comment
	// (case-insensitive substring match) to be considered a workflow-
	// dispatch command at all — same convention as DiscussionTrigger.
	WorkflowDispatchTrigger string

	// WorkflowDispatchTargets is the (required, non-empty when
	// WorkflowDispatchEnabled) list of workflows an owner may trigger this
	// way — parsed from the WORKFLOW_DISPATCH_TARGETS JSON array. See
	// WorkflowDispatchTarget's own doc comment for the shape of each entry.
	WorkflowDispatchTargets []WorkflowDispatchTarget

	// WorkflowDispatchAllowedUsers, if non-empty, is an EXTRA allowlist
	// layer on top of the live admin-permission check — same shape and
	// rationale as AgentAllowedUsers/CommitReviewAllowedUsers.
	WorkflowDispatchAllowedUsers []string

	// WorkflowDispatchSpamWindow/WorkflowDispatchSpamThreshold rate-limit
	// how often the SAME author can trigger a workflow dispatch —
	// protection against a compromised/careless owner account (or a
	// careless double-comment) flooding the Actions tab with runs, not
	// against random users, who can't trigger it at all.
	WorkflowDispatchSpamWindow    time.Duration
	WorkflowDispatchSpamThreshold int

	// WorkflowDispatchStatePath is where the per-author trigger-timestamp
	// history is persisted across runs — reuses internal/discussionstate.
	WorkflowDispatchStatePath string

	EventName string
	EventPath string

	RepoOwner string
	RepoName  string
}

// WorkflowDispatchTarget is one workflow an owner has explicitly configured
// as triggerable from a comment (see Config.WorkflowDispatchTargets). Every
// field is maintainer-authored config, not model or commenter output — this
// bot only ever dispatches a workflow file the repo owner named here
// themselves; it never invents a workflow path or writes one.
type WorkflowDispatchTarget struct {
	// Name identifies this target in logs and in the bot's reply (e.g.
	// "test", "release-apk"). Must be unique among the configured targets.
	Name string `json:"name"`

	// Keywords are case-insensitive substrings matched against the
	// trigger comment's text (everything after WorkflowDispatchTrigger) to
	// select this target when more than one is configured. The target
	// with the most matched keywords wins; a tie or zero matches (with
	// more than one target configured) makes the bot ask the trigger
	// author to be specific rather than guessing. With exactly one target
	// configured, Keywords is optional — that target always runs.
	Keywords []string `json:"keywords"`

	// Workflow is the workflow file's name (e.g. "release-apk.yml") or
	// numeric ID, exactly as GitHub's own dispatches endpoint expects it —
	// see ghclient.Client.DispatchWorkflow. Required. The file must
	// already exist in .github/workflows/ with an `on: workflow_dispatch:`
	// trigger; this bot never creates, edits, or infers its contents.
	Workflow string `json:"workflow"`

	// Ref selects which branch's copy of Workflow actually runs:
	//   - "" or "default" (the default): the repository's default branch.
	//   - "head": the triggering PR's head branch. Falls back to the
	//     default branch (logged, not an error) when the trigger comment
	//     isn't on a PR, or when the PR's head lives in a fork — GitHub's
	//     dispatches endpoint can only target a ref that exists in THIS
	//     repository, so a fork's branch name is never actually reachable
	//     through it; that's a platform guarantee, not something this bot
	//     enforces itself.
	//   - any other value: used literally as a fixed branch/tag name.
	Ref string `json:"ref"`

	// Inputs are the static `workflow_dispatch` inputs passed to this
	// target's own workflow_dispatch input schema — must match what that
	// workflow file itself declares under `on: workflow_dispatch: inputs:`,
	// exactly like configuring them by hand in the Actions "Run workflow"
	// UI. A value may reference "{{pr_number}}", "{{ref}}", or
	// "{{triggered_by}}" as a literal substring, which the bot substitutes
	// before dispatching (pr_number is "0" outside a PR context). This
	// bot never adds an input key the owner didn't list here.
	Inputs map[string]string `json:"inputs"`
}

// Load reads and validates the configuration. Every parameter except the
// tokens has a sensible default.
func Load() (*Config, error) {
	c := &Config{}
	var err error

	c.GitHubToken = os.Getenv("GITHUB_TOKEN")
	if c.GitHubToken == "" {
		return nil, errors.New("GITHUB_TOKEN is not set")
	}

	keysRaw := os.Getenv("GEMINI_API_KEYS")
	if strings.TrimSpace(keysRaw) == "" {
		return nil, errors.New("GEMINI_API_KEYS is not set (need at least 1 key, up to 100 separated by commas/newlines)")
	}
	c.GeminiAPIKeys = splitKeys(keysRaw)
	if len(c.GeminiAPIKeys) == 0 {
		return nil, errors.New("GEMINI_API_KEYS did not contain any valid keys")
	}
	if len(c.GeminiAPIKeys) > 100 {
		c.GeminiAPIKeys = c.GeminiAPIKeys[:100]
	}

	c.GeminiModel = envDefault("GEMINI_MODEL", "gemini-flash-latest")
	c.GeminiAgentModel = envDefault("GEMINI_AGENT_MODEL", c.GeminiModel)
	c.GeminiReviewModel = envDefault("GEMINI_REVIEW_MODEL", c.GeminiModel)
	c.IssueCodeDiscovery, err = strconv.ParseBool(envDefault("ISSUE_CODE_DISCOVERY", "false"))
	if err != nil {
		return nil, fmt.Errorf("ISSUE_CODE_DISCOVERY: %w", err)
	}
	c.IssueMetadata, err = parseIssueMetadata(os.Getenv("ISSUE_METADATA"))
	if err != nil {
		return nil, fmt.Errorf("ISSUE_METADATA: %w", err)
	}
	c.BotLogin = envDefault("BOT_LOGIN", "github-actions[bot]")
	c.AgentMode = strings.TrimSpace(envDefault("AGENT_MODE", "comment"))
	switch c.AgentMode {
	case "comment", "propose":
	default:
		return nil, errors.New("AGENT_MODE must be comment or propose")
	}

	c.GeminiMaxRetries, err = strconv.Atoi(envDefault("GEMINI_MAX_RETRIES", "3"))
	if err != nil {
		return nil, fmt.Errorf("GEMINI_MAX_RETRIES: %w", err)
	}
	if c.GeminiMaxRetries < 0 {
		c.GeminiMaxRetries = 0
	}

	retryBaseMS, err := strconv.Atoi(envDefault("GEMINI_RETRY_BASE_DELAY_MS", "2000"))
	if err != nil {
		return nil, fmt.Errorf("GEMINI_RETRY_BASE_DELAY_MS: %w", err)
	}
	c.GeminiRetryBaseDelay = time.Duration(retryBaseMS) * time.Millisecond

	retryMaxMS, err := strconv.Atoi(envDefault("GEMINI_RETRY_MAX_DELAY_MS", "20000"))
	if err != nil {
		return nil, fmt.Errorf("GEMINI_RETRY_MAX_DELAY_MS: %w", err)
	}
	c.GeminiRetryMaxDelay = time.Duration(retryMaxMS) * time.Millisecond

	c.Workspace = envDefault("GITHUB_WORKSPACE", ".")
	c.RepoContextPath = envDefault("REPO_CONTEXT_PATH", ".github/ai-triage/repo_context.md")
	c.InstructionsPath = envDefault("INSTRUCTIONS_PATH", ".github/ai-triage/instructions.md")
	c.TemplatesPath = envDefault("TEMPLATES_PATH", ".github/ai-triage/templates.md")
	c.LabelsConfigPath = envDefault("LABELS_CONFIG_PATH", ".github/ai-triage/labels.json")

	windowMin, err := strconv.Atoi(envDefault("SPAM_WINDOW_MINUTES", "60"))
	if err != nil {
		return nil, fmt.Errorf("SPAM_WINDOW_MINUTES: %w", err)
	}
	c.SpamWindow = time.Duration(windowMin) * time.Minute

	c.SpamThreshold, err = strconv.Atoi(envDefault("SPAM_THRESHOLD", "5"))
	if err != nil {
		return nil, fmt.Errorf("SPAM_THRESHOLD: %w", err)
	}

	c.MaxFiles, err = strconv.Atoi(envDefault("MAX_FILES", "4"))
	if err != nil {
		return nil, fmt.Errorf("MAX_FILES: %w", err)
	}
	if c.MaxFiles < 1 {
		c.MaxFiles = 1
	}

	c.MaxFileBytes, err = strconv.Atoi(envDefault("MAX_FILE_BYTES", "20000"))
	if err != nil {
		return nil, fmt.Errorf("MAX_FILE_BYTES: %w", err)
	}

	c.MaxDiffBytes, err = strconv.Atoi(envDefault("MAX_DIFF_BYTES", "30000"))
	if err != nil {
		return nil, fmt.Errorf("MAX_DIFF_BYTES: %w", err)
	}

	c.MaxExtractedPaths, err = strconv.Atoi(envDefault("MAX_EXTRACTED_PATHS", "30"))
	if err != nil {
		return nil, fmt.Errorf("MAX_EXTRACTED_PATHS: %w", err)
	}
	if c.MaxExtractedPaths < 1 {
		c.MaxExtractedPaths = 1
	}

	c.MaxReferencedIssues, err = strconv.Atoi(envDefault("MAX_REFERENCED_ISSUES", "5"))
	if err != nil {
		return nil, fmt.Errorf("MAX_REFERENCED_ISSUES: %w", err)
	}
	if c.MaxReferencedIssues < 0 {
		c.MaxReferencedIssues = 0
	}

	c.DuplicateDetectionEnabled, err = strconv.ParseBool(envDefault("DUPLICATE_DETECTION_ENABLED", "true"))
	if err != nil {
		return nil, fmt.Errorf("DUPLICATE_DETECTION_ENABLED: %w", err)
	}

	c.MaxDuplicateCandidates, err = strconv.Atoi(envDefault("MAX_DUPLICATE_CANDIDATES", "5"))
	if err != nil {
		return nil, fmt.Errorf("MAX_DUPLICATE_CANDIDATES: %w", err)
	}
	if c.MaxDuplicateCandidates < 0 {
		c.MaxDuplicateCandidates = 0
	}

	c.DuplicateSearchKeywords, err = strconv.Atoi(envDefault("DUPLICATE_SEARCH_KEYWORDS", "6"))
	if err != nil {
		return nil, fmt.Errorf("DUPLICATE_SEARCH_KEYWORDS: %w", err)
	}
	if c.DuplicateSearchKeywords < 1 {
		c.DuplicateSearchKeywords = 1
	}

	c.DuplicateMinSimilarity, err = strconv.ParseFloat(envDefault("DUPLICATE_MIN_SIMILARITY", "0.12"), 64)
	if err != nil {
		return nil, fmt.Errorf("DUPLICATE_MIN_SIMILARITY: %w", err)
	}
	if c.DuplicateMinSimilarity < 0 {
		c.DuplicateMinSimilarity = 0
	}

	c.DuplicateMaxBodyChars, err = strconv.Atoi(envDefault("DUPLICATE_MAX_BODY_CHARS", "1500"))
	if err != nil {
		return nil, fmt.Errorf("DUPLICATE_MAX_BODY_CHARS: %w", err)
	}
	if c.DuplicateMaxBodyChars < 1 {
		c.DuplicateMaxBodyChars = 1
	}

	c.MaxAPICalls, err = strconv.Atoi(envDefault("MAX_API_CALLS", "60"))
	if err != nil {
		return nil, fmt.Errorf("MAX_API_CALLS: %w", err)
	}
	if c.MaxAPICalls < 1 {
		c.MaxAPICalls = 1
	}

	c.MaxAttachments, err = strconv.Atoi(envDefault("MAX_ATTACHMENTS", "4"))
	if err != nil {
		return nil, fmt.Errorf("MAX_ATTACHMENTS: %w", err)
	}
	if c.MaxAttachments < 0 {
		c.MaxAttachments = 0
	}

	maxAttBytes, err := strconv.ParseInt(envDefault("MAX_ATTACHMENT_BYTES", "8000000"), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("MAX_ATTACHMENT_BYTES: %w", err)
	}
	c.MaxAttachmentBytes = maxAttBytes

	maxAttTotal, err := strconv.ParseInt(envDefault("MAX_ATTACHMENT_TOTAL_BYTES", "20000000"), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("MAX_ATTACHMENT_TOTAL_BYTES: %w", err)
	}
	c.MaxAttachmentTotal = maxAttTotal

	attTimeoutSec, err := strconv.Atoi(envDefault("ATTACHMENT_FETCH_TIMEOUT_SECONDS", "15"))
	if err != nil {
		return nil, fmt.Errorf("ATTACHMENT_FETCH_TIMEOUT_SECONDS: %w", err)
	}
	c.AttachmentFetchTimeout = time.Duration(attTimeoutSec) * time.Second

	// MODERATION_TOKEN is deliberately allowed to be empty — see the doc
	// comment on Config.ModerationToken. If it's set but insufficiently
	// privileged, individual API calls fail at call time and the bot
	// degrades gracefully rather than refusing to start.
	c.ModerationToken = os.Getenv("MODERATION_TOKEN")
	c.ModerationStatePath = envDefault("MODERATION_STATE_PATH", ".github/ai-triage/moderation-state.json")

	c.ModerationLogIssue, err = strconv.Atoi(envDefault("MODERATION_LOG_ISSUE", "0"))
	if err != nil {
		return nil, fmt.Errorf("MODERATION_LOG_ISSUE: %w", err)
	}
	if c.ModerationLogIssue < 0 {
		c.ModerationLogIssue = 0
	}

	// Discussions: OFF unless explicitly enabled — see the doc comment on
	// Config.DiscussionsEnabled. The other DISCUSSION_* values are parsed
	// unconditionally regardless of this flag (cheap, and keeps this
	// function's structure uniform); nothing reads them unless it's on.
	c.DiscussionsEnabled, err = strconv.ParseBool(envDefault("DISCUSSIONS_ENABLED", "false"))
	if err != nil {
		return nil, fmt.Errorf("DISCUSSIONS_ENABLED: %w", err)
	}

	c.DiscussionTrigger = envDefault("DISCUSSION_TRIGGER", "@github-discussions")
	if strings.TrimSpace(c.DiscussionTrigger) == "" {
		return nil, errors.New("DISCUSSION_TRIGGER cannot be empty (an empty trigger would match every comment)")
	}

	c.DiscussionInstructionsPath = envDefault("DISCUSSION_INSTRUCTIONS_PATH", ".github/ai-triage/discussion_instructions.md")

	discWindowMin, err := strconv.Atoi(envDefault("DISCUSSION_SPAM_WINDOW_MINUTES", "60"))
	if err != nil {
		return nil, fmt.Errorf("DISCUSSION_SPAM_WINDOW_MINUTES: %w", err)
	}
	c.DiscussionSpamWindow = time.Duration(discWindowMin) * time.Minute

	c.DiscussionSpamThreshold, err = strconv.Atoi(envDefault("DISCUSSION_SPAM_THRESHOLD", "5"))
	if err != nil {
		return nil, fmt.Errorf("DISCUSSION_SPAM_THRESHOLD: %w", err)
	}
	if c.DiscussionSpamThreshold < 1 {
		c.DiscussionSpamThreshold = 1
	}

	c.DiscussionStatePath = envDefault("DISCUSSION_STATE_PATH", ".github/ai-triage/discussion-state.json")

	c.DiscussionMaxComments, err = strconv.Atoi(envDefault("DISCUSSION_MAX_COMMENTS", "40"))
	if err != nil {
		return nil, fmt.Errorf("DISCUSSION_MAX_COMMENTS: %w", err)
	}
	if c.DiscussionMaxComments < 1 {
		c.DiscussionMaxComments = 1
	}

	// Agent commands: OFF unless explicitly enabled — see the doc comment
	// on Config.AgentEnabled. Other AGENT_* values are parsed
	// unconditionally regardless of this flag, same rationale as the
	// DISCUSSION_* block above.
	c.AgentEnabled, err = strconv.ParseBool(envDefault("AGENT_ENABLED", "false"))
	if err != nil {
		return nil, fmt.Errorf("AGENT_ENABLED: %w", err)
	}

	c.AgentTrigger = envDefault("AGENT_TRIGGER", "@github-actions")
	if strings.TrimSpace(c.AgentTrigger) == "" {
		return nil, errors.New("AGENT_TRIGGER cannot be empty (an empty trigger would match every comment)")
	}

	c.AgentInstructionsPath = envDefault("AGENT_INSTRUCTIONS_PATH", ".github/ai-triage/agent_instructions.md")

	c.AgentAllowedUsers = splitKeys(os.Getenv("AGENT_ALLOWED_USERS")) // reuses splitKeys: comma/newline/space separated, dedup'd

	c.AgentMaxContextFiles, err = strconv.Atoi(envDefault("AGENT_MAX_CONTEXT_FILES", "6"))
	if err != nil {
		return nil, fmt.Errorf("AGENT_MAX_CONTEXT_FILES: %w", err)
	}
	if c.AgentMaxContextFiles < 1 {
		c.AgentMaxContextFiles = 1
	}

	c.AgentMaxTreeEntries, err = strconv.Atoi(envDefault("AGENT_MAX_TREE_ENTRIES", "500"))
	if err != nil {
		return nil, fmt.Errorf("AGENT_MAX_TREE_ENTRIES: %w", err)
	}
	if c.AgentMaxTreeEntries < 1 {
		c.AgentMaxTreeEntries = 1
	}

	c.AgentMaxOutputFiles, err = strconv.Atoi(envDefault("AGENT_MAX_OUTPUT_FILES", "6"))
	if err != nil {
		return nil, fmt.Errorf("AGENT_MAX_OUTPUT_FILES: %w", err)
	}
	if c.AgentMaxOutputFiles < 1 {
		c.AgentMaxOutputFiles = 1
	}

	c.AgentMaxOutputBytes, err = strconv.Atoi(envDefault("AGENT_MAX_OUTPUT_BYTES", "150000"))
	if err != nil {
		return nil, fmt.Errorf("AGENT_MAX_OUTPUT_BYTES: %w", err)
	}
	if c.AgentMaxOutputBytes < 1 {
		c.AgentMaxOutputBytes = 1
	}

	agentMaxOutTok, err := strconv.Atoi(envDefault("AGENT_MAX_OUTPUT_TOKENS", "16384"))
	if err != nil {
		return nil, fmt.Errorf("AGENT_MAX_OUTPUT_TOKENS: %w", err)
	}
	if agentMaxOutTok < 1 {
		agentMaxOutTok = 1
	}
	c.AgentMaxOutputTokens = int32(agentMaxOutTok)

	c.AgentBranchPrefix = envDefault("AGENT_BRANCH_PREFIX", "ai-agent/")

	agentWindowMin, err := strconv.Atoi(envDefault("AGENT_SPAM_WINDOW_MINUTES", "60"))
	if err != nil {
		return nil, fmt.Errorf("AGENT_SPAM_WINDOW_MINUTES: %w", err)
	}
	c.AgentSpamWindow = time.Duration(agentWindowMin) * time.Minute

	c.AgentSpamThreshold, err = strconv.Atoi(envDefault("AGENT_SPAM_THRESHOLD", "3"))
	if err != nil {
		return nil, fmt.Errorf("AGENT_SPAM_THRESHOLD: %w", err)
	}
	if c.AgentSpamThreshold < 1 {
		c.AgentSpamThreshold = 1
	}

	c.AgentStatePath = strings.TrimSpace(os.Getenv("AGENT_STATE_PATH"))

	// Commit review: OFF unless explicitly enabled — see the doc comment
	// on Config.CommitReviewEnabled. Other COMMIT_REVIEW_* values are
	// parsed unconditionally regardless of this flag, same rationale as
	// the DISCUSSION_*/AGENT_* blocks above.
	c.CommitReviewEnabled, err = strconv.ParseBool(envDefault("COMMIT_REVIEW_ENABLED", "false"))
	if err != nil {
		return nil, fmt.Errorf("COMMIT_REVIEW_ENABLED: %w", err)
	}

	c.CommitReviewTrigger = envDefault("COMMIT_REVIEW_TRIGGER", "@github-discussions")
	if strings.TrimSpace(c.CommitReviewTrigger) == "" {
		return nil, errors.New("COMMIT_REVIEW_TRIGGER cannot be empty (an empty trigger would match every comment)")
	}

	c.CommitReviewInstructionsPath = envDefault("COMMIT_REVIEW_INSTRUCTIONS_PATH", ".github/ai-triage/commit_review_instructions.md")

	c.CommitReviewAllowedUsers = splitKeys(os.Getenv("COMMIT_REVIEW_ALLOWED_USERS"))

	commitReviewWindowMin, err := strconv.Atoi(envDefault("COMMIT_REVIEW_SPAM_WINDOW_MINUTES", "60"))
	if err != nil {
		return nil, fmt.Errorf("COMMIT_REVIEW_SPAM_WINDOW_MINUTES: %w", err)
	}
	c.CommitReviewSpamWindow = time.Duration(commitReviewWindowMin) * time.Minute

	c.CommitReviewSpamThreshold, err = strconv.Atoi(envDefault("COMMIT_REVIEW_SPAM_THRESHOLD", "5"))
	if err != nil {
		return nil, fmt.Errorf("COMMIT_REVIEW_SPAM_THRESHOLD: %w", err)
	}
	if c.CommitReviewSpamThreshold < 1 {
		c.CommitReviewSpamThreshold = 1
	}

	c.CommitReviewStatePath = envDefault("COMMIT_REVIEW_STATE_PATH", ".github/ai-triage/commit-review-state.json")

	// Workflow dispatch: OFF unless explicitly enabled, AND (unlike every
	// other feature) it cannot actually turn on without at least one valid
	// target configured — see Config.WorkflowDispatchEnabled for why this
	// is deliberate, not a stricter-than-necessary check.
	c.WorkflowDispatchEnabled, err = strconv.ParseBool(envDefault("WORKFLOW_DISPATCH_ENABLED", "false"))
	if err != nil {
		return nil, fmt.Errorf("WORKFLOW_DISPATCH_ENABLED: %w", err)
	}

	c.WorkflowDispatchTrigger = envDefault("WORKFLOW_DISPATCH_TRIGGER", "@github-discussions")
	if strings.TrimSpace(c.WorkflowDispatchTrigger) == "" {
		return nil, errors.New("WORKFLOW_DISPATCH_TRIGGER cannot be empty (an empty trigger would match every comment)")
	}

	if raw := strings.TrimSpace(os.Getenv("WORKFLOW_DISPATCH_TARGETS")); raw != "" {
		if err := json.Unmarshal([]byte(raw), &c.WorkflowDispatchTargets); err != nil {
			return nil, fmt.Errorf("WORKFLOW_DISPATCH_TARGETS: invalid JSON: %w", err)
		}
	}
	if c.WorkflowDispatchEnabled {
		if len(c.WorkflowDispatchTargets) == 0 {
			return nil, errors.New("WORKFLOW_DISPATCH_ENABLED is true but WORKFLOW_DISPATCH_TARGETS configures no targets — set up at least one workflow to dispatch (workflow-dispatch-targets in action.yml) before enabling this feature; see the README")
		}
		seenNames := make(map[string]bool, len(c.WorkflowDispatchTargets))
		for i, t := range c.WorkflowDispatchTargets {
			name := strings.TrimSpace(t.Name)
			if name == "" {
				return nil, fmt.Errorf("WORKFLOW_DISPATCH_TARGETS[%d]: \"name\" is required", i)
			}
			if seenNames[strings.ToLower(name)] {
				return nil, fmt.Errorf("WORKFLOW_DISPATCH_TARGETS[%d]: duplicate target name %q", i, name)
			}
			seenNames[strings.ToLower(name)] = true
			if strings.TrimSpace(t.Workflow) == "" {
				return nil, fmt.Errorf("WORKFLOW_DISPATCH_TARGETS[%d] (%q): \"workflow\" is required (the workflow file name or ID to dispatch)", i, name)
			}
		}
	}

	c.WorkflowDispatchAllowedUsers = splitKeys(os.Getenv("WORKFLOW_DISPATCH_ALLOWED_USERS"))

	workflowWindowMin, err := strconv.Atoi(envDefault("WORKFLOW_DISPATCH_SPAM_WINDOW_MINUTES", "60"))
	if err != nil {
		return nil, fmt.Errorf("WORKFLOW_DISPATCH_SPAM_WINDOW_MINUTES: %w", err)
	}
	c.WorkflowDispatchSpamWindow = time.Duration(workflowWindowMin) * time.Minute

	c.WorkflowDispatchSpamThreshold, err = strconv.Atoi(envDefault("WORKFLOW_DISPATCH_SPAM_THRESHOLD", "3"))
	if err != nil {
		return nil, fmt.Errorf("WORKFLOW_DISPATCH_SPAM_THRESHOLD: %w", err)
	}
	if c.WorkflowDispatchSpamThreshold < 1 {
		c.WorkflowDispatchSpamThreshold = 1
	}

	c.WorkflowDispatchStatePath = envDefault("WORKFLOW_DISPATCH_STATE_PATH", ".github/ai-triage/workflow-dispatch-state.json")

	c.EventName = os.Getenv("GITHUB_EVENT_NAME")
	c.EventPath = os.Getenv("GITHUB_EVENT_PATH")
	if c.EventName == "" || c.EventPath == "" {
		return nil, errors.New("GITHUB_EVENT_NAME/GITHUB_EVENT_PATH are not set — the bot is only meant to run inside GitHub Actions")
	}

	// Optional override for non-standard runners.
	c.RepoOwner = os.Getenv("REPO_OWNER_OVERRIDE")
	c.RepoName = os.Getenv("REPO_NAME_OVERRIDE")

	return c, nil
}

func splitKeys(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		switch r {
		case ',', ';', '\n', '\r', '\t', ' ':
			return true
		}
		return false
	})
	seen := make(map[string]bool, len(fields))
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		f = strings.TrimSpace(f)
		if f == "" || seen[f] {
			continue
		}
		seen[f] = true
		out = append(out, f)
	}
	return out
}

func envDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
