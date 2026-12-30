<script lang="ts">
  import { Menu, MenuTrigger, MenuContent, MenuItem, Tooltip } from "@kenn-io/kit-ui";
  import DownloadIcon from "@lucide/svelte/icons/download";
  import ChevronDownIcon from "@lucide/svelte/icons/chevron-down";
  let {
    downloadDisabled = false,
    ondownload,
    onbates,
  }: {
    downloadDisabled?: boolean;
    ondownload: () => void;
    onbates: () => void;
  } = $props();
</script>

<Menu align="end">
  <MenuTrigger ariaLabel="Export">
    <DownloadIcon size="14" aria-hidden="true" /><span class="export-label">
      <span class="export-label-text">Export</span>
    </span><ChevronDownIcon size="14" aria-hidden="true" />
  </MenuTrigger>
  <MenuContent ariaLabel="Export">
    <div class="export-options">
      <MenuItem disabled={downloadDisabled} onselect={ondownload}>
        <Tooltip
          class="export-help"
          text="Download documents and their metadata in a ZIP file."
          align="end"
        >
          Download files…
        </Tooltip>
      </MenuItem>
      <MenuItem onselect={onbates}>
        <Tooltip
          class="export-help"
          text="Stamp sequential page numbers on PDFs for a legal production."
          align="end"
        >
          Bates-numbered PDFs…
        </Tooltip>
      </MenuItem>
    </div>
  </MenuContent>
</Menu>

<style>
  /* Matches kit-ui Button's label box so this text sits on the same baseline
   * as the Advanced button beside it. */
  .export-label {
    display: inline-flex;
    align-items: center;
    block-size: 1lh;
  }
  .export-label-text {
    display: block;
    text-box-trim: trim-both;
    text-box-edge: ex alphabetic;
  }
  .export-options {
    display: grid;
  }
  :global(.export-help) {
    pointer-events: none;
  }
</style>
