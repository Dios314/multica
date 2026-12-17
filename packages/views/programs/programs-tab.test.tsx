// @vitest-environment jsdom
import { cleanup, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { afterEach, describe, expect, it, vi } from "vitest";
import { renderWithI18n } from "../test/i18n";
import { ProgramsTab } from "./programs-tab";

const api = vi.hoisted(() => ({
  listPrograms: vi.fn(),
  getProgram: vi.fn(),
  listProgramRuns: vi.fn(),
  createProgram: vi.fn(),
  updateProgram: vi.fn(),
  disableProgram: vi.fn(),
  cancelProgramRun: vi.fn(),
}));

vi.mock("@multica/core/api", () => ({
  api,
  clientErrorMessage: (err: unknown) => (err instanceof Error ? err.message : null),
}));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws-1" }));

function program(overrides: Record<string, unknown> = {}) {
  return {
    id: "prog-1",
    workspace_id: "ws-1",
    name: "Lint",
    description: "Runs the linter",
    kind: "bash",
    current_version: 3,
    revision: 2,
    disabled_at: null,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-02T00:00:00Z",
    ...overrides,
  };
}

function renderTab() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  renderWithI18n(
    <QueryClientProvider client={qc}>
      <ProgramsTab />
    </QueryClientProvider>,
  );
  return qc;
}

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe("ProgramsTab", () => {
  it("lists the workspace's Programs with their id, version and state", async () => {
    api.listPrograms.mockResolvedValue({
      programs: [program(), program({ id: "prog-2", name: "Retired", disabled_at: "2026-01-03T00:00:00Z" })],
      total: 2,
    });
    renderTab();

    expect(await screen.findByText("Lint")).toBeTruthy();
    expect(screen.getByText("Retired")).toBeTruthy();
    expect(screen.getByText("prog-1")).toBeTruthy();
    expect(screen.getAllByText("v3").length).toBeGreaterThan(0);
    expect(screen.getByText("Disabled")).toBeTruthy();
  });

  it("searches by name and asks for disabled entries on demand", async () => {
    const user = userEvent.setup();
    api.listPrograms.mockResolvedValue({ programs: [program()], total: 1 });
    renderTab();
    await screen.findByText("Lint");

    await user.type(screen.getByLabelText("Search Programs"), "li");
    await waitFor(() => {
      expect(api.listPrograms).toHaveBeenLastCalledWith(
        expect.objectContaining({ name: "li", include_disabled: false }),
      );
    });

    await user.click(screen.getByRole("checkbox"));
    await waitFor(() => {
      expect(api.listPrograms).toHaveBeenLastCalledWith(
        expect.objectContaining({ include_disabled: true }),
      );
    });
  });

  it("shows a Program's detail with its read-only source and Run history", async () => {
    const user = userEvent.setup();
    api.listPrograms.mockResolvedValue({ programs: [program()], total: 1 });
    api.getProgram.mockResolvedValue({
      ...program(),
      source_sha256: "a".repeat(64),
      source_bytes: 12,
      script: "echo lint\n",
    });
    api.listProgramRuns.mockResolvedValue({
      runs: [
        {
          id: "run-1",
          workspace_id: "ws-1",
          program_id: "prog-1",
          program_version: 3,
          source_sha256: "a".repeat(64),
          project_id: "proj-1",
          project_resource_id: "res-1",
          daemon_id: "d-1",
          source_kind: "workflow",
          source_id: "issue-1",
          event_id: "workflow/e-1",
          initiator_actor_type: "member",
          initiator_actor_id: "user-1",
          state: "failed",
          stdout_truncated: true,
          stderr_truncated: false,
          result: { stdout: "out", stderr: "boom", exitcode: 7 },
          created_at: "2026-01-02T00:00:00Z",
          updated_at: "2026-01-02T00:00:00Z",
        },
      ],
      total: 1,
    });
    renderTab();

    await user.click(await screen.findByText("Lint"));
    expect(await screen.findByText("echo lint")).toBeTruthy();
    expect(screen.getByText("a".repeat(64))).toBeTruthy();
    expect(screen.getByText("workflow")).toBeTruthy();
    expect(screen.getByText("7")).toBeTruthy();
    expect(screen.getByText(/truncated/)).toBeTruthy();
  });

  it("shows no source to a caller who may not read it", async () => {
    const user = userEvent.setup();
    api.listPrograms.mockResolvedValue({ programs: [program()], total: 1 });
    api.getProgram.mockImplementation((_id: string, params?: { include_source?: boolean }) =>
      params?.include_source
        ? Promise.reject(new Error("program_source_forbidden"))
        : Promise.resolve({ ...program(), source_sha256: "a".repeat(64), source_bytes: 12 }),
    );
    api.listProgramRuns.mockResolvedValue({ runs: [], total: 0 });
    renderTab();

    await user.click(await screen.findByText("Lint"));
    expect(await screen.findByText(/cannot read this Program's source/)).toBeTruthy();
    // The metadata is still shown.
    expect(screen.getByText("a".repeat(64))).toBeTruthy();
  });

  it("creates nothing on screen when the server refuses the create", async () => {
    const user = userEvent.setup();
    api.listPrograms.mockResolvedValue({ programs: [], total: 0 });
    api.createProgram.mockRejectedValue(new Error("program_name_taken"));
    renderTab();

    await user.click(screen.getByRole("button", { name: "New Program" }));
    await user.type(screen.getByLabelText("Name"), "Lint");
    await user.type(screen.getByLabelText("Script"), "echo hi");
    await user.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() => expect(api.createProgram).toHaveBeenCalledTimes(1));
    expect(screen.queryByText("Lint")).toBeNull();
  });

  it("sends the observed revision when editing and disabling", async () => {
    const user = userEvent.setup();
    api.listPrograms.mockResolvedValue({ programs: [program()], total: 1 });
    api.updateProgram.mockResolvedValue({ ...program(), revision: 3, current_version: 4 });
    api.disableProgram.mockResolvedValue({ ...program(), disabled_at: "2026-01-04T00:00:00Z" });
    renderTab();

    await screen.findByText("Lint");
    await user.click(screen.getByRole("button", { name: "Program actions" }));
    await user.click(await screen.findByText("Edit"));
    const save = screen.getByRole("button", { name: "Save" });
    await user.click(save);
    await waitFor(() => {
      expect(api.updateProgram).toHaveBeenCalledWith(
        "prog-1",
        expect.objectContaining({ expected_revision: 2 }),
      );
    });

    await user.click(screen.getByRole("button", { name: "Program actions" }));
    await user.click(await screen.findByText("Disable"));
    await waitFor(() => {
      expect(api.disableProgram).toHaveBeenCalledWith("prog-1", { expected_revision: 2 });
    });
  });
});
