package ghclient

import (
	"context"
	"fmt"
	"net/http"
)

// DispatchWorkflow triggers a `workflow_dispatch` run of an existing
// workflow file (workflowFile is the file's name, e.g. "release-apk.yml",
// or its numeric ID — GitHub accepts either at this endpoint) on ref (a
// branch or tag name). inputs are passed through as-is; they must match
// whatever `on: workflow_dispatch: inputs:` the target workflow file
// itself declares — GitHub's API validates them (a 422 means the inputs
// don't match that schema).
//
// Requires the `actions: write` permission for GITHUB_TOKEN (or the
// "Actions" repository permission (write) for a fine-grained PAT) —
// neither `contents: write` nor `issues: write` covers this endpoint.
// This bot only ever dispatches config owned by the repo owner
// (WorkflowDispatchTarget in internal/config), never anything a comment
// author wrote.
//
// GitHub's dispatches endpoint can only target a ref that exists in THIS
// repository — it has no way to reach a branch that lives only in a fork —
// so dispatching against a fork PR's head branch fails with a 404 rather
// than ever running anything against fork-controlled code with this repo's
// secrets. The endpoint replies with an empty 204, so no run ID is
// returned; callers link to the workflow's Actions page instead.
func (c *Client) DispatchWorkflow(ctx context.Context, owner, repo, workflowFile, ref string, inputs map[string]string) error {
	body := map[string]any{"ref": ref}
	if len(inputs) > 0 {
		body["inputs"] = inputs
	}
	return c.do(ctx, http.MethodPost,
		fmt.Sprintf("/repos/%s/%s/actions/workflows/%s/dispatches", owner, repo, workflowFile),
		body, nil)
}
