import { type Page } from "@playwright/test";

import { test, expect } from "../fixtures";

// Flow 16: the pool wizard fits narrow viewports (RUN-328).
// At 360px the page header used to be wider than the viewport, which widened
// the layout viewport and, with it, the viewport-relative dialog. Every wizard
// step must stay inside the viewport with no horizontal scroll, on the page
// or inside the dialog.
const NARROW = { width: 360, height: 740 };

async function expectFitsViewport(page: Page) {
  const dialog = page.locator('[data-slot="dialog-content"]');
  await expect(dialog).toBeVisible();
  const m = await page.evaluate(() => {
    const d = document.querySelector('[data-slot="dialog-content"]')!;
    const box = d.getBoundingClientRect();
    const root = document.documentElement;
    return {
      pageScroll: root.scrollWidth,
      pageClient: root.clientWidth,
      dialogScroll: d.scrollWidth,
      dialogClient: d.clientWidth,
      left: box.left,
      right: box.right,
    };
  });
  // Guard: the narrow viewport must actually be applied.
  expect(m.pageClient).toBe(NARROW.width);
  expect(m.pageScroll).toBeLessThanOrEqual(m.pageClient);
  expect(m.dialogScroll).toBeLessThanOrEqual(m.dialogClient);
  expect(m.left).toBeGreaterThanOrEqual(0);
  expect(m.right).toBeLessThanOrEqual(NARROW.width);
}

test.describe("Flow 16: Pool wizard at a narrow viewport", () => {
  test("edit wizard fits 360px on every step", async ({ onboardedPage: page }) => {
    await page.setViewportSize(NARROW);
    await page.goto("/pools");
    await page.getByRole("button", { name: "Edit pool default-pool" }).click();
    await expect(page.getByText("Edit Runner Pool")).toBeVisible();
    await expectFitsViewport(page);

    await page.getByRole("button", { name: /Continue to Scope & Targets/i }).click();
    await expect(page.getByText(/Selected Targets/i)).toBeVisible();
    await expectFitsViewport(page);

    await page.getByRole("button", { name: /Continue to Specifications/i }).click();
    await expect(page.getByLabel("Min Idle Warm Runners")).toBeVisible();
    await expectFitsViewport(page);

    await page.getByRole("button", { name: /Review & Confirm/i }).click();
    await expect(page.getByText(/Changed Fields|Review & Confirmation/i).first()).toBeVisible();
    await expectFitsViewport(page);
  });

  test("create wizard fits 360px", async ({ authedPage: page }) => {
    await page.setViewportSize(NARROW);
    await page.goto("/pools");
    await page.getByRole("button", { name: /Add Runner Pool/i }).click();
    await expect(page.getByText("Create Runner Pool Wizard")).toBeVisible();
    await expectFitsViewport(page);
  });
});
