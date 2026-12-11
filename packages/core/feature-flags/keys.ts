export const COMPOSIO_MCP_APPS_FLAG = "composio_mcp_apps";
// The newest/oldest comment sort control (custom.5/custom.6). Off unless the
// server publishes it: the timeline renders oldest-first and the control is
// hidden. The sort implementation and the newest-first thread head row stay
// in the codebase, so publishing this flag restores the feature without a
// client change.
export const COMMENT_TIMELINE_SORT_FLAG = "comment_timeline_sort";
export const PLUGINS_V1_FLAG = "plugins_v1";
export const BILLING_WORKSPACE_SUBSCRIPTIONS_FLAG =
  "billing_workspace_subscriptions";
// Guests (MUL-9420): free, seatless members limited to shared projects. Not a
// flag of its own: the server reports whether this deployment offers adding
// guests (always on self-host; on Cloud once billing launches), and the plan
// then decides through the "guests" paid feature.
export const WORKSPACE_GUESTS_FLAG = "workspace_guests";
// The 365-day range on the workspace dashboard (MUL-9490). Servers that
// support it publish it on by default; a missing key reads as off, so the
// range is never offered to a server that predates it.
export const DASHBOARD_HISTORY_365D_FLAG = "dashboard_history_365d";
