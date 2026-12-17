// A trusted Program result comment renders through the read-only result view and
// never through Markdown; a lookalike JSON comment from a person stays ordinary
// content.
import { describe, expect, it, vi } from "vitest";
import { screen, within } from "@testing-library/react";
import { forwardRef, type ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { TimelineEntry } from "@multica/core/types";
import { renderWithI18n } from "../../test/i18n";

vi.mock("@multica/core/permissions", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@multica/core/permissions")>()),
  useIsGuest: () => false,
}));
vi.mock("@multica/core/api", () => ({
  api: { uploadFile: vi.fn() },
  dispatchReasonCode: () => undefined,
  errorCode: () => undefined,
}));

vi.mock("../../navigation", () => ({
  useNavigation: () => ({
    push: vi.fn(),
    pathname: "/acme/issues",
    getShareableUrl: (p: string) => `https://app.example${p}`,
  }),
}));

vi.mock("@multica/core/workspace/hooks", () => ({
  useActorName: () => ({ getActorName: () => "Ada" }),
}));

vi.mock("../../common/actor-avatar", () => ({
  ActorAvatar: () => null,
}));

vi.mock("../hooks/use-comment-trigger-preview", () => ({
  useCommentTriggerPreview: () => ({ agents: [], programs: [], blocked: [] }),
}));

vi.mock("../../editor", async () => ({
  ...(await vi.importActual<typeof import("../../editor/use-upload-gate")>("../../editor/use-upload-gate")),
  ...(await vi.importActual<typeof import("../../editor/use-lazy-editor")>("../../editor/use-lazy-editor")),
  ...(await vi.importActual<typeof import("../../editor/use-composer-submit")>("../../editor/use-composer-submit")),
  useEditorUpload: () => ({ uploadWithToast: vi.fn(), upload: vi.fn(), uploading: false }),
  useFileDropZone: () => ({ isDragOver: false, dropZoneProps: {} }),
  FileDropOverlay: () => null,
  ReadonlyContent: ({ content }: { content: string }) => <div data-testid="readonly-content">{content}</div>,
  Attachment: () => null,
  AttachmentDownloadProvider: ({ children }: { children: ReactNode }) => <>{children}</>,
  ContentEditor: forwardRef(function MockContentEditor() {
    return <textarea data-testid="editor" />;
  }),
}));

import { CommentCard } from "./comment-card";

const PROGRAM_ID = "11111111-1111-4111-8111-111111111111";
const RUN_ID = "22222222-2222-4222-8222-222222222222";

function entry(extra: Partial<TimelineEntry>): TimelineEntry {
  return {
    type: "comment",
    id: "c1",
    actor_type: "member",
    actor_id: "user-1",
    content: "hello",
    parent_id: null,
    comment_type: "comment",
    reactions: [],
    attachments: [],
    created_at: "2026-09-11T07:00:00Z",
    updated_at: "2026-09-11T07:00:00Z",
    revision: 1,
    ...extra,
  };
}

function programResultEntry(overrides: Partial<TimelineEntry> = {}): TimelineEntry {
  return entry({
    actor_type: "program",
    actor_id: PROGRAM_ID,
    program_id: PROGRAM_ID,
    run_id: RUN_ID,
    program_run_id: RUN_ID,
    content: '{"stdout":"ok","stderr":"boom","exitcode":7}',
    program_result: {
      program_id: PROGRAM_ID,
      program_name: "Bash",
      run_id: RUN_ID,
      state: "failed",
      exitcode: 7,
    },
    ...overrides,
  });
}

function renderCard(root: TimelineEntry) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return renderWithI18n(
    <QueryClientProvider client={qc}>
      <CommentCard
        issueId="issue-1"
        entry={root}
        replies={[]}
        currentUserId="user-1"
        onReply={vi.fn().mockResolvedValue(true)}
        onEdit={vi.fn().mockResolvedValue(undefined)}
        onDelete={vi.fn()}
        onToggleReaction={vi.fn()}
      />
    </QueryClientProvider>,
  );
}

describe("CommentCard — Program result comments", () => {
  it("renders a trusted result through the read-only view, not as Markdown", () => {
    renderCard(programResultEntry());

    const view = document.querySelector("[data-program-result]") as HTMLElement;
    expect(view).not.toBeNull();
    expect(within(view).getByText("Bash")).toBeInTheDocument();
    expect(within(view).getByText("Failed")).toBeInTheDocument();
    expect(within(view).getByRole("button", { name: /Standard output/ })).toBeInTheDocument();
    expect(screen.queryByTestId("readonly-content")).toBeNull();
  });

  it("leaves a lookalike JSON comment from a person as ordinary content", () => {
    renderCard(
      entry({
        content: '{"stdout":"ok","stderr":"","exitcode":0}',
      }),
    );

    expect(screen.getByTestId("readonly-content")).toHaveTextContent('{"stdout":"ok"');
    expect(screen.queryByRole("button", { name: /Standard output/ })).toBeNull();
  });

  it("shows a summary-mode result as an inert label", () => {
    renderCard(
      programResultEntry({
        content: "Program result: succeeded (exit 0)",
        program_result: {
          program_id: PROGRAM_ID,
          program_name: "Bash",
          run_id: RUN_ID,
          state: "succeeded",
          exitcode: 0,
          summary: true,
        },
      }),
    );

    expect(screen.getByText("Program result: succeeded (exit 0)")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /Standard output/ })).toBeNull();
    expect(screen.queryByTestId("readonly-content")).toBeNull();
  });

  it("stays inert when a trusted body cannot be read", () => {
    renderCard(programResultEntry({ content: "<b>not a result</b>" }));

    expect(screen.getByText("This result could not be read.")).toBeInTheDocument();
    expect(screen.queryByTestId("readonly-content")).toBeNull();
    expect(document.querySelector("b")).toBeNull();
  });
});
