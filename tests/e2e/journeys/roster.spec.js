import { test, expect, agentRow } from '../support/fleet.js';

test.describe('Agent roster', () => {
  test('every agent gets one row, with how it is reached and where it stands', async ({ page }) => {
    await expect(page.locator('.agent-row')).toHaveCount(6);
    const perf = agentRow(page, 'perf-check');
    await expect(perf).toContainText('Checks p95 latency against baseline');
    await expect(perf).toContainText('On request');
    await expect(perf).toContainText('Nothing said yet');
    await expect(perf.locator('.status-cell')).toHaveText('New');
    await expect(perf.locator('.plate')).toHaveText('PC');
    await expect(page.locator('#announceText')).toHaveText('All clear. Nothing needs you.');
    await expect(page.locator('.board-end-left')).toHaveText('End of board · 6 agents');
  });

  test('a session that finishes while you watch updates its row without a reload', async ({ page, fleet }) => {
    await fleet.runToEnd('perf-check');
    const perf = agentRow(page, 'perf-check');
    await expect(perf).toContainText('p95 steady at 118ms, within baseline');
    await expect(perf.locator('.status-cell')).toHaveText('Idle');
  });

  test('a failed agent is announced and its row says so', async ({ page, fleet }) => {
    await fleet.runToEnd('infra-check');
    await expect(page.locator('#announceText')).toHaveText('infra-check failed its last session');
    await expect(page.locator('#announceText')).toHaveClass(/is-alert/);
    await expect(agentRow(page, 'infra-check').locator('.status-cell')).toHaveText('Failed');
  });

  test('a working agent shows on its plate, its row, and the tab title', async ({ page, fleet }) => {
    const run = await fleet.trigger('long-haul');
    await fleet.waitForRun(run.id, ['running']);
    const row = agentRow(page, 'long-haul');
    await expect(row.locator('.status-cell')).toHaveText('Working');
    await expect(row.locator('.plate')).toHaveClass(/is-working/);
    await expect(page.locator('#announceText')).toHaveText('1 agent at work');
    await expect(page).toHaveTitle('1 running · fleet');
    await fleet.api(`/api/sessions/${run.id}/cancel`, { method: 'POST', body: {} });
  });

  test('clicking a row opens that agent', async ({ page }) => {
    await agentRow(page, 'triage').click();
    await expect(page).toHaveURL(/#\/agents\/triage$/);
    await expect(page.locator('#agentName')).toHaveText('triage');
    await expect(page.locator('#crumbAgent')).toHaveText('triage');
    await page.locator('#crumbAgents').click();
    await expect(page.locator('#view-roster')).toHaveClass(/active/);
  });

  test('a new agent with instructions is created and opened', async ({ page }) => {
    await page.locator('#btnNewAgent').click();
    await page.locator('#naName').fill('nightly-digest');
    await page.locator('#naHarness').selectOption('script');
    await page.getByRole('button', { name: 'Create agent' }).click();

    await expect(page).toHaveURL(/#\/agents\/nightly-digest$/);
    await expect(page.locator('#agentName')).toHaveText('nightly-digest');
    await expect(page.locator('.conv-empty')).toContainText('No conversation yet');
  });

  test('a new agent needs a name', async ({ page }) => {
    await page.locator('#btnNewAgent').click();
    await page.getByRole('button', { name: 'Create agent' }).click();
    await expect(page.locator('#naErr')).toHaveText('Give the agent a name.');
  });

  test('a workspace becomes an agent that works through handoffs and routines', async ({ page, fleet }) => {
    await page.locator('#btnNewAgent').click();
    await page.getByRole('button', { name: 'Workspace' }).click();
    await page.locator('#nrName').fill('scratch');
    await page.locator('#nrPath').fill(fleet.daemon.home);
    await page.getByRole('button', { name: 'Create agent' }).click();

    await expect(page.locator('#agentName')).toHaveText('scratch');
    await expect(page.locator('#agentStatus [title]')).toHaveAttribute('title', new RegExp(`${fleet.daemon.home.split('/').pop()}$`));
    await expect(page.locator('#composerMode')).toBeVisible();
    await page.locator('#crumbAgents').click();
    await expect(agentRow(page, 'scratch')).toContainText('No handoffs yet');
  });

  test('the roster stays usable on a phone-sized screen', async ({ page, fleet }) => {
    await fleet.runToEnd('perf-check');
    await page.setViewportSize({ width: 390, height: 844 });
    await expect(agentRow(page, 'perf-check')).toContainText('p95 steady');
    const overflow = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth);
    expect(overflow).toBeLessThanOrEqual(0);
  });

  test('a scheduled workspace shows its next routine; ops is on call', async ({ page }) => {
    const nightly = agentRow(page, 'nightly');
    await expect(nightly.locator('.agent-next')).toContainText(/^(\w{3} )?03:00/);
    await expect(nightly.locator('.agent-next')).toContainText('1 routine');
    await expect(agentRow(page, 'ops').locator('.agent-next')).toHaveText('On call');
    await expect(agentRow(page, 'perf-check').locator('.agent-next')).toHaveText('On request');
  });

  test('rows sort by urgency: needs you, then working, then failed, then the rest', async ({ page, fleet }) => {
    await fleet.runToEnd('infra-check');
    const lh = await fleet.trigger('long-haul');
    await fleet.waitForRun(lh.id, ['running']);
    await fleet.runToEnd('triage', ['parked']);
    const order = page.locator('.agent-row');
    await expect(order.nth(0)).toHaveAttribute('data-agent', 'triage');
    await expect(order.nth(1)).toHaveAttribute('data-agent', 'long-haul');
    await expect(order.nth(2)).toHaveAttribute('data-agent', 'infra-check');
    await expect(order.nth(0).locator('.agent-latest')).toContainText('Waiting for your call above');
    await fleet.api(`/api/sessions/${lh.id}/cancel`, { method: 'POST', body: {} });
  });

  test('a working agent shows what it is doing even before it says anything', async ({ page, fleet }) => {
    const lh = await fleet.trigger('long-haul');
    await fleet.waitForRun(lh.id, ['running']);
    await expect(agentRow(page, 'long-haul').locator('.agent-latest')).toContainText('warming up');
    await fleet.api(`/api/sessions/${lh.id}/cancel`, { method: 'POST', body: {} });
  });

  test('a paused agent says so on the roster', async ({ page, fleet }) => {
    await fleet.api('/api/agents/nightly/pause', { method: 'POST', body: {} });
    await expect(agentRow(page, 'nightly').locator('.status-cell')).toHaveText('Paused');
    await expect(agentRow(page, 'nightly').locator('.plate')).toHaveClass(/is-paused/);
  });

  test('creating an agent whose name is taken explains the problem and keeps the form', async ({ page }) => {
    await page.locator('#btnNewAgent').click();
    await page.locator('#naName').fill('perf-check');
    await page.getByRole('button', { name: 'Create agent' }).click();
    await expect(page.locator('#naErr')).not.toBeEmpty();
    await expect(page.locator('#naName')).toHaveValue('perf-check');
    await expect(page.locator('#view-roster')).toHaveClass(/active/);
  });

  test('the new-agent form closes with Cancel and with Esc', async ({ page }) => {
    await page.locator('#btnNewAgent').click();
    await expect(page.locator('#newAgentForm')).toBeVisible();
    await page.getByRole('button', { name: 'Cancel' }).click();
    await expect(page.locator('#newAgentForm')).toBeHidden();
    await expect(page.locator('#btnNewAgentTop')).toBeHidden(); // no duplicate on the roster
    await page.locator('#btnNewAgent').click();
    await expect(page.locator('#naName')).toBeFocused();
    await page.keyboard.press('Escape');
    await page.keyboard.press('Escape');
    await expect(page.locator('#newAgentForm')).toBeHidden();
  });
});
