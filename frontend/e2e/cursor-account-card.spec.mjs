import { expect, test } from "@playwright/test";
import { basePreviewConfig, seedPreviewTestPlan, TEST_PLAN_KEY } from "./helpers.mjs";

const previewAccounts = [
  { id: "account-a", email: "a@example.test", authIdHint: "auth-a", tags: ["工作"], isCurrent: true },
  { id: "account-b", email: "b@example.test", authIdHint: "auth-b", tags: [], isCurrent: false },
];

test("账户面板可选择账户并在确认后请求切换", async ({ page }) => {
  await seedPreviewTestPlan(page, { cursorAccounts: previewAccounts }, basePreviewConfig());
  // 账号管理已拆到控制中心，首页不再渲染账号卡
  await page.goto("/control-center?tab=accounts");
  await expect(page.getByText("a@example.test")).toBeVisible();
  await page.getByRole("button", { name: "Switch to Cursor" }).nth(1).click();
  const backup = page.getByRole("dialog", { name: "Back up Cursor state?" });
  await expect(backup).toBeVisible();
  await backup.getByRole("button", { name: "Back up and switch" }).click();
  const dialog = page.getByRole("dialog", { name: "Switch Cursor account" });
  await expect(dialog).toBeVisible();
  await dialog.getByRole("button", { name: "Close and switch" }).click();
  await expect(page.getByText("Switched and restarted Cursor")).toBeVisible();
});

test("控制中心非法标签回落到账号页", async ({ page }) => {
  await seedPreviewTestPlan(page, { cursorAccounts: previewAccounts }, basePreviewConfig());
  await page.goto("/control-center?tab=not-a-tab");
  await expect(page.getByRole("tab", { name: "账号" })).toHaveAttribute("aria-selected", "true");
  await expect(page.getByText("a@example.test")).toBeVisible();
});

test("控制中心请求实验室可以对比结构且不展示原文", async ({ page }) => {
  await seedPreviewTestPlan(page, { cursorAccounts: previewAccounts }, basePreviewConfig());
  await page.goto("/control-center?tab=request-lab");
  await expect(page.getByRole("heading", { name: "官方镜像" })).toBeVisible();
  await page.getByRole("button", { name: /gpt-test/ }).first().click();
  await page.getByRole("button", { name: /gpt-test/ }).nth(1).click();
  await page.getByRole("button", { name: "对比结构" }).click();
  await expect(page.getByText("/messages/count")).toBeVisible();
  await expect(page.getByText("sk-")).toHaveCount(0);
});

async function openKeyDialog(page, index) {
  await page.getByRole("button", { name: "More", exact: true }).and(page.locator("button")).nth(index).click();
  await page.getByRole("menuitem", { name: "API keys", exact: true }).click();
  return page.getByRole("dialog", { name: "API keys", exact: true });
}

function recordedCalls(page) {
  return page.evaluate(() => JSON.parse(localStorage.getItem("cursor-byok.browser-preview.calls") || "[]"));
}

function expectNoKeyCreationOrLogin(calls) {
  const names = calls.map(({ name }) => name);
  for (const name of ["CreateCursorAccountApiKey", "BeginCursorAccountLogin", "StartCursorAccountLogin"]) {
    expect(names).not.toContain(name);
  }
}

for (const credentialType of ["api_key", "oauth"]) {
  test(`syncs a saved ${credentialType} account even without access to the key list`, async ({ page }) => {
    const accounts = [previewAccounts[0], { ...previewAccounts[1], credentialType }];
    await seedPreviewTestPlan(page, { cursorAccounts: accounts, cursorKeyListFailure: true, recordCalls: true }, basePreviewConfig());
    await page.goto("/control-center?tab=accounts");
    const dialog = await openKeyDialog(page, 1);
    if (credentialType === "api_key") {
      await expect(dialog.getByRole("button", { name: "Create key" })).toHaveCount(0);
    } else {
      await expect(dialog.getByText(/Key list unavailable/u)).toBeVisible();
      await expect(dialog.getByText("No API keys on this account yet.")).toHaveCount(0);
    }
    await dialog.getByRole("button", { name: "Sync models" }).click();
    await expect(dialog).toHaveCount(0);
    await expect.poll(async () => (await recordedCalls(page)).filter(c => c.name === "SyncCursorAccountModels").map(c => c.args[0]))
      .toEqual([expect.objectContaining({ accountId: "account-b", mode: "merge" })]);
    const calls = await recordedCalls(page);
    expectNoKeyCreationOrLogin(calls);
    expect(calls.filter(c => c.name === "ListCursorAccountApiKeys").map(c => c.args))
      .toEqual(credentialType === "api_key" ? [] : [["account-b"]]);
    expect(calls.map(c => c.name)).not.toContain("SetCurrentCursorAccount");
  });
}

for (const [prefix, fromCard] of [["grok_", false], ["crsr_", true]]) {
  test(`imports an existing ${prefix} key without issuing a credential`, async ({ page }) => {
    const plan = { cursorAccounts: fromCard ? previewAccounts : [], recordCalls: true };
    // On the first-run path, simulate a sync failure *after* the key has been saved.
    await seedPreviewTestPlan(page, { ...plan, cursorModelSyncFailure: !fromCard }, basePreviewConfig());
    await page.goto("/control-center?tab=accounts");
    const openImport = async () => {
      if (fromCard) {
        const dialog = await openKeyDialog(page, 0);
        // Older accounts without a credential type keep the ordinary key manager.
        await expect(dialog.getByRole("button", { name: "Create key" })).toBeVisible();
        await dialog.getByRole("button", { name: "Use an existing API key" }).click();
      } else {
        await page.getByRole("button", { name: "Add account", exact: true }).and(page.locator("button")).click();
        await page.getByRole("menuitem", { name: "Use an existing API key" }).click();
      }
    };
    await openImport();
    const form = page.getByRole("dialog", { name: "Use an existing API key" });
    const input = form.getByLabel("Existing API key", { exact: true });
    const submit = form.getByRole("button", { name: "Import", exact: true });
    await expect(input).toHaveAttribute("type", "password");
    await input.fill(`${prefix}...1234`);
    await expect(submit).toBeDisabled();
    await input.press("Enter");
    await expect(form.getByRole("alert")).toBeVisible();
    expect((await recordedCalls(page)).filter(c => c.name === "ImportCursorAccount")).toEqual([]);
    await form.getByRole("button", { name: "Cancel" }).click();
    await openImport();
    await expect(input).toHaveValue("");
    const key = `${prefix}example_for_preview_only`;
    await input.fill(key);
    await submit.click();
    await expect(form).toHaveCount(0);
    await expect(page.getByText("token@preview.test", { exact: true })).toBeVisible();
    if (!fromCard) {
      await expect(page.getByText(/The import was saved, but models did not sync/u)).toBeVisible();
      await page.evaluate(([k, v]) => localStorage.setItem(k, JSON.stringify(v)), [TEST_PLAN_KEY, plan]);
      await page.getByRole("button", { name: "Sync models", exact: true }).click();
      await expect(page.getByText(/Synced 4 model/u)).toBeVisible();
    }
    const calls = await recordedCalls(page);
    expectNoKeyCreationOrLogin(calls);
    expect(calls.filter(c => c.name === "ImportCursorAccount").map(c => c.args)).toEqual([[{ mode: "token" }]]);
    const syncs = calls.filter(c => c.name === "SyncCursorAccountModels");
    expect(syncs).toHaveLength(fromCard ? 1 : 2);
    for (const sync of syncs) expect(sync.args[0]).toMatchObject({ accountId: "preview-token", mode: "merge" });
    expect(JSON.stringify(calls)).not.toContain(key);
  });
}
