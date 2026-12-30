import { Drafts } from "@kenn-io/kit-ui";

/** Names typed in album and search dialogs, kept until the album or search is saved. */
export const nameDrafts = new Drafts("docbank-names");

/** Clears a saved name's draft, but keeps a newer name typed while the save ran. */
export function clearSavedName(key: string, saved: string): void {
  if (nameDrafts.get(key) === saved) nameDrafts.discard(key);
}
