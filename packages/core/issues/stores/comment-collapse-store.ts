import { create } from "zustand";
import { createJSONStorage, persist } from "zustand/middleware";
import { createWorkspaceAwareStorage, registerForWorkspaceRehydration } from "../../platform/workspace-storage";
import { defaultStorage } from "../../platform/storage";

/**
 * Tracks which comment threads are collapsed, keyed by issue ID.
 * `collapsedByIssue` holds threads the reader explicitly collapsed;
 * `expandedByIssue` holds threads the reader explicitly opened even though
 * they start collapsed for the issue's reporter preference. Threads in
 * neither set follow the default (expanded).
 */
interface CommentCollapseStore {
  collapsedByIssue: Record<string, string[]>;
  expandedByIssue: Record<string, string[]>;
  isCollapsed: (issueId: string, commentId: string) => boolean;
  isExpanded: (issueId: string, commentId: string) => boolean;
  toggle: (issueId: string, commentId: string) => void;
  /** Record the reader's explicit open/closed state for one thread. */
  setOpen: (issueId: string, commentId: string, open: boolean) => void;
  /** Replace the issue's collapsed set with `commentIds` (fold-all). */
  collapseAll: (issueId: string, commentIds: readonly string[]) => void;
  /**
   * Clear the issue's collapsed set (unfold-all) and mark `commentIds` open,
   * so a fold-all/unfold-all command also overrides threads that start
   * collapsed under the reporter preference.
   */
  expandAll: (issueId: string, commentIds?: readonly string[]) => void;
}

function withIssueIds(
  byIssue: Record<string, string[]>,
  issueId: string,
  ids: readonly string[],
) {
  if (ids.length === 0) {
    if (!(issueId in byIssue)) return byIssue;
    const { [issueId]: _, ...rest } = byIssue;
    return rest;
  }
  const unique = [...new Set(ids)];
  const current = byIssue[issueId];
  if (current && current.length === unique.length && current.every((id, i) => id === unique[i])) {
    return byIssue;
  }
  return { ...byIssue, [issueId]: unique };
}

export const useCommentCollapseStore = create<CommentCollapseStore>()(
  persist(
    (set, get) => ({
      collapsedByIssue: {},
      expandedByIssue: {},
      isCollapsed: (issueId, commentId) => {
        const ids = get().collapsedByIssue[issueId];
        return ids ? ids.includes(commentId) : false;
      },
      isExpanded: (issueId, commentId) => {
        const ids = get().expandedByIssue[issueId];
        return ids ? ids.includes(commentId) : false;
      },
      setOpen: (issueId, commentId, open) =>
        set((s) => {
          const currentCollapsed = s.collapsedByIssue[issueId] ?? [];
          const currentExpanded = s.expandedByIssue[issueId] ?? [];
          const collapsed = currentCollapsed.includes(commentId);
          const expanded = currentExpanded.includes(commentId);
          if (open ? (!collapsed && expanded) : (collapsed && !expanded)) return s;
          return {
            collapsedByIssue: withIssueIds(
              s.collapsedByIssue,
              issueId,
              open ? currentCollapsed.filter((id) => id !== commentId) : [...currentCollapsed, commentId],
            ),
            expandedByIssue: withIssueIds(
              s.expandedByIssue,
              issueId,
              open ? [...currentExpanded, commentId] : currentExpanded.filter((id) => id !== commentId),
            ),
          };
        }),
      toggle: (issueId, commentId) =>
        get().setOpen(issueId, commentId, get().isCollapsed(issueId, commentId)),
      collapseAll: (issueId, commentIds) =>
        set((s) => ({
          collapsedByIssue: withIssueIds(s.collapsedByIssue, issueId, commentIds),
          expandedByIssue: withIssueIds(s.expandedByIssue, issueId, []),
        })),
      expandAll: (issueId, commentIds = []) =>
        set((s) => ({
          collapsedByIssue: withIssueIds(s.collapsedByIssue, issueId, []),
          expandedByIssue: withIssueIds(s.expandedByIssue, issueId, commentIds),
        })),
    }),
    {
      name: "multica_comment_collapse",
      storage: createJSONStorage(() => createWorkspaceAwareStorage(defaultStorage)),
    },
  ),
);

registerForWorkspaceRehydration(() => useCommentCollapseStore.persist.rehydrate());
