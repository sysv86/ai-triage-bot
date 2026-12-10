package triage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aitriage/internal/ai"
	"aitriage/internal/config"
	"aitriage/internal/ghclient"
	"aitriage/internal/githubevent"
	"aitriage/internal/model"
)

type webhookFixture struct {
	t       *testing.T
	routes  map[string]string
	calls   map[string]int
	bodies  map[string]string
	verdict string
	prompts []string
}

func installWebhookFixture(t *testing.T, verdict string) *webhookFixture {
	t.Helper()
	f := &webhookFixture{t: t, routes: map[string]string{}, calls: map[string]int{}, bodies: map[string]string{}, verdict: verdict}
	previous := http.DefaultTransport
	http.DefaultTransport = testTransport(f.respond)
	t.Cleanup(func() { http.DefaultTransport = previous })
	return f
}

func (f *webhookFixture) respond(req *http.Request) (*http.Response, error) {
	var body string
	if req.Body != nil {
		data, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		body = string(data)
	}
	status, payload := http.StatusOK, ""
	switch req.URL.Host {
	case "generativelanguage.googleapis.com":
		f.prompts = append(f.prompts, body)
		text, _ := json.Marshal(f.verdict)
		payload = fmt.Sprintf(`{"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":%s}]}}]}`, text)
	case "api.github.com":
		key := req.Method + " " + strings.TrimPrefix(req.URL.Path, "/repos/owner/repo")
		if key == "POST /graphql" {
			var query struct{ Query string }
			if err := json.Unmarshal([]byte(body), &query); err != nil {
				return nil, err
			}
			switch {
			case strings.Contains(query.Query, "addDiscussionComment"):
				key += " reply"
			case strings.Contains(query.Query, "node(id:"):
				key += " anchor"
			case strings.Contains(query.Query, "discussion(number:"):
				key += " discussion"
			}
		}
		f.calls[key]++
		f.bodies[key] = body
		var found bool
		payload, found = f.routes[key]
		if !found {
			f.t.Errorf("unexpected request %s", key)
			status, payload = http.StatusBadRequest, "{}"
		} else if payload == "404" {
			status, payload = http.StatusNotFound, "{}"
		} else if payload == "500" {
			status, payload = http.StatusInternalServerError, "{}"
		}
	default:
		f.t.Errorf("unexpected host %s", req.URL.Host)
		status, payload = http.StatusBadRequest, "{}"
	}
	return &http.Response{
		StatusCode: status, Body: io.NopCloser(strings.NewReader(payload)), Request: req,
		Header: http.Header{"Content-Type": {"application/json"}},
	}, nil
}

func webhookConfig(t *testing.T) *config.Config {
	t.Helper()
	// Use the committed prompts and labels so accidental config drift breaks the scenario.
	workspace, err := filepath.Abs("../../../../..")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITHUB_WORKSPACE", workspace)
	t.Setenv("GITHUB_TOKEN", "test-token")
	t.Setenv("GEMINI_API_KEYS", "test-key")
	t.Setenv("GITHUB_EVENT_NAME", "issues")
	t.Setenv("GITHUB_EVENT_PATH", "/tmp/event.json")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.RepoOwner, cfg.RepoName = "owner", "repo"
	cfg.DuplicateDetectionEnabled = false
	cfg.MaxReferencedIssues = 0
	return cfg
}

func TestIssueAndPullRequestTriage(t *testing.T) {
	for _, mode := range []string{"issue", "pull request", "moderation"} {
		t.Run(mode, func(t *testing.T) {
			cfg := webhookConfig(t)
			f := installWebhookFixture(t, `{"verdict":"valid","label":"unrecognized-fixture-label","comment":"Review complete."}`)
			f.routes["GET /issues/7/comments"] = "[]"
			f.routes["GET /users/author"] = `{"login":"author","created_at":"2020-01-01T00:00:00Z","type":"User"}`
			f.routes["GET /search/issues"] = `{"total_count":1,"items":[]}`
			f.routes["GET /labels/needs-triage"] = "{}"
			f.routes["POST /issues/7/labels"] = "[]"
			f.routes["POST /issues/7/comments"] = "{}"
			f.routes["GET /pulls/7/commits"] = "[]"
			f.routes["GET /issues/7"] = `{"number":7,"title":"Config","body":"Check ` + "`src/config.go`" + `","user":{"login":"author"}}`
			f.routes["GET /pulls/7"] = `{"number":7,"title":"Config","head":{"sha":"head-sha"},"user":{"login":"author"}}`
			f.routes["GET /pulls/7/files"] = `[{"filename":"src/config.go","status":"modified"}]`
			f.routes["GET /contents/src/config.go"] = `{"type":"file","encoding":"base64","content":"cGFja2FnZSBleGFtcGxlCg=="}`
			previous := http.DefaultTransport
			http.DefaultTransport = testTransport(func(req *http.Request) (*http.Response, error) {
				if req.Header.Get("Accept") == "application/vnd.github.v3.diff" {
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("diff --git a/src/config.go b/src/config.go"))}, nil
				}
				return previous.RoundTrip(req)
			})
			gh := ghclient.New("test", 60)
			client := ai.New(cfg.GeminiAPIKeys, cfg.GeminiModel)
			event := &githubevent.Event{Action: "opened"}
			author := githubevent.Actor{Login: "author", Type: "User"}
			var err error
			if mode == "pull request" {
				event.PullRequest = &githubevent.PullRequestPayload{Number: 7, User: author}
				err = HandlePullRequest(context.Background(), cfg, gh, nil, client, event)
			} else {
				event.Issue = &githubevent.IssuePayload{Number: 7, User: author}
				if mode == "moderation" {
					f.verdict = `{"verdict":"trash","comment":"Flagged.","moderation":{"violation":true,"kind":"abuse"}}`
					f.routes["GET /contents/"+cfg.ModerationStatePath] = "404"
					f.routes["PUT /contents/"+cfg.ModerationStatePath] = "{}"
					f.routes["PATCH /issues/7"] = "{}"
					f.routes["GET /labels/moderation-removed"] = "{}"
					f.routes["PUT /issues/7/lock"] = "{}"
				}
				err = HandleIssue(context.Background(), cfg, gh, nil, client, event)
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(f.prompts) != 1 || !strings.Contains(f.prompts[0], "package example") {
				t.Fatal("model did not receive repository code")
			}
			if mode == "moderation" {
				if f.calls["PATCH /issues/7"] != 2 || f.calls["PUT /issues/7/lock"] != 1 || f.calls["POST /issues/7/comments"] != 0 {
					t.Fatalf("unexpected quarantine requests: %v", f.calls)
				}
			} else if f.calls["POST /issues/7/comments"] != 1 || !strings.Contains(f.bodies["POST /issues/7/labels"], "needs-triage") {
				t.Fatalf("triage did not label and comment: %v", f.calls)
			}
		})
	}
}

func TestDuplicateCloseFailureLeavesRunRetryable(t *testing.T) {
	for _, check := range []struct {
		resource string
		close    func(context.Context, *ghclient.Client, *prompts, string, string, int, int, string) error
	}{
		{"issues", closeIssueAsDuplicate}, {"pulls", closePRAsDuplicate},
	} {
		t.Run(check.resource, func(t *testing.T) {
			cfg := webhookConfig(t)
			p, err := loadPrompts(cfg)
			if err != nil {
				t.Fatal(err)
			}
			f := installWebhookFixture(t, "")
			f.routes["GET /labels/duplicate"] = "{}"
			f.routes["POST /issues/7/labels"] = "[]"
			f.routes["POST /issues/7/comments"] = "{}"
			closePath := "PATCH /" + check.resource + "/7"
			f.routes[closePath] = "500"
			gh := ghclient.New("test", 60)
			if err := check.close(context.Background(), gh, p, "owner", "repo", 7, 4, "Same bug."); err == nil || f.calls["POST /issues/7/comments"] != 0 {
				t.Fatalf("failed close must not leave a completion marker: err=%v, requests=%v", err, f.calls)
			}
			f.routes[closePath] = "{}"
			if err := check.close(context.Background(), gh, p, "owner", "repo", 7, 4, "Same bug."); err != nil || f.calls["POST /issues/7/comments"] != 1 {
				t.Fatalf("retry did not finish: err=%v, requests=%v", err, f.calls)
			}
		})
	}
}

func TestDiscussionReplyOutsidePromptWindow(t *testing.T) {
	cfg := webhookConfig(t)
	cfg.DiscussionsEnabled = true
	f := installWebhookFixture(t, `{"answer":"The configured value is read at startup.","confidence":"confirmed"}`)
	f.routes["GET /collaborators/maintainer/permission"] = `{"permission":"write"}`
	f.routes["POST /graphql discussion"] = `{"data":{"repository":{"discussion":{"id":"discussion","number":7,"title":"Config","comments":{"nodes":[]}}}}}`
	f.routes["POST /graphql anchor"] = `{"data":{"node":{"id":"new-reply","discussion":{"id":"discussion"},"replyTo":{"id":"top-level"}}}}`
	f.routes["GET /contents/"+cfg.DiscussionStatePath] = "404"
	f.routes["PUT /contents/"+cfg.DiscussionStatePath] = "{}"
	f.routes["POST /graphql reply"] = `{"data":{"addDiscussionComment":{"comment":{"id":"answer","url":"https://github.com/owner/repo/discussions/7"}}}}`
	client := ai.New(cfg.GeminiAPIKeys, cfg.GeminiModel)
	event := &githubevent.Event{Action: "created", Discussion: &githubevent.DiscussionPayload{Number: 7},
		Comment: &githubevent.CommentPayload{NodeID: "new-reply", User: githubevent.Actor{Login: "maintainer"}, Body: "@github-discussions, When is config read?"}}
	if err := HandleDiscussionComment(context.Background(), cfg, ghclient.New("test", 30), nil, client, client, event); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.bodies["POST /graphql reply"], `"replyToId":"top-level"`) || len(f.prompts) != 1 {
		t.Fatalf("discussion reply did not use the parent: %v", f.calls)
	}
}

func TestManualCommitReview(t *testing.T) {
	cfg := webhookConfig(t)
	cfg.CommitReviewEnabled = true
	const sha = "0123456789012345678901234567890123456789"
	f := installWebhookFixture(t, `{"score":9,"summary":"Reviewed the config change.","strengths":"Small change.","concerns":"None."}`)
	f.routes["GET /collaborators/maintainer/permission"] = `{"permission":"admin"}`
	f.routes["GET /commits/"+sha+"/comments"] = "[]"
	f.routes["GET /contents/"+cfg.CommitReviewStatePath] = "404"
	f.routes["PUT /contents/"+cfg.CommitReviewStatePath] = "{}"
	f.routes["GET /commits/"+sha] = `{"commit":{"message":"Fix reading config"},"stats":{"additions":2}}`
	f.routes["POST /commits/"+sha+"/comments"] = `{"html_url":"https://github.com/owner/repo"}`
	event := &githubevent.Event{Sender: githubevent.Actor{Login: "maintainer"}}
	event.Inputs.CommitSHA, event.Inputs.Question = sha, "Focus on compatibility."
	if err := HandleCommitReviewDispatch(context.Background(), cfg, ghclient.New("test", 30), ai.New(cfg.GeminiAPIKeys, cfg.GeminiModel), event, "123"); err != nil {
		t.Fatal(err)
	}
	if len(f.prompts) != 1 || !strings.Contains(f.prompts[0], "Focus on compatibility.") ||
		!strings.Contains(f.bodies["POST /commits/"+sha+"/comments"], "commit-review-processed:run-123") {
		t.Fatalf("manual review did not use the input and post a marked reply: %v", f.calls)
	}
}

func TestWorkflowDispatchWithoutGemini(t *testing.T) {
	cfg := webhookConfig(t)
	t.Setenv("GITHUB_EVENT_NAME", "issue_comment")
	t.Setenv("GEMINI_API_KEYS", "")
	t.Setenv("WORKFLOW_DISPATCH_ENABLED", "true")
	t.Setenv("WORKFLOW_DISPATCH_TARGETS", `[{"name":"verify","keywords":["check"],"workflow":"verify.yml","ref":"main","inputs":{"issue":"{{pr_number}}"}},{"name":"build","keywords":["compile"],"workflow":"build.yml","ref":"main"}]`)
	loaded, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	loaded.RepoOwner, loaded.RepoName = cfg.RepoOwner, cfg.RepoName
	loaded.WorkflowDispatchSpamWindow = time.Hour
	f := installWebhookFixture(t, "")
	f.routes["GET /collaborators/maintainer/permission"] = `{"permission":"admin"}`
	f.routes["GET /issues/7/comments"] = "[]"
	f.routes["GET /contents/"+loaded.WorkflowDispatchStatePath] = "404"
	f.routes["PUT /contents/"+loaded.WorkflowDispatchStatePath] = "{}"
	f.routes["POST /actions/workflows/verify.yml/dispatches"] = "{}"
	f.routes["POST /issues/7/comments"] = "{}"
	event := &githubevent.Event{Action: "created", Issue: &githubevent.IssuePayload{Number: 7},
		Comment: &githubevent.CommentPayload{ID: 123, User: githubevent.Actor{Login: "maintainer"}, Body: "@github-discussions, verify"}}
	if err := HandleIssueComment(context.Background(), loaded, ghclient.New("test", 30), nil, ai.New(nil, loaded.GeminiModel), event); err != nil {
		t.Fatal(err)
	}
	dispatch := f.bodies["POST /actions/workflows/verify.yml/dispatches"]
	if !strings.Contains(dispatch, `"ref":"main"`) || !strings.Contains(dispatch, `"issue":"7"`) || len(f.prompts) != 0 {
		t.Fatalf("unexpected workflow dispatch request %q", dispatch)
	}
}

func TestSpamBurstContinuesAfterCloseFailure(t *testing.T) {
	cfg := webhookConfig(t)
	cfg.SpamThreshold = 1
	f := installWebhookFixture(t, "")
	f.routes["GET /search/issues"] = `{"total_count":2,"items":[{"number":7,"state":"open"},{"number":8,"state":"open"}]}`
	f.routes["GET /labels/spam"] = "{}"
	for _, number := range []int{7, 8} {
		f.routes[fmt.Sprintf("GET /issues/%d/comments", number)] = "[]"
		f.routes[fmt.Sprintf("POST /issues/%d/labels", number)] = "[]"
	}
	f.routes["PATCH /issues/7"] = "500"
	f.routes["PATCH /issues/8"] = "{}"
	f.routes["POST /issues/8/comments"] = "{}"
	event := &githubevent.Event{Action: "opened", Issue: &githubevent.IssuePayload{Number: 7, User: githubevent.Actor{Login: "author"}}}
	err := HandleIssue(context.Background(), cfg, ghclient.New("test", 30), nil, ai.New(nil, cfg.GeminiModel), event)
	if err == nil || !strings.Contains(err.Error(), "closing spam issue #7") {
		t.Fatalf("expected the failed close to surface: %v", err)
	}
	if f.calls["POST /issues/7/comments"] != 0 || f.calls["POST /issues/8/comments"] != 1 || len(f.prompts) != 0 {
		t.Fatalf("unexpected spam actions: %v", f.calls)
	}
}

func TestModerationReplayCountsOnce(t *testing.T) {
	cfg := webhookConfig(t)
	f := installWebhookFixture(t, "")
	statePath := "/contents/" + cfg.ModerationStatePath
	f.routes["GET "+statePath] = "404"
	f.routes["PUT "+statePath] = "{}"
	f.routes["PATCH /issues/7"] = "{}"
	f.routes["GET /labels/moderation-removed"] = "{}"
	f.routes["POST /issues/7/labels"] = "[]"
	f.routes["PUT /issues/7/lock"] = "{}"
	cfg.ModerationLogIssue = 12
	f.routes["POST /issues/12/comments"] = "{}"
	flag := &model.ModerationFlag{Violation: true, Kind: "abuse", Reason: "private-text-test-fixture"}
	gh := ghclient.New("test", 60)
	moderate := func() {
		t.Helper()
		if err := handleModerationViolation(context.Background(), cfg, gh, nil, "owner", "repo", 7, "author", "node", false, flag); err != nil {
			t.Fatal(err)
		}
	}
	moderate()
	var update struct{ Content string }
	if err := json.Unmarshal([]byte(f.bodies["PUT "+statePath]), &update); err != nil {
		t.Fatal(err)
	}
	content, err := base64.StdEncoding.DecodeString(update.Content)
	if err != nil {
		t.Fatal(err)
	}
	f.routes["GET "+statePath] = fmt.Sprintf(`{"content":%q,"encoding":"base64","type":"file","sha":"saved-state"}`, update.Content)
	moderate()
	if f.calls["PUT "+statePath] != 1 {
		t.Fatalf("replayed offense wrote state again: %v", f.calls)
	}
	if strings.Contains(string(content), flag.Reason) || strings.Contains(f.bodies["POST /issues/12/comments"], flag.Reason) {
		t.Fatal("moderation republished the private reason")
	}
}

func TestWorkflowDispatchHeadRequiresLocalPullRequest(t *testing.T) {
	f := installWebhookFixture(t, "")
	target := config.WorkflowDispatchTarget{Name: "verify", Ref: "head"}
	ctx := context.Background()
	gh := ghclient.New("test", 10)
	issue := &githubevent.IssuePayload{Number: 7}
	if _, err := resolveWorkflowDispatchRef(ctx, gh, "owner", "repo", issue, target); err == nil {
		t.Fatal("an issue does not have a PR head")
	}
	issue.PullRequest = &struct{}{}
	f.routes["GET /pulls/7"] = `{"head":{"ref":"feature","repo":{"full_name":"fork/repo"}}}`
	if _, err := resolveWorkflowDispatchRef(ctx, gh, "owner", "repo", issue, target); err == nil {
		t.Fatal("a fork branch cannot be dispatched")
	}
	f.routes["GET /pulls/7"] = `{"head":{"ref":"feature","repo":{"full_name":"owner/repo"}}}`
	if ref, err := resolveWorkflowDispatchRef(ctx, gh, "owner", "repo", issue, target); err != nil || ref != "feature" {
		t.Fatalf("same-repository PR returned %q, %v", ref, err)
	}
}
