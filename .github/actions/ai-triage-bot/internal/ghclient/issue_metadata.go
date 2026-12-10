package ghclient

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
)

type IssueType struct {
	Name string `json:"name"`
}

type IssueFieldValue struct {
	ID    int64           `json:"field_id"`
	Value json.RawMessage `json:"value"`
}

func (c *Client) SetIssueType(ctx context.Context, owner, repo string, number int, name string) error {
	var issue Issue
	if err := c.do(ctx, http.MethodPatch, fmt.Sprintf("/repos/%s/%s/issues/%d", owner, repo, number), map[string]string{"type": name}, &issue); err != nil {
		return err
	}
	if issue.Type == nil || issue.Type.Name != name {
		return fmt.Errorf("GitHub did not apply issue type %q; check its name and token permissions", name)
	}
	return nil
}

// AddMissingIssueFieldValues preserves existing values set by maintainers.
func (c *Client) AddMissingIssueFieldValues(ctx context.Context, owner, repo string, number int, fields []IssueFieldValue) error {
	path := fmt.Sprintf("/repos/%s/%s/issues/%d/issue-field-values", owner, repo, number)
	existing := make(map[int64]bool)
	for page := 1; ; page++ {
		var current []struct {
			ID int64 `json:"issue_field_id"`
		}
		if err := c.do(ctx, http.MethodGet, fmt.Sprintf("%s?per_page=100&page=%d", path, page), nil, &current); err != nil {
			return err
		}
		for _, field := range current {
			existing[field.ID] = true
		}
		if len(current) < 100 {
			break
		}
	}
	var additions []IssueFieldValue
	for _, field := range fields {
		if !existing[field.ID] {
			additions = append(additions, field)
		}
	}
	if len(additions) == 0 {
		return nil
	}
	return c.do(ctx, http.MethodPost, path, map[string]any{"issue_field_values": additions}, nil)
}
