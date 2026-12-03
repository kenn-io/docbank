import { idbRequest, transactionDone } from "./indexedDB.js";

export type CullScope = "unflagged" | "picks" | "rejects" | "all";
export interface CullCheckpoint {
  runID: string;
  revision: number;
  pass: string[];
  position: number;
  visited: string[];
  skipped: string[];
  unavailable: string[];
  scope: CullScope;
  autoAdvance: boolean;
}
export interface CullRun {
  ids: string[];
  checkpoint: CullCheckpoint;
}
type MarkerKind = "visited" | "skipped" | "unavailable";
type Header = Pick<CullCheckpoint, "runID" | "revision" | "position" | "scope" | "autoAdvance"> & {
  formatVersion?: number;
};
const formatVersion = 1;
type StoredHeader = Header & { formatVersion: number };
// The fields a confirmed replacement compares inside its transaction.
type SavedIdentity = Pick<StoredHeader, "formatVersion" | "runID" | "revision">;
// Thrown for saved progress this version cannot resume but can still replace after confirmation.
export class CullFormatError extends Error {
  constructor(
    readonly saved: SavedIdentity,
    message = "Saved cull progress uses an unsupported format. Update Docbank to resume it.",
  ) {
    super(message);
  }
}
const cullScopes: readonly unknown[] = [
  "unflagged",
  "picks",
  "rejects",
  "all",
] satisfies CullScope[];
function isStringArray(value: unknown): value is string[] {
  return Array.isArray(value) && value.every((item) => typeof item === "string");
}
function isSavedIdentity(value: unknown): value is SavedIdentity {
  return (
    typeof value === "object" &&
    value !== null &&
    "formatVersion" in value &&
    typeof value.formatVersion === "number" &&
    "runID" in value &&
    typeof value.runID === "string" &&
    "revision" in value &&
    typeof value.revision === "number"
  );
}
// Another tab or another Docbank version may have written these records.
function storedIdentity(value: unknown): SavedIdentity | undefined {
  if (value === undefined) return undefined;
  if (!isSavedIdentity(value)) throw new Error("Saved cull progress is unreadable.");
  return value;
}
function isStoredHeader(value: SavedIdentity): value is StoredHeader {
  return (
    "position" in value &&
    typeof value.position === "number" &&
    "scope" in value &&
    cullScopes.includes(value.scope) &&
    "autoAdvance" in value &&
    typeof value.autoAdvance === "boolean"
  );
}
function resumable(saved: SavedIdentity): StoredHeader {
  if (saved.formatVersion !== formatVersion) throw new CullFormatError(saved);
  if (!isStoredHeader(saved))
    throw new CullFormatError(
      saved,
      "Saved cull progress is unreadable. Start a new cull to replace it.",
    );
  return saved;
}
function storedHeader(value: unknown): StoredHeader | undefined {
  const saved = storedIdentity(value);
  return saved && resumable(saved);
}
function storedMembership(value: unknown): { ids: string[]; pass: string[] } | undefined {
  if (value === undefined) return undefined;
  if (
    typeof value !== "object" ||
    value === null ||
    !("ids" in value) ||
    !isStringArray(value.ids) ||
    !("pass" in value) ||
    !isStringArray(value.pass)
  )
    throw new Error("Saved cull membership is unreadable.");
  return { ids: value.ids, pass: value.pass };
}
function storedMarkers(value: unknown): string[] {
  if (!isStringArray(value)) throw new Error("Saved cull markers are unreadable.");
  return value;
}
export interface CullProgress {
  runID: string;
  revision: number;
  position?: number;
  autoAdvance?: boolean;
  marker?: { kind: MarkerKind; ids: string[]; index: number };
  pass?: CullCheckpoint;
}
export interface CullStorage {
  saved(): Promise<Header | undefined>;
  load(): Promise<CullRun | undefined>;
  replace(
    run: CullRun,
    signal?: AbortSignal,
    expected?: Pick<Header, "formatVersion" | "runID" | "revision">,
  ): Promise<void>;
  checkpoint(value: CullProgress): Promise<void>;
}

export const sameCheckpoint = (
  a: Pick<CullCheckpoint, "runID" | "revision">,
  b: Pick<CullCheckpoint, "runID" | "revision">,
) => a.runID === b.runID && a.revision === b.revision;

// A failed request rejects before anyone awaits completion; keep that rejection handled.
function settled(tx: IDBTransaction) {
  const done = transactionDone(tx);
  done.catch(() => {});
  return done;
}

const stores = ["members", "checkpoints", "markers"];
const markerKinds: MarkerKind[] = ["visited", "skipped", "unavailable"];
const header = ({
  runID,
  revision,
  position,
  scope,
  autoAdvance,
}: CullCheckpoint): StoredHeader => ({
  formatVersion,
  runID,
  revision,
  position,
  scope,
  autoAdvance,
});

// Full membership/pass writes happen only at capture and pass boundaries.
export function photoCullStorage(vaultID: string): CullStorage {
  const markerRange = () => IDBKeyRange.bound([vaultID], [vaultID, []]);
  async function open() {
    if (!vaultID) throw new Error("The vault identity is unavailable. Reload before culling.");
    const opening = indexedDB.open("docbank-photo-cull-v1", 1);
    opening.onupgradeneeded = () => {
      for (const name of stores) opening.result.createObjectStore(name);
    };
    return idbRequest(opening);
  }
  function savePass(tx: IDBTransaction, checkpoint: CullCheckpoint) {
    const markers = tx.objectStore("markers");
    markers.delete(markerRange());
    for (const kind of markerKinds)
      checkpoint[kind].forEach((id, index) => markers.put(id, [vaultID, kind, index]));
    tx.objectStore("checkpoints").put(header(checkpoint), vaultID);
  }
  return {
    async saved() {
      const db = await open();
      try {
        const tx = db.transaction("checkpoints", "readonly"),
          done = settled(tx);
        const saved = storedHeader(await idbRequest(tx.objectStore("checkpoints").get(vaultID)));
        await done;
        return saved;
      } finally {
        db.close();
      }
    },
    async load() {
      const db = await open();
      try {
        const tx = db.transaction(stores, "readonly"),
          done = settled(tx);
        const [membership, saved, keys, values] = await Promise.all([
          idbRequest(tx.objectStore("members").get(vaultID)).then(storedMembership),
          idbRequest(tx.objectStore("checkpoints").get(vaultID)).then(storedHeader),
          idbRequest(tx.objectStore("markers").getAllKeys(markerRange())),
          idbRequest(tx.objectStore("markers").getAll(markerRange())).then(storedMarkers),
        ]);
        await done;
        if (!membership || !saved) return;
        const { formatVersion: _version, ...progress } = saved;
        const checkpoint: CullCheckpoint = {
          ...progress,
          pass: membership.pass,
          visited: [],
          skipped: [],
          unavailable: [],
        };
        keys.forEach((key, index) =>
          checkpoint[(key as [string, MarkerKind, number])[1]].push(values[index]!),
        );
        return { ids: membership.ids, checkpoint };
      } finally {
        db.close();
      }
    },
    async replace(run, signal, expected) {
      const db = await open();
      try {
        const tx = db.transaction(stores, "readwrite"),
          done = settled(tx);
        const cancel = () => tx.abort();
        signal?.addEventListener("abort", cancel, { once: true });
        try {
          signal?.throwIfAborted();
          const current = storedIdentity(
            await idbRequest(tx.objectStore("checkpoints").get(vaultID)),
          );
          if (
            current
              ? !expected ||
                current.formatVersion !== (expected.formatVersion ?? formatVersion) ||
                !sameCheckpoint(current, expected)
              : !!expected
          ) {
            tx.abort();
            await done.catch(() => {});
            throw new Error("Cull progress changed in another tab. Resume before replacing it.");
          }
          tx.objectStore("members").put({ ids: run.ids, pass: run.checkpoint.pass }, vaultID);
          savePass(tx, run.checkpoint);
          await done;
        } finally {
          signal?.removeEventListener("abort", cancel);
        }
      } finally {
        db.close();
      }
    },
    async checkpoint(value) {
      const db = await open();
      try {
        const tx = db.transaction(value.pass ? stores : ["checkpoints", "markers"], "readwrite"),
          done = settled(tx);
        const store = tx.objectStore("checkpoints");
        const current = storedIdentity(await idbRequest(store.get(vaultID)));
        if (
          !current ||
          current.formatVersion !== formatVersion ||
          !sameCheckpoint(current, value)
        ) {
          tx.abort();
          await done.catch(() => {});
          throw new Error("Cull progress changed in another tab. Close and resume it.");
        }
        if (value.pass) {
          const members = tx.objectStore("members");
          const membership = storedMembership(await idbRequest(members.get(vaultID)));
          members.put({ ...membership, pass: value.pass.pass }, vaultID);
          savePass(tx, { ...value.pass, revision: current.revision + 1 });
        } else {
          const header = resumable(current);
          if (value.position !== undefined) header.position = value.position;
          if (value.autoAdvance !== undefined) header.autoAdvance = value.autoAdvance;
          header.revision++;
          store.put(header, vaultID);
          if (value.marker) {
            const { kind, ids, index } = value.marker;
            ids.forEach((id, offset) =>
              tx.objectStore("markers").put(id, [vaultID, kind, index + offset]),
            );
          }
        }
        await done;
      } finally {
        db.close();
      }
    },
  };
}
