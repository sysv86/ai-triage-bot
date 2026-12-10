package ghclient

import (
	"context"
	"fmt"
	"net/http"
)

// GitHub has NO REST API for repository Discussions (only the unrelated,
// deprecated "team discussions" feature, a different product). Every
// operation below goes through GraphQL — a platform fact, not a design
// choice: https://docs.github.com/en/graphql/guides/using-the-graphql-api-for-discussions
// documents the mutations; there is no REST equivalent to fall back to.

// DiscussionAuthor is the minimal author info returned inline by the
// GraphQL queries below.
type DiscussionAuthor struct {
	Login string `json:"login"`
}

// DiscussionCommentNode is one comment (or reply) on a discussion.
type DiscussionCommentNode struct {
	ID         string           `json:"id"`         // GraphQL node ID — matches the webhook payload's comment.node_id
	DatabaseID int64            `json:"databaseId"` // REST-style numeric ID — matches the webhook payload's comment.id
	Body       string           `json:"body"`
	Author     DiscussionAuthor `json:"author"`
	IsAnswer   bool             `json:"isAnswer"`
	Replies    struct {
		Nodes []DiscussionCommentNode `json:"nodes"`
	} `json:"replies"`
}

// Discussion is a discussion fetched fresh via GraphQL — see GetDiscussion.
// The webhook payload is never trusted for content (same rule as
// GetIssue/GetPullRequest): only its NodeID is ever reused as a fallback.
type Discussion struct {
	ID       string           `json:"id"` // GraphQL node ID, needed by every mutation below
	Number   int              `json:"number"`
	Title    string           `json:"title"`
	Body     string           `json:"body"`
	URL      string           `json:"url"`
	Locked   bool             `json:"locked"`
	Author   DiscussionAuthor `json:"author"`
	Category struct {
		Name string `json:"name"`
	} `json:"category"`
	Comments struct {
		TotalCount int                     `json:"totalCount"`
		Nodes      []DiscussionCommentNode `json:"nodes"`
	} `json:"comments"`
}

const getDiscussionQuery = `
query($owner: String!, $repo: String!, $number: Int!, $maxComments: Int!, $maxReplies: Int!) {
  repository(owner: $owner, name: $repo) {
    discussion(number: $number) {
      id
      number
      title
      body
      url
      locked
      author { login }
      category { name }
      comments(last: $maxComments) {
        totalCount
        nodes {
          id
          databaseId
          body
          isAnswer
          author { login }
          replies(last: $maxReplies) {
            nodes {
              id
              databaseId
              body
              isAnswer
              author { login }
            }
          }
        }
      }
    }
  }
}`

// GetDiscussion fetches a discussion's current title/body plus up to
// maxComments top-level comments, each with up to maxReplies of its own
// replies. Discussion comments only nest one level deep on GitHub — a
// reply can't itself have replies — so this shape is exhaustive, not an
// approximation. Always re-fetched fresh rather than trusting the webhook
// payload, for the same staleness reason GetIssue/GetPullRequest re-fetch.
func (c *Client) GetDiscussion(ctx context.Context, owner, repo string, number, maxComments, maxReplies int) (*Discussion, error) {
	var resp struct {
		Repository struct {
			Discussion *Discussion `json:"discussion"`
		} `json:"repository"`
	}
	vars := map[string]any{
		"owner": owner, "repo": repo, "number": number,
		"maxComments": maxComments, "maxReplies": maxReplies,
	}
	if err := c.doGraphQL(ctx, getDiscussionQuery, vars, &resp); err != nil {
		return nil, err
	}
	if resp.Repository.Discussion == nil {
		return nil, fmt.Errorf("discussion #%d not found in %s/%s", number, owner, repo)
	}
	return resp.Repository.Discussion, nil
}

// GetDiscussionCommentAnchor resolves comments outside the loaded prompt window.
func (c *Client) GetDiscussionCommentAnchor(ctx context.Context, discussionID, commentID string) (string, error) {
	const query = `query($id: ID!) {
		node(id: $id) {
			... on DiscussionComment { id discussion { id } replyTo { id } }
		}
	}`
	var response struct {
		Node struct {
			ID         string
			Discussion struct{ ID string }
			ReplyTo    *struct{ ID string }
		}
	}
	if err := c.doGraphQL(ctx, query, map[string]any{"id": commentID}, &response); err != nil {
		return "", err
	}
	if response.Node.ID == "" || response.Node.Discussion.ID != discussionID {
		return "", fmt.Errorf("trigger comment %q was not found in discussion %q", commentID, discussionID)
	}
	if response.Node.ReplyTo != nil && response.Node.ReplyTo.ID != "" {
		return response.Node.ReplyTo.ID, nil
	}
	return response.Node.ID, nil
}

const addDiscussionCommentMutation = `
mutation($discussionId: ID!, $body: String!, $replyToId: ID) {
  addDiscussionComment(input: {discussionId: $discussionId, body: $body, replyToId: $replyToId}) {
    comment { id url }
  }
}`

// CreateDiscussionComment posts body as a new comment on the discussion
// identified by discussionID (a GraphQL node ID, from Discussion.ID —
// NOT the REST-style number). If replyToID is non-empty, the comment is
// threaded as a reply to that comment; GitHub only supports one level of
// reply nesting, so replyToID must be a TOP-LEVEL comment's ID, never
// another reply's ID (internal/triage/discussion.go always resolves the
// trigger comment's top-level ancestor before calling this). Returns the
// new comment's URL for logging.
func (c *Client) CreateDiscussionComment(ctx context.Context, discussionID, body, replyToID string) (url string, err error) {
	var resp struct {
		AddDiscussionComment struct {
			Comment struct {
				ID  string `json:"id"`
				URL string `json:"url"`
			} `json:"comment"`
		} `json:"addDiscussionComment"`
	}
	vars := map[string]any{"discussionId": discussionID, "body": body}
	if replyToID != "" {
		vars["replyToId"] = replyToID
	}
	if err := c.doGraphQL(ctx, addDiscussionCommentMutation, vars, &resp); err != nil {
		return "", err
	}
	return resp.AddDiscussionComment.Comment.URL, nil
}

const updateDiscussionMutation = `
mutation($id: ID!, $title: String!, $body: String!) {
  updateDiscussion(input: {discussionId: $id, title: $title, body: $body}) { clientMutationId }
}`

// UpdateDiscussionContent overwrites a discussion's title/body — the
// discussions equivalent of UpdateIssueContent/UpdatePullRequestContent,
// used by the moderation quarantine fallback to redact violating content
// when real deletion isn't available (see DeleteDiscussion).
func (c *Client) UpdateDiscussionContent(ctx context.Context, discussionID, title, body string) error {
	return c.doGraphQL(ctx, updateDiscussionMutation,
		map[string]any{"id": discussionID, "title": title, "body": body}, nil)
}

const closeDiscussionMutation = `
mutation($id: ID!) {
  closeDiscussion(input: {discussionId: $id}) { clientMutationId }
}`

// CloseDiscussion closes a discussion. No reason is passed — GitHub's
// DiscussionCloseReason enum (RESOLVED/OUTDATED/DUPLICATE) has no
// "removed by moderation" value, so this deliberately leaves it unset
// rather than picking a misleading one; the redacted body from
// UpdateDiscussionContent explains the closure to anyone who opens it.
func (c *Client) CloseDiscussion(ctx context.Context, discussionID string) error {
	return c.doGraphQL(ctx, closeDiscussionMutation, map[string]any{"id": discussionID}, nil)
}

const lockLockableMutation = `
mutation($id: ID!) {
  lockLockable(input: {lockableId: $id}) { clientMutationId }
}`

// LockDiscussion locks a discussion's conversation. Discussion implements
// the same Lockable GraphQL interface as Issue/PullRequest, so this is the
// GraphQL equivalent of Client.LockIssue (which is REST-only and doesn't
// cover discussions).
func (c *Client) LockDiscussion(ctx context.Context, discussionID string) error {
	return c.doGraphQL(ctx, lockLockableMutation, map[string]any{"id": discussionID}, nil)
}

const deleteDiscussionMutation = `
mutation($id: ID!) {
  deleteDiscussion(input: {id: $id}) { clientMutationId }
}`

// DeleteDiscussion permanently deletes a discussion — the discussions
// equivalent of DeleteIssue, with the SAME caveat: the CALLER'S TOKEN must
// have ADMIN permission on the repository. The default Actions GITHUB_TOKEN
// never qualifies, regardless of the workflow's `permissions:` block (that
// block grants REST/GraphQL scopes, not repo-admin standing) — only a PAT
// from an admin/owner account works. Treat failure as expected/recoverable —
// see internal/triage/discussion.go for the redact+close+lock fallback.
func (c *Client) DeleteDiscussion(ctx context.Context, discussionID string) error {
	return c.doGraphQL(ctx, deleteDiscussionMutation, map[string]any{"id": discussionID}, nil)
}

// collaboratorPermission is the REST response shape from
// GET /repos/{owner}/{repo}/collaborators/{username}/permission.
type collaboratorPermission struct {
	Permission string `json:"permission"` // "admin" | "write" | "read" | "none"
}

// GetUserPermission returns username's CURRENT permission level on the
// repo ("admin", "write", "read", or "none"), fetched live from the REST
// API rather than trusted from any webhook field. This deliberately does
// NOT use the webhook's author_association — GitHub has announced that
// field is being removed from Events API payloads, and it was never the
// authoritative source. Used to gate who can trigger the bot in a
// discussion: repo owner and any collaborator with "write" or "admin"
// qualify; "read"/"none" do not.
func (c *Client) GetUserPermission(ctx context.Context, owner, repo, username string) (string, error) {
	var perm collaboratorPermission
	err := c.do(ctx, http.MethodGet,
		fmt.Sprintf("/repos/%s/%s/collaborators/%s/permission", owner, repo, username), nil, &perm)
	if err != nil {
		return "", err
	}
	return perm.Permission, nil
}
