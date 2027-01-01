<script module lang="ts">
  import { Drafts, draftKey } from "@kenn-io/kit-ui";
  const reportDrafts = new Drafts("docbank-term-report");
</script>

<script lang="ts">
  import { drawerPage } from "./drawerNavigation.js";
  import DrawerShell from "./DrawerShell.svelte";
  import { getContext, untrack } from "svelte";
  import PhotoCullConfirmation from "./PhotoCullConfirmation.svelte";

  import PlusIcon from "@lucide/svelte/icons/plus";
  import XIcon from "@lucide/svelte/icons/x";
  import {
    Disclosure,
    Button,
    Card,
    Checkbox,
    DateRangePicker,
    IconButton,
    Notice,
    RadioGroup,
    SegmentedControl,
    SelectDropdown,
    Spinner,
    TextInput,
    overlayScrollbars,
    resolveRange,
  } from "@kenn-io/kit-ui";
  import "./toolForm.css";
  import { APIError } from "./api-transport.js";
  import { collections, displayName, type Collection } from "./collections.js";
  import * as api from "./generated/docbank.js";
  import type {
    DateCandidate,
    DateChoice,
    DateReviewMember,
    Identity,
    Request,
    Summary,
    Term,
    TermReportHistory,
  } from "./generated/docbank.js";
  import { formatDate } from "./format.js";
  import { webURL } from "./web-path.js";

  interface Props {
    session: string;
    initialExpression: string;
    initialDocuments?: readonly Identity[];
    onclose: () => void;
    onauthfailure: (cause: unknown) => void;
  }
  let { session, initialExpression, initialDocuments, onclose, onauthfailure }: Props = $props();

  const page = getContext<boolean>(drawerPage);
  let editing = $state(!page);

  const zone = "UTC";
  function newTerm(number: number, expression = ""): Term {
    const today = new Date().toISOString().slice(0, 10);
    return { number, expression, syntax: "simple", dates: { start: "2000-01-01", end: today } };
  }
  const uniqueRanges = (terms: Term[]) => [
    ...new Map(terms.map(({ dates }) => [`${dates.start} to ${dates.end}`, dates])).values(),
  ];
  const rangeText = (terms: Term[]) =>
    uniqueRanges(terms)
      .map(({ start, end }) => `${start} to ${end}`)
      .join(", ");
  function newDraft(): Request {
    return {
      version: 1,
      all_documents: initialDocuments === undefined,
      selected_documents:
        initialDocuments === undefined
          ? undefined
          : { documents: initialDocuments.map((id) => ({ ...id })) },
      timezone: zone,
      coverage_mode: "strict",
      terms: [newTerm(1, initialExpression)],
    };
  }
  // Each search the report starts from has its own draft. Typed terms come back; dates stay fresh.
  let key = untrack(() => draftKey("terms", initialExpression));
  const termsKey = () => key;
  const typed = ({ terms, profile, timezone, source_timezone }: Request) => ({
    terms: terms.map(({ expression, syntax }) => ({ expression, syntax })),
    profile: profile ?? "",
    timezone,
    source_timezone: source_timezone ?? "",
  });
  function storedDraft(): Partial<Request> {
    try {
      const value = JSON.parse(reportDrafts.get(termsKey()) ?? "null");
      const text = (field: string): Partial<Request> =>
        typeof value[field] === "string" ? { [field]: value[field] } : {};
      if (
        value?.v === 1 &&
        Array.isArray(value.terms) &&
        value.terms.length &&
        value.terms.every(
          (term: { expression: unknown; syntax: unknown }) =>
            typeof term?.expression === "string" && typeof term.syntax === "string",
        )
      )
        return {
          terms: value.terms.map((term: { expression: string; syntax: string }, i: number) => ({
            ...newTerm(i + 1, term.expression),
            syntax: term.syntax,
          })),
          ...text("profile"),
          ...text("timezone"),
          ...text("source_timezone"),
        };
    } catch {
      // A damaged draft is ignored.
    }
    return {};
  }
  let draft = $state<Request>(untrack(() => ({ ...newDraft(), ...storedDraft() })));
  let baseline = $state(untrack(() => JSON.stringify(typed(newDraft()))));
  const changed = $derived(JSON.stringify(typed(draft)) !== baseline);
  let written = false;

  $effect(() => {
    if (!editing) return;
    const value = JSON.stringify(typed(draft));
    untrack(() => {
      if (value !== baseline) {
        reportDrafts.set(termsKey(), JSON.stringify({ v: 1, ...typed(draft) }));
        written = true;
      } else if (written) {
        reportDrafts.discard(termsKey());
        written = false;
      }
    });
  });
  let history = $state<TermReportHistory[]>([]);
  let historyTotal = $state(0);
  let historyLoading = $state(false);
  let collectionItems = $state<Collection[]>([]);
  let collectionTotal = $state(0);
  let collectionLoading = $state(false);
  let active = $state<Summary | null>(null);
  let submittedDraft = $state<string | null>(null);
  let draftChanged = $derived(
    active !== null && submittedDraft !== null && JSON.stringify(draft) !== submittedDraft,
  );
  let review = $state<DateReviewMember[]>([]);
  let reviewCursor = $state("");
  let reviewLoaded = $state(false);
  let choices = $state<Record<string, DateChoice>>({});
  let selectionListFrame = $state<HTMLDivElement>();
  let countTableFrame = $state<HTMLDivElement>();
  let busy = $state(false);
  let error = $state("");
  let notice = $state<{ title?: string; message: string } | null>(null);
  let selectionConflict = $state(false);
  let selectionResult = $state<api.TermReportSelectionItem[] | null>(null);
  let selectionAccepted = $state<Record<number, boolean>>({});
  const selectedCount = $derived(
    selectionResult?.filter(
      (item) =>
        item.status === "current" ||
        (item.status === "changed" && selectionAccepted[item.selected.node_id]),
    ).length ?? 0,
  );
  let optionsOpen = $state(false);
  let generation = 0;
  let historyGeneration = 0;

  $effect(() => {
    const currentSession = session;
    untrack(() => void loadHistory(currentSession, true));
    return () => {
      generation += 1;
      historyGeneration += 1;
    };
  });

  // Only the report form lists imports, so the Searches page loads them when it opens.
  $effect(() => {
    if (!editing) return;
    const currentSession = session;
    untrack(() => void loadCollections(currentSession, true));
  });

  function fail(cause: unknown, revisedReport = ""): void {
    if (cause instanceof APIError && cause.status === 401) {
      onauthfailure(cause);
      onclose();
      return;
    }
    if (
      cause instanceof APIError &&
      cause.code === "report_selection_changed" &&
      draft.selected_documents
    ) {
      selectionConflict = true;
      selectionResult = null;
      error = "";
      return;
    }
    if (cause instanceof APIError && cause.code === "incomplete_coverage") {
      error = revisedReport
        ? `This report can't be revised because some documents have no searchable text or incomplete relationships. In Recent reports, choose Use as draft on the ${revisedReport}, open Options, choose Count available text, and create a new report. You'll review the dates again.`
        : "The report didn't run because some documents have no searchable text or incomplete relationships. Open Options and choose Count available text to run it with those gaps shown in the coverage counts.";
      return;
    }
    error = cause instanceof Error ? cause.message : String(cause);
  }

  async function loadHistory(currentSession = session, reset = false): Promise<void> {
    if (historyLoading && !reset) return;
    const request = ++historyGeneration;
    historyLoading = true;
    const epoch = generation;
    try {
      const offset = reset ? 0 : history.length;
      const page = await api.listTermReportHistory(
        { offset, limit: 20 },
        { session: currentSession },
      );
      if (epoch !== generation || request !== historyGeneration || currentSession !== session)
        return;
      history = reset ? page.items : [...history, ...page.items];
      historyTotal = page.total;
    } catch (cause) {
      if (epoch === generation && request === historyGeneration) fail(cause);
    } finally {
      if (epoch === generation && request === historyGeneration) historyLoading = false;
    }
  }

  async function loadCollections(currentSession = session, reset = false): Promise<void> {
    if (collectionLoading) return;
    collectionLoading = true;
    const epoch = generation;
    try {
      const offset = reset ? 0 : collectionItems.length;
      const page = await collections(currentSession, offset, 100);
      if (epoch !== generation || currentSession !== session) return;
      collectionItems = reset ? page.items : [...collectionItems, ...page.items];
      collectionTotal = page.total;
    } catch (cause) {
      if (epoch === generation) fail(cause);
    } finally {
      if (epoch === generation) collectionLoading = false;
    }
  }

  function toggleCollection(id: string): void {
    const selected = new Set(draft.collection_ids ?? []);
    if (selected.has(id)) selected.delete(id);
    else selected.add(id);
    draft.collection_ids = [...selected];
  }

  const syntaxOptions = [
    { value: "simple", label: "Simple" },
    { value: "advanced", label: "Advanced" },
  ];
  const coverageOptions = [
    { value: "strict", label: "Stop report" },
    { value: "available_only", label: "Count available text" },
  ];
  const dateOrderOptions = [
    { value: "", label: "Review each" },
    { value: "MDY", label: "Month / day / year" },
    { value: "DMY", label: "Day / month / year" },
  ];
  const roleOptions = [
    { value: "", label: "Keep source role" },
    ...[
      "document_date",
      "created",
      "authored",
      "sent",
      "captured",
      "signed",
      "effective",
      "expiry",
    ].map((role) => ({ value: role, label: role })),
  ];
  const optionSummary = $derived(
    [
      draft.selected_documents
        ? `Selected documents (${draft.selected_documents.documents?.length ?? 0})`
        : draft.all_documents
          ? "All documents"
          : `${draft.collection_ids?.length ?? 0} import${draft.collection_ids?.length === 1 ? "" : "s"}`,
      draft.profile || "All text",
      draft.timezone || "UTC",
      coverageOptions.find((option) => option.value === draft.coverage_mode)?.label ?? "",
    ].join(" · "),
  );

  function addTerm(): void {
    const next = Math.max(0, ...draft.terms.map((term) => term.number)) + 1;
    draft.terms = [...draft.terms, newTerm(next)];
  }

  function clearSelectionConflict(): void {
    selectionConflict = false;
    selectionResult = null;
  }

  async function refreshSelection(): Promise<void> {
    if (busy || !draft.selected_documents) return;
    const epoch = generation;
    const currentSession = session;
    busy = true;
    error = "";
    try {
      const result = await api.refreshTermReportSelection(
        $state.snapshot(draft.selected_documents),
        { session },
      );
      if (epoch !== generation || currentSession !== session || !selectionConflict) return;
      if (
        result.some((item) => !["current", "changed", "missing", "trashed"].includes(item.status))
      )
        throw new Error("The selection response was incomplete or invalid.");
      if (result.every((item) => item.status === "current")) {
        clearSelectionConflict();
        notice = {
          title: "Selection is current",
          message: "All selected documents are current. Create the report again.",
        };
      } else {
        selectionAccepted = {};
        selectionResult = result;
      }
    } catch (cause) {
      if (epoch !== generation || currentSession !== session || !selectionConflict) return;
      if (cause instanceof APIError && cause.status === 401) fail(cause);
      else
        error = `Couldn't refresh the selection. ${cause instanceof Error ? cause.message : String(cause)}`;
    } finally {
      busy = false;
    }
  }

  function applySelection(): void {
    if (!selectionResult || !selectedCount) return;
    const changed = selectionResult.filter(
      (item) => item.status === "changed" && selectionAccepted[item.selected.node_id],
    ).length;
    const total = selectionResult.length;
    const leftOut = total - selectedCount;
    draft.selected_documents = {
      documents: selectionResult
        .filter(
          (item) =>
            item.status === "current" ||
            (item.status === "changed" && selectionAccepted[item.selected.node_id]),
        )
        .map((item) => item.current!),
    };
    clearSelectionConflict();
    const documents = (count: number) => `${count} document${count === 1 ? "" : "s"}`;
    notice = {
      title: "Selection updated",
      message: [
        changed &&
          `${documents(changed)} now ${changed === 1 ? "uses its current version" : "use their current versions"}.`,
        leftOut && `${documents(leftOut)} ${leftOut === 1 ? "was" : "were"} left out.`,
        "Create the report again.",
      ]
        .filter(Boolean)
        .join(" "),
    };
  }

  function openDraft(): void {
    clearSelectionConflict();
    key = draftKey("terms", initialExpression);
    const fresh = newDraft();
    baseline = JSON.stringify(typed(fresh));
    draft = { ...fresh, ...storedDraft() };
    editing = true;
    error = "";
    notice = null;
  }

  function discardDraft(): void {
    reportDrafts.discard(termsKey());
    written = false;
    if (page) closeDraft();
    else openDraft();
  }

  function closeDraft(): void {
    clearSelectionConflict();
    editing = false;
    error = "";
    notice = null;
  }

  function useHistory(item: TermReportHistory): void {
    clearSelectionConflict();
    if (!editing) openDraft();
    const source = item.request;
    draft = {
      ...source,
      collection_ids: [...(source.collection_ids ?? [])],
      selected_documents:
        source.selected_documents == null
          ? undefined
          : { documents: source.selected_documents.documents?.map((id) => ({ ...id })) },
      terms: source.terms.map((term) => ({ ...term, dates: { ...term.dates } })),
      date_choices: [],
    };
    active = null;
    submittedDraft = null;
    review = [];
    reviewLoaded = false;
    choices = {};
    error = "";
    notice = { message: `Loaded the ${formatDate(item.summary.observed_at)} report.` };
  }

  async function run(): Promise<void> {
    if (busy) return;
    error = "";
    notice = null;
    if (draft.selected_documents && !draft.selected_documents.documents?.length) {
      error = "Select at least one current document in the workspace.";
      return;
    }
    if (!draft.selected_documents && !draft.all_documents && !draft.collection_ids?.length) {
      error = "Choose at least one import, or use all documents.";
      optionsOpen = true;
      return;
    }
    if (
      !draft.terms.length ||
      draft.terms.some((term) => !term.expression.trim() || !term.dates.start || !term.dates.end)
    ) {
      error = "Every term needs an expression and both cutoff dates.";
      return;
    }
    busy = true;
    const submittedFingerprint = JSON.stringify(draft);
    const submittedTerms = reportDrafts.get(termsKey());
    const submittedSelection = JSON.stringify(draft.selected_documents);
    const currentSession = session;
    const epoch = generation;
    try {
      const request: Request = {
        ...draft,
        collection_ids: draft.all_documents ? [] : draft.collection_ids,
        terms: draft.terms.map((term) => ({ ...term, dates: { ...term.dates } })),
        date_choices: [],
      };
      const summary = await api.createTermReport(request, { session: currentSession });
      // Terms typed after this report started stay stored.
      if (reportDrafts.get(termsKey()) === submittedTerms) {
        reportDrafts.discard(termsKey());
        written = false;
      }
      if (epoch !== generation || currentSession !== session) return;
      if (submittedSelection === JSON.stringify(draft.selected_documents)) clearSelectionConflict();
      review = [];
      reviewCursor = "";
      reviewLoaded = false;
      choices = {};
      if (JSON.stringify(draft) !== submittedFingerprint) {
        active = null;
        submittedDraft = null;
        notice = { message: "A report from an earlier draft finished. It's in Recent reports." };
      } else {
        active = summary;
        submittedDraft = submittedFingerprint;
        notice = null;
      }
      await loadHistory(currentSession, true);
    } catch (cause) {
      if (epoch === generation && currentSession === session) {
        if (
          (cause instanceof APIError && cause.status === 401) ||
          submittedSelection === JSON.stringify(draft.selected_documents) ||
          JSON.stringify(draft) === submittedFingerprint
        )
          fail(cause);
        else error = "A report from an earlier draft didn't run. Create the report again.";
      }
    } finally {
      busy = false;
    }
  }

  async function loadDates(reset = false): Promise<void> {
    if (!active || busy) return;
    const id = active.id;
    const epoch = generation;
    busy = true;
    error = "";
    try {
      const page = await api.getTermReportDates(
        id,
        { cursor: reset ? "" : reviewCursor, limit: 20 },
        { session },
      );
      if (epoch !== generation || active?.id !== id) return;
      const members = new Map((reset ? [] : review).map((member) => [documentKey(member), member]));
      for (const member of page.members) {
        const key = documentKey(member);
        const existing = members.get(key);
        members.set(
          key,
          existing
            ? { ...member, candidates: [...existing.candidates, ...member.candidates] }
            : member,
        );
      }
      review = [...members.values()];
      reviewCursor = page.next_cursor ?? "";
      reviewLoaded = true;
    } catch (cause) {
      fail(cause);
    } finally {
      busy = false;
    }
  }

  function documentKey(member: DateReviewMember): string {
    return `${member.document.node_id}:${member.document.version_id}:${member.document.sha256}`;
  }

  function canInterpret(candidate: DateCandidate): boolean {
    return (
      candidate.rejection === "ambiguous_numeric_date" || candidate.rejection === "timezone_omitted"
    );
  }

  function displayDate(candidate: DateCandidate): string {
    return candidate.source_class === "content" && candidate.locator.rendition_id
      ? candidate.raw.replace(/\\([-/,])/g, "$1")
      : candidate.raw;
  }

  function choose(member: DateReviewMember, candidate: DateCandidate): void {
    const key = documentKey(member);
    choices = {
      ...choices,
      [key]: {
        action: canInterpret(candidate) ? "interpret" : "select",
        candidate_id: candidate.id,
        document: candidate.document,
        evidence_sha256: candidate.locator.evidence_sha256 ?? "",
        reason: "",
      },
    };
  }

  function updateChoice(member: DateReviewMember, field: keyof DateChoice, value: string): void {
    const key = documentKey(member);
    const current = choices[key];
    if (current)
      choices = {
        ...choices,
        [key]:
          field === "action"
            ? {
                ...current,
                action: value,
                reviewed_date: undefined,
                reviewed_timezone: undefined,
                reviewed_role: undefined,
              }
            : { ...current, [field]: value },
      };
  }

  let confirmation = $state<PhotoCullConfirmation>();
  let asking = false;
  // Date choices belong to the open report, which can't be reopened with them.
  async function close(): Promise<void> {
    const typedChoice = Object.values(choices).some(
      (choice) => choice.reason || choice.reviewed_date || choice.reviewed_timezone,
    );
    if (typedChoice) {
      if (asking) return;
      asking = true;
      const leave = await confirmation?.confirm(
        "Discard date choices?",
        "Discard choices",
        "The reasons and dates you typed for this report aren't saved.",
        "Keep reviewing",
      );
      asking = false;
      if (!leave) return;
    }
    onclose();
  }

  async function revise(): Promise<void> {
    if (!active || busy) return;
    const id = active.id;
    const observed = `${rangeText(active.terms)} report run ${formatDate(active.observed_at)}`;
    const epoch = generation;
    const selected = Object.values(choices);
    const entries = Object.entries(choices);
    const unexplained = entries.find(([, choice]) => !choice.reason.trim());
    const unfinished =
      unexplained ??
      entries.find(
        ([, choice]) =>
          choice.action === "interpret" &&
          (!choice.reviewed_date?.trim() || !choice.reviewed_timezone?.trim()),
      );
    if (unfinished) {
      // The date can come from an attachment, so name the document on the card.
      const [key] = unfinished;
      const node = key.split(":")[0];
      // Review dates reloads only the first page, but keeps choices made on later ones.
      const listed = review.some((member) => documentKey(member) === key);
      error = `${unexplained ? "Give a reason" : "Enter a reviewed date and source timezone"} for document ${node}.${
        listed ? "" : " Select Load more dates to show it."
      }`;
      return;
    }
    busy = true;
    error = "";
    try {
      const revised = await api.reviseTermReport(id, { choices: selected }, { session });
      if (epoch !== generation || active?.id !== id) return;
      active = revised;
      review = [];
      reviewLoaded = false;
      choices = {};
      notice = null;
      await loadHistory(session, true);
    } catch (cause) {
      fail(cause, observed);
    } finally {
      busy = false;
    }
  }

  async function download(format: "csv" | "bundle"): Promise<void> {
    if (!active || busy) return;
    busy = true;
    error = "";
    try {
      const ticket = await api.issueTermReportDownload(active.id, { format }, { session });
      const link = document.createElement("a");
      link.href = webURL(ticket.url);
      document.body.append(link);
      link.click();
      link.remove();
    } catch (cause) {
      fail(cause);
    } finally {
      busy = false;
    }
  }
</script>

{#snippet reportBody()}
  {#snippet errorText()}
    {#each error.split(/(\d{4}-\d{2}-\d{2})/) as part, index}
      {#if index % 2}
        <span class="tool-row-date">
          {part}
        </span>
      {:else}
        {part}
      {/if}
    {/each}
  {/snippet}
  {#snippet reportForm()}
    <section class="tool-section" aria-label="Report terms">
      <div class="terms" role="table" aria-label="Terms">
        <div class="term-row term-head" role="row">
          <span role="columnheader">Expression</span><span role="columnheader">Syntax</span><span
            role="columnheader"
          >
            Date range
          </span><span role="columnheader"><span class="kit-sr-only">Remove</span></span>
        </div>
        {#each draft.terms as term, index (term.number)}
          <div class="term-row" role="row">
            <span role="cell">
              <TextInput
                ariaLabel={`Expression for term ${term.number}`}
                bind:value={term.expression}
                placeholder="Search expression"
                autofocus={index === 0}
                block
              />
            </span>
            <span role="cell">
              <SelectDropdown
                title={`Syntax for term ${term.number}`}
                value={term.syntax}
                options={syntaxOptions}
                onchange={(value) => (term.syntax = value)}
              />
            </span>
            <span role="cell">
              <DateRangePicker
                selection={{ mode: "custom", from: term.dates.start, to: term.dates.end }}
                presets={[]}
                align="right"
                onSelect={(selection) => {
                  const range = resolveRange(selection);
                  term.dates = { start: range.from, end: range.to };
                }}
              />
            </span>
            <span role="cell">
              {#if draft.terms.length > 1}
                <IconButton
                  size="sm"
                  ariaLabel={`Remove term ${term.number}`}
                  title="Remove term"
                  onclick={() => (draft.terms = draft.terms.filter((_, at) => at !== index))}
                >
                  <XIcon size="14" aria-hidden="true" />
                </IconButton>
              {/if}
            </span>
          </div>
        {/each}
      </div>
      <div class="tool-actions tool-actions--start">
        <Button size="sm" disabled={draft.terms.length >= 128} label="Add term" onclick={addTerm}>
          <PlusIcon size="14" aria-hidden="true" />
        </Button>
      </div>
    </section>

    <Disclosure variant="plain" class="tool-disclosure" bind:open={optionsOpen}>
      {#snippet summary()}
        <span class="tool-label">Options</span><span class="tool-disclosure-value">
          {optionSummary}
        </span>
      {/snippet}
      <div class="tool-grid">
        <div class="tool-field tool-span-all">
          <span class="tool-label">Sources</span>
          {#if draft.selected_documents}
            <span>Selected documents ({draft.selected_documents.documents?.length ?? 0})</span>
          {:else}
            <div class="scope">
              <SegmentedControl
                ariaLabel="Sources"
                value={draft.all_documents ? "all" : "imports"}
                options={[
                  { value: "all", label: "All documents" },
                  { value: "imports", label: "Selected imports" },
                ]}
                onchange={(value) => (draft.all_documents = value === "all")}
              />
            </div>
            {#if !draft.all_documents}
              <span class="tool-muted">Email attachments aren't included.</span>
              <div class="collection-list" {@attach overlayScrollbars({ axis: "both" })}>
                {#each collectionItems as collection (collection.id)}
                  <Checkbox
                    checked={(draft.collection_ids ?? []).includes(collection.id)}
                    onchange={() => toggleCollection(collection.id)}
                    label={`${displayName(collection)} · ${collection.file_count} files`}
                  />
                {/each}
                {#if !collectionItems.length && collectionLoading}
                  <span><Spinner size={14} /> Loading…</span>
                {/if}
                {#if !collectionItems.length && !collectionLoading}
                  <span class="tool-muted">No imports yet.</span>
                {/if}
                {#if collectionItems.length < collectionTotal}
                  <div class="tool-actions tool-actions--start">
                    <Button
                      size="sm"
                      disabled={collectionLoading}
                      onclick={() => void loadCollections()}
                    >
                      {collectionLoading ? "Loading…" : "Show more"}
                    </Button>
                  </div>
                {/if}
              </div>
            {/if}
          {/if}
        </div>
        <div class="tool-field tool-span-3">
          <label for="report-profile">Processing profile</label>
          <TextInput
            id="report-profile"
            value={draft.profile ?? ""}
            oninput={(value) => (draft.profile = value)}
            placeholder="All searchable text"
            block
          />
        </div>
        <div class="tool-field tool-span-3">
          <span class="tool-label" id="report-coverage-label">
            Incomplete dates, text, or relationships
          </span>
          <SelectDropdown
            title="Missing information"
            value={draft.coverage_mode}
            options={coverageOptions}
            onchange={(value) => (draft.coverage_mode = value)}
          />
        </div>
        <div class="tool-field tool-span-2">
          <label for="report-zone">Report timezone</label>
          <TextInput id="report-zone" bind:value={draft.timezone} placeholder="UTC" block />
        </div>
        <div class="tool-field tool-span-2">
          <label for="report-source-zone">Fallback source timezone</label>
          <TextInput
            id="report-source-zone"
            value={draft.source_timezone ?? ""}
            oninput={(value) => (draft.source_timezone = value)}
            placeholder="None"
            block
          />
        </div>
        <div class="tool-field tool-span-2">
          <span class="tool-label">Ambiguous dates</span>
          <SelectDropdown
            title="Ambiguous numeric dates"
            value={draft.numeric_date_order ?? ""}
            options={dateOrderOptions}
            onchange={(value) => (draft.numeric_date_order = value)}
          />
        </div>
      </div>
    </Disclosure>

    <div class="tool-actions">
      {#if changed}<Button disabled={busy} onclick={discardDraft}>Discard</Button>{/if}
      {#if page}<Button disabled={busy} onclick={closeDraft}>Cancel</Button>{/if}
      <Button tone="info" surface="solid" disabled={busy} onclick={() => void run()}>
        {busy ? "Creating report…" : "Create report"}
      </Button>
    </div>
  {/snippet}
  <div class="tool-body">
    {#if selectionConflict}
      <section class="tool-section selection-conflict" aria-label="Selected documents changed">
        <Notice
          tone="warning"
          title="Selected documents changed"
          message="The report didn't run. Some selected documents have a different version or are no longer available."
        />
        {#if error}<p class="tool-error" role="alert">{@render errorText()}</p>{/if}
        {#if selectionResult}
          <div class="selection-list-frame" bind:this={selectionListFrame}>
            <ul
              class="tool-list selection-list"
              {@attach overlayScrollbars({ axis: "both", host: selectionListFrame })}
            >
              {#each
                selectionResult.filter((item) => item.status !== "current") as item (item.selected
                  .node_id)
              }
                <li>
                  <div class="tool-row-main">
                    <strong title={item.path || item.name}>
                      {item.path?.replace(/^\//, "") ||
                        item.name ||
                        `Document ${item.selected.node_id}`}
                    </strong><span>
                      {item.status === "changed"
                        ? `Selected: ${item.selected_recorded ? formatDate(item.selected_recorded) : "date unavailable"} · Current: ${item.selected_recorded && formatDate(item.selected_recorded) === formatDate(item.modified ?? "") ? "different version" : formatDate(item.modified ?? "")}`
                        : item.status === "trashed"
                          ? "In trash"
                          : "No longer available"}
                    </span>
                  </div>
                  <div class="tool-row-actions">
                    {#if item.status === "changed"}
                      <Checkbox
                        label="Include current version"
                        checked={!!selectionAccepted[item.selected.node_id]}
                        onchange={(checked) => (selectionAccepted[item.selected.node_id] = checked)}
                      />
                    {:else}
                      <span class="tool-muted">Will be left out</span>
                    {/if}
                  </div>
                </li>
              {/each}
            </ul>
          </div>
          <p class="tool-muted">
            {selectedCount
              ? `The report will cover ${selectedCount} of ${selectionResult.length} selected documents.`
              : "Include at least one document to create a report."}
          </p>
          <div class="tool-actions tool-actions--start">
            <Button disabled={busy || !selectedCount} onclick={applySelection}>
              Use this selection
            </Button>
          </div>
        {:else}
          <div class="tool-actions tool-actions--start">
            <Button
              disabled={busy}
              label={busy ? "Refreshing…" : "Refresh selection"}
              children={busy ? spinner : undefined}
              onclick={() => void refreshSelection()}
            />
          </div>
        {/if}
      </section>
    {:else if error}
      <p class="tool-error" role="alert">{@render errorText()}</p>
    {/if}
    {#if notice?.title}
      <Notice tone="success" title={notice.title} message={notice.message} />
    {:else if notice}
      <p role="status">{notice.message}</p>
    {/if}

    {#if editing}{@render reportForm()}{/if}

    {#if active}
      <Card level="default" padding="sm" title={draftChanged ? "Previous report" : "Report"}>
        {#snippet actions()}
          <span class="tool-muted">
            {active?.state === "complete" ? "Counts ready" : "Dates need review"} ·
            {formatDate(active?.observed_at ?? "")}
          </span>
        {/snippet}
        <div class="result">
          {#if draftChanged}<p role="status">These counts use your previous search.</p>{/if}
          {#if active.state === "needs_review"}
            <p>
              Review {active.unresolved_dates} document date{active.unresolved_dates === 1
                ? ""
                : "s"}
              before counts are shown.
            </p>
          {:else}
            <p class="tool-muted">
              {active.coverage.scoped} in date ranges · {active.coverage.searchable} searchable ·
              {active.coverage.missing_text} missing text ·
              {active.coverage.incomplete_families} with incomplete relationships ·
              {active.coverage.fallback_dates} dated from vault records · expires
              {formatDate(active.expires_at)}
            </p>
          {/if}
          {#if active.coverage.warnings?.length}
            <ul>
              {#each active.coverage.warnings as warning}<li>{warning}</li>{/each}
            </ul>
          {/if}
          {#if active.state === "complete" && active.counts}
            <div class="count-table-frame" bind:this={countTableFrame}>
              <div
                class="count-table"
                role="table"
                aria-label="Search report counts"
                {@attach overlayScrollbars({ axis: "both", host: countTableFrame })}
              >
                <div class="count-row header" role="row">
                  <span role="columnheader">#</span><span role="columnheader">Terms</span><span
                    role="columnheader"
                  >
                    Date range
                  </span><span role="columnheader">Hits</span><span role="columnheader">
                    Hits plus family
                  </span><span role="columnheader">Unique hits</span><span role="columnheader">
                    Documents in unique families
                  </span><span role="columnheader">Unique hits plus family</span>
                </div>
                {#each active.counts as count, index}
                  <div class="count-row" role="row">
                    <span role="cell">{active.terms[index]?.number}</span><span role="cell">
                      {active.terms[index]?.expression}
                    </span><span role="cell">
                      {active.terms[index]?.dates.start} to {active.terms[index]?.dates.end}
                    </span><span role="cell">{count.hits}</span><span role="cell">
                      {count.hits_plus_family}
                    </span><span role="cell">{count.unique_hits}</span><span role="cell">
                      {count.unique_families}
                    </span><span role="cell">{count.unique_hits_plus_family}</span>
                  </div>
                {/each}
              </div>
            </div>
          {/if}
          <div class="tool-actions">
            <Button
              disabled={busy}
              tone={active.state === "complete" ? "neutral" : "info"}
              surface={active.state === "complete" ? "outline" : "solid"}
              onclick={() => void loadDates(true)}
            >
              Review dates
            </Button>
            {#if active.state === "complete" && active.counts}
              <Button disabled={busy} onclick={() => void download("bundle")}>
                {draftChanged ? "Download previous evidence ZIP" : "Download evidence ZIP"}
              </Button><Button
                tone="info"
                surface="solid"
                disabled={busy}
                onclick={() => void download("csv")}
              >
                {draftChanged ? "Download previous CSV" : "Download CSV"}
              </Button>
            {/if}
          </div>
          {#if reviewLoaded}
            <div class="review">
              {#each review as member (documentKey(member))}
                <div
                  class="review-item"
                  role="group"
                  aria-label={`Document ${member.document.node_id}`}
                >
                  <div class="review-title">
                    <strong>Document {member.document.node_id}</strong>
                    <span class="tool-muted">
                      {member.selection.date
                        ? `Selected ${member.selection.date} (${member.selection.reason})`
                        : "Date unresolved"}
                    </span>
                  </div>
                  <RadioGroup
                    legend="Date source"
                    name={`review-${documentKey(member)}`}
                    value={choices[documentKey(member)]?.candidate_id}
                    options={member.candidates.map((candidate) => ({
                      value: candidate.id,
                      label: `${candidate.role} · ${displayDate(candidate)} · ${candidate.source_class}${
                        candidate.rejection ? ` · ${candidate.rejection}` : ""
                      }`,
                      disabled: !!candidate.rejection && !canInterpret(candidate),
                    }))}
                    onchange={(value) => {
                      const candidate = member.candidates.find((item) => item.id === value);
                      if (candidate) choose(member, candidate);
                    }}
                  />
                  {#if choices[documentKey(member)]}
                    {@const choice = choices[documentKey(member)]}
                    {@const candidate = member.candidates.find(
                      (item) => item.id === choice.candidate_id,
                    )}
                    <div class="tool-grid">
                      <div class="tool-field tool-span-3">
                        <span class="tool-label">Action</span>
                        <SelectDropdown
                          title="Action"
                          value={choice.action}
                          options={
                            candidate && canInterpret(candidate)
                              ? [{ value: "interpret", label: "Interpret source date" }]
                              : [
                                  { value: "select", label: "Select source date" },
                                  { value: "reclassify", label: "Reclassify role" },
                                ]
                          }
                          onchange={(value) => updateChoice(member, "action", value)}
                        />
                      </div>
                      <div class="tool-field tool-span-3">
                        <span class="tool-label">Reason</span>
                        <TextInput
                          ariaLabel="Reason"
                          value={choice.reason}
                          oninput={(value) => updateChoice(member, "reason", value)}
                          block
                        />
                      </div>
                      {#if choice.action === "interpret"}
                        <div class="tool-field tool-span-3">
                          <span class="tool-label">Reviewed date</span>
                          <TextInput
                            ariaLabel="Reviewed date"
                            value={choice.reviewed_date ?? ""}
                            oninput={(value) => updateChoice(member, "reviewed_date", value)}
                            placeholder="YYYY-MM-DD"
                            block
                          />
                        </div>
                        <div class="tool-field tool-span-3">
                          <span class="tool-label">Source timezone</span>
                          <TextInput
                            ariaLabel="Source timezone"
                            value={choice.reviewed_timezone ?? ""}
                            oninput={(value) => updateChoice(member, "reviewed_timezone", value)}
                            placeholder="UTC"
                            block
                          />
                        </div>
                      {/if}
                      {#if choice.action !== "select"}
                        <div class="tool-field tool-span-3">
                          <span class="tool-label">Reviewed role</span>
                          <SelectDropdown
                            title="Reviewed role"
                            value={choice.reviewed_role ?? ""}
                            options={roleOptions}
                            onchange={(value) => updateChoice(member, "reviewed_role", value)}
                          />
                        </div>
                      {/if}
                    </div>
                  {/if}
                </div>
              {/each}
              <div class="tool-actions">
                {#if reviewCursor}
                  <Button disabled={busy} onclick={() => void loadDates()}>Load more dates</Button>
                {/if}
                <Button
                  tone="info"
                  surface="solid"
                  disabled={busy || !Object.keys(choices).length}
                  onclick={() => void revise()}
                >
                  Create report with these date choices
                </Button>
              </div>
            </div>
          {/if}
        </div>
      </Card>
    {/if}

    <section class="tool-section" aria-labelledby="report-history-heading">
      <h3 id="report-history-heading">Recent reports</h3>
      {#if !history.length && historyLoading}
        <p class="tool-muted"><Spinner size={14} /> Loading…</p>
      {/if}
      {#if !history.length && !historyLoading}<p class="tool-muted">No reports yet.</p>{/if}
      {#if history.length}
        <ul class="tool-list">
          {#each history as item (item.summary.id)}
            <li>
              <div class="tool-row-main">
                <strong>{item.request.terms.map((term) => term.expression).join(" · ")}</strong>
                <span class="tool-row-wrap">
                  {#each uniqueRanges(item.request.terms) as dates}
                    <span class="tool-row-date">
                      {dates.start}
                    </span>
                    to
                    <span class="tool-row-date">{dates.end}</span>&nbsp;·&nbsp;
                  {/each}{formatDate(item.summary.observed_at)}&nbsp;·&nbsp;{item.summary.state ===
                  "complete"
                    ? "Counts ready"
                    : "Dates need review"}&nbsp;·&nbsp;{item.request.selected_documents
                    ? `Selected documents (${item.request.selected_documents.documents?.length ?? 0})`
                    : item.request.all_documents
                      ? "All documents"
                      : `${item.request.collection_ids?.length ?? 0} import${item.request.collection_ids?.length === 1 ? "" : "s"}`}
                </span>
              </div>
              <Button size="sm" disabled={busy} onclick={() => useHistory(item)}>
                Use as draft
              </Button>
            </li>
          {/each}
        </ul>
      {/if}
      {#if history.length < historyTotal}
        <div class="tool-actions tool-actions--start">
          <Button size="sm" disabled={historyLoading} onclick={() => void loadHistory()}>
            {historyLoading ? "Loading…" : "Show more"}
          </Button>
        </div>
      {/if}
    </section>
  </div>
{/snippet}

<DrawerShell
  title={page ? "Reports" : "Search term report"}
  level={page ? 2 : 1}
  closeLabel="Close search term report"
  onclose={() => void close()}
>
  {#snippet actions()}
    {#if page && !editing}
      <Button size="sm" disabled={busy} onclick={openDraft}>Run report</Button>
    {/if}
  {/snippet}
  {@render reportBody()}
</DrawerShell>

<PhotoCullConfirmation bind:this={confirmation} />

{#snippet spinner()}<Spinner size={14} />{/snippet}

<style>
  .terms {
    display: grid;
    gap: var(--space-3);
  }
  .term-row {
    display: grid;
    grid-template-columns: minmax(0, 1fr) 120px 200px 28px;
    align-items: center;
    gap: var(--space-4);
  }
  .term-row > span {
    min-width: 0;
  }
  .term-head {
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
    font-weight: var(--font-weight-medium, 500);
  }
  .term-row :global(.kit-select-dropdown),
  .term-row :global(.kit-date-range-picker__trigger) {
    width: 100%;
    min-width: 0;
  }
  .scope {
    display: flex;
  }
  .selection-conflict {
    padding-bottom: var(--space-6);
    border-bottom: 1px solid var(--border-muted);
  }
  .selection-list-frame {
    position: relative;
    min-width: 0;
  }
  .selection-list {
    max-height: 220px;
    overflow: auto;
  }
  .collection-list {
    display: grid;
    gap: var(--space-3);
    max-height: 220px;
    overflow: auto;
    padding: var(--space-4);
    border: 1px solid var(--border-muted);
    border-radius: var(--radius-md);
  }
  .result,
  .review {
    display: grid;
    gap: var(--space-5);
  }
  .result ul {
    margin: 0;
    padding-left: var(--space-7);
  }
  .review-item {
    display: grid;
    gap: var(--space-4);
    padding: var(--space-5);
    border: 1px solid var(--border-muted);
    border-radius: var(--radius-md);
  }
  .review-title {
    display: flex;
    flex-wrap: wrap;
    align-items: baseline;
    gap: var(--space-4);
  }
  .count-table-frame {
    position: relative;
    min-width: 0;
    overflow: clip;
    border: 1px solid var(--border-muted);
    border-radius: var(--radius-md);
  }
  .count-table {
    overflow: auto;
  }
  .count-row {
    display: grid;
    grid-template-columns: 32px minmax(140px, 2fr) 190px repeat(5, minmax(84px, 1fr));
    min-width: 900px;
    gap: var(--space-4);
    padding: var(--space-3) var(--space-4);
    border-bottom: 1px solid var(--border-muted);
    font-variant-numeric: tabular-nums;
  }
  .count-row:last-child {
    border-bottom: 0;
  }
  .count-row.header {
    align-items: end;
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
    font-weight: var(--font-weight-medium, 500);
    background: var(--bg-inset);
  }
  @media (max-width: 640px) {
    .terms {
      gap: var(--space-6);
    }
    .term-row {
      grid-template-columns: minmax(0, 1fr) 28px;
    }
    .term-head {
      display: none;
    }
    .term-row > span {
      grid-column: 1 / -1;
    }
    .term-row > span:has(~ span:nth-child(4):not(:empty)) {
      grid-column: 1;
    }
    .term-row > span:nth-child(4) {
      grid-column: 2;
    }
    .term-row > span:empty {
      display: none;
    }
    .term-row :global(.kit-select-dropdown) {
      max-width: none;
    }
    .term-row :global(.kit-date-range-picker) {
      display: flex;
    }
  }
</style>
