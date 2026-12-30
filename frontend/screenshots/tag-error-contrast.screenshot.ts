import { fixedTempDir, expect, test } from "./fixed-inputs";
import { mkdir, writeFile } from "node:fs/promises";
import path from "node:path";
import { photoFixture, repository } from "./photo-fixture.js";
import { expectReadableTones } from "./tone-contrast.js";

test("tag trigger border matches the field edge token", async ({ page }) => {
  await mkdir(path.join(repository, ".superpowers"), { recursive: true });
  const workspace = await fixedTempDir(path.join(repository, ".superpowers", "tag-border-"));
  const fixture = photoFixture(workspace);
  try {
    const source = path.join(workspace, "synthetic.txt");
    await writeFile(source, "Synthetic document\n");
    await fixture.run("add", source, "--dest", "/");
    await page.goto(await fixture.run("web", "--no-browser"));
    const trigger = page.getByRole("combobox", { name: /^Browse or filter by tag:/ });
    const geometry = await trigger.evaluate((element) => {
      const probe = document.createElement("div");
      probe.style.cssText =
        "position:absolute;visibility:hidden;border:var(--border-width) solid var(--edge-field, var(--border-control))";
      element.parentElement?.append(probe);
      const expected = getComputedStyle(probe);
      const actual = getComputedStyle(element);
      const result = [actual.borderTopColor, expected.borderTopColor];
      probe.remove();
      return result;
    });
    expect(geometry[0]).toBe(geometry[1]);
  } finally {
    await fixture.dispose();
  }
});

test("keeps tag errors readable in both themes", async ({ page }) => {
  await mkdir(path.join(repository, ".superpowers"), { recursive: true });
  const workspace = await fixedTempDir(path.join(repository, ".superpowers", "tag-error-"));
  const fixture = photoFixture(workspace);
  try {
    const source = path.join(workspace, "synthetic.txt");
    await writeFile(source, "Synthetic document\n");
    await fixture.run("add", source, "--dest", "/");
    await page.goto(await fixture.run("web", "--no-browser"));
    await page.getByRole("combobox", { name: /^Browse or filter by tag:/ }).click();
    await page.getByRole("button", { name: "Manage tags", exact: true }).click();
    const catalog = page.getByRole("dialog", { name: "Manage tag definitions" });
    const name = catalog.getByRole("textbox", { name: "New tag name" });
    await name.fill("reviewed");
    await catalog.getByRole("button", { name: "Create" }).click();
    await expect(catalog).toContainText("Created reviewed.");
    await name.fill("reviewed");
    await catalog.getByRole("button", { name: "Create" }).click();
    const error = catalog.getByRole("alert");
    await expect(error).toBeVisible();
    await expectReadableTones(page, [[error, "danger"]]);
    await catalog.getByRole("button", { name: "Done" }).click();
    await page.getByRole("cell", { name: "synthetic.txt", exact: true }).click();
    await page.getByRole("button", { name: "Add tag", exact: true }).click();
    const manage = page.getByRole("dialog", { name: "Manage tags for synthetic.txt" });
    await page.route("**/api/v1/nodes/*/tags/*", (route) =>
      route.fulfill({ status: 500, body: "Unavailable" }),
    );
    await manage.getByRole("combobox", { name: "Tag to assign" }).fill("reviewed");
    await manage.getByRole("option", { name: "reviewed (0)" }).click();
    const assignError = manage.getByRole("alert");
    await expect(assignError).toBeVisible();
    await expectReadableTones(page, [[assignError, "danger"]]);
  } finally {
    await fixture.dispose();
  }
});

test("Escape cancels a tag rename before it closes the tag catalog", async ({ page }) => {
  await mkdir(path.join(repository, ".superpowers"), { recursive: true });
  const workspace = await fixedTempDir(path.join(repository, ".superpowers", "tag-escape-"));
  const fixture = photoFixture(workspace);
  try {
    const source = path.join(workspace, "synthetic.txt");
    await writeFile(source, "Synthetic document\n");
    await fixture.run("add", source, "--dest", "/");
    await page.goto(await fixture.run("web", "--no-browser"));
    await page.getByRole("combobox", { name: /^Browse or filter by tag:/ }).click();
    await page.getByRole("button", { name: "Manage tags", exact: true }).click();
    const catalog = page.getByRole("dialog", { name: "Manage tag definitions" });
    await catalog.getByRole("textbox", { name: "New tag name" }).fill("reviewed");
    await catalog.getByRole("button", { name: "Create" }).click();
    const rename = catalog.getByRole("button", { name: "Rename tag reviewed" });
    const field = catalog.getByRole("textbox", { name: "Rename reviewed" });

    await rename.click();
    await expect(field).toBeFocused();
    await field.fill("unsaved");
    await page.keyboard.press("Escape");
    await expect(field).toBeHidden();
    await expect(catalog).toBeVisible();
    await expect(rename).toBeFocused();

    // The buttons beside the field belong to the same rename.
    await rename.click();
    await expect(field).toBeFocused();
    await page.keyboard.press("Tab");
    await expect(catalog.getByRole("button", { name: "Save renamed tag reviewed" })).toBeFocused();
    await page.keyboard.press("Escape");
    await expect(field).toBeHidden();
    await expect(rename).toBeFocused();

    await page.keyboard.press("Escape");
    await expect(catalog).toBeHidden();
  } finally {
    await fixture.dispose();
  }
});
