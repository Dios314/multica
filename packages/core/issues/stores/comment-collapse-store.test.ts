// @vitest-environment jsdom
import { beforeAll, beforeEach, describe, expect, it } from "vitest";
import { useCommentCollapseStore } from "./comment-collapse-store";

// Node 25 ships a partial `localStorage` shim under jsdom that's missing
// `clear`/`removeItem`; replace it with a real in-memory Storage so persist
// can round-trip values.
beforeAll(() => {
  if (typeof globalThis.localStorage?.setItem !== "function") {
    const values = new Map<string, string>();
    const storage: Storage = {
      get length() { return values.size; },
      clear: () => values.clear(),
      getItem: (k) => values.get(k) ?? null,
      key: (i) => Array.from(values.keys())[i] ?? null,
      removeItem: (k) => { values.delete(k); },
      setItem: (k, v) => { values.set(k, v); },
    };
    Object.defineProperty(globalThis, "localStorage", { configurable: true, value: storage });
    Object.defineProperty(window, "localStorage", { configurable: true, value: storage });
  }
});

describe("comment collapse store", () => {
  beforeEach(() => {
    useCommentCollapseStore.setState({ collapsedByIssue: {}, expandedByIssue: {} });
  });

  it("toggle collapses and expands a single comment", () => {
    const { toggle } = useCommentCollapseStore.getState();

    toggle("issue-1", "c1");
    expect(useCommentCollapseStore.getState().isCollapsed("issue-1", "c1")).toBe(true);
    expect(useCommentCollapseStore.getState().isCollapsed("issue-1", "c2")).toBe(false);

    toggle("issue-1", "c1");
    expect(useCommentCollapseStore.getState().isCollapsed("issue-1", "c1")).toBe(false);
    expect(useCommentCollapseStore.getState().collapsedByIssue).toEqual({});
  });

  it("collapseAll replaces the issue's collapsed set and dedupes ids", () => {
    const { toggle, collapseAll } = useCommentCollapseStore.getState();
    toggle("issue-1", "stale");
    toggle("issue-2", "kept");

    collapseAll("issue-1", ["c1", "c2", "c1"]);

    const state = useCommentCollapseStore.getState();
    expect(state.collapsedByIssue["issue-1"]).toEqual(["c1", "c2"]);
    expect(state.isCollapsed("issue-1", "stale")).toBe(false);
    expect(state.isCollapsed("issue-2", "kept")).toBe(true);
  });

  it("collapseAll with no ids clears the issue entry", () => {
    const { collapseAll } = useCommentCollapseStore.getState();
    collapseAll("issue-1", ["c1"]);

    collapseAll("issue-1", []);
    expect(useCommentCollapseStore.getState().collapsedByIssue).toEqual({});

    const before = useCommentCollapseStore.getState().collapsedByIssue;
    collapseAll("issue-1", []);
    expect(useCommentCollapseStore.getState().collapsedByIssue).toBe(before);
  });

  it("expandAll clears one issue without touching others", () => {
    const { collapseAll, expandAll } = useCommentCollapseStore.getState();
    collapseAll("issue-1", ["c1", "c2"]);
    collapseAll("issue-2", ["c9"]);

    expandAll("issue-1");

    const state = useCommentCollapseStore.getState();
    expect(state.collapsedByIssue["issue-1"]).toBeUndefined();
    expect(state.collapsedByIssue["issue-2"]).toEqual(["c9"]);

    const before = state.collapsedByIssue;
    expandAll("issue-1");
    expect(useCommentCollapseStore.getState().collapsedByIssue).toBe(before);
  });

  it("setOpen records explicit opens that override the default-collapsed state", () => {
    const { collapseAll, setOpen } = useCommentCollapseStore.getState();
    collapseAll("issue-1", ["c1", "c2"]);

    setOpen("issue-1", "c1", true);

    const state = useCommentCollapseStore.getState();
    expect(state.isCollapsed("issue-1", "c1")).toBe(false);
    expect(state.isExpanded("issue-1", "c1")).toBe(true);
    expect(state.collapsedByIssue["issue-1"]).toEqual(["c2"]);
    expect(state.expandedByIssue["issue-1"]).toEqual(["c1"]);
    expect(state.isCollapsed("issue-1", "c2")).toBe(true);
    expect(state.isExpanded("issue-1", "c2")).toBe(false);

    setOpen("issue-1", "c1", false);
    expect(useCommentCollapseStore.getState().collapsedByIssue["issue-1"]).toEqual(["c2", "c1"]);
    expect(useCommentCollapseStore.getState().expandedByIssue["issue-1"]).toBeUndefined();
  });

  it("setOpen is reference-stable when the thread is already in the requested state", () => {
    const { setOpen } = useCommentCollapseStore.getState();
    setOpen("issue-1", "c1", true);
    const before = useCommentCollapseStore.getState();
    expect(before.isCollapsed("issue-1", "c1")).toBe(false);
    expect(before.isExpanded("issue-1", "c1")).toBe(true);

    setOpen("issue-1", "c1", true);
    expect(useCommentCollapseStore.getState().collapsedByIssue).toBe(before.collapsedByIssue);
    expect(useCommentCollapseStore.getState().expandedByIssue).toBe(before.expandedByIssue);

    setOpen("issue-1", "c2", false);
    const collapsedBefore = useCommentCollapseStore.getState().collapsedByIssue;
    setOpen("issue-1", "c2", false);
    expect(useCommentCollapseStore.getState().collapsedByIssue).toBe(collapsedBefore);
  });

  it("toggle closes an explicitly opened default-collapsed thread", () => {
    const { collapseAll, setOpen, toggle } = useCommentCollapseStore.getState();
    collapseAll("issue-1", ["c1"]);
    setOpen("issue-1", "c1", true);

    toggle("issue-1", "c1");

    const state = useCommentCollapseStore.getState();
    expect(state.isCollapsed("issue-1", "c1")).toBe(true);
    expect(state.isExpanded("issue-1", "c1")).toBe(false);
  });

  it("collapseAll clears explicit opens", () => {
    const { collapseAll, setOpen } = useCommentCollapseStore.getState();
    setOpen("issue-1", "c1", true);

    collapseAll("issue-1", ["c2"]);

    const state = useCommentCollapseStore.getState();
    expect(state.expandedByIssue).toEqual({});
    expect(state.collapsedByIssue["issue-1"]).toEqual(["c2"]);
  });

  it("expandAll(ids) clears collapsed threads and marks the ids open", () => {
    const { collapseAll, expandAll } = useCommentCollapseStore.getState();
    collapseAll("issue-1", ["c1", "c2"]);
    expandAll("issue-2");

    expandAll("issue-1", ["c1", "c2", "c1"]);

    const state = useCommentCollapseStore.getState();
    expect(state.collapsedByIssue["issue-1"]).toBeUndefined();
    expect(state.expandedByIssue["issue-1"]).toEqual(["c1", "c2"]);
    expect(state.isExpanded("issue-1", "c1")).toBe(true);
    expect(state.isExpanded("issue-1", "c2")).toBe(true);
  });
});
