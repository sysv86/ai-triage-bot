package ghclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
)

// TreeChange is a validated edit to one regular file in a Git tree.
type TreeChange struct {
	Path    string
	Mode    string
	Content string
	Delete  bool
}

// CreateCodeCommit builds a detached, single-parent commit. The caller
// publishes it only by creating a new branch at the returned SHA.
func (c *Client) CreateCodeCommit(ctx context.Context, owner, repo, parent, message string, changes []TreeChange) (string, error) {
	if parent == "" || len(changes) == 0 {
		return "", errors.New("a base commit and at least one change are required")
	}
	prefix := fmt.Sprintf("/repos/%s/%s/git", owner, repo)
	var base struct {
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if err := c.do(ctx, http.MethodGet, prefix+"/commits/"+parent, nil, &base); err != nil {
		return "", err
	}
	if base.Tree.SHA == "" {
		return "", errors.New("base commit has no tree SHA")
	}

	tree := make([]map[string]any, 0, len(changes))
	for _, change := range changes {
		entry := map[string]any{"path": change.Path, "mode": change.Mode, "type": "blob"}
		if change.Delete {
			entry["sha"] = nil
		} else {
			entry["content"] = change.Content
		}
		tree = append(tree, entry)
	}
	var createdTree struct{ SHA string }
	if err := c.do(ctx, http.MethodPost, prefix+"/trees", map[string]any{"base_tree": base.Tree.SHA, "tree": tree}, &createdTree); err != nil {
		return "", err
	}
	if createdTree.SHA == "" || createdTree.SHA == base.Tree.SHA {
		return "", errors.New("proposal has no changed tree")
	}
	var commit struct{ SHA string }
	if err := c.do(ctx, http.MethodPost, prefix+"/commits", map[string]any{
		"message": message,
		"tree":    createdTree.SHA,
		"parents": []string{parent},
	}, &commit); err != nil {
		return "", err
	}
	if commit.SHA == "" {
		return "", errors.New("missing proposal commit SHA")
	}
	return commit.SHA, nil
}
