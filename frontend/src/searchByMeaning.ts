import type { LocalTextStatus } from "./generated/docbank.js";

export type SearchByMeaningSetup = {
  status?: LocalTextStatus;
  readError: string;
  pending: boolean;
  error: string;
};
