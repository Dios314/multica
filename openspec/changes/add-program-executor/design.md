# Design

## Context

The Go server already authenticates daemons under `/api/daemon`. The CLI
daemon owns machine registration, polling, local directory locks and process
tree cleanup. Its Agent path can proceed without a matching local directory.
A Program needs a positive match and has no Agent session. Public MCP resolves
a workspace and filters write tools by token scope before invoking handlers.

## Goals / Non-Goals

- Give each invocation a stable identity from request through settlement.
  Keep the version, authority, project and origin auditable after edits.
- Keep real Bash execution in the embedded daemon. A test double can exercise
  failure paths but cannot establish successful integration.
- Keep scripts independent of trigger text. Exclude templates, parameters,
  user-selected interpreters, model providers and downstream routing rules.

## Decisions

### 1. Registry and authority

Store a workspace-scoped Program with stable UUID, display name, normalized
lookup key, creator, revision, current script version and disabled timestamp.
Trim names, reject empty or control-only names, and enforce case-insensitive
uniqueness per workspace, including disabled records. Reserve the name to
avoid silently rebinding references. Name lookup returns an ID. Only the ID
can identify the executable in a stored reference.

Keep immutable versions containing exact UTF-8 Bash bytes, SHA-256, author
and creation time. Reject blank, NUL-containing or oversized scripts before
saving. Use the server data key facility with authenticated context scoped
to workspace, Program and version. Fail closed on missing keys or integrity
errors. Never echo scripts in lists, audit logs, errors or Run records.
Only managers may request source for editing. Deliver it to the bound daemon
only for the pinned version. A rename preserves the version. A changed
script creates a new version transactionally under an expected revision.

Use the workspace resource precedent in `handler/skill.go`. Proposed defaults
are non-guest members for discovery and creation, creator or workspace
owner/admin for management. An execution also requires current permission
to use the target daemon for Bash and access to the project. Require
positive authorization from the daemon owner for Program execution in
the selected directory. Generic project visibility or the right to edit
a resource alone cannot grant machine execution. A changed version must
meet the same authorization policy. Check effective principals for delegated
requests, including the triggering user and Agent owner when applicable.
Use `projectaccess` even for administrators. Limit Run reads to authorized
workspace readers with current project and source visibility, cancellation
to the requester or a manager with project access. Apply checks on replay.

### 2. One API across clients

Follow the workspace middleware, UUID validation and scoped loaders in
`cmd/server/router.go` and `internal/handler`. Resolve all nested resources
in the authenticated workspace. Return a concealed 404 for hidden or foreign
objects, 403 for insufficient authority on visible ones, 400 for malformed
requests and 409 for disabled, stale or conflicting references. Bound request
sizes. Use snake_case JSON.

| HTTP under `/api` | CLI under `program` | Public MCP tools |
| --- | --- | --- |
| GET `/programs` with optional name filter, GET `/programs/{id}` | list, get | list_programs, get_program |
| POST `/programs`, PUT `/programs/{id}`, POST `/programs/{id}/disable` | create, update, disable | create_program, update_program, disable_program |
| POST `/programs/{id}/runs` | run | run_program |
| GET `/programs/{id}/runs`, GET `/program-runs/{id}` | runs, result | list_program_runs, get_program_run |
| POST `/program-runs/{id}/cancel` | cancel | cancel_program_run |

Create takes name and saved Bash. Updates and disablement require the
observed revision. Read scripts explicitly through manager detail access.
The CLI reads source from a file or stdin and supports JSON output. Use
`internal/cli` and `internal/publicmcp` to reach the same server operations.
Check MCP permissions at discovery and invocation, including direct calls
by name. Require write scope for every mutation, run and cancellation,
plus the underlying user's rights. Keep read tools free of script bodies
unless the caller has explicit source access. Scrub MCP audit summaries.

Manual run requests supply a project ID, a project resource ID identifying
the approved daemon directory and a caller-stable idempotency key. Forbid
inline scripts, argv, cwd, environment, identity overrides and fabricated
source events. Return the durable Run ID and pinned version. Query by ID
for state, timestamps, origin, version, result, truncation flags and reason.

### 3. Source and persistence contract

Use the Run itself as durable queued work. Store workspace, Program ID and
version, digest, initiating principals, project, resource identity and
configuration fingerprint, daemon ID, source kind, source ID, event ID,
optional issue ID, state, lease, deadlines and result. Resolve the script
version on first admission and hold it across edits and retries of delivery.

| Origin | Stable source and triggering event | Issue link |
| --- | --- | --- |
| Manual | Authenticated principal and request key shared across transports | Absent |
| Issue | Issue and assignment change or structured mention occurrence | Required for this origin |
| Workflow | Workflow step and issue entry generation | Associated issue |
| Autopilot | Automation and scheduled or explicit occurrence | Optional |

Only manual launch is exposed now. Other rows describe trusted internal
callers for later integration. Assign one canonical event identity when two
paths describe the same action. A genuine new occurrence receives a fresh
identity. On first admission validate the referenced objects and insert in
one transaction. Uniquely constrain workspace, origin, source and event.
Compare the requested target fingerprint on collision. Same request returns
the original Run, including after edits. Different target conflicts. Check
authorization before revealing a previous result. Never deduplicate distinct
events merely because they use the same Program.

### 4. Delivery and cancellation

Use authenticated Program endpoints under `/api/daemon/program-runs` for
claim, start, lease/status checks and result delivery. Wire a bounded
poller into the actual CLI daemon lifecycle and reuse its authenticated
client, workspace registration and shutdown. Check daemon ownership and
workspace binding as in `handler/daemon.go`. Require explicit Bash support
without selecting a provider or creating an Agent. Old clients continue
to see only their original tasks.

- Claim a queued row conditionally under lock. Bind a finite lease to
  daemon, Run, claim ID and a secret token. An identical claim request
  returns its live grant, never a second Run. Store no plaintext token
  in logs or user views. Recheck current permissions, enabled Program,
  pinned version integrity and resource identity before delivery and start.
- Before spawning, atomically consume the lease's start permission once.
  The daemon tracks in-flight Run IDs. A replay cannot authorize another
  spawn. Reclaim only work known never to have started, with a new lease
  that invalidates the old one. After an uncertain start, expire the Run
  with a reason. Blind replay could repeat Bash side effects.
- During execution poll for cancellation and renew within a fixed execution
  deadline. Stop the process tree on deadline, cancellation, shutdown or lost
  authority. Disablement prevents new starts and fences unfinished work.
  Recheck on settlement. Cancel and complete compete for one terminal write.
- Persist one terminal result and a digest of its normalized payload
  atomically. A matching authorized replay returns the stored outcome.
  Reject conflicting, wrong-daemon, revoked or stale reports. Expired and
  cancelled Runs stay terminal across restart. No event can advance twice.

### 5. Execution and results

Resolve the exact `local_directory` using `daemon/local_directory.go`.
Validate the real path and mode again at launch. Use the existing path
mutex for Direct execution and respect worktree isolation when configured.
Fail on missing, ambiguous, inaccessible, changed or unsupported resources.
Never substitute another checkout, home directory or daemon cwd.

Run a trusted Bash executable non-interactively with startup files disabled,
the saved script as data and no caller arguments. Use a fresh allowlisted
environment, private temporary home and temporary directory, trusted PATH,
closed unrelated descriptors and no Agent workspace injection. Exclude
platform tokens, provider settings, shell startup overrides and credentials.
Use `daemon/processtree` for bounded shutdown. Enforce finite script,
wall-time and per-stream byte limits with boundary tests. Drain both streams
concurrently, redact known secrets before truncation or persistence, handle
split writes and invalid UTF-8, and bound the server payload independently.
Treat output as inert text throughout CLI, MCP, history and future rendering.

The result object always has `stdout`, `stderr` and `exitcode`. Store state,
reason and truncation flags alongside it. The server derives success from a
normal exit 0 and failure from any normal nonzero exit. For startup errors,
signals, timeout, cancellation or lost execution without a normal exit,
use null and a safe reason. Never infer a status from text or a client
success flag. Downstream consumers must verify current source and terminal
state before acting. No consumer is installed here.

## Risks / Trade-offs

- Saved Bash has the operating system rights of its executor. Restrict
  authorship and machine use, isolate credentials and test only on disposable
  resources. Environment filtering alone cannot sandbox hostile code.
- A disconnect after spawn can leave an unknown external effect. Prefer a
  visible expired outcome over automatic re-execution.
- Output may include sensitive project content. Restrict reads, mask known
  secrets and keep raw streams out of diagnostics. Redaction cannot recognize
  every possible secret.

## Migration Plan

Add paired migrations for Programs, immutable versions and Runs. Follow
the actual migration list, avoid foreign keys and cascades, build each
index concurrently in its own file, register concurrent build cleanup in
`cmd/migrate` and include scoped deletion cleanup. Regenerate sqlc and keep
the existing lock order. Add no rows for existing handlers. Test upgrade
and reversal of the new files only on disposable data. Stop new claims and
drain or cancel open Runs before rolling back an application version. Retain
history when disabling execution.
