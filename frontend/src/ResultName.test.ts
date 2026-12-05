import { afterEach, expect, it } from "vite-plus/test";
import { cleanup, render, screen } from "@testing-library/svelte";
import ResultName from "./ResultName.svelte";

afterEach(cleanup);

it("shows the name once with its folder beneath", () => {
  const { container } = render(ResultName, {
    name: "invoice-1.md",
    folder: "/clients/acme/invoices",
    mime: "text/markdown",
  });
  expect(screen.getByText("invoice-1.md")).toBeTruthy();
  expect(container.querySelector(".folder")?.textContent).toBe("/clients/acme/invoices");
  expect(container.textContent?.match(/invoice-1\.md/g)).toHaveLength(1);
});

it("adds a matched excerpt only when given one", () => {
  const view = render(ResultName, { name: "a.txt", folder: "/x" });
  expect(view.container.querySelector(".excerpt")).toBeNull();
  view.unmount();
  const withExcerpt = render(ResultName, { name: "a.txt", folder: "/x", excerpt: "net 30 terms" });
  expect(withExcerpt.container.querySelector(".excerpt")?.textContent).toBe("net 30 terms");
});

it("shows frozen people evidence below the name", () => {
  const view = render(ResultName, {
    name: "board-memo.eml",
    folder: "/synthetic",
    roles: ["copied", "mentioned", "sender"],
  });
  expect(screen.getByText("board-memo.eml")).toBeTruthy();
  expect(
    [...view.container.querySelectorAll(".roles > *")].map((chip) => chip.textContent?.trim()),
  ).toEqual(["Cc", "Mentioned", "Sender"]);
  view.unmount();
  const plain = render(ResultName, { name: "board-memo.eml", folder: "/synthetic" });
  expect(plain.container.querySelector(".roles")).toBeNull();
});

it("only uses a validity tooltip when it adds information", () => {
  const sameReason = render(ResultName, {
    name: "lease-2024.pdf",
    validityReason: "expired",
  });
  const reason = sameReason.container.querySelector(".validity-reason");
  expect(reason?.getAttribute("title")).toBeNull();
  sameReason.unmount();

  const detailed = render(ResultName, {
    name: "lease-2024.pdf",
    validityReason: "replaced by lease-2025.pdf",
    validityReasonTitle: "superseded",
  });
  expect(detailed.container.querySelector(".validity-reason")?.getAttribute("title")).toBe(
    "superseded",
  );
});
