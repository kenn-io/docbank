<script lang="ts">
  import { Button, overlayScrollbars } from "@kenn-io/kit-ui";
  import type { PhotoFaces } from "./photoFaces.svelte.js";
  import type { PhotoBrowseRow, FaceBox, PhotoFaceReportGrade } from "./generated/docbank.js";
  import { photoFaceCropStyle } from "./photoRotation.js";
  let {
    photo,
    faces,
    fit,
  }: {
    photo: PhotoBrowseRow;
    faces: PhotoFaces;
    fit?: { url: string; content_version_id: string; width: number; height: number };
  } = $props();
  const gradeTones: Record<Exclude<PhotoFaceReportGrade, "">, "success" | "warning" | "danger"> = {
    green: "success",
    yellow: "warning",
    red: "danger",
  };
  const source = $derived(
    fit?.content_version_id === faces.version && faces.version === photo.content_version_id
      ? fit
      : undefined,
  );
  const tiles = $derived([
    ...faces.assertions
      .filter((row) => row.photo_mark && row.action === "assert")
      .map((row) => ({
        id: row.assertion_id,
        label: faces.personLabel(row.person_id),
        box: undefined as FaceBox | undefined,
      })),
    ...faces.ordered.map((face) => ({
      id: face.face_id,
      label: faces.caption(face),
      box: face.box,
    })),
  ]);
  function report(id: string) {
    return photo.quality?.face_reports?.find((r) => r.face_id === id);
  }
  function measurements(r: NonNullable<ReturnType<typeof report>>) {
    return [
      ["Sharpness", r.sharpness],
      ["Light", r.light],
      ["Facing", r.facing],
      ["Prominence", r.prominence],
      ["Eyes", r.eyes_open === null ? null : r.eyes_open ? 1 : 0],
      ["Smile", r.smile === null ? null : r.smile ? 1 : 0],
    ] as const;
  }
  function style(box?: FaceBox) {
    if (!source) return "";
    return photoFaceCropStyle(box, source.width, source.height, photo.rotation, 80);
  }
</script>

{#if tiles.length || faces.error}
  <section aria-label="Face closeups" class="closeups" {@attach overlayScrollbars({ axis: "x" })}>
    {#each tiles as tile (tile.id)}
      {@const r = report(tile.id)}
      <figure>
        <div class="crop">
          {#if source}
            <img src={source.url} alt="" style={style(tile.box)} />
          {:else}
            <span>No preview</span>
          {/if}
        </div>
        <figcaption>
          <div class="head">
            <span class="name" title={tile.label}>{tile.label}</span>
            {#if r?.grade}
              <span class="grade" data-kit-tone={gradeTones[r.grade]}>
                {r.grade}
              </span>
            {/if}
          </div>
          {#if r}
            <dl>
              {#each measurements(r) as [label, value]}
                <div>
                  <dt>{label}</dt>
                  <dd title={value === null ? "Unavailable" : undefined}>
                    {value === null
                      ? "—"
                      : label === "Eyes"
                        ? value
                          ? "Open"
                          : "Closed"
                        : label === "Smile"
                          ? value
                            ? "Yes"
                            : "No"
                          : `${Math.round(value * 100)}%`}
                  </dd>
                </div>
              {/each}
            </dl>
          {/if}
        </figcaption>
      </figure>
    {/each}
    {#if faces.error}
      <span role="alert">{faces.error}</span>
      <Button
        size="sm"
        disabled={faces.loading || faces.busy}
        onclick={() => faces.load(faces.version)}
      >
        Retry
      </Button>
    {/if}
  </section>
{/if}

<style>
  dl {
    display: grid;
    grid-template-columns: repeat(4, max-content);
    column-gap: var(--space-3);
    row-gap: var(--space-1);
    margin: var(--space-2) 0 0;
  }
  dl div {
    display: contents;
  }
  dl div:nth-child(even) dt {
    padding-left: var(--space-5);
  }
  dt,
  dd[title] {
    color: var(--text-muted);
  }
  dd {
    margin: 0;
    text-align: right;
    font-variant-numeric: tabular-nums;
    color: var(--text-primary);
  }
  .head {
    display: flex;
    align-items: baseline;
    gap: var(--space-4);
  }
  .name {
    max-width: 12rem;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    font-weight: var(--font-weight-medium);
    color: var(--text-primary);
  }
  .grade {
    margin-left: auto;
  }
  .grade::before {
    content: "";
    display: inline-block;
    width: var(--space-3);
    height: var(--space-3);
    margin-right: var(--space-2);
    border-radius: 50%;
    background: currentColor;
  }
  .grade[data-kit-tone] {
    color: var(--kit-tone-ink);
  }
  .closeups {
    display: flex;
    gap: var(--space-4);
    padding: var(--space-3);
    overflow-x: auto;
  }
  figure {
    margin: 0;
    display: grid;
    grid-template-columns: 80px auto;
    column-gap: var(--space-4);
    align-items: center;
    flex: 0 0 auto;
    padding: var(--space-3);
    border: 1px solid var(--border-muted);
    border-radius: var(--radius-md);
  }
  .crop {
    position: relative;
    width: 80px;
    height: 80px;
    display: grid;
    place-items: center;
    overflow: hidden;
    background: var(--bg-inset);
    border-radius: var(--radius-sm);
  }
  .crop span {
    color: var(--text-muted);
  }
  img {
    position: absolute;
    max-width: none;
  }
  figcaption,
  span {
    font-size: var(--font-size-xs);
  }
</style>
