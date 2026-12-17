// @vitest-environment node
import { describe, expect, it } from "vitest";
import { parseWithFallback } from "../api/schema";
import {
  CommentSchema,
  CommentTriggerPreviewSchema,
  EMPTY_COMMENT,
  EMPTY_LIST_PROGRAMS_RESPONSE,
  IssueSchema,
  IssueTriggerPreviewSchema,
  ListProgramsResponseSchema,
  TimelineEntriesSchema,
  EMPTY_TIMELINE_ENTRIES,
} from "../api/schemas";
import { programKeys } from "./queries";
import type { CommentTriggerPreview } from "../types";

describe("Program core schemas and workspace keys", () => {
  it("parses Program list summaries leniently without failing on malformed items or unknown kinds", () => {
    const parsed = parseWithFallback(
      {
        programs: [
          {
            id: "prog-1",
            workspace_id: "ws-1",
            name: "LintCheck",
            kind: "bash",
            current_version: 2,
            revision: 3,
          },
          {
            id: "prog-future",
            name: "FutureKind",
            kind: "python_v2",
            current_version: "bad-number",
            disabled_at: 12345,
          },
          { name: "missing-id-dropped" },
        ],
        total: 2,
      },
      ListProgramsResponseSchema,
      EMPTY_LIST_PROGRAMS_RESPONSE,
      { endpoint: "GET /api/programs" },
    );

    expect(parsed.programs).toHaveLength(2);
    expect(parsed.programs[0]).toMatchObject({
      id: "prog-1",
      name: "LintCheck",
      kind: "bash",
      current_version: 2,
      revision: 3,
      disabled_at: null,
    });
    expect(parsed.programs[1]).toMatchObject({
      id: "prog-future",
      kind: "python_v2",
      current_version: 0,
      disabled_at: null,
    });
  });

  it("handles legacy and malformed payloads for Comment, Timeline, Issue and Previews", () => {
    // Legacy comment without any Program fields still parses cleanly.
    const legacyComment = parseWithFallback(
      {
        id: "c-1",
        issue_id: "iss-1",
        author_type: "member",
        author_id: "u-1",
        content: "hello",
        type: "comment",
        parent_id: null,
        created_at: "2026-01-01T00:00:00Z",
        updated_at: "2026-01-01T00:00:00Z",
      },
      CommentSchema,
      EMPTY_COMMENT,
      { endpoint: "GET /api/issues/:id/comments" },
    );
    expect(legacyComment.id).toBe("c-1");
    expect(legacyComment.program_id).toBeUndefined();
    expect(legacyComment.program_result).toBeUndefined();

    // Malformed program_result falls back to undefined without blanking the comment.
    const malformedProgramComment = parseWithFallback(
      {
        id: "c-2",
        issue_id: "iss-1",
        author_type: "program",
        author_id: "prog-1",
        program_id: "prog-1",
        run_id: "run-1",
        program_run_id: "run-1",
        program_result: "not-an-object",
        content: '{"stdout":"ok","stderr":"","exitcode":0}',
        type: "comment",
        parent_id: null,
        created_at: "2026-01-01T00:00:00Z",
        updated_at: "2026-01-01T00:00:00Z",
      },
      CommentSchema,
      EMPTY_COMMENT,
      { endpoint: "GET /api/issues/:id/comments" },
    );
    expect(malformedProgramComment.id).toBe("c-2");
    expect(malformedProgramComment.program_run_id).toBe("run-1");
    expect(malformedProgramComment.program_result).toBeUndefined();

    // Timeline entry with unknown future Program run state preserves safe metadata.
    const timeline = parseWithFallback(
      [
        {
          type: "comment",
          id: "c-3",
          actor_type: "program",
          actor_id: "prog-1",
          program_id: "prog-1",
          run_id: "run-3",
          program_run_id: "run-3",
          content: '{"stdout":"","stderr":"boom","exitcode":null}',
          created_at: "2026-01-01T00:00:00Z",
          program_result: {
            program_id: "prog-1",
            program_name: "Check",
            run_id: "run-3",
            state: "future_terminal_state",
            exitcode: "not-an-int",
            stdout_truncated: true,
          },
        },
      ],
      TimelineEntriesSchema,
      EMPTY_TIMELINE_ENTRIES,
      { endpoint: "GET /api/issues/:id/timeline" },
    );
    expect(timeline).toHaveLength(1);
    expect(timeline[0]?.program_result).toMatchObject({
      program_id: "prog-1",
      state: "future_terminal_state",
      exitcode: null,
      stdout_truncated: true,
    });

    // Comment trigger preview drops malformed items individually and preserves valid programs.
    const preview = parseWithFallback<CommentTriggerPreview>(
      {
        agents: [],
        programs: [
          { id: "prog-1", name: "Deploy", source: "mention_program", reason: "Explicit mention" },
          { name: "missing-id" },
        ],
        blocked: [
          { target_type: "program", target_id: "prog-2", status: "blocked", reason_code: "program_disabled" },
          { status: "blocked" },
        ],
      },
      CommentTriggerPreviewSchema,
      { agents: [], programs: [], blocked: [] },
      { endpoint: "POST /api/issues/:id/comments/trigger-preview" },
    );
    expect(preview.programs).toHaveLength(1);
    expect(preview.programs?.[0]?.id).toBe("prog-1");
    expect(preview.blocked).toHaveLength(1);
    expect(preview.blocked?.[0]?.target_id).toBe("prog-2");

    // Issue trigger preview accepts Program target fields alongside legacy fields.
    const issuePreview = parseWithFallback(
      {
        triggers: [
          {
            issue_id: "iss-1",
            target_type: "program",
            program_id: "prog-1",
            program_name: "Deploy",
            source: "assignee_program",
          },
        ],
        total_count: 1,
      },
      IssueTriggerPreviewSchema,
      { triggers: [], total_count: 0 },
      { endpoint: "POST /api/issues/preview-trigger" },
    );
    expect(issuePreview.triggers[0]).toMatchObject({
      target_type: "program",
      program_id: "prog-1",
      program_name: "Deploy",
    });

    // Issue schema accepts program assignee_type and additive program_run_id.
    const issue = IssueSchema.parse({
      id: "iss-1",
      workspace_id: "ws-1",
      number: 1,
      identifier: "SPX-1",
      title: "Run Program",
      description: null,
      status: "todo",
      priority: "none",
      assignee_type: "program",
      assignee_id: "prog-1",
      program_run_id: "run-9",
      creator_type: "member",
      creator_id: "u-1",
      parent_issue_id: null,
      project_id: "proj-1",
      position: 0,
      stage: null,
      start_date: null,
      due_date: null,
      metadata: {},
      properties: {},
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
    });
    expect(issue.assignee_type).toBe("program");
    expect(issue.program_run_id).toBe("run-9");
  });

  it("scopes Program query keys by workspace ID", () => {
    const wsA = programKeys.list("ws-a", { includeDisabled: false });
    const wsB = programKeys.list("ws-b", { includeDisabled: false });
    expect(wsA[1]).toBe("ws-a");
    expect(wsB[1]).toBe("ws-b");
    expect(wsA).not.toEqual(wsB);
  });
});
