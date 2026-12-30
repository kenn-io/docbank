<script lang="ts">
  import { onDestroy } from "svelte";
  import { ConfirmDialog } from "@kenn-io/kit-ui";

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
  <ConfirmDialog
    open
    {title}
    message={pending.detail}
    confirmLabel={pending.label}
    cancelLabel={pending.keepLabel}
    onconfirm={() => answer(true)}
    oncancel={() => answer(false)}
  />
{/if}
