const { test, expect } = require('@playwright/test');
const AxeBuilder = require('@axe-core/playwright').default;
const path = require('path');

test('kiosk core navigation, search, and accessible interaction', async ({ page }) => {
  await page.goto('/');
  await expect(page.locator('#nav-title')).toBeVisible();
  await expect(page.locator('#btn-add-event:visible, #btn-mobile-fab-add:visible')).toBeVisible();

  const search = page.getByRole('searchbox', { name: 'Search visible events' });
  await search.fill('soccer');
  await expect(search).toHaveValue('soccer');

  await page.locator('[data-view="week"]:visible').click();
  await expect(page.locator('#week-view-container')).toBeVisible();

  const results = await new AxeBuilder({ page })
    .analyze();
  expect(results.violations).toEqual([]);
});

test('login visual shell remains stable', async ({ page }) => {
  await page.goto('/login');
  await expect(page.getByRole('heading', { name: /admin/i })).toBeVisible();
  await expect(page).toHaveScreenshot('admin-login.png', {
    animations: 'disabled',
    stylePath: path.join(__dirname, 'screenshot.css'),
    maxDiffPixelRatio: 0.05
  });
});

test('mobile kiosk exposes thumb navigation and explicit connectivity', async ({ page }, testInfo) => {
  test.skip(testInfo.project.name !== 'mobile-chromium', 'mobile-only check');
  await page.goto('/');
  await expect(page.getByRole('navigation', { name: 'Mobile Navigation' })).toBeVisible();
  await expect(page.locator('#status-badge')).toBeVisible();
});

for (const theme of ['light', 'dark']) {
  test('home board in ' + theme + ' mode', async ({ page }, testInfo) => {
    const phone = testInfo.project.name === 'mobile-chromium';
    await page.setViewportSize(phone ? { width: 390, height: 844 } : { width: 1024, height: 768 });
    const errors = [];
    page.on('pageerror', error => errors.push(error.name));
    await page.goto('/?view=hybrid');
    await page.evaluate(value => { document.documentElement.dataset.theme = value; }, theme);
    await expect(page.locator('.day-target')).toHaveCount(42);
    await expect(page.locator('#rail-today-badge')).not.toHaveText('…');
    const axe = new AxeBuilder({ page });
    expect((await axe.analyze()).violations).toEqual([]);
    const smallTargets = await page.locator('header button, header a, main button, main input, main [role="button"], nav button, #btn-mobile-fab-add')
      .evaluateAll(nodes => nodes.filter(node => node.offsetWidth && (node.offsetWidth < 44 || node.offsetHeight < 44))
        .map(node => node.id || node.className));
    expect(smallTargets).toEqual([]);
    await page.locator(phone ? '#day-preview' : '#btn-view-today').click();
    await expect(page.locator('.home-actions')).toBeVisible();
    await expect(page.locator('#today-hero-sub')).not.toHaveText('Checking the calendar…');
    expect((await new AxeBuilder({ page }).analyze()).violations).toEqual([]);
    await page.getByRole('button', { name: '+ Chore', exact: true }).click();
    await expect(page.locator('#event-title')).toHaveValue('Chore: ');
    expect(errors).toEqual([]);
  });
}

test('calm home os bento command grid, demo mode, member filter, and responsive matrix', async ({ page }, testInfo) => {
  test.skip(testInfo.project.name !== 'desktop-chromium', 'matrix runs once on desktop chromium');

  const viewports = [
    { name: 'phone-390', width: 390, height: 844 },
    { name: 'tablet-768', width: 768, height: 1024 },
    { name: 'wall-1024', width: 1024, height: 768 },
    { name: 'desktop-1440', width: 1440, height: 900 }
  ];

  await page.goto('/?view=today&demo=1');
  await expect(page.locator('#demo-data-badge')).toBeVisible();
  await expect(page.locator('#bento-conflict-pill')).toBeVisible();
  await expect(page.locator('.triage-item-card')).toHaveCount(2);
  await expect(page.locator('#chore-ring-pct')).toHaveText('50%');

  // Toggle a chore checkbox and verify live progress ring update
  await page.locator('.chore-row:not(.is-done)').first().click();
  await expect(page.locator('#chore-ring-pct')).toHaveText('75%');

  // One-tap Smart Inbox Triage: Turn into Task
  await page.locator('.triage-btn-task').first().click();
  await expect(page.locator('.triage-item-card')).toHaveCount(1);

  // Member filter spotlight
  await page.locator('#member-filter-pills button[data-member-id="demo-kids"]').click();
  await expect(page.locator('#member-filter-pills button[data-member-id="demo-kids"]')).toHaveAttribute('aria-pressed', 'true');
  await page.locator('#member-filter-pills button[data-member-id="all"]').click();

  for (const vp of viewports) {
    await page.setViewportSize({ width: vp.width, height: vp.height });
    for (const theme of ['light', 'dark']) {
      await page.evaluate(t => { document.documentElement.dataset.theme = t; }, theme);
      const overflow = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth);
      expect(overflow, `${vp.name} ${theme} horizontal overflow`).toBeLessThanOrEqual(0);
      const axeResults = await new AxeBuilder({ page }).analyze();
      expect(axeResults.violations, `${vp.name} ${theme} axe violations`).toEqual([]);
      const smallTargets = await page.locator('header button, header a, main button, main input, main [role="button"], nav button, #btn-mobile-fab-add')
        .evaluateAll(nodes => nodes.filter(node => node.offsetWidth && (node.offsetWidth < 44 || node.offsetHeight < 44))
          .map(node => node.id || node.className));
      expect(smallTargets, `${vp.name} ${theme} small tap targets`).toEqual([]);
    }
  }
});
