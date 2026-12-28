import type { SelectDropdownOption } from "@kenn-io/kit-ui";
import { APIError } from "./api-transport.js";
import type {
  LocalTextSkipped,
  LocalTextStatus,
  ProcessingFlowHop,
  Tag,
} from "./generated/docbank.js";

export const settingsSections = [
  "backups",
  "date-search",
  "photos",
  "search-by-meaning",
  "photo-descriptions",
  "protected-folders",
  "watched-folders",
] as const;
export type SettingsSectionID = (typeof settingsSections)[number];

/** The section a Settings URL fragment names, else the first. */
export function settingsSectionFromHash(hash: string): SettingsSectionID {
  const id = hash.slice(1).replace(/=$/, "");
  return settingsSections.find((section) => section === id) ?? "backups";
}

/** Search by meaning setup outlasts the page, so the app session owns it. */
export type SearchByMeaningSetup = {
  status?: LocalTextStatus;
  // True while a status read runs, so no view offers Turn on from an older read.
  reading: boolean;
  readError: string;
  pending: boolean;
  turningOff?: boolean;
  error: string;
  /** Files the last Turn on finished without converting. */
  skipped?: LocalTextSkipped[];
};

/** Said beside every Turn on, since setup ends with a restart that other browsers notice. */
export const setupRestarts = "Turning it on restarts Docbank";

/** Said beside Turn off, for the same reason. */
export const turnOffRestarts = "Turning it off restarts Docbank";

/** The services a setup plan can send files or searches to, apart from Docbank's own server. */
export function outsideServices(flow: ProcessingFlowHop[]): string[] {
  const outside = flow.filter(
    (hop) =>
      hop.trust_boundary !== "local_process" &&
      !hop.runtime_disclosure.endpoint.startsWith("managed:"),
  );
  return [
    ...new Set(
      outside.map(
        ({ runtime_disclosure: { ultimate_processor, endpoint } }) =>
          `${ultimate_processor} (${endpoint})`,
      ),
    ),
  ];
}

/** Keeps a value set elsewhere, such as in config.toml, selectable. */
export function withCurrent(
  options: SelectDropdownOption[],
  value: string,
  label: string,
): SelectDropdownOption[] {
  return options.some((option) => option.value === value)
    ? options
    : [...options, { value, label }];
}

export function formatSeconds(seconds: number): string {
  for (const [size, unit] of [
    [604800, "week"],
    [86400, "day"],
    [3600, "hour"],
    [60, "minute"],
  ] as const) {
    if (seconds >= size && seconds % size === 0) {
      const count = seconds / size;
      return count === 1 ? `1 ${unit}` : `${count} ${unit}s`;
    }
  }
  return seconds === 1 ? "1 second" : `${seconds} seconds`;
}

export function errorText(cause: unknown): string {
  return cause instanceof Error ? cause.message : String(cause);
}

export const staleWrite = "Changed in another window.";

export const isStale = (cause: unknown) => cause instanceof APIError && cause.status === 412;

/** The App's tag catalog, which loads one page at a time. */
export interface TagChoices {
  items: readonly Tag[];
  listed: number;
  total: number;
  loading: boolean;
  error: string;
  onload: () => Promise<void>;
  onloadmore: () => Promise<void>;
  oncreated: () => void;
}
