<script lang="ts">
  import IconAction from "./IconAction.svelte";
  import PhotoBestShotBadge from "./PhotoBestShotBadge.svelte";
  import { onDestroy, onMount, untrack, tick } from "svelte";
  import { settleReads } from "./photoEvents.js";
  import { restorePhotoReviewFocus } from "./photoReview.js";
  import "./photoReview.css";
  import { patchPhotoRows } from "./photoRows.js";
  import { PhotoAuthoredEditor } from "./photoAuthored.svelte.js";
  import {
    Button,
    Checkbox,
    Modal,
    Notice,
    SelectDropdown,
    Toggle,
    overlayScrollbars,
  } from "@kenn-io/kit-ui";
  import BanIcon from "@lucide/svelte/icons/ban";
  import ChevronLeftIcon from "@lucide/svelte/icons/chevron-left";
  import ChevronRightIcon from "@lucide/svelte/icons/chevron-right";
  import FlagIcon from "@lucide/svelte/icons/flag";
  import FlagOffIcon from "@lucide/svelte/icons/flag-off";
  import InfoIcon from "@lucide/svelte/icons/info";
  import KeyboardIcon from "@lucide/svelte/icons/keyboard";
  import SkipForwardIcon from "@lucide/svelte/icons/skip-forward";
  import XIcon from "@lucide/svelte/icons/x";
  import ZoomInIcon from "@lucide/svelte/icons/zoom-in";
  import { APIError } from "./api-transport.js";
  import type { PhotoCull } from "./photoCullState.svelte.js";
  import type { Photos } from "./photos.svelte.js";
  import type { PhotoPreviewCache } from "./photoPreviewCache.js";
  import type {
    PhotoAuthoredPatch,
    PhotoAuthoredReceipt,
    PhotoAuthoredSnapshot,
    PhotoBrowseRow,
    Tag,
  } from "./generated/docbank.js";
  import { prefetchPreviews } from "./photoPreview.svelte.js";
  import PhotoStage from "./PhotoStage.svelte";
  import PhotoCell from "./PhotoCell.svelte";
  import PhotoCullConfirmation from "./PhotoCullConfirmation.svelte";
  import { fittedPhotoView, toggleActualPhotoView, type PhotoView } from "./photoView.js";
  import PhotoDetails from "./PhotoDetails.svelte";
  import { cullKey, isAppShortcutSuppressed } from "./shortcuts.js";
  let {
    cull,
    photos,
    cache,
    onclose,
    onmetadatachanged,
    onfacephoto,
  }: {
    cull: PhotoCull;
    photos: Photos;
    cache: PhotoPreviewCache;
    onclose: () => void;
    onfacephoto?: (photo: PhotoBrowseRow | undefined) => void;
    onmetadatachanged?: (receipt?: PhotoAuthoredReceipt, tags?: Tag[]) => void;
  } = $props();
  const editor = untrack(
    () =>
      (photos.cullEditor ??= new PhotoAuthoredEditor(
        photos.session,
        photos.onauthfailure,
        photos.authored.undoState,
        photos.hiddenAccess,
      )),
  );
  $effect(() => {
    // A sync import after a cull edit changes values this session holds no receipt for.
    editor.onXMPChanged = async (receipt, tags = []) => {
      if (receipt) await refresh(receipt, tags);
      else {
        onmetadatachanged?.(undefined, tags);
        await Promise.all([photos.refreshAfterChange(), reloadHeldRows()]);
      }
    };
  });
  onMount(() => {
    void cull.checkSettings();
  });
  onDestroy(() => {
    cull.cancel();
    reloadController.abort();
    onfacephoto?.(undefined);
  });
  let container = $state<HTMLDivElement>();
  const focus = () => restorePhotoReviewFocus(() => container);
  onMount(() => {
    void focus();
  });
  let photo = $state<PhotoBrowseRow>();
  const faces = untrack(() => photos.faceEditor);
  $effect(() => {
    const row = !loading && !error && photo?.asset_id === cull.currentID ? photo : undefined;
    untrack(() => onfacephoto?.(row));
  });
  let error = $state("");
  let loading = $state(false);
  let lookupAttempt = $state(0);
  const reloadController = new AbortController();
  let checkingDecision = $state(false);
  let advanceToNextStack = false;
  let confirmation = $state<PhotoCullConfirmation>();
  const busy = $derived(editor.loading || editor.stackLoading || editor.busy || checkingDecision);
  let view = $state<PhotoView>({ ...fittedPhotoView });
  let info = $state(0);
  let help = $state(false);
  let announcement = $state("");
  const checkpoint = $derived(cull.run!.checkpoint);
  const rail = $derived(
    checkpoint.pass.slice(Math.max(0, checkpoint.position - 4), checkpoint.position + 5),
  );
  let neighbors = $state.raw<PhotoBrowseRow[]>([]);
  let railError = $state("");
  let railLoading = $state(false);
  const currentID = $derived(cull.currentID);
  // The current photo and its rail, each once.
  const shownIDs = $derived([...new Set([currentID, ...rail])].filter((id): id is string => !!id));
  const complete = $derived(cull.complete);
  let selectedFrames = $state<string[]>([]);
  let selectionRun: string | undefined;
  let selectionPass: string[] | undefined;
  let selectionGroups: string[][] | undefined;
  let selectionGroupsKey: string | undefined;
  $effect(() => {
    const [run, groups] = [cull.run, cull.run?.groups];
    const key = groups === selectionGroups ? selectionGroupsKey : JSON.stringify(groups);
    const [runID, runPass] = [run?.checkpoint.runID, run?.checkpoint.pass];
    if (runID !== selectionRun || runPass !== selectionPass) selectedFrames = [];
    else if (key !== selectionGroupsKey) {
      // New groups clear only the checks in stacks that changed.
      const stackOf = (list: string[][] | undefined, id: string) =>
        list?.find((group) => group.includes(id))?.join();
      selectedFrames = untrack(() =>
        selectedFrames.filter((id) => stackOf(selectionGroups, id) === stackOf(groups, id)),
      );
    }
    [selectionRun, selectionPass] = [runID, runPass];
    [selectionGroups, selectionGroupsKey] = [groups, key];
  });
  const pass = $derived(checkpoint.pass);
  let lastLookupAttempt = 0;
  let lastPass: string[] | undefined;
  // Foreground, rail, and live reads share one owner per photo: the newest read of a photo
  // wins, and an older answer for it is dropped whichever arrives last.
  const owners = new Map<string, object>();
  function claim(ids: string[]) {
    const read = {};
    for (const id of ids) owners.set(id, read);
    return (id: string) => owners.get(id) === read;
  }
  $effect(() => {
    const id = currentID;
    const changedPass = pass !== lastPass;
    lastPass = pass;
    const reload = lookupAttempt !== lastLookupAttempt;
    lastLookupAttempt = lookupAttempt;
    const controller = new AbortController();
    const held = untrack(() => {
      if (changedPass) {
        neighbors = [];
        return;
      }
      const previous = photo;
      if (previous?.asset_id === id) return;
      if (previous)
        neighbors = [...neighbors.filter((row) => row.asset_id !== previous.asset_id), previous];
      if (reload) return;
      const row = neighbors.find((row) => row.asset_id === id);
      const expected = editor.targets.find(
        (target) => target.asset_id === id && target.content_version_id,
      );
      if (
        row &&
        (!expected?.content_version_id || expected.content_version_id === row.content_version_id)
      )
        return row;
    });
    photo = held;
    error = "";
    loading = !!id && !held;
    view = { ...fittedPhotoView };
    const owns = claim(id && !held ? [id] : []);
    if (id && !held)
      void photos
        .lookup(id, controller.signal)
        .then((row) => {
          if (!controller.signal.aborted && owns(id)) photo = row;
        })
        .catch((cause) => {
          if (controller.signal.aborted || !owns(id)) return;
          error = cause instanceof Error ? cause.message : String(cause);
          if (cause instanceof APIError && cause.status === 404) cull.unavailable(id);
        })
        .finally(() => {
          if (!controller.signal.aborted && owns(id)) loading = false;
        });
    return () => controller.abort();
  });
  $effect(() => {
    const held = untrack(() => neighbors).filter((row) => rail.includes(row.asset_id));
    const loaded = new Set(held.map((row) => row.asset_id));
    const ids = rail.filter((id) => id !== currentID && !loaded.has(id));
    const window = new Set(rail);
    const controller = new AbortController();
    const owns = claim(ids);
    railError = "";
    railLoading = true;
    void (ids.length ? photos.lookupMany(ids, controller.signal) : Promise.resolve([]))
      .then((rows) => {
        if (controller.signal.aborted) return;
        const fresh = rows.filter((row) => owns(row.asset_id));
        neighbors = [
          ...neighbors.filter(
            (row) =>
              window.has(row.asset_id) && !fresh.some((item) => item.asset_id === row.asset_id),
          ),
          ...fresh,
        ];
      })
      .catch((cause) => {
        if (!controller.signal.aborted)
          railError = cause instanceof Error ? cause.message : String(cause);
      })
      .finally(() => {
        if (!controller.signal.aborted) railLoading = false;
      });
    return () => controller.abort();
  });
  $effect(() => {
    if (complete && pass) untrack(() => void cull.checkRemainder());
  });
  // A live change reads the shown photos and the stack groups again and swaps them in place. Nothing
  // here sets `loading`, `busy`, or `stackLoading`, so shortcuts, Undo, navigation, and Exit keep working.
  async function revalidate() {
    cull.flagsChanged();
    await settleReads([
      // New capture times can move frames between stacks, so the groups are read again too.
      cull.regroup(true),
      shownIDs.length ? reread(shownIDs) : undefined,
      cull.complete ? revalidateRemainder() : undefined,
      // Prepared stack revisions are read again, so a decision checks the refreshed rows.
      editor.invalidate(),
    ]);
  }
  async function revalidateRemainder() {
    await passTransition;
    if (!reloadController.signal.aborted && cull.complete) await cull.checkRemainder(true);
  }
  async function reread(ids: string[]) {
    const owns = claim(ids);
    const signal = AbortSignal.any([reloadController.signal, AbortSignal.timeout(60_000)]);
    const rows = new Map((await photos.lookupMany(ids, signal)).map((row) => [row.asset_id, row]));
    if (signal.aborted) return;
    ids = ids.filter(owns);
    neighbors = [
      ...neighbors.filter((row) => !ids.includes(row.asset_id)),
      ...ids.flatMap((item) => rows.get(item) ?? []),
    ];
    const id = currentID;
    if (id && ids.includes(id)) loading = false;
    if (!id || !ids.includes(id) || (photo && photo.asset_id !== id)) return;
    photo = rows.get(id);
    error = photo ? "" : "This photo is no longer in this view.";
    if (!photo) return cull.unavailable(id);
    if (!photos.blocking && !photos.error)
      await faces.load(photo.kind === "photo" ? photo.content_version_id : "", true);
  }
  $effect(() => photos.watch(revalidate));
  $effect(() =>
    prefetchPreviews(
      photos,
      cache,
      neighbors.filter((row) => row.asset_id !== currentID),
    ),
  );
  function canChangeTarget() {
    return !busy && !editor.conflict && editor.canChangeTarget();
  }
  let passTransition: Promise<void> | undefined;
  async function nextPass(followUp = false) {
    if (!canChangeTarget()) return;
    checkingDecision = true;
    const transition = (passTransition = cull.nextPass(followUp, (message) =>
      confirmation!.confirm(message, "Reset pass"),
    ));
    try {
      await transition;
    } finally {
      if (passTransition === transition) passTransition = undefined;
      checkingDecision = false;
    }
  }
  function move(direction: -1 | 1) {
    if (canChangeTarget()) cull.move(direction);
  }
  async function refresh(receipt: PhotoAuthoredReceipt, tags: Tag[]) {
    onmetadatachanged?.(receipt, tags);
    const changes = photos.metadataChanged(receipt);
    if (photos.started && photos.reloadsAfter(changes)) void photos.refreshAfterChange();
    reconcile(receipt.after, receipt.representatives);
    if (
      receipt.after.some((after) => {
        const before = receipt.before.find((before) => before.file_id === after.file_id);
        return before && before.values.flag !== after.values.flag;
      })
    ) {
      cull.flagsChanged();
      if (cull.complete) await cull.checkRemainder();
    }
  }
  // An import with no receipt can change any row Cull holds, so reread the displayed photo and its rail.
  async function reloadHeldRows() {
    const held = [...(photo ? [photo] : []), ...neighbors];
    if (!held.length) return;
    const owns = claim(held.map((row) => row.asset_id));
    try {
      const fresh = new Map(
        (
          await photos.lookupMany(
            held.map((row) => row.asset_id),
            reloadController.signal,
          )
        ).map((row) => [row.asset_id, row]),
      );
      const latest = (row: PhotoBrowseRow) =>
        (owns(row.asset_id) && fresh.get(row.asset_id)) || row;
      const flagged = held.some((row) => latest(row).flag !== row.flag);
      if (photo) photo = latest(photo);
      neighbors = neighbors.map(latest);
      if (!flagged) return;
      cull.flagsChanged();
      if (cull.complete) await cull.checkRemainder();
    } catch (cause) {
      if (!reloadController.signal.aborted)
        railError = cause instanceof Error ? cause.message : String(cause);
    }
  }
  function reconcile(
    targets: PhotoAuthoredSnapshot[],
    representatives: PhotoAuthoredReceipt["representatives"] = [],
  ) {
    const receipt = { after: targets, representatives };
    const before = [photo, ...neighbors];
    if (photo) [photo] = patchPhotoRows([photo], receipt);
    neighbors = patchPhotoRows(neighbors, receipt);
    // The write's result is the newest read of every row it changed.
    claim(
      [photo, ...neighbors]
        .filter((row, index): row is PhotoBrowseRow => !!row && row !== before[index])
        .map((row) => row.asset_id),
    );
  }
  async function decide(patch: PhotoAuthoredPatch, nextStack = false) {
    if (
      !photo ||
      loading ||
      cull.stale ||
      cull.busy ||
      cull.stackLoading ||
      cull.stackError ||
      !canChangeTarget()
    )
      return;
    editor.reset();
    advanceToNextStack = nextStack;
    await applyDecision(photo, patch);
  }
  async function undo() {
    if (cull.stale || cull.busy || !canChangeTarget()) return;
    checkingDecision = true;
    try {
      if (!(await cull.verifyDecision())) return;
    } finally {
      checkingDecision = false;
    }
    await editor.undo(refresh);
  }
  function stageDecision(
    selected: PhotoBrowseRow,
    patch: PhotoAuthoredPatch,
    targets: typeof editor.targets,
  ) {
    const displayed = targets.find((target) => target.file_id === selected.display_file_id);
    if (
      !displayed ||
      displayed.values.flag !== selected.flag ||
      displayed.values.rating !== selected.rating
    )
      return { error: "This photo changed. Reload the photo before deciding." };
    const fields = Object.keys(patch) as (keyof PhotoAuthoredPatch)[];
    if (
      targets.some((target) =>
        fields.some(
          (field) => patch[field] !== undefined && target.values[field] !== displayed.values[field],
        ),
      )
    )
      return { fileID: selected.display_file_id };
  }
  async function respondBestShots(response: "accepted" | "dismissed") {
    const stack = cull.currentStack;
    if (
      !photo ||
      !stack ||
      cull.stackLoading ||
      cull.stackError ||
      loading ||
      cull.busy ||
      cull.stale ||
      busy
    )
      return;
    const success = await editor.decideStack(
      {
        asset_ids: stack,
        burst_gap_seconds: cull.run!.burstGapSeconds!,
        current_id: photo.asset_id,
        decision: "all",
        hidden: photos.hidden,
        responses: editor.bestShots.map((p) => ({ asset_id: p.asset_id, flag: p.flag, response })),
      },
      refresh,
      {
        observed: [photo, ...neighbors].filter((r) => stack.includes(r.asset_id)),
        beforeWrite: () => cull.verifyDecision(),
      },
    );
    if (success) {
      await cull.regroup();
      if (cull.currentStack) await editor.prepareStack(cull.currentStack, photos.hidden, true);
    }
  }
  async function applyDecision(selected: PhotoBrowseRow, patch: PhotoAuthoredPatch, retry = false) {
    checkingDecision = true;
    try {
      if (!(await cull.verifyDecision())) return;
    } finally {
      checkingDecision = false;
    }
    const id = selected.asset_id;
    await editor.edit({ asset_ids: [id] }, retry ? {} : patch, false, refresh, {
      beforeWrite: () => cull.verifyDecision(),
      beforeStage: retry ? undefined : (targets) => stageDecision(selected, patch, targets),
      viewed: retry
        ? undefined
        : {
            content_version_id: selected.content_version_id,
          },
    });
    await tick();
    if (editor.error || editor.dirty || editor.conflict) return;
    reconcile(editor.targets);
    announcement =
      patch.flag !== undefined
        ? `${selected.name}: ${patch.flag || "flag cleared"}`
        : `${selected.name}: ${patch.rating} stars`;
    if (editor.fileID) {
      announcement += " (shown file only)";
      editor.noticeTone = "warning";
      editor.notice = `${selected.name}: changed only the shown file. Its paired file has a different ${patch.flag !== undefined ? "flag" : "rating"}.`;
    }
    if (patch.flag !== undefined && checkpoint.autoAdvance && cull.currentID === id) {
      if (advanceToNextStack) cull.moveStack(1);
      else cull.move(1);
    }
  }
  async function retryDecision() {
    if (!photo || busy || editor.loading) return;
    if (!editor.conflict) {
      await applyDecision(photo, { ...editor.patch }, true);
      return;
    }
    checkingDecision = true;
    const id = photo.asset_id;
    const ids = cull.currentStack ?? [id];
    const owns = claim(ids);
    try {
      const rows = cull.currentStack
        ? await photos.lookupMany(ids, reloadController.signal)
        : [await photos.lookup(id, reloadController.signal)];
      if (reloadController.signal.aborted || !owns(id) || currentID !== id) return;
      const row = rows.find((row) => row.asset_id === id);
      if (!row) throw new APIError("This photo is no longer in this view.", 404, "not_found");
      // A newer read of a stack member keeps its row.
      const owned = ids.filter(owns);
      neighbors = [
        ...neighbors.filter((row) => !owned.includes(row.asset_id)),
        ...rows.filter((row) => owned.includes(row.asset_id)),
      ];
      photo = row;
      view = { ...fittedPhotoView };
      editor.reset();
      if (cull.currentStack) await cull.regroup();
    } catch (cause) {
      if (!reloadController.signal.aborted && owns(id) && currentID === id)
        editor.error = cause instanceof Error ? cause.message : String(cause);
    } finally {
      checkingDecision = false;
    }
  }
  // Hold every member's revisions once a stack is current, so its decision checks what was shown.
  $effect(() => {
    const stack = cull.currentStack;
    if (
      stack &&
      photo &&
      !busy &&
      !cull.stale &&
      !cull.stackLoading &&
      !cull.stackError &&
      !loading &&
      !editor.conflict &&
      editor.needsStack(stack, photos.hidden)
    )
      untrack(() => void prepareStack(stack));
  });
  async function prepareStack(stack: string[], retry = false) {
    checkingDecision = true;
    try {
      if (await cull.verifyDecision()) await editor.prepareStack(stack, photos.hidden, retry);
    } finally {
      checkingDecision = false;
    }
  }
  async function decideStack(decision: "current" | "all" | "selected" | "representative") {
    const stack = cull.currentStack;
    if (
      !photo ||
      !stack ||
      cull.stackLoading ||
      cull.stackError ||
      loading ||
      cull.busy ||
      cull.stale ||
      busy
    )
      return;
    checkingDecision = true;
    try {
      if (!(await cull.verifyDecision())) return;
    } finally {
      checkingDecision = false;
    }
    const id = photo.asset_id;
    const success = await editor.decideStack(
      {
        hidden: photos.hidden,
        asset_ids: stack,
        current_id: id,
        decision,
        selected_ids:
          decision === "selected" ? selectedFrames.filter((id) => stack.includes(id)) : undefined,
        burst_gap_seconds: cull.run!.burstGapSeconds!,
      },
      refresh,
      {
        observed: [
          photo,
          ...neighbors.filter((row) => row.asset_id !== id && stack.includes(row.asset_id)),
        ],
        beforeWrite: () => cull.verifyDecision(),
      },
    );
    if (!success) return;
    announcement =
      decision === "representative"
        ? "Representative chosen"
        : decision === "all"
          ? "Stack kept"
          : decision === "selected"
            ? "Selected frames kept"
            : "Current frame kept";
    await tick();
    if (decision !== "representative" && checkpoint.autoAdvance && cull.currentID === id)
      cull.moveStack(1);
  }
  function close() {
    if (canChangeTarget()) onclose();
  }
  const scopeLabels = {
    unflagged: "Unflagged photos",
    picks: "Picks",
    rejects: "Rejects",
    all: "All photos",
  } as const;
  const burstGapOptions = Array.from({ length: 30 }, (_, index) => ({
    value: String(index + 1),
    label: `${index + 1} s`,
  }));
  let gapError = $state("");
  async function changeBurstGap(gap: number) {
    if (!canChangeTarget() || gap === photos.burstGapSeconds) return;
    gapError = "";
    await photos.setBurstGap(gap);
    gapError = photos.actionError;
    if (!gapError) await cull.checkSettings();
  }
  function keepCurrent() {
    return cull.currentStack ? decideStack("current") : decide({ flag: "pick" }, true);
  }
  function key(event: KeyboardEvent) {
    if (isAppShortcutSuppressed(event, false, container ?? document, ".photo-cull,body")) return;
    const action = cullKey(event);
    if (action === undefined) return;
    event.preventDefault();
    event.stopPropagation();
    if (action === "close") close();
    else if (action === "keep-current") void keepCurrent();
    else if (action === "previous-stack" && canChangeTarget()) cull.moveStack(-1);
    else if (action === "next-stack" && canChangeTarget()) cull.moveStack(1);
    else if (action === "previous-frame" && canChangeTarget()) cull.moveFrame(-1);
    else if (action === "next-frame" && canChangeTarget()) cull.moveFrame(1);
    else if (action === "previous") move(-1);
    else if (action === "next") move(1);
    else if (action === "auto") {
      if (!busy && !cull.busy && !cull.stale) cull.toggleAutoAdvance();
    } else if (action === "scope") void nextPass();
    else if (action === "zoom") view = toggleActualPhotoView(view);
    else if (action === "info") info = (info + 1) % 3;
    else if (action === "help") help = !help;
    else if (action === "pick") void decide({ flag: "pick" });
    else if (action === "reject") void decide({ flag: "reject" });
    else if (action === "unflag") void decide({ flag: "" });
    else if (typeof action === "number") void decide({ rating: action });
  }
</script>

<svelte:window onfocus={() => void cull.checkSettings()} />
<svelte:document onkeydown={(event) => event.target === document.body && key(event)} />

<div class="review-shell">
  <Modal
    ariaLabel="Cull photos"
    closable={false}
    closeOnOverlayClick={false}
    onclose={close}
    width="100vw"
    maxWidth="100vw"
    maxHeight="100svh"
  >
    <!-- svelte-ignore a11y_no_noninteractive_tabindex, a11y_no_static_element_interactions -->
    <div class="photo-review photo-cull" tabindex="-1" bind:this={container} onkeydown={key}>
      <header>
        <IconAction ariaLabel="Exit cull" tip="Exit cull (Esc)" disabled={busy} onclick={close}>
          <XIcon size={18} />
        </IconAction>
        <strong>{photo?.name ?? (cull.complete ? "Pass complete" : "Cull photos")}</strong>
        <span class="position">
          {Math.min(checkpoint.position + 1, checkpoint.pass.length)} of {checkpoint.pass.length}
        </span>
        <Button
          size="sm"
          title={`Showing ${scopeLabels[checkpoint.scope].toLowerCase()}. Next set (S)`}
          disabled={cull.busy || cull.stale || busy}
          onclick={() => void nextPass()}
        >
          {scopeLabels[checkpoint.scope]}
        </Button>
        <Toggle
          label="Auto-advance"
          checked={checkpoint.autoAdvance}
          disabled={cull.stale || cull.busy || busy}
          onchange={() => cull.toggleAutoAdvance()}
        />
        <span class="burst-gap">
          Burst gap<SelectDropdown
            title="Burst gap"
            value={String(photos.burstGapSeconds)}
            options={burstGapOptions}
            disabled={cull.stale || cull.busy || busy || photos.blocking}
            onchange={(value) => void changeBurstGap(Number(value))}
          />
        </span>
        <IconAction
          ariaLabel="Keyboard shortcuts"
          tip="Keyboard shortcuts (?)"
          ariaPressed={help}
          onclick={() => (help = !help)}
        >
          <KeyboardIcon size={16} />
        </IconAction>
      </header>
      {#if cull.run?.groupingIncomplete}
        <p role="status">
          Some camera details are missing or outdated. Stacks can change once they update.
          <Button
            size="sm"
            disabled={busy || cull.busy || cull.stale || cull.stackLoading}
            onclick={() => {
              if (canChangeTarget()) void cull.regroup();
            }}
          >
            Retry grouping
          </Button>
        </p>
      {/if}
      {#if gapError}<p role="alert">{gapError}</p>{/if}
      {#if cull.error || cull.stackError || editor.error || editor.notice}
        <p role="alert">
          {cull.error ||
            cull.stackError ||
            (editor.noticeTone === "warning" && editor.notice) ||
            editor.error ||
            editor.notice}
        </p>
      {/if}
      {#if cull.stackError}
        <Button disabled={cull.stackLoading} onclick={() => void cull.regroup()}>
          Retry stacks
        </Button>
      {/if}
      {#if cull.progress && !cull.complete}<p role="status">{cull.progress}</p>{/if}
      {#if cull.stackLoading}<p role="status">Grouping bursts...</p>{/if}
      {#if editor.stackError && !editor.conflict && cull.currentStack}
        <Button disabled={busy} onclick={() => void prepareStack(cull.currentStack!, true)}>
          Retry
        </Button>
      {/if}
      {#if editor.dirty || editor.conflict}
        <div class="controls">
          <Button disabled={busy} onclick={() => void retryDecision()}>
            {editor.conflict ? "Reload photo" : "Retry edit"}
          </Button>
          <Button
            disabled={busy || editor.loading}
            onclick={() => {
              editor.clearDraft();
              editor.reset();
              if (cull.currentStack) void cull.regroup();
            }}
          >
            Discard edit
          </Button>
        </div>
      {/if}
      {#if help}
        <p class="key-map">
          H / L stack · J / K frame · Return keep current · ← / ↑ previous · → / ↓ next · P pick · X
          reject · U clear flag · 0–5 rating · A auto-advance · S next scope · Z 1:1 · I EXIF · ?
          keys · Esc exit
        </p>
      {/if}
      {#if cull.complete}
        <section class="completion">
          <h2>Pass complete</h2>
          <p>
            {checkpoint.visited.length} viewed · {checkpoint.skipped.length} skipped ·
            {checkpoint.unavailable.length} unavailable
          </p>
          {#if cull.progress}<p role="status">{cull.progress}</p>{/if}
          {#if cull.error}
            <Button
              disabled={cull.busy || cull.stale || busy}
              onclick={() => void cull.checkRemainder()}
            >
              Retry
            </Button>
          {/if}
          {#if cull.remainder}
            <Button disabled={cull.busy || cull.stale || busy} onclick={() => void nextPass(true)}>
              Review unflagged remainder
            </Button>
          {/if}
          <Button
            disabled={busy || (cull.busy && !cull.checkingRemainder) || cull.stale}
            onclick={() => move(-1)}
          >
            Previous
          </Button>
          <Button disabled={busy} onclick={close}>Back to photos</Button>
        </section>
      {:else}
        <div class="body">
          {#if photo}
            <PhotoStage
              proposal={
                cull.currentStack
                  ? editor.bestShots.find((p) => p.asset_id === photo!.asset_id)
                  : undefined
              }
              {faces}
              {photo}
              {photos}
              {cache}
              {view}
              onfocus={focus}
              onreload={(row) => (photo = row)}
              onunavailable={(message) => {
                cull.unavailable(photo!.asset_id);
                photo = undefined;
                error = message;
              }}
              onview={(value) => (view = value)}
              onmove={move}
            />
          {:else}
            <div class="unavailable" role="status">
              {loading ? "Loading photo…" : error}
              {#if !loading && error}
                <Button disabled={busy} onclick={() => lookupAttempt++}>Retry</Button>
              {/if}
            </div>
          {/if}
          {#if info && photo}
            <aside aria-label="Photo facts" {@attach overlayScrollbars({ axis: "both" })}>
              <PhotoDetails
                {photo}
                session={photos.session}
                onauthfailure={photos.onauthfailure}
                compact={info === 1}
              />
            </aside>
          {/if}
        </div>
        <div class="controls">
          {#if cull.currentStack}
            <Button
              size="sm"
              disabled={
                busy ||
                !photo ||
                loading ||
                editor.conflict ||
                cull.stackLoading ||
                !!cull.stackError ||
                editor.stackLoading ||
                cull.stale
              }
              title="Keep current (Return)"
              onclick={() => void decideStack("current")}
            >
              Keep current
            </Button>
            <Button
              size="sm"
              disabled={
                busy ||
                !photo ||
                loading ||
                editor.conflict ||
                cull.stackLoading ||
                !!cull.stackError ||
                editor.stackLoading ||
                cull.stale
              }
              onclick={() => void decideStack("all")}
            >
              Keep all
            </Button>
            <Button
              size="sm"
              disabled={
                busy ||
                !photo ||
                loading ||
                editor.conflict ||
                cull.stackLoading ||
                !!cull.stackError ||
                cull.stale ||
                !selectedFrames.some((id) => cull.currentStack!.includes(id))
              }
              onclick={() => void decideStack("selected")}
            >
              Keep selected
            </Button>
            <Button
              size="sm"
              disabled={
                busy ||
                !photo ||
                loading ||
                editor.conflict ||
                cull.stackLoading ||
                !!cull.stackError ||
                editor.stackLoading ||
                cull.stale ||
                !editor.canChooseStackRepresentative(currentID ?? "")
              }
              onclick={() => void decideStack("representative")}
            >
              Choose representative
            </Button>
            {#if editor.bestShots.length}
              <Button
                size="sm"
                disabled={
                  busy ||
                  !photo ||
                  loading ||
                  editor.conflict ||
                  cull.stackLoading ||
                  !!cull.stackError ||
                  editor.stackLoading ||
                  cull.stale
                }
                onclick={() => void respondBestShots("accepted")}
              >
                Accept all
              </Button>
              <Button
                size="sm"
                disabled={
                  busy ||
                  !photo ||
                  loading ||
                  editor.conflict ||
                  cull.stackLoading ||
                  !!cull.stackError ||
                  editor.stackLoading ||
                  cull.stale
                }
                onclick={() => void respondBestShots("dismissed")}
              >
                Dismiss all
              </Button>
            {/if}
          {/if}
          <IconAction
            ariaLabel="Previous photo"
            tip="Previous photo (←)"
            disabled={checkpoint.position === 0 || busy}
            onclick={() => move(-1)}
          >
            <ChevronLeftIcon size={18} />
          </IconAction>
          <IconAction
            ariaLabel="Next photo"
            tip="Next photo (→)"
            disabled={cull.stale || busy}
            onclick={() => move(1)}
          >
            <ChevronRightIcon size={18} />
          </IconAction>
          <span class="divider" aria-hidden="true"></span>
          <IconAction
            ariaLabel="Pick"
            tip="Pick (P)"
            tone="success"
            disabled={!photo || cull.stale || busy || cull.stackLoading || !!cull.stackError}
            onclick={() => void decide({ flag: "pick" })}
          >
            <FlagIcon size={16} />
          </IconAction>
          <IconAction
            ariaLabel="Reject"
            tip="Reject (X)"
            tone="danger"
            disabled={!photo || cull.stale || busy || cull.stackLoading || !!cull.stackError}
            onclick={() => void decide({ flag: "reject" })}
          >
            <BanIcon size={16} />
          </IconAction>
          <IconAction
            ariaLabel="Clear flag"
            tip="Clear flag (U)"
            disabled={!photo || cull.stale || busy || cull.stackLoading || !!cull.stackError}
            onclick={() => void decide({ flag: "" })}
          >
            <FlagOffIcon size={16} />
          </IconAction>
          <IconAction
            ariaLabel="Skip"
            disabled={cull.stale || busy}
            onclick={() => {
              if (canChangeTarget()) cull.skip();
            }}
          >
            <SkipForwardIcon size={16} />
          </IconAction>
          <span class="status">
            {photo ? `${photo.flag || "Unflagged"} · ${photo.rating} stars` : ""}
          </span>
          <IconAction
            ariaLabel="1:1 preview"
            tip="1:1 preview (Z)"
            ariaPressed={view.actual}
            onclick={() => (view = toggleActualPhotoView(view))}
          >
            <ZoomInIcon size={16} />
          </IconAction>
          <IconAction
            ariaLabel="Photo details"
            tip="Photo details (I)"
            ariaPressed={info > 0}
            onclick={() => (info = (info + 1) % 3)}
          >
            <InfoIcon size={16} />
          </IconAction>
        </div>
        {#if railError}<p role="alert">{railError}</p>{/if}
        <nav class="filmstrip" aria-label="Cull pass" {@attach overlayScrollbars({ axis: "both" })}>
          <fieldset disabled={busy} style="display: contents">
            {#each rail as id, index}
              {@const row =
                id === currentID ? photo : neighbors.find((item) => item.asset_id === id)}
              {#if
                cull.stacks.size &&
                (index === 0 || cull.stacks.get(rail[index - 1]!) !== cull.stacks.get(id))
              }
                <span class="stack-divider" aria-label="Stack boundary"></span>
              {/if}
              <div class:current={id === cull.currentID} class="thumb">
                {#if row && (cull.stacks.get(id)?.length ?? 0) > 1}
                  <div class="frame-select">
                    <Checkbox
                      checked={selectedFrames.includes(id)}
                      ariaLabel={`Select ${row.name}`}
                      onchange={(checked) => {
                        selectedFrames = checked
                          ? [...selectedFrames, id]
                          : selectedFrames.filter((selected) => selected !== id);
                      }}
                    />
                    <PhotoBestShotBadge
                      proposal={editor.bestShots.find((p) => p.asset_id === id)}
                      compact
                    />
                  </div>
                {/if}
                {#if row}
                  <PhotoCell
                    photo={row}
                    selected={id === cull.currentID}
                    compact={true}
                    onclick={() => {
                      if (canChangeTarget()) cull.choose(id);
                    }}
                    {cache}
                    onopen={() => {
                      if (canChangeTarget()) cull.choose(id);
                    }}
                  />
                {:else}
                  <Button
                    size="sm"
                    onclick={() => {
                      if (canChangeTarget()) cull.choose(id);
                    }}
                  >
                    {railLoading ? "Loading…" : railError ? "Retry photo" : "Unavailable"}
                  </Button>
                {/if}
              </div>
            {/each}
          </fieldset>
        </nav>
      {/if}
      {#if editor.receiptID}
        <fieldset
          disabled={cull.stale || cull.busy || busy || editor.dirty}
          style="display: contents"
        >
          <Notice
            tone="success"
            message={editor.undoState.summary}
            actionLabel="Undo"
            onaction={() => void undo()}
          />
        </fieldset>
      {/if}
      <span class="kit-sr-only" aria-live="polite">{announcement}</span>
    </div>
  </Modal>
</div>

<PhotoCullConfirmation bind:this={confirmation} />

<style>
  header,
  .controls {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--space-4) var(--space-6);
    padding: var(--space-4) var(--space-5);
    background: var(--bg-surface);
  }
  header strong {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .position {
    flex: 1;
    color: var(--text-muted);
  }
  .burst-gap {
    display: inline-flex;
    align-items: center;
    gap: var(--space-3);
    color: var(--text-muted);
  }
  .burst-gap :global(.kit-select-dropdown) {
    width: auto;
    min-width: 0;
  }
  .controls {
    justify-content: center;
  }
  .divider {
    align-self: stretch;
    border-left: 1px solid var(--border-default);
  }
  .status {
    min-width: 8rem;
    margin-inline: var(--space-4);
    color: var(--text-muted);
    text-align: center;
  }
  .body {
    display: flex;
    flex: 1;
    min-height: 0;
  }
  aside {
    width: 260px;
    padding: 16px;
    overflow: auto;
  }
  .filmstrip {
    flex-shrink: 0;
    display: flex;
    gap: 8px;
    justify-content: center;
    padding: 12px;
    overflow: auto;
  }
  .stack-divider {
    border-left: 2px solid var(--border-default);
    /* A stack boundary is a straight line, including when the row is rounded. */
    border-start-start-radius: 0;
    border-end-start-radius: 0;
    align-self: stretch;
  }
  .frame-select {
    display: flex;
    gap: var(--space-2);
    position: absolute;
    top: 4px;
    left: 4px;
    z-index: 1;
  }
  .thumb {
    position: relative;
    width: 88px;
    height: 66px;
    flex-shrink: 0;
  }
  .current {
    outline: 2px solid var(--accent-blue);
  }
  .completion,
  .unavailable {
    margin: auto;
    padding: 24px;
  }
  .key-map {
    padding: 12px;
    margin: 0;
  }
  p[role="alert"] {
    padding: 8px;
  }
  @media (max-width: 760px) {
    aside {
      width: 180px;
    }
    .filmstrip {
      justify-content: start;
    }
  }
</style>
