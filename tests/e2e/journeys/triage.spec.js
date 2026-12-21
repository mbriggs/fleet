import { test, expect } from '../support/fleet.js';

test('questions and Ops reviews remain separately reachable on phones', async ({ page, fleet }) => {
  const post = (url, body) => fleet.api(url, { method: 'POST', body });
  const { thread, session } = await post('/api/threads', { agent_id: 'nightly', body: 'Check dependencies' });
  await fleet.waitForRun(session.id);
  const url = `/api/threads/${thread.id}`;
  const { revision } = (await fleet.api(url)).thread;
  await post(`${url}/review`, { revision, action: 'recommend-dismiss', reason: 'Already fixed.' });
  await fleet.runToEnd('triage', ['parked']);
  const counts = '1 question · 1 Ops review';
  await expect(page.locator('#threadsAnnounce')).toContainText(counts);
  await page.setViewportSize({ width: 390, height: 844 });
  await page.locator('#threadMore').selectOption('reviewed');
  await expect(page.locator('.ops-line')).toContainText('Already fixed.');
  await page.locator('#crumbAgents').click();
  await expect(page.locator('#boardAnnounce')).toContainText(counts);
  for (const width of [320, 360, 430, 721, 800, 1151, 390]) {
    await page.setViewportSize({ width, height: 844 });
    for (const selector of ['#navMemory', '.directory-toggle', '#reviewAlert', '#crumbAlert']) {
      await page.locator(selector).click({ trial: true, timeout: 2000 });
    }
    expect(await page.evaluate(() => document.documentElement.scrollWidth), `width ${width}`).toBe(width);
  }
  await page.locator('#navMemory').click();
  await expect(page.locator('#view-memory')).toBeVisible();
  await page.locator('#reviewAlert').click();
  await expect(page.locator('.ops-line')).toBeInViewport();
  await page.locator('#crumbAlert').click();
  await expect(page.locator('#threadsGateStack')).toBeInViewport();
});

test('unavailable data prevents an all-clear until Retry succeeds', async ({ page }) => {
  await page.route('**/api/work', route => route.abort());
  await page.reload();
  await expect(page.locator('#threadsAnnounceText')).toHaveText('Status incomplete');
  await page.locator('#crumbAgents').click();
  await expect(page.locator('#announceText')).toHaveText('Status incomplete');
  const warning = page.locator('.refresh-warning:visible');
  await expect(warning).toContainText('work and coverage');
  await page.unroute('**/api/work');
  await warning.getByText('Retry').click();
  await expect(warning).toHaveCount(0);
  await expect(page.locator('#announceText')).not.toHaveText('Status incomplete');
});

test('a partial refresh keeps the last known thread and marks it stale', async ({ page, fleet }) => {
  const { session } = await fleet.api('/api/threads', {
    method: 'POST', body: { agent_id: 'nightly', body: 'Check the release' },
  });
  await fleet.waitForRun(session.id);
  const row = page.locator('.thread-row');
  await expect(row).toContainText('Check the release');
  await page.route('**/api/threads?**', route => route.abort());
  await fleet.runToEnd('perf-check');
  await expect(page.locator('.refresh-warning:visible')).toContainText('Could not refresh threads. Last complete update');
  await expect(row).toContainText('Check the release');
});

test('session failures and tripped routines count as monitor alerts across views', async ({ page, fleet }) => {
  await fleet.runToEnd('infra-check');
  await expect(page.locator('#threadsAnnounceText')).toHaveText('1 monitor alert');
  const agents = await fleet.api('/api/agents');
  agents.find(a => a.name === 'nightly').routines = [{ name: 'check', circuit_tripped: true }];
  await page.route('**/api/agents', route => route.fulfill({ json: agents }));
  await page.reload();
  await expect(page.locator('#threadsAnnounceText')).toHaveText('2 monitor alerts');
  await expect(page.locator('#attentionStrip summary')).toContainText('nightly');
  await page.locator('#navMemory').click();
  await expect(page.locator('#crumbAgents')).toHaveAccessibleName(/2 monitor alerts/);
});
