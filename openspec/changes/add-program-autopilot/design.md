# Design

## Context

`add-program-executor` supplies `AdmitProgramRunWithQueries` with
`source_kind` `manual | issue | workflow | autopilot`, the
`(workspace_id, source_kind, source_id, event_id)` origin key, pinned script
versions and daemon leases. `add-program-issue` adds `assignee_type = program`
on issues, the durable result-comment publication drain and the
`assign/<generation>` identity. `add-program-workflow` adds
`program_workflow_entry`, whose entry generation is the event identity, plus
the pending transition drain that moves an issue from a Run's exit code.
See proposal.md — Why for motivation.

Autopilot today accepts only `agent` and `squad`: migration 096's
`autopilot.assignee_type` CHECK, `isValidAutopilotAssigneeType` and
`validateAutopilotAssigneeForSave` in `server/internal/handler/autopilot.go`.
Dispatch runs through `service.AutopilotService`: `dispatchAutopilot` calls
`shouldSkipDispatch` (leader resolution, `AgentReadiness`, invocation gate),
then `dispatchCreateIssue` — which inserts the issue with
`CreateIssueWithOrigin` and enqueues an agent task — or `dispatchRunOnly`,
which inserts an `agent_task_queue` row directly. Occurrences are already
idempotent per trigger kind: `DispatchAutopilotForPlan` on
`(trigger_id, planned_at)`, the durable webhook delivery on
`webhook_delivery_id`, and the manual path on a caller-supplied key. Runs
settle from agent tasks through `SyncRunFromTask`, `SyncRunFromLinkedIssueTask`
and `SyncRunFromIssue`. The service creates issues directly, so no handler
issue-write hook runs and no Program admission fires by itself.

Public MCP exposes Program tools only and has no Autopilot tool. The CLI
resolves assignees through `--agent`, `--squad` and `--squad-id`. The dialog in
`packages/views/autopilots/components/autopilot-dialog.tsx` shows the Runbook
editor on the left and Assignee, output mode, Project, subscribers (Create
issue only) and triggers on the right; `packages/views/programs/components/program-result-view.tsx`
is already Issue-independent so a second surface can reuse it. The worktree's
migration inventory ends at 853, and `origin/dev` carries the same numbers.

The dev CI candidate lives in `/home/dios/code/Multica/.multica/worktrees/dev-ci`
on `feature/dev-ci` at `647eb6d88` with six staged files; the Program worktree
does not contain them.

## Goals / Non-Goals

**Goals:**

- One Program Run per Autopilot occurrence, through the existing admission,
  claim, settlement and publication paths.
- One settlement owner per created issue: either the Autopilot's own
  Done/Blocked rule or the workflow transition, never both.
- No Agent task, model session or Agent substitution on any Program path.
- Reuse of the existing result component, authorization and lock order rather
  than a parallel implementation.

**Non-Goals:**

- New public MCP Autopilot tools, new interpreter, script parameters or
  product-facing specification management.
- Changing Agent or Squad autopilot behavior, quota metering, the failure
  monitor or the existing trigger kinds.
- Moving the batch's pull request: only the whole-batch integration session
  opens the PR to `dev`.

## Decisions

### 1. `program` as an Autopilot assignee type (AC01, AC02, AC03, AC17)

Widen `autopilot.assignee_type` with paired migrations — `NOT VALID` first, a
separate `VALIDATE CONSTRAINT` file after — and add `program` to
`isValidAutopilotAssigneeType` and `validateAutopilotAssigneeForSave`. The save
branch reuses the Program authority checks the Issue path already uses
(workspace Program exists and is discoverable by the writer, not disabled,
project has one unambiguous approved `local_directory`) and requires no Agent
runtime. The save stores no script and no instruction-based routing: a Program
Autopilot keeps an optional description only.

Alternative: reuse the Issue `validateAssigneePair` program case wholesale.
Rejected as the entry point because Autopilot has no request-scoped issue
context, but its Program discovery and authority helpers are reused so identity
rules stay single-sourced.

### 2. Occurrence identity (AC04, AC05, AC14)

An occurrence admits with `source_kind = 'autopilot'`, `source_id` = the
Autopilot run UUID and `event_id = 'autopilot/' + <autopilot run UUID>`. The
Autopilot run is already the per-occurrence identity for all four trigger
kinds, so a replayed webhook delivery, a repeated scheduled dispatch, a retried
Run now and a crash between run creation and dispatch all resolve to the same
origin key and return the original Program Run. A genuinely new occurrence is a
new Autopilot run and therefore a new event.

Alternative: key on the Autopilot ID plus trigger and planned time. Rejected:
it duplicates identity the Autopilot run already owns and cannot fence a
manual retry or a webhook replay uniformly.

### 3. Program branch in the existing dispatch core (AC04, AC13, AC19, AC20)

`dispatchAutopilotRun` gains a Program branch ahead of leader resolution:
no `resolveAutopilotLeader`, no `AgentReadiness`, no invocation gate, no
`agent_task_queue` insert. It resolves the project directory through
`resolveSingleProgramLocalDirResource`, builds the caller context from the
occurrence's authorizing human (the manual actor, else the trigger's persisted
principal), and calls `AdmitProgramRunWithQueries` with the autopilot source
kind. A denial or an unbindable target records a terminal Autopilot run with a
safe reason and admits nothing; it never falls back to an Agent. `run_only`
keeps its "no issue, no comment" contract; `create_issue` creates the issue and
admits in the same transaction.

Alternative: enqueue an Agent task that shells out. Rejected: it would create
Agent tasks, model sessions and a second authorization surface.

### 4. Single settlement owner for a created issue (AC07, AC08, AC09, AC10, AC15)

The created issue carries `assignee_type = program` and an assignment
generation, and the Autopilot admits its Run directly, so the ordinary issue
write hook and any workflow step entry must not admit a second Run for the same
occurrence. Settlement runs from a durable pending marker on the Autopilot run,
drained after settlement and by the existing startup and periodic recovery
loops, under the issue-then-run lock order the publication path already uses.

The drain resolves the target once: when the issue's project workflow governs
the status the issue sits on, the workflow's own next and send-back targets
decide and the Autopilot's Done/Blocked rule does not apply; otherwise a normal
exit 0 moves the issue to Done and a normal non-zero exit to Blocked. An
abnormal end, a cancelled Run and an expired Run never move the issue and
record an explicit failure with a null exit code. Only one owner applies,
guarded by the settled marker and the existing step-moved guard.

Alternative: let the Autopilot always apply Done/Blocked and let the workflow
entry fire as well. Rejected: it double-advances the issue and can dispatch a
second Run.

### 5. Autopilot run ↔ Program Run link and reads (AC11, AC12, AC16)

Add a nullable `program_run_id` on `autopilot_run` with a concurrent index, and
keep the origin-event key as the deduplication identity. Autopilot run history
and run detail expose the linked Program Run's state, start and finish time,
duration and failure reason, and render the result with the existing
`ProgramResultView`. Read authorization is the intersection of the caller's
Autopilot read rights and Program Run read rights; unauthorized runs, results
and reasons are absent or refused without leaking output. Existing run statuses
(`issue_created`, `running`, `completed`, `failed`, `skipped`) keep their
meaning; a Program Run's terminal state settles the Autopilot run.

Alternative: resolve the link only through `program_run.source_kind` and
`source_id`. Rejected as the read path: it costs a scan per row and gives no
indexed history join.

### 6. Webhook payload stays out of execution (AC06, AC15)

The payload continues to be stored on the Autopilot run and to drive event
filters and admission only. Admission passes no arguments, environment,
standard input, directory or script text; the Program runs its pinned bytes.
Output stays inert text on publication and replay, and the settlement adds no
comment, assignment, mention or wakeup beyond the single result comment.

### 7. Client, CLI and MCP surfaces (AC01, AC12, AC16, AC17, AC18)

The Assignee control gains a Programs group fed by the existing Program list
query. Selecting a Program replaces the Runbook editor with an optional
description, a read-only source preview (only when the caller may read source)
and a link to the Program's page; Project, output mode and triggers are
unchanged, and subscribers stay visible only for Create issue. Detail and
history show the Program identity, per-run state, time, duration and the shared
result component; Run now keeps its existing entry point. The CLI gains a typed
`--program-id <uuid>` selector — no fuzzy name matching, matching the Issue and
workflow precedent — and prints the stored type and ID. Public MCP gains no
Autopilot write: it keeps its Program tools, cannot forge an Autopilot origin,
and resolves the same identities and denials.

Alternative: add MCP Autopilot create/trigger tools. Rejected: it would open a
new external write surface that can mint Program origins outside the handler
authorization the batch has kept closed.

### 8. dev CI integration (AC21, AC22, AC23, AC24)

Export the staged patch with
`git -C /home/dios/code/Multica/.multica/worktrees/dev-ci diff --cached --binary`,
verify its SHA-256 against `679b82f2c6738df3054bf3a7d54816896f5476ead42c55364dc1cbca676bfc65`,
run `git apply --check` in the Program worktree and apply it once; an already
applied patch is not applied again. The patch keeps `main` and `dev` in the CI,
mobile-verify and migration-number triggers, leaves the existing path filters
alone, and isolates the migration baseline, the re-check target and the posted
status per branch. Verification re-runs `pnpm test:scripts` and the workflow
lint. The observed environment matters: the worktree's Git is 2.34.1, which
does not support the `merge-tree --write-tree` mode
`scripts/check-migration-numbers.test.mjs` requires (Git ≥ 2.38), `actionlint`
is not installed, and `pnpm` is reachable only through corepack. Those are
prerequisites to satisfy or record, never to report as passing.

## Risks / Trade-offs

- A workflow-governed issue could be advanced twice → One settlement owner per
  occurrence, a durable settled marker and the existing step-moved guard; an
  interleaving test covers Autopilot settle against a workflow transition.
- The Autopilot's direct issue insert could bypass Program admission → The
  Program branch admits in the same transaction and the ordinary assignment and
  workflow-entry admissions are suppressed for that occurrence; a regression
  test asserts exactly one Run per occurrence.
- A Program occurrence could silently become Agent work when the machine is
  offline → No fallback path exists; the occurrence records a terminal outcome
  with a safe reason.
- A wider `assignee_type` could reach Agent-only queries → Scope the new type to
  Autopilot save, dispatch and display, and regress Agent and Squad autopilots.
- Migration numbers could collide with `origin/dev` → New files start after
  853, and the branch-aware migration-number check is re-run against the base.
- Local tooling may not satisfy the CI checks → Record the exact command and
  observed output for any unmet prerequisite instead of claiming a pass.

## Migration Plan

Add paired migrations after 853 for the widened `autopilot.assignee_type`
constraint (`NOT VALID`, then a separate `VALIDATE CONSTRAINT`), the nullable
`autopilot_run.program_run_id` and its concurrent index, and scoped cleanup
registration in `cmd/migrate`; regenerate sqlc. No backfill: existing
Autopilots, triggers and runs keep their current assignee and history, and an
Autopilot only becomes a Program Autopilot when an editor saves one. Test
upgrade and guarded reversal on disposable data. To roll back an application
version, stop new Program occurrences, drain or cancel outstanding Program Runs
and pending settlements, then reverse the new files while retaining Run history.

## Open Questions

None. The MCP boundary, the settlement owner and the occurrence identity are
decided here; anything that would change them changes the specs and must be
raised before implementation.
