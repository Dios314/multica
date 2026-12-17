# Spec Delta

## Purpose

Run the repository's continuous integration, mobile verification and
migration-number checks for both integration branches, with comparison
baselines, re-check targets and statuses isolated per branch.

## ADDED Requirements

### Requirement: Both integration branches are covered

The CI, mobile verification and migration-number workflows SHALL run for pushes
and pull requests on both `main` and `dev`, and SHALL keep their existing path
filters unchanged.

#### Scenario: AC21 dev joins the main CI

- **WHEN** a commit is pushed to `dev` and a pull request is opened against `dev`
- **THEN** the CI, mobile verification and migration-number workflows trigger for both, with the same scope selection the existing path filters define
- **AND** pushes and pull requests on `main` keep their current behavior, and no path filter is widened or narrowed

### Requirement: Per-branch migration-number baseline

The migration-number check SHALL compare a pull request against its own base
branch, re-check only the open pull requests of the branch that gained a
migration, and post its commit status per branch.

#### Scenario: AC22 Baseline, re-check target and status isolated

- **WHEN** `main` gains a migration number that a pull request into `dev` also uses, and `dev` gains one that a pull request into `main` uses
- **THEN** each pull request is checked against its own base, a collision on one branch does not fail a pull request into the other, and the sweep re-checks and posts statuses only for the branch that gained the migration
- **AND** a stale green status on one branch is not reused for the other

### Requirement: Patch integration is verified and applied once

The pre-staged dev CI patch SHALL be integrated by exporting it from its
worktree, verifying its digest, checking that it applies, and applying it
exactly once.

#### Scenario: AC23 Digest, check and single application

- **WHEN** the integration session exports the staged patch and applies it to the Program worktree
- **THEN** the exported patch's SHA-256 matches the recorded digest, `git apply --check` succeeds before anything is written, and an already-applied patch is not applied a second time
- **AND** a digest mismatch or a failed check stops the integration without leaving a partially applied candidate

### Requirement: Script and workflow verification

The integrated candidate SHALL be verified by re-running the repository script
tests and the workflow lint, and SHALL record the tool versions the checks
require.

#### Scenario: AC24 Script tests and workflow lint

- **WHEN** the integrated candidate is verified
- **THEN** the repository script tests pass on a Git version that supports the merge-tree write mode they require, and the workflow lint reports no finding on the changed workflows
- **AND** a missing tool or an unsupported Git version is recorded as an unmet prerequisite with the exact command and observed output, never as a passing check
