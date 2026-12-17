# Tasks

## 1. Persistence and Autopilot definition

- [x] 1.1 Add paired migrations after 853 for the widened `autopilot.assignee_type` constraint (`NOT VALID`, then a separate `VALIDATE CONSTRAINT`), the nullable `autopilot_run.program_run_id` and its concurrent index, and scoped cleanup registration. Verify migration checks, upgrade, guarded reversal, uniqueness and scoped cleanup on disposable data, with one concurrent index per file and no foreign keys or cascades (AC01, AC05, AC12).
- [x] 1.2 Add `program` to the Autopilot assignee type: accept and preserve the pair through create, update, encode and reload, and reject any assignee type the server does not know. Verify create, update, partial-pair rejection, unknown types and an unchanged stored Program assignee in handler tests (AC01).
- [x] 1.3 Validate a Program assignee at save through the existing Program authority checks — workspace Program, disabled state, writer discovery, one unambiguous approved `local_directory` — with no Agent runtime requirement and no script or instruction-based routing stored. Verify denied, foreign, disabled, ambiguous-directory and unauthorized-writer saves, and that nothing is partially stored (AC02, AC03).
- [x] 1.4 Regenerate sqlc for the new column and queries and verify reproducible generated output with `make sqlc` (AC05, AC12).

## 2. Occurrence dispatch

- [x] 2.1 Add the Program branch to the Autopilot dispatch core ahead of leader resolution: resolve the project directory, build the caller context from the occurrence's authorizing human, and admit through `AdmitProgramRunWithQueries` with `source_kind = 'autopilot'`, `source_id` = Autopilot run and `event_id = 'autopilot/' + <run>`. Verify one Program Run per occurrence for schedule, manual, webhook and API triggers, and no Agent task, leader resolution or readiness gate on the Program path (AC04, AC20).
- [x] 2.2 Make replay and duplicate dispatch execute once. Verify a replayed webhook delivery, a twice-dispatched scheduled occurrence, a retried Run now with the same key, a crash between run creation and dispatch and a concurrent duplicate each resolve to the original Run with no second process, while a distinct occurrence gets its own Run (AC05, AC14).
- [x] 2.3 Fail closed instead of substituting. Verify that a disabled or missing Program, a missing or ambiguous directory, a daemon or owner without authority, an unauthorized principal, an unavailable version and an offline machine each record a terminal Autopilot run with a safe reason, start no process and enqueue no Agent task (AC03, AC13).
- [x] 2.4 Keep the webhook payload out of execution. Verify with payload text containing shell fragments, paths and environment-like keys that admission passes no arguments, environment, standard input, directory or script text, that the pinned script runs unchanged and writes one fixture marker, and that the payload stays inert run data (AC06).

## 3. Settlement of created issues

- [x] 3.1 Create one issue assigned to the Program in `create_issue` mode and admit its Run in the same transaction, suppressing the ordinary assignment admission and any workflow-entry admission for that occurrence. Verify exactly one issue, one Run and one result comment per occurrence, and no second Run when the same occurrence is delivered again (AC07, AC15).
- [x] 3.2 Settle an independent issue from the Run's own exit code through a durable pending marker and drain under the issue-then-run lock order. Verify real Bash with misleading output: exit 0 moves the issue to Done and exit 7 moves it to Blocked, both streams stay separate and inert, and the move is recorded once with the Program as actor (AC08).
- [x] 3.3 Give a workflow-governed issue exactly one settlement owner. Verify that the workflow's own next and send-back targets decide, that the Autopilot's Done/Blocked rule does not also apply, and that an Autopilot settle racing a workflow transition produces no second move, comment or dispatch (AC09).
- [x] 3.4 Keep abnormal, cancelled and expired Runs from advancing. Verify start failure, signal, deadline, cancellation before and during execution, lost lease and expiry each record an explicit terminal state with a safe reason and a null exit code when there was no normal exit, and that no later delivery moves the issue or settles again (AC10).
- [x] 3.5 Keep exactly one result comment per linked Run and add no comment, assignment, mention, wakeup or further dispatch from settlement. Verify publication and replay with subscriptions enabled, an Agent assignee on a neighbouring issue and inert output (AC15).

## 4. Run history, detail and reads

- [x] 4.1 Link the Autopilot run to its Program Run and expose state, start and finish time, duration and failure reason on run history and run detail. Verify the values match the Program Run for every terminal state, including null exit codes and preserved failure reasons (AC11, AC12).
- [x] 4.2 Apply the intersection of Autopilot read rights and Program Run read rights to history, detail and results. Verify that runs, results and reasons the caller may not read are absent or refused without leaking output, and that a project move or revoked access cannot expose a result (AC12, AC16).
- [x] 4.3 Settle the Autopilot run from the Program Run's terminal state without disturbing existing statuses, metering or the failure monitor. Verify queued, running, succeeded, failed, cancelled and expired Program Runs each map to the expected Autopilot run status and reason (AC12, AC19).

## 5. Client surfaces

- [x] 5.1 Add core bindings, lenient schemas and workspace-scoped query keys for the Program assignee and the linked Program Run on Autopilot runs. Verify old and malformed payloads, unknown enums, cache separation and failed-mutation rollback with settle invalidation (AC01, AC12, AC16).
- [x] 5.2 Add a Programs group to the dialog's Assignee control and replace the Runbook with an optional description, a read-only source preview for callers with source access and a link to the Program, keeping Project, output mode and triggers unchanged. Verify selection, stable ID submission, save and reopen, a disabled or unavailable Program, a server rejection without a false start, and no editable script anywhere (AC01, AC02, AC17).
- [x] 5.3 Show subscribers only for Create issue on Program autopilots and keep existing subscriber rows intact when switching modes. Verify both modes in dialog tests (AC18).
- [x] 5.4 Extend Autopilot detail and run history with the Program identity, per-run state, time, duration, failure reason and the shared result component. Verify zero, non-zero and null exits, truncation, empty streams and the absence of unauthorized runs (AC12, AC17).
- [x] 5.5 Add the new strings to every locale and update the Autopilot, Program, CLI and MCP documentation in every locale. Verify the documented steps against the shipped UI and the locale parity checks (AC16, AC17, AC18).

## 6. CLI and MCP boundary

- [x] 6.1 Add a typed `--program-id <uuid>` selector to the CLI Autopilot create and update commands and print the stored assignee type and ID. Verify JSON and human output, rejection of a non-UUID or unknown Program, mutual exclusion with the agent and squad flags, and the command help (AC01, AC16).
- [x] 6.2 Confirm public MCP gains no Autopilot write while its Program tools resolve the same identity and denials. Verify that no MCP tool can create, retarget or trigger a Program Autopilot, that read-only scope grants no write, and that an existing Program tool cannot reach an Autopilot run it is not authorized for (AC16).

## 7. Existing Agent and Squad compatibility

- [x] 7.1 Regress Agent and Squad autopilots end to end next to Program autopilots. Verify unchanged resolution, permissions, briefs, quota, deduplication, failure monitor, run history and webhook behavior, that no Agent or Squad autopilot gains a Program Run, and that no Program Autopilot gains an Agent task, synthetic Agent or provider session (AC19, AC20).

## 8. dev CI integration

- [x] 8.1 Export the staged patch from the dev CI worktree, verify its SHA-256 against `679b82f2c6738df3054bf3a7d54816896f5476ead42c55364dc1cbca676bfc65`, run `git apply --check` in the Program worktree and apply it once. Verify the digest matches, the check succeeds before anything is written, an already-applied patch is not applied again, and a mismatch stops without a partial candidate (AC23).
- [x] 8.2 Confirm the applied candidate covers `main` and `dev` for the CI, mobile-verify and migration-number triggers with the existing path filters unchanged, and that the migration baseline, re-check target and posted status are isolated per branch. Verify with the script tests and a workflow read, including a collision on one branch not failing a pull request into the other (AC21, AC22).
- [x] 8.3 Re-run `pnpm test:scripts` and the workflow lint on the integrated candidate. Verify the script tests pass on a Git version that supports `merge-tree --write-tree` and that the lint reports no finding; if Git is older than 2.38, `actionlint` is absent or `pnpm` is unavailable, record the exact command and observed output as an unmet prerequisite instead of a pass (AC24).

## 9. Integrated verification

- [x] 9.1 Extend the isolated daemon fixtures in `server/cmd/server/` to drive both output modes and their failure paths with real Bash, through the isolated server, the CLI and authorized MCP. Match each occurrence, pinned version, Run ID, fixture marker, single result comment, status move and duration after reconnect, and verify zero arguments, model requests, Agent tasks and provider sessions (AC04–AC15, AC20).
- [x] 9.2 Run formatting, `make sqlc`, `make test`, focused Go race suites, `pnpm typecheck`, `pnpm lint`, `pnpm test`, `pnpm check:ui-tokens`, focused Playwright and `openspec validate add-program-autopilot --strict --no-interactive`. Record candidate and baseline hashes, commands, observed results, isolation, cleanup and any skips per AC, distinguishing simulated failures from real execution (AC01–AC24).
- [x] 9.3 Assemble the whole-batch integration regression evidence for `add-program-executor`, `add-program-issue`, `add-program-workflow` and this change on the same candidate, and record that only the whole-batch integration session opens the pull request to `dev` (AC20, AC21).

Use disposable databases, explicit isolated connections, temporary project
directories, ports and daemon profiles. Keep existing services untouched.
Use fake Agent executables for regressions and actual Bash for Program
evidence. Scope counts and injected faults to the test fixtures.

## Workflow follow-up

- Independent verification repeats strict validation and key checks against the same candidate and reports evidence and remaining gaps per AC.
- Human acceptance reviews the candidate and evidence separately. Neither follow-up is an implementation checkbox.
