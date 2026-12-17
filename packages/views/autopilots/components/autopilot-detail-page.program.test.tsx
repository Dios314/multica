import { beforeEach, describe, expect, it, vi } from "vitest";
import { screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { Autopilot, AutopilotRun, AutopilotTrigger } from "@multica/core/types";
import { NavigationProvider, type NavigationAdapter } from "../../navigation";
import { renderWithI18n } from "../../test/i18n";

// Program Autopilot run history and detail (SPX-64, AC11/AC12/AC17): the
// linked Program Run's state, times, duration, failure reason and the shared
// read-only result component, for zero, non-zero and null exits, truncation,
// empty streams and runs the caller may not read.

let detail: { autopilot: Autopilot; triggers: AutopilotTrigger[]; collaborators: [] };
let runs: AutopilotRun[];

vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws" }));
vi.mock("@multica/core/paths", () => ({
  useWorkspacePaths: () => ({
    autopilots: () => "/ws/autopilots",
    autopilotDetail: (id: string) => `/ws/autopilots/${id}`,
    issueDetail: (id: string) => `/ws/issues/${id}`,
    projectDetail: (id: string) => `/ws/projects/${id}`,
    agentDetail: (id: string) => `/ws/agents/${id}`,
    settings: () => "/ws/settings",
  }),
}));
vi.mock("@multica/core/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@multica/core/api")>();
  return {
    ...actual,
    api: { ...actual.api, getBaseUrl: () => "https://api.test", cancelTaskById: vi.fn() },
  };
});
vi.mock("@multica/core/programs", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@multica/core/programs")>();
  return { ...actual, useProgramName: () => "Nightly build" };
});
vi.mock("@multica/core/autopilots/queries", () => ({
  autopilotDetailOptions: () => ({ queryKey: ["autopilot"], queryFn: async () => detail }),
  autopilotRunsOptions: () => ({ queryKey: ["runs"], queryFn: async () => runs }),
  autopilotRunOptions: () => ({ queryKey: ["run"], queryFn: async () => null }),
}));
vi.mock("@multica/core/autopilots/mutations", () => ({
  useUpdateAutopilot: () => ({ mutate: vi.fn() }),
  useDeleteAutopilot: () => ({ mutateAsync: vi.fn() }),
  useCreateAutopilotTrigger: () => ({ mutateAsync: vi.fn() }),
  useDeleteAutopilotTrigger: () => ({ mutateAsync: vi.fn() }),
  useRotateAutopilotTriggerWebhookToken: () => ({ mutateAsync: vi.fn(), isPending: false }),
}));
vi.mock("@multica/core/projects/queries", () => ({
  projectDetailOptions: () => ({ queryKey: ["project"], queryFn: async () => null }),
  projectListOptions: () => ({ queryKey: ["projects"], queryFn: async () => [] }),
}));
vi.mock("@multica/core/workspace/queries", () => ({
  memberListOptions: () => ({ queryKey: ["members"], queryFn: async () => [] }),
  agentListOptions: () => ({ queryKey: ["agents"], queryFn: async () => [] }),
  squadListOptions: () => ({ queryKey: ["squads"], queryFn: async () => [] }),
}));
vi.mock("@multica/core/workspace/hooks", () => ({
  useActorName: () => ({ getActorName: (_type: string, id: string) => id }),
}));
vi.mock("./use-run-autopilot-now", () => ({
  useRunAutopilotNow: () => ({ runNow: vi.fn(), isPending: false }),
}));
vi.mock("./autopilot-dialog", () => ({
  AutopilotDialog: () => <div role="dialog">Edit autopilot dialog</div>,
}));
vi.mock("./edit-schedule-trigger-dialog", () => ({ EditScheduleTriggerDialog: () => null }));
vi.mock("./webhook-deliveries-section", () => ({ WebhookDeliveriesSection: () => null }));
vi.mock("../../common/actor-avatar", () => ({ ActorAvatar: () => null }));
vi.mock("../../common/task-transcript", () => ({ TranscriptButton: () => null }));
vi.mock("../../search/register-context", () => ({ useRegisterCommandBarContext: () => {} }));
vi.mock("../../editor", () => ({
  ReadonlyContent: ({ content }: { content: string }) => <div>{content}</div>,
}));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

import { AutopilotDetailPage } from "./autopilot-detail-page";

function makeAutopilot(): Autopilot {
  return {
    id: "ap-1",
    workspace_id: "ws",
    title: "Nightly build",
    description: "optional note",
    status: "active",
    assignee_type: "program",
    assignee_id: "prog-1",
    execution_mode: "create_issue",
    project_id: null,
    created_by_type: "member",
    created_by_id: "member-1",
    subscribers: [],
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
  } as unknown as Autopilot;
}

function programRun(overrides: Record<string, unknown> = {}) {
  return {
    run_id: "pr-1",
    program_id: "prog-1",
    program_version: 1,
    source_sha256: "abc",
    state: "succeeded",
    started_at: "2026-10-30T01:00:00Z",
    finished_at: "2026-10-30T01:00:02Z",
    duration_ms: 2000,
    result: { stdout: "built", stderr: "", exitcode: 0 },
    ...overrides,
  };
}

function run(overrides: Partial<AutopilotRun>): AutopilotRun {
  return {
    id: "run",
    autopilot_id: "ap-1",
    source: "schedule",
    status: "completed",
    issue_id: null,
    task_id: null,
    failure_reason: null,
    triggered_at: "2026-10-30T01:00:00Z",
    completed_at: "2026-10-30T01:00:02Z",
    created_at: "2026-10-30T01:00:00Z",
    ...overrides,
  } as unknown as AutopilotRun;
}

function mount() {
  const adapter: NavigationAdapter = {
    pathname: "/ws/autopilots/ap-1",
    searchParams: new URLSearchParams(),
    hash: "",
    push: vi.fn(),
    replace: vi.fn(),
    back: vi.fn(),
    getShareableUrl: (p) => p,
  };
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return renderWithI18n(
    <QueryClientProvider client={client}>
      <NavigationProvider value={adapter}>
        <AutopilotDetailPage autopilotId="ap-1" />
      </NavigationProvider>
    </QueryClientProvider>,
  );
}

beforeEach(() => {
  detail = { autopilot: makeAutopilot(), triggers: [], collaborators: [] };
  runs = [];
});

describe("AutopilotDetailPage Program run history", () => {
  it("shows state, times, duration and a zero exit code", async () => {
    runs = [run({ id: "r1", program_run: programRun() as never })];
    mount();

    expect(await screen.findByText("Succeeded")).toBeInTheDocument();
    expect(screen.getByText("Exit code 0")).toBeInTheDocument();
    expect(screen.getByText(/Started 2026-10-30T01:00:00Z/)).toBeInTheDocument();
    expect(screen.getByText(/Finished 2026-10-30T01:00:02Z/)).toBeInTheDocument();
    expect(screen.getByText(/Took 2000 ms/)).toBeInTheDocument();
  });

  it("keeps a non-zero exit code and the failure reason distinct", async () => {
    runs = [
      run({
        id: "r1",
        status: "failed",
        program_run: programRun({
          state: "failed",
          reason: "exit status 7",
          result: { stdout: "all good", stderr: "boom", exitcode: 7 },
        }) as never,
      }),
    ];
    mount();

    const block = await screen.findByText("Exit code 7");
    const result = block.closest("[data-program-result]");
    expect(result).not.toBeNull();
    expect(within(result as HTMLElement).getByText("Failed")).toBeInTheDocument();
    expect(screen.getByText("exit status 7")).toBeInTheDocument();
  });

  it("shows a null exit code as no exit code", async () => {
    runs = [
      run({
        id: "r1",
        status: "failed",
        program_run: programRun({
          state: "cancelled",
          reason: "cancelled",
          result: { stdout: "", stderr: "", exitcode: null },
        }) as never,
      }),
    ];
    mount();

    expect(await screen.findByText("Cancelled")).toBeInTheDocument();
    expect(screen.getByText("No exit code")).toBeInTheDocument();
  });

  it("marks truncated streams and renders empty streams as no output", async () => {
    const user = userEvent.setup();
    runs = [
      run({
        id: "r1",
        program_run: programRun({
          truncated: true,
          result: { stdout: "partial output", stderr: "", exitcode: 0 },
        }) as never,
      }),
    ];
    mount();

    expect(await screen.findByText("Succeeded")).toBeInTheDocument();
    expect(screen.getAllByText("Truncated").length).toBeGreaterThan(0);

    await user.click(screen.getByRole("button", { name: /Standard error/ }));
    expect(await screen.findByText("No output")).toBeInTheDocument();
  });

  it("renders literal stream text", async () => {
    const user = userEvent.setup();
    runs = [
      run({
        id: "r1",
        program_run: programRun({
          result: { stdout: "line one\nline two", stderr: "", exitcode: 0 },
        }) as never,
      }),
    ];
    mount();

    await user.click(await screen.findByRole("button", { name: /Standard output/ }));
    await screen.findByRole("button", { name: /Standard error/ });
    const pre = document.querySelector("[data-program-result] pre");
    expect(pre?.textContent).toContain("line one");
    expect(pre?.textContent).toContain("line two");
  });

  it("shows no result for a run whose Program Run the caller may not read", async () => {
    runs = [
      run({ id: "r1", status: "completed" }),
      run({ id: "r2", status: "failed", program_run: programRun() as never }),
    ];
    mount();

    await screen.findByText("Succeeded");
    // Only the readable Program Run renders a result; the other run stays absent.
    expect(document.querySelectorAll("[data-program-result]")).toHaveLength(1);
    expect(screen.getAllByText("Exit code 0")).toHaveLength(1);
  });
});
