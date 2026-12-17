# Spec Delta

## Purpose

Let authorized workspace members manage saved Programs and read the Runs they
produced from the product UI, on the same identity and authorization the API,
CLI and public MCP already use.

## ADDED Requirements

### Requirement: Workspace Program list and discovery

The system SHALL list the workspace's Programs in the product UI with name
search, a disabled filter and pagination, showing each Program's stable ID,
name, current version and disabled state, and SHALL hide Programs the caller
may not discover.

#### Scenario: AC01 List, search and safe rendering

- **WHEN** a member opens Program management, searches by name, includes disabled entries and pages through the results
- **THEN** each entry shows the same ID, name, version and disabled state the API returns, and hidden, foreign or unauthorized Programs are absent without revealing that they exist
- **AND** malformed or unknown fields fall back to a safe rendering without a crash or a fabricated state

### Requirement: Program creation and editing

The system SHALL let an authorized manager create a Program with a name and
saved Bash and edit its name, description and script under the revision the
editor observed, rejecting blank or duplicate names, invalid or oversized
source and stale edits without partial changes.

#### Scenario: AC02 Create, edit and stale save

- **WHEN** a manager creates a Program, renames it, saves a new script and then repeats a stale save
- **THEN** the create stores one version, the edit keeps the ID and adds a new version, and the stale save is refused with the server's rejection shown and nothing partially changed
- **AND** a failed create leaves no Program, no version and no optimistic entry on screen

### Requirement: Program detail and read-only source preview

The system SHALL show a Program's detail with its metadata, current version,
digest and disabled state to authorized readers, and SHALL show the saved
source only to callers with source access, as read-only text that no client can
edit or submit.

#### Scenario: AC03 Detail and source access

- **WHEN** a manager opens a Program's detail and a member without source access opens the same Program
- **THEN** the manager sees the exact saved source read-only with its version and digest, and the other member sees the metadata without any script text in the response, the logs or the errors
- **AND** the preview offers no way to edit the source, run it from the preview, or store it in another field

### Requirement: Program disablement

The system SHALL let an authorized manager disable a Program under the observed
revision, keep it visible with its disabled state in management and history, and
prevent any new execution from it while unfinished work cannot report success.

#### Scenario: AC04 Disablement and fenced work

- **WHEN** a manager disables a Program that has queued, running and settled Runs
- **THEN** the UI shows the stored disabled state and offers no new run, queued work cannot start, running work is fenced, and earlier results stay readable
- **AND** a stale or unauthorized disable attempt changes nothing

### Requirement: Run history and result reading

The system SHALL show a Program's Run history with each Run's ID, state, pinned
version, origin, timestamps and bounded result, and SHALL let authorized callers
read a result and cancel a Run under the same rules the API applies.

#### Scenario: AC05 History, result and cancellation

- **WHEN** a member opens a Program's Run history, expands a result and cancels a queued Run
- **THEN** each Run shows the same ID, state, version and origin as the API, the result shows stdout, stderr and exit code as literal text with truncation visible, and the cancelled Run stays terminal
- **AND** Runs, results and cancellations the caller may not read or perform are absent or refused without leaking output

### Requirement: One Program identity across surfaces

The UI SHALL use the Program IDs, versions, revisions, states and results the
API, CLI and public MCP already expose, so a Program created or changed through
any of them is manageable and readable in the product without a second
identity.

#### Scenario: AC06 Cross-surface round trip

- **WHEN** a Program is created, edited, disabled and run through the API, the CLI and public MCP and then opened in the UI
- **THEN** the UI resolves the same ID, version, revision, state and result, and a change made in the UI is visible to the other surfaces on their next read
- **AND** no surface can reach a Program, Run or result the caller is not authorized for

### Requirement: Preserved client behavior and localization

The management surface SHALL reuse the existing settings navigation, layout and
localization, and SHALL leave the existing Issue pickers, mention suggestions
and result views behaving as they do today.

#### Scenario: AC07 Shared shell and locales

- **WHEN** the management surface is used next to existing Issue assignment, mention and result views in every supported locale
- **THEN** navigation, keyboard behavior and localized strings are complete and consistent, and the existing views behave as before
- **AND** no locale shows a missing, untranslated or machine-specific string

### Requirement: Client state and mutation safety

The management surface SHALL keep server data in workspace-scoped query caches,
SHALL NOT persist server data as client state, SHALL attach toasts and follow-up
work to the mutation itself, and SHALL NOT apply a create, delete or leave
optimistically.

#### Scenario: AC08 Caches and unmount-safe mutations

- **WHEN** a manager opens a create or edit dialog, submits it and closes the dialog before the server answers
- **THEN** the outcome is still reported from the mutation, the affected workspace-scoped queries are invalidated on settle, and no server record is stored as durable client state
- **AND** a failed mutation rolls back to the last server state without leaving a fabricated Program or Run on screen
