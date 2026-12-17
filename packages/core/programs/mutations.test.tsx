/**
 * @vitest-environment jsdom
 */
import { afterEach, describe, expect, it, vi } from "vitest";
import { act, renderHook } from "@testing-library/react";
import { QueryClientProvider } from "@tanstack/react-query";
import type { ReactNode } from "react";
import { setApiInstance } from "../api";
import type { ApiClient } from "../api/client";
import { createQueryClient } from "../query-client";
import { useCancelProgramRun, useCreateProgram, useDisableProgram, useUpdateProgram } from "./mutations";
import { programKeys } from "./queries";
import type { ProgramDetail } from "../types";

vi.mock("../hooks", () => ({
  useWorkspaceId: () => "ws-1",
}));

function makeDetail(overrides: Partial<ProgramDetail> = {}): ProgramDetail {
  return {
    id: "prog-1",
    workspace_id: "ws-1",
    name: "Lint",
    description: "",
    kind: "bash",
    current_version: 1,
    revision: 1,
    disabled_at: null,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
    source_sha256: "a".repeat(64),
    source_bytes: 8,
    ...overrides,
  };
}

function wrapperFor(qc: ReturnType<typeof createQueryClient>) {
  function Wrapper({ children }: { children: ReactNode }) {
    return <QueryClientProvider client={qc}>{children}</QueryClientProvider>;
  }
  return Wrapper;
}

describe("Program management mutations", () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it("creates nothing optimistically and leaves no Program behind when the server refuses", async () => {
    const qc = createQueryClient();
    const createProgram = vi.fn().mockRejectedValue(new Error("program_name_taken"));
    setApiInstance({ createProgram } as unknown as ApiClient);
    const invalidateSpy = vi.spyOn(qc, "invalidateQueries");

    const { result } = renderHook(() => useCreateProgram(), { wrapper: wrapperFor(qc) });
    await act(async () => {
      await expect(result.current.mutateAsync({ name: "Lint", script: "echo hi\n" })).rejects.toThrow(
        "program_name_taken",
      );
    });

    expect(qc.getQueryData(programKeys.list("ws-1"))).toBeUndefined();
    expect(invalidateSpy).toHaveBeenCalledWith(
      expect.objectContaining({ queryKey: programKeys.all("ws-1") }),
    );
  });

  it("reports the outcome from the mutation itself after the caller unmounts", async () => {
    const qc = createQueryClient();
    const updateProgram = vi.fn().mockResolvedValue(makeDetail({ revision: 2, current_version: 2 }));
    setApiInstance({ updateProgram } as unknown as ApiClient);

    const { result, unmount } = renderHook(() => useUpdateProgram(), { wrapper: wrapperFor(qc) });
    const invalidateSpy = vi.spyOn(qc, "invalidateQueries");
    const settled = vi.fn();
    await act(async () => {
      const promise = result.current
        .mutateAsync({ id: "prog-1", expected_revision: 1, script: "echo bye\n" })
        .then(settled, settled);
      unmount();
      await promise;
    });

    expect(settled).toHaveBeenCalledTimes(1);
    expect(updateProgram).toHaveBeenCalledWith("prog-1", { expected_revision: 1, script: "echo bye\n" });
    expect(invalidateSpy).toHaveBeenCalledWith(
      expect.objectContaining({ queryKey: programKeys.detail("ws-1", "prog-1", true) }),
    );
  });

  it("keeps the stored revision when a stale edit is refused", async () => {
    const qc = createQueryClient();
    qc.setQueryData(programKeys.detail("ws-1", "prog-1", false), makeDetail());
    const updateProgram = vi.fn().mockRejectedValue(new Error("revision_conflict"));
    setApiInstance({ updateProgram } as unknown as ApiClient);

    const { result } = renderHook(() => useUpdateProgram(), { wrapper: wrapperFor(qc) });
    await act(async () => {
      await expect(
        result.current.mutateAsync({ id: "prog-1", expected_revision: 9, name: "Renamed" }),
      ).rejects.toThrow("revision_conflict");
    });

    const current = qc.getQueryData<ProgramDetail>(programKeys.detail("ws-1", "prog-1", false));
    expect(current?.revision).toBe(1);
    expect(current?.name).toBe("Lint");
  });

  it("invalidates the detail views on disable and the run views on cancel", async () => {
    const qc = createQueryClient();
    const disableProgram = vi.fn().mockResolvedValue(makeDetail({ disabled_at: "2026-01-02T00:00:00Z" }));
    const cancelProgramRun = vi.fn().mockResolvedValue({ id: "run-1", state: "cancelled" });
    setApiInstance({ disableProgram, cancelProgramRun } as unknown as ApiClient);

    const invalidateSpy = vi.spyOn(qc, "invalidateQueries");
    const disable = renderHook(() => useDisableProgram(), { wrapper: wrapperFor(qc) });
    await act(async () => {
      await disable.result.current.mutateAsync({ id: "prog-1", expected_revision: 1 });
    });
    expect(disableProgram).toHaveBeenCalledWith("prog-1", { expected_revision: 1 });
    expect(invalidateSpy).toHaveBeenCalledWith(
      expect.objectContaining({ queryKey: programKeys.detail("ws-1", "prog-1", false) }),
    );

    const cancel = renderHook(() => useCancelProgramRun(), { wrapper: wrapperFor(qc) });
    await act(async () => {
      await cancel.result.current.mutateAsync("run-1");
    });
    expect(invalidateSpy).toHaveBeenCalledWith(
      expect.objectContaining({ queryKey: programKeys.run("ws-1", "run-1") }),
    );
    expect(invalidateSpy).toHaveBeenCalledWith(
      expect.objectContaining({ queryKey: [...programKeys.all("ws-1"), "runs"] }),
    );
  });
});
