import { afterEach, describe, expect, it, vi } from "vite-plus/test";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/svelte";
import ProcessingDialog from "./ProcessingDialog.svelte";
import * as processingAPI from "./receipts.js";
import type { ProcessingPlan } from "./generated/docbank.js";
import { doclingHop, plan, versionID } from "./processing-test-fixtures.js";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  Reflect.deleteProperty(Element.prototype, "scrollIntoView");
});

const job = {
  id: "b".repeat(64),
  attachment_id: "c".repeat(64),
  embedding_job_ids: [],
  profile_fingerprint: "a".repeat(64),
  content_version_id: versionID,
};

function completed(): Response {
  return new Response(
    `${JSON.stringify({ sequence: 1, type: "job", job })}\n${JSON.stringify({
      sequence: 2,
      type: "status",
      status: {
        job_id: job.id,
        state: "completed",
        phase: "published",
        embedding_job_ids: [],
        completed_bindings: 0,
      },
      terminal: true,
    })}\n`,
    { headers: { "Content-Type": "application/x-ndjson" } },
  );
}

function setup(
  plans: Record<string, ProcessingPlan>,
  run: () => Promise<Response> = async () => completed(),
  initiallyGranted: string[] = [],
  failing: string[] = [],
  coverageState: string | Promise<string> = "partial",
) {
  const granted = new Set<string>(initiallyGranted);
  const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const path = String(input);
    if (path === "/api/v1/processing/profiles")
      return Response.json(
        Object.keys(plans).map((name) => ({
          name,
          fingerprint: "a".repeat(64),
          rendition: true,
          embedding_bindings: [],
          query_embedding_bindings: [],
        })),
      );
    if (path === "/api/v1/processing/plans") {
      const name = JSON.parse(String(init?.body)).selector.profile as string;
      if (failing.includes(name)) return new Response("plan failed", { status: 500 });
      const active = granted.has(name);
      return Response.json({
        ...plans[name],
        consent_required: active ? false : plans[name]!.consent_required,
        consent_state: active ? "active" : plans[name]!.consent_state,
      });
    }
    if (path.startsWith("/api/v1/coverage?"))
      return Response.json({
        vault_uid: plans[Object.keys(plans)[0]!]!.vault_uid,
        profile_fingerprint: "a".repeat(64),
        state: await coverageState,
        renditions: { name: "rendition", state: "missing", complete: 0, total: 1 },
        embeddings: [],
      });
    if (path === "/api/v1/processing/jobs") {
      const body = JSON.parse(String(init?.body));
      if (body.consent) granted.add(body.selector.profile);
      return run();
    }
    if (path === "/api/v1/processing/consent/revocations") {
      granted.clear();
      return Response.json({ revoked_at: "2026-01-01T00:00:00Z" });
    }
    throw new Error(`unexpected request: ${path}`);
  });
  const props = {
    session: "short-lived",
    node: {
      id: 42,
      name: "report.txt",
      kind: "file" as const,
      current_version_id: versionID,
      size: 64,
      revision: 1,
      created_at: "",
      modified_at: "",
    },
    path: "/Reports/report.txt",
    onclose: vi.fn(),
    onauthfailure: vi.fn(),
    onrendition: vi.fn(),
  };
  return { ...render(ProcessingDialog, props), fetchMock, props };
}

async function enabledRun(): Promise<HTMLElement> {
  const run = await screen.findByRole("button", { name: "Extract text" });
  await waitFor(() => expect(run.hasAttribute("disabled")).toBe(false));
  return run;
}

function jobRequests(fetchMock: ReturnType<typeof setup>["fetchMock"]): { consent: boolean }[] {
  return fetchMock.mock.calls
    .filter(([input]) => input === "/api/v1/processing/jobs")
    .map(([, init]) => JSON.parse(String(init?.body)));
}

describe("processing dialog", () => {
  it("offers transcription when the audio plan retains only text", async () => {
    const { rerender, props } = setup({
      audio: plan("audio", { consent_required: false, consent_state: "active" }),
    });
    await rerender({ node: { ...props.node, mime_type: "audio/wav" } });
    expect(await screen.findByRole("dialog", { name: "Transcribe" })).toBeTruthy();
    const run = screen.getByRole("button", { name: "Transcribe" });
    await waitFor(() => expect(run.hasAttribute("disabled")).toBe(false));
  });

  it.each(["unsupported_media_type", "photo_not_eligible"] as const)(
    "filters out %s profiles and starts on a local one",
    async (reason) => {
      vi.stubGlobal(
        "ResizeObserver",
        class {
          observe() {}
          unobserve() {}
          disconnect() {}
        },
      );
      Object.defineProperty(Element.prototype, "scrollIntoView", {
        configurable: true,
        value: vi.fn(),
      });
      setup({
        captions: plan("captions", { rendition_ineligible_reason: reason }),
        docling: plan("docling", { flow: [doclingHop] }),
        text: plan("text"),
      });
      expect(
        await screen.findByText("Runs on this computer. Nothing leaves Docbank."),
      ).toBeTruthy();
      const picker = screen.getByRole("combobox", { name: /Profile/ });
      await waitFor(() => expect(picker.hasAttribute("disabled")).toBe(false));
      expect(picker.textContent).toContain("text");
      await fireEvent.click(picker);
      const options = (await screen.findAllByRole("option")).map((option) =>
        option.textContent?.trim(),
      );
      expect(options).toEqual(["docling", "text"]);
    },
  );

  it("names a profile whose plan couldn't be built instead of dropping it silently", async () => {
    setup(
      { docling: plan("docling", { flow: [doclingHop] }), text: plan("text") },
      undefined,
      [],
      ["docling"],
    );
    expect(await screen.findByText(/Couldn't check docling/)).toBeTruthy();
    expect(screen.queryByText(/Couldn't check text/)).toBeNull();
  });

  it("says when no profile handles the file type", async () => {
    setup({
      captions: plan("captions", { rendition_ineligible_reason: "unsupported_media_type" }),
    });
    const line = await screen.findByText(/No processing profile handles this file type/);
    expect(within(line).getByRole("link", { name: "Set one up" }).getAttribute("href")).toBe(
      "https://docbank.ai/docs/configuration/",
    );
    expect(screen.queryByRole("button", { name: "Extract text" })).toBeNull();
  });

  it("requires consent before a profile's first run and not after", async () => {
    const view = setup({ text: plan("text") });
    const run = await screen.findByRole("button", { name: "Extract text" });
    expect(run.hasAttribute("disabled")).toBe(true);
    await fireEvent.click(
      screen.getByRole("checkbox", { name: "Allow “text” to process documents in this vault" }),
    );
    await waitFor(() => expect(run.hasAttribute("disabled")).toBe(false));
    await fireEvent.click(run);
    expect(await screen.findByText("Text extracted.")).toBeTruthy();
    expect(jobRequests(view.fetchMock).map((request) => request.consent)).toEqual([true]);
    await fireEvent.click(screen.getByRole("button", { name: "Read text" }));
    expect(view.props.onrendition).toHaveBeenCalledWith(job.attachment_id);
    expect(screen.queryByRole("checkbox")).toBeNull();
    await fireEvent.click(screen.getByRole("button", { name: "Extract text" }));
    await waitFor(() => expect(jobRequests(view.fetchMock)).toHaveLength(2));
    expect(jobRequests(view.fetchMock)[1].consent).toBe(false);
  });

  it.each([["source_bytes_exceeded", "This file is too large for this profile."]] as const)(
    "blocks a run the file can't take and says why: %s",
    async (reason, sentence) => {
      setup({ docling: plan("docling", { rendition_ineligible_reason: reason }) });
      expect(await screen.findByText(sentence)).toBeTruthy();
      expect(screen.queryByRole("checkbox")).toBeNull();
      expect(screen.getByRole("button", { name: "Extract text" }).hasAttribute("disabled")).toBe(
        true,
      );
    },
  );

  it("shows the character count before sending an oversized Word file", async () => {
    setup({
      docling: plan("docling", {
        rendition_ineligible_reason: "document_chars_exceeded",
        failure_characters: 120000,
        failure_character_limit: 100000,
      }),
    });
    expect(
      await screen.findByText(/The text is 120,000 characters. This profile allows 100,000/),
    ).toBeTruthy();
    expect(screen.getByRole("button", { name: "Extract text" }).hasAttribute("disabled")).toBe(
      true,
    );
  });

  it("requires separate approval for external Office resources even with provider consent", async () => {
    const view = setup(
      { docling: plan("docling", { rendition_ineligible_reason: "office_external_reference" }) },
      undefined,
      ["docling"],
    );
    const box = await screen.findByRole("checkbox", {
      name: /external references for this run only/,
    });
    expect(screen.getByText(/may contact external sites/)).toBeTruthy();
    expect(screen.getByRole("button", { name: "Extract text" }).hasAttribute("disabled")).toBe(
      true,
    );
    await fireEvent.click(box);
    await fireEvent.click(await enabledRun());
    expect(await screen.findByText("Text extracted.")).toBeTruthy();
    expect(jobRequests(view.fetchMock)).toMatchObject([
      { consent: false, allow_office_external_references: true },
    ]);
    expect(screen.queryByRole("checkbox")).toBeNull();
  });

  it("unlocks a PDF after a wrong password and asks for consent", async () => {
    let attempts = 0;
    const view = setup(
      { docling: plan("docling", { rendition_ineligible_reason: "pdf_password_required" }) },
      async () => {
        attempts++;
        if (attempts === 1)
          return Response.json(
            { code: "pdf_password_incorrect", detail: "That password doesn't open this PDF." },
            { status: 422 },
          );
        return completed();
      },
    );
    const input = await screen.findByLabelText("PDF password");
    const run = screen.getByRole("button", { name: "Extract text" });
    expect(run.hasAttribute("disabled")).toBe(true);
    await fireEvent.input(input, { target: { value: "wrong" } });
    await fireEvent.click(screen.getByRole("checkbox"));
    await fireEvent.click(run);
    expect(await screen.findByText("That password doesn't open this PDF.")).toBeTruthy();
    expect((input as HTMLInputElement).value).toBe("wrong");
    await fireEvent.input(input, { target: { value: "open" } });
    await fireEvent.click(run);
    expect(await screen.findByText("Text extracted.")).toBeTruthy();
    expect(screen.queryByLabelText("PDF password")).toBeNull();
    expect(screen.queryByText("This PDF is locked. Enter its password to continue.")).toBeNull();
    expect(jobRequests(view.fetchMock)).toMatchObject([
      { pdf_password: "wrong" },
      { pdf_password: "open" },
    ]);
  });

  it("explains a refusal found after unlocking", async () => {
    const plans = {
      docling: plan("docling", {
        rendition_ineligible_reason: "pdf_password_required",
        consent_required: false,
        consent_state: "active",
      }),
    };
    setup(plans, async () => {
      return Response.json(
        {
          code: "rendition_source_ineligible",
          rendition_ineligible_reason: "semantic_units_exceeded",
          detail:
            "source is not eligible for the rendition profile; see the plan's rendition_ineligible_reason",
        },
        { status: 422 },
      );
    });
    await fireEvent.input(await screen.findByLabelText("PDF password"), {
      target: { value: "open" },
    });
    await fireEvent.click(await enabledRun());
    expect(
      await screen.findByText("This file has more pages than this profile allows."),
    ).toBeTruthy();
    expect(screen.queryByLabelText("PDF password")).toBeNull();
    expect(screen.getByRole("button", { name: "Extract text" }).hasAttribute("disabled")).toBe(
      true,
    );
  });

  it("doesn't ask for a password when reopened with the text already extracted", async () => {
    let finish!: (state: string) => void;
    setup(
      { docling: plan("docling", { rendition_ineligible_reason: "pdf_password_required" }) },
      undefined,
      [],
      [],
      new Promise<string>((resolve) => {
        finish = resolve;
      }),
    );
    await screen.findByRole("button", { name: "Extract text" });
    expect(screen.queryByLabelText("PDF password")).toBeNull();
    finish("complete");
    expect(await screen.findByText("Done for this version.")).toBeTruthy();
    await waitFor(() =>
      expect(
        screen
          .getByText("Revoke all processing permissions")
          .closest("button")!
          .hasAttribute("disabled"),
      ).toBe(false),
    );
    expect(screen.queryByLabelText("PDF password")).toBeNull();
    expect(screen.queryByText("This PDF is locked. Enter its password to continue.")).toBeNull();
    expect(screen.queryByRole("checkbox")).toBeNull();
  });

  it.each([
    [
      "provider_task_failed",
      {},
      "Failed: The worker couldn't process this file.",
      "Check the worker's backend key and make sure Docling is running. If you change the key, restart the worker with the same job storage directory. Then select Extract text or Transcribe on the file.",
    ],
    [
      "provider_authentication",
      {},
      "Failed: The provider rejected the API key.",
      "Correct the key, then run docbank daemon restart. Then reopen the web app (run docbank web, or sign in again if you use an API key) and select Extract text or Transcribe on the file.",
    ],
    [
      "unsupported_input",
      {},
      "Failed: The provider doesn't accept this file type.",
      "Convert the file, then select Extract text or Transcribe on the file.",
    ],
    [
      "provider_rejected",
      {},
      "Failed: The provider refused this file.",
      "Check the provider's size and page limits, then select Extract text or Transcribe on the file.",
    ],
    [
      "document_chars_exceeded",
      { failure_characters: 131900, failure_character_limit: 100000 },
      "Failed: The text is 131,900 characters. This profile allows 100,000.",
      "Raise max_document_chars (audio and video must also fit max_transcript_chars), then run docbank daemon restart. If it prints fingerprints, copy them into the rendition profile it names and repeat until it starts. Then reopen the web app (run docbank web, or sign in again if you use an API key) and select Extract text or Transcribe on the file.",
    ],
  ])("says how to fix %s", async (code, sizes, what, remedy) => {
    setup(
      { worker: plan("worker", { consent_required: false, consent_state: "active" }) },
      async () =>
        new Response(
          `${JSON.stringify({ sequence: 1, type: "job", job })}\n${JSON.stringify({
            sequence: 2,
            type: "status",
            status: {
              job_id: job.id,
              state: "failed",
              phase: "failed",
              failure_code: code,
              ...sizes,
              embedding_job_ids: [],
              completed_bindings: 0,
            },
            terminal: true,
          })}\n`,
          { headers: { "Content-Type": "application/x-ndjson" } },
        ),
    );
    await fireEvent.click(await enabledRun());
    expect(await screen.findByText(what)).toBeTruthy();
    expect(screen.getByText(remedy)).toBeTruthy();
  });

  it("shows an already failed over-limit file like a fresh failure", async () => {
    setup(
      { worker: plan("worker", { consent_required: false, consent_state: "active" }) },
      async () =>
        Response.json(
          {
            code: "rendition_failed",
            detail: "the text is 131900 characters and this profile's character limit is 100000",
            failure_characters: 131900,
            failure_character_limit: 100000,
          },
          { status: 422 },
        ),
    );
    await fireEvent.click(await enabledRun());
    expect(
      await screen.findByText(
        "Failed: The text is 131,900 characters. This profile allows 100,000.",
      ),
    ).toBeTruthy();
    expect(screen.getByText(/^Raise max_document_chars /)).toBeTruthy();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("keeps the job after a truncated status stream", async () => {
    let stream!: ReadableStreamDefaultController<Uint8Array>;
    const body = new ReadableStream<Uint8Array>({
      start(controller) {
        stream = controller;
      },
    });
    setup(
      { text: plan("text", { consent_required: false, consent_state: "active" }) },
      async () => new Response(body, { headers: { "Content-Type": "application/x-ndjson" } }),
    );
    await fireEvent.click(await enabledRun());
    stream.enqueue(
      new TextEncoder().encode(`${JSON.stringify({ sequence: 1, type: "job", job })}\n`),
    );
    stream.close();
    expect(await screen.findByRole("alert")).toHaveProperty(
      "textContent",
      "The processing stream did not end after its terminal status.",
    );
    expect(screen.getByText("Running in the background.")).toBeTruthy();
    await fireEvent.click(screen.getByText("Details"));
    expect(screen.getByRole("button", { name: /^Copy Job ID:/ }).textContent).toContain(job.id);
  });

  it("ignores a run that finishes after the dialog closes", async () => {
    const start = vi.spyOn(processingAPI, "startProcessing");
    let finish!: (response: Response) => void;
    const view = setup(
      { text: plan("text", { consent_required: false, consent_state: "active" }) },
      () =>
        new Promise<Response>((resolve) => {
          finish = resolve;
        }),
    );
    await fireEvent.click(await enabledRun());
    await waitFor(() => expect(finish).toBeTypeOf("function"));
    view.unmount();
    await act(async () => {
      finish(Response.json({ detail: "Session expired" }, { status: 401 }));
      await start.mock.results[0]!.value.catch(() => {});
    });
    expect(view.props.onauthfailure).not.toHaveBeenCalled();
    expect(view.props.onclose).not.toHaveBeenCalled();
  });

  it.each([
    ["Not yet allowed", false],
    ["Revoked", true],
  ])("revokes every grant from Details and shows %s", async (permission, reloadFails) => {
    const view = setup({ text: plan("text") });
    await fireEvent.click(await screen.findByRole("checkbox"));
    await fireEvent.click(await enabledRun());
    await fireEvent.click(await screen.findByText("Details"));
    expect(await screen.findByText("Allowed")).toBeTruthy();
    expect(screen.getByRole("button", { name: /^Copy Plan ID:/ }).textContent).toContain(
      "f".repeat(64),
    );
    if (reloadFails) {
      const serve = view.fetchMock.getMockImplementation()!;
      view.fetchMock.mockImplementation(async (input, init) => {
        if (input === "/api/v1/processing/profiles") throw new TypeError("connection dropped");
        return serve(input, init);
      });
    }
    await fireEvent.click(
      screen.getByRole("button", { name: "Revoke all processing permissions" }),
    );
    expect(await screen.findByText(permission)).toBeTruthy();
    // The earlier consent must not carry over to a new run.
    expect((screen.getByRole("checkbox") as HTMLInputElement).checked).toBe(false);
    expect(screen.getByRole("button", { name: "Extract text" })).toHaveProperty("disabled", true);
    expect(screen.queryByText("Allowed")).toBeNull();
  });

  it("hands an expired session to the app", async () => {
    vi.spyOn(globalThis, "fetch").mockResolvedValue(
      Response.json({ detail: "Session expired" }, { status: 401 }),
    );
    const onclose = vi.fn(),
      onauthfailure = vi.fn();
    render(ProcessingDialog, {
      session: "short-lived",
      node: {
        id: 42,
        name: "report.txt",
        kind: "file",
        current_version_id: versionID,
        size: 64,
        revision: 1,
        created_at: "",
        modified_at: "",
      },
      path: "/Reports/report.txt",
      onclose,
      onauthfailure,
      onrendition: vi.fn(),
    });
    await waitFor(() => expect(onauthfailure).toHaveBeenCalledOnce());
    expect(onclose).toHaveBeenCalledOnce();
  });
});
