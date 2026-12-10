package ghclient

import (
	"context"
	"fmt"
	"net/http"
)

// Repository is the subset of GET /repos/{owner}/{repo} the bot needs.
type Repository struct {
	DefaultBranch string `json:"default_branch"`
}

// GetRepository returns the repo's metadata — used by the agent-command
// feature (internal/triage/agent.go) to find the default branch, which is
// ALWAYS the branch a new agent branch is created from, regardless of
// whether the command's target is an issue or a PR. Never the head of an
// existing PR or a fork's unreviewed commit history.
func (c *Client) GetRepository(ctx context.Context, owner, repo string) (*Repository, error) {
	var r Repository
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s", owner, repo), nil, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// gitRef is the Git Data API's response shape for a single ref.
type gitRef struct {
	Object struct {
		SHA string `json:"sha"`
	} `json:"object"`
}

// GetRef returns the commit SHA a branch currently points at (branch name
// only, e.g. "main" — NOT "refs/heads/main", the API path adds that
// prefix). Used to find the base commit for a new agent branch.
func (c *Client) GetRef(ctx context.Context, owner, repo, branch string) (sha string, err error) {
	var ref gitRef
	// escapePathSegments (contents.go), not url.PathEscape: a branch name
	// CAN legitimately contain "/" (e.g. "release/1.0"), which is part of
	// this URL's own path structure, not a value to percent-encode whole.
	err = c.do(ctx, http.MethodGet,
		fmt.Sprintf("/repos/%s/%s/git/ref/heads/%s", owner, repo, escapePathSegments(branch)), nil, &ref)
	if err != nil {
		return "", err
	}
	return ref.Object.SHA, nil
}

// CreateRef creates a new branch (branch name only, e.g. "ai-agent/31-abc")
// pointing at sha. Used exclusively by the agent-command feature to give
// each generated code change its own branch off the base commit fetched
// via GetRef — never onto an existing branch.
func (c *Client) CreateRef(ctx context.Context, owner, repo, branch, sha string) error {
	body := map[string]string{
		"ref": "refs/heads/" + branch,
		"sha": sha,
	}
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/git/refs", owner, repo), body, nil)
}

// TreeEntry is one entry from the Git Trees API.
type TreeEntry struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	Type string `json:"type"` // "blob" (file), "tree" (directory), "commit" (submodule)
	Size int    `json:"size"` // only present for "blob" entries
}

// getTreeResponse is the Git Trees API's response shape.
type getTreeResponse struct {
	Tree      []TreeEntry `json:"tree"`
	Truncated bool        `json:"truncated"` // true if GitHub itself cut the listing short (very large repo)
}

// GetTree lists every file path in the repo at ref (a branch name or
// commit SHA), recursively, in one call. Used ONLY as a fallback by the
// agent-command feature (internal/triage/agent.go) when a "fix this
// issue" command's target doesn't cite any specific file path — the bot
// then shows the AI this path list (names only, no content) and asks it
// which files it actually needs to read. truncated=true means GitHub's own
// response was cut short (an unusually large repo); callers should treat
// the listing as incomplete, not as proof a path doesn't exist.
func (c *Client) GetTree(ctx context.Context, owner, repo, ref string) (entries []TreeEntry, truncated bool, err error) {
	var resp getTreeResponse
	err = c.do(ctx, http.MethodGet,
		fmt.Sprintf("/repos/%s/%s/git/trees/%s?recursive=1", owner, repo, escapePathSegments(ref)), nil, &resp)
	if err != nil {
		return nil, false, err
	}
	return resp.Tree, resp.Truncated, nil
}
