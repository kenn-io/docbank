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
