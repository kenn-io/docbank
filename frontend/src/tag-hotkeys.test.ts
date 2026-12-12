import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";
import {
  loadTagHotkeys,
  isTagHotkeyVaultID,
  saveTagHotkeys,
  tagHotkeyStorageKey,
} from "./tag-hotkeys.js";

const vaultA = "11111111-1111-4111-8111-111111111111";
const vaultB = "22222222-2222-4222-8222-222222222222";
const tax = "33333333-3333-4333-8333-333333333333";
const reviewed = "44444444-4444-4444-8444-444444444444";

function memoryStorage() {
  const entries = new Map<string, string>();
  return {
    entries,
    getItem: (key: string) => entries.get(key) ?? null,
    setItem: (key: string, value: string) => entries.set(key, value),
  };
}

beforeEach(() => vi.stubGlobal("localStorage", memoryStorage()));
afterEach(() => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe("tag hotkey preferences", () => {
  it("persists only versioned digit-to-tag IDs in a vault UUID namespace", () => {
    const storage = localStorage;
    expect(saveTagHotkeys(vaultA, { "1": tax, "9": reviewed })).toBe(true);

    expect(tagHotkeyStorageKey(vaultA)).toBe(`docbank:tag-hotkeys:v1:${vaultA}`);
    expect(storage.getItem(tagHotkeyStorageKey(vaultA))).toBe(
      JSON.stringify({ version: 1, bindings: { "1": tax, "9": reviewed } }),
    );
    expect(loadTagHotkeys(vaultA)).toEqual({
      "1": tax,
      "9": reviewed,
    });
  });

  it("isolates preferences for two vaults", () => {
    saveTagHotkeys(vaultA, { "1": tax });
    saveTagHotkeys(vaultB, { "1": reviewed });

    expect(loadTagHotkeys(vaultA)).toEqual({ "1": tax });
    expect(loadTagHotkeys(vaultB)).toEqual({ "1": reviewed });
  });

  it.each([
    ["malformed JSON", "{"],
    ["wrong version", JSON.stringify({ version: 2, bindings: { "1": tax } })],
    ["array payload", JSON.stringify({ version: 1, bindings: [] })],
    ["bad key", JSON.stringify({ version: 1, bindings: { "0": tax } })],
    ["bad tag ID", JSON.stringify({ version: 1, bindings: { "1": "tax" } })],
  ])("rejects %s", (_name, payload) => {
    const storage = localStorage;
    storage.setItem(tagHotkeyStorageKey(vaultA), payload);
    expect(loadTagHotkeys(vaultA)).toEqual({});
  });

  it("tolerates blocked storage reads and writes", () => {
    const blocked = {
      getItem: vi.fn(() => {
        throw new DOMException("blocked", "SecurityError");
      }),
      setItem: vi.fn(() => {
        throw new DOMException("blocked", "SecurityError");
      }),
    };

    vi.stubGlobal("localStorage", blocked);
    expect(loadTagHotkeys(vaultA)).toEqual({});
    expect(saveTagHotkeys(vaultA, { "1": tax })).toBe(false);
  });

  it("rejects untrusted vault namespaces and invalid values before storage", () => {
    const storage = localStorage;
    expect(isTagHotkeyVaultID(vaultA)).toBe(true);
    expect(isTagHotkeyVaultID("short-lived-session")).toBe(false);
    expect(loadTagHotkeys("short-lived-session")).toEqual({});
    expect(saveTagHotkeys("short-lived-session", { "1": tax })).toBe(false);
    expect(saveTagHotkeys(vaultA, { "1": "tax" })).toBe(false);
    expect(storage.getItem(tagHotkeyStorageKey("short-lived-session"))).toBeNull();
    expect(storage.getItem(tagHotkeyStorageKey(vaultA))).toBeNull();
  });
});
