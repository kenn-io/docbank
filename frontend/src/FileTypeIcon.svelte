<script lang="ts">
  import ArchiveIcon from "@lucide/svelte/icons/file-archive";
  import AudioIcon from "@lucide/svelte/icons/file-audio";
  import CodeIcon from "@lucide/svelte/icons/file-code";
  import FileIcon from "@lucide/svelte/icons/file";
  import FolderIcon from "@lucide/svelte/icons/folder";
  import ImageIcon from "@lucide/svelte/icons/file-image";
  import MailIcon from "@lucide/svelte/icons/mail";
  import SheetIcon from "@lucide/svelte/icons/file-spreadsheet";
  import TextIcon from "@lucide/svelte/icons/file-text";
  import VideoIcon from "@lucide/svelte/icons/file-video";
  import { fileFamily } from "./fileType.js";

  let {
    kind,
    mime = undefined,
    size = 18,
  }: { kind: string; mime?: string | undefined; size?: number } = $props();

  const family = $derived(fileFamily(kind, mime));
  const Icon = $derived(
    {
      folder: FolderIcon,
      pdf: TextIcon,
      sheet: SheetIcon,
      image: ImageIcon,
      email: MailIcon,
      archive: ArchiveIcon,
      audio: AudioIcon,
      video: VideoIcon,
      code: CodeIcon,
      text: TextIcon,
      file: FileIcon,
    }[family],
  );
</script>

<span class="file-type-icon file-type-icon--{family}" aria-hidden="true">
  <Icon {size} strokeWidth={1.75} />
</span>

<style>
  .file-type-icon {
    display: inline-flex;
    flex: 0 0 auto;
    color: var(--text-muted);
  }

  .file-type-icon--folder {
    color: var(--folder-ink);
  }

  .file-type-icon--folder :global(svg) {
    fill: var(--folder-fill);
  }

  .file-type-icon--pdf {
    color: var(--accent-red);
  }
  .file-type-icon--sheet {
    color: var(--accent-green);
  }
  .file-type-icon--image {
    color: var(--accent-purple);
  }
  .file-type-icon--email {
    color: var(--accent-blue);
  }
  .file-type-icon--archive {
    color: var(--accent-amber);
  }
  .file-type-icon--audio,
  .file-type-icon--video {
    color: var(--accent-teal);
  }
</style>
