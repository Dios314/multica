// Program rows in the assignee picker: they are executors, not people, so the
// pick must carry the stable Program UUID, stay distinguishable from a
// same-named member or agent, and never offer a row the server would refuse
// (a disabled Program, or any Program to a guest).
import { describe, expect, it, vi } from "vitest";
import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { I18nProvider } from "@multica/core/i18n/react";
import type { UpdateIssueRequest } from "@multica/core/types";
import enIssues from "../../../locales/en/issues.json";
import { AssigneePicker } from "./assignee-picker";

const ENABLED_PROGRAM_ID = "11111111-1111-4111-8111-111111111111";
const LINT_PROGRAM_ID = "33333333-3333-4333-8333-333333333333";

function program(id: string, name: string, disabledAt: string | null) {
  return {
    id,
    workspace_id: "workspace-1",
    name,
    description: "",
    kind: "bash",
    current_version: 1,
    revision: 1,
    disabled_at: disabledAt,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
  };
}

const PROGRAMS = [
  program(ENABLED_PROGRAM_ID, "Bash", null),
  program(LINT_PROGRAM_ID, "Lint Check", null),
  program("22222222-2222-4222-8222-222222222222", "Disabled Check", "2026-01-02T00:00:00Z"),
];

// Mutable so the guest case can flip the caller's own role.
let members = [
  { user_id: "user-1", name: "Ada Lovelace", role: "member" },
  { user_id: "user-2", name: "Bash", role: "member" },
];
const AGENTS = [
  { id: "agent-1", name: "Bash", archived_at: null, runtime_id: "rt-1", visibility: "workspace" },
];

vi.mock("@tanstack/react-query", () => ({
  queryOptions: (options: unknown) => options,
  useQuery: ({ queryKey, enabled = true }: { queryKey: readonly unknown[]; enabled?: boolean }) => {
    // A disabled query resolves no data — mirroring TanStack, so the guest
    // case proves the picker never reads Programs rather than filtering them.
    if (!enabled) return { data: undefined };
    if (queryKey[0] === "members") return { data: members };
    if (queryKey[0] === "agents") return { data: AGENTS };
    if (queryKey[0] === "squads") return { data: [] };
    if (queryKey[0] === "workspaces" && queryKey[2] === "programs") {
      return { data: { programs: PROGRAMS, total: PROGRAMS.length } };
    }
    return { data: [] };
  },
}));

vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "workspace-1" }));
vi.mock("@multica/core/auth", () => {
  const state = { user: { id: "user-1" } };
  return {
    useAuthStore: Object.assign(
      (selector?: (s: typeof state) => unknown) => (selector ? selector(state) : state),
      { getState: () => state },
    ),
  };
});
vi.mock("@multica/core/agents", () => ({
  isAgentRuntimeBound: (a: { runtime_id: string | null }) => !!a.runtime_id,
}));
vi.mock("@multica/core/permissions", () => ({
  canAssignAgentToIssue: () => ({ allowed: true }),
}));
vi.mock("@multica/core/workspace/hooks", () => ({
  useActorName: () => ({ getActorName: () => "Bash" }),
}));
vi.mock("@multica/core/workspace/queries", () => ({
  memberListOptions: () => ({ queryKey: ["members"] }),
  agentListOptions: () => ({ queryKey: ["agents"] }),
  squadListOptions: () => ({ queryKey: ["squads"] }),
}));
vi.mock("../../../common/actor-avatar", () => ({
  ActorAvatar: () => <span data-testid="actor-avatar" />,
}));

const SEARCH_PLACEHOLDER = "Assign to...";

function renderPicker(onUpdate: (updates: Partial<UpdateIssueRequest>) => void) {
  return render(
    <I18nProvider locale="en" resources={{ en: { issues: enIssues } }}>
      <AssigneePicker
        assigneeType={null}
        assigneeId={null}
        onUpdate={onUpdate}
        open
        onOpenChange={() => {}}
      />
    </I18nProvider>,
  );
}

function programsSection() {
  return within(screen.getByText("Programs").parentElement as HTMLElement);
}

describe("AssigneePicker programs", () => {
  it("lists enabled Programs in their own group and hides disabled ones", async () => {
    renderPicker(vi.fn());

    expect(await screen.findByText("Programs")).toBeInTheDocument();
    expect(programsSection().getByRole("button", { name: /Lint Check/ })).toBeInTheDocument();
    expect(programsSection().queryByRole("button", { name: /Disabled Check/ })).toBeNull();
  });

  it("keeps a same-named Program distinguishable from the member and agent", async () => {
    renderPicker(vi.fn());
    await screen.findByText("Programs");

    // One "Bash" per actor type — the Program row lives in its own group, so a
    // fuzzy name match can never silently pick the wrong actor.
    expect(screen.getAllByRole("button", { name: /Bash/ })).toHaveLength(3);
    expect(programsSection().getAllByRole("button", { name: /Bash/ })).toHaveLength(1);
  });

  it("submits the Program UUID, never the display name", async () => {
    const user = userEvent.setup();
    const onUpdate = vi.fn();
    renderPicker(onUpdate);

    await user.type(await screen.findByPlaceholderText(SEARCH_PLACEHOLDER), "lint");
    await user.click(programsSection().getByRole("button", { name: /Lint Check/ }));

    expect(onUpdate).toHaveBeenCalledWith({
      assignee_type: "program",
      assignee_id: LINT_PROGRAM_ID,
    });
  });

  it("commits the Program on Enter when it is the first match", async () => {
    const user = userEvent.setup();
    const onUpdate = vi.fn();
    renderPicker(onUpdate);

    await user.type(await screen.findByPlaceholderText(SEARCH_PLACEHOLDER), "lint");
    await user.keyboard("{Enter}");

    expect(onUpdate).toHaveBeenCalledWith({
      assignee_type: "program",
      assignee_id: LINT_PROGRAM_ID,
    });
  });

  it("offers no Program to a guest", async () => {
    members = [{ user_id: "user-1", name: "Ada Lovelace", role: "guest" }];
    try {
      renderPicker(vi.fn());
      await screen.findByPlaceholderText(SEARCH_PLACEHOLDER);
      expect(screen.queryByText("Programs")).not.toBeInTheDocument();
    } finally {
      members = [
        { user_id: "user-1", name: "Ada Lovelace", role: "member" },
        { user_id: "user-2", name: "Bash", role: "member" },
      ];
    }
  });
});
