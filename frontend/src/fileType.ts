export type FileFamily =
  | "folder"
  | "pdf"
  | "sheet"
  | "image"
  | "email"
  | "archive"
  | "audio"
  | "video"
  | "code"
  | "text"
  | "file";

export function fileFamily(kind: string, mime: string | undefined): FileFamily {
  if (kind === "dir") return "folder";
  const type = (mime ?? "").split(";")[0]!.trim().toLowerCase();
  if (type === "application/pdf") return "pdf";
  if (type === "text/csv" || type.includes("spreadsheet") || type.includes("excel")) return "sheet";
  if (type.startsWith("image/")) return "image";
  if (type === "message/rfc822" || type === "application/mbox") return "email";
  if (type.includes("zip") || type.includes("tar") || type.includes("compressed")) return "archive";
  if (type.startsWith("audio/")) return "audio";
  if (type.startsWith("video/")) return "video";
  if (type === "application/json" || type.includes("xml") || type.includes("javascript"))
    return "code";
  if (type.startsWith("text/") || type.includes("word") || type.includes("document")) return "text";
  return "file";
}

// The server orders a large folder by these labels: keep FileTypeLabel in
// internal/query/file_type.go the same.
const LABELS: Record<string, string> = {
  "application/pdf": "PDF",
  "text/plain": "Plain text",
  "text/markdown": "Markdown",
  "text/csv": "CSV",
  "text/html": "HTML",
  "application/json": "JSON",
  "message/rfc822": "Email",
  "application/mbox": "Mailbox",
  "application/zip": "ZIP archive",
  "application/msword": "Word document",
  "application/vnd.openxmlformats-officedocument.wordprocessingml.document": "Word document",
  "application/vnd.ms-excel": "Excel spreadsheet",
  "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet": "Excel spreadsheet",
  "application/vnd.openxmlformats-officedocument.presentationml.presentation": "PowerPoint",
};

export function fileTypeLabel(kind: string, mime: string | undefined): string {
  if (kind === "dir") return "Folder";
  const type = (mime ?? "").split(";")[0]!.trim().toLowerCase();
  if (!type) return "File";
  const known = LABELS[type];
  if (known) return known;
  const [major, minor = ""] = type.split("/");
  if (major === "image" || major === "audio" || major === "video") {
    return `${minor.replace(/^x-/, "").toUpperCase()} ${major}`;
  }
  return type;
}
