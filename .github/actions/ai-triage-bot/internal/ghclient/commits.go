package ghclient

import (
	"context"
	"fmt"
	"net/http"
)

// CommitIdentity is the author/committer name+email from a git commit
// object — not the same as GitHubUser below: git metadata is written by
// whatever local git client/CI produced the commit and can say anything,
// unlike GitHubLogin, which GitHub resolves itself from the email/token
// when it can.
type CommitIdentity struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// GitHubUser is the part GitHub resolves itself (can be null if the
// commit's email isn't linked to any account).
type GitHubUser struct {
	Login string `json:"login"`
	Type  string `json:"type"`
}

// PullCommit is one commit from /pulls/{n}/commits — we only care about the
// author/committer git metadata for the anti-fraud heuristic (Laplace factor).
type PullCommit struct {
	SHA    string `json:"sha"`
	Commit struct {
		Author    CommitIdentity `json:"author"`
		Committer CommitIdentity `json:"committer"`
	} `json:"commit"`
	Author    *GitHubUser `json:"author"`    // resolved GitHub account of the commit author (may be nil)
	Committer *GitHubUser `json:"committer"` // resolved GitHub account of the committer (may be nil)
}

// ListPullCommits returns the git metadata of a PR's commits (up to 250 —
// enough for the heuristic; a PR with more commits than that will already
// get "needs-work" for other reasons before any anti-fraud check matters).
func (c *Client) ListPullCommits(ctx context.Context, owner, repo string, number int) ([]PullCommit, error) {
	var commits []PullCommit
	err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/pulls/%d/commits?per_page=250", owner, repo, number), nil, &commits)
	if err != nil {
		return nil, err
	}
	return commits, nil
}

// CommitStats is the added/removed/total line-count summary from
// GET /repos/{owner}/{repo}/commits/{sha}.
type CommitStats struct {
	Additions int `json:"additions"`
	Deletions int `json:"deletions"`
	Total     int `json:"total"`
}

// CommitFile is one file touched by a single commit — same shape as
// PullFile (ghclient/pulls.go), GitHub reuses the field names across both
// endpoints.
type CommitFile struct {
	Filename  string `json:"filename"`
	Status    string `json:"status"` // added, modified, removed, renamed
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Changes   int    `json:"changes"`
}

// Commit is a single commit's metadata, from
// GET /repos/{owner}/{repo}/commits/{sha} — used by the commit-review
// feature (internal/triage/commitcomment.go). Deliberately does NOT decode
// the per-file `patch` field GitHub also returns here: GetCommitDiff below
// fetches the unified diff directly, so this type only carries the
// message/author/stats/file-list side of the response.
type Commit struct {
	SHA    string `json:"sha"`
	Commit struct {
		Message string `json:"message"`
	} `json:"commit"`
	// Author is the resolved GitHub account of the commit's author (may be
	// nil — see GitHubUser's doc comment above for why).
	Author *GitHubUser  `json:"author"`
	Stats  CommitStats  `json:"stats"`
	Files  []CommitFile `json:"files"`
}

// GetCommit returns one commit's message, resolved author, line-count
// stats, and changed-file list. Always fetched fresh, never trusted from
// the commit_comment webhook payload — same "re-fetch, don't trust the
// webhook for content" rule as GetIssue/GetPullRequest.
func (c *Client) GetCommit(ctx context.Context, owner, repo, sha string) (*Commit, error) {
	var commit Commit
	err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/commits/%s", owner, repo, sha), nil, &commit)
	if err != nil {
		return nil, err
	}
	return &commit, nil
}

// GetCommitDiff returns one commit's unified diff in one request — the
// commit-review feature's analog of GetPullDiff (ghclient/pulls.go), same
// endpoint shape, same Accept-header trick.
func (c *Client) GetCommitDiff(ctx context.Context, owner, repo, sha string) (string, error) {
	return c.fetchRaw(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/commits/%s", owner, repo, sha), "application/vnd.github.v3.diff")
}
