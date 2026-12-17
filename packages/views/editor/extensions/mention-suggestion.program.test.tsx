// Program mention targets: offered only where a body can actually start one
// (Issue comment composers opt in), never to a guest, never for a disabled
// Program, and always by stable UUID.
import { createRef } from "react";
import { describe, expect, it, vi, beforeEach } from "vitest";
import { render, screen } from "@testing-library/react";
import { I18nProvider } from "@multica/core/i18n/react";
import { workspaceKeys } from "@multica/core/workspace/queries";
import { issueKeys, PAGINATED_CATEGORIES } from "@multica/core/issues/queries";
import { projectKeys } from "@multica/core/projects/queries";
import { docKeys } from "@multica/core/docs";
import { programKeys } from "@multica/core/programs/queries";
import type { IssueStatusCategory, ListIssuesCache, ListProgramsResponse } from "@multica/core/types";
import type { QueryClient } from "@tanstack/react-query";
import enCommon from "../../locales/en/common.json";
import enAuth from "../../locales/en/auth.json";
import enSettings from "../../locales/en/settings.json";
import enEditor from "../../locales/en/editor.json";
import enIssues from "../../locales/en/issues.json";

vi.mock("@multica/core/platform", () => ({ getCurrentWsId: () => "ws-1" }));

vi.mock("@multica/core/issue-statuses/hooks", () => ({
  useIssueStatuses: () => ({ iconOf: () => null, colorOf: () => null }),
}));

const authState = { user: { id: "u1" } as { id: string } | null, role: "member" as string };
vi.mock("@multica/core/auth", () => ({
  useAuthStore: { getState: () => authState },
}));

vi.mock("../../common/actor-avatar", () => ({
  ActorAvatar: ({ actorId }: { actorId: string }) => <span data-testid={`actor-${actorId}`} />,
}));

const searchIssuesMock = vi.fn();
const searchProjectsMock = vi.fn();
vi.mock("@multica/core/api", () => ({
  api: {
    get searchIssues() {
      return searchIssuesMock;
    },
    get searchProjects() {
      return searchProjectsMock;
    },
  },
}));

import { createMentionSuggestion, MentionList, type MentionItem, type MentionListRef } from "./mention-suggestion";

const BASH_PROGRAM_ID = "11111111-1111-4111-8111-111111111111";
const DISABLED_PROGRAM_ID = "22222222-2222-4222-8222-222222222222";

const PROGRAMS: ListProgramsResponse = {
  programs: [
    {
      id: BASH_PROGRAM_ID,
      workspace_id: "ws-1",
      name: "Bash",
      description: "",
      kind: "bash",
      current_version: 1,
      revision: 1,
      disabled_at: null,
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
    },
    {
      id: DISABLED_PROGRAM_ID,
      workspace_id: "ws-1",
      name: "Disabled Check",
      description: "",
      kind: "bash",
      current_version: 1,
      revision: 1,
      disabled_at: "2026-01-02T00:00:00Z",
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-02T00:00:00Z",
    },
  ],
  total: 2,
};

function fakeQc(options: { programs?: ListProgramsResponse | null; members?: unknown[] } = {}): QueryClient {
  const map = new Map<string, unknown>();
  map.set(JSON.stringify(workspaceKeys.members("ws-1")), options.members ?? [{ user_id: "u1", name: "Ada", role: "member" }]);
  map.set(JSON.stringify(workspaceKeys.agents("ws-1")), []);
  map.set(JSON.stringify(workspaceKeys.squads("ws-1")), []);
  const byStatus: ListIssuesCache["byStatus"] = {};
  for (const status of PAGINATED_CATEGORIES) {
    byStatus[status as IssueStatusCategory] = { issues: [] as never, total: 0 };
  }
  map.set(JSON.stringify(issueKeys.list("ws-1")), { byStatus } satisfies ListIssuesCache);
  map.set(JSON.stringify(projectKeys.list("ws-1")), { projects: [], total: 0 });
  map.set(JSON.stringify(docKeys.tree("ws-1")), { folders: [], docs: [] });
  if (options.programs !== null) {
    map.set(JSON.stringify(programKeys.list("ws-1")), options.programs ?? PROGRAMS);
  }
  return {
    prefetchQuery: vi.fn(),
    getQueryData: (key: readonly unknown[]) => map.get(JSON.stringify(key)),
    getQueriesData: () => [],
  } as unknown as QueryClient;
}

function itemArgs(query: string) {
  return { query, editor: {} as never, signal: new AbortController().signal };
}

function itemsFor(qc: QueryClient, query: string, includePrograms: boolean): MentionItem[] {
  return createMentionSuggestion(qc, { includePrograms }).items!(itemArgs(query)) as MentionItem[];
}

describe("createMentionSuggestion programs", () => {
  beforeEach(() => {
    searchIssuesMock.mockReset();
    searchProjectsMock.mockReset();
    searchIssuesMock.mockResolvedValue({ issues: [], total: 0 });
    searchProjectsMock.mockResolvedValue({ projects: [], total: 0 });
    Element.prototype.scrollIntoView = vi.fn();
    authState.role = "member";
  });

  it("offers no Program where the body cannot start one", () => {
    const items = itemsFor(fakeQc(), "bash", false);
    expect(items.some((item) => item.type === "program")).toBe(false);
  });

  it("offers enabled Programs by stable UUID and skips disabled ones", () => {
    const items = itemsFor(fakeQc(), "bash", true);
    const programs = items.filter((item) => item.type === "program");
    expect(programs).toEqual([
      expect.objectContaining({ id: BASH_PROGRAM_ID, label: "Bash", type: "program" }),
    ]);
  });

  it("never offers a Program to a guest", () => {
    const qc = fakeQc({ members: [{ user_id: "u1", name: "Ada", role: "guest" }] });
    expect(itemsFor(qc, "bash", true).some((item) => item.type === "program")).toBe(false);
  });

  it("warms the Program list on the first @ when nothing is cached", () => {
    const qc = fakeQc({ programs: null });
    itemsFor(qc, "bash", true);
    expect(qc.prefetchQuery).toHaveBeenCalled();
  });
});

describe("MentionList programs", () => {
  beforeEach(() => {
    searchIssuesMock.mockReset();
    searchProjectsMock.mockReset();
    searchIssuesMock.mockResolvedValue({ issues: [], total: 0 });
    searchProjectsMock.mockResolvedValue({ projects: [], total: 0 });
    Element.prototype.scrollIntoView = vi.fn();
  });

  it("labels the Program row and commits it on Enter", () => {
    const command = vi.fn();
    const ref = createRef<MentionListRef>();
    render(
      <I18nProvider
        locale="en"
        resources={{ en: { common: enCommon, auth: enAuth, settings: enSettings, editor: enEditor, issues: enIssues } }}
      >
        <MentionList
          ref={ref}
          items={[{ id: BASH_PROGRAM_ID, label: "Bash", type: "program" }]}
          query="bash"
          command={command}
        />
      </I18nProvider>,
    );

    expect(screen.getByText("Programs")).toBeInTheDocument();
    expect(screen.getByText("Program")).toBeInTheDocument();

    const handled = ref.current!.onKeyDown({ event: new KeyboardEvent("keydown", { key: "Enter" }) });
    expect(handled).toBe(true);
    expect(command).toHaveBeenCalledWith(
      expect.objectContaining({ id: BASH_PROGRAM_ID, type: "program" }),
    );
  });
});
