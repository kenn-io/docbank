import { APIError } from "./api-transport.js";
import { createNode, resolvePath, type Node } from "./generated/docbank.js";
import { localFilePath } from "./localFiles.js";

export async function uploadParent(
  file: File,
  root: Pick<Node, "id" | "path">,
  directories: Map<string, Promise<number>>,
  session: string,
  signal: AbortSignal,
  oncreate: () => void,
): Promise<number> {
  const parts = localFilePath(file).split("/");
  if (parts.some((part) => !part || part === "." || part === ".."))
    throw new Error(`Invalid file path: ${localFilePath(file)}`);
  parts.pop();
  let parentID = root.id;
  let path = "";
  for (const name of parts) {
    signal.throwIfAborted();
    path = path ? `${path}/${name}` : name;
    let directory = directories.get(path);
    if (!directory) {
      directory = createDirectory(parentID, name, path).catch((cause) => {
        directories.delete(path);
        throw cause;
      });
      directories.set(path, directory);
    }
    parentID = await directory;
  }
  return parentID;

  async function createDirectory(parentID: number, name: string, path: string): Promise<number> {
    try {
      const directory = await createNode(
        { parent_id: parentID, name, kind: "dir" },
        { session, signal },
      );
      oncreate();
      return directory.id;
    } catch (cause) {
      if (!(cause instanceof APIError) || cause.status !== 409 || cause.code !== "exists")
        throw cause;
      const existing = await resolvePath(
        { path: `${root.path === "/" ? "" : root.path}/${path}` },
        { session, signal },
      );
      if (existing.kind !== "dir") throw new Error(`A file already uses the folder name ${name}.`);
      if (existing.parent_id !== parentID)
        throw new Error(`The parent of folder ${name} changed. Try uploading again.`);
      return existing.id;
    }
  }
}
