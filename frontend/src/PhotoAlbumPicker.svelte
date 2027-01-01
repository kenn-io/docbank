<script lang="ts">
  import { onDestroy } from "svelte";
  import { KbdBadge, Typeahead, matchesWords } from "@kenn-io/kit-ui";
  import type { Photos } from "./photos.svelte.js";
  import { type PhotoAlbums } from "./photoAlbums.svelte.js";
  import type { PhotoAlbum, PhotoAlbumMembersRequest } from "./generated/docbank.js";
  let { photos, albums }: { photos: Photos; albums: PhotoAlbums } = $props();
  let alive = true;
  onDestroy(() => (alive = false));
  let error = $state("");
  let element = $state<HTMLDivElement>();
  const target = $derived(albums.items.find((album) => album.id === albums.targetID));
  // Album names cannot contain NUL, so option keys cannot collide with valid names.
  const choiceKey = (id: string) => `\0${id}`;

  // Keys aren't names, so Typeahead can't see an exact name match itself; hide Create for one.
  let query = $state("");
  // Typeahead also searches keys. Require every word to match the visible name.
  const matchesName = $derived(matchesWords(query));
  const options = $derived(
    albums.items
      .filter((album) => matchesName([album.name]))
      .map((album) => ({ name: choiceKey(album.id), label: album.name })),
  );
  const oversized = $derived(!photos.allResults && photos.selectedIDs.size > 1000);
  const exactName = $derived(albums.items.some((album) => album.name === query.trim()));

  export function focus() {
    if (alive) element?.querySelector<HTMLButtonElement>("button")?.click();
  }
  async function add(album: PhotoAlbum | undefined, scope: PhotoAlbumMembersRequest) {
    error = "";
    // Check the scope captured when the user chose, not the live selection.
    if ((scope.asset_ids?.length ?? 0) > 1000) return false;
    if (!album) {
      error = "This album is no longer available. Choose another album.";
      return false;
    }
    const result = await albums.members(album, scope);
    if (!result && alive) {
      error = albums.error;
      albums.error = "";
    }
    return !!result;
  }
  export async function addToTarget() {
    const result = await add(target, photos.scope());
    if (!result) focus();
    return result;
  }
  async function choose(value: string) {
    error = "";
    if (oversized) return false;
    const scope = photos.scope();
    let album: PhotoAlbum | undefined = albums.items.find(
      (item) => choiceKey(item.id) === value || item.name === value.trim(),
    );
    if (!album) {
      album = await albums.create(value);
      if (!album) {
        if (alive) {
          error = albums.error;
          albums.error = "";
        }
        return false;
      }
    }
    albums.targetID = album.id;
    return add(album, scope);
  }
</script>

<div class="album-picker" bind:this={element}>
  <Typeahead
    {options}
    value={albums.targetID ? choiceKey(albums.targetID) : ""}
    fallbackLabel="Add to album"
    triggerPrefix={target ? "Add to album · " : ""}
    placeholder="Find or create an album"
    title="Add to album"
    disabled={!photos.selectedIDs.size || oversized || albums.busy}
    allowCustom={!exactName && !albums.unconfirmed}
    onquery={(value) => (query = value)}
    customLabel={'Create album "{query}"'}
    placement="top"
    loading={albums.loading || albums.busy}
    onselect={choose}
  />
  {#if oversized}
    <span>
      {photos.projection === "map"
        ? "Select 1,000 photos or fewer to add to an album."
        : `Select all ${photos.total.toLocaleString()} photos to add more than 1,000 at once.`}
    </span>
  {/if}
  {#if error}<span role="alert">{error}</span>{/if}
  {#if target}
    <span class="target-hint"><KbdBadge keys={["B"]} /> adds to {target.name}</span>
  {/if}
</div>

<style>
  .album-picker {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: var(--space-3);
    --typeahead-panel-min-width: 240px;
  }
  .target-hint {
    display: flex;
    gap: 6px;
    align-items: center;
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }
</style>
