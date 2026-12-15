import { mkdir, rm } from "node:fs/promises";

// Screenshots show fixture paths, and documentation review compares each
// screenshot with the published one byte for byte. A random directory name
// would change those screenshots on every run, so fixtures use names that do
// not.

const created = new Map<string, number>();

/** Replaces mkdtemp: the name depends only on the prefix and how many
 * directories this worker made with it. The suite runs on one worker in a
 * fixed order, so each run shows the same paths. */
export async function fixedTempDir(prefix: string): Promise<string> {
  const count = (created.get(prefix) ?? 0) + 1;
  created.set(prefix, count);
  const directory = prefix + String(count);
  await rm(directory, { recursive: true, force: true });
  await mkdir(directory, { recursive: true, mode: 0o700 });
  return directory;
}
