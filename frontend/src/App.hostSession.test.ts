import { afterEach, beforeEach, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen } from "@testing-library/svelte";
import App from "./App.svelte";
import { root } from "./version-test-fixtures.js";

const vaultUUID = "22222222-2222-4222-8222-abcdef012345";
const configRev = "a".repeat(64);
const workProvider = {
  name: "work",
  origin: "https://vaults.example.org",
  browser_origin: "https://app.example.org",
  config_revision: configRev,
};

function stubResizeObserver() {
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
}

let hostedRefused = false;

beforeEach(() => {
  hostedRefused = false;
  stubResizeObserver();
  vi.stubGlobal("__KENN_EMBEDDED_KENN_LINKS__", true);
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
    const url = input instanceof Request ? input.url : String(input);
    if (url === "/api/daemon/web-auth") return Response.json({ enabled: true });
    if (url === "/api/daemon/web-auth/login")
      return Response.json({
        enabled: true,
        session: { token: "signed-in", upload_secret: "proof" },
      });
    if (url.endsWith("/api/v1/path?path=%2F")) return Response.json(root);
    if (hostedRefused && url.startsWith("/api/v1/providers"))
      return Response.json(
        {
          title: "Forbidden",
          status: 403,
          code: "hosted_browser_disabled",
          detail: "Hosted vaults are only available from the local browser session",
        },
        { status: 403, headers: { "Content-Type": "application/problem+json" } },
      );
    if (url === "/api/v1/providers") return Response.json({ providers: [workProvider] });
    if (url === "/api/v1/providers/work/vaults")
      return Response.json({
        provider: "work",
        config_revision: configRev,
        enabled: true,
        can_create: true,
        vaults: [{ id: vaultUUID, name: "Team Vault" }],
      });
    if (url.includes("/children"))
      return Response.json({ directory: root, items: [], total: 0, limit: 1000, offset: 0 });
    return Response.json({ items: [], total: 0, limit: 1000, offset: 0 });
  });
});

afterEach(() => {
  cleanup();
  history.replaceState(null, "", "/");
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

it("offers no Lock web session in a host-embedded tab signed in by a fragment session", async () => {
  history.replaceState(null, "", "/#web_session=synthetic&web_upload_secret=proof");
  render(App);
  await screen.findByRole("button", { name: "Photos" });
  expect(screen.queryByRole("button", { name: "Lock web session" })).toBeNull();
});

it("keeps Lock web session in a themed host that does not mark an embedded view", async () => {
  vi.unstubAllGlobals();
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  vi.stubGlobal("__KIT_UI_HOST_THEME__", "quiet");
  history.replaceState(null, "", "/#web_session=synthetic&web_upload_secret=proof");
  render(App);
  await screen.findByRole("button", { name: "Photos" });
  expect(screen.getByRole("button", { name: "Lock web session" })).toBeTruthy();
});

it("keeps Lock web session on the hosted vault page outside a marked host view", async () => {
  vi.unstubAllGlobals();
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  history.replaceState(
    null,
    "",
    `/vaults/work/${vaultUUID}#web_session=synthetic&web_upload_secret=proof`,
  );
  render(App);
  await screen.findByRole("button", { name: "Switch vault. Current vault: Team Vault" });
  expect(screen.getByRole("button", { name: "Lock web session" })).toBeTruthy();
});

it("keeps Sign out for a key sign-in in a host-embedded tab", async () => {
  render(App);
  await fireEvent.input(await screen.findByLabelText("API key"), {
    target: { value: "synthetic-key" },
  });
  await fireEvent.click(screen.getByRole("button", { name: "Sign in" }));
  await fireEvent.click(await screen.findByRole("button", { name: "Sign out" }));
  expect(await screen.findByLabelText("API key")).toBeTruthy();
});

it("keeps Sign out on the hosted refusal page for a key sign-in in a host-embedded tab", async () => {
  hostedRefused = true;
  history.replaceState(null, "", `/vaults/work/${vaultUUID}`);
  render(App);
  await fireEvent.input(await screen.findByLabelText("API key"), {
    target: { value: "synthetic-key" },
  });
  await fireEvent.click(screen.getByRole("button", { name: "Sign in" }));
  await screen.findByText("Hosted vaults unavailable here");
  expect(screen.queryByRole("button", { name: "Lock web session" })).toBeNull();
  await fireEvent.click(await screen.findByRole("button", { name: "Sign out" }));
  expect(await screen.findByLabelText("API key")).toBeTruthy();
});
