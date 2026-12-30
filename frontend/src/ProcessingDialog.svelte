<script lang="ts">
  import * as generated from "./generated/docbank.js";
  import { onMount, tick } from "svelte";
  import HardDriveIcon from "@lucide/svelte/icons/hard-drive";
  import SendIcon from "@lucide/svelte/icons/send";
  import ArchiveIcon from "@lucide/svelte/icons/archive";
  import {
    Disclosure,
    Button,
    Checkbox,
    FormField,
    Modal,
    SelectDropdown,
    Spinner,
  } from "@kenn-io/kit-ui";
  import { APIError } from "./api-transport.js";
  import { startProcessing, type ProcessingRun } from "./receipts.js";
  import { formatBytes } from "./format.js";
  import InspectorDetails, { type InspectorFact } from "./InspectorDetails.svelte";
  import {
    consentLabel,
    characterLimitSentence,
    conversionFailures,
    externalDestinations,
    describeClasses,
    ineligibleSentence,
    keptSentence,
    processingPurpose,
    processingSetupURL,
    purposeLabels,
    whereSentences,
  } from "./processing-summary.js";
  import type {
    CoverageReport,
    Node,
    ProcessingJob,
    ProcessingPlan,
    ProcessingStatus,
  } from "./generated/docbank.js";

  interface Props {
    session: string;
    node: Node;
    path: string;
    onclose: () => void;
    onauthfailure: (cause: unknown) => void;
    onrendition: (attachmentID: string) => void;
    onstart?: (run: Promise<ProcessingRun>) => void;
  }

  let { session, node, path, onclose, onauthfailure, onrendition, onstart }: Props = $props();

  type Option = { name: string; plan: ProcessingPlan };
  // Refusals about the file's type rather than this particular file.
  const unsupportedReasons = new Set([
    "unsupported_media_type",
    "unbounded_media_family",
    "photo_not_eligible",
  ]);

  let options = $state<Option[]>([]);
  let profileName = $state("");
  // Profiles whose plan couldn't be built; they would otherwise vanish without a word.
  let unavailable = $state<string[]>([]);
  let coverage = $state<CoverageReport | null>(null);
  let job = $state<ProcessingJob | null>(null);
  let status = $state<Pick<
    ProcessingStatus,
    "state" | "failure_code" | "failure_characters" | "failure_character_limit"
  > | null>(null);
  let consented = $state(false);
  let allowOfficeReferences = $state(false);
  let pdfPassword = $state("");
  let passwordError = $state("");
  let loading = $state(true);
  let running = $state(false);
  let error = $state("");
  let processingController: AbortController | null = null;
  let generation = 0;

  const selected = $derived(options.find((option) => option.name === profileName) ?? null);
  const plan = $derived(selected?.plan ?? null);
  const purpose = $derived(plan ? processingPurpose(plan, node.mime_type) : "extract");
  const labels = $derived(purposeLabels[purpose]);
  const title = $derived(labels.title);
  const done = $derived(status?.state === "completed");
  const failed = $derived(status?.state === "failed" || !!status?.failure_code);
  const passwordRequired = $derived(plan?.rendition_ineligible_reason === "pdf_password_required");
  const officeReferences = $derived(
    plan?.rendition_ineligible_reason === "office_external_reference",
  );
  const askPassword = $derived(
    passwordRequired && !loading && !done && coverage?.state !== "complete",
  );
  const canRun = $derived(
    !!plan &&
      (!plan.rendition_ineligible_reason ||
        (askPassword && !!pdfPassword) ||
        (officeReferences && allowOfficeReferences)) &&
      !running &&
      !loading &&
      (!plan.consent_required || consented),
  );

  onMount(() => {
    void load();
    return () => {
      generation += 1;
      cancelProcessing();
    };
  });

  function cancelProcessing(): void {
    processingController?.abort();
    processingController = null;
    running = false;
  }

  function close(): void {
    pdfPassword = "";
    passwordError = "";
    generation += 1;
    cancelProcessing();
    onclose();
  }

  function handleFailure(cause: unknown): void {
    if (cause instanceof APIError && cause.status === 401) {
      onauthfailure(cause);
      onclose();
      return;
    }
    showFailure(cause);
  }

  // A file that already failed is refused with its sizes instead of streaming a status.
  function showFailure(cause: unknown): void {
    if (cause instanceof APIError && cause.characterLimit)
      status = {
        state: "failed",
        failure_code: "document_chars_exceeded",
        ...cause.characterLimit,
      };
    else error = cause instanceof Error ? cause.message : String(cause);
  }

  async function planProfile(name: string): Promise<ProcessingPlan> {
    return generated.planDocumentProcessing(
      {
        selector: {
          node_id: node.id,
          content_version_id: node.current_version_id!,
          profile: name,
        },
      },
      { session },
    );
  }

  // Plans every profile so only the ones that accept this file's type are offered.
  async function load(keep = ""): Promise<void> {
    const request = ++generation;
    cancelProcessing();
    allowOfficeReferences = false;
    loading = true;
    error = "";
    pdfPassword = "";
    passwordError = "";
    job = null;
    status = null;
    coverage = null;
    try {
      const profiles = await generated.listDocumentProcessingProfiles(undefined, { session });
      if (request !== generation || !node.current_version_id) return;
      const planned = await Promise.allSettled(profiles.map((item) => planProfile(item.name)));
      if (request !== generation) return;
      const next: Option[] = [];
      const failed: string[] = [];
      for (const [index, result] of planned.entries()) {
        if (result.status === "rejected") {
          if (result.reason instanceof APIError && result.reason.status === 401)
            throw result.reason;
          failed.push(profiles[index]!.name);
          continue;
        }
        if (unsupportedReasons.has(result.value.rendition_ineligible_reason ?? "")) continue;
        next.push({ name: profiles[index]!.name, plan: result.value });
      }
      const failure = planned.find((result) => result.status === "rejected");
      if (next.length === 0 && failure?.status === "rejected") throw failure.reason;
      options = next;
      unavailable = failed;
      profileName =
        next.find((option) => option.name === keep)?.name ??
        next.find((option) => !option.plan.consent_required)?.name ??
        next.find((option) => externalDestinations(option.plan).length === 0)?.name ??
        next[0]?.name ??
        "";
      consented = false;
      await loadCoverage(request);
    } catch (cause) {
      if (request === generation) handleFailure(cause);
    } finally {
      if (request === generation) loading = false;
    }
  }

  async function loadCoverage(request: number): Promise<void> {
    if (!plan || !node.current_version_id) return;
    try {
      const next = await generated.getDocumentProcessingCoverage(
        {
          profile: profileName,
          vault_uid: plan.vault_uid,
          content_version_id: [node.current_version_id],
        },
        { session },
      );
      if (request === generation) coverage = next;
    } catch (cause) {
      if (request === generation) handleFailure(cause);
    }
  }

  function chooseProfile(name: string): void {
    if (name === profileName) return;
    const request = ++generation;
    cancelProcessing();
    profileName = name;
    allowOfficeReferences = false;
    pdfPassword = "";
    passwordError = "";
    consented = false;
    error = "";
    job = null;
    status = null;
    coverage = null;
    void loadCoverage(request);
  }

  async function execute(): Promise<void> {
    if (!plan || !canRun || !node.current_version_id) return;
    const request = generation;
    cancelProcessing();
    const active = new AbortController();
    processingController = active;
    running = true;
    error = "";
    passwordError = "";
    job = null;
    status = null;
    try {
      // Accepted work and the app's completion observer outlive this dialog.
      const run = startProcessing(
        session,
        plan.selector,
        plan.fingerprint,
        plan.profile_fingerprint,
        plan.consent_required,
        (event) => {
          if (processingController === active && event.job) job = event.job;
        },
        undefined,
        pdfPassword,
        officeReferences && allowOfficeReferences,
      );
      allowOfficeReferences = false;
      onstart?.(run);
      const result = await run;
      if (processingController !== active) return;
      job = result.job;
      status = result.status;
      if (result.status.state === "completed") pdfPassword = "";
      const fresh = await planProfile(profileName);
      if (processingController !== active) return;
      options = options.map((option) =>
        option.name === profileName ? { ...option, plan: fresh } : option,
      );
      await loadCoverage(request);
    } catch (cause) {
      if (
        processingController === active &&
        !(cause instanceof DOMException && cause.name === "AbortError")
      ) {
        if (cause instanceof APIError && cause.code === "pdf_password_incorrect") {
          passwordError = cause.message;
        } else if (
          pdfPassword &&
          cause instanceof APIError &&
          cause.code === "rendition_source_ineligible" &&
          cause.renditionIneligibleReason
        ) {
          const reason = cause.renditionIneligibleReason;
          pdfPassword = "";
          options = options.map((option) =>
            option.name === profileName
              ? { ...option, plan: { ...option.plan, rendition_ineligible_reason: reason } }
              : option,
          );
        } else handleFailure(cause);
      }
    } finally {
      if (processingController === active) {
        processingController = null;
        running = false;
        if (passwordError) {
          await tick();
          document.getElementById("processing-pdf-password")?.focus();
        }
      }
    }
  }

  async function revokeConsent(): Promise<void> {
    const request = ++generation;
    loading = true;
    error = "";
    try {
      await generated.revokeDocumentProcessingConsent({ session });
      // The grants are gone even if reloading the plans below fails.
      consented = false;
      options = options.map((option) =>
        option.plan.consent_state === "active"
          ? {
              ...option,
              plan: { ...option.plan, consent_required: true, consent_state: "revoked" },
            }
          : option,
      );
      if (request !== generation) return;
      await load(profileName);
    } catch (cause) {
      if (request === generation) handleFailure(cause);
    } finally {
      if (request === generation) loading = false;
    }
  }

  function coverageSentence(report: CoverageReport | null): string {
    if (!report) return "";
    if (report.state === "complete") return "Done for this version.";
    if (report.state === "rebuilding") return "Updating. The previous result stays available.";
    const started =
      report.renditions.complete > 0 || report.embeddings.some((item) => item.complete > 0);
    return report.state === "partial" && started ? "Partly done for this version." : "";
  }

  function permissionWord(state: ProcessingPlan["consent_state"]): string {
    switch (state) {
      case "active":
        return "Allowed";
      case "required":
        return "Not yet allowed";
      case "expired":
        return "Expired";
      case "revoked":
        return "Revoked";
    }
  }

  function model(hop: ProcessingPlan["flow"][number]): string | undefined {
    const { model, model_revision } = hop.runtime_disclosure;
    if (!model) return undefined;
    return model_revision ? `${model}@${model_revision}` : model;
  }

  const facts = $derived.by<InspectorFact[]>(() => {
    if (!plan) return [];
    const hops = plan.flow.filter(
      (hop, index, flow) =>
        flow.findIndex(
          (other) =>
            other.provider_id === hop.provider_id &&
            other.runtime_disclosure.endpoint === hop.runtime_disclosure.endpoint,
        ) === index,
    );
    const seen = [...new Set(plan.flow.flatMap((hop) => hop.runtime_disclosure.metadata_classes))];
    const result: InspectorFact[] = [{ label: "Profile", value: profileName, mono: false }];
    hops.forEach((hop, index) => {
      const suffix = hops.length > 1 ? ` ${index + 1}` : "";
      const local = hop.trust_boundary === "local_process";
      result.push(
        { label: `Service${suffix}`, value: hop.provider_id, copy: true },
        {
          label: `Address${suffix}`,
          value: local ? "This computer" : hop.runtime_disclosure.endpoint,
          copy: !local,
        },
        { label: `Model${suffix}`, value: model(hop), copy: true },
        { label: `Deployment${suffix}`, value: hop.runtime_disclosure.deployment, copy: true },
      );
    });
    result.push(
      { label: "Sends", value: describeClasses(plan.disclosed_classes) },
      { label: "Service sees", value: describeClasses(seen) },
      { label: "Keeps", value: describeClasses(plan.retained_classes) },
      { label: "Size", value: formatBytes(plan.estimate.source_bytes) },
      { label: "Service calls", value: plan.estimate.provider_calls },
      {
        label: "Search vectors",
        value: plan.estimate.vector_spaces > 0 ? plan.estimate.vector_spaces : undefined,
      },
      {
        label: "Backups",
        value: plan.backup_consequence.replace(/^./, (char) => char.toUpperCase()),
      },
      { label: "Permission", value: permissionWord(plan.consent_state) },
      { label: "Plan ID", value: plan.fingerprint, copy: true, wrap: true },
      { label: "Profile ID", value: plan.profile_fingerprint, copy: true, wrap: true },
      { label: "Version", value: node.current_version_id, copy: true },
      { label: "Job ID", value: job?.id, copy: true },
    );
    if (coverage) {
      result.push({
        label: "Text",
        value: `${coverage.renditions.complete} of ${coverage.renditions.total} done`,
      });
      for (const item of coverage.embeddings)
        result.push({
          label: `Vectors ${item.name}`,
          value: `${item.complete} of ${item.total} done`,
        });
    }
    return result;
  });
</script>

<Modal
  {title}
  ariaLabel={title}
  width="520px"
  onclose={close}
  closable
  closeOnOverlayClick={!running}
  footer={plan ? actions : undefined}
>
  <div class="processing">
    <p class="file" title={path}>{path}</p>
    {#if loading && options.length === 0}
      <p class="muted"><Spinner size={14} /> Checking profiles…</p>
    {:else if error && options.length === 0}
      <p class="error" role="alert">{error}</p>
      <div><Button size="sm" onclick={() => void load()}>Try again</Button></div>
    {:else if options.length === 0}
      <p>
        No processing profile handles this file type. <a
          href={processingSetupURL}
          target="_blank"
          rel="noreferrer"
        >
          Set one up
        </a>
      </p>
    {:else if plan}
      {#if options.length > 1}
        <div class="profile">
          <span>Profile</span>
          <SelectDropdown
            title="Profile"
            value={profileName}
            disabled={running || loading}
            options={options.map((option) => ({ value: option.name, label: option.name }))}
            onchange={chooseProfile}
          />
        </div>
      {/if}
      {#if unavailable.length}
        <p class="muted">Couldn't check {unavailable.join(", ")}. Try again later.</p>
      {/if}
      <ul class="summary">
        {#each whereSentences(plan) as sentence (sentence)}
          <li class:external={sentence.startsWith("Sends")}>
            {#if sentence.startsWith("Sends")}<SendIcon
                size={15}
                aria-hidden="true"
              />{:else}<HardDriveIcon size={15} aria-hidden="true" />{/if}
            <span>{sentence}</span>
          </li>
        {/each}
        <li>
          <ArchiveIcon size={15} aria-hidden="true" /><span>{keptSentence(plan, purpose)}</span>
        </li>
      </ul>
      {#if officeReferences}
        {#if !done}
          <p class="warning" data-kit-tone="warning">
            This Office file links to other resources. The converter may contact external sites or
            read linked files.
          </p>
          <Checkbox
            bind:checked={allowOfficeReferences}
            disabled={running}
            label="Process this file with external references for this run only"
          />
        {/if}
      {:else if plan.rendition_ineligible_reason && (!passwordRequired || askPassword)}
        <p class="warning" data-kit-tone="warning">
          {#if plan.failure_characters && plan.failure_character_limit}
            {characterLimitSentence(plan.failure_characters, plan.failure_character_limit)}
            {conversionFailures.document_chars_exceeded?.remedy}
          {:else}
            {ineligibleSentence(plan.rendition_ineligible_reason)}
          {/if}
        </p>
      {/if}
      {#if askPassword}
        <form
          onsubmit={(event) => {
            event.preventDefault();
            void execute();
          }}
        >
          <FormField
            type="password"
            field={{
              id: "processing-pdf-password",
              label: "PDF password",
              value: pdfPassword,
              error: passwordError,
              disabled: running,
            }}
            autocomplete="off"
            oninput={(value) => {
              pdfPassword = value;
              passwordError = "";
            }}
          />
        </form>
      {/if}
      {#if (!plan.rendition_ineligible_reason || askPassword || officeReferences) && plan.consent_required}
        <Checkbox
          bind:checked={consented}
          disabled={running}
          label={consentLabel(profileName, plan)}
        />
        {#if plan.estimate.scope}<p class="muted">{plan.estimate.scope}</p>{/if}
      {/if}
      {#if error}<p class="error" role="alert">{error}</p>{/if}
      <div aria-live="polite" class="outcome">
        {#if running}
          <!-- The run button shows progress. -->
        {:else if failed}
          {#if status?.failure_character_limit}
            <p class="error">
              Failed: {characterLimitSentence(
                status.failure_characters ?? 0,
                status.failure_character_limit,
              )}
            </p>
            <p class="muted">{conversionFailures.document_chars_exceeded?.remedy}</p>
          {:else if conversionFailures[status?.failure_code ?? ""]}
            {@const failure = conversionFailures[status?.failure_code ?? ""]}
            <p class="error">Failed: {failure?.what}</p>
            <p class="muted">{failure?.remedy}</p>
          {:else}
            <p class="error">
              Failed{status?.failure_code ? `: ${status.failure_code.replaceAll("_", " ")}` : "."}
            </p>
          {/if}
        {:else if done}
          <p>{labels.done}</p>
        {:else if job}
          <p class="muted">Running in the background.</p>
        {:else if coverageSentence(coverage)}
          <p class="muted">{coverageSentence(coverage)}</p>
        {/if}
      </div>
      <Disclosure variant="plain" title="Details">
        <div class="facts"><InspectorDetails {facts} label="Processing details" /></div>
        <Button
          size="sm"
          surface="soft"
          disabled={running || loading}
          onclick={() => void revokeConsent()}
        >
          Revoke all processing permissions
        </Button>
      </Disclosure>
    {/if}
  </div>
</Modal>

{#snippet actions()}
  {#if job?.attachment_id && done}
    <Button size="sm" surface="soft" onclick={() => onrendition(job!.attachment_id!)}>
      {purpose === "transcribe" ? "Read transcript" : "Read text"}
    </Button>
  {/if}
  {#if plan}
    <Button
      size="sm"
      tone="info"
      surface="solid"
      disabled={!canRun}
      label={running ? labels.running : title}
      children={running ? spinner : undefined}
      onclick={() => void execute()}
    />
  {/if}
{/snippet}

{#snippet spinner()}<Spinner size={14} />{/snippet}

<style>
  .processing {
    display: grid;
    gap: var(--space-4);
    min-width: 0;
  }
  p {
    margin: 0;
    color: var(--text-primary);
    font-size: var(--font-size-sm);
    line-height: 1.5;
  }
  .file {
    overflow: hidden;
    color: var(--text-muted);
    font-family: var(--font-mono);
    font-size: var(--font-size-xs);
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .muted {
    display: flex;
    align-items: center;
    gap: var(--space-2);
    color: var(--text-muted);
  }
  a {
    color: var(--accent-blue);
  }
  .error {
    color: var(--accent-red);
  }
  .warning {
    color: var(--kit-tone-ink);
  }
  .profile {
    display: flex;
    align-items: center;
    gap: var(--space-3);
  }
  .profile > span {
    color: var(--text-muted);
    font-size: var(--font-size-sm);
  }
  .profile :global(.kit-select-dropdown) {
    min-width: 200px;
  }
  .summary {
    display: grid;
    gap: var(--space-2);
    margin: 0;
    padding: 0;
    list-style: none;
  }
  .summary li {
    display: grid;
    grid-template-columns: 16px minmax(0, 1fr);
    gap: var(--space-2);
    align-items: start;
    color: var(--text-primary);
    font-size: var(--font-size-sm);
    line-height: 1.5;
  }
  .summary li :global(svg) {
    margin-top: 3px;
    color: var(--text-muted);
  }
  .summary li.external :global(svg) {
    color: var(--accent-amber);
  }
  .summary span {
    overflow-wrap: anywhere;
  }
  .outcome:empty {
    display: none;
  }
  .facts :global(.inspector-details > div) {
    grid-template-columns: 112px minmax(0, 1fr);
  }
</style>
