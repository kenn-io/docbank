import { APIError } from "./api-transport.js";
import { render, fireEvent, screen, cleanup } from "@testing-library/svelte";
import { afterEach, expect, it, vi } from "vite-plus/test";
import * as numbering from "./redactionNumbering.js";
import * as bates from "./bates.js";
import { RecipientPackageController } from "./recipientPackageController.svelte.js";
import RedactionNumbering from "./RedactionNumbering.svelte";
import type { NumberingInputs } from "./redactionNumbering.js";
const ns = {
  namespace_id: "11111111-1111-4111-8111-111111111111",
  prefix: "CASE",
  suffix: "",
  padding: 6,
  created_at: "2026-01-01T00:00:00Z",
};
const inputs = { review: { resolved: { page_count: 2 } } } as NumberingInputs;
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});
// The daemon knows one namespace whose next unused number is `next`.
function serveNamespace(next = () => 3) {
  vi.spyOn(globalThis, "fetch").mockImplementation(async (url) =>
    Response.json(
      String(url).endsWith(ns.namespace_id)
        ? { namespace: ns, next_sequence: next() }
        : { items: [ns], total: 1 },
    ),
  );
}

const openNumbering = (props = {}) =>
  render(RedactionNumbering, {
    session: "tab",
    inputs,
    title: "Synthetic.pdf",
    onauthfailure: vi.fn(),
    onpublished: vi.fn(),
    ...props,
  });

const consentToKeep = () =>
  fireEvent.click(
    screen.getByRole("checkbox", { name: "Keep the unredacted original indefinitely" }),
  );

async function acceptFirstRange() {
  await fireEvent.click(screen.getByRole("button", { name: "Number and keep PDF" }));
  await screen.findByDisplayValue("3");
  await consentToKeep();
}

async function reserveAndKeep() {
  await fireEvent.click(screen.getByRole("button", { name: "Review numbering" }));
  await fireEvent.click(screen.getByRole("button", { name: "Reserve and keep PDF" }));
}

it("reads the used cursor before enabling confirmation and requires separate retention consent", async () => {
  serveNamespace();
  openNumbering();
  await fireEvent.click(screen.getByRole("button", { name: "Number and keep PDF" }));
  await screen.findByDisplayValue("3");
  expect(screen.getByText("CASE000003–CASE000004")).toBeTruthy();
  const confirm = screen.getByRole("button", { name: "Review numbering" });
  expect((confirm as HTMLButtonElement).disabled).toBe(true);
  await consentToKeep();
  expect((confirm as HTMLButtonElement).disabled).toBe(false);
  await fireEvent.input(screen.getByRole("textbox", { name: "First number" }), {
    target: { value: "2" },
  });
  expect((confirm as HTMLButtonElement).disabled).toBe(true);
  expect(screen.getByText("Use 3 or higher.")).toBeTruthy();
  await fireEvent.input(screen.getByRole("textbox", { name: "First number" }), {
    target: { value: "3" },
  });
  await fireEvent.click(confirm);
  const dialog = screen.getByRole("dialog", { name: "Keep this numbered PDF?" });
  await fireEvent.keyDown(dialog, { key: "Escape" });
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(screen.getByDisplayValue("3")).toBeTruthy();
});
it("does not guess a start when the namespace lookup fails", async () => {
  vi.spyOn(globalThis, "fetch").mockImplementation(async (url) =>
    String(url).endsWith(ns.namespace_id)
      ? Response.json({ detail: "Try later" }, { status: 503 })
      : Response.json({ items: [ns], total: 1 }),
  );
  openNumbering();
  await fireEvent.click(screen.getByRole("button", { name: "Number and keep PDF" }));
  await screen.findByText("Try later");
  expect(
    (screen.getByRole("button", { name: "Review numbering" }) as HTMLButtonElement).disabled,
  ).toBe(true);
  expect(
    (screen.getByRole("button", { name: "Refresh next number" }) as HTMLButtonElement).disabled,
  ).toBe(false);
});

it("replays the frozen range after a lost reservation response, then retries only publication", async () => {
  serveNamespace();
  const reserve = vi
    .spyOn(numbering, "reserveNumberedRedaction")
    .mockRejectedValueOnce(new TypeError("Lost reply"))
    .mockResolvedValue({ allocation_id: "22222222-2222-4222-8222-222222222222" } as never);
  const publish = vi
    .spyOn(numbering, "publishNumberedRedaction")
    .mockRejectedValueOnce(new TypeError("Unavailable"))
    .mockResolvedValue({ pages: [{ label: "CASE000003" }, { label: "CASE000004" }] } as never);
  const completed = vi.fn();
  openNumbering({ onpublished: completed });
  await acceptFirstRange();
  await reserveAndKeep();
  await screen.findByText("Lost reply");
  await fireEvent.click(screen.getByRole("button", { name: "Retry reservation" }));
  await screen.findByText("Unavailable");
  expect(reserve).toHaveBeenCalledTimes(2);
  expect(reserve.mock.calls[0]![1]).toEqual(reserve.mock.calls[1]![1]);
  expect(reserve.mock.calls[0]![1].start).toBe(3);
  await fireEvent.click(screen.getByRole("button", { name: "Retry publication" }));
  await screen.findByRole("button", { name: "Download numbered PDF" });
  expect(reserve).toHaveBeenCalledTimes(2);
  expect(publish.mock.calls[0]![2]).toEqual(publish.mock.calls[1]![2]);
  expect(completed).toHaveBeenCalledOnce();
});

it("keeps an explicit override until a conflict is deliberately refreshed and confirmed", async () => {
  let next = 3;
  serveNamespace(() => next);
  const reserve = vi
    .spyOn(numbering, "reserveNumberedRedaction")
    .mockRejectedValue(new APIError("Range already reserved", 409, "bates_reservation_conflict"));
  openNumbering();
  await fireEvent.click(screen.getByRole("button", { name: "Number and keep PDF" }));
  const first = await screen.findByDisplayValue("3");
  await fireEvent.input(first, { target: { value: "8" } });
  expect(screen.getByText("CASE000008–CASE000009")).toBeTruthy();
  await consentToKeep();
  await reserveAndKeep();
  await screen.findByText("Range already reserved");
  expect(screen.getByDisplayValue("8")).toBeTruthy();
  expect(reserve).toHaveBeenCalledOnce();
  next = 5;
  await fireEvent.click(screen.getByRole("button", { name: "Refresh next number" }));
  await screen.findByDisplayValue("5");
  expect(
    (screen.getByRole("button", { name: "Review numbering" }) as HTMLButtonElement).disabled,
  ).toBe(true);
  next = 1000000;
  await fireEvent.click(screen.getByRole("button", { name: "Refresh next number" }));
  await screen.findByText("This namespace cannot fit 2 pages. Choose another namespace.");
  await consentToKeep();
  await fireEvent.input(screen.getByRole("textbox", { name: "First number" }), {
    target: { value: "1" },
  });
  expect(
    (screen.getByRole("button", { name: "Review numbering" }) as HTMLButtonElement).disabled,
  ).toBe(true);
});

it("cancels a publication request without dropping its allocation or frozen inputs", async () => {
  serveNamespace();
  const reservation = { allocation_id: "22222222-2222-4222-8222-222222222222" };
  const reserve = vi
    .spyOn(numbering, "reserveNumberedRedaction")
    .mockResolvedValue(reservation as never);
  let pendingSignal: AbortSignal | undefined;
  const publish = vi
    .spyOn(numbering, "publishNumberedRedaction")
    .mockImplementationOnce(
      (_session, _inputs, _reservation, signal) =>
        new Promise((_resolve, reject) => {
          pendingSignal = signal;
          signal!.addEventListener("abort", () => reject(signal!.reason), { once: true });
        }),
    )
    .mockResolvedValue({ pages: [{ label: "CASE000003" }, { label: "CASE000004" }] } as never);
  openNumbering();
  await acceptFirstRange();
  await reserveAndKeep();
  await screen.findByText("Rendering and keeping PDF…");
  await fireEvent.click(screen.getByRole("button", { name: "Cancel request" }));
  expect(pendingSignal?.aborted).toBe(true);
  await fireEvent.click(screen.getByRole("button", { name: "Retry publication" }));
  await screen.findByRole("button", { name: "Download numbered PDF" });
  expect(reserve).toHaveBeenCalledOnce();
  expect(publish.mock.calls[1]![1]).toEqual(publish.mock.calls[0]![1]);
  expect(publish.mock.calls[1]![2]).toEqual(reservation);
});

it("does not leave a hidden PDF notice to reappear after a recipient ZIP finishes", async () => {
  serveNamespace();
  const allocation = "22222222-2222-4222-8222-222222222222";
  vi.spyOn(numbering, "reserveNumberedRedaction").mockResolvedValue({
    allocation_id: allocation,
  } as never);
  vi.spyOn(numbering, "publishNumberedRedaction").mockResolvedValue({
    allocation_id: allocation,
    pages: [{ label: "CASE000003" }, { label: "CASE000004" }],
  } as never);
  vi.spyOn(bates, "downloadBatesExport").mockResolvedValue(undefined as never);
  const packageController = new RecipientPackageController(() => "tab", vi.fn());
  openNumbering({ packageController });
  await acceptFirstRange();
  await reserveAndKeep();
  const pdf = await screen.findByRole("button", { name: "Download numbered PDF" });
  // A recipient ZIP for this delivery is still being prepared.
  packageController.allocation = allocation;
  packageController.phase = "building";
  await fireEvent.click(pdf);
  await Promise.resolve();
  expect(screen.queryByText(/^Download started/)).toBeNull();
  // The package finishes, then another delivery's download takes the status line.
  packageController.phase = "idle";
  packageController.note("33333333-3333-4333-8333-333333333333", "Elsewhere");
  await Promise.resolve();
  expect(screen.queryByText(/^Download started/)).toBeNull();
  // An idle controller reports this delivery's PDF download in its one line.
  await fireEvent.click(pdf);
  expect(await screen.findAllByText(/^Download started/)).toHaveLength(1);
});
