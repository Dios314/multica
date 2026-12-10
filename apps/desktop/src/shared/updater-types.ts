export interface UpdaterPreferences {
  automaticUpdates: boolean;
}

/** What the renderer sees: the saved preference plus the build's update policy. */
export interface UpdaterPreferencesView extends UpdaterPreferences {
  /** A custom build: the official feed stays off and upgrades are manual. */
  manualUpdates: boolean;
}

export type UpdaterFailureReason = "unavailable" | "network" | "manual" | "unknown";

export type UpdaterDownloadState =
  | { status: "idle" }
  | { status: "downloading"; version: string }
  | { status: "downloaded"; version: string }
  | { status: "error"; reason: UpdaterFailureReason };

export type ManualUpdateCheckResult =
  | {
      ok: true;
      currentVersion: string;
      latestVersion: string;
      available: boolean;
      downloadState: UpdaterDownloadState;
    }
  | { ok: false; error: string; reason: UpdaterFailureReason };
