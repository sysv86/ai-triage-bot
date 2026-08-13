package githubevent

import (
	"os"
	"path/filepath"
	"testing"
)

func writeEvent(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "event.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write event file: %v", err)
	}
	return path
}

func TestLoadIssueCommentOnPullRequest(t *testing.T) {
	path := writeEvent(t, `{
		"action": "created",
		"issue": {"number": 7, "title": "t", "body": "b", "user": {"login": "alice", "type": "User"}, "pull_request": {}},
		"comment": {"id": 1, "node_id": "C1", "body": "@github-actions make a PR", "user": {"login": "alice"}},
		"repository": {"name": "repo", "owner": {"login": "owner"}}
	}`)
	e, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if e.Issue == nil || e.Issue.PullRequest == nil {
		t.Error("issue_comment on a PR must surface pull_request as non-nil")
	}
	if e.Comment == nil || e.Comment.Body == "" {
		t.Error("comment payload must be parsed")
	}
	if e.Repository.Owner.Login != "owner" || e.Repository.Name != "repo" {
		t.Errorf("repository not parsed: %+v", e.Repository)
	}
}

func TestLoadDiscussionComment(t *testing.T) {
	path := writeEvent(t, `{
		"action": "created",
		"discussion": {"number": 3, "node_id": "D3", "title": "t", "body": "b", "user": {"login": "alice"}},
		"comment": {"id": 5, "node_id": "C5", "body": "@github-discussions hi", "user": {"login": "bob"}, "parent_id": null},
		"repository": {"name": "repo", "owner": {"login": "owner"}}
	}`)
	e, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if e.Discussion == nil || e.Discussion.NodeID != "D3" {
		t.Errorf("discussion not parsed: %+v", e.Discussion)
	}
	if e.Comment == nil || e.Comment.ParentID != nil {
		t.Errorf("comment with null parent_id must parse as nil pointer: %+v", e.Comment)
	}
}

func TestLoadCommitComment(t *testing.T) {
	path := writeEvent(t, `{
		"action": "created",
		"comment": {"id": 9, "body": "@github-discussions rate this", "user": {"login": "owner"}, "commit_id": "abc123"},
		"repository": {"name": "repo", "owner": {"login": "owner"}}
	}`)
	e, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if e.Comment.CommitID != "abc123" {
		t.Errorf("commit_id not parsed: %+v", e.Comment)
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "nope.json")); err == nil {
		t.Error("missing file must return an error")
	}
}

func TestLoadInvalidJSON(t *testing.T) {
	path := writeEvent(t, `{not json`)
	if _, err := Load(path); err == nil {
		t.Error("invalid JSON must return an error")
	}
}
