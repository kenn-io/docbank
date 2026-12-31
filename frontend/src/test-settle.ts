import { act } from "@testing-library/svelte";
import { vi } from "vite-plus/test";

/**
 * Runs release and everything it sets off, moving a fake clock past any delay
 * the app adds. Use it before checking that something did not happen.
 */
export async function settle(release: () => unknown = () => {}, ms = 1000): Promise<void> {
  vi.useFakeTimers();
  try {
    await release();
    await act(() => vi.advanceTimersByTimeAsync(ms));
  } finally {
    vi.useRealTimers();
  }
}

/** Resolves after ms on a fake clock, and refuses to wait on the real one. */
export function fakeDelay(ms: number): Promise<void> {
  // Fake timers can leave setTimeout real, so look at setTimeout itself.
  if (!("clock" in setTimeout)) throw new Error("fakeDelay needs vi.useFakeTimers()");
  return new Promise((resolve) => setTimeout(resolve, ms));
}
