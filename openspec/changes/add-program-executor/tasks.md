# Tasks

## 1. Program records and management API

- [x] 1.1 Add paired Program, version and Run migrations, concurrent index cleanup hooks, scoped deletion cleanup and sqlc queries. Run `make sqlc` and test clean install, baseline upgrade, unique keys, scoped cleanup and new-file reversal on disposable databases (AC01, AC02, AC06, AC15).
- [x] 1.2 Implement workspace-scoped name lookup, creation, detail, revision-checked edits and disablement via server routes. Test normalized collisions, renames, stale updates, foreign IDs and disabled references (AC01, AC03, AC04).
- [x] 1.3 Protect immutable script bytes using the server keyring. Test exact multiline round trips, unavailable keys, swapped or corrupt ciphertext, size boundaries and absence of source in summaries, logs and errors (AC02, AC03).
- [x] 1.4 Enforce manager, reader, invoker and delegated principal rules. Prove private project denial, workspace isolation and the difference between editing a resource and having machine execution authority with handler tests (AC04).

## 2. Run API and daemon protocol

- [x] 2.1 Add one transactional admission path with first-use version binding and event deduplication. Test simultaneous requests, replay after an edit, conflicting targets, rollback, distinct events and source fixtures for all four origins without installing downstream triggers (AC02, AC05, AC06).
- [x] 2.2 Expose manual launch, Run detail, history and cancellation. Exercise the real routes without an Issue, reject caller-supplied execution inputs and test stale references and revoked rights (AC03–AC05, AC11, AC14).
- [x] 2.3 Implement authenticated daemon claims, one-time start, lease checks and recovery. Test concurrent connections, owner and capability checks, lost responses, expiry before and after start, disablement, revocation and restart with a fresh service instance (AC03, AC04, AC07).
- [x] 2.4 Settle a Run atomically with bounded result fields, server-derived state and safe reasons. Test identical and conflicting submissions, wrong leases, cancellation races, late reports, malformed payloads and a failed transaction with no terminal effect (AC10–AC13).

## 3. Embedded CLI daemon and Bash

- [x] 3.1 Wire Program polling and delivery into the embedded daemon's authenticated client and lifecycle. Test with no provider configured, reconnect, graceful shutdown, stale grants and an older Agent-only client (AC07, AC09, AC15).
- [x] 3.2 Enforce the exact authorized project resource, daemon ID, canonical directory, execution mode and existing writer lock. Test missing, ambiguous, changed and invalid paths with a no-launch assertion and a valid isolated project fixture (AC04, AC08).
- [x] 3.3 Execute only the pinned Bash bytes with no arguments, a clean environment and process tree control. Test real Bash output and exit 0 and 7, misleading text, missing Bash, signals, timeout, cancellation, descendant cleanup and credential canaries (AC09–AC11).
- [x] 3.4 Bound and redact concurrent streams before transport. Test empty, exact-limit and oversized output, split secrets, invalid UTF-8, control sequences and mention-like text in stored results and logs (AC12).
- [x] 3.5 Wire cancellation checks and idempotent result delivery. Simulate a lost acknowledgement after a real execution and verify one marker write, one terminal record and no launch on replay (AC07, AC11, AC13).

## 4. Client operations

- [x] 4.1 Add the CLI command group in `cmd/multica` through the existing CLI client. Test every operation in the design table, help text, source file or stdin input, JSON results including null exitcode and non-leaking failures (AC01–AC05, AC14).
- [x] 4.2 Register public MCP tools, schemas, scope filters and dispatch through the same authorized operations. Test discovery and direct invocation under read-only and write scopes, workspace binding, revoked access and audit redaction. Preserve the existing tools and update inventory assertions (AC04, AC12, AC14, AC15).
- [x] 4.3 Check the affected API, CLI, daemon and MCP documentation and update applicable locale siblings for exposed behavior. Verify command examples and tool names against the implemented surfaces and observe the repository exception for any default-off feature (AC14).

## 5. Integration evidence

- [x] 5.1 Run an isolated server with disposable storage and a fresh embedded CLI daemon profile. Drive actual API admission, daemon claim, Bash in the authorized fixture directory and result delivery. Match the on-disk marker, version, Run ID and stored streams after reconnect. Prove zero model requests with an instrumented boundary and zero Agent tasks or provider sessions for the fixture (AC02, AC05, AC07–AC10).
- [x] 5.2 Repeat through CLI and authorized MCP against the same server. Compare persisted IDs and results across surfaces. Exercise a denied principal, wrong directory, duplicate, cancelled and expired delivery and confirm no downstream action (AC04, AC06, AC08, AC11–AC15).
- [x] 5.3 Run formatting, vet, focused Go tests and race tests for changed packages, migration checks and existing daemon, MCP and handler regressions. Run strict OpenSpec validation. Record each AC's command, observed result, fixture isolation and cleanup, versions, timings, skipped checks, baseline and relative candidate hashes (AC01–AC15).

Use explicit disposable connection strings and isolated ports, directories
and credentials for database and daemon checks. Do not reuse running
services, a default database or a personal daemon profile. Avoid real
Agent CLI discovery. Distinguish simulated fault tests from the actual
execution in 5.1. Keep runtime evidence outside versioned files.

## Workflow follow-up

- Independent verification repeats the checks against the same candidate and reports remaining coverage gaps by AC.
- Human acceptance remains separate from implementation and independent verification.
