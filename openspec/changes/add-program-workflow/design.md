# Design

## Context

`add-program-executor` and `add-program-issue` already provide the Program
registry, versioned encrypted scripts, the Run lifecycle with daemon leases,
the CLI and public MCP surfaces, Issue assignment and mention admission, and
one durable result comment per Issue-linked Run. The server exposes
`GET/POST /api/programs`, `GET/PUT /api/programs/{id}`,
`POST /api/programs/{id}/disable`, `POST /api/programs/{id}/runs`,
`GET /api/programs/{id}/runs`, `GET /api/program-runs/{id}` and
`POST /api/program-runs/{id}/cancel`, but the client only binds
`listPrograms`; there is no management surface, no Run history view and no
workflow integration.

A project workflow stores its steps as one JSONB array in `issue_workflow`,
each step carrying `handler {type, id}`, `instructions`, `next_status_key`,
`back_status_key` and `route_by_instructions`. Handler types today are `none`,
`agent`, `squad`, `member`, `project_lead` and `creator`. Entering a step
resolves the handler in `applyIssueWorkflow`, rewrites the assignee pair and
lets the existing run predicate decide whether work starts. Nothing advances a
status automatically: an agent moves the issue itself, and the server only
supplies the next and send-back targets. Program admission already keys on
`(workspace_id, source_kind, source_id, event_id)` and accepts
`source_kind = 'workflow'`; the Issue write hook admits `assign/<generation>`
Runs whenever the assignee pair changes.

## Goals / Non-Goals

- Give the product a Program management surface and a workflow handler that
  settles a step from the Run's own termination.
- Keep one Run, one comment and one transition per step entry, through
  retries, restarts, cancellation and expiry.
- Do not change resolution, permissions, briefs, routing or deduplication of
  the existing handlers, and never issue a Program as Agent work.

## Decisions

### 1. Management surface on the shared settings shell (AC01–AC08)

Register a Programs entry in `packages/views/settings/components/settings-page.tsx`
next to the other workspace entries and build the list, detail, create, edit,
disable and Run history views in `packages/views`, following the skills and
autopilots pages for list, dialog and detail shape and the settings layout
primitives for cards and rows. Both Web and desktop get it through the shared
views; no new route, overlay or platform wiring.

Add the missing client bindings in `packages/core/api/client.ts` for create,
update, disable, run listing, run detail and cancel, parsed with lenient Zod
schemas through `parseWithFallback`, and keep `programKeys` workspace-scoped.
Reuse `usePrograms` for the list and add detail and run queries. The detail
view requests source only when the caller may read it and renders it read-only;
the list never requests source. Mutations attach toasts and follow-up work to
the mutation itself, invalidate on settle, and never create or delete
optimistically. New strings go into the existing locale catalogs for every
locale.

Alternative considered: a standalone Programs route outside settings. Rejected
because the entry registry already gives navigation, permission scoping and
both shells for free.

### 2. `program` as a concrete handler type (AC09, AC10, AC19, AC20)

Add `HandlerProgram = "program"` in `internal/issueworkflow`. Treat it as a
concrete type: `NormalizeHandoff` keeps its ID, `HandsOff` reports true,
`ValidateHandoff` requires an ID and accepts it, and `RoutesWork` stays limited
to agent and squad so instruction-based routing keeps its current meaning. A
Program step stores no instructions and no `route_by_instructions`: the write
path rejects both instead of dropping them, so script text can never be parked
in a workflow field. `validateHandoffHandler` validates the pair through the
existing `validateAssigneePair` program case, so a referenced Program must
exist in the workspace and be discoverable by the writer.

The brief and editor treat a Program step as a machine step: no step
instructions are rendered, no status commands are offered to an agent, and the
editor shows a read-only preview of the referenced Program instead of a script
field. The CLI accepts an explicit `program:<uuid>` selector for
`workflow handoff set` and prints the stored type and ID; fuzzy name matching
cannot select a Program. Public MCP keeps its existing Program tools and gains
no workflow write.

The client adds `program` to `IssueWorkflowHandlerType` and to the known
handler set in the lenient schema, so only genuinely unknown types degrade for
display. A client that cannot represent a handler type must not save a
degraded value; the server never rewrites a stored Program handler on its own
and returns the stored steps so a client can detect the loss.

### 3. Durable step entry and single dispatch (AC11, AC13)

Add a `program_workflow_entry` row created inside the issue write transaction
when an issue enters a Program step: workspace, issue, workflow, status key,
Program ID, an entry generation UUID, state, safe reason, the admitted Run and
a pending-transition marker. Admission reuses `AdmitProgramRunWithQueries`
with `source_kind = 'workflow'`, `source_id` = issue UUID,
`event_id = 'workflow/' + <entry-generation>`, the issue's project and single
approved `local_directory` resource, and the triggering actor's principals.

The entry, not the assignee pair, decides dispatch. The Issue write hook must
skip its `assign/<generation>` admission when the write is a Program handoff,
while still fencing a superseded Program assignment generation. An issue that
already carries the same Program pair and enters the step again still gets a
new entry. A replayed entry write returns the original Run through the existing
origin unique key; a genuine re-entry gets a fresh generation.

Leaving the step fences its entry: the entry stops being current, its queued
and claimed Runs are cancelled and running ones get a cancellation request
through the existing transitions.

Alternative considered: reuse the assignment generation as the event identity.
Rejected because a status-only re-entry with an unchanged pair would then
dispatch nothing, and the assignment path would double-dispatch on the writes
that do change the pair.

### 4. Fail-closed admission without blocking the move (AC12)

An entry that cannot be admitted — disabled Program, missing or ambiguous
directory, daemon or owner authority, missing principal rights, unavailable
version — records a blocked entry with a safe reason and admits nothing. The
status write itself still succeeds, exactly as it does today when a handoff
target is retired, so an ordinary workflow move is never held hostage to
Program readiness. No alternative directory, daemon, Program or version is
tried, and the blocked reason reveals no private target details.

Alternative considered: roll the status write back like an invalid assignment.
Rejected because it would turn a machine-binding problem into a failed issue
move and would differ from every other handler.

### 5. Settlement drives the transition (AC14–AC18)

A workflow-sourced Run settles through the same terminal paths as today:
result delivery, cancellation, claim failure, disablement, expiry and the
periodic recovery sweep. Each terminal path marks the entry pending, and a
durable drain — started after settlement and repeated by the existing startup
and periodic recovery — applies the transition under the issue-then-run lock
order the publication path already uses.

The drain re-reads the issue, the entry and the workflow. It moves the issue
only when the issue still sits on the entry's step and the entry is current:

| Terminal outcome | Move |
| --- | --- |
| Normal exit 0 | The step's next status, resolved as the workflow already resolves it |
| Normal non-zero exit | The step's send-back status |
| No normal exit (start failure, signal, deadline, lost lease) | None; explicit failure on the entry |
| Cancelled or expired | None |
| No configured target for that outcome | None; explicit failure on the entry |

Streams never decide. The move reuses the existing status write path and its
guards, so a status the workflow no longer lists is refused, a step-moved
conflict is refused, and the ordinary activity entry records the change with
the Program as its actor. Moving into another Program step creates exactly one
new entry; the transition never re-dispatches the entry it came from and never
publishes a second comment. The result comment stays the single
server-authored comment of the existing publication path.

A report that arrives after the issue left the step, a duplicate report and a
conflicting report all resolve against the entry: the original terminal
outcome stands, the retry returns it, and nothing moves the issue twice.

### 6. Client and CLI round trip (AC06, AC09, AC20)

The handler picker gains a Programs section built from the existing Program
list query, keeping the current sections, keyboard behavior and stable-ID
submission. Selecting a Program shows name, version and disabled state, plus a
read-only source preview only when the caller has source access. Instructions
and routing controls stay hidden for a Program step and are never sent. A
server rejection is shown without a false start. The CLI round-trips the same
typed selector, and the API returns the stored handler verbatim.

## Risks / Trade-offs

- A blocked entry parks the issue on the step → The entry records an explicit
  blocked reason that authorized readers see; no silent execution and no
  fallback.
- A user-authored board that routes a Program's next status back into a Program
  step dispatches again → That is the configured pipeline; each entry is
  visible in Run history and cancellable, and the transition only ever moves to
  a status the workflow lists.
- An older client degrades an unknown handler type to `none` and could drop a
  stored Program handler on save → The server never coerces a stored handler,
  rejects unknown types, and returns the stored steps; supported clients round
  trip the type, and a regression test covers an unchanged Program step.
- Late reports could move an issue someone else already moved → The entry
  binding plus the existing step-moved guard fence it; interleaving tests
  cover report-after-move, duplicate and conflicting deliveries.
- New lock order between entry, issue and Run → Follow the publication path's
  issue-then-run order and test both interleavings with assignment fencing.
- Transition and publication can lag settlement → Both are durable pending
  drains retried after restart, never callback-only writes.

## Migration Plan

Add paired migrations after the current inventory for the entry table, its
lookup and pending indexes and scoped cleanup: one concurrent index per file,
no foreign keys or cascades, cleanup registered in `cmd/migrate`. Regenerate
sqlc. No backfill: existing workflows, steps and Runs are untouched, and a
step only becomes a Program step when an editor saves one. Test upgrade and
reversal on disposable data. To roll back an application version, stop new
entries, drain or cancel outstanding workflow Runs, finish pending transitions
and publication, then reverse the new files while retaining Run history.
