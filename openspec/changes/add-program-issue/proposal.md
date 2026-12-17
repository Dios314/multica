# Proposal

## Why

An authorized member can already run a saved Program manually. They need to
assign an Issue to it or request a single run in a comment, then see the
outcome on the Issue without triggering another conversation or execution.

## What Changes

- Support a named workspace Program as an explicit Issue assignee on
  creation and reassignment. Dispatch once per effective assignment.
- Recognize a structured Program mention in an Issue comment. Preserve
  ownership and workflow, and keep all Issue text out of the saved Bash.
- Reuse the existing Program authorization, versioned Run, daemon and
  cancellation paths. Bind each trigger to the Issue's approved project
  environment and preserve its identity through retries.
- Publish one read-only Program comment per terminal Issue-linked Run,
  including unsuccessful outcomes. Expose the Program ID, Run ID and
  three-field JSON result. Keep unlinked Runs out of Issue conversations.
- Extend the existing API, CLI, public MCP and Web Issue selectors. Provide
  a shared, collapsible plain-text result view.

## Capabilities

### New Capabilities

- `issue-programs` covers explicit Program invocation from Issues and the
  return of a linked Run's result to its Issue.

### Modified Capabilities

None.

## Impact

Issue and comment handlers, persistence, Program admission and settlement,
authorized client adapters, shared client schemas and views, tests and
localized documentation. This builds on `add-program-executor` and leaves
manual Runs and existing human, Agent and squad behavior intact. Workspace
management UI, Workflow handlers, automatic transitions and Autopilot
integration remain outside this change.
