// Program preview chips: an accepted @program mention says it will start one
// run (no steer/skip menu — a Program has no turn to steer), and a refused one
// is named from the author's own draft.
import { describe, expect, it, vi } from "vitest";
import { screen } from "@testing-library/react";
import { renderWithI18n } from "../../test/i18n";
import { CommentTriggerChips } from "./comment-trigger-chips";

vi.mock("@multica/core/agents", () => ({
  useAgentPresenceDetail: () => ({ availability: "online", workload: "idle" }),
}));

vi.mock("@multica/core/api", () => ({
  api: { getBaseUrl: () => "https://api.example.test" },
}));

vi.mock("@multica/core/paths", () => ({
  useCurrentWorkspace: () => ({ id: "ws-1" }),
}));

vi.mock("../../common/actor-avatar", () => ({
  AgentStatusDot: () => <span data-testid="status-dot" />,
}));

const PROGRAM_ID = "11111111-1111-4111-8111-111111111111";

describe("CommentTriggerChips programs", () => {
  it("renders nothing without programs, recipients or blocked targets", () => {
    const { container } = renderWithI18n(
      <CommentTriggerChips recipients={[]} onActionChange={vi.fn()} />,
    );
    expect(container).toBeEmptyDOMElement();
  });

  it("announces that each mentioned Program will start, with no action menu", () => {
    renderWithI18n(
      <CommentTriggerChips
        recipients={[]}
        programs={[{ id: PROGRAM_ID, name: "Bash", source: "mention_program", reason: "" }]}
        onActionChange={vi.fn()}
      />,
    );

    expect(screen.getByText("Bash")).toBeInTheDocument();
    expect(screen.getByText("Will start when sent")).toBeInTheDocument();
    expect(screen.queryByRole("button")).toBeNull();
  });

  it("names a refused Program from the draft markup without disclosing a new name", () => {
    renderWithI18n(
      <CommentTriggerChips
        recipients={[]}
        blocked={[
          {
            target_type: "program",
            target_id: PROGRAM_ID,
            status: "blocked",
            reason_code: "invocation_not_allowed",
          },
        ]}
        draftContent={`[@Bash](mention://program/${PROGRAM_ID}) please`}
        onActionChange={vi.fn()}
      />,
    );

    expect(screen.getByText("Bash")).toBeInTheDocument();
    expect(screen.getByText(/no permission/i)).toBeInTheDocument();
  });
});
