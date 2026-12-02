<script lang="ts">
  import { setContext, untrack } from "svelte";
  import ArrowUpRightIcon from "@lucide/svelte/icons/arrow-up-right";
  import BackupDrawer from "./BackupDrawer.svelte";
  import StorageDrawer from "./StorageDrawer.svelte";
  import JobsDrawer from "./JobsDrawer.svelte";
  import TabStrip from "./TabStrip.svelte";
  import { drawerNavigation } from "./drawerNavigation.js";
  import { settingsLink } from "./settingsNavigation.js";

  let {
    session,
    initialTab = "storage",
    onclose,
    onauthfailure,
  }: {
    session: string;
    initialTab?: string;
    onclose: () => void;
    onauthfailure: (cause: unknown) => void;
  } = $props();
  let tab = $state(untrack(() => initialTab));
  let switched = false;
  const options = [
    { value: "storage", label: "Disk use" },
    { value: "jobs", label: "Running now" },
    { value: "backups", label: "Backups" },
  ];
  const settingsLinks = [
    { label: "Search by meaning", link: settingsLink("search-by-meaning") },
    { label: "Protected folders", link: settingsLink("protected-folders") },
  ];
  export function sectionLabel() {
    return options.find((option) => option.value === tab)?.label ?? "System";
  }
  setContext(drawerNavigation, {
    tabs,
    get switched() {
      return switched;
    },
  });

  function select(value: string): void {
    switched = true;
    tab = value;
  }
</script>

{#snippet tabs()}
  <div class="navigation">
    <TabStrip tabs={options} value={tab} ariaLabel="System sections" onchange={select} />
    <nav class="settings-links" aria-label="Settings">
      {#each settingsLinks as { label, link } (label)}
        <a {...link}>{label}<ArrowUpRightIcon size="14" aria-hidden="true" /></a>
      {/each}
    </nav>
  </div>
{/snippet}

{#if tab === "backups"}
  <BackupDrawer {session} {onclose} {onauthfailure} />
{:else if tab === "storage"}
  <StorageDrawer {session} {onclose} {onauthfailure} />
{:else}
  <JobsDrawer {session} {onclose} {onauthfailure} />
{/if}

<style>
  .navigation {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-2) var(--space-4);
    min-width: 0;
  }

  .settings-links {
    display: flex;
    gap: var(--space-4);
    font-size: var(--font-size-sm);
  }

  .settings-links a {
    display: inline-flex;
    align-items: center;
    gap: var(--space-1);
    color: var(--text-secondary);
    text-decoration: none;
    white-space: nowrap;
  }

  .settings-links a:hover {
    color: var(--accent-blue);
  }
</style>
