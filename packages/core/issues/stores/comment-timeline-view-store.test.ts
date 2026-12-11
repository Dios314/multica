// @vitest-environment jsdom
import { beforeEach, describe, expect, it } from "vitest";
import { useCommentTimelineViewStore } from "./comment-timeline-view-store";

describe("comment timeline view store", () => {
  beforeEach(() => {
    useCommentTimelineViewStore.setState({ reporterByIssue: {}, sortByIssue: {} });
  });

  it("starts with no stored preferences", () => {
    const state = useCommentTimelineViewStore.getState();
    expect(state.reporterByIssue).toEqual({});
    expect(state.sortByIssue).toEqual({});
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

  it("stores the sort direction per issue", () => {
    const { setSort } = useCommentTimelineViewStore.getState();

    setSort("issue-1", "oldest");
    setSort("issue-2", "newest");

    expect(useCommentTimelineViewStore.getState().sortByIssue).toEqual({
      "issue-1": "oldest",
      "issue-2": "newest",
    });
  });

  it("leaves the state unchanged when the sort choice repeats", () => {
    const { setSort } = useCommentTimelineViewStore.getState();
    setSort("issue-1", "oldest");
    const before = useCommentTimelineViewStore.getState().sortByIssue;

    setSort("issue-1", "oldest");
    expect(useCommentTimelineViewStore.getState().sortByIssue).toBe(before);
  });

  it("keeps reporter and sort preferences independent", () => {
    const { setReporter, setSort } = useCommentTimelineViewStore.getState();

    setReporter("issue-1", "agent-1");
    setSort("issue-1", "oldest");
    setReporter("issue-2", null);

    const state = useCommentTimelineViewStore.getState();
    expect(state.reporterByIssue).toEqual({ "issue-1": "agent-1", "issue-2": "" });
    expect(state.sortByIssue).toEqual({ "issue-1": "oldest" });
  });
});
