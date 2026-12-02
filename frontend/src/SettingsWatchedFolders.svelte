<script lang="ts">
  import { onMount } from "svelte";
  import { Button, SettingsSection, Spinner, TextInput } from "@kenn-io/kit-ui";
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
  }
  async function save(remove = false) {
    if (!form) return;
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
          void save();
        }}
      >
        <SettingsField
          label="Name"
          id="watch-name"
          hint={adding
            ? "A reused name updates existing documents at matching relative paths. Choose a new name for independent imports."
            : "The name cannot be changed later."}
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
          ><TextInput
            id="watch-destination"
            bind:value={form.destination}
            required
            block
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
                  }}>×</button
                ></span
              >{/each}
          </div>
          <TagPicker
            value=""
            {session}
            {onauthfailure}
            {tags}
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
          ><label
            ><input type="checkbox" bind:checked={form.default_excludes} /> Exclude partial and conflict
            files</label
          ></SettingsField
        >
        {#if error}<p class="error" role="alert">{error}</p>{/if}
        <div class="actions">
          <Button type="submit" {busy}>Save</Button><Button
            type="button"
            onclick={() => (form = undefined)}>Cancel</Button
          >{#if !adding}<Button type="button" onclick={() => (confirming = true)}
              >Remove folder</Button
            >{/if}
        </div>
        {#if confirming}
          <p>Remove {form.name}? Archived documents stay in Docbank.</p>
          <div class="actions">
            <Button type="button" {busy} onclick={() => void save(true)}>Remove</Button><Button
              type="button"
              onclick={() => (confirming = false)}>Keep folder</Button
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
          ><span>{watch.tags.join(", ")}</span><span
            >{[...watch.exclude, ...watch.exclude_patterns].join(", ")}</span
          >
          {#if saved.pending_names.includes(watch.name)}<span>Changes pending</span>{/if}
          <span>Current watch: {current?.job?.status ?? "Not running"}</span>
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
      {#if saved.restart_required}<p>Restart required</p>
        <Button
          size="sm"
          busy={restarting}
          disabled={restartStarted}
          onclick={() => void onrestart()}>Restart Docbank</Button
        >
        {#if restartStarted}<p role="status">Continuing in a new window</p>{/if}{/if}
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
    width: min(100%, 28rem);
    min-height: 4rem;
    color: var(--text-primary);
    background: var(--bg-primary);
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-sm);
    padding: var(--space-2);
  }
  p {
    margin: 0;
  }
  .error {
    color: var(--accent-red);
  }
</style>
