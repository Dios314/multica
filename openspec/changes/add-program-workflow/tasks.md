# Tasks

## 1. Persistence and workflow definition

- [x] 1.1 Add paired migrations for the Program step entry table, its lookup and pending indexes and scoped cleanup. Verify migration checks, upgrade, guarded reversal, uniqueness and scoped cleanup on disposable data, with one concurrent index per file and no foreign keys or cascades (AC11, AC13, AC15).
- [x] 1.2 Add the `program` handler type to the workflow definition: keep its ID through normalize, encode, decode and validation, treat it as a handoff, and refuse instructions and instruction-based routing on a Program step. Verify with package tests for save, reload, unknown types, stale IDs and rejected instruction writes (AC09, AC10).
- [x] 1.3 Validate a Program handler on workflow writes through the existing assignee-pair check, preserve an unchanged Program step, and reject any handler type the server does not know. Verify create, update, handoff and project-copy paths in handler tests, including a writer who may not discover the Program (AC09, AC12, AC20).
- [x] 1.4 Regenerate sqlc queries for the entry table and verify reproducible generated output with `make sqlc` (AC11, AC13).

## 2. Step entry dispatch

- [x] 2.1 Create the step entry and admit one Run inside the issue write transaction with the workflow source identity and entry generation. Skip the assignment admission for the same write while still fencing a superseded Program assignment. Verify one Run per entry, replay returning the original, a fresh event on re-entry, dispatch when the assignee pair is unchanged, and no orphaned dispatch on failure (AC11, AC13).
- [x] 2.2 Fail closed on an unbindable entry: record a blocked entry with a safe reason, admit nothing, keep the status the write set, and try no alternative directory, daemon, Program or version. Verify disabled Programs, missing or ambiguous directories, daemon and owner authority, principal denials and unavailable versions (AC12).
- [x] 2.3 Fence an entry when the issue leaves its step: stop pending starts, cancel queued and claimed Runs, request cancellation for running ones and mark the entry stale. Verify report-after-move, cancellation races and both lock-order interleavings against assignment fencing (AC13, AC16, AC18).

## 3. Settlement and transition

- [x] 3.1 Mark the entry pending on every terminal path and drain it durably after settlement, on startup and on the periodic recovery loop, under the issue-then-run lock order. Verify a normal exit 0 moves the issue to the step's next status, a normal non-zero exit to its send-back status, and a missing target records an explicit failure without moving the issue (AC14, AC18).
- [x] 3.2 Run real Bash with misleading output and exits 0 and 7 through the transition drain. Verify the exit code alone decides the move, both streams stay separate and inert, and each move is recorded once in the issue's activity with the Program as actor (AC14, AC18).
- [x] 3.3 Keep abnormal, cancelled and expired Runs from advancing the issue. Verify start failure, signal, deadline, cancellation before and during execution, lost lease and expiry, each with a safe reason, a null exit code when there was no normal exit, and no second settlement or restart by retry (AC15).
- [x] 3.4 Refuse stale, duplicate and conflicting reports. Verify a report after a person or agent moved the issue, an identical retry and a conflicting race each leave the current status and the original terminal outcome untouched, with the stale report recorded against its own entry (AC16).
- [x] 3.5 Keep exactly one result comment per Issue-linked Run and add no comment, assignment, mention, wakeup or further dispatch from the transition. Verify publication and replay with subscriptions enabled, an Agent assignee and inert output (AC17).
- [x] 3.6 Chain entries through the existing status write path. Verify a move into another Program step admits exactly one new entry, a status the workflow no longer lists is refused with the existing rejection, and a step-moved conflict is refused (AC18).

## 4. Existing handler compatibility

- [x] 4.1 Regress none, agent, squad, member, project lead and creator steps in mixed workflows. Verify unchanged resolution, permissions, briefs, routing and deduplication, no Agent task, synthetic Agent or provider session for a Program step, and an older daemon still receiving only its ordinary tasks (AC19).

## 5. Program management surface

- [x] 5.1 Add core client bindings, lenient schemas and workspace-scoped query keys for create, update, disable, run listing, run detail and cancel. Verify old and malformed payloads, unknown enums, cache separation and failed-mutation rollback with settle invalidation (AC01–AC06, AC08).
- [x] 5.2 Build the settings entry, list, detail and create, edit and disable views on the shared shell with a read-only source preview for callers who have source access. Verify search, disabled filter, pagination, revision conflicts, server rejections, no optimistic create, unmount-safe toasts and keyboard behavior, and add the strings to every locale (AC01–AC04, AC07, AC08).
- [x] 5.3 Build the Run history and result views. Verify states, pinned versions, origins, literal streams, truncation, zero, non-zero and null exits, cancellation, and the absence of Runs and results the caller may not read (AC05).
- [x] 5.4 Check the UI against Programs created, edited, disabled and run through the API, the CLI and public MCP. Verify the same ID, version, revision, state and result resolve on every surface and that no surface reaches an unauthorized Program or Run (AC06).
- [x] 5.5 Update the user documentation for Program management in every locale. Verify the documented steps against the shipped UI and the locale parity checks (AC07).

## 6. Workflow editor, CLI and docs

- [x] 6.1 Add `program` to the client handler type and known handler set, a Programs section in the handler picker, a read-only preview, hidden instructions and routing for a Program step, rejection display and no degraded save. Verify selection, stable ID submission, save and reopen, disabled or unavailable Programs and unknown types in editor tests, and add the strings to every locale (AC09, AC10, AC20).
- [x] 6.2 Add the typed Program selector to the CLI handoff command and print the stored type and ID. Verify JSON and human output, name collisions, rejection of an unknown Program and the command help (AC09).
- [x] 6.3 Update the workflow and CLI documentation in every locale. Verify the documented handler value, preview behavior and the refusal to store instructions (AC10, AC20).

## 7. Integrated verification

- [x] 7.1 Extend the real daemon fixtures in `server/cmd/server/`. Drive both transition paths, re-entry, a late report, denied entries and a mixed Agent and human workflow through the isolated server, the CLI and authorized MCP. Match each entry, pinned version, Run ID, fixture marker, single result comment and status move after reconnect, and verify zero arguments, model requests, Agent tasks and provider sessions (AC11–AC19).
- [x] 7.2 Run formatting, `make sqlc`, `make test`, focused Go race suites, `pnpm typecheck`, `pnpm lint`, `pnpm test`, `pnpm check:ui-tokens`, focused Playwright and `openspec validate add-program-workflow --strict --no-interactive`. Record candidate and baseline hashes, commands, observed results, isolation, cleanup and any skips per AC, distinguishing simulated failures from real execution (AC01–AC20).

Use disposable databases, explicit isolated connections, temporary project
directories, ports and daemon profiles. Keep existing services untouched.
Use fake Agent executables for regressions and actual Bash for Program
evidence. Scope counts and injected faults to the test fixtures.

## Workflow follow-up

- Independent verification repeats strict validation and key checks against the same candidate and reports evidence and remaining gaps per AC.
- Human acceptance reviews the candidate and evidence separately. Neither follow-up is an implementation checkbox.
