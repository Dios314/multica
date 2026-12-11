// @vitest-environment jsdom
import { beforeEach, describe, expect, it } from "vitest";
import { useCommentTimelineViewStore } from "./comment-timeline-view-store";

describe("comment timeline view store", () => {
  beforeEach(() => {
    useCommentTimelineViewStore.setState({ reporterByIssue: {} });
  });

  it("starts with no stored preferences", () => {
    expect(useCommentTimelineViewStore.getState().reporterByIssue).toEqual({});
  });

  it("stores the selected reporter per issue", () => {
    const { setReporter } = useCommentTimelineViewStore.getState();

    setReporter("issue-1", "agent-1");
    setReporter("issue-2", "agent-2");

    const state = useCommentTimelineViewStore.getState();
    expect(state.reporterByIssue).toEqual({ "issue-1": "agent-1", "issue-2": "agent-2" });
  });

  it("stores an explicit no-reporter choice as an empty string", () => {
    const { setReporter } = useCommentTimelineViewStore.getState();

    setReporter("issue-1", null);

    expect(useCommentTimelineViewStore.getState().reporterByIssue["issue-1"]).toBe("");
  });

  it("leaves the state unchanged when the reporter choice repeats", () => {
    const { setReporter } = useCommentTimelineViewStore.getState();
    setReporter("issue-1", "agent-1");
    const before = useCommentTimelineViewStore.getState().reporterByIssue;

    setReporter("issue-1", "agent-1");
    expect(useCommentTimelineViewStore.getState().reporterByIssue).toBe(before);
  });

  it("distinguishes switching between an agent and no reporter", () => {
    const { setReporter } = useCommentTimelineViewStore.getState();

    setReporter("issue-1", "agent-1");
    setReporter("issue-1", null);
    expect(useCommentTimelineViewStore.getState().reporterByIssue["issue-1"]).toBe("");

    setReporter("issue-1", "agent-1");
    expect(useCommentTimelineViewStore.getState().reporterByIssue["issue-1"]).toBe("agent-1");
  });
});
