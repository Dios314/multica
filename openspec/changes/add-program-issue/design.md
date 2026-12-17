# Design

## Context

`add-program-executor` already supplies `AdmitProgramRun` in
`server/internal/handler/program.go`, the origin-event unique key, pinned
versions and daemon leases. Admission currently owns its transaction.
Issue creation in `internal/service/issue.go`, guarded updates in
`internal/handler/issue.go` and comment writes each have their own commit
boundary. Agent triggers can run after a write. A crash in that gap would
lose an accepted Program request.

Terminal changes also occur outside result submission. The SQL in
`server/pkg/db/queries/program.sql` covers queued cancellation, bulk
disablement and expiry. Claim can settle an undeliverable Run. The comment
table has a database wakeup trigger independent of the HTTP handler.

## Goals / Non-Goals

- Tie one explicit action to one durable Run and project its final outcome
  into the correct Issue, including after restart.
- Preserve ordinary routing and the existing Bash-only execution boundary.
  No Agent emulation, automatic workflow decisions, workspace management
  screens, scheduling, new interpreter or product-facing specification UI.

## Decisions

### 1. Extend existing Issue operations (AC01, AC03–AC05, AC13)

| Operation under `/api` | Input and observable response |
| --- | --- |
| `GET /programs` | Search enabled workspace summaries, paginate and use the selected UUID. Never fetch source for a picker. |
| `POST /issues`, `PUT /issues/{id}` | Send `assignee_type: "program"` and `assignee_id` together. Return the stored pair and an additive `program_run_id` on admission. Apply the same per-Issue rule wherever batch updates accept the pair. |
| Issue and comment trigger previews | Show eligible Program targets or safe blocked reasons. No durable event, side effects or authority granted by preview. |
| `POST /issues/{id}/comments`, existing comment edit | Use `[@Bash](mention://program/<uuid>)`. Extend `trigger_outcomes` with `target_type: "program"`, target ID, status, reason code and optional `program_run_id`. |
| `GET /issues/{id}/comments`, Run detail and history | Return linked results only after current read checks. Existing Run cancellation remains authoritative. |

Use the authenticated workspace and loaded Issue UUID, including for
identifier routes. Validate pure UUID input without panics. Use existing
400, concealed 404, 403 and 409 conventions. Reject invalid assignments
before committing the write. Preserve comment-level denials such as guest
restrictions. Where a comment can be saved, report individual denied
mentions as blocked without revealing private target details. Never claim
delivery based solely on a successful comment save.

Use an explicit Program choice in CLI Issue create, update and assign
(e.g. a typed `program:<uuid>` selector) so fuzzy matching cannot execute
a same-named actor. Reuse comment add/list and Program lookup/result.
Extend public MCP `create_issue`, `update_issue`, `add_comment` and
`get_issue` through the same handlers and existing Program tools. Keep
write checks on discovery and invocation and preserve delegated rights.
A second public launch endpoint would allow callers to forge Issue origins.

### 2. Identify the committed action (AC01–AC04, AC07, AC15)

Compare the locked previous and final pair after existing workflow and
project resolution. Only an explicit effective change to a Program invokes
it. Respect `suppress_run` and dry runs. Keep ordinary workflow ownership
rules and cancellation of prior Agent work. Do not let a stored Program
pair turn subsequent status writes or ordinary comments into invocations.

Extend the canonical Markdown link parser in `internal/util/mention.go`
for Issue comments. Preserve code, image, visible label and reference-link
rules. Normalize UUIDs and deduplicate by type and ID. Compare the final
active target set with the preceding locked body on edits. A removed and
later reintroduced target is a new action. Honor `/note`. Use the editor's
current identity. Keep other editors and description parsing passive.
Program-only requests, including blocked ones, suppress implicit assignee
and thread fallback. Preserve explicit Agent, squad and human targets and
their independent suppressions. Keep preview, submit and deferred replay
consistent.

Use `source_kind=issue` and the Issue UUID for both `source_id` and
`issue_id`. Proposed event IDs fit the existing 255-byte limit.

| Event | Stable event ID |
| --- | --- |
| Effective assignment | `assign/<assignment-generation-uuid>` |
| Explicit comment target | `mention/<comment-uuid>/<committed-revision>/<program-uuid>` |

Record a new assignment generation on the Issue only when its effective
pair changes, including replacement through existing handoffs. Clear the
active generation on exit from Program ownership. Comparing the pair alone
would revive queued work after A to B to A. Use committed versions for
mentions and existing comment idempotency receipts for retries. Return
authorized original outcomes on replay without re-parsing edited content.
An event retry reuses its persisted identity. A new Issue create or comment
with no retry identity is a distinct action. Never use display text,
timestamps, the latest Issue revision or a per-delivery random key for
deduplication.

### 3. Share transaction and authority (AC02, AC05–AC08)

Extract the transaction-aware core of `AdmitProgramRun`. Keep the manual
wrapper and pass the existing Issue or comment transaction to the same
core, including creation and both guarded update paths. Use conflict-safe
insertion and reload by origin with target fingerprint comparison. A full
rollback inside a nested admission would discard the enclosing mutation.
Commit accepted Runs with their source write and roll back infrastructure
failures together. Persist only durable outcomes needed for retry. Emit
client notifications after commit.

Resolve the final Issue project and require one unambiguous approved
`local_directory`. For implicit selection require a single configured local
directory and validate it. Multiple directories without a trusted selection
fail closed. Never try alternatives after denial. Reuse
`resolveProgramCaller` and `verifyPrincipalsProgramExecution` checks for
each effective principal, including delegated people and Agent owner.
Validate the enabled workspace Program, pinned bytes, daemon ownership,
sharing, Bash support, directory grant, mode and fingerprint. Send no
Issue fields, comments, arguments, environment or user path to Bash.

Recheck Issue scope and the original project alongside existing checks at
claim, start, heartbeat and settlement. Serialize replacement against
start. Cancel superseded queued or claimed assignment Runs and request
cancellation for running ones through existing state transitions. Mentions
remain independent of owner changes. A stale report can never decide
another Run. Use a consistent lock order for source changes and launch.
Avoid locking an Issue after locking a Run if replacement takes the
opposite order. Test both interleavings. Keep Agent runtime lock order
unchanged.

### 4. Publish from durable terminal state (AC09–AC12)

Treat terminal, Issue-linked Runs as the durable source of pending
comments. Use a bounded query for unpublished rows, with an indexed pending
predicate and a publication marker on the Run. Drain promptly after commit
and via the startup and periodic recovery path in `cmd/server/main.go`.
This covers bulk cancellation, claim failure and expiry even without a
daemon callback. Requeue of an unused lease and a cancellation request
are nonterminal. A callback-only write would miss those other paths.

For each pending Run, verify the original workspace and Issue still
exist. Serialize publication with Issue deletion, recheck terminal state
and insert a top-level comment plus publication marker in one transaction.
Use a unique non-null Run reference on the comment. Resolve a collision
only against the same workspace, Issue and Program. A failed attempt
remains retryable without re-execution. Skip deleted parents without
recreating them or starving other rows. Ignore unlinked Runs regardless
of origin. Preserve the original author even if the Program is disabled.

Use server-only `author_type=program`, `author_id=program_id` and
`program_run_id` on the comment. Expose `program_id` and `run_id` explicitly
in the response. The full comment's `content` is serialized JSON, for
example `{"stdout":"ok","stderr":"","exitcode":0}`. Use the immutable
terminal Run as backing storage for the body and an inert marker in the
generic comment row. Project the three keys together on authorized reads.
This avoids copying output to search indexes, notifications and generic
Markdown pipelines. Keep status, reason and truncation outside the body.
Use the persisted zero, nonzero or null exitcode verbatim. Summary modes
may return a safe label with a Run reference and an explicit summary flag.
Never pass clipped JSON off as a complete result.

Apply the intersection of current Issue visibility and original Run read
rights to full and compact comments, pins, timelines, Run list/detail and
cancellation responses. Batch related lookups by workspace. Conceal
inaccessible results and prevent raw output from entering logs or live
broadcasts. Invalidate authorized queries by ID after commit. Reject forged
author or linkage fields and protect result rows from edit, replacement
and deletion, including admin edits. Ordinary JSON remains ordinary text.

Bypass user comment dispatch, steering, implicit replies, mention scans,
notification fanout and deferred reconciliation. Exclude result rows in
`capture_comment_wakeup` (migration 520) through a new migration. Skipping
the HTTP handler alone still records database wakeups. Check live updates
and replay with enabled subscriptions and an Agent assignee.

### 5. Share rendering without coupling to the Issue (AC12–AC15)

Use workspace-keyed queries and lenient schemas with `parseWithFallback`
in `packages/core`. Preserve unknown and missing fields safely. Extend
`assignee-picker.tsx` and Issue comment suggestions in `packages/views`,
scoped to supported inputs. Render Program identity in Issue lists and
detail. Keep the existing shell, localization and keyboard behavior.

In `comment-card.tsx`, branch on trusted result metadata before Markdown.
Pass validated result data and optional status and truncation metadata to
a shared view without an Issue dependency so Autopilot can reuse it later.
Use accessible disclosure controls and literal preformatted text for each
stream. Distinguish empty streams, zero, null and unavailable fields.
Malformed results stay inert. Keep management and scheduling controls out
of this component.

## Risks / Trade-offs

- Publication can lag settlement. Recovery retries durable pending rows
  after a crash. Test concurrent drains and a failed insert.
- A moved Issue could expose the old project's output. Require both read
  checks and keep secondary projections free of stream data.
- Widened actor types can hit Agent-only assumptions. Scope the new type
  to Issue assignees and result authors and test existing routes separately.

## Migration Plan

Add paired migrations after the current migration inventory. Widen
`issue_assignee_type_check` and `comment_author_type_check` preserving all
existing values, use staged validation, nullable linkage and generation
fields, and register concurrent index cleanup. Use one concurrent index
per file, no foreign keys or cascades. Preserve ordinary wakeup capture.
Regenerate sqlc and cover workspace and Issue cleanup. Existing comments
and assignments cause no historical launches.

Test upgrade and reversal on disposable data. Stop new Program Issue
writes, drain or cancel outstanding work and finish publication before
rollback. Retain expanded storage while Program assignments or result
rows exist. Guard constraint reversal against incompatible rows instead
of deleting history or converting Program identities into people.
