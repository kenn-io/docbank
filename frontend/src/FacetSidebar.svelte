<script lang="ts">
  import { canonicalQuery, parseQuery, type Query, type QueryFilters } from "./query.js";
  import type { SnapshotPage } from "./snapshots.js";
  import { facetFilterFields } from "./facetFilters.js";
  import { roleListLabel } from "./personRoles.js";

  type Facet = SnapshotPage["facets"][number];
  type FacetValue = Facet["values"][number];
  type DisplayFacet = Facet & { selectedOnly?: boolean };

  interface Props {
    facets: SnapshotPage["facets"];
    query: Query;
    disabled?: boolean;
    unit?: string;
    /** Import names by collection ID; an unnamed import falls back to its short ID. */
    collectionNames?: Record<string, string>;
    onchange: (query: Query) => void;
  }

  let {
    facets,
    query,
    disabled = false,
    unit = "documents",
    collectionNames = {},
    onchange,
  }: Props = $props();

  const names: Record<Facet["dimension"], string> = {
    rating: "Rating",
    flag: "Flag",
    label: "Color label",
    camera: "Camera",
    lens: "Lens",
    year: "Year",
    location: "Location",
    set: "Albums",
    collections: "Collections",
    tags: "Tags",
    media_family: "Media family",
    extension: "Extension",
    modified: "Modified",
    size: "Size",
    text_coverage: "Text coverage",
    duplicates: "Duplicates",
    person_role: "People",
  };
  // media_family, size, text_coverage, and duplicates have zero missing and other counts by construction because their fixed value lists cover every row in internal/querystore/query_snapshot_facets.go.
  const summary: Partial<
    Record<Facet["dimension"], { missing: string; other?: (count: number) => string }>
  > = {
    camera: {
      missing: "with no camera",
      other: (n) => `${n} ${n === 1 ? "use" : "uses"} of unlisted camera names`,
    },
    lens: {
      missing: "with no lens",
      other: (n) => `${n} ${n === 1 ? "use" : "uses"} of unlisted lens names`,
    },
    year: {
      missing: "with no capture date",
      other: (n) => `${n} in unlisted ${n === 1 ? "year" : "years"}`,
    },
    location: {
      missing: "with no location",
      other: (n) => `${n} in unlisted ${n === 1 ? "location" : "locations"}`,
    },
    set: {
      missing: "not in an album",
      other: (n) => `${n} ${n === 1 ? "membership" : "memberships"} in unlisted albums`,
    },
    collections: {
      missing: "not in a collection",
      other: (n) => `${n} ${n === 1 ? "membership" : "memberships"} in unlisted collections`,
    },
    tags: {
      missing: "with no tags",
      other: (n) => `${n} ${n === 1 ? "use" : "uses"} of unlisted tags`,
    },
    extension: {
      missing: "with no extension",
      other: (n) => `${n} in unlisted ${n === 1 ? "extension" : "extensions"}`,
    },
    modified: {
      missing: "with no modified date",
      other: (n) => `${n} in unlisted ${n === 1 ? "month" : "months"}`,
    },
    person_role: {
      missing: "with no people",
      other: (n) => `${n} ${n === 1 ? "appearance" : "appearances"} of unlisted people`,
    },
  };
  const arrayFields = {
    camera: facetFilterFields.camera[0],
    lens: facetFilterFields.lens[0],
    location: facetFilterFields.location[0],
    set: facetFilterFields.set[0],
    collections: facetFilterFields.collections[0],
    tags: facetFilterFields.tags[0],
    media_family: facetFilterFields.media_family[0],
    extension: facetFilterFields.extension[0],
    text_coverage: facetFilterFields.text_coverage[0],
  } as const;
  const displayFacets = $derived.by(() => {
    const result: DisplayFacet[] = [...facets];
    const year = /^([0-9]{4})-01-01$/.exec(query.filters.capture_after ?? "")?.[1];
    const selected: [Facet["dimension"], string[]][] = (
      ["camera", "lens", "location", "set"] as const
    ).map((dimension) => [dimension, query.filters[arrayFields[dimension]] ?? []]);
    selected.push(
      ["year", year && query.filters.capture_before === yearBefore(year) ? [year] : []],
      [
        "rating",
        query.filters.rating_min != null && query.filters.rating_min === query.filters.rating_max
          ? [String(query.filters.rating_min)]
          : [],
      ],
      ["flag", query.filters.flags?.map((value) => value || "none") ?? []],
      ["label", query.filters.labels?.map((value) => value || "none") ?? []],
    );
    for (const [dimension, values] of selected) {
      if (!values.length || facets.some((facet) => facet.dimension === dimension)) continue;
      result.push({
        dimension,
        available: true,
        total: 0,
        missing: 0,
        other: 0,
        selectedOnly: true,
        values: values.map((key) => ({ key, label: key, count: 0, selected: true })),
      });
    }
    return result;
  });
  const [modifiedAfter, modifiedBefore] = facetFilterFields.modified;
  const [sizeMin, sizeMax] = facetFilterFields.size;
  const [hasDuplicates] = facetFilterFields.duplicates;
  const [captureAfter, captureBefore] = facetFilterFields.year;
  const [ratingMin, ratingMax] = facetFilterFields.rating;
  const [people] = facetFilterFields.person_role;
  const unavailablePeople = $derived.by(() => {
    const selected = query.filters[people] ?? [];
    const result = new Map<string, FacetValue>();
    const reported = facets.find((item) => item.dimension === "person_role")?.values ?? [];
    for (const entry of selected) {
      const known = reported.find(
        (value) =>
          value.key === entry.person_id || value.selected_person_ids?.includes(entry.person_id),
      );
      const key = known?.key ?? entry.person_id;
      result.set(key, {
        key,
        label: known?.label || "Selected person",
        count: 0,
        selected: true,
        selected_person_ids: [...(result.get(key)?.selected_person_ids ?? []), entry.person_id],
      });
    }
    return [...result.values()];
  });
  const sizeRanges: Record<string, { min?: number; max?: number; label: string }> = {
    lt_1_mib: { max: (1 << 20) - 1, label: "Less than 1 MiB" },
    "1_mib_to_10_mib": { min: 1 << 20, max: (10 << 20) - 1, label: "1 MiB to 10 MiB" },
    "10_mib_to_100_mib": { min: 10 << 20, max: (100 << 20) - 1, label: "10 MiB to 100 MiB" },
    "100_mib_to_1_gib": { min: 100 << 20, max: (1 << 30) - 1, label: "100 MiB to 1 GiB" },
    gte_1_gib: { min: 1 << 30, label: "1 GiB or more" },
  };

  function changed(filters: QueryFilters): Query {
    return parseQuery(canonicalQuery({ ...query, filters }));
  }

  // A People value adds one root entry with the roles it shows, so the result
  // keeps only documents where that person held one of them. Deselecting drops
  // only that person's root entries; other entries keep the roles they name.
  function personQuery(value: FacetValue): Query {
    const current = query.filters[people] ?? [];
    const ids = [value.key, ...(value.selected_person_ids ?? [])];
    const next = current.some((entry) => ids.includes(entry.person_id))
      ? current.filter((entry) => !ids.includes(entry.person_id))
      : [...current, { person_id: value.key, roles: value.roles ?? [] }];
    return changed({ ...query.filters, [people]: next.length ? next : undefined });
  }

  function arrayQuery(dimension: keyof typeof arrayFields, key: string): Query {
    const field = arrayFields[dimension];
    const facet = facets.find((candidate) => candidate.dimension === dimension);
    const current =
      dimension === "camera" || dimension === "lens"
        ? (facet?.values.filter((value) => value.selected).map((value) => value.key) ??
          (query.filters[field] as string[] | undefined) ??
          [])
        : ((query.filters[field] as string[] | undefined) ?? []);
    const values = current.includes(key)
      ? current.filter((value) => value !== key)
      : [...current, key];
    const filters = { ...query.filters, [field]: values.length ? values : undefined };
    if (dimension === "tags" && values.length) filters.no_tags = undefined;
    return changed(filters);
  }

  function monthRange(key: string): { after: string; before: string } | undefined {
    const match = /^(\d{4})-(0[1-9]|1[0-2])$/.exec(key);
    if (!match) return undefined;
    const year = Number(match[1]);
    const month = Number(match[2]) - 1;
    const after = new Date(Date.UTC(year, month, 1)).toISOString().replace(".000Z", "Z");
    const before = new Date(Date.UTC(year, month + 1, 1)).toISOString().replace(".000Z", "Z");
    return { after, before };
  }

  function selected(dimension: Facet["dimension"], value: FacetValue): boolean {
    if (dimension === "modified") {
      const range = monthRange(value.key);
      return Boolean(
        range &&
        query.filters[modifiedAfter] === range.after &&
        query.filters[modifiedBefore] === range.before,
      );
    }
    if (dimension === "size") {
      const range = sizeRanges[value.key];
      return Boolean(
        range && query.filters[sizeMin] === range.min && query.filters[sizeMax] === range.max,
      );
    }
    if (dimension === "duplicates")
      return value.key === "duplicate" && query.filters[hasDuplicates] === true;
    // The root entries decide, so the button always shows what a click undoes.
    if (dimension === "person_role")
      return Boolean(
        query.filters[people]?.some(
          (entry) =>
            entry.person_id === value.key || value.selected_person_ids?.includes(entry.person_id),
        ),
      );
    return value.selected;
  }

  function label(dimension: Facet["dimension"], value: FacetValue): string {
    if (unit === "photos" && dimension === "rating")
      return value.key === "0" ? "Unrated" : `${value.key} ${value.key === "1" ? "star" : "stars"}`;
    if (dimension === "modified") {
      const range = monthRange(value.key);
      if (range)
        return new Intl.DateTimeFormat("en-US", {
          timeZone: "UTC",
          month: "long",
          year: "numeric",
        }).format(new Date(range.after));
    }
    if (dimension === "size" && sizeRanges[value.key]) return sizeRanges[value.key].label;
    if (dimension === "collections")
      return collectionNames[value.key] ?? `Import ${value.key.slice(0, 8)}`;
    if (dimension === "person_role") return value.label || `Person ${value.key.slice(0, 8)}`;
    // These are docbank's own values. Every other name is shown as the user wrote it.
    if (dimension === "media_family" || dimension === "text_coverage")
      return value.label.replaceAll("_", " ");
    return value.label;
  }

  function yearBefore(year: string) {
    return year === "9999" ? undefined : `${String(Number(year) + 1).padStart(4, "0")}-01-01`;
  }

  function apply(dimension: Facet["dimension"], value: FacetValue): void {
    if (dimension === "rating") {
      const rating = Number(value.key);
      const active = selected(dimension, value);
      onchange(
        changed({
          ...query.filters,
          [ratingMin]: active ? undefined : rating,
          [ratingMax]: active ? undefined : rating,
        }),
      );
      return;
    }
    if (dimension === "flag" || dimension === "label") {
      const [field] = facetFilterFields[dimension];
      const key = value.key === "none" ? "" : value.key;
      const current = query.filters[field] ?? [];
      const values = current.includes(key as never)
        ? current.filter((v) => v !== key)
        : [...current, key];
      onchange(changed({ ...query.filters, [field]: values.length ? values : undefined }));
      return;
    }
    if (dimension === "year") {
      const active = selected(dimension, value);
      onchange(
        changed({
          ...query.filters,
          [captureAfter]: active ? undefined : `${value.key}-01-01`,
          [captureBefore]: active ? undefined : yearBefore(value.key),
        }),
      );
      return;
    }
    if (dimension in arrayFields) {
      onchange(arrayQuery(dimension as keyof typeof arrayFields, value.key));
      return;
    }
    if (dimension === "person_role") {
      onchange(personQuery(value));
      return;
    }
    if (dimension === "modified") {
      const range = monthRange(value.key);
      if (!range) return;
      const active = selected(dimension, value);
      onchange(
        changed({
          ...query.filters,
          [modifiedAfter]: active ? undefined : range.after,
          [modifiedBefore]: active ? undefined : range.before,
        }),
      );
      return;
    }
    if (dimension === "size") {
      const range = sizeRanges[value.key];
      if (!range) return;
      const active = selected(dimension, value);
      onchange(
        changed({
          ...query.filters,
          [sizeMin]: active ? undefined : range.min,
          [sizeMax]: active ? undefined : range.max,
        }),
      );
      return;
    }
    if (dimension === "duplicates" && value.key === "duplicate") {
      onchange(
        changed({
          ...query.filters,
          [hasDuplicates]: query.filters[hasDuplicates] ? undefined : true,
        }),
      );
    }
  }

  function actionable(dimension: Facet["dimension"], value: FacetValue): boolean {
    if (dimension in arrayFields || dimension === "person_role") {
      try {
        if (dimension === "person_role") personQuery(value);
        else arrayQuery(dimension as keyof typeof arrayFields, value.key);
        return true;
      } catch {
        return false;
      }
    }
    return (
      dimension === "rating" ||
      dimension === "flag" ||
      dimension === "label" ||
      dimension === "year" ||
      (dimension === "modified" && monthRange(value.key) !== undefined) ||
      (dimension === "size" && sizeRanges[value.key] !== undefined) ||
      (dimension === "duplicates" && value.key === "duplicate")
    );
  }

  // Photos list every value they know, clickable or not. Documents list only
  // what can narrow the results: a value nobody has, or one that can't be
  // clicked, is noise, and a selected value stays so it can be cleared.
  function shown(facet: Facet): FacetValue[] {
    if (unit === "photos") return facet.values;
    return facet.values.filter(
      (value) =>
        actionable(facet.dimension, value) && (value.count > 0 || selected(facet.dimension, value)),
    );
  }

  // A group where no photo has a value only repeats the scope total, so hide it
  // unless a filter on it is active. Documents also hide a group that can't
  // narrow anything: no values, or one value that covers every result.
  function empty(facet: Facet): boolean {
    if (!facet.available) return unit !== "photos" && facet.dimension !== "person_role";
    if (facet.dimension === "tags" && query.filters.no_tags) return false;
    const values = shown(facet);
    if (values.some((value) => selected(facet.dimension, value))) return false;
    if (unit !== "photos") {
      if (values.length === 0) return true;
      if (values.length === 1 && facet.total != null && values[0]!.count >= facet.total)
        return true;
    }
    return facet.dimension in summary && facet.missing === facet.total;
  }

  function toggleMissingTags(): void {
    const enable = !query.filters.no_tags;
    onchange(
      changed({
        ...query.filters,
        no_tags: enable || undefined,
        tag_ids: enable ? undefined : query.filters.tag_ids,
      }),
    );
  }
</script>

{#if unit === "photos" || facets.some((facet) => !empty(facet))}
  <aside class="facets" aria-label={unit === "photos" ? "Photo facets" : "Snapshot facets"}>
    <h2>{unit === "photos" ? "Refine photos" : "Filters"}</h2>
    {#each displayFacets as facet (facet.dimension)}
      {#if !empty(facet)}
        <section role="group" aria-label={`${names[facet.dimension]} facet`}>
          <h3>{names[facet.dimension]}</h3>
          {#if !facet.available}
            <p class="unavailable">Unavailable · {facet.reason?.replaceAll("_", " ")}</p>
            {#if facet.dimension === "person_role" && unavailablePeople.length}
              <div class="values">
                {#each unavailablePeople as value (value.key)}
                  <button
                    type="button"
                    class:selected={true}
                    aria-pressed="true"
                    aria-label={`${label("person_role", value)}, selected`}
                    {disabled}
                    onclick={() => onchange(personQuery(value))}
                  >
                    {label("person_role", value)}
                  </button>
                {/each}
              </div>
            {/if}
          {:else}
            <div class="values">
              {#each shown(facet) as value (value.key)}
                {@const valueLabel = label(facet.dimension, value)}
                {@const roles = value.roles?.length ? roleListLabel(value.roles) : ""}
                {#if actionable(facet.dimension, value)}
                  <button
                    type="button"
                    class:selected={selected(facet.dimension, value)}
                    aria-pressed={selected(facet.dimension, value)}
                    {disabled}
                    aria-label={
                      facet.selectedOnly
                        ? `${valueLabel}, selected`
                        : `${valueLabel}${roles ? `, ${roles}` : ""}, ${value.count} ${unit}${selected(facet.dimension, value) ? ", selected" : ""}`
                    }
                    onclick={() => apply(facet.dimension, value)}
                  >
                    {#if roles}
                      <span class="value-text">
                        <span>{valueLabel}</span><span class="roles">{roles}</span>
                      </span>
                    {:else}
                      <span>{valueLabel}</span>
                    {/if}{#if !facet.selectedOnly}
                      <strong>
                        {value.count}
                      </strong>
                    {/if}
                  </button>
                {:else}
                  <span class="informational">{valueLabel} · {value.count} · informational</span>
                {/if}
              {/each}
            </div>
            {@const wording = summary[facet.dimension]}
            {@const missing =
              wording && (facet.missing ?? 0) > 0 ? `${facet.missing} ${wording.missing}` : ""}
            {@const other = (facet.other ?? 0) > 0 ? wording?.other?.(facet.other!) : ""}
            {#if
              missing ||
              other ||
              (facet.dimension === "tags" &&
                (query.filters.no_tags || query.filters.tag_ids?.length))
            }
              <div class="summary">
                {#if
                  facet.dimension === "tags" &&
                  (missing || query.filters.no_tags || query.filters.tag_ids?.length)
                }
                  <button
                    type="button"
                    class:selected={query.filters.no_tags === true}
                    aria-pressed={query.filters.no_tags === true}
                    {disabled}
                    onclick={toggleMissingTags}
                  >
                    {missing || "No tags"}
                  </button>
                {:else if missing}
                  <span>{missing}</span>
                {/if}
                {#if other}<span>{other}</span>{/if}
              </div>
            {/if}
          {/if}
        </section>
      {/if}
    {/each}
  </aside>
{/if}

<style>
  .facets {
    display: grid;
    align-content: start;
    gap: var(--space-4);
    min-width: 0;
    padding: var(--space-4);
    border-right: 1px solid var(--border-default);
    background: var(--bg-inset);
  }
  h2,
  h3,
  p {
    margin: 0;
  }
  h2 {
    font-size: var(--font-size-md);
  }
  h3 {
    margin-bottom: var(--space-2);
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }
  section {
    min-width: 0;
  }
  .values {
    display: grid;
    grid-template-columns: minmax(0, 1fr);
    gap: var(--space-1);
  }
  button {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-2);
    width: 100%;
    min-height: 30px;
    padding: var(--space-1) var(--space-2);
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    background: var(--bg-surface);
    color: var(--text-secondary);
    text-align: left;
    cursor: pointer;
  }
  button:hover:not(:disabled),
  button.selected {
    border-color: var(--accent-blue);
    color: var(--text-primary);
  }
  button.selected {
    background: color-mix(in srgb, var(--accent-blue) 10%, var(--bg-surface));
  }
  button:focus-visible {
    outline: 2px solid var(--accent-blue);
    outline-offset: 1px;
  }
  button:disabled {
    cursor: not-allowed;
    opacity: var(--opacity-disabled);
  }
  strong {
    font-variant-numeric: tabular-nums;
  }
  .value-text {
    display: grid;
    gap: 2px;
    min-width: 0;
  }
  .value-text > span {
    overflow-wrap: anywhere;
  }
  .roles {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }
  .summary {
    display: flex;
    flex-wrap: wrap;
    gap: var(--space-2);
    margin-top: var(--space-2);
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }
  .summary button {
    width: auto;
    min-height: 24px;
    font-size: inherit;
  }
  .informational,
  .unavailable {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    overflow-wrap: anywhere;
  }
  @media (max-width: 900px) {
    .facets {
      grid-template-columns: repeat(2, minmax(0, 1fr));
      border-right: 0;
      border-bottom: 1px solid var(--border-default);
    }
    .facets > h2 {
      grid-column: 1 / -1;
    }
    .facets > section:only-of-type {
      grid-column: 1 / -1;
    }
  }
  @media (max-width: 640px) {
    .facets {
      grid-template-columns: minmax(0, 1fr);
    }
  }
</style>
