<script lang="ts">
  import { onMount } from "svelte";
  import {
    Button,
    SegmentedControl,
    SelectDropdown,
    SettingsSection,
    Spinner,
    Typeahead,
  } from "@kenn-io/kit-ui";
  import * as generated from "./generated/docbank.js";
  import { APIError } from "./api-transport.js";
  import SettingsField from "./SettingsField.svelte";
  import { errorText, formatSeconds, isStale, staleWrite, withCurrent } from "./settingsOptions.js";

  let {
    section,
    session,
    onauthfailure,
  }: {
    section: "date-search" | "photos";
    session: string;
    onauthfailure: (cause: unknown) => void;
  } = $props();

  let loaded = $state(false);
  let loadError = $state("");
  let saving = $state(false);
  let error = $state("");
  let errorAt = $state("");
  let notice = $state("");
  let zone = $state("");
  let photos = $state<generated.PhotoSettings | null>(null);

  // An empty zone and "UTC" both mean UTC, saved as empty. The browser's own
  // zone follows UTC, and a zone set elsewhere that Intl doesn't list stays.
  const browserZone = Intl.DateTimeFormat().resolvedOptions().timeZone;
  const allZones = [...new Set(["UTC", browserZone, ...Intl.supportedValuesOf("timeZone")])].map(
    (name) => ({ name, label: name.replaceAll("_", " ") }),
  );
  const zoneValue = $derived(zone || "UTC");
  const zoneOptions = $derived(
    allZones.some((option) => option.name === zoneValue)
      ? allZones
      : [...allZones, { name: zoneValue, label: zoneValue }],
  );
  const unlockOptions = $derived(
    withCurrent(
      [60, 300, 900, 1800, 3600].map((seconds) => ({
        value: String(seconds),
        label: formatSeconds(seconds),
      })),
      String(photos?.hidden_unlock_lifetime_seconds ?? 300),
      formatSeconds(photos?.hidden_unlock_lifetime_seconds ?? 300),
    ),
  );
  const displayOptions = [
    { value: "", label: "Automatic" },
    { value: "raw", label: "RAW" },
    { value: "image", label: "Processed image" },
  ];

  onMount(() => void load());

  function failure(cause: unknown): string {
    if (cause instanceof APIError && cause.status === 401) onauthfailure(cause);
    return errorText(cause);
  }

  async function load(): Promise<void> {
    loadError = "";
    loaded = false;
    try {
      if (section === "date-search")
        zone = (await generated.getSettings({ session })).date_search_timezone;
      else photos = await generated.getPhotoSettings({ session });
      loaded = true;
    } catch (cause) {
      loadError = failure(cause);
    }
  }

  async function save(write: () => Promise<void>, field = ""): Promise<void> {
    saving = true;
    error = "";
    errorAt = field;
    notice = "";
    try {
      await write();
    } catch (cause) {
      if (isStale(cause)) {
        notice = staleWrite;
        await load();
      } else error = failure(cause);
    } finally {
      saving = false;
    }
  }

  function savePhotos(change: generated.SetPhotoSettingsRequest, field: string): Promise<void> {
    return save(async () => {
      photos = await generated.setPhotoSettings(
        change,
        { "If-Match": `"${photos!.revision}"` },
        { session },
      );
    }, field);
  }
</script>

<SettingsSection title={section === "date-search" ? "Date search" : "Photos"}>
  {#if loadError}
    <div class="state">
      <p class="error" role="alert">{loadError}</p>
      <Button size="sm" onclick={() => void load()}>Try again</Button>
    </div>
  {:else if !loaded}
    <div class="state loading"><Spinner size={16} /> Loading…</div>
  {:else if section === "date-search"}
    <SettingsField label="Time zone" hint="Used when a search has no time zone." {error}>
      <div class="zone">
        <Typeahead
          title="Time zone"
          placeholder="Time zone"
          fallbackLabel="UTC"
          highlightFirstOption
          value={zoneValue}
          options={zoneOptions}
          disabled={saving}
          onselect={(value) =>
            void save(async () => {
              const saved = await generated.setSettings(
                { date_search_timezone: value === "UTC" ? "" : value },
                { session },
              );
              zone = saved.date_search_timezone;
            })}
        />
      </div>
    </SettingsField>
  {:else if photos}
    <SettingsField
      label="Display"
      hint="Automatic shows the RAW file when there is one, else the processed image."
      error={errorAt === "display" ? error : ""}
    >
      <SegmentedControl
        ariaLabel="Display"
        value={photos.preference ?? ""}
        options={displayOptions}
        disabled={saving}
        onchange={(value) =>
          void savePhotos(
            value
              ? { preference: value as generated.SetPhotoSettingsRequestPreference }
              : { reset_preference: true },
            "display",
          )}
      />
    </SettingsField>
    <SettingsField
      label="Hidden photos stay unlocked for"
      hint="Applies from the next unlock"
      error={errorAt === "unlock" ? error : ""}
    >
      <SelectDropdown
        title="Hidden photos stay unlocked for"
        value={String(photos.hidden_unlock_lifetime_seconds ?? 300)}
        options={unlockOptions}
        disabled={saving}
        onchange={(value) =>
          void savePhotos({ hidden_unlock_lifetime_seconds: Number(value) }, "unlock")}
      />
    </SettingsField>
  {/if}
  {#if notice}<p class="notice" role="status">{notice}</p>{/if}
</SettingsSection>

<style>
  .state {
    display: grid;
    justify-items: start;
    gap: var(--space-4);
    font-size: var(--font-size-sm);
  }

  .loading {
    display: flex;
    align-items: center;
    gap: var(--space-3);
    color: var(--text-secondary);
  }

  .zone {
    --typeahead-min-width: 18rem;
    --typeahead-max-width: 24rem;
    --typeahead-control-height: 28px;
    width: 100%;
  }

  .error,
  .notice {
    margin: 0;
    font-size: var(--font-size-sm);
  }

  .error {
    color: var(--accent-red);
  }

  .notice {
    color: var(--text-secondary);
  }
</style>
