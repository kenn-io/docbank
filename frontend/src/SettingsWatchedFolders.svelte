<script lang="ts" module>
  import type { Tag } from "./generated/docbank.js";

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

  /** One exclusion list: a rule holding a line break gets its own escaped field. */
  interface RuleText {
    lines: string;
    escaped: string[];
  }
  const escapes: Record<string, string> = { "\\": "\\\\", "\n": "\\n", "\r": "\\r" };
  const unescapes: Record<string, string> = { "\\": "\\", n: "\n", r: "\r" };

  function ruleText(rules: string[]): RuleText {
    const breaks = (rule: string) => /[\r\n]/.test(rule);
    return {
      lines: rules.filter((rule) => !breaks(rule)).join("\n"),
      escaped: rules
        .filter(breaks)
        .map((rule) => rule.replace(/[\\\r\n]/g, (char) => escapes[char]!)),
    };
  }

  /** Returns the saved rules themselves, order included, unless their text changed. */
  function editedRules(saved: string[], text: RuleText): string[] {
    if (JSON.stringify(text) === JSON.stringify(ruleText(saved))) return saved;
    return [
      ...text.lines.split(/\r?\n/),
      ...text.escaped.map((rule) =>
        rule.replace(/\\([\\nr])/g, (_match, char: string) => unescapes[char]!),
      ),
    ].filter(Boolean);
  }
</script>

<script lang="ts">
  import { onMount, untrack } from "svelte";
  import { Button, Checkbox, Chip, SettingsSection, Spinner, TextInput } from "@kenn-io/kit-ui";
  import XIcon from "@lucide/svelte/icons/x";
  import * as api from "./generated/docbank.js";
  import { APIError } from "./api-transport.js";
  import SettingsField from "./SettingsField.svelte";
  import TagLabel from "./TagLabel.svelte";
  import TagPicker from "./TagPicker.svelte";
  import { errorText, isStale, staleWrite } from "./settingsOptions.js";

  let {
    session,
    tags,
    onauthfailure,
    onrestart,
    restarting,
    restartStarted,
    watchRefresh,
  }: {
    session: string;
    tags: TagChoices;
    onauthfailure: (cause: unknown) => void;
    onrestart: () => Promise<void>;
    restarting: boolean;
    restartStarted: boolean;
    watchRefresh: number;
  } = $props();
  let saved = $state<api.SavedWatches>();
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
  let exclusions = $state(ruleText([]));
  let patterns = $state(ruleText([]));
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
    if (watchRefresh) void load();
  });
  // The picker searches every tag, so the remaining catalog pages load too.
  $effect(() => {
    if (!tags.loading && !tags.error && tags.listed < tags.total)
      untrack(() => void tags.onloadmore());
  });
  async function load() {
    loading = true;
    error = "";
    try {
      saved = await api.getSettingsWatches({ session });
    } catch (cause) {
      failure(cause);
    } finally {
      loading = false;
    }
  }
  function edit(watch: api.WatchSettings, isNew = false) {
    tagPending = false;
    form = { ...watch, tags: [...watch.tags] };
    revision = saved?.revision ?? "";
    adding = isNew;
    exclusions = ruleText(watch.exclude);
    patterns = ruleText(watch.exclude_patterns);
    error = destinationError = notice = "";
  }
  function destinationFailure(cause: unknown, destination: string): string {
    if (!(cause instanceof APIError) || cause.status !== 422) return "";
    if (!destination.startsWith("/")) return "Destination must start with /";
    return cause.message.startsWith("watched destination ")
      ? "Destination has an invalid folder name"
      : "";
  }
  async function save(remove = false) {
    if (!form || busy || tagPending) return;
    busy = true;
    error = destinationError = "";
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
      form = undefined;
    } catch (cause) {
      if (isStale(cause)) {
        form = undefined;
        saved = undefined;
        notice = staleWrite;
        await load();
        return;
      }
      if (!remove && form) destinationError = destinationFailure(cause, form.destination);
      if (!destinationError) failure(cause);
    } finally {
      busy = false;
    }
  }
</script>

{#snippet escapedRules(label: string, text: RuleText)}
  {#if text.escaped.length}
    <SettingsField
      {label}
      hint={"\\n is a line break, \\r a carriage return, \\\\ a backslash. Leave blank to remove."}
    >
      {#each text.escaped as _, index}
        <TextInput bind:value={text.escaped[index]} ariaLabel={`${label} ${index + 1}`} block />
      {/each}
    </SettingsField>
  {/if}
{/snippet}

<SettingsSection title="Watched folders">
  <div class="watches">
    {#if loading}<p class="progress">
        <span aria-hidden="true"><Spinner size={16} /></span> Loading…
      </p>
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
            {#each form.tags as tag}<span class="assigned-tag"
                ><TagLabel tag={tagFor(tag)} size="sm" /><button
                  type="button"
                  class="remove-tag"
                  aria-label={"Remove " + tag}
                  onclick={() => {
                    if (form) form.tags = form.tags.filter((name) => name !== tag);
                  }}><XIcon size={12} aria-hidden="true" /></button
                ></span
              >{/each}
          </div>
          <div class="tag-add" class:pending={tagPending}>
            <TagPicker
              value=""
              {session}
              {onauthfailure}
              bind:pending={tagPending}
              tags={tags.items}
              disabled={tags.loading || (!!tags.error && tags.items.length === 0)}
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
            {#if tagPending}<p class="progress" role="status">
                <span aria-hidden="true"><Spinner size={14} /></span> Adding tag…
              </p>{/if}
          </div>
          {#if tags.error}<div class="tags-error">
              <p role="status">Couldn't load tags</p>
              <Button size="sm" type="button" onclick={() => void tags.onload()}>Try again</Button>
            </div>{/if}
        </SettingsField>
        <SettingsField label="Literal exclusions" id="watch-exclude" hint="One path per line."
          ><textarea id="watch-exclude" bind:value={exclusions.lines}></textarea></SettingsField
        >
        {@render escapedRules("Literal exclusions with line breaks", exclusions)}
        <SettingsField label="Glob exclusions" id="watch-patterns" hint="One pattern per line."
          ><textarea id="watch-patterns" bind:value={patterns.lines}></textarea></SettingsField
        >
        {@render escapedRules("Glob exclusions with line breaks", patterns)}
        <SettingsField label="Built-in exclusions"
          ><Checkbox
            bind:checked={form.default_excludes}
            label="Exclude partial and conflict files"
          /></SettingsField
        >
        {#if error}<p class="error" role="alert">{error}</p>{/if}
        <div class="actions">
          <Button size="sm" type="submit" tone="info" surface="solid" {busy} disabled={tagPending}
            >Save</Button
          >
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
      {#if notice}<p class="secondary" role="status">{notice}</p>{/if}
      {#if saved.items.length === 0}<p>No watched folders</p>{/if}
      {#each saved.items as watch (watch.name)}
        <div class="watch">
          <div class="watch-head">
            <strong>{watch.name}</strong>
            <Button size="sm" onclick={() => edit(watch)}>Edit</Button>
          </div>
          <span><span>{watch.source}</span> → {watch.destination}</span>{#if watch.tags.length}<div
              class="tags"
            >
              {#each watch.tags as tag}<TagLabel tag={tagFor(tag)} size="sm" />{/each}
            </div>{/if}
          {#if watch.exclude.length || watch.exclude_patterns.length}
            <span class="secondary"
              >Exclusions: {[...watch.exclude, ...watch.exclude_patterns].join(", ")}</span
            >
          {/if}
        </div>
      {/each}
      <Button size="sm" onclick={() => edit(blank(), true)}>Add folder</Button>
      {#if saved.restart_required}<div class="restart">
          <Chip size="xs" uppercase={false} tone="warning">Restart required</Chip>
          <Button
            size="sm"
            tone="info"
            surface="solid"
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
  .watch-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-3);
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
