<script lang="ts">
  import type { ComponentProps } from "svelte";
  import SimilarDrawer from "./SimilarDrawer.svelte";
  import { provideSettingsNavigation } from "./settingsNavigation.js";

  let {
    openSettings,
    ...rest
  }: { openSettings: (section: string) => void } & ComponentProps<typeof SimilarDrawer> = $props();
  provideSettingsNavigation((section) => openSettings(section));
</script>

<SimilarDrawer {...rest} />
