import { useImperativeHandle, useRef, useState } from "react";
import { describe, it, expect, vi, beforeEach } from "vitest";
import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { renderWithI18n } from "../../test/i18n";

// Program assignee behaviour in the Autopilot dialog (SPX-64, AC01/AC02/AC17/
// AC18): the Programs group, a stable Program ID submission, a read-only
// preview instead of an editable script, and subscribers that belong to
// Create issue only.

const mockCreateAutopilot = vi.hoisted(() => vi.fn());
const mockCreateTrigger = vi.hoisted(() => vi.fn());
const mockUpdateAutopilot = vi.hoisted(() => vi.fn());

const PROGRAMS = [
  { id: "prog-1", name: "Nightly build", description: "Runs the build", disabled_at: null },
  { id: "prog-2", name: "Disabled program", description: "", disabled_at: "2026-01-01T00:00:00Z" },
];

vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws-test" }));
vi.mock("@multica/core/paths", () => ({
  useCurrentWorkspace: () => ({ name: "Acme" }),
  useWorkspacePaths: () => ({ settings: () => "/acme/settings" }),
}));

vi.mock("@multica/core/programs", () => ({
  usePrograms: () => ({ programs: PROGRAMS, total: PROGRAMS.length }),
  useProgram: (_wsId: string, programId: string | null) => ({
    data: programId ? { id: programId, script: "echo pinned\n" } : undefined,
    isLoading: false,
  }),
}));

vi.mock("@multica/core/workspace/queries", () => ({
  agentListOptions: (wsId: string) => ({
    queryKey: ["agents", wsId],
    queryFn: async () => [],
  }),
  squadListOptions: (wsId: string) => ({
    queryKey: ["squads", wsId],
    queryFn: async () => [],
  }),
  memberListOptions: (wsId: string) => ({
    queryKey: ["members", wsId],
    queryFn: async () => [],
  }),
}));

vi.mock("@multica/core/projects/queries", () => ({
  projectListOptions: (wsId: string) => ({
    queryKey: ["projects", wsId],
    queryFn: async () => [],
  }),
}));

vi.mock("@multica/core/autopilots/queries", () => ({
  cronPreviewOptions: (wsId: string, expr: string, tz: string) => ({
    queryKey: ["cron-preview", wsId, expr, tz],
    queryFn: async () => ({ next_runs: ["2126-07-14T01:00:00Z"] }),
    retry: false,
  }),
}));

vi.mock("@multica/core/autopilots/mutations", () => ({
  useCreateAutopilot: () => ({ mutateAsync: mockCreateAutopilot }),
  useCreateAutopilotTrigger: () => ({ mutateAsync: mockCreateTrigger }),
  useUpdateAutopilot: () => ({ mutateAsync: mockUpdateAutopilot }),
  useUpdateAutopilotTrigger: () => ({ mutateAsync: vi.fn() }),
  useGrantAutopilotAccess: () => ({ mutateAsync: vi.fn(), isPending: false }),
  useRevokeAutopilotAccess: () => ({ mutateAsync: vi.fn(), isPending: false }),
}));

vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

vi.mock("../../editor", () => ({
  TitleEditor: ({ ref, defaultValue, onChange }: any) => {
    const [value, setValue] = useState(defaultValue ?? "");
    const inputRef = useRef<HTMLInputElement>(null);
    useImperativeHandle(ref, () => ({
      getText: () => value,
      focus: () => inputRef.current?.focus(),
      focusAtCoords: () => inputRef.current?.focus(),
    }));
    return (
      <input
        ref={inputRef}
        aria-label="title"
        value={value}
        onChange={(e) => {
          setValue(e.target.value);
          onChange?.(e.target.value);
        }}
      />
    );
  },
  ContentEditor: ({ placeholder }: any) => (
    <textarea aria-label="runbook" placeholder={placeholder} />
  ),
}));

vi.mock("../../common/actor-avatar", () => ({
  ActorAvatar: ({ actorId }: { actorId: string }) => <span data-testid="actor-avatar">{actorId}</span>,
}));

vi.mock("./subscriber-multi-select", () => ({
  SubscriberMultiSelect: ({
    selectedIds,
    onChange,
  }: {
    selectedIds: string[];
    onChange: (next: string[]) => void;
  }) => (
    <div data-testid="subscriber-multi-select">
      <span data-testid="subscriber-count">{selectedIds.length}</span>
      <button type="button" onClick={() => onChange([...selectedIds, "user-9"])}>
        add subscriber
      </button>
    </div>
  ),
}));

vi.mock("../../projects/components/project-picker", () => ({
  ProjectPicker: ({ triggerRender }: { triggerRender: React.ReactElement }) => triggerRender,
}));

vi.mock("../pickers/timezone-picker", () => ({
  TimezonePicker: ({ value }: { value: string }) => <div data-testid="timezone-picker">{value}</div>,
}));

import { AutopilotDialog } from "./autopilot-dialog";

function renderDialog(props: Record<string, unknown> = {}) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return renderWithI18n(
    <QueryClientProvider client={qc}>
      <AutopilotDialog mode="create" open onOpenChange={vi.fn()} {...props} />
    </QueryClientProvider>,
  );
}

const assigneeTrigger = () => screen.getByRole("button", { name: /Select agent, squad or program/ });

async function pickProgram(user: ReturnType<typeof userEvent.setup>, name: RegExp) {
  await user.click(assigneeTrigger());
  await user.click(await screen.findByRole("button", { name }));
}

describe("AutopilotDialog Program assignee", () => {
  beforeEach(() => {
    mockCreateAutopilot.mockReset();
    mockCreateTrigger.mockReset();
    mockUpdateAutopilot.mockReset();
    mockCreateAutopilot.mockResolvedValue({ id: "ap-1" });
    mockCreateTrigger.mockResolvedValue({ id: "tr-1" });
    mockUpdateAutopilot.mockResolvedValue({ id: "ap-1" });
  });

  it("offers a Programs group without the disabled Program and submits the stable ID", async () => {
    const user = userEvent.setup();
    renderDialog();

    await user.type(screen.getByLabelText("title"), "Nightly");
    await user.click(assigneeTrigger());

    expect(await screen.findByText("Programs")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /Nightly build/ })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /Disabled program/ })).not.toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: /Nightly build/ }));
    await user.click(screen.getByRole("button", { name: "Create autopilot" }));

    await waitFor(() => expect(mockCreateAutopilot).toHaveBeenCalledTimes(1));
    expect(mockCreateAutopilot.mock.calls[0]?.[0]).toMatchObject({
      assignee_type: "program",
      assignee_id: "prog-1",
    });
  }, 20000);

  it("replaces the runbook with an optional description and a read-only preview", async () => {
    const user = userEvent.setup();
    renderDialog();

    await user.type(screen.getByLabelText("title"), "Nightly");
    await pickProgram(user, /Nightly build/);

    // The runbook is replaced by an optional description that is never
    // executed, plus a read-only preview of the saved Program.
    expect(await screen.findByText("Saved script (read-only)")).toBeInTheDocument();
    expect(screen.getByText(/echo pinned/)).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Open program" })).toBeInTheDocument();
    expect(screen.getByText("Optional — never executed")).toBeInTheDocument();
    expect(
      screen.getByPlaceholderText("Optional note about this autopilot"),
    ).toBeInTheDocument();

    // Nothing the dialog submits carries script text.
    await user.click(screen.getByRole("button", { name: "Create autopilot" }));
    await waitFor(() => expect(mockCreateAutopilot).toHaveBeenCalledTimes(1));
    const body = mockCreateAutopilot.mock.calls[0]?.[0] ?? {};
    expect(body).not.toHaveProperty("script");
    expect(body).not.toHaveProperty("runbook");
  }, 20000);

  it("shows a server rejection without a false start", async () => {
    const user = userEvent.setup();
    mockCreateAutopilot.mockRejectedValue(new Error("program is disabled"));
    renderDialog();

    await user.type(screen.getByLabelText("title"), "Nightly");
    await pickProgram(user, /Nightly build/);
    await user.click(screen.getByRole("button", { name: "Create autopilot" }));

    await waitFor(() => expect(mockCreateAutopilot).toHaveBeenCalledTimes(1));
    // No trigger is created for a rejected save: nothing started.
    expect(mockCreateTrigger).not.toHaveBeenCalled();
  }, 20000);

  it("keeps a stored Program assignee when the dialog is reopened", async () => {
    const user = userEvent.setup();
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    renderWithI18n(
      <QueryClientProvider client={qc}>
        <AutopilotDialog
          mode="edit"
          open
          onOpenChange={vi.fn()}
          autopilotId="ap-1"
          triggers={[]}
          collaborators={[]}
          canManageAccess
          initial={{
            title: "Nightly",
            description: "optional note",
            assignee_type: "program",
            assignee_id: "prog-1",
            execution_mode: "create_issue",
            project_id: null,
            subscriber_user_ids: ["user-1"],
          }}
        />
      </QueryClientProvider>,
    );

    expect(await screen.findByText("Saved script (read-only)")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(mockUpdateAutopilot).toHaveBeenCalledTimes(1));
    const changes = mockUpdateAutopilot.mock.calls[0]?.[0] ?? {};
    expect(changes.assignee_type).toBeUndefined();
    expect(changes.assignee_id).toBeUndefined();
  }, 20000);
});

describe("AutopilotDialog subscribers", () => {
  beforeEach(() => {
    mockCreateAutopilot.mockReset();
    mockCreateTrigger.mockReset();
    mockUpdateAutopilot.mockReset();
    mockCreateAutopilot.mockResolvedValue({ id: "ap-1" });
    mockCreateTrigger.mockResolvedValue({ id: "tr-1" });
    mockUpdateAutopilot.mockResolvedValue({ id: "ap-1" });
  });

  it("shows subscribers only in Create issue and submits none in Run only", async () => {
    const user = userEvent.setup();
    renderDialog();

    await user.type(screen.getByLabelText("title"), "Nightly");
    await pickProgram(user, /Nightly build/);

    // Create issue keeps the subscriber control and submits its rows.
    await user.click(screen.getByRole("button", { name: "add subscriber" }));
    await user.click(screen.getByRole("button", { name: "Create autopilot" }));
    await waitFor(() => expect(mockCreateAutopilot).toHaveBeenCalledTimes(1));
    expect(mockCreateAutopilot.mock.calls[0]?.[0]).toMatchObject({
      execution_mode: "create_issue",
      subscribers: [{ user_type: "member", user_id: "user-9" }],
    });

    // Run only neither shows nor submits them.
    mockCreateAutopilot.mockClear();
    await user.click(screen.getByRole("button", { name: /Run only/ }));
    expect(screen.queryByTestId("subscriber-multi-select")).not.toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "Create autopilot" }));
    await waitFor(() => expect(mockCreateAutopilot).toHaveBeenCalledTimes(1));
    expect(mockCreateAutopilot.mock.calls[0]?.[0]).not.toHaveProperty("subscribers");
  }, 20000);

  it("keeps stored subscriber rows when an autopilot is switched to Run only", async () => {
    const user = userEvent.setup();
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    renderWithI18n(
      <QueryClientProvider client={qc}>
        <AutopilotDialog
          mode="edit"
          open
          onOpenChange={vi.fn()}
          autopilotId="ap-1"
          triggers={[]}
          collaborators={[]}
          canManageAccess
          initial={{
            title: "Nightly",
            description: "",
            assignee_type: "program",
            assignee_id: "prog-1",
            execution_mode: "create_issue",
            project_id: null,
            subscriber_user_ids: ["user-1"],
          }}
        />
      </QueryClientProvider>,
    );

    await user.click(screen.getByRole("button", { name: /Run only/ }));
    await user.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() => expect(mockUpdateAutopilot).toHaveBeenCalledTimes(1));
    const changes = mockUpdateAutopilot.mock.calls[0]?.[0] ?? {};
    expect(changes.execution_mode).toBe("run_only");
    // Existing rows are neither lost nor applied to a Run only occurrence.
    expect(changes).not.toHaveProperty("subscribers");
  }, 20000);
});
