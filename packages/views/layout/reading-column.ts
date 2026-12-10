import type { ReadingWidth } from "@multica/core/appearance";

/**
 * The reading column shared by the issue detail page and chat.
 *
 * The column widens with its host instead of parking at a fixed 896px: 70% of
 * the nearest `@container`, never below 56rem (the old cap, so laptop widths
 * are unchanged) and never above 70rem. Hosts mark that container; without one
 * `cqi` falls back to the viewport, which still lands inside the clamp.
 *
 * Everything in the column shares its edges, prose included. The upper bound
 * is what keeps lines of text readable, so raise it with that in mind.
 */
export const READING_COLUMN = "mx-auto w-full max-w-[var(--content-max-width,clamp(56rem,70cqi,70rem))]";

/**
 * The issue page's reading column. Chat keeps READING_COLUMN: the width
 * preference applies to issues only.
 *
 * "auto" keeps the comfortable clamp until the host container reaches 1600px,
 * then widens to 1600px; the container query keeps that decision on the
 * content panel itself, so the right sidebar opening does not force a wide
 * column into a narrower panel. The pinned modes override the container.
 */
export const ISSUE_READING_COLUMN = "mx-auto w-full";
export const ISSUE_READING_WIDTH_CLASS = {
  auto: "max-w-[var(--content-max-width,clamp(56rem,70cqi,70rem))] @min-[1600px]:max-w-[1600px]",
  comfortable: "max-w-[var(--content-max-width,clamp(56rem,70cqi,70rem))]",
  wide: "max-w-[1600px]",
  full: "max-w-none",
} satisfies Record<ReadingWidth, string>;
