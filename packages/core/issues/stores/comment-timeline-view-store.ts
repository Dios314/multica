import { create } from "zustand";
import { createJSONStorage, persist } from "zustand/middleware";
import { createWorkspaceAwareStorage, registerForWorkspaceRehydration } from "../../platform/workspace-storage";
import { defaultStorage } from "../../platform/storage";

export type CommentTimelineSort = "newest" | "oldest";

/**
 * Per-issue comment timeline preferences: which agent is the issue's reporter,
 * and whether comment threads are shown newest or oldest first.
 *
 * `reporterByIssue` distinguishes "not chosen" from "explicitly none": an
 * absent entry falls back to the issue's agent assignee (or squad leader),
 * while an empty string means the reader picked "No reporter" and every agent
 * comment is treated as a non-reporter comment. Both maps are keyed by issue
 * id; the storage adapter namespaces them by workspace.
 */
interface CommentTimelineViewStore {
  reporterByIssue: Record<string, string>;
  sortByIssue: Record<string, CommentTimelineSort>;
  setReporter: (issueId: string, agentId: string | null) => void;
  setSort: (issueId: string, sort: CommentTimelineSort) => void;
}

export const useCommentTimelineViewStore = create<CommentTimelineViewStore>()(
  persist(
    (set) => ({
      reporterByIssue: {},
      sortByIssue: {},
      setReporter: (issueId, agentId) =>
        set((s) => {
          const next = agentId ?? "";
          if (s.reporterByIssue[issueId] === next) return s;
          return { reporterByIssue: { ...s.reporterByIssue, [issueId]: next } };
        }),
      setSort: (issueId, sort) =>
        set((s) => {
          if (s.sortByIssue[issueId] === sort) return s;
          return { sortByIssue: { ...s.sortByIssue, [issueId]: sort } };
        }),
    }),
    {
      name: "multica_comment_timeline_view",
      storage: createJSONStorage(() => createWorkspaceAwareStorage(defaultStorage)),
    },
  ),
);

registerForWorkspaceRehydration(() => useCommentTimelineViewStore.persist.rehydrate());
