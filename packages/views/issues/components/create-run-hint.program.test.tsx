// Program create-preview: a Program either starts exactly one run or is
// refused, so the hint must never read as "parked" and must never claim a start
// the server did not predict.
import { describe, expect, it, vi } from "vitest";
import { screen } from "@testing-library/react";
import { renderWithI18n } from "../../test/i18n";
import { CreateRunHint } from "./create-run-hint";

const previewResult: {
  triggers: unknown[];
  programs: unknown[];
  blocked: unknown[];
  totalCount: number;
  isLoading: boolean;
  lastParams?: { assigneeType?: string | null; projectId?: string | null };
} = {
  triggers: [],
  programs: [],
  blocked: [],
  totalCount: 0,
  isLoading: false,
};

vi.mock("../hooks/use-issue-trigger-preview", () => ({
  useIssueTriggerPreview: (params: { assigneeType?: string | null; projectId?: string | null }) => {
    previewResult.lastParams = params;
    return { ...previewResult };
  },
}));

vi.mock("@multica/core/workspace/hooks", () => ({
  useActorName: () => ({ getActorName: () => "Bash" }),
}));

vi.mock("../../common/actor-avatar", () => ({
  ActorAvatar: () => <span data-testid="actor-avatar" />,
}));

const PROGRAM_ID = "11111111-1111-4111-8111-111111111111";

describe("CreateRunHint programs", () => {
  it("previews the prospective project so admission is judged against it", () => {
    previewResult.programs = [{ issue_id: "", program_id: PROGRAM_ID, name: "Bash", source: "issue_assign_program" }];
    previewResult.totalCount = 1;

    renderWithI18n(
      <CreateRunHint assigneeType="program" assigneeId={PROGRAM_ID} status="todo" projectId="proj-1" />,
    );

    expect(screen.getByText("Program Bash will run once right after creation.")).toBeInTheDocument();
    expect(previewResult.lastParams).toMatchObject({ assigneeType: "program", projectId: "proj-1" });
  });

  it("names a refused Program's reason instead of promising a start", () => {
    previewResult.programs = [];
    previewResult.totalCount = 0;
    previewResult.blocked = [
      {
        issue_id: "",
        target_type: "program",
        target_id: PROGRAM_ID,
        status: "blocked",
        reason_code: "invocation_not_allowed",
      },
    ];

    renderWithI18n(
      <CreateRunHint assigneeType="program" assigneeId={PROGRAM_ID} status="todo" projectId="proj-1" />,
    );

    expect(screen.getByText(/This Program won't start/)).toBeInTheDocument();
    expect(screen.queryByText(/will run once/)).toBeNull();
  });

  it("treats a server without a Program verdict as unknown, never as a start", () => {
    previewResult.programs = [];
    previewResult.blocked = [];
    previewResult.totalCount = 0;

    renderWithI18n(
      <CreateRunHint assigneeType="program" assigneeId={PROGRAM_ID} status="todo" projectId={null} />,
    );

    expect(screen.getByText(/This Program won't start/)).toBeInTheDocument();
  });
});
