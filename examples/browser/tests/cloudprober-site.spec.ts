import { test, expect } from "@playwright/test";

const baseURL = `https://${process.env.target_name}`;

test.describe("Cloudprober Site", () => {
  test("homepage loads and navigates to docs", async ({ page }) => {
    await test.step("Load homepage", async () => {
      await page.goto(baseURL);
      await expect(page).toHaveTitle(/Cloudprober/);
    });

    await test.step("Navigate to overview", async () => {
      await page.locator(".btn-primary", { hasText: /get started/i }).click();
      await expect(page).toHaveURL(/\/docs\//);
    });
  });
});
