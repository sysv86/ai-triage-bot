package ghclient

import (
	"context"
	"fmt"
	"net/http"
)

// Issue holds only the fields the bot actually needs.
type Issue struct {
	Number int        `json:"number"`
	NodeID string     `json:"node_id"` // needed by DeleteIssue (GraphQL uses node IDs, not numbers)
	Title  string     `json:"title"`
	Body   string     `json:"body"`
	State  string     `json:"state"`
	Type   *IssueType `json:"type"`
	User   struct {
		Login string `json:"login"`
	} `json:"user"`
	// PullRequest is non-nil when this "issue" is actually a pull request —
	// GitHub's REST API serves PRs from /issues/{number} too. Only used to
	// label a cross-reference as "Issue" vs "PR" in the prompt.
	PullRequest *struct{} `json:"pull_request,omitempty"`
}

// Comment is an issue/PR comment (GitHub uses one shared endpoint for both).
type Comment struct {
	ID   int64  `json:"id"`
	Body string `json:"body"`
	User struct {
		Login string `json:"login"`
	} `json:"user"`
}

// GetIssue returns the current issue state — the webhook payload alone
// isn't trusted since it can be a second or two stale.
func (c *Client) GetIssue(ctx context.Context, owner, repo string, number int) (*Issue, error) {
	var issue Issue
	err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/issues/%d", owner, repo, number), nil, &issue)
	if err != nil {
		return nil, err
	}
	return &issue, nil
}

// createdIssue is the subset of the "create an issue" response the caller needs.
type createdIssue struct {
	Number  int    `json:"number"`
	HTMLURL string `json:"html_url"`
}

// CreateIssue opens a new issue. Used exclusively by the agent-command
// feature (internal/triage/agent.go) to file a new issue "related to" a
// target an authorized maintainer pointed the bot at — every other write
// path in this bot only labels/comments/closes/locks issues that already
// exist.
func (c *Client) CreateIssue(ctx context.Context, owner, repo, title, body string) (number int, htmlURL string, err error) {
	var issue createdIssue
	if err := c.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/issues", owner, repo),
		map[string]string{"title": title, "body": body}, &issue); err != nil {
		return 0, "", err
	}
	return issue.Number, issue.HTMLURL, nil
}

// CloseIssue closes an issue with the given reason ("not_planned", "completed").
func (c *Client) CloseIssue(ctx context.Context, owner, repo string, number int, stateReason string) error {
	body := map[string]string{"state": "closed", "state_reason": stateReason}
	return c.do(ctx, http.MethodPatch, fmt.Sprintf("/repos/%s/%s/issues/%d", owner, repo, number), body, nil)
}

// MatchIssueComment scans pages until a trusted reply is found or the list ends.
func (c *Client) MatchIssueComment(ctx context.Context, owner, repo string, number int, match func(Comment) bool) (bool, error) {
	for page := 1; ; page++ {
		var comments []Comment
		path := fmt.Sprintf("/repos/%s/%s/issues/%d/comments?per_page=100&page=%d", owner, repo, number, page)
		if err := c.do(ctx, http.MethodGet, path, nil, &comments); err != nil {
			return false, err
		}
		for _, comment := range comments {
			if match(comment) {
				return true, nil
			}
		}
		if len(comments) < 100 {
			return false, nil
		}
	}
}

// CreateComment posts a comment on an issue/PR.
func (c *Client) CreateComment(ctx context.Context, owner, repo string, number int, body string) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/issues/%d/comments", owner, repo, number), map[string]string{"body": body}, nil)
}

// AddLabels adds labels to an issue/PR (GitHub uses the same /issues/{n}/labels endpoint for both).
func (c *Client) AddLabels(ctx context.Context, owner, repo string, number int, labels []string) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/issues/%d/labels", owner, repo, number), map[string][]string{"labels": labels}, nil)
}

// DeleteIssue permanently deletes an issue via the GraphQL API — the REST
// API has no delete endpoint for issues. Requires the CALLER'S TOKEN to
// have ADMIN permission on the repository; GitHub's default Actions
// GITHUB_TOKEN never qualifies, no matter what the workflow's `permissions:`
// block says (that block only affects REST scopes), so the call fails with
// a GraphQL-level "Viewer not authorized to delete" error. Only a PAT
// belonging to an account with admin/owner rights on the repo works (a
// classic PAT with the `repo` scope, or a fine-grained PAT with
// "Administration: write" + "Issues: write"). Treat failure here as
// expected/recoverable, not fatal — see internal/triage/moderation.go for
// the redact+close+lock fallback used when this isn't available.
func (c *Client) DeleteIssue(ctx context.Context, nodeID string) error {
	const mutation = `mutation($id: ID!) { deleteIssue(input: {issueId: $id}) { clientMutationId } }`
	return c.doGraphQL(ctx, mutation, map[string]any{"id": nodeID}, nil)
}

// UpdateIssueContent overwrites an issue's title/body. Used by the
// moderation flow to redact doxxed/abusive content in place when real
// deletion isn't available (see DeleteIssue).
func (c *Client) UpdateIssueContent(ctx context.Context, owner, repo string, number int, title, body string) error {
	return c.do(ctx, http.MethodPatch, fmt.Sprintf("/repos/%s/%s/issues/%d", owner, repo, number),
		map[string]string{"title": title, "body": body}, nil)
}

// LockIssue locks an issue/PR's conversation (GitHub uses one endpoint for
// both) so only collaborators can comment further. An empty reason omits
// the optional `lock_reason` field rather than guessing one of GitHub's
// fixed enum values.
func (c *Client) LockIssue(ctx context.Context, owner, repo string, number int, reason string) error {
	var body any
	if reason != "" {
		body = map[string]string{"lock_reason": reason}
	}
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/repos/%s/%s/issues/%d/lock", owner, repo, number), body, nil)
}
