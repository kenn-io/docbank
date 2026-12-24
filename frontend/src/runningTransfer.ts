import { showToast } from "./toast.svelte.js";

// The running upload or import, held by the drawer running it, so that anything else
// about to take that drawer away can have it ask the user first.
let held: (() => void) | undefined;

export function holdTransfer(askToStop: () => void): () => void {
  held = askToStop;
  return () => {
    if (held === askToStop) held = undefined;
  };
}

export const transferRunning = (): boolean => held !== undefined;

export const askToStopTransfer = (): void => held?.();

const count = (n: number, unit: string): string => `${n} ${unit}${n === 1 ? "" : "s"}`;

interface ClosingDrawer {
  // [unit, verb, verb in progress, past participle]
  words: [unit: string, verb: string, doing: string, done: string];
  // What is still to go; zero once nothing is left to stop.
  remaining: () => number;
  confirm: (
    message: () => string,
    label: string,
    detail: string,
    keepLabel: string,
  ) => Promise<boolean> | undefined;
  note?: () => string;
  // Aborts the transfer and resolves once it has stopped and the view has refreshed.
  stop: () => Promise<void>;
  outcome: () => { missed: number; unconfirmed: number };
  destroyed: () => boolean;
  onclose: () => void;
}

// Closing a drawer drops its transfer, so a running one asks first. The drawer stays until the
// transfer has stopped, and `closing` keeps it from starting another meanwhile.
export function transferCloser(drawer: ClosingDrawer) {
  const [unit, verb, doing, done] = drawer.words;
  const title = (word: string): string => word[0]!.toUpperCase() + word.slice(1);
  let closing = false;

  function report(): void {
    const { missed, unconfirmed } = drawer.outcome();
    const results = [
      missed ? `${count(missed, unit)} ${missed === 1 ? "was" : "were"} not ${done}` : "",
      unconfirmed
        ? `${missed ? unconfirmed : count(unconfirmed, unit)} could not be confirmed`
        : "",
    ].filter(Boolean);
    if (results.length) showToast(`${title(verb)} stopped. ${results.join(", and ")}.`);
  }

  async function close(): Promise<void> {
    if (closing) return;
    if (drawer.remaining()) {
      closing = true;
      const stop = await drawer.confirm(
        () => `Stop ${doing} ${count(drawer.remaining(), `remaining ${unit}`)}?`,
        `Stop ${verb}`,
        `${title(unit)}s already ${done} stay in the vault.${drawer.note?.() ?? ""}`,
        `Keep ${doing}`,
      );
      if (!stop || drawer.destroyed()) {
        closing = false;
        return;
      }
      const stopped = drawer.remaining() > 0;
      await drawer.stop();
      if (drawer.destroyed()) return;
      if (stopped) report();
    }
    drawer.onclose();
  }

  return { close, closing: (): boolean => closing };
}
