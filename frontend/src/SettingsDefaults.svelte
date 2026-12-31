<script lang="ts">
  import { onMount, type Snippet } from "svelte";
  import {
    Button,
    Chip,
    SegmentedControl,
    SelectDropdown,
    SettingsSection,
    Spinner,
    TextInput,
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
    restart,
  }: {
    section: "date-search" | "photos";
    session: string;
    onauthfailure: (cause: unknown) => void;
    /** Settings' shared Restart Docbank button and its messages. */
    restart: Snippet;
  } = $props();

  let loaded = $state(false);
  // Each part loads and retries alone, so one failed request hides only its own controls.
  let loadErrors = $state<Record<"zone" | "photos" | "map", string>>({
    zone: "",
    photos: "",
    map: "",
  });
  let saving = $state(false);
  let error = $state("");
  let errorAt = $state("");
  let notice = $state("");
  let zone = $state("");
  let photos = $state<generated.PhotoSettings | null>(null);
  let map = $state<generated.WindowSettings>();
  let mapProvider = $state("off");
  let mapKey = $state("");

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
  const mapOptions = $derived(
    withCurrent(
      [
        { value: "off", label: "Off" },
        { value: "geoapify", label: "Geoapify" },
        { value: "usgs", label: "USGS (US only)" },
      ],
      map?.map_provider || "off",
      "Custom (config.toml)",
    ),
  );
  const replacesCustomMap = $derived(map?.map_provider === "custom" && mapProvider !== "custom");
  const canSaveMap = $derived(
    !!map &&
      !saving &&
      (mapProvider === "geoapify" ? mapKey.trim() !== "" : mapProvider !== map.map_provider),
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
    loaded = false;
    await (section === "date-search"
      ? attempt("zone", loadZone)
      : Promise.all([attempt("photos", loadPhotos), attempt("map", loadMap)]));
    loaded = true;
  }

  async function attempt(part: keyof typeof loadErrors, read: () => Promise<void>): Promise<void> {
    loadErrors[part] = "";
    try {
      await read();
    } catch (cause) {
      loadErrors[part] = failure(cause);
    }
  }

  async function loadZone(): Promise<void> {
    zone = (await generated.getSettings({ session })).date_search_timezone;
  }

  async function loadPhotos(): Promise<void> {
    photos = await generated.getPhotoSettings({ session });
  }

  async function loadMap(): Promise<void> {
    map = await generated.getSettings({ session });
    mapProvider = map.map_provider || "off";
    mapKey = "";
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

  function saveMap(): Promise<void> {
    if (!canSaveMap) return Promise.resolve();
    return save(async () => {
      map = await generated.setSettings(
        mapProvider === "geoapify"
          ? { map_provider: mapProvider, map_key: mapKey.trim() }
          : { map_provider: mapProvider },
        { session },
      );
      mapProvider = map.map_provider || "off";
      mapKey = "";
    }, "map");
  }
</script>

{#snippet retry(part: keyof typeof loadErrors, read: () => Promise<void>)}
  <div class="state">
    <p class="error" role="alert">{loadErrors[part]}</p>
    <Button size="sm" onclick={() => void attempt(part, read)}>Try again</Button>
  </div>
{/snippet}

<SettingsSection title={section === "date-search" ? "Date search" : "Photos"}>
  {#if !loaded}
    <div class="state loading"><Spinner size={16} /> Loading…</div>
  {:else if section === "date-search" && loadErrors.zone}
    {@render retry("zone", loadZone)}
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
            })
          }
        />
      </div>
    </SettingsField>
  {:else}
    {#if loadErrors.photos}
      {@render retry("photos", loadPhotos)}
    {:else if photos}
      <SettingsField
        label="Display"
        hint="Automatic shows the RAW file, unless it's in the trash or Docbank can preview only the processed image."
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
            )
          }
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
            void savePhotos({ hidden_unlock_lifetime_seconds: Number(value) }, "unlock")
          }
        />
      </SettingsField>
    {/if}
    {#if loadErrors.map}
      {@render retry("map", loadMap)}
    {:else if map && !map.map_provider}
      <SettingsField label="Maps">
        <p class="error unreadable" role="alert">
          Docbank couldn't read config.toml. Fix the file, then reopen Settings.
        </p>
      </SettingsField>
    {:else if map}
      <SettingsField
        label="Maps"
        hint={
          replacesCustomMap
            ? "Saving replaces the custom map address in config.toml."
            : mapProvider === "off"
              ? undefined
              : "The map provider receives Docbank's IP address and viewed map areas."
        }
        error={errorAt === "map" ? error : ""}
      >
        <div class="row">
          <SelectDropdown
            title="Maps"
            value={mapProvider}
            options={mapOptions}
            disabled={saving}
            onchange={(value) => {
              mapProvider = value;
              if (errorAt === "map") error = "";
            }}
          />
          {#if mapProvider !== "geoapify" && mapProvider !== map.map_provider}
            <Button
              size="sm"
              busy={saving}
              busyLabel="Saving"
              disabled={!canSaveMap}
              onclick={() => void saveMap()}
            >
              Save
            </Button>
          {/if}
        </div>
        {#if mapProvider === "geoapify"}
          <div class="key-field">
            <label class="key-label" for="map-key">API key</label>
            <form
              class="row key-row"
              onsubmit={(event) => {
                event.preventDefault();
                void saveMap();
              }}
            >
              <TextInput
                id="map-key"
                type="password"
                autocomplete="off"
                bind:value={mapKey}
                placeholder={map.map_provider === "geoapify" ? "Saved; type to replace" : ""}
                disabled={saving}
              />
              <Button
                size="sm"
                type="submit"
                busy={saving}
                busyLabel="Saving"
                disabled={!canSaveMap}
              >
                Save
              </Button>
            </form>
          </div>
          <p class="key-note">
            {#if map.map_provider === "geoapify"}
              <span>Key saved</span><span aria-hidden="true">·</span>
            {/if}
            <a
              class="link"
              href="https://myprojects.geoapify.com/"
              target="_blank"
              rel="noreferrer"
            >
              Get a key
            </a>
          </p>
        {/if}
      </SettingsField>
      {#if map.map_restart_required}
        <div class="restart">
          <Chip size="xs" uppercase={false} tone="warning">Restart required</Chip>
          {@render restart()}
        </div>
      {/if}
    {/if}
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

  /* Save and the key field match the Maps select in width and height. */
  .row {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--space-3);
    --kit-control-height: 28px;
  }

  form.key-row :global(.kit-text-input) {
    width: 12rem;
    max-width: 100%;
  }

  .row :global(.kit-button) {
    height: var(--kit-control-height);
    min-height: 0;
    padding-block: 0;
  }

  /* The label sits closer to its field than to the Maps select above. */
  .key-field {
    display: grid;
    gap: var(--space-1);
    margin-top: var(--space-4);
  }

  /* The key's label stays visible once the field is filled. */
  .key-label {
    line-height: 1.2;
    color: var(--text-secondary);
    font-size: var(--font-size-xs);
    font-weight: var(--font-weight-medium);
  }

  .key-note {
    display: flex;
    flex-wrap: wrap;
    gap: var(--space-3);
    margin: 0;
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    line-height: 1.45;
  }

  .link {
    color: var(--accent-blue);
    font-weight: var(--font-weight-medium);
    text-underline-offset: 0.2em;
  }

  .restart {
    display: grid;
    justify-items: start;
    gap: var(--space-4);
    width: 100%;
    border-top: 1px solid var(--border-muted);
    padding-top: var(--space-4);
    font-size: var(--font-size-sm);
  }

  /* Chip text sits about 1px above the pill's center; the extra top padding lowers it. */
  .restart :global(.kit-chip) {
    padding-top: var(--space-2);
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

  /* Matches the field label's top padding so the two share a baseline. */
  .unreadable {
    padding-top: var(--space-2);
  }

  /* Labels stack above fields on phones and drop their top padding. */
  @media (max-width: 760px) {
    .unreadable {
      padding-top: 0;
    }
  }

  .notice {
    color: var(--text-secondary);
  }
</style>
