import { create } from "zustand";
import { createJSONStorage, persist } from "zustand/middleware";
import { createWorkspaceAwareStorage, registerForWorkspaceRehydration } from "../../platform/workspace-storage";
import { defaultStorage } from "../../platform/storage";

/**
 * Per-issue comment timeline preferences: which agent is the issue's reporter.
 *
 * `reporterByIssue` distinguishes "not chosen" from "explicitly none": an
 * absent entry falls back to the issue's agent assignee (or squad leader),
 * while an empty string means the reader picked "No reporter" and every agent
 * comment is treated as a non-reporter comment. The map is keyed by issue id;
 * the storage adapter namespaces it by workspace.
 */
interface CommentTimelineViewStore {
  reporterByIssue: Record<string, string>;
  setReporter: (issueId: string, agentId: string | null) => void;
}

export const useCommentTimelineViewStore = create<CommentTimelineViewStore>()(
  persist(
    (set) => ({
      reporterByIssue: {},
      setReporter: (issueId, agentId) =>
        set((s) => {
          const next = agentId ?? "";
          if (s.reporterByIssue[issueId] === next) return s;
          return { reporterByIssue: { ...s.reporterByIssue, [issueId]: next } };
        }),
    }),
    {
      name: "multica_comment_timeline_view",
      storage: createJSONStorage(() => createWorkspaceAwareStorage(defaultStorage)),
    },
  ),
);

registerForWorkspaceRehydration(() => useCommentTimelineViewStore.persist.rehydrate());
