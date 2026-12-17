# Proposal

## Why

Saved Programs can already be created, run and read through the API, CLI and
public MCP, but a workspace member has no place in the product to manage them,
and a project workflow cannot hand a step to one. Without a workflow reference
the Program is only ever a manual or Issue-level action, so the reusable
executor never becomes part of an ordinary pipeline.

## What Changes

- Add a workspace Program management surface on the existing Web and desktop
  shell: named list with search, detail with a read-only script preview for
  authorized managers, create, edit, disable and per-Program Run history with
  result reading and cancellation. Reuse existing settings navigation, layout
  primitives, localization and shared client schemas.
- Let a workflow step store `handler.type = "program"` with `handler.id` set to
  a saved Program. The handler selector offers Programs like the other handler
  types and shows a read-only preview instead of an editable script. A Program
  step stores no instructions and no instruction-based routing, so a script can
  never live in a workflow field.
- Dispatch a Program step entry once through the existing handoff path, using
  the existing Program Run lifecycle, daemon claim, pinned script version and
  deduplication. The entry that assigns the Program and the entry that moves the
  issue into the step produce one Run, not two.
- Settle the step from the Run's own termination: a normal exit 0 moves the
  issue to the step's next status, a normal non-zero exit moves it to the step's
  send-back status, an abnormal end fails explicitly without moving the issue,
  and a cancelled or expired Run never advances it. Late, duplicate and
  conflicting reports cannot move an issue that has left the step.
- Keep one server-authored result comment per Issue-linked Run and add no
  comment, assignment, mention or wakeup from the transition itself.
- Preserve existing handler behavior, briefs, routing and permissions for
  agents, squads, members, project leads and creators, and keep Program
  execution free of model credentials, Agent tasks and arguments.

## Capabilities

### New Capabilities

- `program-management`: managing saved workspace Programs and reading their
  Runs from the product UI on the shared client surfaces.
- `program-workflows`: referencing a saved Program as a workflow step handler
  and settling the step from the Run's terminal outcome.

### Modified Capabilities

None.

## Impact

Go server workflow definitions, handoff validation and entry dispatch, Program
admission and settlement, new migrations and queries, the shared client schemas,
workspace settings views and workflow editor, localized strings and
documentation across locales, and their tests. This builds on
`add-program-executor` and `add-program-issue` and leaves manual Runs, Issue
assignment and mention invocation, existing handlers and Autopilot scheduling
untouched. It adds no product-facing specification management, fixed test suite,
approval layer, extra interpreter, script parameters or model involvement.
