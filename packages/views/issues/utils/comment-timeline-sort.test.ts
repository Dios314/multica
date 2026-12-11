// @vitest-environment node

import { describe, expect, it } from "vitest";
import {
  COMMENT_TIMELINE_SORT_DEFAULT_ENABLED,
  resolveCommentTimelineSort,
} from "./comment-timeline-sort";

describe("resolveCommentTimelineSort", () => {
  it("is disabled by default", () => {
    expect(COMMENT_TIMELINE_SORT_DEFAULT_ENABLED).toBe(false);
  });

  it("forces oldest while disabled, ignoring any stored preference", () => {
    expect(resolveCommentTimelineSort(false, "newest")).toBe("oldest");
    expect(resolveCommentTimelineSort(false, "oldest")).toBe("oldest");
    expect(resolveCommentTimelineSort(false, undefined)).toBe("oldest");
  });

  it("defaults to newest and honors the stored preference while enabled", () => {
    expect(resolveCommentTimelineSort(true, undefined)).toBe("newest");
    expect(resolveCommentTimelineSort(true, "newest")).toBe("newest");
    expect(resolveCommentTimelineSort(true, "oldest")).toBe("oldest");
  });
});
