import type { CommentTimelineSort } from "@multica/core/issues/stores";

/**
 * Default for the newest/oldest comment sort feature. Off: the sort control
 * is hidden and the timeline renders oldest-first.
 */
export const COMMENT_TIMELINE_SORT_DEFAULT_ENABLED = false;

/**
 * Resolve the sort the timeline actually renders. A disabled feature ignores
 * both the stored preference and the newest-first default, so an issue whose
 * localStorage still holds "newest" reads as "oldest" without clearing it.
 */
export function resolveCommentTimelineSort(
  enabled: boolean,
  preference: CommentTimelineSort | undefined,
): CommentTimelineSort {
  if (!enabled) return "oldest";
  return preference ?? "newest";
}
