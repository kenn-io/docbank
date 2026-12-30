import type { ComponentProps } from "svelte";
import { afterEach, beforeEach, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/svelte";
import TagCatalogModal from "./TagCatalogModal.svelte";

afterEach(() => {
  localStorage.clear();
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

const tax = {
  id: "11111111-1111-4111-8111-111111111111",
  name: "tax",
  revision: 2,
  assignment_count: 3,
};

type TagCatalogModalProps = ComponentProps<typeof TagCatalogModal>;
const mountTagCatalogModal = (
  props: Omit<
    TagCatalogModalProps,
    "session" | "catalogTotal" | "disabled" | "onclose" | "onauthfailure"
  > &
    Partial<TagCatalogModalProps>,
) =>
  render(TagCatalogModal, {
    session: "short-lived",
    catalogTotal: 1,
    disabled: false,
    onclose: vi.fn(),
    onauthfailure: vi.fn(),
    ...props,
  });

it("creates, renames, and deliberately deletes stable tag definitions", async () => {
  const reviewedID = "22222222-2222-4222-8222-222222222222";
  const onchanged = vi.fn();
  const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation(async (_path, request) => {
    if (request?.method === "POST") {
      return Response.json(
        {
          id: reviewedID,
          name: "reviewed",
          revision: 1,
          assignment_count: 0,
        },
        { status: 201 },
      );
    }
    if (request?.method === "PATCH") {
      return Response.json({
        ...tax,
        name: "tax filing",
        revision: 3,
      });
    }
    return Response.json({
      tag: { ...tax, name: "tax filing", revision: 3 },
      removed_assignments: 3,
    });
  });

  mountTagCatalogModal({ catalog: [tax], onchanged });

  await fireEvent.input(screen.getByRole("textbox", { name: "New tag name" }), {
    target: { value: "reviewed" },
  });
  await fireEvent.click(screen.getByRole("button", { name: "Create" }));
  expect(await screen.findByText("Created reviewed.")).toBeTruthy();

  await fireEvent.click(screen.getByRole("button", { name: "Rename tag tax" }));
  const renameInput = screen.getByRole("textbox", { name: "Rename tax" });
  // An input method's own Enter and Escape, as Safari sends them after composing.
  await fireEvent.keyDown(renameInput, { key: "Enter", keyCode: 229 });
  await fireEvent.keyDown(renameInput, { key: "Escape", keyCode: 229 });
  expect(screen.getByRole("textbox", { name: "Rename tax" })).toBeTruthy();
  await fireEvent.input(renameInput, { target: { value: "tax filing" } });
  await fireEvent.click(screen.getByRole("button", { name: "Save renamed tag tax" }));
  expect(await screen.findByText("Renamed tag to tax filing.")).toBeTruthy();

  await fireEvent.click(screen.getByRole("button", { name: "Delete tag tax filing" }));
  expect(screen.getByText(/is on 3 files\. Deleting it removes it from them/)).toBeTruthy();
  await fireEvent.click(screen.getByRole("button", { name: "Delete tag" }));
  expect(await screen.findByText("Deleted tax filing from 3 files.")).toBeTruthy();

  expect(fetchMock).toHaveBeenCalledTimes(3);
  expect(new Headers(fetchMock.mock.calls[1]?.[1]?.headers).get("If-Match")).toBe("2");
  expect(new Headers(fetchMock.mock.calls[2]?.[1]?.headers).get("If-Match")).toBe("3");
  expect(onchanged).toHaveBeenNthCalledWith(
    1,
    expect.objectContaining({
      kind: "created",
      tag: expect.objectContaining({ id: reviewedID }),
    }),
  );
  expect(onchanged).toHaveBeenNthCalledWith(
    2,
    expect.objectContaining({
      kind: "renamed",
      tag: expect.objectContaining({ name: "tax filing" }),
    }),
  );
  expect(onchanged).toHaveBeenNthCalledWith(
    3,
    expect.objectContaining({
      kind: "deleted",
      removedAssignments: 3,
    }),
  );
});

it("keeps a stale rename visible without losing the inspected definition", async () => {
  vi.spyOn(globalThis, "fetch").mockResolvedValue(
    Response.json(
      {
        status: 412,
        code: "stale_revision",
        detail: "tag changed; refresh before renaming",
      },
      {
        status: 412,
        headers: { "Content-Type": "application/problem+json" },
      },
    ),
  );

  mountTagCatalogModal({ catalog: [tax], onchanged: vi.fn() });

  await fireEvent.click(screen.getByRole("button", { name: "Rename tag tax" }));
  await fireEvent.input(screen.getByRole("textbox", { name: "Rename tax" }), {
    target: { value: "tax filing" },
  });
  await fireEvent.click(screen.getByRole("button", { name: "Save renamed tag tax" }));

  expect(await screen.findByText("tag changed; refresh before renaming")).toBeTruthy();
  await waitFor(() => expect(screen.getByRole("textbox", { name: "Rename tax" })).toBeTruthy());
});

it("keeps an identity color while a rename moves the tag between groups", async () => {
  const groupedTax = { ...tax, name: "matter/acme/tax" };
  vi.spyOn(globalThis, "fetch").mockResolvedValue(
    Response.json({
      ...groupedTax,
      name: "archive/complete",
      revision: 3,
    }),
  );

  mountTagCatalogModal({ catalog: [groupedTax], onchanged: vi.fn() });

  expect(screen.getByText("matter/acme")).toBeTruthy();
  const beforeName = screen.getByText("matter/acme/tax");
  const before = beforeName.parentElement as HTMLElement;
  const beforeVisual = before.querySelector<HTMLElement>("[aria-hidden='true']");
  expect(beforeVisual?.textContent).toBe("tax");
  expect((beforeVisual?.firstElementChild as HTMLElement).style.backgroundColor).toBe(
    "rgb(188, 76, 0)",
  );

  await fireEvent.click(screen.getByRole("button", { name: "Rename tag matter/acme/tax" }));
  await fireEvent.input(screen.getByRole("textbox", { name: "Rename matter/acme/tax" }), {
    target: { value: "archive/complete" },
  });
  await fireEvent.click(
    screen.getByRole("button", {
      name: "Save renamed tag matter/acme/tax",
    }),
  );

  expect(await screen.findByText("archive")).toBeTruthy();
  const afterName = screen.getByText("archive/complete");
  const after = afterName.parentElement as HTMLElement;
  await waitFor(() =>
    expect(document.activeElement).toBe(
      screen.getByRole("button", { name: "Rename tag archive/complete" }),
    ),
  );
  const afterVisual = after.querySelector<HTMLElement>("[aria-hidden='true']");
  expect(afterVisual?.textContent).toBe("complete");
  expect((afterVisual?.firstElementChild as HTMLElement).style.backgroundColor).toBe(
    "rgb(188, 76, 0)",
  );
});

it("deletes an unused tag in one click without a confirmation", async () => {
  const unused = { ...tax, id: "33333333-3333-4333-8333-333333333333", assignment_count: 0 };
  const onchanged = vi.fn();
  const fetchMock = vi
    .spyOn(globalThis, "fetch")
    .mockResolvedValue(Response.json({ tag: unused, removed_assignments: 0 }));
  mountTagCatalogModal({ catalog: [unused], onchanged });

  await fireEvent.click(screen.getByRole("button", { name: "Delete tag tax" }));
  expect(await screen.findByText("Deleted tax.")).toBeTruthy();
  expect(fetchMock).toHaveBeenCalledOnce();
  expect(fetchMock.mock.calls[0]?.[1]?.method).toBe("DELETE");
  expect(onchanged).toHaveBeenCalledWith(expect.objectContaining({ kind: "deleted" }));
});

it("returns focus after a rename while the catalog reloads", async () => {
  vi.spyOn(globalThis, "fetch").mockResolvedValue(
    Response.json({ ...tax, name: "reviewed", revision: 3 }),
  );
  const view = mountTagCatalogModal({
    catalog: [tax],
    onchanged: () => void view.rerender({ disabled: true }),
  });
  await fireEvent.click(screen.getByRole("button", { name: "Rename tag tax" }));
  const field = screen.getByRole("textbox", { name: "Rename tax" });
  await fireEvent.input(field, { target: { value: "reviewed" } });
  await fireEvent.keyDown(field, { key: "Enter" });

  const rename = await screen.findByRole("button", { name: "Rename tag reviewed" });
  await waitFor(() => expect(document.activeElement).toBe(rename));
  await fireEvent.click(rename);
  expect(screen.queryByRole("textbox", { name: "Rename reviewed" })).toBeNull();
});

it("keeps an unfinished rename when a new tag adds a group above it", async () => {
  const grouped = { ...tax, name: "z/tax" };
  vi.spyOn(globalThis, "fetch").mockResolvedValue(
    Response.json(
      {
        ...tax,
        id: "33333333-3333-4333-8333-333333333333",
        name: "a/new",
        revision: 1,
        assignment_count: 0,
      },
      { status: 201 },
    ),
  );
  mountTagCatalogModal({ catalog: [grouped], onchanged: vi.fn() });
  await fireEvent.click(screen.getByRole("button", { name: "Rename tag z/tax" }));
  await fireEvent.input(screen.getByRole("textbox", { name: "Rename z/tax" }), {
    target: { value: "z/unfinished" },
  });
  await fireEvent.input(screen.getByRole("textbox", { name: "New tag name" }), {
    target: { value: "a/new" },
  });
  await fireEvent.click(screen.getByRole("button", { name: "Create" }));
  await screen.findByText("Created a/new.");
  expect((screen.getByRole("textbox", { name: "Rename z/tax" }) as HTMLInputElement).value).toBe(
    "z/unfinished",
  );
});

const escape = () => fireEvent.keyDown(document.activeElement ?? document.body, { key: "Escape" });

it("returns from the delete question to the catalog on Escape", async () => {
  const onclose = vi.fn();
  mountTagCatalogModal({ catalog: [tax], onchanged: vi.fn(), onclose });
  await fireEvent.click(screen.getByRole("button", { name: "Delete tag tax" }));
  expect(screen.getByRole("dialog", { name: "Delete tag tax" })).toBeTruthy();
  await escape();
  expect(screen.getByRole("dialog", { name: "Manage tag definitions" })).toBeTruthy();
  expect(onclose).not.toHaveBeenCalled();
  await escape();
  expect(onclose).toHaveBeenCalledOnce();
});

it("keeps a typed new tag name after Escape until the tag is created", async () => {
  vi.spyOn(globalThis, "fetch").mockResolvedValue(
    Response.json({ ...tax, name: "harbor", revision: 1, assignment_count: 0 }, { status: 201 }),
  );
  const field = () => screen.getByRole<HTMLInputElement>("textbox", { name: "New tag name" });
  const mount = () => {
    const view = mountTagCatalogModal({
      catalog: [],
      onchanged: vi.fn(),
      onclose: () => view.unmount(),
    });
  };
  mount();
  await fireEvent.input(field(), { target: { value: "harbor" } });
  await escape();
  expect(screen.queryByRole("dialog")).toBeNull();
  mount();
  expect(field().value).toBe("harbor");
  await fireEvent.click(screen.getByRole("button", { name: "Create" }));
  await screen.findByText("Created harbor.");
  await escape();
  mount();
  expect(field().value).toBe("");
});

it("keeps a new tag name another tab typed while this one creates a tag", async () => {
  vi.spyOn(globalThis, "fetch").mockResolvedValue(
    Response.json({ ...tax, name: "harbor", revision: 1, assignment_count: 0 }, { status: 201 }),
  );
  const field = () => screen.getByRole<HTMLInputElement>("textbox", { name: "New tag name" });
  const view = mountTagCatalogModal({ catalog: [], onchanged: vi.fn() });
  await fireEvent.input(field(), { target: { value: "harbor" } });
  const key = Object.keys(localStorage).find((name) => name.includes("docbank-new-tag"))!;
  localStorage.setItem(key, "quay");
  await fireEvent.click(screen.getByRole("button", { name: "Create" }));
  await screen.findByText("Created harbor.");
  view.unmount();
  mountTagCatalogModal({ catalog: [], onchanged: vi.fn() });
  expect(field().value).toBe("quay");
});
