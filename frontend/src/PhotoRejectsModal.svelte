<script lang="ts">
  import { Button, Modal, SelectDropdown, Spinner, overlayScrollbars } from "@kenn-io/kit-ui";
  import { type Photos } from "./photos.svelte.js";

  let {
    photos,
    onclose,
    onmove,
  }: { photos: Photos; onclose: () => void; onmove: () => Promise<void> } = $props();
  let mixedFrame = $state<HTMLDivElement>();
</script>

<Modal
  title="Trash rejected photos?"
  tone="danger"
  ariaLabel="Trash rejected photos"
  onclose={() => {
    if (!photos.trashing) onclose();
  }}
  closeOnOverlayClick={!photos.trashing}
>
  <SelectDropdown
    title="Rejects scope"
    value={photos.rejectsSelected ? "selected" : "workspace"}
    options={[
      { value: "workspace", label: "Current view" },
      {
        value: "selected",
        label: `Selected photos (${photos.selectedIDs.size})`,
        disabled:
          !photos.selectedIDs.size || photos.selectedIDs.size > photos.rejectsSelectionLimit,
      },
    ]}
    disabled={photos.trashing || photos.rejectsLoading}
    onchange={(value) => void photos.previewRejects(value === "selected")}
  />
  {#if photos.rejectsSelectionLimit && photos.selectedIDs.size > photos.rejectsSelectionLimit}
    <p>Close this dialog and select up to {photos.rejectsSelectionLimit} photos.</p>
  {/if}
  {#if photos.rejectsLoading}
    <p role="status"><Spinner size={14} /> Counting rejects…</p>
  {/if}
  {#if photos.rejects}
    <p>
      {photos.rejects.photos.toLocaleString()}
      {photos.rejects.photos === 1 ? "photo" : "photos"} · {photos.rejects.files.toLocaleString()}
      {photos.rejects.files === 1 ? "file" : "files"} including sidecars
    </p>
    <p>{photos.rejects.unchanged.toLocaleString()} photos stay in Docbank</p>
    {#if photos.rejects.mixed.length}
      <h3>Mixed flags ({photos.rejects.mixed_count.toLocaleString()})</h3>
      <div class="mixed-list-frame" bind:this={mixedFrame}>
        <ul {@attach overlayScrollbars({ axis: "both", host: mixedFrame })}>
          {#each photos.rejects.mixed as pair}
            <li>
              {pair.members
                .map(
                  (member) =>
                    `${member.name}: ${member.flag || "undecided"}${member.in_trash ? " (in Trash)" : ""}`,
                )
                .join(" · ")}
            </li>
          {/each}
        </ul>
      </div>
      {#if photos.rejects.mixed_count > photos.rejects.mixed.length}
        <p>
          And {(photos.rejects.mixed_count - photos.rejects.mixed.length).toLocaleString()} more
          mixed pairs.
        </p>
      {/if}
    {/if}
    {#if photos.rejects.photos > photos.rejects.targets.length}
      <p>
        This moves {photos.rejects.targets.length.toLocaleString()} now. Choose Trash rejected
        photos again for the remaining
        {(photos.rejects.photos - photos.rejects.targets.length).toLocaleString()}.
      </p>
    {/if}
    <p>You can restore these photos from Trash.</p>
  {/if}
  {#if photos.rejectsError}<p role="alert">{photos.rejectsError}</p>{/if}
  {#snippet footer()}
    <Button disabled={photos.trashing} onclick={onclose}>Keep in Docbank</Button>
    {#if !photos.rejects && !photos.rejectsLoading}
      <Button onclick={() => void photos.previewRejects(photos.rejectsSelected)}>
        Preview again
      </Button>
    {/if}
    <Button
      tone="danger"
      disabled={photos.trashing || photos.rejectsLoading || !photos.rejects?.targets.length}
      onclick={() => void onmove()}
    >
      {photos.trashing ? "Moving…" : `Move ${photos.rejects?.targets.length ?? 0} to trash`}
    </Button>
  {/snippet}
</Modal>

<style>
  .mixed-list-frame {
    position: relative;
    min-width: 0;
  }
  ul {
    max-height: 220px;
    overflow: auto;
    padding-left: var(--space-5);
  }
  li {
    margin-bottom: var(--space-2);
    overflow-wrap: anywhere;
  }
</style>
