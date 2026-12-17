# Tasks

## 1. Persistence and shared admission

- [x] 1.1 Add paired migrations for Program assignees, assignment generation, Program authors, Run linkage and pending publication. Preserve old actor values and add unique result and bounded recovery indexes. Verify migration checks, upgrade, guarded reversal, uniqueness and scoped cleanup on disposable data (AC01, AC02, AC09, AC11, AC15).
- [x] 1.2 Exclude trusted result rows from database comment wakeups while retaining ordinary capture. Run migration and subscription tests for both paths, regenerate queries with `make sqlc` and verify reproducible output (AC12, AC15).
- [x] 1.3 Share transaction-aware Program admission with manual execution. Prove atomic rollback, concurrent replay, conflict handling, pinned versions across edits and unchanged manual behavior in Go tests (AC07, AC08, AC15).
- [x] 1.4 Resolve the final Issue, project, resource, daemon and effective principals. Test malformed and foreign IDs, guest and delegated denials, private projects, ambiguous directories, missing grants, disabled targets and invalid versions with no launch (AC05, AC06).

## 2. Issue and comment operations

- [x] 2.1 Extend Issue create, update, assignee validation, preview and supported batch paths. Test typed identity round trips, assignment changes, no-op writes, suppression, dry runs, invalid pairs and transaction failure against API routes (AC01, AC07, AC13).
- [x] 2.2 Fence obsolete assignment generations on reassignment, clearing and existing handoffs. Race start and replacement, including A to B to A, and verify no deadlock, stale launch or change to later ownership. Recheck scope at daemon boundaries and test project moves and revocation (AC02, AC05, AC06).
- [x] 2.3 Recognize structured Program links in Issue comments. Test duplicate UUID forms, multiple targets, code, images, invalid links, plain names, /note, descriptions and preview without side effects (AC03, AC04).
- [x] 2.4 Admit new mention targets with comment creation and editing. Verify replies, edit authority, removal and reintroduction, blocked outcomes, idempotency receipts, concurrent edits, failed writes and retry after a script change (AC03–AC07).
- [x] 2.5 Check implicit routing, steering and deferred replay. Extend existing handler regressions for Program-only, mixed, member, Agent and squad mentions, normal replies and workflow handoffs. Assert exact fixture task counts and unchanged Issue state for mention-only requests (AC03, AC12, AC15).
- [x] 2.6 Check affected Issue, assignment, comment and API documentation across locales. Verify examples against request fields, preview and delivery outcomes and the default-off feature exception (AC01, AC03, AC04, AC13).

## 3. Terminal result comments

- [x] 3.1 Publish pending linked results with recovery on restart and periodic retry. Test success, failure, claim denial, cancellation before and after start, disablement, expiry, nonterminal leases and unlinked Runs. Assert exactly one comment per linked terminal fixture and none for unlinked Runs (AC09–AC11).
- [x] 3.2 Enforce publication uniqueness under concurrent drains, rollback, restart, Issue deletion and duplicate or conflicting reports. Verify original comment ID and body survive late delivery, rename, reassignment and cancellation races (AC02, AC09, AC11).
- [x] 3.3 Project the authorized three-key JSON body and separate Program and Run IDs. Test exact streams, empty strings, zero, nonzero, null, truncation and safe reasons. Exercise compact, full, timeline, pinned, history, cancellation and live reads after moves and revocation (AC05, AC09, AC10, AC13).
- [x] 3.4 Protect the server-only identity and immutable result. Attempt forgery and edits through ordinary routes. With subscriptions enabled, verify inert output on publication and replay, no Agent task, mention, automatic reply, notification loop or wakeup, and no stream leakage through logs or search (AC12, AC15).

## 4. Client access and presentation

- [x] 4.1 Add explicit Program selection and outcome display to CLI Issue commands. Verify discovery, assignment, reassignment, structured comment add/list and result reads in JSON and human output, including name collisions and blocked delivery. Check help and localized CLI docs (AC01, AC03, AC12, AC13).
- [x] 4.2 Extend public MCP Issue tool schemas and adapters. Test discovery, direct invocation, read-only and write scopes, workspace isolation, idempotent comment retries, full thread reads and audit redaction. Check localized MCP examples (AC05, AC07, AC12, AC13).
- [x] 4.3 Extend core schemas, workspace queries, mutations and live invalidation. Test old and malformed payloads, unknown enums, cache separation and failed assignment rollback with settle invalidation (AC05, AC13, AC14).
- [x] 4.4 Wire shared Issue assignee and comment pickers, previews and actor labels. Test keyboard selection, same-name actors, disabled or unavailable Programs, stable ID serialization and server rejection on Web. Check shared desktop behavior and localized UI and docs (AC01, AC03, AC13–AC15).
- [x] 4.5 Build the shared read-only result view and render trusted comments through it. Test standalone use without Issue context, accessible expansion, distinct streams, truncation, exit states, malformed legacy results and literal markup. Check motion guidance and capture UI evidence for layout changes (AC09, AC10, AC12, AC14).

## 5. Integrated verification

- [x] 5.1 Extend the real daemon fixture in `server/cmd/server/program_executor_e2e_test.go`. Drive assignment, reassignment and mention through the isolated server, CLI and authorized MCP. Match each event, pinned version, Run ID, fixture marker and result comment after reconnect. Verify zero arguments, model requests, Agent tasks and provider sessions for Program-only actions (AC01, AC03, AC07, AC08, AC13).
- [x] 5.2 Execute real Bash with misleading output and exits 0 and 7, cancellation and a controlled abnormal stop. Repeat delivery and compare exact stored outcomes with comments. Exercise denied execution, late reports, passive output and an unlinked manual control. Verify no duplicate marker, recursive work or workflow change (AC02, AC05, AC06, AC09–AC12, AC15).
- [x] 5.3 Run focused Go race and regression suites, formatting, `make test`, `pnpm typecheck`, `pnpm lint`, `pnpm test`, `pnpm check:ui-tokens`, focused Playwright and `openspec validate add-program-issue --strict --no-interactive`. Record candidate and baseline hashes, commands, observed results, isolation, cleanup and any skips per AC. Distinguish simulated failures from real execution (AC01–AC15).

Use disposable databases, explicit isolated connections, temporary project
directories, ports and daemon profiles. Keep existing services untouched.
Use fake Agent executables for regressions and actual Bash for Program
evidence. Scope counts and injected faults to the test fixtures.

## Workflow follow-up

- Independent verification repeats strict validation and key checks against the same candidate and reports evidence and remaining gaps per AC.
- Human acceptance reviews the candidate and evidence separately. Neither follow-up is an implementation checkbox.
