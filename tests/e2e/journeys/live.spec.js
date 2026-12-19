import { test, expect, agentRow, session, openAgent, openMonitors } from '../support/fleet.js';

// Live updates and connection health. Browsers allow six HTTP/1.1 connections per host; a
// long-lived event stream per tab used to eat that pool, so pages hung on "Loading…".
test.describe('Live updates', () => {
  test('a dozen open tabs each load an agent and each get live updates', async ({ page, context, fleet }) => {
    await openMonitors(page, fleet);
    const tabs = [page];
    for (let i = 0; i < 11; i++) {
      const tab = await context.newPage();
      await tab.goto(`${fleet.baseURL}/#/agents/perf-check`);
      tabs.push(tab);
    }
    for (const tab of tabs.slice(1)) await expect(tab.locator('.conv-empty')).toContainText('No conversation yet');

    const run = await fleet.runToEnd('perf-check');
    for (const tab of tabs.slice(1)) {
      await expect(session(tab, run.id).locator('.msg.from-agent .bubble').last()).toContainText('p95 steady at 118ms');
    }
    await expect(agentRow(page, 'perf-check')).toContainText('p95 steady');
  });

  test('stale tabs on the old event stream are turned away instead of holding connections', async ({ page, fleet }) => {
    const res = await fetch(`${fleet.baseURL}/api/events`);
    expect(res.status).toBe(410);

    // Eight tabs' worth of old-style streams, all from one page: each must close at once.
    const states = await page.evaluate(async () => {
      const sources = Array.from({ length: 8 }, () => new EventSource('/api/events'));
      await new Promise((r) => setTimeout(r, 500));
      return sources.map((s) => s.readyState);
    });
    expect(states).toEqual(Array(8).fill(2)); // EventSource.CLOSED

    await openAgent(page, fleet, 'perf-check');
    await expect(page.locator('.conv-empty')).toBeVisible();
  });

  test('the page reconnects after the daemon restarts and catches up on what it missed', async ({ page, fleet }) => {
    await openMonitors(page, fleet);
    await expect(page.locator('#liveText')).toHaveText('LIVE');
    await fleet.restart();
    await expect(page.locator('#liveText')).toHaveText('LIVE');

    await fleet.runToEnd('perf-check');
    await expect(agentRow(page, 'perf-check')).toContainText('p95 steady');
  });

  test('the live indicator says when the daemon is gone', async ({ page, fleet }) => {
    await expect(page.locator('#liveText')).toHaveText('LIVE');
    fleet.daemon.proc.kill('SIGKILL');
    await expect(page.locator('#liveText')).toHaveText('RECONNECTING');
    await expect(page.locator('#liveDot')).toHaveClass(/offline/);
    await fleet.restart();
    await expect(page.locator('#liveText')).toHaveText('LIVE');
  });

  test('a request that fails shows an error with a way to retry, and retrying recovers', async ({ page, fleet }) => {
    // The live connection can refresh the same agent during navigation.
    // Keep the endpoint down until the retry control is available.
    const endpoint = '**/api/agents/perf-check';
    await page.route(endpoint, (route) => route.abort('failed'));
    await page.goto(`${fleet.baseURL}/#/agents/perf-check`);
    const err = page.locator('#convInner [role="alert"]');
    await expect(err).toContainText('Could not load perf-check');
    await page.unroute(endpoint);
    await err.getByRole('button', { name: 'Try again' }).click();
    await expect(page.locator('.conv-empty')).toContainText('No conversation yet');
    await expect(page.locator('#agentStatus .status-cell')).toHaveText('New');
  });

  test('an open agent page follows a session live, start to finish', async ({ page, fleet }) => {
    await openAgent(page, fleet, 'long-haul');
    const run = await fleet.trigger('long-haul');
    const s = session(page, run.id);
    await expect(s.locator('.marker-live')).toContainText('Working');
    await expect(s.locator('.output-block')).toContainText('warming up');
    await expect(page.locator('#agentStatus .status-cell')).toHaveText('Working');
    await fleet.api(`/api/sessions/${run.id}/cancel`, { method: 'POST', body: {} });
    await expect(s).toContainText('Stopped');
    await expect(page.locator('#agentStatus .status-cell')).not.toHaveText('Working');
  });

  test('notifications appear live as Update rows in the agent conversation', async ({ page, fleet }) => {
    await fleet.runToEnd('perf-check');
    await openAgent(page, fleet, 'perf-check');
    await fleet.api('/api/notify', { method: 'POST', body: { agent_id: 'perf-check', body: 'Latency budget healthy' } });
    await expect(page.locator('.msg.from-agent .speaker', { hasText: 'Update' })).toBeVisible();
    await expect(page.locator('.msg.from-agent .bubble', { hasText: 'Latency budget healthy' })).toBeVisible();
  });
});
