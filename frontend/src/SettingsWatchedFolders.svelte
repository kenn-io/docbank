<script lang="ts" module>
  import { Drafts, draftKey } from "@kenn-io/kit-ui";
  import type { Job, Tag } from "./generated/docbank.js";
  import type { TagChoices } from "./settingsOptions.js";

  function watchState(job: Job): string {
    const state =
      job.status === "running" && !job.busy ? (job.checking ? "checking" : "idle") : job.status;
    return state.charAt(0).toUpperCase() + state.slice(1);
  }

  // The watcher's error can already name the unavailable tag.
  function watchErrors(job: Job): string[] {
    const tagError = job.tag_error && !job.error?.includes(job.tag_error) ? job.tag_error : "";
    return [job.error ?? "", tagError].filter(Boolean);
  }

  function ruleText(rules: string[]): string {
    return rules.filter((rule) => !/[\r\n]/.test(rule)).join("\n");
  }

  const watchDrafts = new Drafts("docbank-watched-folder");

  function editedRules(saved: string[], text: string): string[] {
    if (text === ruleText(saved)) return saved;
    return [...text.split(/\r?\n/).filter(Boolean), ...saved.filter((rule) => /[\r\n]/.test(rule))];
  }
</script>

<script lang="ts">
  import { onMount, untrack } from "svelte";
  import {
    Button,
    Checkbox,
    Chip,
    Notice,
    SettingsSection,
    Spinner,
    TextInput,
  } from "@kenn-io/kit-ui";
  import XIcon from "@lucide/svelte/icons/x";
  import * as api from "./generated/docbank.js";
  import { APIError } from "./api-transport.js";
  import SettingsField from "./SettingsField.svelte";
  import TagLabel from "./TagLabel.svelte";
  import TagPicker from "./TagPicker.svelte";
  import type { DocbankRestart } from "./docbankRestart.svelte.js";
  import RestartDocbank from "./RestartDocbank.svelte";
  import { errorText, isStale, staleWrite } from "./settingsOptions.js";

  let {
    session,
    tags,
    onauthfailure,
    restart,
  }: {
    session: string;
    tags: TagChoices;
    onauthfailure: (cause: unknown) => void;
    restart: DocbankRestart;
  } = $props();
  let saved = $state<api.SavedWatches>();
  // Each running folder's job, keyed "watch:<name>". A folder added since the last restart has none.
  let jobs = $state<Record<string, api.Job>>({});
  let statusError = $state("");
  let form = $state<api.WatchSettings>();
  // The revision the form was opened from, so a later reload cannot hide a conflict.
  let revision = "";
  let adding = $state(false);
  let loading = $state(true);
  let busy = $state(false);
  let tagPending = $state(false);
  let error = $state("");
  let notice = $state("");
  let destinationError = $state("");
  let nameError = $state("");
  let exclusions = $state(ruleText([]));
  let patterns = $state(ruleText([]));
  let watchKey = "";
  // The folder as saved when its text was typed. A different one means someone else changed it.
  let original = "";
  let baseline = $state("");
  // The draft text this form stored or restored. Another window can store its own.
  let written = "";
  let staleDraft = $state(false);
  const typed = () => JSON.stringify({ form, exclusions, patterns });
  const changed = $derived(typed() !== baseline);
  const blank = (): api.WatchSettings => ({
    name: "",
    source: "",
    destination: "/",
    tags: [],
    exclude: [],
    exclude_patterns: [],
    default_excludes: true,
  });
  // Watches store tag names; a name missing from the catalog gets the neutral color.
  const tagFor = (name: string): Tag =>
    tags.items.find((tag) => tag.name === name) ?? {
      id: "",
      name,
      revision: 1,
      assignment_count: 0,
    };
  function failure(cause: unknown) {
    if (cause instanceof APIError && cause.status === 401) onauthfailure(cause);
    error = errorText(cause);
  }
  onMount(() => {
    void load();
  });
  $effect(() => {
    if (restart.notRequired) void load();
  });
  // The picker searches every tag, so the remaining catalog pages load too.
  $effect(() => {
    if (!tags.loading && !tags.error && tags.listed < tags.total)
      untrack(() => void tags.onloadmore());
  });
  async function load() {
    loading = true;
    error = "";
    const status = loadStatus();
    try {
      saved = await api.getSettingsWatches({ session });
      await status;
    } catch (cause) {
      failure(cause);
    } finally {
      loading = false;
    }
  }
  async function loadStatus() {
    statusError = "";
    try {
      const { items } = await api.listJobs({ session });
      jobs = Object.fromEntries(items.map((job) => [job.name, job]));
    } catch (cause) {
      if (cause instanceof APIError && cause.status === 401) onauthfailure(cause);
      jobs = {};
      statusError = errorText(cause);
    }
  }
  function edit(watch: api.WatchSettings, isNew = false) {
    tagPending = false;
    form = { ...watch, tags: [...watch.tags] };
    revision = saved?.revision ?? "";
    adding = isNew;
    exclusions = ruleText(watch.exclude);
    patterns = ruleText(watch.exclude_patterns);
    error = destinationError = nameError = notice = "";
    watchKey = isNew ? "new" : draftKey("watch", watch.name);
    original = JSON.stringify(watch);
    baseline = typed();
    written = "";
    staleDraft = false;
    restore();
  }
  function clearDraft(key: string, own: string) {
    if (watchDrafts.get(key) === own) watchDrafts.discard(key);
  }
  function restore() {
    try {
      const stored = watchDrafts.get(watchKey) ?? "";
      const draft = JSON.parse(stored || "null");
      if (
        draft?.v !== 1 ||
        typeof draft.exclusions !== "string" ||
        typeof draft.patterns !== "string" ||
        !["name", "source", "destination"].every((key) => typeof draft.form?.[key] === "string") ||
        !["tags", "exclude", "exclude_patterns"].every((key) => Array.isArray(draft.form[key])) ||
        typeof draft.form.default_excludes !== "boolean"
      )
        return;
      ({ form, exclusions, patterns } = draft);
      staleDraft = draft.original !== original;
      written = stored;
    } catch {
      // A damaged draft is ignored.
    }
  }
  $effect(() => {
    if (!form) return;
    const value = typed();
    untrack(() => {
      if (value !== baseline) {
        // Text typed over an older version stays marked until it is saved.
        const from = staleDraft ? "" : original;
        written = JSON.stringify({ ...JSON.parse(value), v: 1, original: from });
        watchDrafts.set(watchKey, written);
      } else if (written) {
        clearDraft(watchKey, written);
        written = "";
      }
    });
  });
  function destinationFailure(cause: unknown, destination: string): string {
    if (!(cause instanceof APIError) || cause.status !== 422) return "";
    if (!destination.startsWith("/")) return "Destination must start with /";
    return cause.message.startsWith("watched destination ")
      ? "Destination has an invalid folder name"
      : "";
  }
  // Mirrors validateWatch in internal/config: 1 to 64 bytes of a-z, 0-9, -, _, and ".".
  function nameFailure(cause: unknown, name: string): string {
    if (!(cause instanceof APIError) || !cause.message.includes("[[watch]] name")) return "";
    if (!/^[a-z0-9._-]*$/.test(name))
      return "Use only lowercase letters, numbers, hyphens (-), underscores (_), or periods (.)";
    return name.length > 64 ? "Use 1 to 64 characters" : "";
  }
  async function save(remove = false) {
    if (!form || busy || tagPending) return;
    busy = true;
    error = destinationError = nameError = "";
    const savingKey = watchKey;
    const submitted = written;
    try {
      const value = {
        ...form,
        exclude: editedRules(form.exclude, exclusions),
        exclude_patterns: editedRules(form.exclude_patterns, patterns),
      };
      const match = { "If-Match": `"${revision}"` };
      saved = remove
        ? await api.removeSettingsWatch(value, match, { session })
        : adding
          ? await api.addSettingsWatch(value, {}, { session })
          : await api.updateSettingsWatch(value, match, { session });
      // The form can be reopened, here or in another window, while this save runs.
      clearDraft(savingKey, submitted);
      form = undefined;
    } catch (cause) {
      if (isStale(cause)) {
        form = undefined;
        saved = undefined;
        notice = staleWrite;
        await load();
        return;
      }
      if (!remove && form) {
        nameError = nameFailure(cause, form.name);
        if (!nameError) destinationError = destinationFailure(cause, form.destination);
      }
      if (!nameError && !destinationError) failure(cause);
    } finally {
      busy = false;
    }
  }
</script>

<SettingsSection title="Watched folders">
  <div class="watches">
    {#if loading}
      <p class="progress">
        <span aria-hidden="true"><Spinner size={16} /></span> Loading…
      </p>
    {:else if !saved}
      <p class="error" role="alert">{error}</p>
      <Button size="sm" onclick={() => void load()}>Try again</Button>
    {:else if form}
      <form
        onsubmit={(event) => {
          event.preventDefault();
          void save();
        }}
      >
        <SettingsField
          label="Name"
          id="watch-name"
          hint={
            adding
              ? "Example: my-documents. Use lowercase letters, numbers, hyphens, underscores, or periods. Reusing a name can update documents with matching paths. Use a new name for an unrelated folder."
              : ""
          }
          error={nameError}
        >
          <TextInput
            id="watch-name"
            bind:value={form.name}
            disabled={!adding || busy}
            invalid={!!nameError}
            ariaDescribedby="watch-name-hint watch-name-error"
            oninput={() => (nameError = "")}
            required
          />
        </SettingsField>
        <SettingsField
          label="Source"
          id="watch-source"
          hint={
            adding
              ? ""
              : "Keeping the name preserves document identity when you move the same folder. Add an unrelated folder under a new name."
          }
        >
          <TextInput id="watch-source" bind:value={form.source} disabled={busy} required block />
        </SettingsField>
        <SettingsField label="Destination" id="watch-destination" error={destinationError}>
          <TextInput
            id="watch-destination"
            bind:value={form.destination}
            disabled={busy}
            invalid={!!destinationError}
            required
            block
          />
        </SettingsField>
        <SettingsField label="Tags">
          <div class="tags">
            {#each form.tags as tag}
              <span class="assigned-tag">
                <TagLabel tag={tagFor(tag)} size="sm" /><button
                  type="button"
                  class="remove-tag"
                  disabled={busy}
                  aria-label={"Remove " + tag}
                  onclick={() => {
                    if (form) form.tags = form.tags.filter((name) => name !== tag);
                  }}
                >
                  <XIcon size={12} aria-hidden="true" />
                </button>
              </span>
            {/each}
          </div>
          <div class="tag-add" class:pending={tagPending}>
            <TagPicker
              value=""
              {session}
              {onauthfailure}
              bind:pending={tagPending}
              tags={tags.items}
              disabled={busy || tags.loading || (!!tags.error && tags.items.length === 0)}
              excludedTagIDs={tags.items
                .filter((tag) => form?.tags.includes(tag.name))
                .map((tag) => tag.id)}
              title="Add tag"
              placeholder="Add tag"
              onchange={() => {}}
              onpick={(tag, created) => {
                if (created) tags.oncreated();
                if (form && !form.tags.includes(tag.name)) form.tags = [...form.tags, tag.name];
              }}
            />
            {#if tagPending}
              <p class="progress" role="status">
                <span aria-hidden="true"><Spinner size={14} /></span> Adding tag…
              </p>
            {/if}
          </div>
          {#if tags.error}
            <div class="tags-error">
              <p role="status">Couldn't load tags</p>
              <Button size="sm" type="button" onclick={() => void tags.onload()}>Try again</Button>
            </div>
          {/if}
        </SettingsField>
        <SettingsField label="Literal exclusions" id="watch-exclude" hint="One path per line.">
          <textarea id="watch-exclude" bind:value={exclusions} disabled={busy}></textarea>
        </SettingsField>
        <SettingsField label="Glob exclusions" id="watch-patterns" hint="One pattern per line.">
          <textarea id="watch-patterns" bind:value={patterns} disabled={busy}></textarea>
        </SettingsField>
        <SettingsField label="Built-in exclusions">
          <Checkbox
            bind:checked={form.default_excludes}
            disabled={busy}
            label="Exclude partial and conflict files"
          />
        </SettingsField>
        {#if error}<p class="error" role="alert">{error}</p>{/if}
        {#if staleDraft}
          <Notice
            tone="warning"
            title="Newer version saved"
            message="This edit was typed against an older version. Saving replaces the newer one."
          />
        {/if}
        <div class="actions">
          <Button size="sm" type="submit" tone="info" surface="solid" {busy} disabled={tagPending}>
            Save
          </Button>
          <Button size="sm" type="button" disabled={busy} onclick={() => (form = undefined)}>
            Cancel
          </Button>
          {#if changed}
            <Button
              size="sm"
              type="button"
              disabled={busy}
              onclick={() => {
                watchDrafts.discard(watchKey);
                form = undefined;
              }}
            >
              Discard
            </Button>
          {/if}
        </div>
        {#if !adding}
          <div class="remove">
            <Button
              size="sm"
              type="button"
              tone="danger"
              ariaDescribedby="watch-remove-hint"
              {busy}
              onclick={() => void save(true)}
            >
              Remove folder
            </Button>
            <p class="hint" id="watch-remove-hint">Archived documents stay in Docbank.</p>
          </div>
        {/if}
      </form>
    {:else}
      {#if notice}<p class="secondary" role="status">{notice}</p>{/if}
      {#if saved.items.length === 0}<p>No watched folders</p>{/if}
      {#if statusError}<p class="error" role="alert">{statusError}</p>{/if}
      {#each saved.items as watch (watch.name)}
        {@const job = jobs[`watch:${watch.name}`]}
        <div class="watch">
          <div class="watch-head">
            <span class="watch-title">
              <strong>{watch.name}</strong>
              {#if job}
                <Chip
                  size="xs"
                  uppercase={false}
                  tone={job.status === "failed" ? "danger" : "neutral"}
                >
                  {watchState(job)}
                </Chip>
              {/if}
            </span>
            <Button size="sm" onclick={() => edit(watch)}>Edit</Button>
          </div>
          <span><span>{watch.source}</span> → {watch.destination}</span>{#if job}
            {#each watchErrors(job) as problem}<p class="error">{problem}</p>{/each}
          {/if}{#if watch.tags.length}
            <div class="tags">
              {#each watch.tags as tag}<TagLabel tag={tagFor(tag)} size="sm" />{/each}
            </div>
          {/if}
          {#if watch.exclude.length || watch.exclude_patterns.length}
            <span class="secondary">
              Exclusions: {[...watch.exclude, ...watch.exclude_patterns].join(", ")}
            </span>
          {/if}
        </div>
      {/each}
      <Button size="sm" onclick={() => edit(blank(), true)}>Add folder</Button>
      {#if saved.restart_required}
        <div class="restart">
          <Chip size="xs" uppercase={false} tone="warning">Restart required</Chip>
          <RestartDocbank {restart} size="sm" />
        </div>
      {/if}
    {/if}
  </div>
</SettingsSection>

<style>
  .watches,
  form {
    display: grid;
    gap: var(--space-4);
    justify-items: start;
    width: 100%;
    font-size: var(--font-size-sm);
  }
  form {
    gap: var(--space-5);
  }
  form :global(.field) {
    width: 100%;
  }
  .watch {
    display: grid;
    gap: var(--space-2);
    width: 100%;
    overflow-wrap: anywhere;
    border-bottom: 1px solid var(--border-muted);
    padding-bottom: var(--space-4);
  }
  .watch-head,
  .watch-title {
    display: flex;
    align-items: center;
    gap: var(--space-3);
  }
  .watch-head {
    justify-content: space-between;
  }
  /* Name and the tag search share the width of a Settings select. */
  form :global(.tag-picker),
  form :global(.kit-text-input:not(.kit-text-input--block)) {
    width: 12rem;
    max-width: 100%;
  }
  .tags {
    display: flex;
    flex-wrap: wrap;
    gap: var(--space-2);
  }
  .progress {
    display: flex;
    align-items: center;
    gap: var(--space-2);
    color: var(--text-secondary);
  }
  .progress span {
    display: flex;
  }
  .tag-add {
    display: grid;
    gap: var(--space-2);
  }
  /* The typed name is the tag being created, so it stays readable while locked. */
  .pending :global(.kit-text-input--disabled) {
    opacity: 1;
  }
  .actions,
  .tags-error,
  .remove {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--space-3);
  }
  .remove {
    width: 100%;
    border-top: 1px solid var(--border-muted);
    padding-top: var(--space-5);
  }
  .hint {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    line-height: 1.45;
  }
  textarea {
    box-sizing: border-box;
    width: 100%;
    min-height: 4rem;
    color: var(--text-primary);
    background: var(--bg-surface);
    border: var(--border-width) solid var(--border-control);
    border-radius: var(--radius-md);
    padding: var(--space-2) var(--space-3);
    font: inherit;
  }
  textarea:disabled {
    opacity: var(--opacity-disabled);
  }
  textarea:focus-visible {
    outline: 1px solid var(--accent-blue);
    outline-offset: -1px;
  }
  .tags:empty {
    display: none;
  }
  /* The tag and its remove control share one pill. */
  .assigned-tag {
    display: inline-flex;
    align-items: center;
    gap: var(--space-1);
    min-width: 0;
    padding-right: 3px;
    border: 1px solid var(--border-default);
    border-radius: 999px;
    background: var(--bg-surface);
  }
  .assigned-tag :global(.tag-label__visual) {
    padding-right: 0;
    border: 0;
    background: none;
  }
  .remove-tag {
    display: grid;
    flex: 0 0 auto;
    place-items: center;
    width: 18px;
    height: 18px;
    padding: 0;
    border: 0;
    border-radius: 50%;
    background: none;
    color: var(--text-secondary);
    cursor: pointer;
  }
  .remove-tag:hover {
    background: var(--bg-surface-hover);
    color: var(--text-primary);
  }
  .remove-tag:focus-visible {
    outline: 1px solid var(--accent-blue);
  }
  form :global(.kit-checkbox) {
    min-height: 28px;
  }
  .secondary {
    color: var(--text-secondary);
  }
  .restart {
    display: grid;
    justify-items: start;
    gap: var(--space-4);
    width: 100%;
    border-top: 1px solid var(--border-muted);
    padding-top: var(--space-4);
  }
  /* Chip text sits about 1px above the pill's center; the extra top padding lowers it. */
  .restart :global(.kit-chip) {
    padding-top: var(--space-2);
  }
  p {
    margin: 0;
  }
  .error {
    color: var(--accent-red);
  }
</style>
