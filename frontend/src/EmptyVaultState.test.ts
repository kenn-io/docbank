import { afterEach, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen, within } from "@testing-library/svelte";
import EmptyVaultState from "./EmptyVaultState.svelte";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

it("dispatches each direct import action and watched-folder setup", async () => {
  const onselect = vi.fn();
  const onwatchfolder = vi.fn();
  render(EmptyVaultState, { onselect, onwatchfolder });

  await fireEvent.click(screen.getByRole("button", { name: "Upload files" }));
  await fireEvent.click(screen.getByRole("button", { name: "Upload folder" }));
  await fireEvent.click(screen.getByRole("button", { name: "Import mailbox" }));
  await fireEvent.click(screen.getByRole("button", { name: "Watch a folder" }));

  expect(onselect.mock.calls).toEqual([["files"], ["folder"], ["mailbox"]]);
  expect(onwatchfolder).toHaveBeenCalledOnce();
});

it("disables upload actions with their reason while keeping Watch a folder active", async () => {
  const onselect = vi.fn();
  const onwatchfolder = vi.fn();
  render(EmptyVaultState, {
    uploadDisabledReason: "Connecting upload channel",
    onselect,
    onwatchfolder,
  });

  for (const label of ["Upload files", "Upload folder", "Import mailbox"]) {
    const button = screen.getByRole("button", { name: label });
    expect(button.hasAttribute("disabled")).toBe(true);
    expect(button.getAttribute("title")).toBe("Connecting upload channel");
    await fireEvent.click(button);
  }
  expect(onselect).not.toHaveBeenCalled();

  const watch = screen.getByRole("button", { name: "Watch a folder" });
  expect(watch.hasAttribute("disabled")).toBe(false);
  await fireEvent.click(watch);
  expect(onwatchfolder).toHaveBeenCalledOnce();
});

it("copies the terminal command and agent prompt exactly as shown", async () => {
  const writeText = vi.fn<(text: string) => Promise<void>>().mockResolvedValue(undefined);
  vi.stubGlobal("navigator", { clipboard: { writeText } });
  const { container } = render(EmptyVaultState, { onselect: vi.fn(), onwatchfolder: vi.fn() });

  await fireEvent.click(screen.getByRole("button", { name: /^Copy command:/ }));
  const shownCommand = screen
    .getByRole("button", { name: /^Copy command:/ })
    .querySelector(".kit-copy-command__text")!.textContent;
  expect(shownCommand).toMatch(/^docbank /);
  expect(writeText).toHaveBeenLastCalledWith(shownCommand);

  const copyPrompt = screen.getByRole("button", { name: "Copy prompt" });
  await fireEvent.click(copyPrompt);
  const copiedPrompt = writeText.mock.lastCall![0];
  // The page renders backtick-quoted commands as code, so only the backticks differ.
  expect(copiedPrompt.replaceAll("`", "")).toBe(
    container.querySelector(".prompt-text")!.textContent?.trim(),
  );
  expect(copyPrompt.textContent?.trim()).toBe("Copied");
});

it("starts copying a command before its view closes", async () => {
  const writeText = vi.fn().mockResolvedValue(undefined);
  vi.stubGlobal("navigator", { clipboard: { writeText } });
  const view = render(EmptyVaultState, { onselect: vi.fn(), onwatchfolder: vi.fn() });
  await fireEvent.click(screen.getByRole("button", { name: /^Copy command:/ }), { detail: 1 });
  view.unmount();
  expect(writeText).toHaveBeenCalledWith("docbank document add /path/to/folder --dest /archive");
});

it("reports a failed prompt copy, then restores the Copy prompt label", async () => {
  vi.useFakeTimers();
  vi.stubGlobal("navigator", {
    clipboard: { writeText: vi.fn().mockRejectedValue(new Error("Clipboard denied")) },
  });
  render(EmptyVaultState, { onselect: vi.fn(), onwatchfolder: vi.fn() });

  const copyPrompt = screen.getByRole("button", { name: "Copy prompt" });
  await fireEvent.click(copyPrompt);
  await vi.waitFor(() =>
    expect(within(copyPrompt.closest(".kit-card")!).getByRole("status").textContent).toBe(
      "Couldn't copy",
    ),
  );
  expect(copyPrompt.textContent?.trim()).toBe("Couldn't copy");

  await vi.advanceTimersByTimeAsync(1500);
  expect(copyPrompt.textContent?.trim()).toBe("Copy prompt");
  expect(within(copyPrompt.closest(".kit-card")!).getByRole("status").textContent).toBe("");
  vi.useRealTimers();
});

it("opens documentation links in a new tab without a referrer", () => {
  render(EmptyVaultState, { onselect: vi.fn(), onwatchfolder: vi.fn() });

  const links = within(screen.getByRole("navigation", { name: "Documentation" })).getAllByRole(
    "link",
  );
  expect(links.length).toBeGreaterThan(0);
  for (const link of links) {
    expect(link.getAttribute("href")).toMatch(/^https:\/\/docbank\.ai\/docs\//);
    expect(link.getAttribute("target")).toBe("_blank");
    expect(link.getAttribute("rel")).toBe("noreferrer");
  }
});
