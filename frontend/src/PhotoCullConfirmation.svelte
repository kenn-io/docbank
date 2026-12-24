<script lang="ts">
  import { onDestroy } from "svelte";
  import { Button, Modal } from "@kenn-io/kit-ui";

  let request = $state<{
    message: string | (() => string);
    label: string;
    detail?: string;
    keepLabel: string;
    resolve: (confirmed: boolean) => void;
  }>();
  export function confirm(
    message: string | (() => string),
    label: string,
    detail?: string,
    keepLabel = "Cancel",
  ): Promise<boolean> {
    return new Promise((resolve) => (request = { message, label, detail, keepLabel, resolve }));
  }
  function answer(confirmed: boolean) {
    request?.resolve(confirmed);
    request = undefined;
  }
  export function dismiss(): void {
    answer(false);
  }
  onDestroy(dismiss);
</script>

{#if request}
  {@const pending = request}
  {@const title = typeof pending.message === "function" ? pending.message() : pending.message}
  <Modal {title} ariaLabel={title} onclose={() => answer(false)}>
    {#if pending.detail}<p>{pending.detail}</p>{/if}
    {#snippet footer()}
      <Button onclick={() => answer(false)}>{pending.keepLabel}</Button>
      <Button tone="danger" surface="solid" onclick={() => answer(true)}>{pending.label}</Button>
    {/snippet}
  </Modal>
{/if}

<style>
  /* The dialog body already pads its content. */
  p {
    margin: 0;
  }
</style>
