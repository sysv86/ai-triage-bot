package ghclient

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// contentFile is the Contents API response for a single file.
type contentFile struct {
	Path     string `json:"path"`
	SHA      string `json:"sha"`
	Size     int    `json:"size"`
	Content  string `json:"content"`
	Encoding string `json:"encoding"`
	Type     string `json:"type"` // "file", "dir", "symlink", ...
}

func (c *Client) getContentFile(ctx context.Context, owner, repo, path, ref string) (*contentFile, error) {
	q := ""
	if ref != "" {
		q = "?ref=" + url.QueryEscape(ref)
	}
	var cf contentFile
	err := c.do(ctx, http.MethodGet,
		fmt.Sprintf("/repos/%s/%s/contents/%s%s", owner, repo, escapePathSegments(path), q), nil, &cf)
	if err != nil {
		return nil, err
	}
	return &cf, nil
}

// GetFileContent reads a single repository file at the given ref (empty ref
// means the default branch).
func (c *Client) GetFileContent(ctx context.Context, owner, repo, path, ref string) (string, error) {
	cf, err := c.getContentFile(ctx, owner, repo, path, ref)
	if err != nil {
		return "", err
	}
	if cf.Type != "file" {
		return "", fmt.Errorf("%s is not a regular file (type=%s)", path, cf.Type)
	}
	if cf.Encoding != "base64" {
		return "", fmt.Errorf("unsupported encoding %q for %s", cf.Encoding, path)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(cf.Content, "\n", ""))
	if err != nil {
		return "", fmt.Errorf("decode base64 content of %s: %w", path, err)
	}
	return string(raw), nil
}

// GetFileContentWithSHA is like GetFileContent, but also returns the
// blob's current SHA in the same API call — PutFileContent needs that SHA
// as a concurrency check when overwriting an existing file. found=false
// (err=nil) means the file doesn't exist yet — normal, expected for
// callers (e.g. the moderation state file on its first write), not an
// error.
func (c *Client) GetFileContentWithSHA(ctx context.Context, owner, repo, path, ref string) (content, sha string, found bool, err error) {
	cf, err := c.getContentFile(ctx, owner, repo, path, ref)
	if err != nil {
		if strings.Contains(err.Error(), "HTTP 404") {
			return "", "", false, nil
		}
		return "", "", false, err
	}
	if cf.Type != "file" {
		return "", "", false, fmt.Errorf("%s is not a regular file (type=%s)", path, cf.Type)
	}
	if cf.Encoding != "base64" {
		return "", "", false, fmt.Errorf("unsupported encoding %q for %s", cf.Encoding, path)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(cf.Content, "\n", ""))
	if err != nil {
		return "", "", false, fmt.Errorf("decode base64 content of %s: %w", path, err)
	}
	return string(raw), cf.SHA, true, nil
}

// PutFileContent creates or updates a repository file on the repo's
// DEFAULT branch via the Contents API. sha must be the file's current blob
// SHA (from GetFileContentWithSHA) when overwriting an existing file, and
// empty when creating a new one; GitHub rejects a stale sha with a 409,
// which callers can use to detect a concurrent write from another run.
// Used by internal/moderation and internal/discussionstate/internal/agentstate
// to persist their state. A thin wrapper over PutFileContentOnBranch with
// branch="" (GitHub's own default for "the repository's default branch").
func (c *Client) PutFileContent(ctx context.Context, owner, repo, path, message string, content []byte, sha string) error {
	return c.PutFileContentOnBranch(ctx, owner, repo, path, message, content, sha, "")
}

// PutFileContentOnBranch is PutFileContent with an explicit target branch —
// used by the agent-command feature (internal/triage/agent.go) to commit
// AI-generated file changes onto a fresh branch it creates (via CreateRef)
// rather than the default branch, before opening a PR for human review.
// branch="" behaves exactly like PutFileContent (writes to the default
// branch); this is the ONLY code path in the bot that can target a
// non-default branch, and internal/triage/agent.go never passes the repo's
// OWN default branch here except when persisting agent-state.
func (c *Client) PutFileContentOnBranch(ctx context.Context, owner, repo, path, message string, content []byte, sha, branch string) error {
	body := map[string]any{
		"message": message,
		"content": base64.StdEncoding.EncodeToString(content),
	}
	if sha != "" {
		body["sha"] = sha
	}
	if branch != "" {
		body["branch"] = branch
	}
	return c.do(ctx, http.MethodPut,
		fmt.Sprintf("/repos/%s/%s/contents/%s", owner, repo, escapePathSegments(path)), body, nil)
}

// DeleteFileContent removes a file via the Contents API on the given
// branch (branch="" means the default branch). sha is the file's current
// blob SHA (from GetFileContentWithSHA), required by the API to confirm
// what's being deleted. Used only by the agent-command feature when a
// generated change proposes removing a file it was actually shown.
func (c *Client) DeleteFileContent(ctx context.Context, owner, repo, path, message, sha, branch string) error {
	body := map[string]any{
		"message": message,
		"sha":     sha,
	}
	if branch != "" {
		body["branch"] = branch
	}
	return c.do(ctx, http.MethodDelete,
		fmt.Sprintf("/repos/%s/%s/contents/%s", owner, repo, escapePathSegments(path)), body, nil)
}

func escapePathSegments(p string) string {
	p = strings.TrimPrefix(p, "/")
	parts := strings.Split(p, "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return strings.Join(parts, "/")
}
