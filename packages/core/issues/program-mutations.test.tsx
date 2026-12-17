/**
 * @vitest-environment jsdom
 */
import { afterEach, describe, expect, it, vi } from "vitest";
import { act, renderHook, waitFor } from "@testing-library/react";
import { QueryClientProvider } from "@tanstack/react-query";
import type { ReactNode } from "react";
import { setApiInstance } from "../api";
import type { ApiClient } from "../api/client";
import { createQueryClient } from "../query-client";
import { useUpdateIssue } from "./mutations";
import { issueKeys } from "./queries";
import { programKeys } from "../programs/queries";
import type { Issue } from "../types";

vi.mock("../hooks", () => ({
  useWorkspaceId: () => "ws-1",
}));

function makeIssue(overrides: Partial<Issue> = {}): Issue {
  return {
    id: "issue-1",
    workspace_id: "ws-1",
    number: 1,
    identifier: "SPX-1",
    title: "Program assignment rollback",
    description: null,
    status: "todo",
    priority: "none",
    assignee_type: "member",
    assignee_id: "user-1",
    creator_type: "member",
    creator_id: "user-1",
    parent_issue_id: null,
    project_id: "proj-1",
    position: 0,
    stage: null,
    start_date: null,
    due_date: null,
    labels: [],
    metadata: {},
    properties: {},
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
    ...overrides,
  };
}

describe("Program assignment rollback and workspace cache isolation", () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it("rolls back optimistic Program assignment on server rejection and invalidates on settle", async () => {
    const qc = createQueryClient();
    const initial = makeIssue();
    qc.setQueryData(issueKeys.detail("ws-1", initial.id), initial);

    const updateIssue = vi.fn().mockRejectedValue(new Error("local_directory_required"));
    setApiInstance({ updateIssue } as unknown as ApiClient);

    const invalidateSpy = vi.spyOn(qc, "invalidateQueries");
    const wrapper = ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={qc}>{children}</QueryClientProvider>
    );

    const { result } = renderHook(() => useUpdateIssue(), { wrapper });

    await act(async () => {
      await expect(
        result.current.mutateAsync({
          id: initial.id,
          assignee_type: "program",
          assignee_id: "prog-1",
        }),
      ).rejects.toThrow("local_directory_required");
    });

    await waitFor(() => {
      const current = qc.getQueryData<Issue>(issueKeys.detail("ws-1", initial.id));
      expect(current?.assignee_type).toBe("member");
      expect(current?.assignee_id).toBe("user-1");
    });

    expect(invalidateSpy).toHaveBeenCalledWith(
      expect.objectContaining({ queryKey: issueKeys.detail("ws-1", initial.id) }),
    );
  });

  it("keeps Program caches separated across workspaces", () => {
    const qc = createQueryClient();
    qc.setQueryData(programKeys.list("ws-1"), {
      programs: [{ id: "prog-a", workspace_id: "ws-1", name: "A", description: "", kind: "bash", current_version: 1, revision: 1, disabled_at: null, created_at: "", updated_at: "" }],
      total: 1,
    });
    qc.setQueryData(programKeys.list("ws-2"), {
      programs: [{ id: "prog-b", workspace_id: "ws-2", name: "B", description: "", kind: "bash", current_version: 1, revision: 1, disabled_at: null, created_at: "", updated_at: "" }],
      total: 1,
    });

    expect(qc.getQueryData<{ programs: { id: string }[] }>(programKeys.list("ws-1"))?.programs[0]?.id).toBe("prog-a");
    expect(qc.getQueryData<{ programs: { id: string }[] }>(programKeys.list("ws-2"))?.programs[0]?.id).toBe("prog-b");
  });
});
