# Proposal

## Why

Saved Programs can already be created, run, invoked from an Issue and handed a
workflow step, but nothing can run one on a schedule, from a webhook, from the
API or on demand without a person in the loop. Autopilot is the product's only
recurring-execution surface, and today its assignee can only be an agent or a
squad, so a reusable Bash executor never becomes unattended work. This change
is the fourth and last unit of the Program batch: it makes a Program a first
class Autopilot assignee and delivers the whole-batch integration evidence
together with the dev CI change Boss asked to land in the same candidate.

## What Changes

- Let an Autopilot store `assignee_type = "program"` with `assignee_id`
  pointing at a Program the workspace authorizes. Validate the pair at save
  time through the existing Program authority checks, keep Agent and Squad
  autopilots exactly as they are, and never substitute an Agent when a Program
  reference is unauthorized, stale or its machine is offline.
- Dispatch schedule, manual, webhook and API triggers through one Program path
  that admits exactly one Program Run per Autopilot occurrence. A replayed
  delivery and a repeated dispatch of the same occurrence execute once. A
  webhook payload only triggers and filters; it never becomes script input,
  arguments, environment or directory.
- In `create_issue` mode, create one issue assigned to the Program, execute
  once and leave exactly one server-authored result comment. An independent
  issue settles from the Run's own exit code — a normal exit 0 moves it to
  Done, a normal non-zero exit to Blocked — while an issue governed by a
  project workflow is settled by the existing workflow transition rules, never
  by both.
- In `run_only` mode, create no issue and no comment. Autopilot run history and
  run detail show the Program Run's state, timestamps, duration and failure
  reason and render its result with the same read-only result component the
  Issue and management surfaces already use.
- Extend the New autopilot dialog's Assignee with a Programs group. Selecting a
  Program replaces the Runbook with an optional description, a read-only
  script preview and a link to the Program, while Project, output mode and
  trigger configuration stay as they are and subscribers stay visible only for
  Create issue. Support create, edit, reopen, detail, history and Run now, with
  the same identity and authorization on the API, the CLI and authorized
  public MCP — which gains no Autopilot write that could forge a Program
  origin.
- Verify both modes and their failure paths end to end in an isolated
  environment with real Bash, proving no duplicate execution and no model,
  Agent task or provider session, and deliver the regression evidence for the
  whole Program batch.
- Integrate the dev CI candidate in the same delivery: add `dev` to the CI,
  mobile-verify and migration-number workflows, isolate the migration-number
  baseline, re-check target and status per branch, apply the exported patch
  exactly once after verifying its digest, and re-run the script tests and
  workflow lint.

## Capabilities

### New Capabilities

- `program-autopilots`: scheduling and dispatching saved Programs from an
  Autopilot, in both output modes, with one Run per occurrence and no Agent
  fallback.
- `dev-branch-ci`: running the repository's CI, mobile verification and
  migration-number checks for both integration branches, with per-branch
  comparison baselines.

### Modified Capabilities

None. The Program executor, Issue and workflow deltas from `add-program-executor`,
`add-program-issue` and `add-program-workflow` stay as they are; this change
reuses their admission, publication and transition contracts instead of
rewriting them.

## Impact

Go server Autopilot handlers, the Autopilot service and scheduler dispatch,
Program admission and settlement, new paired migrations and sqlc queries for
the Autopilot assignee constraint and the Autopilot-run/Program-run link, the
shared client schemas and Autopilot views, localized strings and Autopilot,
Program, CLI and MCP documentation in every locale, the CLI Autopilot commands,
and their tests. It also touches `.github/workflows/ci.yml`,
`.github/workflows/mobile-verify.yml`, `.github/workflows/migration-numbers.yml`,
`scripts/check-migration-numbers.mjs` and the script tests, which arrive as a
pre-staged patch from the dev CI worktree. Manual, Issue, mention and workflow
Program execution, Agent and Squad autopilots, and every existing handler stay
unchanged. This change adds no product-facing specification management, fixed
test suite, approval layer, extra interpreter, script parameters or model
involvement.
