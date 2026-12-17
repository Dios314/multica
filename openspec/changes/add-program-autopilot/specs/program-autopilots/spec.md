# Spec Delta

## Purpose

Let an Autopilot hand each of its occurrences to a saved workspace Program, in
both output modes, with exactly one Run per occurrence and no Agent fallback.

## ADDED Requirements

### Requirement: Program Autopilot assignee

The system SHALL let an Autopilot store assignee type `program` whose ID is a
Program the workspace authorizes, preserve the pair unchanged through create,
edit, reload, API and CLI round trips, and reject any assignee type it does not
know.

#### Scenario: AC01 Stored Program assignee and round trip

- **WHEN** an authorized editor creates an Autopilot with a Program assignee, reopens it, changes the Program and saves again through the API and the CLI
- **THEN** the stored Autopilot returns assignee type `program` with the same Program ID, and renaming the Program does not rebind the Autopilot
- **AND** an unknown assignee type is rejected, the server never rewrites a stored Program assignee on its own, and a Program outside the workspace cannot be stored

### Requirement: No executable text in Autopilot fields

A Program Autopilot SHALL carry no script, no runbook instructions and no
instruction-based routing, and the product SHALL offer a read-only preview of
the referenced Program instead of an editable script.

#### Scenario: AC02 Runbook replaced by preview

- **WHEN** a user selects a Program in the Assignee control and writes text into the Autopilot's description or any other field
- **THEN** the dialog offers an optional description, a read-only preview of the saved Program and a link to it, and no field accepts or submits script text
- **AND** the Run executes only the saved version of that Program, with no text taken from the Autopilot, the issue, a comment or a webhook payload

### Requirement: Save-time authority and fail-closed binding

The system SHALL verify workspace, Program, project directory, daemon and
principal authority when a Program Autopilot is saved, and SHALL fail closed
without substituting another directory, daemon, Program, version or Agent.

#### Scenario: AC03 Denied or unbindable save

- **WHEN** an editor saves a Program Autopilot while the Program is disabled or foreign, the project has no single approved directory, the daemon or its owner lacks authority, or the caller may not invoke it
- **THEN** the save is refused with a safe reason, nothing is partially stored, and no Autopilot references an unauthorized Program
- **AND** no alternative directory, daemon, Program, version or Agent is tried

### Requirement: One dispatch path for every trigger kind

Schedule, manual, webhook and API triggers SHALL dispatch a Program Autopilot
through one path that reuses the existing Program Run admission, daemon claim
and pinned script version.

#### Scenario: AC04 Unified dispatch

- **WHEN** the same Program Autopilot fires from a schedule, from Run now, from a webhook delivery and from the API trigger
- **THEN** each occurrence creates one Autopilot run that admits one Program Run through the shared admission contract, with the same pinned version and directory binding rules
- **AND** no trigger kind reaches a second dispatch path or an Agent task

### Requirement: One Run per occurrence

A replayed delivery and a repeated dispatch of the same occurrence SHALL
execute the Program at most once, and a genuinely new occurrence SHALL get its
own Run.

#### Scenario: AC05 Replay and duplicate scheduling

- **WHEN** a webhook delivery is replayed, a scheduled occurrence is dispatched twice, a manual Run now is retried with the same request key, or a process crashes between run creation and dispatch
- **THEN** the retry returns the original Autopilot run and Program Run without starting a second process, and a distinct occurrence admits its own Run
- **AND** a concurrent duplicate resolves to one winner through the existing origin-event identity

### Requirement: Webhook payload is trigger and filter only

A webhook payload SHALL decide only whether an occurrence fires and which
events pass the filter, and SHALL never reach the Program as arguments,
environment, standard input, directory or script text.

#### Scenario: AC06 Payload stays out of execution

- **WHEN** a webhook delivers a payload containing shell fragments, paths, environment-like keys and instruction text
- **THEN** the Program executes its saved script with no arguments, no payload-derived environment and no payload-derived directory, and writes one fixture marker
- **AND** the payload remains readable only as inert Autopilot run data

### Requirement: Create issue executes once

In `create_issue` mode a Program Autopilot SHALL create one issue assigned to
the Program, admit one Run for it and leave exactly one server-authored result
comment on that issue.

#### Scenario: AC07 One issue, one Run, one comment

- **WHEN** a Program Autopilot in `create_issue` mode fires once
- **THEN** one issue is created with the Program as assignee, exactly one Program Run executes for it, and exactly one result comment is published on that issue
- **AND** the same occurrence delivered again adds no second issue, Run or comment

### Requirement: Independent issue settles from the exit code

An issue no workflow governs SHALL settle from the Run's own termination: a
normal exit 0 moves it to Done, a normal non-zero exit moves it to Blocked, and
output text SHALL never decide the outcome.

#### Scenario: AC08 Exit code decides Done or Blocked

- **WHEN** one Program Autopilot occurrence ends with exit 0 while printing failure text and another ends with exit 7 while printing success text
- **THEN** the first issue moves to Done and the second to Blocked, each with its own Run record and no interpretation of either stream
- **AND** the Autopilot run records the same terminal outcome and exit code

### Requirement: Workflow-governed issue uses existing transition rules

An issue governed by a project workflow SHALL be settled only by the existing
workflow transition rules, and the Autopilot SHALL NOT advance it a second
time.

#### Scenario: AC09 No double advance

- **WHEN** a Program Autopilot creates an issue in a project whose workflow already settles Program work from the Run's outcome
- **THEN** exactly one transition moves the issue, decided by the workflow's own next and send-back targets
- **AND** the Autopilot's own Done and Blocked rule, the workflow entry and a late report together produce no second move, no second comment and no second dispatch

### Requirement: Abnormal, cancelled and expired Runs never advance

An end without a normal exit SHALL be recorded as an explicit failure, and a
cancelled or expired Run SHALL never move an issue to Done or Blocked.

#### Scenario: AC10 No advance without a normal exit

- **WHEN** a Program Autopilot's Run cannot start, is ended by a signal or a deadline, is cancelled before or during execution, or loses its lease and expires
- **THEN** the issue keeps its status, the Autopilot run and Program Run record an explicit terminal state with a safe reason and a null exit code when there was no normal exit
- **AND** no later delivery moves the issue or settles the Run again

### Requirement: Run only creates no issue and no comment

In `run_only` mode a Program Autopilot SHALL create no issue and publish no
comment, and its outcome SHALL be visible only through Autopilot run history
and run detail.

#### Scenario: AC11 Silent Program run

- **WHEN** a Program Autopilot in `run_only` mode fires and its Run reaches a terminal state
- **THEN** no issue exists and no comment is written anywhere, and the Autopilot run links the Program Run
- **AND** the Run's result stays readable only to callers authorized for both the Autopilot and the Program Run

### Requirement: Run history and detail show the Program outcome

Autopilot run history and run detail SHALL show a Program run's state,
timestamps, duration and failure reason, and SHALL render its result with the
same read-only result component the other Program surfaces use.

#### Scenario: AC12 State, time, duration and result

- **WHEN** a member opens a Program Autopilot's run history and expands one run
- **THEN** the run shows its state, start and finish time, duration and failure reason, and the result shows stdout, stderr and exit code as literal text with truncation visible
- **AND** runs, results and failure reasons the caller may not read are absent or refused without leaking output

### Requirement: No Agent fallback

A Program Autopilot SHALL never fall back to an Agent, a squad, a synthetic
Agent or a model session when the Program is unauthorized, the reference is
stale, or the executing machine is offline.

#### Scenario: AC13 Fail closed instead of substituting

- **WHEN** a Program Autopilot fires while the Program is disabled or deleted, the project directory is missing or ambiguous, the caller or trigger owner lacks authority, or no authorized machine is available
- **THEN** the occurrence records an explicit terminal outcome with a safe reason, starts no process and enqueues no Agent task
- **AND** no Agent, squad or model session executes in place of the Program

### Requirement: Pinned occurrence binding

An admitted occurrence SHALL pin the Program ID, script version, project
directory and daemon binding it was admitted with, so later edits cannot change
what runs or what an old report may decide.

#### Scenario: AC14 Binding survives later edits

- **WHEN** an occurrence is admitted and the Autopilot, the Program script, the project directory or the daemon binding changes before claim, before settlement and after settlement
- **THEN** the Run uses the pinned version and binding, and a report from an occurrence whose Autopilot no longer references that Program cannot change a later occurrence
- **AND** a genuinely new occurrence uses the new binding and its own event

### Requirement: Single result comment and inert output

Every terminal Run linked to an Autopilot-created issue SHALL yield exactly one
server-authored result comment, and the Autopilot's own settlement SHALL add no
comment, assignment, mention, wakeup or further dispatch.

#### Scenario: AC15 One comment and inert output

- **WHEN** a Program Autopilot's Run settles and the created issue moves to its settled status
- **THEN** exactly one result comment exists for that Run with the Program and the Run identified outside the body, and the settlement adds no second comment, no new assignee, no mention processing and no wakeup
- **AND** the output stays inert text that cannot trigger work on publication or replay

### Requirement: Surface parity and the MCP boundary

The API, Web, CLI and authorized public MCP SHALL use the same Program identity,
authorization and dispatch outcomes, and public MCP SHALL gain no Autopilot
write that could forge a Program origin.

#### Scenario: AC16 Same identity on every surface

- **WHEN** a Program Autopilot is created, edited, triggered and inspected through the API, the Web dialog, the CLI and authorized public MCP
- **THEN** each surface resolves the same Autopilot, Program, Run and result identity and reports the same accepted or denied outcome
- **AND** no MCP tool can create, retarget or trigger a Program Autopilot outside the same handler authorization, and a caller cannot reach a Program or Run it is not authorized for

### Requirement: Autopilot lifecycle round trip

A Program Autopilot SHALL support create, edit, reopen, detail, run history and
Run now, and a paused or archived Autopilot SHALL keep its Program binding when
it is resumed.

#### Scenario: AC17 Create, edit, reopen, detail, history, run now

- **WHEN** a user creates a Program Autopilot, edits it, closes and reopens it, opens its detail and history, pauses it, resumes it and presses Run now
- **THEN** each step shows the stored Program, its preview and its configuration, a resume keeps the binding, and Run now dispatches exactly one occurrence
- **AND** a server rejection leaves the stored Autopilot unchanged and shows no false start

### Requirement: Subscribers only for Create issue

The Autopilot dialog SHALL show subscribers only while the output mode is
`create_issue`, for Program assignees as for the other assignees.

#### Scenario: AC18 Subscriber visibility

- **WHEN** a user switches a Program Autopilot between Create issue and Run only
- **THEN** subscribers are configurable only in Create issue, and a Run only Autopilot neither shows nor submits them
- **AND** existing subscriber rows are neither lost nor applied to a Run only occurrence

### Requirement: Existing Agent and Squad autopilots unchanged

Program assignees SHALL NOT change how Agent and Squad autopilots resolve,
authorize, dispatch, meter, deduplicate, pause or report.

#### Scenario: AC19 Agent and Squad compatibility

- **WHEN** Agent and Squad autopilots are created, edited, scheduled, triggered by webhook and run now next to Program autopilots
- **THEN** each keeps its existing resolution, permissions, briefs, quota, deduplication, failure monitor and run history
- **AND** no Agent or Squad autopilot gains a Program Run, and no Program Autopilot gains an Agent task

### Requirement: Program Autopilot execution stays model-free

A Program Autopilot occurrence SHALL execute real saved Bash on an authorized
machine and SHALL create no Agent task, synthetic Agent, model request or
provider session.

#### Scenario: AC20 Real Bash, no model

- **WHEN** both output modes of a Program Autopilot are exercised end to end in an isolated environment, including their failure paths
- **THEN** the authorized machine runs only the pinned Bash, one fixture marker is written per occurrence, and no model request, Agent task or provider session occurs
- **AND** the same occurrence never executes twice under replay, retry or restart
