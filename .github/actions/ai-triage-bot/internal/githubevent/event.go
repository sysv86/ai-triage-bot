// Package githubevent reads the event JSON payload from GITHUB_EVENT_PATH.
package githubevent

import (
	"encoding/json"
	"fmt"
	"os"
)

// Actor holds minimal author info. GitHub gives us Type for free in the
// webhook (no extra request) and it reliably distinguishes "User" from
// "Bot" — the first, cheapest Laplace-factor signal (see internal/laplace).
type Actor struct {
	Login string `json:"login"`
	ID    int64  `json:"id"`
	Type  string `json:"type"` // "User" | "Bot" | "Organization"
}

// IssuePayload is the "issues"/"issue_comment" events' relevant payload
// fields. PullRequest is non-nil when this "issue" is actually a pull
// request: the "issue_comment" webhook fires for comments on BOTH issues
// and PRs and reuses the same "issue" object for both, like the REST
// /issues/{number} endpoint — internal/triage/issuecomment.go uses this to
// tell them apart without an extra API call.
type IssuePayload struct {
	Number      int       `json:"number"`
	Title       string    `json:"title"`
	Body        string    `json:"body"`
	User        Actor     `json:"user"`
	PullRequest *struct{} `json:"pull_request,omitempty"`
}

// PullRequestPayload is the "pull_request"/"pull_request_target" event's
// relevant payload fields.
type PullRequestPayload struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	User   Actor  `json:"user"`
}

// DiscussionPayload is the "discussion"/"discussion_comment" events' shared
// discussion object. The bot re-fetches the discussion via GraphQL before
// acting on it rather than trusting this payload's title/body (webhook
// payloads can be stale), so NodeID is the only field that ends up
// actually used, and even that only as a fallback for logging.
type DiscussionPayload struct {
	Number int    `json:"number"`
	NodeID string `json:"node_id"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	User   Actor  `json:"user"`
}

// CommentPayload is the "comment" object shared by THREE events:
// "discussion_comment" (Q&A trigger text), "issue_comment" (agent-command/
// workflow-dispatch trigger text — see internal/triage/issuecomment.go and
// workflowdispatch.go), and "commit_comment" (commit-review trigger text —
// see internal/triage/commitcomment.go). All three give the object the
// same core fields the bot uses (id/node_id/body/user); ParentID is only
// populated by discussion_comment and CommitID only by commit_comment,
// absent/zero on the others. Kept as one type so helpers like
// parseDiscussionTrigger work on any of them without caring which event
// produced it.
type CommentPayload struct {
	ID       int64  `json:"id"`
	NodeID   string `json:"node_id"` // GraphQL ID: matched against DiscussionComment.id from the GetDiscussion query
	Body     string `json:"body"`
	User     Actor  `json:"user"`
	ParentID *int64 `json:"parent_id"` // non-nil when this comment is itself a reply to another comment (discussion_comment only)
	CommitID string `json:"commit_id"` // the commented-on commit's SHA (commit_comment only; empty otherwise)
}

// Repository is the repo the event belongs to.
type Repository struct {
	Name  string `json:"name"`
	Owner Actor  `json:"owner"`
}

// Event is the shared payload shape covering every event type the bot
// listens to.
type Event struct {
	Inputs struct {
		CommitSHA string `json:"commit_sha"`
		Question  string `json:"question"`
	} `json:"inputs"`
	Sender      Actor               `json:"sender"`
	Action      string              `json:"action"`
	Issue       *IssuePayload       `json:"issue"`
	PullRequest *PullRequestPayload `json:"pull_request"`
	Discussion  *DiscussionPayload  `json:"discussion"`
	Comment     *CommentPayload     `json:"comment"` // set on "discussion_comment", "issue_comment", AND "commit_comment"
	Repository  Repository          `json:"repository"`
}

// Load reads and parses the event payload at path (usually GITHUB_EVENT_PATH).
func Load(path string) (*Event, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading event payload: %w", err)
	}
	var e Event
	if err := json.Unmarshal(data, &e); err != nil {
		return nil, fmt.Errorf("parsing event payload: %w", err)
	}
	return &e, nil
}
