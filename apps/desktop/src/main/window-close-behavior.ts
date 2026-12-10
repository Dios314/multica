import type { BrowserWindow } from "electron";

/**
 * Set once a quit has passed every gate — tray/menu Quit, the updater's
 * install flow, or the OS ending the session. Before that, a Windows main
 * window's close hides it to the tray instead of destroying it.
 */
export interface CloseToTrayState {
  quitting: boolean;
}

export function createCloseToTrayState(): CloseToTrayState {
  return { quitting: false };
}

export function shouldHideOnClose(
  platform: NodeJS.Platform,
  state: CloseToTrayState,
): boolean {
  return platform === "win32" && !state.quitting;
}

type CloseToTrayWindow = Pick<BrowserWindow, "hide" | "on">;

/**
 * Windows main windows hide to the existing daemon tray when the user closes
 * them, keeping the app and any running tasks alive. Dedicated issue windows
 * are views of a main window and keep their normal close.
 */
export function installCloseToTray(
  window: CloseToTrayWindow,
  state: CloseToTrayState,
  platform: NodeJS.Platform = process.platform,
): void {
  window.on("close", (event) => {
    if (!shouldHideOnClose(platform, state)) return;
    event.preventDefault();
    window.hide();
  });
  // Logoff/shutdown must never be trapped behind a hidden window: whatever
  // close path follows a session-end request, let the OS have it.
  const allowSessionExit = () => {
    state.quitting = true;
  };
  window.on("query-session-end", allowSessionExit);
  window.on("session-end", allowSessionExit);
}
