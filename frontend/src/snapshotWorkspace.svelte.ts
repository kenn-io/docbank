import * as generated from "./generated/docbank.js";
import { SvelteSet } from "svelte/reactivity";
import type { Tag } from "./generated/docbank.js";
import { APIError } from "./api-transport.js";
import type { BatchTagReceipt } from "./batch-tags.js";
import { ActionJournal, type PersistedAction } from "./actionJournal.js";
import { prepareAction, decodeRecovery, type PreparedAction } from "./actionRecovery.js";
import { readActionVaultID } from "./actionRunner.js";
import { SnapshotSession, type PageProbe, type SnapshotState } from "./snapshotState.js";
import { captureSnapshotTargets, type SnapshotOptions, type SnapshotRow } from "./snapshots.js";
import type { SnapshotReceiptOverlays } from "./snapshotOverlays.js";
import { missLogFiltersFromQuery, type Query } from "./query.js";

export type SnapshotActionScope = "selection" | "query";
export interface SnapshotActionChoice {
  scope: SnapshotActionScope;
  tagID: string;
  assign: boolean;
}

function findDocument(
  rows: SnapshotRow[],
  direction: "previous" | "next",
  accept: (row: SnapshotRow) => boolean,
  index = direction === "next" ? -1 : rows.length,
): SnapshotRow | undefined {
  const step = direction === "next" ? 1 : -1;
  for (let i = index + step; i >= 0 && i < rows.length; i += step) {
    const row = rows[i];
    if (row && accept(row)) return row;
  }
}

const acceptAnyDocument = () => true;

export class SnapshotWorkspace {
  state = $state<Readonly<SnapshotState>>({ status: "idle", offset: 0 });
  private controller: SnapshotSession | undefined;
  private exhausted = new SvelteSet<string>();
  epoch = 0;
  selectedID = $state<number | undefined>();
  selection = $state<Set<number>>(new Set());
  overlays = $state<SnapshotReceiptOverlays>({});
  actionsOpen = $state(false);
  actionsScope = $state<SnapshotActionScope>("query");
  /** An unfinished whole-result run kept in this browser, or "unreadable" when its record is damaged. */
  retained = $state<PersistedAction | "unreadable" | null>(null);
  private retainedGeneration = 0;
  actionBusy = $state(false);
  private actionController: AbortController | undefined;
  private actionGeneration = 0;
  actionError = $state("");
  recoveryJournal = $state<ActionJournal | null>(null);
  recoveryAction = $state<PersistedAction | null>(null);
  recoveryTag = $state<Tag | null>(null);
  recoveryVaultID = $state("");
  private recoverySnapshotEpoch = 0;
  private recoverySnapshotID: string | undefined;

  constructor(
    private readonly getSession: () => string,
    private readonly onfailure: (cause: unknown) => void,
    private readonly onreceipt: (receipt: BatchTagReceipt) => void,
  ) {}

  reset(): void {
    this.invalidateActions();
    this.controller?.dispose();
    this.controller = undefined;
    this.exhausted.clear();
    this.state = { status: "idle", offset: 0 };
    this.selectedID = undefined;
    this.selection = new Set();
    this.overlays = {};
  }

  async run(
    query: Query,
    options: SnapshotOptions,
  ): Promise<
    | { type: "text"; empty: boolean; receipt: generated.MissLogRequest }
    | { type: "failed"; cause: Error }
    | undefined
  > {
    this.invalidateActions();
    const epoch = this.epoch;
    const session = this.getSession();
    await this.snapshotSession().run(query, options);
    if (epoch !== this.epoch || session !== this.getSession()) return;
    const { error, status, page } = this.state;
    if (error) return { type: "failed", cause: error };
    if (status === "ready") {
      void this.refreshRetained();
      const effective = page?.query ?? query;
      return {
        type: "text",
        empty: page?.rows.length === 0,
        receipt: {
          query: query.text,
          requested_mode: query.mode,
          actual_mode: page?.query.mode ?? query.mode,
          profile: options.profile,
          filters: missLogFiltersFromQuery(effective),
        },
      };
    }
  }

  openActions(scope: SnapshotActionScope): void {
    this.actionError = "";
    this.actionsScope = scope;
    this.actionsOpen = true;
  }

  /** Reads, without changing it, whether this browser keeps an unfinished run for the vault. */
  async refreshRetained(): Promise<void> {
    const generation = ++this.retainedGeneration;
    if (typeof indexedDB === "undefined") {
      this.retained = null;
      return;
    }
    const session = this.getSession();
    let vaultID: string;
    try {
      vaultID = await readActionVaultID(session);
    } catch {
      return;
    }
    let next: PersistedAction | "unreadable" | null;
    try {
      next = await ActionJournal.peek(vaultID);
    } catch {
      next = "unreadable";
    }
    if (generation !== this.retainedGeneration || session !== this.getSession()) return;
    this.retained = next && next !== "unreadable" && next.state === "complete" ? null : next;
  }

  dismissRecovery(): void {
    this.closeRecovery();
    void this.refreshRetained();
  }

  private invalidateActions(): void {
    this.epoch++;
    this.cancelAction();
    this.closeRecovery();
  }

  private snapshotSession(): SnapshotSession {
    if (this.controller) return this.controller;
    this.controller = new SnapshotSession(this.getSession(), (next) => {
      const prior = this.state;
      this.state = next;
      const page = next.page;
      if (page !== prior.page) this.selection = new Set();
      if (next.firstPage?.snapshot_id !== prior.firstPage?.snapshot_id) {
        this.overlays = {};
        this.exhausted.clear();
      }
      this.selectedID = page?.rows.some((row) => row.node_id === this.selectedID)
        ? this.selectedID
        : page?.rows[0]?.node_id;
      if (next.error instanceof APIError && next.error.status === 401) this.onfailure(next.error);
    });
    return this.controller;
  }

  page(direction: "previous" | "next"): void {
    void this.controller?.page(direction);
  }

  async navigateDocument(direction: "previous" | "next"): Promise<void> {
    const step = this.documentStep(direction, acceptAnyDocument);
    if (!step) return;
    if (step.row) {
      this.selectedID = step.row.node_id;
      return;
    }
    if (!(await this.controller?.page(direction))) return;
    const nextPage = this.state.page;
    if (!nextPage || nextPage.snapshot_id !== step.page.snapshot_id) return;
    const row = findDocument(nextPage.rows, direction, acceptAnyDocument);
    if (row) this.selectedID = row.node_id;
  }

  private documentStep(direction: "previous" | "next", accept: (row: SnapshotRow) => boolean) {
    const { page, status } = this.state;
    if (!page || status !== "ready") return;
    const index = page.rows.findIndex((row) => row.node_id === this.selectedID);
    if (index < 0) return;
    const row = findDocument(page.rows, direction, accept, index);
    const cursor = direction === "next" ? page.next_cursor : page.previous_cursor;
    const key = cursor === undefined ? undefined : `${page.snapshot_id}|${direction}|${cursor}`;
    return { page, row, key };
  }

  canNavigate(direction: "previous" | "next", accept: (row: SnapshotRow) => boolean): boolean {
    const step = this.documentStep(direction, accept);
    return !!(step && (step.row || (step.key !== undefined && !this.exhausted.has(step.key))));
  }

  async stepDocument(
    direction: "previous" | "next",
    accept: (row: SnapshotRow) => boolean,
    signal: AbortSignal,
  ) {
    const step = this.documentStep(direction, accept);
    const controller = this.controller;
    if (!step || !controller) return;
    const from = this.state;
    const selectedID = this.selectedID;
    const current = () => !signal.aborted && this.state === from && this.selectedID === selectedID;
    let row = step.row;
    let probe: PageProbe | undefined;
    if (!row) {
      if (step.key === undefined || this.exhausted.has(step.key)) return;
      const result = await controller.probe(direction, (page) => page.rows.some(accept), signal);
      if (!current() || result === undefined) return;
      if (result === "none") {
        this.exhausted.add(step.key);
        return;
      }
      probe = result;
      row = findDocument(probe.page.rows, direction, accept);
    }
    if (!row) return;
    const target = row;
    return {
      row: target,
      observedAt: step.page.observed_at,
      apply: () => {
        if (!current() || (probe && !controller.commit(probe))) return false;
        this.selectedID = target.node_id;
        return true;
      },
    };
  }

  toggleSelection(row: SnapshotRow, checked: boolean): void {
    const next = new Set(this.selection);
    if (checked) next.add(row.node_id);
    else next.delete(row.node_id);
    this.selection = next;
  }

  selectVisible(checked = true): void {
    this.selection =
      checked && this.state.page
        ? new Set(this.state.page.rows.map((row) => row.node_id))
        : new Set();
  }

  closeRecovery(): void {
    this.recoveryJournal = null;
    this.recoveryAction = null;
    this.recoveryTag = null;
    this.recoveryVaultID = "";
  }

  handleRecoveryProgress(action: Readonly<PersistedAction>, receipt?: BatchTagReceipt): void {
    if (
      this.recoverySnapshotEpoch !== this.epoch ||
      this.recoverySnapshotID !== this.state.firstPage?.snapshot_id ||
      this.recoveryAction?.action_id !== action.action_id
    )
      return;
    this.recoveryAction = action;
    if (receipt && this.recoverySnapshotID) this.onreceipt(receipt);
  }

  cancelAction(): void {
    this.actionGeneration++;
    this.actionController?.abort();
    this.actionController = undefined;
    this.actionBusy = false;
    this.actionError = "";
    this.actionsOpen = false;
  }

  private beginAction() {
    const session = this.getSession();
    const request = ++this.actionGeneration;
    const epoch = this.epoch;
    const snapshotID = this.state.firstPage?.snapshot_id;
    const controller = new AbortController();
    this.actionController = controller;
    this.actionBusy = true;
    this.actionError = "";
    return {
      session,
      signal: controller.signal,
      current: () =>
        request === this.actionGeneration &&
        session === this.getSession() &&
        !controller.signal.aborted &&
        epoch === this.epoch &&
        snapshotID === this.state.firstPage?.snapshot_id,
    };
  }

  private async showRecovery(
    journal: ActionJournal,
    action: PersistedAction,
    vaultID: string,
    operation: ReturnType<SnapshotWorkspace["beginAction"]>,
  ): Promise<void> {
    if (!operation.current()) return;
    const currentTag = await generated
      .getTag(action.tag_id, { session: operation.session })
      .catch((cause) => {
        if (cause instanceof APIError && cause.status === 404) return null;
        throw cause;
      });
    if (!operation.current()) return;
    this.recoverySnapshotEpoch = this.epoch;
    this.recoverySnapshotID = this.state.firstPage?.snapshot_id;
    this.recoveryJournal = journal;
    this.recoveryAction = action;
    this.recoveryTag = currentTag;
    this.recoveryVaultID = vaultID;
    this.actionsOpen = false;
  }

  // A finished run stays retained for its receipts until the next run replaces it.
  private async prepareJournal(
    vaultID: string,
    prepared: PreparedAction,
    operation: ReturnType<SnapshotWorkspace["beginAction"]>,
  ): Promise<ActionJournal | undefined> {
    const journal = await ActionJournal.open(vaultID);
    const observed = await journal.load();
    if (!operation.current()) return undefined;
    const completed = observed?.state === "complete" ? observed.action_id : undefined;
    await journal.prepare(prepared, operation.signal, completed);
    return journal;
  }

  async startAction(choice: SnapshotActionChoice): Promise<void> {
    if (this.actionBusy || this.state.status !== "ready") return;
    this.actionError = "";
    const firstPage = this.state.firstPage;
    if (!firstPage || firstPage.total === 0) return;
    const operation = this.beginAction();
    try {
      const vaultID = await readActionVaultID(operation.session, operation.signal);
      if (!operation.current()) return;
      // One run is retained at a time. Show an unfinished one before enumerating
      // a population that the journal would then refuse.
      const retained = await ActionJournal.peek(vaultID);
      if (!operation.current()) return;
      if (retained && retained.state !== "complete") {
        this.retained = retained;
        this.actionsOpen = false;
        return;
      }
      // Complete enumeration and hash/byte verification happen before random
      // operation identities are prepared or anything is persisted.
      const targets = await captureSnapshotTargets(
        operation.session,
        firstPage,
        operation.signal,
        this.overlays,
      );
      if (!operation.current()) return;
      const prepared = await prepareAction(vaultID, targets, choice.tagID, choice.assign);
      if (!operation.current()) return;
      const journal = await this.prepareJournal(vaultID, prepared, operation);
      if (!journal) return;
      const action = await journal.load();
      if (!action) throw new Error("The prepared action was not retained in durable storage.");
      await this.showRecovery(journal, action, vaultID, operation);
    } catch (cause) {
      if (!operation.current()) return;
      if (cause instanceof APIError && cause.status === 401) this.onfailure(cause);
      else this.actionError = cause instanceof Error ? cause.message : String(cause);
    } finally {
      if (operation.current()) {
        this.actionBusy = false;
        this.actionController = undefined;
      }
    }
  }

  async importAction(bytes: Uint8Array): Promise<void> {
    if (this.actionBusy) return;
    const operation = this.beginAction();
    try {
      const prepared = await decodeRecovery(bytes);
      if (!operation.current()) return;
      const vaultID = await readActionVaultID(operation.session);
      if (!operation.current()) return;
      if (prepared.vault_id !== vaultID)
        throw new Error("The recovery action belongs to a different vault.");
      const journal = await this.prepareJournal(vaultID, prepared, operation);
      if (!journal) return;
      await journal.verifyCheckpoint(bytes);
      const action = await journal.load();
      if (!action) throw new Error("The imported action was not retained in durable storage.");
      await this.showRecovery(journal, action, vaultID, operation);
    } catch (cause) {
      if (!operation.current()) return;
      if (cause instanceof APIError && cause.status === 401) this.onfailure(cause);
      else this.actionError = cause instanceof Error ? cause.message : String(cause);
    } finally {
      if (operation.current()) {
        this.actionBusy = false;
        this.actionController = undefined;
      }
    }
  }

  async resumeAction(): Promise<void> {
    if (this.actionBusy) return;
    const operation = this.beginAction();
    try {
      const vaultID = await readActionVaultID(operation.session);
      if (!operation.current()) return;
      const journal = await ActionJournal.open(vaultID);
      const action = await journal.load();
      if (!action)
        throw new Error(
          "No retained action is available for this vault. Select a recovery file instead.",
        );
      await this.showRecovery(journal, action, vaultID, operation);
    } catch (cause) {
      if (!operation.current()) return;
      if (cause instanceof APIError && cause.status === 401) this.onfailure(cause);
      else this.actionError = cause instanceof Error ? cause.message : String(cause);
    } finally {
      if (operation.current()) {
        this.actionBusy = false;
        this.actionController = undefined;
      }
    }
  }

  async abandonAction(): Promise<void> {
    if (this.actionBusy) return;
    const operation = this.beginAction();
    try {
      const vaultID = await readActionVaultID(operation.session);
      if (!operation.current()) return;
      await ActionJournal.abandon(vaultID);
      if (!operation.current()) return;
      this.actionsOpen = false;
      this.retained = null;
    } catch (cause) {
      if (!operation.current()) return;
      if (cause instanceof APIError && cause.status === 401) this.onfailure(cause);
      else this.actionError = cause instanceof Error ? cause.message : String(cause);
    } finally {
      if (operation.current()) {
        this.actionBusy = false;
        this.actionController = undefined;
      }
    }
  }
}
