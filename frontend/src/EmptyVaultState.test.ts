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

  expect(screen.getByText("No documents yet")).toBeTruthy();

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

it("copies the coding-agent prompt and links to Docbank documentation", async () => {
  const writeText = vi.fn().mockResolvedValue(undefined);
  vi.stubGlobal("navigator", { clipboard: { writeText } });
  render(EmptyVaultState, { onselect: vi.fn(), onwatchfolder: vi.fn() });

  expect(screen.getByText("Prompt for a coding agent")).toBeTruthy();
  await fireEvent.click(screen.getByRole("button", { name: "Copy prompt" }));
  expect(writeText).toHaveBeenCalledWith(
    "Set up Docbank on this machine: connect MCP with `docbank agent setup`, ask me which folders or files to archive, then import them with `docbank document add` or configure watched folders.",
  );
  expect(await screen.findByRole("button", { name: "Copied" })).toBeTruthy();

  const nav = within(screen.getByRole("navigation", { name: "Documentation" }));
  for (const [label, href] of [
    ["Documentation", "https://docbank.ai/docs/"],
    ["Importing", "https://docbank.ai/docs/usage/importing/"],
    ["Docbank for agents", "https://docbank.ai/docs/agents/"],
  ]) {
    const link = nav.getByRole("link", { name: label });
    expect(link.getAttribute("href")).toBe(href);
    expect(link.getAttribute("target")).toBe("_blank");
    expect(link.getAttribute("rel")).toBe("noreferrer");
  }
});
