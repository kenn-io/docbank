import { afterEach, expect, it, vi } from "vite-plus/test";
import { fakeDelay } from "./test-settle.js";

afterEach(() => vi.useRealTimers());

it("resolves when the fake clock reaches the delay", async () => {
  vi.useFakeTimers();
  const done = vi.fn();
  void fakeDelay(100).then(done);
  await vi.advanceTimersByTimeAsync(99);
  expect(done).not.toHaveBeenCalled();
  await vi.advanceTimersByTimeAsync(1);
  expect(done).toHaveBeenCalledOnce();
});

it("refuses to wait on the real clock", () => {
  expect(() => fakeDelay(100)).toThrow("useFakeTimers");
  vi.useFakeTimers({ toFake: ["Date"] });
  expect(() => fakeDelay(100)).toThrow("useFakeTimers");
});
