# Spec Delta

## Purpose

Let a project workflow hand a step to a saved Program and settle that step from
the Run's own termination, without changing how the other handlers work.

## ADDED Requirements

### Requirement: Program handler reference

The system SHALL let a workflow step store a handler of type `program` whose ID
is a saved workspace Program, preserve it unchanged through save, reload, API
and CLI round trips, and reject any handler type it does not know.

#### Scenario: AC09 Stored reference and round trip

- **WHEN** an authorized editor sets a step's handler to a Program, saves the workflow and reopens it through the API and the CLI
- **THEN** the stored step returns type `program` with the same Program ID, and renaming the Program does not rebind the step
- **AND** an unknown handler type is rejected, the server never rewrites a stored Program handler on its own, and public MCP gains no workflow write that could store one

### Requirement: No script in workflow fields

A Program step SHALL carry no instructions and no instruction-based routing, a
write that supplies them SHALL be refused, and the editor SHALL show a read-only
preview of the saved Program instead of an editable script.

#### Scenario: AC10 Instructions refused and preview only

- **WHEN** an editor writes instructions or instruction-based routing on a Program step, or pastes script text into any workflow field
- **THEN** the write is refused, the stored step keeps no executable text, and the editor offers only the read-only preview of the referenced Program
- **AND** the Run executes only the saved version of that Program, with no text taken from the workflow, the issue or a comment

### Requirement: One dispatch per step entry

Entering a Program step SHALL admit exactly one Program Run through the existing
handoff path, the same write SHALL NOT also admit an assignment Run, a later
re-entry SHALL be a new event, and a replayed entry SHALL return the original
Run.

#### Scenario: AC11 Entry, re-entry and replay

- **WHEN** an issue enters a Program step, leaves it, enters it again, and the entering write is delivered twice
- **THEN** each genuine entry admits one Run with its own stable event, the duplicate delivery returns the original Run without a second start, and the assignment change of the same write adds no Run
- **AND** a failed admission leaves no runnable work and no orphaned dispatch

### Requirement: Entry authority and fail-closed binding

A Program step entry SHALL verify workspace, Program, project directory, daemon
and principal authority at admission and SHALL fail closed, without
substituting another directory, daemon, Program or version, when any of them is
missing, ambiguous, disabled or unauthorized.

#### Scenario: AC12 Denied or unbindable entry

- **WHEN** an issue enters a Program step while the Program is disabled, the project has no single approved directory, the daemon or its owner lacks authority, or the caller may not invoke it
- **THEN** no Run is admitted and no process starts, the entry is recorded as an explicit blocked outcome with a safe reason that authorized readers can see, and the issue keeps the status the write set
- **AND** no alternative directory, daemon, Program or version is tried

### Requirement: Pinned entry binding

An admitted step entry SHALL pin the workflow, step status, Program ID and
script version it was admitted with, so later edits to the workflow or the
Program cannot change what runs or what an old report may decide.

#### Scenario: AC13 Binding survives later edits

- **WHEN** a Program step entry is admitted and the workflow step or the Program script changes before claim, before settlement and after settlement
- **THEN** the Run uses the pinned version and step binding, and a report from an entry whose step no longer matches the issue's current step cannot move the issue
- **AND** a genuinely new entry uses the new binding and its own event

### Requirement: Result-driven step transition

The system SHALL settle a Program step from the Run's own termination: a normal
exit 0 moves the issue to the step's next status, a normal non-zero exit moves it
to the step's send-back status, and output text SHALL never decide the outcome.

#### Scenario: AC14 Exit code decides the move

- **WHEN** one Program step's Run ends with exit 0 while printing failure text and another ends with exit 7 while printing success text
- **THEN** the first issue moves to that step's next status and the second to its send-back status, each with its own Run record and no interpretation of either stream
- **AND** when the step names no next or send-back target for that outcome, the issue does not move and the failure is recorded explicitly

### Requirement: Abnormal, cancelled and expired entries

An abnormal end without a normal exit SHALL fail explicitly without moving the
issue, a cancelled or expired Run SHALL never advance it, and repeated
cancellation or a late report SHALL NOT change a terminal outcome.

#### Scenario: AC15 No advance without a normal exit

- **WHEN** a Program step's Run cannot start, is ended by a signal or a deadline, is cancelled before or during execution, or loses its lease and expires
- **THEN** the issue stays where it is, the entry records an explicit failure or terminal state with a safe reason and a null exit code when there was no normal exit, and no later delivery moves the issue
- **AND** a terminal Run cannot be settled again or started again by a retry

### Requirement: Stale and conflicting reports

A report SHALL NOT move an issue that has left the step or whose entry is no
longer current, and a duplicate or conflicting report SHALL NOT create a second
terminal effect.

#### Scenario: AC16 Late, duplicate and conflicting reports

- **WHEN** a result arrives after a person or an agent moved the issue to another step, an identical report is retried, or a conflicting report races completion
- **THEN** the issue keeps its current status, the original terminal outcome stands, and the retry returns the stored outcome without a second transition, comment or dispatch
- **AND** the stale report is recorded against its own entry only

### Requirement: One result comment per linked Run

Every terminal Issue-linked Run SHALL yield exactly one server-authored result
comment, and the step transition SHALL add no comment, assignment, mention,
wakeup or further dispatch.

#### Scenario: AC17 Single comment and inert transition

- **WHEN** a Program step's Run settles and the issue moves to its next or send-back status
- **THEN** exactly one result comment exists for that Run with the Program and the Run identified outside the body, and the transition adds no second comment, no new assignee, no mention processing and no wakeup
- **AND** the output stays inert text that cannot trigger work on publication or replay

### Requirement: Transition through the existing status path

The transition SHALL use the existing status write path and its guards, so an
issue may only move to a status its workflow lists, a step-moved conflict is
refused, and moving into another Program step dispatches that new entry exactly
once.

#### Scenario: AC18 Guards and chained entries

- **WHEN** a Program step's outcome moves an issue into a status that is another Program step, into a status the workflow no longer lists, or into a step whose entry is already current
- **THEN** the first move admits exactly one new entry, the second is refused with the existing workflow rejection, and the third creates no second dispatch for the same entry
- **AND** the transition records the ordinary status change and its actor in the issue's activity

### Requirement: Existing handlers unchanged

Program steps SHALL NOT change how none, agent, squad, member, project lead and
creator handlers resolve, hand off, brief, route or deduplicate, and a Program
SHALL never be issued as an Agent task or a model session.

#### Scenario: AC19 Mixed workflows and no Agent work

- **WHEN** a workflow mixes Program steps with agent, squad, member, project lead and creator steps and issues move through all of them
- **THEN** each non-Program step keeps its existing resolution, permissions, brief, routing and deduplication, and Program execution creates no Agent task, synthetic Agent or provider session
- **AND** an older daemon requesting its ordinary tasks is unaffected

### Requirement: Editor selection and safe degradation

The workflow editor SHALL offer Programs in the handler selector like the other
handler types, submit the stable ID, show a read-only preview, reflect a server
rejection without a false start, and SHALL NOT save a handler it cannot
represent as a degraded value.

#### Scenario: AC20 Selector, preview and rejection

- **WHEN** a user selects a Program in the handler selector, saves and reopens the workflow, and a server rejection or an unknown handler type comes back
- **THEN** the selector distinguishes Programs from the other handlers, the reopened step shows the same Program with a read-only preview, and a rejected save leaves the stored handler unchanged
- **AND** an unrepresentable handler type is displayed safely and never saved as a degraded value
