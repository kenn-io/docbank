import { Setting } from "@kenn-io/kit-ui";

export const TAG_HOTKEYS = ["1", "2", "3", "4", "5", "6", "7", "8", "9"] as const;

export type TagHotkey = (typeof TAG_HOTKEYS)[number];
export type TagHotkeyBindings = Partial<Record<TagHotkey, string>>;

const UUID_PATTERN = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

export function isTagHotkeyVaultID(value: unknown): value is string {
  return typeof value === "string" && UUID_PATTERN.test(value);
}

function normalizeBindings(value: unknown): TagHotkeyBindings | undefined {
  if (!value || typeof value !== "object" || Array.isArray(value)) return undefined;
  const record = value as Record<string, unknown>;
  const allowed = new Set<string>(TAG_HOTKEYS);
  if (Object.keys(record).some((key) => !allowed.has(key))) return undefined;
  const normalized: TagHotkeyBindings = {};
  for (const key of TAG_HOTKEYS) {
    const tagID = record[key];
    if (tagID === undefined) continue;
    if (!isTagHotkeyVaultID(tagID)) return undefined;
    normalized[key] = tagID;
  }
  return normalized;
}

export function tagHotkeyStorageKey(vaultID: string): string {
  return `docbank:tag-hotkeys:v1:${vaultID}`;
}

function tagHotkeySetting(vaultID: string) {
  return new Setting<TagHotkeyBindings>(
    tagHotkeyStorageKey(vaultID),
    {},
    {
      parse(raw) {
        try {
          const parsed: unknown = JSON.parse(raw);
          if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return undefined;
          const envelope = parsed as Record<string, unknown>;
          if (
            envelope.version !== 1 ||
            Object.keys(envelope).some((key) => key !== "version" && key !== "bindings")
          ) {
            return undefined;
          }
          return normalizeBindings(envelope.bindings);
        } catch {
          return undefined;
        }
      },
      format: (bindings) => JSON.stringify({ version: 1, bindings }),
    },
  );
}

export function loadTagHotkeys(vaultID: string): TagHotkeyBindings {
  return isTagHotkeyVaultID(vaultID) ? tagHotkeySetting(vaultID).value : {};
}

export function saveTagHotkeys(vaultID: string, bindings: TagHotkeyBindings): boolean {
  if (!isTagHotkeyVaultID(vaultID)) return false;
  const normalized = normalizeBindings(bindings);
  if (!normalized) return false;
  return tagHotkeySetting(vaultID).set(normalized);
}
