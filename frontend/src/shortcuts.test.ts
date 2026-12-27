import { afterEach, describe, expect, it } from "vite-plus/test";
import {
  cullKey,
  isAppShortcutSuppressed,
  isPhotoShortcutSuppressed,
  moveInspection,
} from "./shortcuts.js";

afterEach(() => {
  document.body.replaceChildren();
});

function keydown(target: Element, init: KeyboardEventInit = {}): KeyboardEvent {
  const event = new KeyboardEvent("keydown", {
    key: "j",
    bubbles: true,
    cancelable: true,
    ...init,
  });
  target.dispatchEvent(event);
  return event;
}

describe("application shortcut suppression", () => {
  it.each([
    ["input", "<input>"],
    ["textarea descendant", "<textarea><span></span></textarea>"],
    ["select", "<select></select>"],
    ["contenteditable descendant", '<div contenteditable="true"><span></span></div>'],
    ["button", "<button></button>"],
    ["link descendant", '<a href="/elsewhere"><span></span></a>'],
    ["checkbox role", '<div role="checkbox"><span></span></div>'],
    ["menu item", '<div role="menuitem"><span></span></div>'],
    ["combobox", '<div role="combobox"><span></span></div>'],
  ])("preserves native keyboard behavior for %s", (_name, markup) => {
    document.body.innerHTML = markup;
    const target = document.querySelector("span") ?? document.body.firstElementChild!;
    const event = keydown(target);

    expect(isAppShortcutSuppressed(event, false)).toBe(true);
  });

  it("suppresses prevented, composing, unavailable, and modal interactions", () => {
    const plain = document.body.appendChild(document.createElement("div"));

    const prevented = new KeyboardEvent("keydown", { key: "j", cancelable: true });
    prevented.preventDefault();
    expect(isAppShortcutSuppressed(prevented, false)).toBe(true);
    expect(
      isAppShortcutSuppressed(new KeyboardEvent("keydown", { key: "j", isComposing: true }), false),
    ).toBe(true);
    // Safari's key after composition ends.
    expect(
      isAppShortcutSuppressed(new KeyboardEvent("keydown", { key: "j", keyCode: 229 }), false),
    ).toBe(true);
    expect(isAppShortcutSuppressed(keydown(plain), true)).toBe(true);

    const dialog = document.body.appendChild(document.createElement("div"));
    dialog.setAttribute("role", "dialog");
    dialog.setAttribute("aria-modal", "true");
    expect(isAppShortcutSuppressed(keydown(plain), false)).toBe(true);
  });

  it("allows an unmodified shortcut from a noninteractive surface", () => {
    const surface = document.body.appendChild(document.createElement("div"));
    expect(isAppShortcutSuppressed(keydown(surface), false)).toBe(false);
  });
});

describe("loaded-page inspection", () => {
  const displayed = [{ id: 30 }, { id: 10 }, { id: 20 }];

  it("moves in displayed order without sorting IDs", () => {
    expect(moveInspection(displayed, 30, 1)).toEqual({ id: 10 });
    expect(moveInspection(displayed, 20, -1)).toEqual({ id: 10 });
  });

  it("stops and reports the first and last loaded boundaries", () => {
    expect(moveInspection(displayed, 30, -1)).toEqual({
      id: 30,
      boundary: "first",
    });
    expect(moveInspection(displayed, 20, 1)).toEqual({
      id: 20,
      boundary: "last",
    });
  });

  it("is safe for empty pages and missing inspection", () => {
    expect(moveInspection([], undefined, 1)).toEqual({ boundary: "empty" });
    expect(moveInspection(displayed, undefined, 1)).toEqual({ id: 30 });
    expect(moveInspection(displayed, 999, -1)).toEqual({ id: 20 });
  });
});

it.each([
  ['<div class="photo-loupe" role="dialog" aria-modal="true" tabindex="-1"></div>', false],
  [
    '<div class="photo-loupe" role="dialog" aria-modal="true" tabindex="-1"></div><div role="dialog" aria-modal="true"></div>',
    true,
  ],
  ["<button><span></span></button>", true],
  ['<div class="photo-cell"><input type="checkbox"></div>', false],
  ['<div class="photo-cell"><button><span></span></button></div>', false],
  ['<div class="photo-inspector"><button><span></span></button></div>', false],
  ['<div class="photo-loupe"><button><span></span></button></div>', false],
  ['<div class="photo-cell"><div role="menu"><button><span></span></button></div></div>', true],
  ["<input>", true],
  ["<textarea></textarea>", true],
  ["<select></select>", true],
  ['<div contenteditable="true"><span></span></div>', true],
  ['<div role="combobox"></div>', true],
])("suppresses photo metadata shortcuts for %s: %s", (markup, suppressed) => {
  document.body.innerHTML = markup;
  expect(
    isPhotoShortcutSuppressed(
      keydown(
        document.querySelector("span,input,textarea,select,[role=combobox]") ??
          document.body.firstElementChild!,
        { key: "0" },
      ),
    ),
  ).toBe(suppressed);
});

it("suppresses photo metadata shortcuts while an input method composes", () => {
  // Safari's key after composition ends.
  const surface = document.body.appendChild(document.createElement("div"));
  expect(isPhotoShortcutSuppressed(keydown(surface, { key: "0", keyCode: 229 }))).toBe(true);
});

it("maps Cull keys and leaves modifiers, native controls, and handled Enter alone", () => {
  const mappings: [string, string | number][] = [
    ["P", "pick"],
    ["4", 4],
    ["?", "help"],
    ["Enter", "keep-current"],
    ["h", "previous-stack"],
    ["l", "next-stack"],
    ["j", "next-frame"],
    ["k", "previous-frame"],
  ];
  for (const [key, action] of mappings)
    expect(cullKey(new KeyboardEvent("keydown", { key }))).toBe(action);
  const button = document.body.appendChild(document.createElement("button"));
  expect(cullKey(keydown(button, { key: "Enter" }))).toBeUndefined();
  const handled = new KeyboardEvent("keydown", { key: "Enter", cancelable: true });
  handled.preventDefault();
  expect(cullKey(handled)).toBeUndefined();
  for (const modifier of ["ctrlKey", "metaKey", "altKey", "repeat", "isComposing"])
    expect(cullKey(new KeyboardEvent("keydown", { key: "p", [modifier]: true }))).toBeUndefined();
  // Safari's key after composition ends.
  expect(cullKey(new KeyboardEvent("keydown", { key: "p", keyCode: 229 }))).toBeUndefined();
  expect(cullKey(new KeyboardEvent("keydown", { key: " " }))).toBeUndefined();
  const event = new KeyboardEvent("keydown", { key: "p" });
  Object.defineProperty(event, "target", { value: document.createElement("input") });
  expect(cullKey(event)).toBeUndefined();
});
