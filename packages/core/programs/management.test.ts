// @vitest-environment node
import { describe, expect, it } from "vitest";
import { parseWithFallback } from "../api/schema";
import {
  EMPTY_LIST_PROGRAM_RUNS_RESPONSE,
  EMPTY_PROGRAM_DETAIL,
  EMPTY_PROGRAM_RUN,
  ListProgramRunsResponseSchema,
  ProgramDetailSchema,
  ProgramRunSchema,
} from "../api/schemas";
import { programKeys } from "./queries";

describe("Program management schemas", () => {
  it("parses a detail payload and keeps the source only when it is present", () => {
    const parsed = parseWithFallback(
      {
        id: "prog-1",
        workspace_id: "ws-1",
        name: "Lint",
        current_version: 2,
        revision: 4,
        source_sha256: "a".repeat(64),
        source_bytes: 12,
        script: "echo hi\n",
      },
      ProgramDetailSchema,
      EMPTY_PROGRAM_DETAIL,
      { endpoint: "GET /api/programs/{id}" },
    );
    expect(parsed).toMatchObject({ id: "prog-1", current_version: 2, revision: 4, source_bytes: 12 });
    expect(parsed.script).toBe("echo hi\n");

    const withoutSource = parseWithFallback(
      { id: "prog-1", name: "Lint", current_version: 2, revision: 4 },
      ProgramDetailSchema,
      EMPTY_PROGRAM_DETAIL,
      { endpoint: "GET /api/programs/{id}" },
    );
    expect(withoutSource.script).toBeUndefined();
    expect(withoutSource.source_sha256).toBe("");
  });

  it("falls back safely on an old or malformed detail payload", () => {
    const parsed = parseWithFallback(
      { id: "prog-old", current_version: "two", disabled_at: 42, extra: true },
      ProgramDetailSchema,
      EMPTY_PROGRAM_DETAIL,
      { endpoint: "GET /api/programs/{id}" },
    );
    expect(parsed).toMatchObject({ id: "prog-old", current_version: 0, revision: 0, disabled_at: null });
  });

  it("parses runs leniently, including unknown states, null exits and truncation", () => {
    const parsed = parseWithFallback(
      {
        runs: [
          {
            id: "run-1",
            program_id: "prog-1",
            program_version: 3,
            source_kind: "workflow",
            event_id: "workflow/abc",
            state: "succeeded",
            stdout_truncated: true,
            result: { stdout: "out", stderr: "", exitcode: 0 },
          },
          {
            id: "run-2",
            program_id: "prog-1",
            state: "future_state",
            result: { stdout: "x", stderr: "y", exitcode: null },
          },
          { program_id: "prog-1" },
        ],
        total: 3,
      },
      ListProgramRunsResponseSchema,
      EMPTY_LIST_PROGRAM_RUNS_RESPONSE,
      { endpoint: "GET /api/programs/{id}/runs" },
    );
    expect(parsed.runs).toHaveLength(2);
    expect(parsed.runs[0]).toMatchObject({
      id: "run-1",
      program_version: 3,
      source_kind: "workflow",
      state: "succeeded",
      stdout_truncated: true,
      result: { stdout: "out", stderr: "", exitcode: 0 },
    });
    expect(parsed.runs[1]).toMatchObject({ id: "run-2", state: "future_state" });
    expect(parsed.runs[1]?.result.exitcode).toBeNull();
  });

  it("keeps a malformed run body readable as the empty run", () => {
    const parsed = parseWithFallback("not-an-object", ProgramRunSchema, EMPTY_PROGRAM_RUN, {
      endpoint: "GET /api/program-runs/{id}",
    });
    expect(parsed.id).toBe("");
    expect(parsed.result).toEqual({ stdout: "", stderr: "", exitcode: null });
  });

  it("keeps Program query keys workspace-scoped and separated by view", () => {
    expect(programKeys.detail("ws-1", "prog-1")).not.toEqual(programKeys.detail("ws-2", "prog-1"));
    expect(programKeys.detail("ws-1", "prog-1", true)).not.toEqual(programKeys.detail("ws-1", "prog-1", false));
    expect(programKeys.runs("ws-1", "prog-1", { limit: 10, offset: 0 })).not.toEqual(
      programKeys.runs("ws-1", "prog-1", { limit: 10, offset: 10 }),
    );
    expect(programKeys.run("ws-1", "run-1")).not.toEqual(programKeys.run("ws-2", "run-1"));
  });
});
