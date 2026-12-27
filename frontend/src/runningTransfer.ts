import { plural } from "./format.js";
import { showToast } from "./toast.svelte.js";

// The running upload or import, held by the drawer running it, so that anything else
// about to take that drawer away can have it ask the user first.
let held: (() => void) | undefined;
let waiting: (() => void) | undefined;

export function holdTransfer(askToStop: () => void): () => void {
  held = askToStop;
  return () => {
    if (held === askToStop) release();
  };
}

function release(): void {
  held = undefined;
  // A drawer lets go and takes hold again when its remaining count changes, so look after that.
  queueMicrotask(() => {
    if (held) return;
    waiting?.();
    waiting = undefined;
  });
}

export const transferRunning = (): boolean => held !== undefined;

// Runs now, or once the running transfer ends. A later call replaces one still waiting.
export function whenTransferEnds(run: () => void): void {
  if (held) waiting = run;
  else run();
}

export const askToStopTransfer = (): void => held?.();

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
// transfer has stopped, and `closing` keeps a second close from asking again.
export function transferCloser(drawer: ClosingDrawer) {
  const [unit, verb, doing, done] = drawer.words;
  const title = (word: string): string => word[0]!.toUpperCase() + word.slice(1);
  let closing = false;

  function report(): void {
    const { missed, unconfirmed } = drawer.outcome();
    const results = [
      missed ? `${plural(missed, unit)} ${missed === 1 ? "was" : "were"} not ${done}` : "",
      unconfirmed
        ? `${missed ? unconfirmed : plural(unconfirmed, unit)} could not be confirmed`
        : "",
    ].filter(Boolean);
    if (results.length) showToast(`${title(verb)} stopped. ${results.join(", and ")}.`);
  }

  return async function close(): Promise<void> {
    if (closing) return;
    if (drawer.remaining()) {
      closing = true;
      const stop = await drawer.confirm(
        () => `Stop ${doing} ${plural(drawer.remaining(), `remaining ${unit}`)}?`,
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
  };
}
