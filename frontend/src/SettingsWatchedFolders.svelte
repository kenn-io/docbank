<script lang="ts">
  import { onMount } from "svelte";
  import { Button, Chip, SettingsSection, Spinner, TextInput } from "@kenn-io/kit-ui";
  import XIcon from "@lucide/svelte/icons/x";
  import * as api from "./generated/docbank.js";
  import { APIError } from "./api-transport.js";
  import SettingsField from "./SettingsField.svelte";
  import TagPicker from "./TagPicker.svelte";
  import { errorText } from "./settingsOptions.js";

  let {
    session,
    onauthfailure,
    onrestart,
    restarting,
    restartStarted,
    watchRefresh,
  }: {
    session: string;
    onauthfailure: (cause: unknown) => void;
    onrestart: () => Promise<void>;
    restarting: boolean;
    restartStarted: boolean;
    watchRefresh: number;
  } = $props();
  let saved = $state<api.SavedWatches>();
  let tags = $state<api.Tag[]>([]);
  let form = $state<api.WatchSettings>();
  let adding = $state(false);
  let loading = $state(true);
  let busy = $state(false);
  let error = $state("");
  let destinationError = $state("");
  let exclusions = $state("");
  let patterns = $state("");
  const blank = (): api.WatchSettings => ({
    name: "",
    source: "",
    destination: "/",
    tags: [],
    exclude: [],
    exclude_patterns: [],
    default_excludes: true,
  });
  function failure(cause: unknown) {
    if (cause instanceof APIError && cause.status === 401) onauthfailure(cause);
    error = errorText(cause);
  }
  onMount(() => {
    void load();
  });
  $effect(() => {
    if (watchRefresh) void load();
  });
  async function load() {
    loading = true;
    error = "";
    try {
      const next = await api.getSettingsWatches({ session });
      const catalog: api.Tag[] = [];
      for (let offset = 0; ; offset += 1000) {
        const page = await api.listTags({ limit: 1000, offset }, { session });
        catalog.push(...page.items);
        if (catalog.length >= page.total || page.items.length === 0) break;
      }
      saved = next;
      tags = catalog;
    } catch (cause) {
      failure(cause);
    } finally {
      loading = false;
    }
  }
  function edit(watch: api.WatchSettings, isNew = false) {
    form = { ...watch, tags: [...watch.tags] };
    adding = isNew;
    exclusions = watch.exclude.join("\n");
    patterns = watch.exclude_patterns.join("\n");
    error = destinationError = "";
  }
  function destinationFailure(cause: unknown, destination: string): string {
    if (!(cause instanceof APIError) || cause.status !== 422) return "";
    if (!destination.startsWith("/")) return "Destination must start with /";
    return cause.message.startsWith("watched destination ")
      ? "Destination has an invalid folder name"
      : "";
  }
  async function save(remove = false) {
    if (!form) return;
    busy = true;
    error = destinationError = "";
    try {
      const value = {
        ...form,
        exclude: exclusions.split(/\r?\n/).filter(Boolean),
        exclude_patterns: patterns.split(/\r?\n/).filter(Boolean),
      };
      saved = remove
        ? await api.removeSettingsWatch(value, { session })
        : adding
          ? await api.addSettingsWatch(value, { session })
          : await api.updateSettingsWatch(value, { session });
      form = undefined;
    } catch (cause) {
      if (!remove && form) destinationError = destinationFailure(cause, form.destination);
      if (!destinationError) failure(cause);
    } finally {
      busy = false;
    }
  }
</script>

<SettingsSection title="Watched folders">
  <div class="watches">
    {#if loading}<p><Spinner size={16} /> Loading…</p>
    {:else if !saved}<p class="error" role="alert">{error}</p>
      <Button size="sm" onclick={() => void load()}>Try again</Button>
    {:else if form}
      <form
        onsubmit={(event) => {
          event.preventDefault();
          void save();
        }}
      >
        <SettingsField label="Name" id="watch-name">
          <TextInput id="watch-name" bind:value={form.name} disabled={!adding} required />
        </SettingsField>
        <SettingsField label="Source" id="watch-source">
          <TextInput id="watch-source" bind:value={form.source} required block />
        </SettingsField>
        <SettingsField label="Destination" id="watch-destination" error={destinationError}>
          <TextInput
            id="watch-destination"
            bind:value={form.destination}
            invalid={!!destinationError}
            required
            block
          />
        </SettingsField>
        <SettingsField label="Tags">
          <div class="tags">
            {#each form.tags as tag}<span
                >{tag}
                <button
                  type="button"
                  aria-label={"Remove " + tag}
                  onclick={() => {
                    if (form) form.tags = form.tags.filter((name) => name !== tag);
                  }}><XIcon size={14} aria-hidden="true" /></button
                ></span
              >{/each}
          </div>
          <TagPicker
            value=""
            {session}
            {onauthfailure}
            {tags}
            excludedTagIDs={tags
              .filter((tag) => form?.tags.includes(tag.name))
              .map((tag) => tag.id)}
            title="Add tag"
            placeholder="Add tag"
            onchange={() => {}}
            onpick={(tag, created) => {
              if (created) tags = [...tags, tag];
              if (form && !form.tags.includes(tag.name)) form.tags = [...form.tags, tag.name];
            }}
          />
        </SettingsField>
        <SettingsField label="Literal exclusions" id="watch-exclude" hint="One path per line."
          ><textarea id="watch-exclude" bind:value={exclusions}></textarea></SettingsField
        >
        <SettingsField label="Glob exclusions" id="watch-patterns" hint="One pattern per line."
          ><textarea id="watch-patterns" bind:value={patterns}></textarea></SettingsField
        >
        <SettingsField label="Built-in exclusions"
          ><label class="checkbox"
            ><input type="checkbox" bind:checked={form.default_excludes} /> Exclude partial and conflict
            files</label
          ></SettingsField
        >
        {#if error}<p class="error" role="alert">{error}</p>{/if}
        <div class="actions">
          <Button size="sm" type="submit" tone="info" surface="solid" {busy}>Save</Button>
          <Button size="sm" type="button" onclick={() => (form = undefined)}>Cancel</Button>
        </div>
        {#if !adding}<div class="remove">
            <Button
              size="sm"
              type="button"
              tone="danger"
              ariaDescribedby="watch-remove-hint"
              {busy}
              onclick={() => void save(true)}>Remove folder</Button
            >
            <p class="hint" id="watch-remove-hint">Archived documents stay in Docbank.</p>
          </div>{/if}
      </form>
    {:else}
      {#if saved.items.length === 0}<p>No watched folders</p>{/if}
      {#each saved.items as watch (watch.name)}
        <div class="watch">
          <strong>{watch.name}</strong><span><span>{watch.source}</span> → {watch.destination}</span
          >{#if watch.tags.length}<div class="tags">
              {#each watch.tags as tag}<span class="tag">{tag}</span>{/each}
            </div>{/if}
          {#if watch.exclude.length || watch.exclude_patterns.length}
            <span class="secondary"
              >Exclusions: {[...watch.exclude, ...watch.exclude_patterns].join(", ")}</span
            >
          {/if}
          <Button size="sm" onclick={() => edit(watch)}>Edit</Button>
        </div>
      {/each}
      <Button size="sm" onclick={() => edit(blank(), true)}>Add folder</Button>
      {#if saved.restart_required}<div class="restart">
          <Chip size="xs" uppercase={false} tone="warning">Restart required</Chip>
          <Button
            tone="info"
            surface="soft"
            busy={restarting}
            busyLabel="Restarting"
            disabled={restartStarted}
            onclick={() => void onrestart()}>Restart Docbank</Button
          >
          {#if restartStarted}<p class="secondary" role="status">Continuing in a new window</p>{/if}
        </div>{/if}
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
  .watch :global(button) {
    justify-self: start;
    margin-top: var(--space-2);
  }
  .watch span:empty {
    display: none;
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
  .actions,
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
  textarea:focus-visible {
    outline: 1px solid var(--accent-blue);
    outline-offset: -1px;
  }
  .tags:empty {
    display: none;
  }
  .tags span,
  .tag {
    display: inline-flex;
    align-items: center;
    gap: var(--space-1);
    padding: var(--space-1) var(--space-2);
    background: var(--bg-surface-hover);
    border-radius: var(--radius-sm);
  }
  .tags button {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    padding: var(--space-1);
    color: var(--text-secondary);
    background: transparent;
    border: 0;
    border-radius: var(--radius-sm);
    cursor: pointer;
  }
  .tags button:hover {
    color: var(--text-primary);
    background: var(--bg-surface);
  }
  .checkbox {
    display: inline-flex;
    align-items: center;
    gap: var(--space-2);
    min-height: 28px;
  }
  .checkbox input {
    margin: 0;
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
  p {
    margin: 0;
  }
  .error {
    color: var(--accent-red);
  }
</style>
