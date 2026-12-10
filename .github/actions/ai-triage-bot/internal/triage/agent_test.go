package triage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aitriage/internal/ai"
	"aitriage/internal/config"
	"aitriage/internal/ghclient"
	"aitriage/internal/githubevent"
	"aitriage/internal/model"
)

type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestAgentWebhook(t *testing.T) {
	for _, tc := range []struct {
		name, mode, command, permission    string
		wantComment, wantBranch, wantIssue bool
	}{
		{"read code", "comment", "@github-actions ask: Explain config loading", "write", true, false, false},
		{"deny mutation in comment mode", "comment", "@github-actions propose: Fix config loading", "write", true, false, false},
		{"deny untrusted author", "propose", "@github-actions propose: Fix config loading", "read", false, false, false},
		{"draft PR", "propose", "@github-actions propose: Fix config loading", "write", true, true, false},
		{"related issue", "propose", "@github-actions issue: Track timeout documentation", "write", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := t.TempDir()
			for _, name := range []string{"context.md", "agent.md"} {
				if err := os.WriteFile(filepath.Join(workspace, name), []byte("Use repository evidence."), 0600); err != nil {
					t.Fatal(err)
				}
			}
			cfg := &config.Config{
				Workspace: workspace, RepoContextPath: "context.md", AgentInstructionsPath: "agent.md",
				RepoOwner: "owner", RepoName: "repo", BotLogin: "github-actions[bot]",
				AgentEnabled: true, AgentMode: tc.mode, AgentTrigger: "@github-actions",
				AgentMaxContextFiles: 4, AgentMaxTreeEntries: 20, MaxFileBytes: 2048,
				AgentMaxOutputFiles: 3, AgentMaxOutputBytes: 4096, AgentMaxOutputTokens: 8192,
				AgentBranchPrefix: "ai-agent/",
			}
			event := &githubevent.Event{Action: "created", Issue: &githubevent.IssuePayload{Number: 7},
				Comment: &githubevent.CommentPayload{ID: 123, Body: tc.command, User: githubevent.Actor{Login: "maintainer"}},
			}
			const source = "package example\n\nconst timeout = 10\n"
			const prefix = "/repos/owner/repo"
			var modelCalls, comments, branches, commits, prs, issues int
			var createdBranch string
			original := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = original })
			http.DefaultTransport = testTransport(func(req *http.Request) (*http.Response, error) {
				var output string
				readBody := func() string {
					t.Helper()
					data, err := io.ReadAll(req.Body)
					if err != nil {
						t.Fatal(err)
					}
					return string(data)
				}
				switch {
				case req.URL.Host == "generativelanguage.googleapis.com":
					modelCalls++
					request := readBody()
					var answer string
					switch {
					case strings.Contains(request, "Repository file listing"):
						answer = `{"paths":["src/config.go"]}`
					case strings.Contains(request, "set of file writes"):
						if !tc.wantBranch || !strings.Contains(request, "const timeout = 10") {
							t.Fatalf("unexpected generation request: %s", request)
						}
						answer = `{"title":"Fix timeout","summary":"Use the configured timeout.","files":[{"path":"src/config.go","action":"update","content":"package example\n\nconst timeout = 20\n"}]}`
					case strings.Contains(request, "Draft a new, related GitHub Issue"):
						answer = `{"title":"Document the configured timeout","body":"Explain how the timeout is used by the importer."}`
					default:
						if tc.wantBranch || !strings.Contains(request, "const timeout = 10") {
							t.Fatalf("answer did not use source context: %s", request)
						}
						answer = `{"answer":"src/config.go defines the timeout."}`
					}
					payload, _ := json.Marshal(answer)
					output = fmt.Sprintf(`{"candidates":[{"finishReason":"STOP","content":{"role":"model","parts":[{"text":%s}]}}]}`, payload)
				case req.URL.Host != "api.github.com":
					t.Fatalf("unexpected destination %s", req.URL.Host)
				default:
					switch req.Method + " " + strings.TrimPrefix(req.URL.Path, prefix) {
					case "GET /collaborators/maintainer/permission":
						output = fmt.Sprintf(`{"permission":%q}`, tc.permission)
					case "GET /issues/7/comments":
						output = `[{"body":"<!-- ai-triage-bot:agent-processed:123 -->","user":{"login":"maintainer"}}]`
					case "GET /issues/7":
						output = `{"number":7,"title":"Config timeout","body":"The configured timeout seems too low."}`
					case "GET ":
						output = `{"default_branch":"main"}`
					case "GET /git/ref/heads/main":
						output = `{"object":{"sha":"base-sha"}}`
					case "GET /git/trees/main", "GET /git/trees/base-sha":
						output = `{"tree":[{"path":"src","type":"tree","mode":"040000"},{"path":"src/config.go","type":"blob","mode":"100644","size":30}]}`
					case "GET /contents/src/config.go":
						output = fmt.Sprintf(`{"type":"file","encoding":"base64","content":%q}`, base64.StdEncoding.EncodeToString([]byte(source)))
					case "GET /git/commits/base-sha":
						output = `{"tree":{"sha":"base-tree"}}`
					case "POST /git/trees":
						got := readBody()
						if !strings.Contains(got, `"base_tree":"base-tree"`) || !strings.Contains(got, "const timeout = 20") {
							t.Fatalf("unexpected proposal tree: %s", got)
						}
						output = `{"sha":"proposal-tree"}`
					case "POST /git/commits":
						commits++
						got := readBody()
						if !strings.Contains(got, `"parents":["base-sha"]`) {
							t.Fatalf("unexpected proposal parents: %s", got)
						}
						output = `{"sha":"proposal-sha"}`
					case "POST /git/refs":
						branches++
						var ref struct{ Ref, SHA string }
						if err := json.Unmarshal([]byte(readBody()), &ref); err != nil || ref.SHA != "proposal-sha" || !strings.HasPrefix(ref.Ref, "refs/heads/ai-agent/7-") {
							t.Fatalf("unexpected ref: %+v, %v", ref, err)
						}
						createdBranch = strings.TrimPrefix(ref.Ref, "refs/heads/")
						output = "{}"
					case "POST /pulls":
						prs++
						got := readBody()
						if createdBranch == "" || !strings.Contains(got, `"draft":true`) || !strings.Contains(got, `"head":"`+createdBranch+`"`) {
							t.Fatalf("unexpected PR: %s", got)
						}
						output = `{"number":8,"html_url":"https://github.com/owner/repo/pull/8"}`
					case "POST /issues":
						issues++
						if !strings.Contains(readBody(), "Related to #7") {
							t.Fatal("new issue lacks the link to its source")
						}
						output = `{"number":9,"html_url":"https://github.com/owner/repo/issues/9"}`
					case "POST /issues/7/comments":
						comments++
						var reply struct{ Body string }
						if err := json.Unmarshal([]byte(readBody()), &reply); err != nil || !strings.HasSuffix(reply.Body, agentMarker("123")) {
							t.Fatal("reply lacks event marker")
						}
						output = "{}"
					default:
						t.Fatalf("unexpected GitHub request %s %s", req.Method, req.URL)
					}
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(output)), Request: req}, nil
			})
			if err := HandleIssueComment(context.Background(), cfg, ghclient.New("test-token", 40), nil, ai.New([]string{"test-key"}, "test-model"), event); err != nil {
				t.Fatal(err)
			}
			if tc.wantComment != (comments == 1) || tc.wantBranch != (branches == 1 && commits == 1 && prs == 1) {
				t.Fatalf("comments=%d branches=%d commits=%d PRs=%d", comments, branches, commits, prs)
			}
			if tc.wantIssue != (issues == 1) {
				t.Fatalf("unexpected number of related issues: %d", issues)
			}
			if !tc.wantBranch && branches+commits+prs != 0 {
				t.Fatal("unexpected write to repository")
			}
			if strings.Contains(tc.name, "deny") && modelCalls != 0 {
				t.Fatal("blocked command reached the model")
			}
		})
	}
}

func TestRejectUnsafeProposalPaths(t *testing.T) {
	for _, name := range []string{"../x.go", "src/../x.go", ".github", ".GitHub/workflows/build.yml", "action.yml", "foo/.env.local", "src/%2e%2e/x.go"} {
		t.Run(name, func(t *testing.T) {
			p := &model.AgentPatch{Files: []model.AgentFileChange{{Path: name, Action: "create"}}}
			if ok, _ := sanitizeAgentPatch(p, 2, 100, nil); ok {
				t.Fatalf("unsafe path %q was allowed", name)
			}
		})
	}
}
