# Proposal

## Why

A workspace needs one named Bash script that authorized callers can run in a
project and inspect later. A durable Run must identify the exact script and
trigger even when the Program changes or a delivery repeats.

## What Changes

- Add workspace Programs with name lookup, versioned script storage,
  management permissions and disablement.
- Provide an API for management, execution, cancellation and result lookup.
  Expose the same authorized operations through the CLI and public MCP.
- Let an authorized CLI daemon claim a Run, execute the saved Bash in the
  approved project directory and deliver bounded, redacted results. Require
  real execution with no Agent task, model session or model credentials.
- Give manual callers and future Issue, Workflow and Autopilot triggers one
  source identity, deduplication rule and result contract. Issue linkage is optional.

## Capabilities

### New Capabilities

- `program-executor` covers reusable workspace Programs and the lifecycle of
  their Runs across the API, daemon, CLI and MCP.

### Modified Capabilities

None.

## Impact

Go server routes, storage and migrations, the embedded daemon, CLI commands,
public MCP and their tests. Preserve existing handlers and Agent claims.
This change introduces no Web interface, Issue assignment, mention processing,
comments, Workflow routing or Autopilot scheduling. It adds no product-facing
specification, fixed test suite, approval layer or additional interpreter.
