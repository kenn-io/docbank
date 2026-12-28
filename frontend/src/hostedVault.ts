import { APIError, sessionEmpty, sessionJSON, type SessionOptions } from "./api-transport.js";

export interface ProviderSummary {
  name: string;
  /** What people call the service, when its connection says. */
  label?: string;
  origin: string;
  browser_origin: string;
  config_revision: string;
}

export interface VaultSummary {
  id: string;
  name: string;
}

export interface DiscoveryResult {
  provider: string;
  config_revision: string;
  enabled: boolean;
  can_create: boolean;
  vaults: VaultSummary[];
}

export interface HostedVaultRoute {
  provider: string;
  vaultID: string;
}

export interface HostedVaultTarget {
  provider: string;
  vaultID: string;
  configRevision: string;
  name: string;
  /** What people call the service that has the vault. */
  service: string;
  origin: string;
  browserOrigin: string;
}

export interface HostedBlockingProblem {
  code: string;
  detail: string;
  approvalURL?: string;
  pendingUpload?: boolean;
}

export interface ProviderDiscoveryState {
  loading: boolean;
  result: DiscoveryResult | null;
  error: string;
  code: string;
}

export type ActiveVault = { kind: "local" } | ({ kind: "hosted" } & HostedVaultTarget);

const providerNamePattern = /^[a-z0-9][a-z0-9_-]{0,62}$/;
const canonicalUUIDPattern = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
const nilUUID = "00000000-0000-0000-0000-000000000000";

const hostedNonRetryableCodes = new Set([
  "credential_refused",
  "open_replaced",
  "provider_unavailable",
  "provider_invalid",
  "provider_config_invalid",
  "vault_unreachable",
  "vault_mismatch",
  "vault_redirect",
  "vault_response_invalid",
  "hosted_unavailable",
  "hosted_download_busy",
  "hosted_staging_full",
  "hosted_download_too_large",
  "upload_undecided",
]);

const hostedVaultWideUploadRefusalCodes = new Set([
  "approval_required",
  "sign_in_required",
  "access_ended",
  "access_denied",
  "action_not_granted",
  "provider_reconfigured",
  "vault_unknown",
  "provider_unknown",
  "hosted_browser_disabled",
  "provider_config_invalid",
]);

const hostedBlockingErrorCodes = new Set([
  ...hostedVaultWideUploadRefusalCodes,
  "credential_refused",
  "open_replaced",
  "provider_unavailable",
  "provider_invalid",
  "vault_unreachable",
  "vault_mismatch",
  "vault_redirect",
  "hosted_unavailable",
]);

const hostedPermanentRefusalCodes = new Set([
  "access_denied",
  "action_not_granted",
  "hosted_browser_disabled",
]);

const hostedRefreshRequiredCodes = new Set([
  "provider_reconfigured",
  "vault_unknown",
  "provider_unknown",
  "storage_disabled",
]);

export function parseHostedVaultRoute(path: string): HostedVaultRoute | null {
  if (!path.startsWith("/vaults/")) return null;
  const parts = path.slice("/vaults/".length).split("/");
  if (parts.length !== 2) return null;
  const [provider, vaultID] = parts;
  if (
    !provider ||
    !vaultID ||
    !providerNamePattern.test(provider) ||
    !canonicalUUIDPattern.test(vaultID) ||
    vaultID === nilUUID
  ) {
    return null;
  }
  return { provider, vaultID };
}

export function hostedVaultRoutePath(provider: string, vaultID: string): string {
  return `/vaults/${provider}/${vaultID}`;
}

export function hostedVaultPrefix(target: Pick<HostedVaultTarget, "provider" | "vaultID">): string {
  return `/hosted/${target.provider}/${target.vaultID}`;
}

export function hostedVaultKey(
  target: Pick<HostedVaultTarget, "provider" | "vaultID" | "configRevision">,
): string {
  return `hosted:${target.provider}:${target.vaultID}:${target.configRevision}`;
}

export function hostedSessionOptions(
  session: string,
  hosted?: HostedVaultTarget,
  signal?: AbortSignal,
): SessionOptions {
  if (!hosted) return { session, signal };
  return {
    session,
    signal,
    vaultPrefix: hostedVaultPrefix(hosted),
    providerRevision: hosted.configRevision || undefined,
  };
}

/**
 * Validates a daemon-supplied approval URL before rendering it as an external link.
 * Requires https:, rejects embedded credentials and fragments, and compares normalized
 * origins with the provider's configured browser_origin.
 */
export function validateApprovalURL(
  rawURL: string | undefined,
  browserOrigin: string | undefined,
): string | null {
  if (!rawURL || !browserOrigin || rawURL.includes("#")) return null;
  try {
    const parsed = new URL(rawURL);
    const expected = new URL(browserOrigin);
    if (parsed.protocol !== "https:" || expected.protocol !== "https:") return null;
    if (parsed.username !== "" || parsed.password !== "") return null;
    if (parsed.origin !== expected.origin) return null;
    return parsed.href;
  } catch {
    return null;
  }
}

export function isHostedNonRetryableError(cause: unknown): boolean {
  return cause instanceof APIError && hostedNonRetryableCodes.has(cause.code);
}

export function isHostedVaultWideUploadRefusal(cause: unknown): boolean {
  return cause instanceof APIError && hostedVaultWideUploadRefusalCodes.has(cause.code);
}

export function isHostedBlockingError(cause: unknown): cause is APIError {
  return cause instanceof APIError && hostedBlockingErrorCodes.has(cause.code);
}

export function isHostedPermanentRefusal(code: string): boolean {
  return hostedPermanentRefusalCodes.has(code);
}

export function hostedProblemNeedsRefresh(code: string): boolean {
  return hostedRefreshRequiredCodes.has(code);
}

export function isHostedUncertainUploadOutcome(cause: unknown): boolean {
  return cause instanceof APIError && (cause.code === "upload_undecided" || cause.status >= 500);
}

export function serviceName(provider: Pick<ProviderSummary, "name" | "label">): string {
  return provider.label || provider.name;
}

/** Where a service's vaults are, as shown beside them. */
export function servicePlace(service: string, origin: string): string {
  try {
    const { host, hostname } = new URL(origin);
    // A service that runs on this computer has an address that says nothing
    // about where its vaults are, so its name stands in.
    return ["localhost", "127.0.0.1", "[::1]"].includes(hostname) ? service : host;
  } catch {
    return origin;
  }
}

/**
 * Computes a hosted parent_path when uploading a file inside a dropped/selected
 * folder hierarchy. Returns null for direct files in the current directory so
 * the upload binds by stable parent_id.
 */
export function hostedNestedParentPath(
  directoryPath: string,
  relativeFilePath: string,
): string | null {
  const parts = relativeFilePath.split("/");
  if (parts.some((part) => !part || part === "." || part === "..")) {
    throw new Error(`Invalid file path: ${relativeFilePath}`);
  }
  parts.pop();
  if (parts.length === 0) return null;
  const base = directoryPath === "/" ? "" : directoryPath.replace(/\/+$/, "");
  return `${base}/${parts.join("/")}`;
}

export async function listProviders(
  session: string,
  signal?: AbortSignal,
): Promise<ProviderSummary[]> {
  const result = await sessionJSON<{ providers: ProviderSummary[] }>("/api/v1/providers", {
    session,
    signal,
    method: "GET",
  });
  return Array.isArray(result.providers) ? result.providers : [];
}

export async function discoverProviderVaults(
  session: string,
  provider: string,
  signal?: AbortSignal,
): Promise<DiscoveryResult> {
  return sessionJSON<DiscoveryResult>(`/api/v1/providers/${encodeURIComponent(provider)}/vaults`, {
    session,
    signal,
    method: "GET",
  });
}

export async function cancelPendingHostedUpload(
  session: string,
  provider: string,
  vaultID: string,
  signal?: AbortSignal,
): Promise<void> {
  await sessionEmpty(
    `/api/v1/providers/${encodeURIComponent(provider)}/vaults/${encodeURIComponent(vaultID)}/cancel-upload`,
    {
      session,
      signal,
      method: "POST",
    },
  );
}
