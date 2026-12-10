<p align="center">
  <img src="banner.webp" alt="AI Triage Bot" width="720">
</p>

<h1 align="center">AI Triage Bot</h1>

<p align="center">
  A GitHub Action that triages issues and pull requests with Gemini:
  reads the repo's code and diff, labels, comments, and blocks spam —
  no AI call wasted on junk.
</p>

<p align="center">
  <a href="https://github.com/sysv86/ai-triage-bot/actions/workflows/ci.yml"><img src="https://github.com/sysv86/ai-triage-bot/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
</p>

## What it does

- **Issues** — reads the files the author cited (in `` `code spans` ``), checks the claim against the actual code, and applies a label (`bug`, `enhancement`, `invalid`, … or `trash`) plus a short comment.
- **Pull requests** — reads the unified diff and applies `good-pr` / `needs-work` / … or `trash`.
- **Evidence bar** — the model may only confirm a defect by naming a file it actually read. No matching code read → `needs-info`/`invalid`, never `bug`.
- **Duplicate detection** (on by default) — finds likely duplicates, labels and closes them with a link back to the original.
- **Antispam & anti-abuse** — floods are closed without ever calling the AI; excessive file-path lists are treated as abuse; an API-call budget acts as a circuit breaker.
- **Moderation** — doxxing/severe abuse is removed automatically; repeat offenders get blocked (optional elevated `moderation-token` enables real deletion and blocking).
- **Optional features** (all off by default): GitHub Discussions Q&A, a code-aware agent that answers questions and can propose draft PRs, commit review for the repo owner, and owner-triggered `workflow_dispatch` of your own workflows.
- **Key rotation** — up to 100 Gemini keys, with retries and automatic rotation on rate limits.
- **Safe by design** — never checks out or executes PR code (works with `pull_request_target`), downloads only from `github.com`, and never trusts webhook content.

## Setup

1. (Optional) Vendor the files: copy `.github/actions/ai-triage-bot/` and `.github/ai-triage/` into your repository. If you don't, the action runs straight from this repo (see the workflow below).
2. Fill in `.github/ai-triage/repo_context.md` — a detailed description of your repo. This is the bot's main system prompt.
3. Adjust `.github/ai-triage/labels.json` to your repo's actual labels.
4. Add a `GEMINI_API_KEYS` secret (one or more keys from [Google AI Studio](https://aistudio.google.com/), comma/newline separated).
5. Add the workflow below as `.github/workflows/ai-triage.yml`.

```yaml
name: AI Triage

on:
  issues:
    types: [opened]
  pull_request_target:
    types: [opened]
  discussion_comment:
    types: [created]
  issue_comment:
    types: [created]

  workflow_dispatch:
    inputs:
      commit_sha:
        description: Full commit SHA to review
        required: true
        type: string
      question:
        description: Optional focus for the review
        type: string

permissions:
  issues: write
  pull-requests: write
  contents: write   # persists moderation/rate-limit state files
  discussions: write # only needed if discussions-enabled
  actions: write     # only needed if workflow-dispatch-enabled

concurrency:
  group: ai-triage-${{ github.event.issue.number || github.event.pull_request.number || github.event.discussion.number || github.event.inputs.commit_sha }}
  cancel-in-progress: false

jobs:
  triage:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7
        with:
          ref: ${{ github.event.repository.default_branch }}
          persist-credentials: false
      - uses: sysv86/ai-triage-bot@main # Pin a reviewed commit SHA for production
        with:
          github-token: ${{ secrets.GITHUB_TOKEN }}
          gemini-api-keys: ${{ secrets.GEMINI_API_KEYS }}
```

`GITHUB_TOKEN` needs no setup — the permissions above are enough for everything except real issue deletion and user blocking, which need the optional `moderation-token` input (see `action.yml`).

## Configuration

Every parameter is an input in `action.yml` — full reference there. The most common ones:

| Input | Default | Meaning |
|---|---|---|
| `gemini-model` | `gemini-flash-latest` | Gemini model ID |
| `spam-window-minutes` / `spam-threshold` | `60` / `5` | antispam window and threshold |
| `max-files` | `4` | files the AI reads per analysis |
| `max-api-calls` | `60` | circuit breaker: max GitHub API calls per run |
| `duplicate-detection-enabled` | `true` | auto-detect and close duplicates |
| `max-attachments` | `4` | screenshots/files read per analysis (`0` disables) |
| `moderation-token` | *(empty)* | elevated PAT for real deletion + blocking |
| `discussions-enabled` | `false` | GitHub Discussions Q&A |
| `agent-enabled` | `false` | Allow the agent to respond to verified maintainer mentions |
| `agent-mode` | `comment` | Use `propose` to allow explicit draft PR and related issue commands |
| `issue-code-discovery` | `false` | Search the default branch for relevant source files when citations are missing or unreadable |
| `issue-metadata` | *(empty)* | Map final labels to GitHub issue types and custom field values |
| `commit-review-enabled` | `false` | commit rating for the repo owner |
| `workflow-dispatch-enabled` | `false` | owner-triggered workflow dispatch |

## Trigger phrases

Triggers are plain-text conventions (not real GitHub @-mentions):

- Discussions Q&A: `@github-discussions, <question>` (owner/collaborator only)
- Code analysis: `@github-actions ask: Where is the request timeout enforced?` on an issue or PR.
- Draft PR: `@github-actions propose: Reuse the configured timeout in the import handler` with `agent-mode: propose`.
- Related issue: `@github-actions issue: Track the remaining import edge case` with `agent-mode: propose`.
- Commit review: run **Actions → AI Triage → Run workflow** with a full commit SHA and an optional question. Enable `commit-review-enabled` and use a repository admin account.
- Workflow dispatch: start a comment with `@github-discussions, run the tests` (repository admin only). A target configured with `ref: head` requires a PR branch in this repository.

Post an agent mention at the start of a comment. The current issue or PR supplies the context. Use `#123` to target a different issue or PR, including from a discussion. The agent reads source and PR diffs through GitHub and cites relevant paths in its answer. Requests without an explicit write command get a comment. Draft proposals put a single commit on a new branch based on the default branch.

The agent verifies maintainers' permissions through the GitHub API, and `agent-allowed-users` can narrow access. Comment mode requires repository contents read access and permission to post replies. Proposals require `contents: write`, `pull-requests: write`, and the GitHub Actions setting allowing Actions to create pull requests. Set `bot-login` if replies are posted by a dedicated account instead of `github-actions[bot]`. Persistent per-author limits for write commands are optional and need an explicit `agent-state-path`.

### Models and repository settings

Set `gemini-model` for the default model, with optional `gemini-agent-model` and `gemini-review-model` overrides. The bundled workflow exposes these as the Actions variables `AI_TRIAGE_MODEL`, `AI_TRIAGE_AGENT_MODEL`, and `AI_TRIAGE_REVIEW_MODEL`. It enables commentary and issue code discovery by default. Set `AI_TRIAGE_AGENT_ENABLED` or `AI_TRIAGE_CODE_DISCOVERY` to `false` to disable either feature. Set `AI_TRIAGE_AGENT_MODE` to `propose` to permit proposals. `AI_TRIAGE_DISCUSSIONS_ENABLED` and `AI_TRIAGE_COMMIT_REVIEW_ENABLED` opt into those features.

### Issue types and custom fields

Add an `issue-metadata` input or set the bundled workflow's `AI_TRIAGE_ISSUE_METADATA` variable. Use the exact label names from your label config, existing issue type names and field IDs from GitHub, and values appropriate for each field.

```json
{
  "bug": {"type": "Bug", "fields": {"123": "High", "456": ["Backend", "API"]}},
  "enhancement": {"type": "Feature"}
}
```

Field values can be text, dates in `YYYY-MM-DD` format, numbers, or arrays of select option names. Use an issue-writing token with access to the configured metadata. The bot fills missing values and preserves types and field values it finds already set. Metadata is applied during normal issue triage after the label is selected.

## Security

The workflow uses `pull_request_target` because the bot needs write access for fork PRs — this is safe **only because** the bot never checks out or runs the PR's own code; it reads the diff and files through the GitHub API. Don't add a checkout of the PR's head to this job.

See `.github/ai-triage/*.md` for the bot's system prompts, including its prompt-injection defenses.

## Development

The bot is a Go composite action under `.github/actions/ai-triage-bot/`. Actions and CI use Go 1.27.5.

```bash
cd .github/actions/ai-triage-bot
go build ./...
go vet ./...
go test ./...
```

CI (`.github/workflows/ci.yml`) runs on every commit: format check, build, vet, and tests.
