import { APIError, NetworkError } from "./api-transport.js";
import { isHostedNonRetryableError } from "./hostedVault.js";
import { pause } from "./pageViewer.js";
import { retryOnce } from "./retryOnce.js";

export function retryableHistoryError(cause: unknown): boolean {
  if (isHostedNonRetryableError(cause)) return false;
  return cause instanceof APIError
    ? cause.status === 408 || cause.status === 429 || (cause.status >= 500 && cause.status < 600)
    : cause instanceof NetworkError;
}

export async function readHistory<T>(
  read: () => Promise<T>,
  signal: AbortSignal,
  retry = true,
): Promise<T> {
  return retryOnce(
    read,
    (cause) => retry && !signal.aborted && retryableHistoryError(cause),
    () => pause(signal),
  );
}
