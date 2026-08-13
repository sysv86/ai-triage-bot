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
- **Optional features** (all off by default): GitHub Discussions Q&A, an AI Agent that opens PRs/issues on command, commit review for the repo owner, and owner-triggered `workflow_dispatch` of your own workflows.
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
  commit_comment:
    types: [created]

permissions:
  issues: write
  pull-requests: write
  contents: write   # persists moderation/rate-limit state files
  discussions: write # only needed if discussions-enabled
  actions: write     # only needed if workflow-dispatch-enabled

concurrency:
  group: ai-triage-${{ github.event.issue.number || github.event.pull_request.number || github.event.discussion.number || github.event.comment.commit_id }}
  cancel-in-progress: false

jobs:
  triage:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v7
      - uses: sysv86/ai-triage-bot@v1
        with:
          github-token: ${{ secrets.GITHUB_TOKEN }}
          gemini-api-keys: ${{ secrets.GEMINI_API_KEYS }}
```

`GITHUB_TOKEN` needs no setup — the permissions above are enough for everything except real issue deletion and user blocking, which need the optional `moderation-token` input (see `action.yml`).

## Configuration

Every parameter is an input in `action.yml` — full reference there. The most common ones:

| Input | Default | Meaning |
|---|---|---|
| `gemini-model` | `gemini-3.5-flash-lite` | Gemini model ID |
| `spam-window-minutes` / `spam-threshold` | `60` / `5` | antispam window and threshold |
| `max-files` | `4` | files the AI reads per analysis |
| `max-api-calls` | `60` | circuit breaker: max GitHub API calls per run |
| `duplicate-detection-enabled` | `true` | auto-detect and close duplicates |
| `max-attachments` | `4` | screenshots/files read per analysis (`0` disables) |
| `moderation-token` | *(empty)* | elevated PAT for real deletion + blocking |
| `discussions-enabled` | `false` | GitHub Discussions Q&A |
| `agent-enabled` | `false` | AI Agent (opens PRs/issues on command) |
| `commit-review-enabled` | `false` | commit rating for the repo owner |
| `workflow-dispatch-enabled` | `false` | owner-triggered workflow dispatch |

## Trigger phrases

Triggers are plain-text conventions (not real GitHub @-mentions):

- Discussions Q&A: `@github-discussions, <question>` (owner/collaborator only)
- AI Agent: `@github-actions, make me a PR to fix this issue: #31` (owner/collaborator only)
- Commit review: `@github-discussions, rate my commit fix` (owner only)
- Workflow dispatch: `@github-discussions, run the tests` (owner only)

Every trigger author is verified live via the GitHub API on every trigger; unauthorized mentions get no reply at all.

## Security

The workflow uses `pull_request_target` because the bot needs write access for fork PRs — this is safe **only because** the bot never checks out or runs the PR's own code; it reads the diff and files through the GitHub API. Don't add a checkout of the PR's head to this job.

See `.github/ai-triage/*.md` for the bot's system prompts, including its prompt-injection defenses.

## Development

The bot is a Go composite action under `.github/actions/ai-triage-bot/`.

```bash
cd .github/actions/ai-triage-bot
go build ./...
go vet ./...
go test ./...
```

CI (`.github/workflows/ci.yml`) runs on every commit: format check, build, vet, and tests.
