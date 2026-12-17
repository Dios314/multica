# Spec Delta

## Purpose

Let authorized users invoke saved workspace Programs from an Issue and
read the outcome of each linked Run in its conversation.

## ADDED Requirements

### Requirement: Explicit Program assignment

The system SHALL support the workspace Program ID with assignee type
`program` and create one Issue Run for each authorized, unsuppressed change
of assignee to a Program.

#### Scenario: AC01 Assignment and reassignment

- **WHEN** a caller creates an Issue assigned to A, changes it to Program B, clears the assignee and later assigns A again
- **THEN** each effective assignment to a Program records its type and ID and admits a distinct Run for that Program and Issue
- **AND** clearing, writing the same pair again, changing unrelated fields, a status-only change retaining the pair and a suppressed write start no Program
- **AND** a failed assignment leaves no new assignee or runnable work

#### Scenario: AC02 Replacement and late results

- **WHEN** an Issue changes hands while an earlier assignment Run is pending or executing
- **THEN** superseded pending assignment work cannot start and an old delivery cannot act for the new assignment, even after a return to the original ID
- **AND** a terminal outcome belongs only to its original Run and cannot change the current assignee, status, workflow or another Run

### Requirement: Deliberate comment invocation

An explicit structured Program mention SHALL request one invocation per
distinct target in the triggering Issue comment without changing ownership,
status or workflow. The Program SHALL never run as an implicit reply target.

#### Scenario: AC03 Comment and reply

- **GIVEN** an Issue assigned to an Agent, a person, a squad, a Program or nobody
- **WHEN** an authorized author posts a comment or reply containing `[@Bash](mention://program/<uuid>)` twice for the same ID
- **THEN** exactly one Run is admitted for that target, including when the same Program already owns the Issue
- **AND** another explicit comment is a fresh event and distinct Program IDs in one comment have independent outcomes
- **AND** the Program request alone starts no implicit Agent reply or handoff

#### Scenario: AC04 Inert text and edits

- **WHEN** a user previews a comment, writes plain @Bash, quotes the syntax in code, uses a malformed link or a /note, or puts the link in a title or description
- **THEN** no Program runs from that text
- **AND** editing a comment to introduce a new valid Program target invokes only the newly added target under the editor's authority
- **AND** retaining a link through an edit, retrying the same revision, removing a link or replying without a Program mention does not invoke it again

### Requirement: Scoped execution and disclosure

The system SHALL enforce current workspace, Issue, Program, project and
execution authority for each invocation and replay, and restrict every
result read to authorized readers of both the Run and the Issue.

#### Scenario: AC05 Denied requests and reads

- **WHEN** the caller supplies a foreign, hidden, missing or disabled target or a guest, delegated principal, editor or MCP caller lacks required access
- **THEN** no unauthorized execution occurs, blocked mentions are distinguishable from accepted ones and no hidden target details are disclosed
- **AND** a project move or access revocation cannot expose output through comments, Run history, summaries, search, live events, CLI or MCP

#### Scenario: AC06 Binding and revocation

- **WHEN** the Issue has no project or no unambiguous approved directory, the daemon or resource binding changes, the version is unavailable or a required permission is lost
- **THEN** execution fails closed at the affected boundary without substituting a path, daemon, Program or version
- **AND** stale grants and unauthorized reports cannot establish success

### Requirement: Stable Issue Run identity

Each accepted action SHALL use the existing Program Run lifecycle with a
trusted Issue event, initiating principals, exact project resource and
pinned script. Issue input SHALL never supply executable content.

#### Scenario: AC07 Repeated event delivery

- **WHEN** concurrent deliveries, reconnects or a lost acknowledgement repeat an assignment or comment event after a rename or script edit
- **THEN** authorized retries identify one original Run and version with at most one Bash start, and conflicting reuse of the event is refused
- **AND** a later genuine invocation uses its own ID and authorized version, while a rolled-back write dispatches nothing

#### Scenario: AC08 Real saved Bash

- **WHEN** assignment and mention each invoke a real saved script in an isolated project with argument-like text in Issue fields and the comment
- **THEN** the bound daemon runs only the pinned Bash with no supplied arguments or text injection and writes one fixture marker per invocation
- **AND** Program execution makes zero model calls and creates no Agent task, synthetic Agent or provider session

### Requirement: One terminal result comment

Every terminal Run linked to an Issue SHALL yield exactly one server-authored
comment on that Issue under the executing Program identity. The body SHALL
be JSON with exactly `stdout`, `stderr` and `exitcode`. Program and Run
identifiers SHALL be available outside the body.

#### Scenario: AC09 Success and failure

- **WHEN** Bash exits 0 with failure text on stderr or exits 7 with success text on stdout
- **THEN** the comments show success with 0 and failure with 7 respectively and preserve both bounded, redacted strings including empty streams
- **AND** each comment identifies the correct Program and Run after reload and remains attributable after a rename or disablement

#### Scenario: AC10 Abnormal outcomes and unlinked Runs

- **WHEN** a linked Run fails before start, is cancelled before or during execution, loses its lease after start, times out, is terminated by signal or ends due to disablement
- **THEN** its single comment reflects the terminal Run with null exitcode absent a normal exit, and a safe reason is available on the Run
- **AND** a pending cancellation or reclaimable lease alone publishes nothing
- **AND** a Run without an Issue generates no comment on any outcome

#### Scenario: AC11 Publication recovery

- **WHEN** identical or conflicting reports race cancellation, expiry, a failed comment write or a restart
- **THEN** only the winning terminal state determines the eventual comment, with one stable comment ID per linked Run
- **AND** repeated processing cannot overwrite the result, duplicate a comment, relaunch work or advance the Issue

### Requirement: Inert and immutable results

The system SHALL protect Program comments from impersonation and editing
and treat all output as passive plain text across delivery and display.

#### Scenario: AC12 Forged or recursive content

- **WHEN** streams contain mention links, commands, HTML, terminal controls, credentials, long output or apparent status instructions
- **THEN** output stays bounded and redacted with truncation visible and triggers no mention, assignment, automatic reply, wakeup, notification loop or execution on publication or replay
- **AND** clients cannot forge Program identity or Run linkage, modify or remove the result through ordinary comment writes, or turn a lookalike JSON comment into a trusted result

### Requirement: Consistent Issue clients

The API, Web, CLI and authorized public MCP SHALL use the same target
identity, authorization, dispatch outcomes and result contract while
preserving ordinary Issue behavior.

#### Scenario: AC13 Client round trip

- **WHEN** users discover a Program, assign or reassign it, post a structured mention and inspect the resulting comments through supported clients
- **THEN** each surface resolves the same workspace IDs, reports accepted or denied delivery and exposes authorized results matching the Run
- **AND** read-only MCP cannot invoke writes, write scope grants no additional user rights and ambiguous names cannot select an unintended target

#### Scenario: AC14 Web selection and result display

- **WHEN** a user selects a named Program from the Issue assignee or comment picker and later opens a result
- **THEN** the picker distinguishes Programs from other actors, submits the stable ID and reflects server rejection without showing a false start
- **AND** an accessible read-only view expands and collapses both literal streams and distinguishes zero, nonzero and null exits
- **AND** legacy, incomplete or unknown data has a safe fallback without a crash, fabricated success or active markup

#### Scenario: AC15 Existing handlers

- **WHEN** users exercise normal human, Agent and squad assignments, explicit or mixed mentions, replies, workflow handoffs and manual Program execution
- **THEN** existing handlers retain their own permissions, routing, suppression and deduplication, and mixed explicit targets each follow their own rules
- **AND** no implicit Program work, workflow transition or extra comment is introduced
