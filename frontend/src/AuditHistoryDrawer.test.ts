import { afterEach, describe, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/svelte";
import AuditHistoryDrawer from "./AuditHistoryDrawer.svelte";
import type {
  AuditEvent,
  AuditEventPage,
  Node,
  PhotoAuthored,
  PhotoAuthoredSnapshot,
} from "./generated/docbank.js";

const node: Node = {
  id: 42,
  name: "return.pdf",
  kind: "file",
  current_version_id: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
  blob_hash: "b".repeat(64),
  size: 128,
  mime_type: "application/pdf",
  revision: 3,
  created_at: "2026-01-02T03:04:05Z",
  modified_at: "2026-07-23T12:00:00Z",
};

function event(overrides: Partial<AuditEvent>): AuditEvent {
  return {
    id: "c".repeat(64),
    operation_id: "11111111-1111-4111-8111-111111111111",
    operation_sequence: 3,
    ordinal: 0,
    node_id: 42,
    kind: "node_path",
    scope_id: "22222222-2222-4222-8222-222222222222",
    recorded_at: "2026-07-23T12:00:00Z",
    origin: "api",
    prior_node_revision: 2,
    resulting_node_revision: 3,
    old_path: { path: "/Taxes/draft.pdf", state: "live" },
    new_path: { path: "/Taxes/return.pdf", state: "live" },
    ...overrides,
  };
}

function page(items: AuditEvent[], nextCursor = "", cursor = ""): AuditEventPage {
  return {
    node,
    path: "/Taxes/return.pdf",
    items,
    total: 2,
    limit: 50,
    cursor,
    next_cursor: nextCursor,
  };
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("audited history drawer", () => {
  it("shows every authored value in both state cards", async () => {
    const fileID = "44444444-4444-4444-8444-444444444444";
    const before: PhotoAuthoredSnapshot = {
      file_id: fileID,
      node_id: 42,
      revision: 1,
      values: {
        flag_owner: "",
        rating: 0,
        flag: "",
        label: "",
        caption: "",
        creator: "",
        copyright: "",
        rotation: 0,
      },
    };
    for (const values of [
      {
        flag_owner: "",
        confirmed_fields: 127,
        rating: 5,
        flag: "pick",
        label: "red",
        caption: "River",
        creator: "Example photographer",
        copyright: "Example copyright",
        rotation: 90,
      },
      { ...before.values, confirmed_fields: 8 },
    ] satisfies PhotoAuthored[]) {
      const after = { ...before, revision: 2, values };
      vi.spyOn(globalThis, "fetch").mockResolvedValueOnce(
        new Response(
          JSON.stringify(
            page([
              event({
                kind: "photo_authored",
                attachment: {
                  kind: "photo_authored",
                  identity: { file_id: fileID },
                  before: { photo: before },
                  after: { photo: after },
                },
              }),
            ]),
          ),
          { status: 200, headers: { "Content-Type": "application/json" } },
        ),
      );
      render(AuditHistoryDrawer, {
        session: "short-lived",
        node,
        path: "/Photos/capture.jpg",
        onclose: vi.fn(),
        onauthfailure: vi.fn(),
      });
      const confirmed = await screen.findAllByText("Confirmed fields");
      expect(confirmed.map((label) => label.nextElementSibling?.textContent)).toEqual([
        "none",
        values.confirmed_fields === 8
          ? "caption"
          : "rating, flag, label, caption, creator, copyright, rotation",
      ]);
      if (values.confirmed_fields === 8) {
        expect(
          screen.getAllByText("Caption").map((label) => label.nextElementSibling?.textContent),
        ).toEqual(["(empty)", "(empty)"]);
      } else {
        expect(screen.getByText("River")).toBeTruthy();
        for (const label of [
          "File revision",
          "Rating",
          "Flag",
          "Label",
          "Caption",
          "Creator",
          "Copyright",
          "Rotation",
        ])
          expect(screen.getAllByText(label)).toHaveLength(2);
        expect(screen.getAllByText(fileID)).toHaveLength(2);
        expect(screen.getByText("0°")).toBeTruthy();
        expect(screen.getByText("90°")).toBeTruthy();
        expect(screen.getAllByText("(empty)")).toHaveLength(5);
        expect(screen.getByText("Example photographer")).toBeTruthy();
        expect(screen.getByText("Example copyright")).toBeTruthy();
      }
      cleanup();
    }
  });

  it("uses the authoritative path returned with history", async () => {
    const response = page([event({})]);
    response.path = "/Filed/return.pdf";
    response.node = { ...node, parent_id: 99, revision: 4 };
    vi.spyOn(globalThis, "fetch").mockResolvedValueOnce(
      new Response(JSON.stringify(response), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      }),
    );

    render(AuditHistoryDrawer, {
      session: "short-lived",
      node,
      path: "/Taxes/return.pdf",
      onclose: vi.fn(),
      onauthfailure: vi.fn(),
    });

    expect(await screen.findByText("/Filed/return.pdf")).toBeTruthy();
  });

  it("exposes complete audit identifiers", async () => {
    const priorVersion = "11111111-1111-4111-8111-111111111111";
    const resultingVersion = "22222222-2222-4222-8222-222222222222";
    const sourceVersion = "33333333-3333-4333-8333-333333333333";
    const tagID = "44444444-4444-4444-8444-444444444444";
    const priorIngest = "55555555-5555-4555-8555-555555555555";
    const resultingIngest = "66666666-6666-4666-8666-666666666666";
    const priorProvenance = "a".repeat(64);
    const resultingProvenance = "b".repeat(64);
    const fixtures: { item: AuditEvent; values: [string, string[]][] }[] = [
      {
        item: event({
          kind: "content_revert",
          old_path: undefined,
          new_path: undefined,
          prior_current_version_id: priorVersion,
          resulting_current_version_id: resultingVersion,
          source_version_id: sourceVersion,
        }),
        values: [
          ["prior version ID", [priorVersion]],
          ["resulting version ID", [resultingVersion]],
          ["source version ID", [sourceVersion]],
        ],
      },
      {
        item: event({
          kind: "audit_inherit",
          old_path: undefined,
          new_path: undefined,
          prior_node_revision: 0,
          resulting_node_revision: 1,
          resulting_current_version_id: resultingVersion,
          baseline_digest: "d".repeat(64),
          target_node_id: 42,
        }),
        values: [["baseline digest", ["d".repeat(64)]]],
      },
      {
        item: event({
          kind: "tag_assign",
          old_path: undefined,
          new_path: undefined,
          attachment: {
            kind: "tag_assignment",
            identity: { tag_id: tagID, node_id: 42 },
            after: { tag_id: tagID, node_id: 42 },
          },
        }),
        values: [["tag ID", [tagID]]],
      },
      {
        item: event({
          kind: "provenance_supersede",
          old_path: undefined,
          new_path: undefined,
          attachment: {
            kind: "provenance",
            identity: { provenance_id: resultingProvenance },
            before: { node_id: 42, provenance_id: priorProvenance, ingest_id: priorIngest },
            after: {
              node_id: 42,
              provenance_id: resultingProvenance,
              ingest_id: resultingIngest,
              supersedes: priorProvenance,
            },
          },
        }),
        values: [
          ["provenance ID", [resultingProvenance]],
          ["ingest ID", [priorIngest, resultingIngest]],
        ],
      },
    ];
    const fetchMock = vi.spyOn(globalThis, "fetch");
    for (const { item, values } of fixtures) {
      fetchMock.mockResolvedValueOnce(Response.json(page([item])));
      render(AuditHistoryDrawer, {
        session: "short-lived",
        node,
        path: "/Taxes/return.pdf",
        onclose: vi.fn(),
        onauthfailure: vi.fn(),
      });
      await screen.findByText("Complete event authority");
      for (const [label, expectedValues] of [
        ["event ID", [item.id]],
        ["operation ID", [item.operation_id]],
        ["scope ID", [item.scope_id]],
        ...values,
      ] as [string, string[]][]) {
        expect(screen.getAllByRole("button", { name: new RegExp(`^Copy ${label}:`) })).toHaveLength(
          expectedValues.length,
        );
        for (const value of expectedValues) {
          const control = screen.getByRole("button", { name: `Copy ${label}: ${value}` });
          expect(control.querySelector(".kit-copy-value__value--wrap")).toBeTruthy();
        }
      }
      cleanup();
    }
  });

  it("does not present a failed initial load as empty history", async () => {
    vi.spyOn(globalThis, "fetch").mockResolvedValueOnce(
      new Response("history unavailable", { status: 500 }),
    );

    render(AuditHistoryDrawer, {
      session: "short-lived",
      node,
      path: "/Taxes/return.pdf",
      onclose: vi.fn(),
      onauthfailure: vi.fn(),
    });

    expect(await screen.findByRole("alert")).toBeTruthy();
    expect(screen.queryByText("No events on this page")).toBeNull();
  });

  it("loads history again after the first page fails", async () => {
    vi.spyOn(globalThis, "fetch")
      .mockResolvedValueOnce(new Response("history unavailable", { status: 500 }))
      .mockResolvedValueOnce(
        new Response(JSON.stringify(page([event({})], "")), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        }),
      );

    render(AuditHistoryDrawer, {
      session: "short-lived",
      node,
      path: "/Taxes/return.pdf",
      onclose: vi.fn(),
      onauthfailure: vi.fn(),
    });

    await screen.findByRole("alert");
    await fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByText("/Taxes/draft.pdf → /Taxes/return.pdf")).toBeTruthy();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("paginates immutable events and exposes complete typed details", async () => {
    const pathEvent = event({});
    const tagEvent = event({
      id: "d".repeat(64),
      operation_sequence: 2,
      kind: "tag_rename",
      prior_node_revision: 1,
      resulting_node_revision: 2,
      old_path: undefined,
      new_path: undefined,
      attachment: {
        kind: "tag_definition",
        identity: { tag_id: "33333333-3333-4333-8333-333333333333" },
        before: { tag_name: "draft" },
        after: { tag_name: "filed" },
      },
    });
    const fetchMock = vi
      .spyOn(globalThis, "fetch")
      .mockImplementationOnce(
        async () =>
          new Response(JSON.stringify(page([pathEvent], "older")), {
            status: 200,
            headers: { "Content-Type": "application/json" },
          }),
      )
      .mockImplementationOnce(
        async () =>
          new Response(JSON.stringify(page([tagEvent], "", "older")), {
            status: 200,
            headers: { "Content-Type": "application/json" },
          }),
      );
    const close = vi.fn();

    render(AuditHistoryDrawer, {
      session: "short-lived",
      node,
      path: "/Taxes/return.pdf",
      onclose: close,
      onauthfailure: vi.fn(),
    });

    expect(await screen.findByText("/Taxes/draft.pdf → /Taxes/return.pdf")).toBeTruthy();
    expect(screen.getByRole("button", { name: `Copy event ID: ${pathEvent.id}` })).toBeTruthy();

    await fireEvent.click(screen.getByRole("button", { name: "Load older events" }));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));

    const tagHeading = await screen.findByText("Tag renamed");
    const tagButton = tagHeading.closest("button");
    expect(tagButton).toBeTruthy();
    await fireEvent.click(tagButton!);

    expect(screen.getByText("draft → filed")).toBeTruthy();
    expect(screen.getByText("33333333-3333-4333-8333-333333333333")).toBeTruthy();
    expect(screen.getByText("Before")).toBeTruthy();
    expect(screen.getByText("After")).toBeTruthy();

    await fireEvent.click(screen.getByRole("button", { name: "Close audit history" }));
    expect(close).toHaveBeenCalledOnce();
  });
});
