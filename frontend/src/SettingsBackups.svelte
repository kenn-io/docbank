<script lang="ts">
  import { onMount } from "svelte";
  import {
    Button,
    NumberInput,
    SelectDropdown,
    SettingsSection,
    Spinner,
    TextInput,
  } from "@kenn-io/kit-ui";
  import * as generated from "./generated/docbank.js";
  import { createBackupSnapshot } from "./generated/docbank.js";
  import { APIError } from "./api-transport.js";
  import { formatDate } from "./format.js";
  import SettingsField from "./SettingsField.svelte";
  import { errorText, formatSeconds, isStale, staleWrite, withCurrent } from "./settingsOptions.js";

  let { session, onauthfailure }: { session: string; onauthfailure: (cause: unknown) => void } =
    $props();

  let loadError = $state("");
  let folder = $state<string | null>(null);
  let draft = $state("");
  let schedule = $state<generated.BackupSchedule | null>(null);
  let keepDraft = $state<number | null>(null);
  let folderSaving = $state(false);
  let folderError = $state("");
  let folderSaved = $state(false);
  let backingUp = $state(false);
  let backupError = $state("");
  let backup = $state({ folder: "", at: "", warning: "" });
  let scheduleSaving = $state(false);
  let scheduleError = $state("");
  let keepError = $state("");
  let notice = $state("");

  const intervalOptions = $derived.by(() => {
    const seconds = schedule?.effective_interval_seconds ?? 0;
    return withCurrent(
      [
        { value: "0", label: "Off" },
        { value: "3600", label: "Every hour" },
        { value: "86400", label: "Every day" },
        { value: "604800", label: "Every week" },
      ],
      String(seconds),
      `Every ${formatSeconds(seconds)}`,
    );
  });

  onMount(() => void load());

  function failure(cause: unknown): string {
    if (cause instanceof APIError && cause.status === 401) onauthfailure(cause);
    return errorText(cause);
  }

  async function load(): Promise<void> {
    loadError = "";
    try {
      const [settings, current] = await Promise.all([
        generated.getSettings({ session }),
        generated.getBackupSchedule({ session }),
      ]);
      folder = draft = settings.backup_folder;
      showSchedule(current);
    } catch (cause) {
      loadError = failure(cause);
    }
  }

  function showSchedule(next: generated.BackupSchedule): void {
    schedule = next;
    keepDraft = next.effective_keep_last || null;
  }

  async function saveFolder(): Promise<void> {
    const submitted = draft;
    folderSaving = true;
    folderError = "";
    folderSaved = false;
    try {
      const saved = await generated.setSettings({ backup_folder: submitted.trim() }, { session });
      folder = saved.backup_folder;
      if (draft === submitted) {
        draft = saved.backup_folder;
        folderSaved = true;
      }
    } catch (cause) {
      folderError = failure(cause);
    } finally {
      folderSaving = false;
    }
  }

  async function backUp(): Promise<void> {
    backingUp = true;
    backupError = "";
    backup = { folder: folder ?? "", at: "", warning: "" };
    try {
      const snapshot = await createBackupSnapshot({ expected_backup_folder: folder }, { session });
      backup.at = formatDate(snapshot.created_at);
      backup.warning = snapshot.repository_warning ?? "";
    } catch (cause) {
      backupError = failure(cause);
    } finally {
      backingUp = false;
    }
  }

  async function saveSchedule(
    change: generated.SetBackupScheduleRequest,
    keep = false,
  ): Promise<void> {
    if (!schedule) return;
    scheduleSaving = true;
    scheduleError = keepError = "";
    notice = "";
    try {
      showSchedule(
        await generated.setBackupSchedule(
          change,
          { "If-Match": `"${schedule.revision}"` },
          { session },
        ),
      );
    } catch (cause) {
      if (isStale(cause)) {
        notice = staleWrite;
        await load();
      } else if (keep) keepError = failure(cause);
      else scheduleError = failure(cause);
    } finally {
      scheduleSaving = false;
    }
  }

  function changeInterval(value: string): void {
    const seconds = Number(value);
    void saveSchedule(
      seconds > 0 && !schedule?.effective_keep_last
        ? { interval_seconds: seconds, keep_last: 14 }
        : { interval_seconds: seconds },
    );
  }

  function changeKeep(value: number | null): void {
    if (value === null || value < 1) keepDraft = schedule?.effective_keep_last || null;
    else if (value !== schedule?.effective_keep_last) void saveSchedule({ keep_last: value }, true);
  }
</script>

<SettingsSection title="Backups">
  {#if loadError}
    <div class="state">
      <p class="error" role="alert">{loadError}</p>
      <Button size="sm" onclick={() => void load()}>Try again</Button>
    </div>
  {:else if folder === null || !schedule}
    <div class="state loading"><Spinner size={16} /> Loading…</div>
  {:else}
    <div class="fields">
      <SettingsField
        label="Folder"
        id="settings-backup-folder"
        status={folderSaved ? "Ready for backups" : ""}
        error={folderError}
      >
        <form
          class="row"
          onsubmit={(event) => {
            event.preventDefault();
            if (draft.trim() && !folderSaving) void saveFolder();
          }}
        >
          <TextInput
            id="settings-backup-folder"
            block
            bind:value={draft}
            placeholder="e.g. ~/Backups/docbank"
            invalid={!!folderError}
            autocomplete="off"
            oninput={() => (folderSaved = false)}
          />
          <p class="hint">On the computer running Docbank</p>
          <Button type="submit" disabled={!draft.trim()} busy={folderSaving}>Set up folder</Button>
        </form>
      </SettingsField>

      <SettingsField
        label="Manual backup"
        hint={
          !folder
            ? "Set up a folder first"
            : draft.trim() === folder
              ? `Backs up to ${folder}`
              : `Backs up to ${folder} until you set up the new folder`
        }
        status={
          backup.folder === folder && backup.at
            ? `Backed up ${backup.at} to ${backup.folder}${backup.warning ? `. Warning: ${backup.warning}` : ""}`
            : ""
        }
        error={backup.folder === folder ? backupError : ""}
      >
        <Button
          disabled={!folder}
          busy={backingUp}
          busyLabel="Backing up"
          onclick={() => void backUp()}
        >
          Back up now
        </Button>
      </SettingsField>

      <SettingsField label="Schedule" status={notice} error={scheduleError}>
        <SelectDropdown
          title="Schedule"
          value={String(schedule.effective_interval_seconds)}
          options={intervalOptions}
          disabled={scheduleSaving}
          onchange={changeInterval}
        />
      </SettingsField>

      <SettingsField
        label="Scheduled backups kept"
        id="settings-backup-keep"
        hint="A schedule keeps 14 unless you set another number. Manual backups stay until you delete them."
        error={keepError}
      >
        <NumberInput
          id="settings-backup-keep"
          min={1}
          bind:value={keepDraft}
          placeholder="14"
          disabled={scheduleSaving}
          onchange={changeKeep}
        />
      </SettingsField>
    </div>
  {/if}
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

  /* One height and text size for every control. display: contents keeps the
     section's gap. */
  .fields {
    --kit-control-height: 28px;
    --kit-control-font-size: var(--font-size-sm);
    display: contents;
  }

  .fields :global(.kit-number-input) {
    width: 8rem;
    max-width: 100%;
  }

  .row {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--space-3);
    width: 100%;
  }

  .row :global(.kit-text-input) {
    flex: 1 1 16rem;
  }

  /* A whole line, so the hint sits under the path and above the button at any
     width. Matches SettingsField's hint. */
  .row .hint {
    flex-basis: 100%;
    margin: 0;
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    line-height: 1.45;
  }

  /* The button's padding grows it past the input beside it. */
  .row :global(.kit-button) {
    height: var(--kit-control-height);
    padding-block: 0;
  }

  .error {
    margin: 0;
    color: var(--accent-red);
    font-size: var(--font-size-sm);
  }
</style>
