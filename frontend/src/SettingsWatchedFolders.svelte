<script lang="ts">
  import { onMount } from "svelte";
  import { Button, SettingsSection, Spinner, TextInput } from "@kenn-io/kit-ui";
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
  let running = $state<api.WatchedInbox[]>([]);
  let tags = $state<api.Tag[]>([]);
  let form = $state<api.WatchSettings>();
  let adding = $state(false);
  let confirming = $state(false);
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
    destinationError = "";
    try {
      const [next, status] = await Promise.all([
        api.getSettingsWatches({ session }),
        api.listWatchedInboxes({ session }),
      ]);
      const catalog: api.Tag[] = [];
      for (let offset = 0; ; offset += 1000) {
        const page = await api.listTags({ limit: 1000, offset }, { session });
        catalog.push(...page.items);
        if (catalog.length >= page.total || page.items.length === 0) break;
      }
      saved = next;
      running = status.items;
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
    confirming = false;
    exclusions = watch.exclude.join("\n");
    patterns = watch.exclude_patterns.join("\n");
    error = "";
    destinationError = "";
  }
  async function save(remove = false) {
    if (!form) return;
    destinationError = "";
    if (!remove && !form.destination.startsWith("/")) {
      destinationError = "Destination must start with /, for example /Inbox.";
      return;
    }
    busy = true;
    error = "";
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
      failure(cause);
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
          if (!confirming) void save();
        }}
      >
        <SettingsField
          label="Name"
          id="watch-name"
          hint={adding
            ? "A reused name updates existing documents at matching relative paths. Choose a new name for independent imports."
            : "The name cannot be changed."}
          ><TextInput
            id="watch-name"
            bind:value={form.name}
            disabled={!adding}
            required
          /></SettingsField
        >
        <SettingsField
          label="Source"
          id="watch-source"
          hint={adding
            ? "A folder on the Docbank computer."
            : "Matching relative paths continue updating existing documents when the source changes."}
          ><TextInput id="watch-source" bind:value={form.source} required block /></SettingsField
        >
        <SettingsField
          label="Destination"
          id="watch-destination"
          hint="Destination and tag changes apply to new imports."
          error={destinationError}
          ><TextInput
            id="watch-destination"
            bind:value={form.destination}
            required
            block
            invalid={!!destinationError}
            oninput={() => (destinationError = "")}
          /></SettingsField
        >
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
        {#if !confirming}<div class="actions">
            <Button size="sm" type="submit" {busy}>Save</Button><Button
              size="sm"
              type="button"
              onclick={() => (form = undefined)}>Cancel</Button
            >{#if !adding}<Button size="sm" type="button" onclick={() => (confirming = true)}
                >Remove folder</Button
              >{/if}
          </div>{/if}
        {#if confirming}
          <p>Remove {form.name}? Archived documents stay in Docbank.</p>
          <div class="actions">
            <Button
              size="sm"
              type="button"
              tone="danger"
              surface="solid"
              {busy}
              onclick={() => void save(true)}>Remove</Button
            ><Button size="sm" type="button" onclick={() => (confirming = false)}
              >Keep folder</Button
            >
          </div>
        {/if}
      </form>
    {:else}
      {#if saved.items.length === 0}<p>No watched folders</p>{/if}
      {#each saved.items as watch (watch.name)}
        {@const current = running.find((item) => item.name === watch.name)}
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
          {#if saved.pending_names.includes(watch.name)}<span class="pending">Changes pending</span
            >{/if}
          <span class="secondary">Current watch: {current?.job?.status ?? "Not running"}</span>
          {#if current?.job?.error}<span class="error"
              >Current watch error: {current.job.error}</span
            >{/if}
          {#if current?.tag_error}<span class="error"
              >Current watch tag error: {current.tag_error}</span
            >{/if}
          <Button size="sm" onclick={() => edit(watch)}>Edit</Button>
        </div>
      {/each}
      <Button size="sm" onclick={() => edit(blank(), true)}>Add folder</Button>
      {#if saved.restart_required}<div class="restart">
          <p>Restart required</p>
          <Button
            size="sm"
            busy={restarting}
            disabled={restartStarted}
            onclick={() => void onrestart()}>Restart Docbank</Button
          >
          {#if restartStarted}<p role="status">Continuing in a new window</p>{/if}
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
    border-bottom: 1px solid var(--border-subtle);
    padding-bottom: var(--space-4);
  }
  .watch :global(button) {
    justify-self: start;
    margin-top: var(--space-2);
  }
  .watch span:empty {
    display: none;
  }
  .actions,
  .tags {
    display: flex;
    flex-wrap: wrap;
    gap: var(--space-2);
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
  .pending {
    justify-self: start;
    padding: var(--space-1) var(--space-2);
    border-radius: var(--radius-sm);
    background: color-mix(in srgb, var(--accent-amber) 15%, transparent);
    color: color-mix(in srgb, var(--accent-amber) 65%, var(--text-primary));
    font-weight: var(--font-weight-medium);
  }
  .secondary {
    color: var(--text-secondary);
  }
  .restart {
    display: grid;
    justify-items: start;
    gap: var(--space-2);
    width: 100%;
    border-top: 1px solid var(--border-subtle);
    padding-top: var(--space-4);
    font-weight: var(--font-weight-medium);
  }
  p {
    margin: 0;
  }
  .error {
    color: var(--accent-red);
  }
</style>
