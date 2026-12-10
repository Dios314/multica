// @vitest-environment node
import { describe, expect, it, vi } from "vitest";
import {
  createCloseToTrayState,
  installCloseToTray,
  shouldHideOnClose,
  type CloseToTrayState,
} from "./window-close-behavior";

type Listener = (event: { preventDefault(): void }) => void;
type InstalledWindow = Parameters<typeof installCloseToTray>[0];

function createFakeWindow() {
  const listeners = new Map<string, Listener[]>();
  return {
    hide: vi.fn(),
    on: vi.fn((name: string, listener: Listener) => {
      listeners.set(name, [...(listeners.get(name) ?? []), listener]);
    }),
    listeners,
  };
}

function emit(window: ReturnType<typeof createFakeWindow>, name: string) {
  const event = {
    prevented: false,
    preventDefault() {
      this.prevented = true;
    },
  };
  for (const listener of window.listeners.get(name) ?? []) listener(event);
  return event;
}

function install(
  window: ReturnType<typeof createFakeWindow>,
  state: CloseToTrayState,
  platform: NodeJS.Platform,
) {
  installCloseToTray(window as unknown as InstalledWindow, state, platform);
}

describe("shouldHideOnClose", () => {
  it("hides only on Windows and only while no quit is underway", () => {
    const state = createCloseToTrayState();
    expect(shouldHideOnClose("win32", state)).toBe(true);
    expect(shouldHideOnClose("darwin", state)).toBe(false);
    expect(shouldHideOnClose("linux", state)).toBe(false);

    state.quitting = true;
    expect(shouldHideOnClose("win32", state)).toBe(false);
  });
});

describe("installCloseToTray", () => {
  it("hides a Windows window and cancels the close", () => {
    const window = createFakeWindow();
    install(window, createCloseToTrayState(), "win32");

    expect(emit(window, "close").prevented).toBe(true);
    expect(window.hide).toHaveBeenCalledTimes(1);
  });

  it("lets a Windows window close for real once the quit is approved", () => {
    const state = createCloseToTrayState();
    state.quitting = true;
    const window = createFakeWindow();
    install(window, state, "win32");

    expect(emit(window, "close").prevented).toBe(false);
    expect(window.hide).not.toHaveBeenCalled();
  });

  it("leaves non-Windows close behavior untouched", () => {
    const window = createFakeWindow();
    install(window, createCloseToTrayState(), "darwin");

    expect(emit(window, "close").prevented).toBe(false);
    expect(window.hide).not.toHaveBeenCalled();
  });

  it.each(["query-session-end", "session-end"] as const)(
    "lets the OS end the session after %s instead of hiding",
    (sessionEvent) => {
      const state = createCloseToTrayState();
      const window = createFakeWindow();
      install(window, state, "win32");

      emit(window, sessionEvent);

      expect(state.quitting).toBe(true);
      expect(emit(window, "close").prevented).toBe(false);
      expect(window.hide).not.toHaveBeenCalled();
    },
  );
});
