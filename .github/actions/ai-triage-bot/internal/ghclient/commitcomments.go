package ghclient

import (
	"context"
	"fmt"
	"net/http"
)

// CommitComment is a comment posted directly on a commit (as opposed to
// Comment, which covers issue/PR comments) — used by the commit-review
// feature (internal/triage/commitcomment.go) for its idempotency check.
type CommitComment struct {
	ID   int64  `json:"id"`
	Body string `json:"body"`
	User struct {
		Login string `json:"login"`
	} `json:"user"`
}

// ListCommitComments returns every comment on one commit. GitHub's commit
// comments have no `in_reply_to`/threading concept in the REST API (unlike
// pull-request review comments) — this bot's own reply is just another
// entry in the same flat list; the idempotency marker embedded in the body
// ties a reply back to its trigger.
func (c *Client) ListCommitComments(ctx context.Context, owner, repo, sha string) ([]CommitComment, error) {
	var comments []CommitComment
	err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/commits/%s/comments?per_page=100", owner, repo, sha), nil, &comments)
	if err != nil {
		return nil, err
	}
	return comments, nil
}

// createdCommitComment is the subset of the "create a commit comment"
// response the caller needs.
type createdCommitComment struct {
	HTMLURL string `json:"html_url"`
}

// CreateCommitComment posts body as a new, top-level comment on the commit
// identified by sha (no path/position/line — this bot always comments on
// the commit as a whole, never anchored to one line of the diff) and
// returns the new comment's URL for logging.
func (c *Client) CreateCommitComment(ctx context.Context, owner, repo, sha, body string) (url string, err error) {
	var created createdCommitComment
	if err := c.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/commits/%s/comments", owner, repo, sha),
		map[string]string{"body": body}, &created); err != nil {
		return "", err
	}
	return created.HTMLURL, nil
}
