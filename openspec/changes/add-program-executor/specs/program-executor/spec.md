# Spec Delta

## Purpose

Let workspace members reuse a saved Bash Program in an approved project
directory and retrieve the result of the exact version that ran.

## ADDED Requirements

### Requirement: Workspace Program registry

The system SHALL provide authorized creation, name lookup, listing,
detail, editing and disablement of Programs with stable workspace-scoped
IDs and immutable script versions.

#### Scenario: AC01 Name and identity

- **WHEN** a member creates a named Program, searches by name, reads it by ID and renames it
- **THEN** discovery and detail identify the same Program, and a rename preserves its script version
- **AND** blank names and duplicate normalized names in one workspace are rejected while another workspace can use the same name independently

#### Scenario: AC02 Safe storage and version selection

- **WHEN** a manager saves multiline Bash, starts a Run, edits the script before claim and starts another Run
- **THEN** the first Run uses the original bytes and version and the second uses the new ones, with both records still traceable after restart
- **AND** blank, invalid or oversized source and stale edits fail without partial changes
- **AND** stored source is encrypted, authorized editing preserves the exact bytes and lists, logs, errors and Run payloads do not reveal source

#### Scenario: AC03 Disablement and broken references

- **WHEN** a Program is disabled or a stored reference points to a missing Program or unavailable script version
- **THEN** no new execution uses that reference, queued work cannot start, unfinished disabled work cannot report success and previous terminal history remains accessible to authorized readers
- **AND** neither the latest script nor another Program with a similar name can substitute for a missing version

### Requirement: Authority at every boundary

The system SHALL verify workspace, Program, project, principal and machine
authority for each operation, including repeated calls. Source access and
execution permission SHALL be checked separately.

#### Scenario: AC04 Isolation and revocation

- **WHEN** a guest, unauthorized editor, delegated actor or cross-workspace caller tries to manage, run, read results or cancel without the required rights
- **THEN** the operation is denied without leaking hidden records, scripts or output or changing the target
- **AND** a private project remains inaccessible to a nonmember even with workspace administration rights
- **AND** revocation before claim, start, result submission or replay prevents the affected action, including with a previously valid lease or key

### Requirement: Shared invocation identity

The system SHALL persist a Run with its initiating identity, workspace,
Program ID, script version, project, daemon directory binding and stable
source event. Issue linkage SHALL be optional. Only saved Bash may execute.

#### Scenario: AC05 Manual execution and future origins

- **WHEN** a manual request without an Issue is admitted
- **THEN** the Run is queryable by ID and in Program history with its origin, target and version intact
- **AND** the same admission contract can represent an Issue assignment or structured mention, Workflow step entry and Autopilot occurrence using trusted source identities, including an occurrence without an Issue
- **AND** public requests cannot spoof those origins, supply an interpreter, arguments, environment, directory path or inline script, or turn text into executable input

#### Scenario: AC06 Trigger deduplication

- **WHEN** two requests for the same event race or a response is lost and the caller repeats the event after an edit
- **THEN** one durable Run and one dispatch exist with the original version, and the caller receives the original ID
- **AND** reuse for a different target conflicts, a distinct event can run again and failed admission leaves no orphaned dispatch

### Requirement: Exclusive daemon execution

Only an authenticated, authorized CLI daemon with Bash support SHALL be
able to claim and execute the pinned script in the approved project
directory. No Agent task or model session SHALL be required.

#### Scenario: AC07 Exclusive claim and recovery

- **WHEN** simultaneous claims, duplicate delivery and a reconnect compete for a Run
- **THEN** only the bound daemon can receive a live grant, one start is permitted and a repeated claim cannot start a second process
- **AND** an expired unstarted grant is fenced before another claim, while an uncertain started Run cannot automatically execute again
- **AND** pending work, current leases and settled history survive a server restart

#### Scenario: AC08 Project directory resolution

- **WHEN** the selected resource is absent, ambiguous, invalid, inaccessible, changed, bound to another machine or requests an unsupported mode
- **THEN** execution fails closed with no process launch or fallback directory
- **AND** a valid Direct directory observes its existing writer lock and a request for worktree isolation cannot run in place

#### Scenario: AC09 Real Bash without a model

- **GIVEN** an isolated project with a unique fixture and an authorized embedded CLI daemon with no model credentials
- **WHEN** the server admits a saved Bash script that reads the fixture and writes a unique marker
- **THEN** the daemon actually claims and runs it once in the selected project directory, and the server returns the persisted marker output and version after reconnect
- **AND** the process has no caller arguments, inherited platform or model secrets, injected shell startup settings or Agent session files
- **AND** the execution makes zero model calls and creates no Agent task, synthetic Agent or provider session

### Requirement: Deterministic result semantics

Every settled Run SHALL expose a result containing plain-text `stdout`,
plain-text `stderr` and integer or null `exitcode`. The server SHALL use
the actual termination outcome to classify the Run and store abnormal
reasons separately.

#### Scenario: AC10 Normal exits and misleading output

- **WHEN** real Bash exits 0 while printing failure text on stderr or exits 7 while printing success text on stdout
- **THEN** the first Run succeeds with 0 and the second fails with 7, preserving separate streams even when empty
- **AND** neither text, embedded JSON nor a caller-supplied verdict changes the outcome

#### Scenario: AC11 Abnormal execution and cancellation

- **WHEN** Bash cannot start, the directory fails after admission, a signal ends execution, the deadline expires or a queued or running Run is cancelled
- **THEN** the Run ends without success, has a safe reason and a null exitcode when there was no normal exit
- **AND** a queued cancellation prevents start, timeout and running cancellation stop the process tree, and repeated cancellation cannot change a terminal result

#### Scenario: AC12 Bounded inert output

- **WHEN** both streams contain long text, credential markers split across writes, control characters, markup or mention-like text
- **THEN** returned and stored text is bounded and redacted, truncation is visible, streams remain distinguishable and exit classification is unchanged
- **AND** no output is interpreted as a command, assignment, mention or new trigger, and raw sensitive data stays out of logs

### Requirement: Single terminal outcome

The system SHALL accept one authorized terminal result per Run and reject
stale or conflicting delivery without creating further work.

#### Scenario: AC13 Duplicate, late and conflicting reports

- **WHEN** an identical result is retried after a lost response or a conflicting report races completion, cancellation or expiry
- **THEN** identical authorized retries return the stored outcome, one terminal write wins and no competing payload can overwrite it
- **AND** a stale lease, cancelled Run, expired Run or earlier source event cannot advance another Run or cause a second terminal effect

### Requirement: Consistent client access and compatibility

The API, CLI and authorized public MCP SHALL expose equivalent management,
launch, cancellation and query operations under the same access rules.
Existing clients and handlers SHALL retain their behavior.

#### Scenario: AC14 API and client round trip

- **WHEN** authorized callers create, find, inspect, edit, run, list Runs, read a result, cancel and disable through the API, CLI and MCP
- **THEN** each surface resolves the same IDs, versions, statuses and result fields and enforces the same workspace and project checks
- **AND** read-only MCP credentials neither discover nor invoke write, execution or cancellation tools, and write scope cannot elevate the caller

#### Scenario: AC15 Existing handlers and scope

- **WHEN** existing Agent, squad and human handlers operate alongside Programs or an older daemon requests its ordinary tasks
- **THEN** behavior and response compatibility are preserved and no Program is issued as an Agent task
- **AND** manual execution creates no Issue, comment, Workflow movement or Autopilot action
