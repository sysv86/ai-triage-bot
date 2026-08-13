# System prompt #1: repository context

> This is a template. Fill in each section as specifically as you can —
> the quality of the AI's verdicts depends directly on the quality of this
> file. Goal: the model should NOT have to explore the repository's
> structure itself — it should immediately understand what it's dealing
> with, and spend its reading budget (2-4 files) only on code relevant to
> the specific issue/PR.

## About the project

- **Name:** <fill in>
- **One-line description:** <fill in what the project does>
- **Audience:** <who the users are — developers, end users, an internal
  team, etc.>
- **Links:** README — <link>, docs — <link>, CONTRIBUTING — <link>

## Tech stack

- **Languages/versions:** <e.g. Go 1.26, TypeScript 5.x>
- **Frameworks/libraries:** <key dependencies>
- **Infrastructure:** <where it's deployed, CI/CD, database, etc.>

## Repository structure

> Describe each top-level directory: what's in it and what kind of bug
> fixes go there. This is the most important section — it's how the model
> figures out where to look for files related to a specific issue.

| Path | Purpose |
|---|---|
| `<e.g. /internal/api>` | <e.g. HTTP handlers — 4xx/5xx bugs go here> |
| `<e.g. /internal/storage>` | <e.g. DB access — data loss/corruption bugs go here> |
| `<...>` | <...> |

## Conventions and code style

- <e.g. new functions in /internal require test coverage>
- <e.g. commits follow Conventional Commits>
- <any other rules that should factor into evaluating a PR>

## What counts as a valid issue

- <e.g. the bug reproduces on the latest version from main>
- <e.g. reproduction steps and version are required>
- <criteria specific to your project>

## What's out of scope / known not-planned

- <e.g. support for Node.js < 18 is not considered>
- <features/platforms/scenarios you deliberately don't support — issues
  about them aren't trash, but are usually "invalid" or a separate label>

## Known limitations (so the AI doesn't mistake a feature for a bug)

- <e.g. a known 200ms delay on endpoint X is by design>
- <any behavior quirks that are often mistaken for bugs>

## Examples of TRASH specific to this repository

- <e.g. issues in a language other than English>
- <e.g. reports about third-party forks of the project, not the repo itself>

## Examples of good issues/PRs for this repository

- <brief examples to set the bar for "what a good issue looks like here">

## Contacts/escalation

- <who/where to escalate disputed cases, if any>
